package telegram

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// statusReply mirrors the fields of GET /api/status the /health command shows.
type statusReply struct {
	OK         bool   `json:"ok"`
	EmbedError string `json:"embed_error"`
	Chat       struct {
		Model  string  `json:"model"`
		State  string  `json:"state"`
		AgoSec float64 `json:"ago_s"`
		Error  string  `json:"error"`
	} `json:"chat"`
	Usage *struct {
		Metered bool `json:"metered"`
		Windows []struct {
			Label    string  `json:"label"`
			Calls    int64   `json:"calls"`
			Used     float64 `json:"used"`
			Percent  float64 `json:"percent"`
			HasLimit bool    `json:"has_limit"`
			Tokens   int64   `json:"tokens"`
		} `json:"windows"`
	} `json:"usage"`
	UsageError string `json:"usage_error"`
	Fallback   *struct {
		Active  bool   `json:"active"`
		Serving string `json:"serving"`
		Forced  bool   `json:"forced"`
		Served  int64  `json:"served"`
		Chain   []struct {
			Model    string  `json:"model"`
			Role     string  `json:"role"`
			Cooling  bool    `json:"cooling"`
			UntilSec float64 `json:"until_s"`
		} `json:"chain"`
	} `json:"fallback"`
}

func (b *Bot) handleHealth(msg *tgbotapi.Message) {
	if !b.ensureAuthorized(msg) {
		return
	}
	raw, err := b.agent.StatusRaw()
	b.send(msg.Chat.ID, formatStatus(raw, err))
}

// formatStatus renders the /health reply from GET /api/status's body, or
// from fetchErr when the gateway could not be reached.
func formatStatus(raw []byte, fetchErr error) string {
	if fetchErr != nil {
		return "status: down\nBot: Telegram connected, gateway unreachable: " + truncateRunes(fetchErr.Error(), 300)
	}
	var st statusReply
	if err := json.Unmarshal(raw, &st); err != nil {
		return "status: unknown\nBot: gateway sent an unreadable status: " + err.Error()
	}
	var sb strings.Builder
	state := "ok"
	if !st.OK || st.Chat.State == "error" {
		state = "degraded"
	}
	sb.WriteString("status: " + state + "\n")
	sb.WriteString("Bot: gateway running, Telegram connected\n")
	if st.EmbedError != "" {
		sb.WriteString("Memory: embeddings down: " + truncateRunes(st.EmbedError, 200) + "\n")
	}
	switch {
	case st.UsageError != "":
		sb.WriteString("Usage: unavailable: " + truncateRunes(st.UsageError, 200) + "\n")
	case st.Usage != nil && len(st.Usage.Windows) > 0:
		parts := make([]string, 0, len(st.Usage.Windows))
		for _, w := range st.Usage.Windows {
			parts = append(parts, w.Label+" "+windowFigure(st.Usage.Metered, w.HasLimit, w.Percent, w.Used, w.Calls, w.Tokens))
		}
		sb.WriteString("Usage: " + strings.Join(parts, ", ") + "\n")
	}
	model := st.Chat.Model
	if model == "" {
		model = "(unknown)"
	}
	switch st.Chat.State {
	case "ok":
		fmt.Fprintf(&sb, "Main model %s: OK (last call %s ago)", model, humanAgo(st.Chat.AgoSec))
	case "error":
		fmt.Fprintf(&sb, "Main model %s: ERROR %s ago: %s", model, humanAgo(st.Chat.AgoSec), truncateRunes(st.Chat.Error, 300))
	default:
		fmt.Fprintf(&sb, "Main model %s: no calls since gateway start", model)
	}
	if fb := st.Fallback; fb != nil && len(fb.Chain) > 1 {
		var names []string
		for _, t := range fb.Chain[1:] {
			names = append(names, t.Model)
		}
		chain := strings.Join(names, " → ")
		switch {
		case fb.Forced:
			fmt.Fprintf(&sb, "\nFallback %s: PINNED, serving %s (/model fallback off to release)", chain, fb.Serving)
		case fb.Active:
			retry := ""
			if p := fb.Chain[0]; p.Cooling {
				retry = ", main model retried in " + humanAgo(p.UntilSec)
			}
			fmt.Fprintf(&sb, "\nFallback %s: ACTIVE, serving %s%s", chain, fb.Serving, retry)
		default:
			fmt.Fprintf(&sb, "\nFallback %s: standby (%d calls served since start)", chain, fb.Served)
		}
	}
	return sb.String()
}

// windowFigure is one window's share: a percentage when the cap is known,
// else the raw allowance used, else (unmetered providers) call/token counts.
func windowFigure(metered, hasLimit bool, percent, used float64, calls, tokens int64) string {
	switch {
	case metered && hasLimit:
		if percent > 0 && percent < 1 {
			return "<1%"
		}
		return fmt.Sprintf("%.0f%%", percent)
	case metered:
		return fmt.Sprintf("%.4g used", used)
	default:
		return fmt.Sprintf("%d calls/%s tok", calls, humanCount(tokens))
	}
}

func humanCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

func humanAgo(sec float64) string {
	d := time.Duration(sec * float64(time.Second))
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}
