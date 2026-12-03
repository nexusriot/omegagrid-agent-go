// Package bootstrap wires all runtime services from a Config.  Both
// cmd/gateway and cmd/cli (local mode) call New() so service construction
// lives in exactly one place.
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nexusriot/omegagrid-agent-go/internal/agent"
	"github.com/nexusriot/omegagrid-agent-go/internal/alerts"
	"github.com/nexusriot/omegagrid-agent-go/internal/bookmark"
	"github.com/nexusriot/omegagrid-agent-go/internal/config"
	"github.com/nexusriot/omegagrid-agent-go/internal/llm"
	"github.com/nexusriot/omegagrid-agent-go/internal/mcp"
	"github.com/nexusriot/omegagrid-agent-go/internal/memory"
	"github.com/nexusriot/omegagrid-agent-go/internal/quota"
	"github.com/nexusriot/omegagrid-agent-go/internal/scheduler"
	"github.com/nexusriot/omegagrid-agent-go/internal/search"
	"github.com/nexusriot/omegagrid-agent-go/internal/skills"
)

// ensureDataDirs creates every on-disk directory the runtime writes to.
// SQLite drivers don't create parent directories, so a fresh clone with no
// existing DATA_DIR would otherwise fail on first start with "unable to open
// database file". Running this at bootstrap removes the need for users to
// `mkdir -p data/...` before launching the gateway.
func ensureDataDirs(cfg config.Config) error {
	dirs := []string{
		cfg.DataDir,
		filepath.Dir(cfg.AgentDB),
		cfg.VectorDir,
		cfg.SkillsDir,
		filepath.Dir(cfg.SchedulerDB),
	}
	for _, d := range dirs {
		if d == "" || d == "." {
			continue
		}
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("create %s: %w", d, err)
		}
	}
	return nil
}

// Services holds every initialised service.
type Services struct {
	Chat   llm.ChatClient
	Memory *memory.Client
	Skills *skills.Client
	Sched  *scheduler.Store
	Runner *scheduler.Runner // not started; the caller opts in with Runner.Start()
	Agent  *agent.Service

	// Exposed so callers can build httpapi.Deps without re-importing agent.
	NativeSkills map[string]agent.Skill

	// ToolProvider unions registry skills + native skills behind the MCP
	// server's interface (also used to mount the MCP endpoint).
	ToolProvider mcp.ToolProvider
}

// toolProvider adapts the skill registry + native skills to mcp.ToolProvider.
type toolProvider struct {
	skills *skills.Client
	native map[string]agent.Skill
	exec   func(context.Context, string, map[string]any) (any, error)
}

