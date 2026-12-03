package alerts

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexusriot/omegagrid-agent-go/internal/config"
	"github.com/nexusriot/omegagrid-agent-go/internal/llm"
	"github.com/nexusriot/omegagrid-agent-go/internal/memory"
)

type sent struct {
	mu   sync.Mutex
	msgs []string
	err  error
}

func (s *sent) send(_ context.Context, title, msg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, title+"|"+msg)
	return s.err
}

func (s *sent) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.msgs...)
}

// ledger returns a settable 5-hour allowance for every window.
type ledger struct {
	mu        sync.Mutex
	allowance float64
	err       error
}

func (l *ledger) set(a float64) { l.mu.Lock(); l.allowance = a; l.mu.Unlock() }
func (l *ledger) LLMUsageSince(float64) (memory.UsageTotals, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return memory.UsageTotals{Allowance: l.allowance}, l.err
}

func TestNewNeedsTokenAndChat(t *testing.T) {
	if New(config.Config{TelegramBotToken: "t"}, nil) != nil {
		t.Error("alerter without a chat")
	}
	if New(config.Config{AlertTelegramChat: "1"}, nil) != nil {
		t.Error("alerter without a token")
	}
	if New(config.Config{TelegramBotToken: "t", NotifyTelegramDefaultChat: "1"}, nil) == nil {
		t.Error("no alerter with token + notify default chat")
	}
	// A nil alerter is safe to call.
	var a *Alerter
	a.CheckQuota()
	a.FallbackEvent(llm.FallbackEvent{Kind: "outage"})
}

func TestQuotaAlertsOncePerCrossing(t *testing.T) {
	s := &sent{}
	l := &ledger{}
	cfg := config.Config{OpenCodeLimit5H: 100, AlertQuotaThresholds: []float64{80, 95}}
	a := NewWithSender(cfg, l, s.send, false)
	clock := time.Unix(1_800_000_000, 0)
	a.now = func() time.Time { return clock }
	tick := func(allowance float64) {
		l.set(allowance)
		clock = clock.Add(time.Minute)
		a.CheckQuota()
	}

	tick(50)
	tick(81)
	tick(85) // same threshold: no repeat
	if got := s.all(); len(got) != 1 || !strings.Contains(got[0], "5-hour window at 81%") || !strings.Contains(got[0], "threshold 80%") {
		t.Fatalf("after 80%%: %v", got)
	}
	tick(99) // jumps straight past 95
	if got := s.all(); len(got) != 2 || !strings.Contains(got[1], "threshold 95%") {
		t.Fatalf("after 95%%: %v", got)
	}
	tick(40) // rolls back below: re-arms
	tick(82)
	if got := s.all(); len(got) != 3 || !strings.Contains(got[2], "threshold 80%") {
		t.Fatalf("after re-arm: %v", got)
	}

	// Checks closer together than minGap do not re-read the ledger.
	l.set(99)
	a.CheckQuota()
	if len(s.all()) != 3 {
		t.Fatalf("rate limit ignored: %v", s.all())
	}
}

func TestQuotaAlertsSkipUnknownCapsAndErrors(t *testing.T) {
	s := &sent{}
	l := &ledger{allowance: 1e9}
	a := NewWithSender(config.Config{AlertQuotaThresholds: []float64{80}}, l, s.send, false)
	a.CheckQuota()
	l.err = errors.New("db")
	a = NewWithSender(config.Config{OpenCodeLimit5H: 1, AlertQuotaThresholds: []float64{80}}, l, s.send, false)
	a.CheckQuota()
	a = NewWithSender(config.Config{OpenCodeLimit5H: 1}, l, s.send, false) // no thresholds
	a.CheckQuota()
	if len(s.all()) != 0 {
		t.Fatalf("sent %v", s.all())
	}
}

func TestFallbackEventAlerts(t *testing.T) {
	s := &sent{err: errors.New("telegram down")} // a failing send is logged, not fatal
	a := NewWithSender(config.Config{AlertFallback: true}, nil, s.send, true)
	a.FallbackEvent(llm.FallbackEvent{Kind: "fallback", From: "kimi", To: "llama", Reason: "503"})
	a.FallbackEvent(llm.FallbackEvent{Kind: "recovered", From: "kimi"})
	a.FallbackEvent(llm.FallbackEvent{Kind: "outage", Reason: "kimi: 503; llama: refused"})
	a.FallbackEvent(llm.FallbackEvent{Kind: "unknown"})
	a.Wait()
	got := strings.Join(s.all(), "\n")
	for _, want := range []string{"kimi is failing; llama is answering instead", "Reason: 503", "kimi is answering again", "Every configured model failed", "llama: refused"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if n := len(s.all()); n != 3 {
		t.Errorf("sent %d alerts, want 3", n)
	}

	off := &sent{}
	NewWithSender(config.Config{AlertFallback: false}, nil, off.send, false).FallbackEvent(llm.FallbackEvent{Kind: "outage"})
	if len(off.all()) != 0 {
		t.Error("ALERT_FALLBACK=off still alerted")
	}
}

func TestFormatClips(t *testing.T) {
	_, msg := FormatFallbackEvent(llm.FallbackEvent{Kind: "fallback", From: "a", To: "b", Reason: strings.Repeat("x", 1000)})
	if !strings.HasSuffix(msg, "…") || len([]rune(msg)) > 500 {
		t.Fatalf("reason not clipped: %d runes", len([]rune(msg)))
	}
}
