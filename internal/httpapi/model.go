package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nexusriot/omegagrid-agent-go/internal/llm"
)

// GET/POST /api/model back the Telegram /model command: they show the chat
// model and fallback chain, switch the primary's model at runtime, and pin
// calls to the fallback chain (to spare the primary's quota) or release it.
// Changes last until the gateway restarts; the env settings stay the default.

const listModelsTimeout = 10 * time.Second

type modelInfo struct {
	Provider  string   `json:"provider"`
	Primary   string   `json:"primary"`
	Serving   string   `json:"serving"`
	Chain     []string `json:"chain,omitempty"` // fallbacks, in order
	Forced    bool     `json:"forced"`
	Available []string `json:"available,omitempty"` // with ?list=1, when the provider lists them
	ListError string   `json:"list_error,omitempty"`
}

func (d *Deps) modelInfo(ctx context.Context, list bool) modelInfo {
	mi := modelInfo{Provider: d.Cfg.Provider, Primary: d.Chat.Model(), Serving: d.Chat.Model()}
	if f, ok := d.Chat.(*llm.FallbackChat); ok {
		st := f.State()
		mi.Primary, mi.Serving, mi.Forced = st.PrimaryModel, st.ServingModel, st.Forced
		for _, c := range f.Clients()[1:] {
			mi.Chain = append(mi.Chain, c.Model())
		}
	}
	if list {
		mi.Available, mi.ListError = d.listModels(ctx)
	}
	return mi
}

func (d *Deps) listModels(ctx context.Context) ([]string, string) {
	l, ok := d.Chat.(llm.ModelLister)
	if !ok {
		return nil, "the provider cannot list its models"
	}
	ctx, cancel := context.WithTimeout(ctx, listModelsTimeout)
	defer cancel()
	names, err := l.ListModels(ctx)
	if err != nil {
		return nil, err.Error()
	}
	slices.Sort(names)
	return names, ""
}

func (d *Deps) handleGetModel(w http.ResponseWriter, r *http.Request) {
	list := r.URL.Query().Get("list") == "1" || r.URL.Query().Get("list") == "true"
	writeJSON(w, http.StatusOK, d.modelInfo(r.Context(), list))
}

type modelRequest struct {
	Model    string `json:"model,omitempty"`    // new primary model
	Fallback string `json:"fallback,omitempty"` // on | off
	Force    bool   `json:"force,omitempty"`    // skip the check against the provider's list
}

func (d *Deps) handleSetModel(w http.ResponseWriter, r *http.Request) {
	var req modelRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Model = strings.TrimSpace(req.Model)
	fb := strings.ToLower(strings.TrimSpace(req.Fallback))
	if req.Model == "" && fb == "" {
		writeError(w, http.StatusBadRequest, "model or fallback is required")
		return
	}
	if fb != "" {
		f, ok := d.Chat.(*llm.FallbackChat)
		if !ok || len(f.Clients()) < 2 {
			writeError(w, http.StatusConflict, "no fallback chain is configured (FALLBACK_PROVIDER)")
			return
		}
		switch fb {
		case "on":
			f.ForceFallback(true)
		case "off", "auto":
			f.ForceFallback(false)
		default:
			writeError(w, http.StatusBadRequest, "fallback must be on or off")
			return
		}
	}
	if req.Model != "" {
		if !req.Force {
			if names, _ := d.listModels(r.Context()); len(names) > 0 && !slices.Contains(names, req.Model) {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error": "unknown model " + req.Model + " (pass force to set it anyway)", "available": names})
				return
			}
		}
		if err := llm.SetModel(d.Chat, req.Model); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, d.modelInfo(r.Context(), false))
}