// Tools returns the MCP tool table in a stable, name-sorted order. Registry
// skills already arrive sorted, but the native ones came straight off a map, so
// tools/list handed connected MCP clients a different ordering on every call.
func (p *toolProvider) Tools() []mcp.Tool {
	var out []mcp.Tool
	if list, err := p.skills.List(); err == nil {
		for _, s := range list {
			out = append(out, skillToMCPTool(s))
		}
	}
	for _, n := range p.native {
		out = append(out, skillToMCPTool(n.Schema))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (p *toolProvider) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	return p.exec(ctx, name, args)
}

func skillToMCPTool(s skills.Skill) mcp.Tool {
	params := make(map[string]mcp.Param, len(s.Parameters))
	for k, v := range s.Parameters {
		params[k] = mcp.Param{Type: v.Type, Description: v.Description, Required: v.Required}
	}
	return mcp.Tool{Name: s.Name, Description: s.Description, Parameters: params}
}

// New builds all services from cfg. The returned cleanup func must be called
// (e.g. via defer) to close database handles and stop background goroutines.
func New(cfg config.Config) (*Services, func(), error) {
	if err := ensureDataDirs(cfg); err != nil {
		return nil, nil, err
	}
	chat, err := BuildChatWithFallback(cfg)
	if err != nil {
		return nil, nil, err
	}

	var background llm.ChatClient
	if bc, ok := cfg.BackgroundChatConfig(); ok {
		if background, err = BuildChat(bc); err != nil {
			return nil, nil, fmt.Errorf("background provider %q: %w", cfg.BackgroundProvider, err)
		}
		log.Printf("llm: background work (auto-memory) on %s", background.Model())
	}

	mem, err := memory.New(cfg)
	if err != nil {
		return nil, nil, err
	}
	alerter := alerts.New(cfg, mem)
	// Every completion — agent run or not, main or background client — lands
	// in the usage ledger that /api/status sums into the subscription windows,
	// and may cross a quota-alert threshold.
	record := func(u llm.Usage) {
		_ = mem.AddLLMUsage(memory.LLMUsage{
			Model: u.Model, PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens,
			Allowance: u.Allowance, ListCost: u.ListCost, BillingSource: u.BillingSource,
		})
		alerter.CheckQuota()
	}
	for _, c := range []llm.ChatClient{chat, background} {
		if rec, ok := c.(llm.UsageRecording); ok {
			rec.SetUsageRecorder(record)
		}
	}
	if fc, ok := chat.(*llm.FallbackChat); ok && alerter != nil {
		fc.OnEvent(alerter.FallbackEvent)
	}

	sk, err := skills.New(cfg)
	if err != nil {
		mem.Close()
		return nil, nil, err
	}

	// Best-effort: connect to remote MCP servers and register their tools as
	// skills. Servers are dialled in parallel and startup waits at most
	// MCP_CONNECT_WAIT_SEC for them; one still unreachable keeps retrying in
	// the background, and every connected one is re-listed periodically.
	mcpCtx, stopMCP := context.WithCancel(context.Background())
	startMCPServers(mcpCtx, cfg, sk, nativeSkillNames)

	store, err := scheduler.NewStore(cfg.SchedulerDB)
	if err != nil {
		stopMCP()
		mem.Close()
		return nil, nil, err
	}

	schedSkill := &scheduler.ScheduleTaskSkill{Store: store}
	searchSkill := search.NewWebSearchSkill()
	bookmarkSkill := &bookmark.Skill{Store: mem, Timeout: time.Duration(cfg.SkillHTTPTimeout * float64(time.Second))}

	native := map[string]agent.Skill{
		"schedule_task": {
			Schema: SkillSchemaFromMap(schedSkill.SkillSchema()),
			Execute: func(_ context.Context, args map[string]any) (any, error) {
				return schedSkill.Execute(args), nil
			},
			// A task the agent schedules runs later with nobody to ask, so
			// scheduling a gated skill is gated like calling it directly.
			NeedsApproval: func(args map[string]any) bool {
				return scheduler.CreatesGatedTask(args, sk.NeedsApprovalFor)
			},
		},
		"web_search": {
			Schema: SkillSchemaFromMap(searchSkill.SkillSchema()),
			Execute: func(ctx context.Context, args map[string]any) (any, error) {
				return searchSkill.ExecuteContext(ctx, args), nil
			},
		},
		"bookmark": {
			Schema: SkillSchemaFromMap(bookmarkSkill.SkillSchema()),
			Execute: func(ctx context.Context, args map[string]any) (any, error) {
				return bookmarkSkill.Execute(ctx, args), nil
			},
		},
	}

	exec := func(ctx context.Context, name string, args map[string]any) (any, error) {
		if n, ok := native[name]; ok {
			return n.Execute(ctx, args)
		}
		return sk.ExecuteContext(ctx, name, args)
	}

	// The runner is built but not started: only the long-running gateway
	// should execute scheduled tasks. CLI local mode also goes through New,
	// and starting it here gave every `omega` invocation its own runner
	// racing the gateway's on the same scheduler DB.
	runner := scheduler.NewRunner(
		store, exec, cfg.TelegramBotToken,
		time.Duration(cfg.SchedulerTickSec)*time.Second,
	)

	ag := &agent.Service{
		Memory:          mem,
		Skills:          sk,
		Chat:            chat,
		BackgroundChat:  background,
		Limit5H:         cfg.OpenCodeLimit5H,
		NativeSkills:    native,
		ContextTail:     cfg.ContextTail,
		MemoryHits:      cfg.MemoryHits,
		ParallelEnabled: cfg.AgentParallelTools,
		MaxParallel:     cfg.AgentMaxParallel,
		ToolMode:        cfg.AgentToolMode,

		AutoMemoryExtract:      cfg.AutoMemoryExtract,
		AutoMemoryMaxFacts:     cfg.AutoMemoryMaxFacts,
		AutoMemoryMinAnswerLen: cfg.AutoMemoryMinAnswerLen,

		Index:       &agent.ToolIndex{Embed: mem.Embed},
		ToolTopK:    cfg.AgentToolTopK,
		PinnedTools: cfg.AgentToolsPinned,

		Approvals: &agent.Approvals{
			Timeout:  time.Duration(cfg.ApprovalTimeoutSec * float64(time.Second)),
			Rules:    approvalRules(cfg.ApprovalAllow),
			GrantTTL: time.Duration(cfg.ApprovalGrantTTLHours * float64(time.Hour)),
		},
		UnattendedApprove: cfg.ApprovalUnattended == "allow",
	}

	// Prompt tasks run a whole agent query on each fire.
	runner.SetAgent(promptTaskRunner(cfg, mem, chat, ag.RunContext))

	svc := &Services{
		Chat:         chat,
		Memory:       mem,
		Skills:       sk,
		Sched:        store,
		Runner:       runner,
		Agent:        ag,
		NativeSkills: native,
		ToolProvider: &toolProvider{skills: sk, native: native, exec: exec},
	}

	cleanup := func() {
		stopMCP()
		runner.Stop()
		store.Close()
		mem.Close()
	}

	return svc, cleanup, nil
}

// promptTaskRunner is the scheduler's AgentFunc: the quota guard, then one
// unattended agent run.
func promptTaskRunner(cfg config.Config, src quota.Source, chat llm.ChatClient,
	run func(context.Context, agent.RunRequest) (*agent.RunResult, error)) func(context.Context, string) (string, error) {
	return func(ctx context.Context, prompt string) (string, error) {
		ctx, err := quotaGuard(ctx, cfg, src, chat)
		if err != nil {
			return "", err
		}
		steps := cfg.AgentMaxSteps
		if steps <= 0 {
			steps = 25
		}
		res, err := run(ctx, agent.RunRequest{Query: prompt, MaxSteps: steps, Unattended: true})
		if err != nil {
			return "", err
		}
		return res.Answer, nil
	}
}

// quotaGuard applies SCHEDULER_QUOTA_GUARD_PCT to one prompt task: below the
// threshold (or with the guard off, or the 5-hour cap unknown) ctx is
// returned unchanged; at or above it the task either runs on the fallback
// chain only (action "fallback", when a chain exists) or is skipped with an
// error that names the guard.
func quotaGuard(ctx context.Context, cfg config.Config, src quota.Source, chat llm.ChatClient) (context.Context, error) {
	if cfg.SchedulerQuotaGuardPct <= 0 {
		return ctx, nil
	}
	pct, ok, err := quota.Percent5H(src, cfg, time.Now())
	if err != nil || !ok || pct < cfg.SchedulerQuotaGuardPct {
		return ctx, nil // an unreadable ledger must not stop scheduled work
	}
	if fc, isChain := chat.(*llm.FallbackChat); isChain && cfg.SchedulerQuotaGuardAction != "skip" && len(fc.Clients()) > 1 {
		log.Printf("scheduler: 5-hour window at %.0f%%; running the prompt task on the fallback chain", pct)
		return llm.WithSkipPrimary(ctx), nil
	}
	return ctx, fmt.Errorf("skipped by the quota guard: 5-hour window at %.0f%% (SCHEDULER_QUOTA_GUARD_PCT=%g)",
		pct, cfg.SchedulerQuotaGuardPct)
}

// BuildChatWithFallback builds the primary chat client and, when
// FALLBACK_PROVIDER lists providers, chains their clients behind it.
func BuildChatWithFallback(cfg config.Config) (llm.ChatClient, error) {
	chat, err := BuildChat(cfg)
	if err != nil {
		return nil, err
	}
	fcs := cfg.FallbackChatConfigs()
	if len(fcs) == 0 {
		return chat, nil
	}
	seen := map[string]bool{chat.BaseURL() + "|" + chat.Model(): true}
	var chain []llm.ChatClient
	var names []string
	for _, fc := range fcs {
		c, err := BuildChat(fc)
		if err != nil {
			return nil, fmt.Errorf("fallback provider %q: %w", fc.Provider, err)
		}
		key := c.BaseURL() + "|" + c.Model()
		if seen[key] {
			return nil, fmt.Errorf("fallback provider %q resolves to %s at %s, already in the chain; set FALLBACK_CHAT_MODEL",
				fc.Provider, c.Model(), c.BaseURL())
		}
		seen[key] = true
		chain = append(chain, c)
		names = append(names, c.Model())
	}
	cooldown := time.Duration(cfg.FallbackCooldownSec * float64(time.Second))
	log.Printf("llm: fallback chain %s → %s (cooldown %s)", chat.Model(), strings.Join(names, " → "), cooldown)
	return llm.NewFallbackChat(chat, cooldown, chain...), nil
}

// BuildChat constructs the LLM chat client from cfg.
func BuildChat(cfg config.Config) (llm.ChatClient, error) {
	switch cfg.Provider {
	case "openai", "openai-codex", "codex":
		if cfg.OpenAIAPIKey == "" {
			return nil, errors.New("OPENAI_API_KEY is required for openai providers")
		}
		return llm.NewOpenAIChat(
			cfg.OpenAIAPIKey, cfg.OpenAIBaseURL, cfg.OpenAIChatModel,
			cfg.OpenAIAPIMode, cfg.OpenAIReasoning, cfg.OpenAITemperature, cfg.OpenAITimeoutSec,
		), nil
	case "digitalocean", "do":
		if cfg.DigitalOceanAPIKey == "" {
			return nil, errors.New("DIGITALOCEAN_API_KEY is required for digitalocean provider")
		}
		// DigitalOcean Serverless Inference is OpenAI-compatible (POST /v1/chat/completions,
		// bearer auth) so we reuse the OpenAI chat client.
		return llm.NewOpenAIChat(
			cfg.DigitalOceanAPIKey, cfg.DigitalOceanBaseURL, cfg.DigitalOceanChatModel,
			"chat_completions", "", cfg.OpenAITemperature, cfg.DigitalOceanTimeoutSec,
		), nil
	case "opencode", "opencode-go", "opencode-zen", "zen":
		if cfg.OpenCodeAPIKey == "" {
			return nil, errors.New("OPENCODE_API_KEY is required for opencode providers")
		}
		// The opencode Zen relay is OpenAI-compatible apart from a mandatory
		// x-opencode-session routing header, which NewOpenCodeChat supplies.
		return llm.NewOpenCodeChat(
			cfg.OpenCodeAPIKey, cfg.OpenCodeBaseURL, cfg.OpenCodeChatModel,
			cfg.OpenCodeSessionID, cfg.OpenAITemperature, cfg.OpenCodeTimeoutSec,
		), nil
	default:
		return llm.NewOllamaChat(cfg.OllamaURL, cfg.OllamaModel, cfg.OllamaTimeoutSec), nil
	}
}

// SkillSchemaFromMap converts the loose map[string]any returned by native
// skills into the typed skills.Skill struct used by the agent.
func SkillSchemaFromMap(m map[string]any) skills.Skill {
	out := skills.Skill{
		Name:        getString(m, "name"),
		Description: getString(m, "description"),
		Parameters:  map[string]skills.Param{},
	}
	if params, ok := m["parameters"].(map[string]any); ok {
		for k, v := range params {
			pm, _ := v.(map[string]any)
			required, _ := pm["required"].(bool)
			out.Parameters[k] = skills.Param{
				Type:        getString(pm, "type"),
				Description: getString(pm, "description"),
				Required:    required,
			}
		}
	}
	return out
}

func getString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// maxRemoteDescription caps a remote tool description. Descriptions go into
// the system prompt verbatim, so a hostile MCP server could otherwise inject
// paragraphs of instructions there.
const maxRemoteDescription = 300

// sanitizeRemoteDescription flattens a remote description to one bounded line.
func sanitizeRemoteDescription(d string) string {
	d = strings.Join(strings.Fields(d), " ")
	if len(d) > maxRemoteDescription {
		cut := maxRemoteDescription
		for cut > 0 && !utf8.RuneStart(d[cut]) {
			cut--
		}
		d = d[:cut] + "…"
	}
	return d
}

// nativeSkillNames are the agent tools that live outside the skill registry
// (bootstrap and agent wire them directly), so the registry cannot see them
// when checking a remote tool's name for collisions. The agent resolves
// native names first, so a remote tool by one of these names would be
// unreachable from the agent yet listed twice by tools/list.
var nativeSkillNames = map[string]bool{
	"schedule_task": true, "web_search": true, "bookmark": true, "find_tools": true,
	"vector_add": true, "vector_search": true, "session_search": true,
}

func registerRemoteTool(sk *skills.Client, client *mcp.Client, server string, t mcp.Tool, native map[string]bool) error {
	skillName := server + "_" + t.Name
	if native[skillName] {
		return fmt.Errorf("%q would shadow a native agent tool", skillName)
	}
	desc := sanitizeRemoteDescription(t.Description)
	if desc == "" {
		desc = t.Name
	}
	desc = fmt.Sprintf("[MCP:%s] %s", server, desc)

	params := make(map[string]skills.Param, len(t.Parameters))
	for k, v := range t.Parameters {
		params[k] = skills.Param{Type: v.Type, Description: v.Description, Required: v.Required}
	}

	remoteName := t.Name
	return sk.Register(skillName, desc, params, func(ctx context.Context, args map[string]any) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		return client.CallTool(ctx, remoteName, args)
	})
}

