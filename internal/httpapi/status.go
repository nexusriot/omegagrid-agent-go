package httpapi

import (
	"net/http"
	"time"

	"github.com/nexusriot/omegagrid-agent-go/internal/llm"
	"github.com/nexusriot/omegagrid-agent-go/internal/version"
)

// GET /api/status is /health's authenticated sibling, behind the Telegram
// /health command: besides liveness it reports the chat model's last call
// and how much of the subscription windows this gateway has used. It lives
// under /api (token-gated) because quota figures say more about the account
// than a container healthcheck needs to.

// usageWindow is one rolling subscription window.
type usageWindow struct {
	Name     string  `json:"name"`  // 5h | weekly | monthly
	Label    string  `json:"label"` // human label
	Seconds  int64   `json:"seconds"`
	Calls    int64   `json:"calls"`
	Used     float64 `json:"used"`              // summed usage.opencode.allowance
	Limit    float64 `json:"limit,omitempty"`   // configured cap; 0 = unknown
	Percent  float64 `json:"percent,omitempty"` // used/limit*100 when the cap is known
	HasLimit bool    `json:"has_limit"`
	Tokens   int64   `json:"tokens"` // prompt+completion, for providers without allowance
}

type chatStatus struct {
	Model  string  `json:"model"`
	State  string  `json:"state"` // ok | error | unknown (no call since start)
	At     float64 `json:"at,omitempty"`
	AgoSec float64 `json:"ago_s,omitempty"`
	Error  string  `json:"error,omitempty"`
}

func (d *Deps) chatStatus(now time.Time) chatStatus {
	st := chatStatus{Model: d.Chat.Model(), State: "unknown"}
	sr, ok := d.Chat.(llm.StatusReporter)
	if !ok {
		return st
	}
	last, ok := sr.LastCall()
	if !ok {
		return st
	}
	st.At = float64(last.At.UnixMilli()) / 1000
	st.AgoSec = now.Sub(last.At).Seconds()
	if last.OK {
		st.State = "ok"
	} else {
		st.State, st.Error = "error", last.Error
	}
	return st
}

func (d *Deps) usageWindows(now time.Time) ([]usageWindow, error) {
	windows := []usageWindow{
		{Name: "5h", Label: "5-hour", Seconds: 5 * 3600, Limit: d.Cfg.OpenCodeLimit5H},
		{Name: "weekly", Label: "weekly", Seconds: 7 * 86400, Limit: d.Cfg.OpenCodeLimitWeekly},
		{Name: "monthly", Label: "monthly", Seconds: 30 * 86400, Limit: d.Cfg.OpenCodeLimitMonthly},
	}
	for i := range windows {
		w := &windows[i]
		since := float64(now.Add(-time.Duration(w.Seconds)*time.Second).UnixMilli()) / 1000
		t, err := d.Memory.LLMUsageSince(since)
		if err != nil {
			return nil, err
		}
		w.Calls, w.Used, w.Tokens = t.Calls, t.Allowance, t.PromptTokens+t.CompletionTokens
		if w.Limit > 0 {
			w.HasLimit = true
			w.Percent = w.Used / w.Limit * 100
		}
	}
	return windows, nil
}

func (d *Deps) handleStatus(w http.ResponseWriter, _ *http.Request) {
	now := time.Now()
	embedErr := cachedEmbedHealth(d.Memory)
	out := map[string]any{
		"ok":       embedErr == nil,
		"version":  version.Version,
		"provider": d.Cfg.Provider,
		"chat":     d.chatStatus(now),
		"embed_ok": embedErr == nil,
	}
	if embedErr != nil {
		out["embed_error"] = embedErr.Error()
	}
	windows, err := d.usageWindows(now)
	if err != nil {
		out["usage_error"] = err.Error()
	} else {
		out["usage"] = map[string]any{
			// allowance is only reported by the opencode relay; other
			// providers get call and token counts only.
			"metered": isOpenCode(d.Cfg.Provider),
			"scope":   "this gateway only",
			"windows": windows,
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func isOpenCode(provider string) bool {
	switch provider {
	case "opencode", "opencode-go", "opencode-zen", "zen":
		return true
	}
	return false
}
