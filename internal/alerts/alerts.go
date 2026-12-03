// Package alerts sends the gateway's own operator alerts to Telegram: the
// fallback chain switching models (and recovering), every model failing,
// and the subscription windows crossing the configured percentages.
package alerts

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/nexusriot/omegagrid-agent-go/internal/config"
	"github.com/nexusriot/omegagrid-agent-go/internal/llm"
	"github.com/nexusriot/omegagrid-agent-go/internal/quota"
	"github.com/nexusriot/omegagrid-agent-go/internal/skills/builtin"
)

// SendFunc delivers one alert. Tests replace it.
type SendFunc func(ctx context.Context, title, msg string) error

// Alerter sends alerts and remembers which quota thresholds it already
// announced, so each crossing is sent once.
type Alerter struct {
	send       SendFunc
	src        quota.Source
	cfg        config.Config
	now        func() time.Time
	minGap     time.Duration // minimum time between two quota checks
	async      bool          // send in a goroutine (production)
	mu         sync.Mutex
	lastCheck  time.Time
	announced  map[string]float64 // window name → highest threshold announced
	inFlightWG sync.WaitGroup
}

// New returns an Alerter for cfg, or nil when alerts are off (no bot token
// or no chat to send to).
func New(cfg config.Config, src quota.Source) *Alerter {
	chat := cfg.AlertChat()
	if cfg.TelegramBotToken == "" || chat == "" {
		return nil
	}
	send := func(ctx context.Context, title, msg string) error {
		return builtin.SendTelegram(ctx, cfg.TelegramBotToken, chat, title, msg)
	}
	return NewWithSender(cfg, src, send, true)
}

// NewWithSender is New with an explicit sender (tests, and async=false to
// send inline).
func NewWithSender(cfg config.Config, src quota.Source, send SendFunc, async bool) *Alerter {
	return &Alerter{send: send, src: src, cfg: cfg, now: time.Now, minGap: 30 * time.Second,
		async: async, announced: map[string]float64{}}
}

// Wait blocks until alerts sent asynchronously have been delivered (tests).
func (a *Alerter) Wait() { a.inFlightWG.Wait() }

func (a *Alerter) deliver(title, msg string) {
	do := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := a.send(ctx, title, msg); err != nil {
			log.Printf("alerts: send %q failed: %v", title, err)
		}
	}
	if !a.async {
		do()
		return
	}
	a.inFlightWG.Add(1)
	go func() {
		defer a.inFlightWG.Done()
		do()
	}()
}

// FallbackEvent turns a fallback-chain event into an alert, when enabled.
func (a *Alerter) FallbackEvent(ev llm.FallbackEvent) {
	if a == nil || !a.cfg.AlertFallback {
		return
	}
	title, msg := FormatFallbackEvent(ev)
	if title != "" {
		a.deliver(title, msg)
	}
}

// FormatFallbackEvent renders ev as an alert title and body.
func FormatFallbackEvent(ev llm.FallbackEvent) (title, msg string) {
	reason := clip(ev.Reason, 400)
	switch ev.Kind {
	case "fallback":
		return "⚠️ Model fallback", fmt.Sprintf("%s is failing; %s is answering instead.\nReason: %s", ev.From, ev.To, reason)
	case "recovered":
		return "✅ Model recovered", fmt.Sprintf("%s is answering again.", ev.From)
	case "outage":
		return "🛑 LLM outage", fmt.Sprintf("Every configured model failed; requests are erroring.\n%s", reason)
	}
	return "", ""
}

// CheckQuota compares the windows with the thresholds and alerts on each
// new crossing. Called after every recorded completion; it re-reads the
// ledger at most every minGap. A window that falls back below a threshold
// (old usage rolling out) can alert again when it next crosses it.
func (a *Alerter) CheckQuota() {
	if a == nil || len(a.cfg.AlertQuotaThresholds) == 0 || a.src == nil {
		return
	}
	a.mu.Lock()
	now := a.now()
	if !a.lastCheck.IsZero() && now.Sub(a.lastCheck) < a.minGap {
		a.mu.Unlock()
		return
	}
	a.lastCheck = now
	a.mu.Unlock()

	us, err := quota.Compute(a.src, a.cfg, now)
	if err != nil {
		log.Printf("alerts: quota check: %v", err)
		return
	}
	for _, u := range us {
		if !u.HasLimit {
			continue
		}
		crossed := 0.0
		for _, th := range a.cfg.AlertQuotaThresholds {
			if u.Percent >= th {
				crossed = th
			}
		}
		a.mu.Lock()
		prev := a.announced[u.Name]
		a.announced[u.Name] = crossed
		a.mu.Unlock()
		if crossed > prev {
			a.deliver("📊 Quota alert", fmt.Sprintf("%s window at %.0f%% of the plan (threshold %.0f%%): %.4g of %.4g used by this gateway.",
				u.Label, u.Percent, crossed, u.Used, u.Limit))
		}
	}
}

func clip(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}