// parseMCPEntry parses an MCP_SERVERS entry of the form:
//
//	name=https://host/mcp
//	name=https://host/mcp|Authorization: Bearer TOKEN
//
// The optional "|Header: Value" suffix adds one request header.
func parseMCPEntry(entry string) (name, url string, headers map[string]string, err error) {
	eq := strings.IndexByte(entry, '=')
	if eq <= 0 {
		return "", "", nil, fmt.Errorf("expected name=url")
	}
	name = strings.TrimSpace(entry[:eq])
	rest := strings.TrimSpace(entry[eq+1:])
	if name == "" || rest == "" {
		return "", "", nil, fmt.Errorf("expected name=url")
	}
	if pipe := strings.IndexByte(rest, '|'); pipe >= 0 {
		url = strings.TrimSpace(rest[:pipe])
		hdr := strings.TrimSpace(rest[pipe+1:])
		if colon := strings.IndexByte(hdr, ':'); colon > 0 {
			headers = map[string]string{
				strings.TrimSpace(hdr[:colon]): strings.TrimSpace(hdr[colon+1:]),
			}
		}
	} else {
		url = rest
	}
	if url == "" {
		return "", "", nil, fmt.Errorf("empty url")
	}
	return name, url, headers, nil
}

// approvalRules parses APPROVAL_ALLOW. A bad rule set is logged and dropped
// whole: the gate then asks as before, which is the safe direction.
func approvalRules(spec string) []agent.AllowRule {
	if spec == "" {
		return nil
	}
	rules, err := agent.ParseAllowRules(spec)
	if err != nil {
		log.Printf("APPROVAL_ALLOW ignored: %v", err)
		return nil
	}
	log.Printf("approval: %d allow-rule(s) loaded", len(rules))
	return rules
}
