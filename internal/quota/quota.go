// Package quota sums the LLM usage ledger over the subscription's rolling
// windows (5 hours, 7 days, 30 days) and compares it with the configured
// caps. /api/status, the quota alerts and the scheduler's quota guard all
// read it, so they agree on what "80% of the 5-hour window" means.
package quota

import (
	"time"

	"github.com/nexusriot/omegagrid-agent-go/internal/config"
	"github.com/nexusriot/omegagrid-agent-go/internal/memory"
)

// Source is the usage ledger (memory.Client).
type Source interface {
	LLMUsageSince(since float64) (memory.UsageTotals, error)
}

// Window is one rolling window and its cap (0 = unknown).
type Window struct {
	Name    string // 5h | weekly | monthly
	Label   string // human label
	Seconds int64
	Limit   float64
}

// Windows lists the windows with cfg's caps.
func Windows(cfg config.Config) []Window {
	return []Window{
		{Name: "5h", Label: "5-hour", Seconds: 5 * 3600, Limit: cfg.OpenCodeLimit5H},
		{Name: "weekly", Label: "weekly", Seconds: 7 * 86400, Limit: cfg.OpenCodeLimitWeekly},
		{Name: "monthly", Label: "monthly", Seconds: 30 * 86400, Limit: cfg.OpenCodeLimitMonthly},
	}
}

// Usage is one window's totals.
type Usage struct {
	Window
	Calls    int64
	Used     float64 // summed usage.opencode.allowance
	Tokens   int64   // prompt + completion
	Percent  float64 // Used/Limit*100 when the cap is known
	HasLimit bool
}

// Compute sums src over every window ending at now.
func Compute(src Source, cfg config.Config, now time.Time) ([]Usage, error) {
	var out []Usage
	for _, w := range Windows(cfg) {
		since := float64(now.Add(-time.Duration(w.Seconds)*time.Second).UnixMilli()) / 1000
		t, err := src.LLMUsageSince(since)
		if err != nil {
			return nil, err
		}
		u := Usage{Window: w, Calls: t.Calls, Used: t.Allowance, Tokens: t.PromptTokens + t.CompletionTokens}
		if w.Limit > 0 {
			u.HasLimit = true
			u.Percent = u.Used / w.Limit * 100
		}
		out = append(out, u)
	}
	return out, nil
}

// Percent5H is the 5-hour window's percentage; ok is false when its cap is
// unknown.
func Percent5H(src Source, cfg config.Config, now time.Time) (pct float64, ok bool, err error) {
	if cfg.OpenCodeLimit5H <= 0 {
		return 0, false, nil
	}
	since := float64(now.Add(-5*time.Hour).UnixMilli()) / 1000
	t, err := src.LLMUsageSince(since)
	if err != nil {
		return 0, false, err
	}
	return t.Allowance / cfg.OpenCodeLimit5H * 100, true, nil
}

// Metered reports whether provider reports a subscription allowance.
func Metered(provider string) bool {
	switch provider {
	case "opencode", "opencode-go", "opencode-zen", "zen":
		return true
	}
	return false
}
