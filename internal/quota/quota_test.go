package quota

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/nexusriot/omegagrid-agent-go/internal/config"
	"github.com/nexusriot/omegagrid-agent-go/internal/memory"
)

// ledger answers by window length: allowance per second of window.
type ledger struct {
	now  time.Time
	rate float64
	err  error
}

func (l ledger) LLMUsageSince(since float64) (memory.UsageTotals, error) {
	secs := float64(l.now.Unix()) - since
	return memory.UsageTotals{Calls: int64(secs / 3600), Allowance: secs * l.rate, PromptTokens: 10, CompletionTokens: 5}, l.err
}

func TestCompute(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cfg := config.Config{OpenCodeLimit5H: 18000, OpenCodeLimitWeekly: 0, OpenCodeLimitMonthly: 30 * 86400 * 4}
	us, err := Compute(ledger{now: now, rate: 1}, cfg, now)
	if err != nil || len(us) != 3 {
		t.Fatalf("%v %v", us, err)
	}
	if us[0].Name != "5h" || !us[0].HasLimit || math.Abs(us[0].Percent-100) > 1e-6 || us[0].Calls != 5 || us[0].Tokens != 15 {
		t.Errorf("5h: %+v", us[0])
	}
	if us[1].HasLimit || us[1].Percent != 0 || us[1].Used != 7*86400 {
		t.Errorf("weekly: %+v", us[1])
	}
	if math.Abs(us[2].Percent-25) > 1e-6 {
		t.Errorf("monthly: %+v", us[2])
	}
	if _, err := Compute(ledger{now: now, err: errors.New("db")}, cfg, now); err == nil {
		t.Error("ledger error swallowed")
	}
}

func TestPercent5H(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	if _, ok, _ := Percent5H(ledger{now: now, rate: 1}, config.Config{}, now); ok {
		t.Error("percent without a cap")
	}
	pct, ok, err := Percent5H(ledger{now: now, rate: 1}, config.Config{OpenCodeLimit5H: 36000}, now)
	if !ok || err != nil || math.Abs(pct-50) > 1e-6 {
		t.Errorf("pct %v ok %v err %v", pct, ok, err)
	}
	if _, _, err := Percent5H(ledger{now: now, err: errors.New("db")}, config.Config{OpenCodeLimit5H: 1}, now); err == nil {
		t.Error("ledger error swallowed")
	}
}

func TestMetered(t *testing.T) {
	for p, want := range map[string]bool{"opencode": true, "opencode-go": true, "opencode-zen": true, "zen": true, "openai": false, "ollama": false, "": false} {
		if Metered(p) != want {
			t.Errorf("Metered(%q) = %v", p, !want)
		}
	}
}
