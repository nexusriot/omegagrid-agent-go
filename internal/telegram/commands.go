package telegram

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// botCommands is the menu Telegram shows when the user types "/".
var botCommands = []tgbotapi.BotCommand{
	{Command: "start", Description: "Reset the session and show help"},
	{Command: "new", Description: "Start a new session"},
	{Command: "ask", Description: "Ask the agent explicitly"},
	{Command: "skills", Description: "List available skills"},
	{Command: "health", Description: "Gateway, model and usage status"},
	{Command: "model", Description: "Show or switch the chat model"},
	{Command: "memory", Description: "Review and forget what I remember"},
}

// registerCommands publishes botCommands to Telegram. Best effort: a failure
// only costs the menu.
func (b *Bot) registerCommands() {
	if _, err := b.api.Request(tgbotapi.NewSetMyCommands(botCommands...)); err != nil {
		log.Printf("set commands: %v", err)
	}
}

// canAdminister reports whether msg's sender may change gateway-wide
// settings: the admin when auth is on, any (authorized) user when it is off.
func (b *Bot) canAdminister(msg *tgbotapi.Message) bool {
	return !b.auth.IsEnabled() || b.isAdmin(msg)
}

// ---- /model ----

const modelUsage = "Usage:\n" +
	"/model - show the current model\n" +
	"/model list - list the provider's models\n" +
	"/model <name> - switch the main model (until restart)\n" +
	"/model <name> force - switch even if the provider does not list it\n" +
	"/model fallback on|off - pin calls to the fallback chain, or release it"

func (b *Bot) handleModel(msg *tgbotapi.Message) {
	if !b.ensureAuthorized(msg) {
		return
	}
	args := strings.Fields(msg.CommandArguments())
	if len(args) == 0 || strings.EqualFold(args[0], "list") {
		mi, err := b.agent.GetModel(len(args) > 0)
		if err != nil {
			b.send(msg.Chat.ID, "Error: "+err.Error())
			return
		}
		b.send(msg.Chat.ID, formatModelInfo(mi, len(args) > 0))
		return
	}
	if strings.EqualFold(args[0], "help") {
		b.send(msg.Chat.ID, modelUsage)
		return
	}
	if !b.canAdminister(msg) {
		b.send(msg.Chat.ID, "Only the admin can switch models.")
		return
	}
	var mi *ModelInfo
	var err error
	if strings.EqualFold(args[0], "fallback") {
		if len(args) != 2 {
			b.send(msg.Chat.ID, modelUsage)
			return
		}
		mi, err = b.agent.SetModel("", strings.ToLower(args[1]), false)
	} else {
		force := len(args) > 1 && strings.EqualFold(args[1], "force")
		mi, err = b.agent.SetModel(args[0], "", force)
	}
	if err != nil {
		b.send(msg.Chat.ID, "Error: "+err.Error())
		return
	}
	b.send(msg.Chat.ID, "Done.\n"+formatModelInfo(mi, false))
}

