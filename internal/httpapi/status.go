package httpapi

import (
	"net/http"
	"time"

	"github.com/nexusriot/omegagrid-agent-go/internal/llm"
	"github.com/nexusriot/omegagrid-agent-go/internal/quota"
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

// tierStatus is one model of the fallback chain.
type tierStatus struct {
	Model    string  `json:"model"`
	Role     string  `json:"role"` // primary | fallback
	Cooling  bool    `json:"cooling"`
	UntilSec float64 `json:"until_s,omitempty"`
	Reason   string  `json:"reason,omitempty"`
}

// fallbackStatus is the fallback chain's state, when one is configured.
type fallbackStatus struct {
	Active     bool         `json:"active"`  // a fallback serves instead of the primary
	Serving    string       `json:"serving"` // model the next call goes to first
	Forced     bool         `json:"forced"`  // pinned to the fallbacks by /model
	Served     int64        `json:"served"`
	LastAgoSec float64      `json:"last_ago_s,omitempty"`
	Chain      []tierStatus `json:"chain"`
}

func (d *Deps) fallbackStatus(now time.Time) *fallbackStatus {
	f, ok := d.Chat.(*llm.FallbackChat)
	if !ok {
		return nil
	}
	s := f.State()
	out := &fallbackStatus{Active: s.Active, Serving: s.ServingModel, Forced: s.Forced, Served: s.Served}
	if !s.LastServed.IsZero() {
		out.LastAgoSec = now.Sub(s.LastServed).Seconds()
	}
	for i, t := range s.Tiers {
		ts := tierStatus{Model: t.Model, Role: "fallback", Cooling: t.Cooling, Reason: t.Reason}
		if i == 0 {
			ts.Role = "primary"
		}
		if t.Cooling {
			ts.UntilSec = t.Until.Sub(now).Seconds()
		}
		out.Chain = append(out.Chain, ts)
	}
	return out
}

func (d *Deps) chatStatus(now time.Time) chatStatus {
	model := d.Chat.Model()
	if f, ok := d.Chat.(*llm.FallbackChat); ok {
		model = f.Primary().Model() // the "main model" line is the primary's
	}
	st := chatStatus{Model: model, State: "unknown"}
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
	us, err := quota.Compute(d.Memory, d.Cfg, now)
	if err != nil {
		return nil, err
	}
	out := make([]usageWindow, 0, len(us))
	for _, u := range us {
		out = append(out, usageWindow{Name: u.Name, Label: u.Label, Seconds: u.Seconds, Calls: u.Calls,
			Used: u.Used, Limit: u.Limit, Percent: u.Percent, HasLimit: u.HasLimit, Tokens: u.Tokens})
	}
	return out, nil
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
	if fb := d.fallbackStatus(now); fb != nil {
		out["fallback"] = fb
	}
	windows, err := d.usageWindows(now)
	if err != nil {
		out["usage_error"] = err.Error()
	} else {
		out["usage"] = map[string]any{
			// allowance is only reported by the opencode relay; other
			// providers get call and token counts only.
			"metered": quota.Metered(d.Cfg.Provider),
			"scope":   "this gateway only",
			"windows": windows,
		}
	}
	writeJSON(w, http.StatusOK, out)
}