func formatModelInfo(mi *ModelInfo, list bool) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Provider: %s\nMain model: %s\n", mi.Provider, mi.Primary)
	if len(mi.Chain) > 0 {
		fmt.Fprintf(&sb, "Fallback chain: %s\n", strings.Join(mi.Chain, " → "))
	}
	if mi.Serving != mi.Primary {
		fmt.Fprintf(&sb, "Now serving: %s\n", mi.Serving)
	}
	if mi.Forced {
		sb.WriteString("Pinned to the fallback chain (/model fallback off to release)\n")
	}
	if list {
		switch {
		case mi.ListError != "":
			sb.WriteString("Models: unavailable (" + truncateRunes(mi.ListError, 200) + ")\n")
		case len(mi.Available) > 0:
			const maxShown = 60
			shown := mi.Available
			if len(shown) > maxShown {
				shown = shown[:maxShown]
			}
			sb.WriteString("Models:\n- " + strings.Join(shown, "\n- ") + "\n")
			if len(mi.Available) > maxShown {
				fmt.Fprintf(&sb, "… and %d more\n", len(mi.Available)-maxShown)
			}
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

// ---- /memory ----

const memoryUsage = "Usage:\n" +
	"/memory - list what I remember (newest first)\n" +
	"/memory search <text> - find memories\n" +
	"/memory forget <n|id> - forget one (n from the last list)"

const memoryPageSize = 15

func (b *Bot) handleMemory(msg *tgbotapi.Message) {
	if !b.ensureAuthorized(msg) {
		return
	}
	ns := b.memoryNamespace(msg)
	args := strings.TrimSpace(msg.CommandArguments())
	verb, rest, _ := strings.Cut(args, " ")
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(verb) {
	case "", "list":
		items, total, err := b.agent.ListMemories(ns, memoryPageSize)
		if err != nil {
			b.send(msg.Chat.ID, "Error: "+err.Error())
			return
		}
		b.sendMemoryList(msg.Chat.ID, items, fmt.Sprintf("%d of %d memories", len(items), total))
	case "search", "find":
		if rest == "" {
			b.send(msg.Chat.ID, memoryUsage)
			return
		}
		items, err := b.agent.SearchMemories(ns, rest, memoryPageSize)
		if err != nil {
			b.send(msg.Chat.ID, "Error: "+err.Error())
			return
		}
		b.sendMemoryList(msg.Chat.ID, items, fmt.Sprintf("%d matches for %q", len(items), rest))
	case "forget", "delete", "rm":
		b.forgetMemory(msg, ns, rest)
	default:
		b.send(msg.Chat.ID, memoryUsage)
	}
}

func (b *Bot) sendMemoryList(chatID int64, items []MemoryItem, header string) {
	ids := make([]string, len(items))
	var sb strings.Builder
	sb.WriteString(header + "\n")
	for i, it := range items {
		ids[i] = it.ID
		src, _ := it.Metadata["source"].(string)
		tag := ""
		if src == "auto-extract" {
			tag = " (learned)"
		}
		fmt.Fprintf(&sb, "\n%d. %s%s", i+1, truncateRunes(strings.TrimSpace(it.Text), 300), tag)
	}
	if len(items) > 0 {
		sb.WriteString("\n\nForget one with /memory forget <n>.")
	} else {
		sb.WriteString("\nNothing stored.")
	}
	b.memMu.Lock()
	b.memPages[chatID] = ids
	b.memMu.Unlock()
	for _, c := range splitForTelegram(sb.String()) {
		b.send(chatID, c)
	}
}

// forgetMemory deletes one memory by list number or id — only one in the
// sender's own namespace. With the shared namespace ("" — BOT_MEMORY_SCOPE
// unset) every user's memories live together, so only the admin may delete
// when auth is on.
func (b *Bot) forgetMemory(msg *tgbotapi.Message, ns, ref string) {
	if ref == "" {
		b.send(msg.Chat.ID, memoryUsage)
		return
	}
	if ns == "" && !b.canAdminister(msg) {
		b.send(msg.Chat.ID, "Memories are shared between users here; only the admin can forget them.")
		return
	}
	id := ref
	if n, err := strconv.Atoi(ref); err == nil {
		b.memMu.Lock()
		page := b.memPages[msg.Chat.ID]
		b.memMu.Unlock()
		if n < 1 || n > len(page) {
			b.send(msg.Chat.ID, "No item "+ref+" in the last list; run /memory first.")
			return
		}
		id = page[n-1]
	}
	item, err := b.agent.GetMemory(id)
	if err != nil {
		b.send(msg.Chat.ID, "Error: "+err.Error())
		return
	}
	if item == nil || item.Namespace() != ns {
		b.send(msg.Chat.ID, "No such memory.")
		return
	}
	if err := b.agent.DeleteMemory(id); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == 404 {
			b.send(msg.Chat.ID, "No such memory.")
			return
		}
		b.send(msg.Chat.ID, "Error: "+err.Error())
		return
	}
	b.send(msg.Chat.ID, "Forgotten: "+truncateRunes(item.Text, 200))
}

// ---- cost footer ----

// costFooter renders a run's meta.cost / fallback as one short line, or "".
func costFooter(meta map[string]any) string {
	var parts []string
	if c, ok := meta["cost"].(map[string]any); ok {
		if p, ok := c["percent_5h"].(float64); ok {
			switch {
			case p < 0.1:
				parts = append(parts, "<0.1% of 5h")
			default:
				parts = append(parts, fmt.Sprintf("≈%.1f%% of 5h", p))
			}
		} else {
			in, _ := c["prompt_tokens"].(float64)
			out, _ := c["completion_tokens"].(float64)
			if in+out > 0 {
				parts = append(parts, humanCount(int64(in+out))+" tok")
			}
		}
	}
	if meta["model_fallback"] == true {
		m, _ := meta["model"].(string)
		parts = append(parts, "via fallback "+m)
	}
	if len(parts) == 0 {
		return ""
	}
	return "· " + strings.Join(parts, " · ")
}
