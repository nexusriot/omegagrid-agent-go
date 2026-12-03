// Package agent contains the tool-calling loop.  It mirrors core/agent.py
// from the original Python project as closely as possible — same system
// prompt, same JSON envelope, same auto-recovery, same streaming events —
// so that existing prompt-engineered skills keep working unchanged.
package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/nexusriot/omegagrid-agent-go/internal/llm"
	"github.com/nexusriot/omegagrid-agent-go/internal/memory"
	"github.com/nexusriot/omegagrid-agent-go/internal/observability"
	"github.com/nexusriot/omegagrid-agent-go/internal/skills"
)

// systemPromptTemplate matches core/agent.py exactly so the LLM sees the same
// rules and JSON envelope it has been prompt-engineered against.
const systemPromptTemplate = `You are a compact tool-using agent.

You have tools:
- vector_add(text, meta={...})  -- store a durable fact / decision / preference
- vector_search(query, k=5)      -- semantic search over stored memories
- session_search(query)          -- keyword search over earlier conversations
%s

You must ALWAYS output STRICT JSON, in one of the two forms:

A) Tool call:
{
  "type": "tool_call",
  "tool": "<tool_name>",
  "args": { ... },
  "why": "<short reason>"
}

B) Final answer (ONLY after you have all the information you need):
{
  "type": "final",
  "answer": "<plain-text answer to the user>",
  "notes": "<optional constraints/assumptions>"
}

CRITICAL RULES:
- You MUST use the appropriate tool to get real data. NEVER invent, guess, or
  fabricate tool results. If you need weather, time, DNS, HTTP data etc. you
  MUST call the corresponding tool/skill first, then give a final answer based
  on the real tool result.
- NEVER respond with a final answer that contains data you did not obtain from
  a tool call or from the conversation context. If you don't have the data, call
  the tool first.
- Prefer vector_search BEFORE answering questions where prior memory may help.
- Use vector_add to store durable facts, decisions, preferences, or summaries
  the user shares with you.
- In type="final", answer MUST be a human-readable plain-text string
  (not raw JSON, not an object/array). Explain the result to the user naturally.
- If a tool/skill requires an argument the user has not provided (e.g. city for
  weather, host for ping_check), do NOT guess or leave it empty. Instead, return
  a type="final" answer asking the user to provide the missing information.
- Keep tool args minimal and valid.
- SELF-EXTENSION: If the user asks for a capability that NO existing skill covers
  (e.g. "check SSL cert", "convert currency"), use skill_creator to create a new
  skill first, then call it.
- PROMPT-ONLY SKILLS: When a skill result contains skill_type="prompt_only", the
  skill has no external data source — YOU generate the output. Follow the
  "instructions" field directly and immediately return type="final" with your
  generated answer. Do NOT call the same skill again.`

// parallelAddendum is appended to the system prompt when parallel tool calls
// are enabled. It teaches the model the batch envelope format.
const parallelAddendum = `
PARALLEL TOOL CALLS: When you need multiple INDEPENDENT tools whose results do
not depend on each other, you may return all of them in one batch:
{
  "type": "tool_calls",
  "calls": [
    {"tool": "<name>", "args": {...}, "why": "<reason>"},
    {"tool": "<name>", "args": {...}, "why": "<reason>"}
  ]
}
Use this ONLY when the calls are genuinely independent (e.g. weather for two
cities, ping two hosts). For sequential dependencies call tools one at a time.
Maximum %d calls per batch.`

// Attachment is a binary artifact produced by a tool (e.g. a QR code image).
// It is carried through the streaming pipeline and handed to the final consumer
// (Telegram bot, HTTP client, etc.) without going through the LLM.
type Attachment struct {
	Type     string `json:"type"`      // "image"
	Filename string `json:"filename"`  // "qr_code.png"
	MimeType string `json:"mime_type"` // "image/png"
	Base64   string `json:"base64"`    // raw base64 data
}

// Skill is the tool-table entry.  Built-ins (vector_add, vector_search,
// schedule_task) and Python sidecar skills are merged into one map.
type Skill struct {
	Schema skills.Skill // schema for the system prompt
	// Execute runs the tool. ctx is the run's context: it is cancelled when
	// the caller goes away (SSE client disconnect, HTTP request end, gateway
	// shutdown), and skills that wait on the network or a process stop.
	Execute func(ctx context.Context, args map[string]any) (any, error)
	// NeedsApproval, when set, gates individual calls by their arguments
	// (e.g. schedule_task creating a task that runs a gated skill: the
	// scheduler would later run it with nobody to ask).
	NeedsApproval func(args map[string]any) bool
}

// Service is the agent.  It has no per-request state — all dependencies are
// injected and reused across run() and run_stream() calls.
type Service struct {
	Memory *memory.Client
	Skills *skills.Client
	Chat   llm.ChatClient
	// BackgroundChat, when set, serves auto-memory extraction instead of
	// Chat (BACKGROUND_PROVIDER), so housekeeping spends a cheaper quota.
	BackgroundChat llm.ChatClient
	// Limit5H is OPENCODE_LIMIT_5H; with it a run's meta.cost reports its
	// share of the 5-hour window.
	Limit5H         float64
	NativeSkills    map[string]Skill // schedule_task lives here
	ContextTail     int
	MemoryHits      int
	ParallelEnabled bool
	MaxParallel     int

	// ToolMode selects how the model calls tools: "envelope" (it writes the
	// JSON envelope as text), "native" (the provider's function-calling API)
	// or "auto" / "" (native when the chat client supports it; the first
	// "tools unsupported" rejection switches the process to envelope mode).
	ToolMode string
	// nativeOff latches auto mode to envelope after the backend refused tools.
	nativeOff atomic.Bool

	// Auto-memory extraction: when enabled, a background goroutine distils
	// each successful final answer into durable facts stored in vector memory.
	AutoMemoryExtract      bool
	AutoMemoryMaxFacts     int
	AutoMemoryMinAnswerLen int

	// Tool retrieval: when the catalogue has more than ToolTopK skills (plus
	// the pinned ones), a run's prompt lists only the ToolTopK skills Index
	// ranks highest for the query, plus PinnedTools (nil = DefaultPinnedTools)
	// and the find_tools meta-tool. ToolTopK <= 0 lists every skill.
	Index       *ToolIndex
	ToolTopK    int
	PinnedTools []string

	// Approvals gates skills that need a human yes (APPROVAL_SKILLS, or
	// requires_approval in a markdown skill) before they run. nil = no gate.
	Approvals *Approvals
	// UnattendedApprove lets unattended runs (scheduled prompt tasks) run
	// approval-gated skills (APPROVAL_UNATTENDED=allow); otherwise denied.
	UnattendedApprove bool
}

// RunRequest is the input contract for both Run and RunStream.
type RunRequest struct {
	Query          string
	SessionID      int
	MaxSteps       int
	TelegramChatID *int64
	// Namespace scopes the run's memory: memories it stores go into this
	// namespace, and it recalls from this namespace plus the shared default
	// one. "" is the shared namespace.
	Namespace string
	// Unattended marks a run nobody watches (a scheduled prompt task): a
	// skill that needs approval is denied, or allowed when the service's
	// UnattendedApprove is set, instead of waiting for a human.
	Unattended bool
}

// RunResult is what Run returns (mirrors the Python dict).
type RunResult struct {
	SessionID   int                `json:"session_id"`
	Answer      string             `json:"answer"`
	Meta        map[string]any     `json:"meta"`
	Memories    []memory.MemoryHit `json:"memories"`
	DebugLog    string             `json:"debug_log"`
	Attachments []Attachment       `json:"attachments,omitempty"`
}

// Event is one streamed step in RunStream.
type Event struct {
	Event       string         `json:"event"`
	Step        int            `json:"step,omitempty"`
	Tool        string         `json:"tool,omitempty"`
	Args        map[string]any `json:"args,omitempty"`
	Why         string         `json:"why,omitempty"`
	Result      string         `json:"result,omitempty"`
	ElapsedS    float64        `json:"elapsed_s,omitempty"`
	SessionID   int            `json:"session_id,omitempty"`
	Answer      string         `json:"answer,omitempty"`
	Meta        map[string]any `json:"meta,omitempty"`
	Error       string         `json:"error,omitempty"`
	Attachments []Attachment   `json:"attachments,omitempty"`
	// Approval / Decision accompany approval_required / approval_resolved.
	Approval *ApprovalRequest  `json:"approval,omitempty"`
	Decision *ApprovalDecision `json:"decision,omitempty"`
}

// Run executes the agent loop end-to-end and returns one final result.
func (s *Service) Run(req RunRequest) (*RunResult, error) {
	return s.RunContext(context.Background(), req)
}

// RunContext is Run bound to ctx: once ctx is cancelled (the HTTP client
// disconnected, the gateway is shutting down) the in-flight LLM call is
// aborted and no further steps or tool calls are started.
func (s *Service) RunContext(ctx context.Context, req RunRequest) (res *RunResult, err error) {
	state, err := s.startSession(ctx, req)
	if err != nil {
		return nil, err
	}
	defer func() {
		outcome, steps := "error", 0
		if res != nil {
			outcome = outcomeOf(res.Meta)
			steps, _ = res.Meta["step_count"].(int)
		}
		s.recordRun(state, outcome, steps, err)
	}()

	for step := 1; step <= req.MaxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		state.debug = append(state.debug, fmt.Sprintf("[agent] step=%d", step))
		data, raw, llmS, err := s.nextMove(ctx, state)
		if err != nil {
			return nil, fmt.Errorf("llm complete: %w", err)
		}
		state.timings["llm_chat_s_total"] += llmS
		state.debug = append(state.debug, fmt.Sprintf("[llm] chat_s=%.4f", llmS))
		state.debug = append(state.debug, fmt.Sprintf("[llm] raw=%s", truncate(raw, 300)))

		if data == nil {
			// Treat parse failure as "fallback final answer".
			answer := "I had trouble processing that request. Please try rephrasing."
			_ = s.Memory.AddMessage(state.sid, "assistant", answer)
			return s.fallbackResult(state, answer, step, true), nil
		}
		data = normalizeToolCall(data, state.toolNames)

		respType, _ := data["type"].(string)
		if respType == "final" {
			answer := finalAnswer(data)
			_ = s.Memory.AddMessage(state.sid, "assistant", answer)
			s.maybeExtractMemories(state.sid, state.namespace, req.Query, answer)
			return s.fallbackResult(state, answer, step, false), nil
		}

		// Parallel batch: execute all calls concurrently, then feed combined result.
		if respType == "tool_calls" {
			calls, ok := parseBatchCalls(data)
			if !ok {
				answer := bestAnswer(data)
				_ = s.Memory.AddMessage(state.sid, "assistant", answer)
				return s.fallbackResult(state, answer, step, true), nil
			}
			calls, dropped := s.capBatch(calls)
			if dropped > 0 {
				state.debug = append(state.debug, fmt.Sprintf("[batch] dropped %d call(s) over the batch limit of %d", dropped, s.maxBatch()))
			}
			for i := range calls {
				calls[i].Step = step
			}
			results := s.executeBatch(state, calls)
			for _, r := range results {
				state.attachments = append(state.attachments, r.Atts...)
				_ = s.Memory.AddMessage(state.sid, "tool", historyResult(r.Call.Name, r.Result))
				if state.skillNames[r.Call.Name] {
					state.timings["skill_s_total"] += r.Elapsed
				} else {
					state.timings["tool_s_total"] += r.Elapsed
				}
				state.debug = append(state.debug, fmt.Sprintf("[batch] %s (%.3fs): %s", r.Call.Name, r.Elapsed, debugResult(r.Call.Name, r.Result, 200)))
			}
			state.messages = append(state.messages, toolTurn(state, data, results)...)
			state.messages = append(state.messages, llm.Message{Role: "user", Content: batchFollowup(results, dropped)})
			continue
		}

		if respType != "tool_call" {
			state.debug = append(state.debug, fmt.Sprintf("[fallback] LLM returned unexpected type=%v", data["type"]))
			answer := bestAnswer(data)
			_ = s.Memory.AddMessage(state.sid, "assistant", answer)
			return s.fallbackResult(state, answer, step, true), nil
		}

		// Single tool call (original path).
		toolName, _ := data["tool"].(string)
		args, _ := data["args"].(map[string]any)
		if args == nil {
			args = map[string]any{}
		}
		why, _ := data["why"].(string)
		callID, _ := data["id"].(string)

		isSkill := state.skillNames[toolName]
		kind := "tool"
		if isSkill {
			kind = "skill"
		}
		state.debug = append(state.debug,
			fmt.Sprintf("[%s] >>> CALL %s(%s) reason=%s", kind, toolName, truncateJSON(eventArgs(toolName, args), 200), nonempty(why, "-")),
		)

		br := s.runOne(state, batchCall{ID: callID, Name: toolName, Args: args, Why: why, Step: step})
		result := br.Result
		elapsed := br.Elapsed
		state.attachments = append(state.attachments, br.Atts...)

		key := "tool_s_total"
		if isSkill {
			key = "skill_s_total"
		}
		state.timings[key] += elapsed
		state.debug = append(state.debug, fmt.Sprintf("[%s] <<< RESULT (%.3fs): %s", kind, elapsed, debugResult(toolName, result, 300)))

		_ = s.Memory.AddMessage(state.sid, "tool", historyResult(toolName, result))
		state.messages = append(state.messages, toolTurn(state, data, []batchResult{br})...)
		state.messages = append(state.messages, llm.Message{Role: "user", Content: toolFollowup(toolName, result)})
	}

	answer := "I could not finish within max_steps. Please refine the goal or increase max_steps."
	_ = s.Memory.AddMessage(state.sid, "assistant", answer)
	res = s.fallbackResult(state, answer, req.MaxSteps, false)
	res.Meta["max_steps_hit"] = true
	return res, nil
}

// RunStream is the streaming counterpart of Run.  Events are pushed onto out
// in real time so the gateway can forward them as SSE.
func (s *Service) RunStream(ctx context.Context, req RunRequest, out chan<- Event) {
	defer close(out)

	if ctx == nil {
		ctx = context.Background()
	}

	// send delivers one event, but bails out the moment the consumer's context
	// is cancelled (e.g. the SSE client disconnected). Without this the loop
	// would block forever on a full channel with no reader, leaking this
	// goroutine and the agent run it holds.
	send := func(ev Event) bool {
		select {
		case out <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}

	state, err := s.startSession(ctx, req)
	if err != nil {
		send(Event{Event: "error", Error: err.Error()})
		return
	}
	var (
		outcome  string
		steps    int
		traceErr error
	)
	defer func() { s.recordRun(state, outcome, steps, traceErr) }()
	rawSend := send
	send = func(ev Event) bool {
		switch ev.Event {
		case "final":
			outcome = outcomeOf(ev.Meta)
			steps, _ = ev.Meta["step_count"].(int)
		case "error":
			outcome, traceErr = "error", errors.New(ev.Error)
		}
		return rawSend(ev)
	}
	// Approval events come from inside tool execution, possibly from several
	// batch goroutines at once; a channel send is safe from any of them.
	state.emit = func(ev Event) { send(ev) }

	for step := 1; step <= req.MaxSteps; step++ {
		// Stop doing expensive LLM/tool work once the client is gone.
		if ctx.Err() != nil {
			return
		}
		if !send(Event{Event: "thinking", Step: step}) {
			return
		}

		data, _, llmS, err := s.nextMove(ctx, state)
		if err != nil {
			send(Event{Event: "error", Error: err.Error()})
			return
		}
		state.timings["llm_chat_s_total"] += llmS

		if data == nil {
			// Same graceful recovery as Run: a model that emits non-JSON is a
			// bad reply, not a broken agent. Emitting "error" here instead left
			// the web UI and the Telegram bot showing a raw parser message
			// ("model did not return JSON. Got: ...") while the non-streaming
			// endpoint answered the very same query politely.
			answer := "I had trouble processing that request. Please try rephrasing."
			_ = s.Memory.AddMessage(state.sid, "assistant", answer)
			meta := s.buildMeta(state, step, true)
			send(Event{
				Event:       "final",
				SessionID:   state.sid,
				Answer:      answer,
				Meta:        meta,
				Attachments: state.attachments,
			})
			return
		}
		data = normalizeToolCall(data, state.toolNames)

		respType, _ := data["type"].(string)
		if respType == "final" {
			answer := finalAnswer(data)
			_ = s.Memory.AddMessage(state.sid, "assistant", answer)
			s.maybeExtractMemories(state.sid, state.namespace, req.Query, answer)
			send(Event{
				Event:       "final",
				SessionID:   state.sid,
				Answer:      answer,
				Meta:        s.buildMeta(state, step, false),
				Attachments: state.attachments,
			})
			return
		}
		// Parallel batch.
		if respType == "tool_calls" {
			calls, ok := parseBatchCalls(data)
			if !ok {
				answer := bestAnswer(data)
				_ = s.Memory.AddMessage(state.sid, "assistant", answer)
				meta := s.buildMeta(state, step, false)
				meta["fallback"] = true
				send(Event{Event: "final", SessionID: state.sid, Answer: answer, Meta: meta, Attachments: state.attachments})
				return
			}
			// Emit tool_call events upfront so the UI shows them immediately.
			calls, dropped := s.capBatch(calls)
			for i := range calls {
				calls[i].Step = step
			}
			for _, c := range calls {
				if !send(Event{Event: "tool_call", Step: step, Tool: c.Name, Args: eventArgs(c.Name, c.Args), Why: c.Why}) {
					return
				}
			}
			results := s.executeBatch(state, calls)
			for _, r := range results {
				state.attachments = append(state.attachments, r.Atts...)
				_ = s.Memory.AddMessage(state.sid, "tool", historyResult(r.Call.Name, r.Result))
				if state.skillNames[r.Call.Name] {
					state.timings["skill_s_total"] += r.Elapsed
				} else {
					state.timings["tool_s_total"] += r.Elapsed
				}
				if !send(Event{Event: "tool_result", Step: step, Tool: r.Call.Name, Result: debugResult(r.Call.Name, r.Result, 300), ElapsedS: round3(r.Elapsed)}) {
					return
				}
			}
			state.messages = append(state.messages, toolTurn(state, data, results)...)
			state.messages = append(state.messages, llm.Message{Role: "user", Content: batchFollowup(results, dropped)})
			continue
		}

		if respType != "tool_call" {
			answer := bestAnswer(data)
			_ = s.Memory.AddMessage(state.sid, "assistant", answer)
			meta := s.buildMeta(state, step, false)
			meta["fallback"] = true
			send(Event{
				Event:       "final",
				SessionID:   state.sid,
				Answer:      answer,
				Meta:        meta,
				Attachments: state.attachments,
			})
			return
		}

		// Single tool call.
		toolName, _ := data["tool"].(string)
		args, _ := data["args"].(map[string]any)
		if args == nil {
			args = map[string]any{}
		}
		why, _ := data["why"].(string)
		callID, _ := data["id"].(string)
		if !send(Event{Event: "tool_call", Step: step, Tool: toolName, Args: eventArgs(toolName, args), Why: why}) {
			return
		}

		br := s.runOne(state, batchCall{ID: callID, Name: toolName, Args: args, Why: why, Step: step})
		result := br.Result
		elapsed := br.Elapsed
		state.attachments = append(state.attachments, br.Atts...)

		key := "tool_s_total"
		if state.skillNames[toolName] {
			key = "skill_s_total"
		}
		state.timings[key] += elapsed

		if !send(Event{Event: "tool_result", Step: step, Tool: toolName, Result: debugResult(toolName, result, 300), ElapsedS: round3(elapsed)}) {
			return
		}

		_ = s.Memory.AddMessage(state.sid, "tool", historyResult(toolName, result))
		state.messages = append(state.messages, toolTurn(state, data, []batchResult{br})...)
		state.messages = append(state.messages, llm.Message{Role: "user", Content: toolFollowup(toolName, result)})
	}

	answer := "I could not finish within max_steps. Please refine the goal or increase max_steps."
	_ = s.Memory.AddMessage(state.sid, "assistant", answer)
	meta := s.buildMeta(state, req.MaxSteps, false)
	meta["max_steps_hit"] = true
	send(Event{Event: "final", SessionID: state.sid, Answer: answer, Meta: meta, Attachments: state.attachments})
}

type runState struct {
	ctx         context.Context
	namespace   string
	sid         int
	timings     map[string]float64
	timer       *observability.Timer
	debug       []string
	messages    []llm.Message
	memories    []memory.MemoryHit
	attachments []Attachment
	tools       map[string]Skill
	skillNames  map[string]bool
	toolNames   map[string]bool // includes built-in tools, used by normalizeToolCall
	// native is set when this run talks to the model through its native
	// tool-calling API; toolSpecs is the tool table in that API's shape.
	native    bool
	toolSpecs []llm.ToolSpec

	// Tool retrieval. offered is the set of tool names the model was shown
	// (nil = all of them); find_tools adds to it mid-run. retrieval names the
	// ranking mode ("embed+lexical", "lexical") or "" when it was off.
	// mu guards offered and toolSpecs: find_tools may run in a parallel batch.
	mu        sync.Mutex
	offered   map[string]bool
	retrieval string

	// emit forwards an out-of-band event (approval_required) to a streaming
	// consumer; nil for non-streaming runs.
	emit func(Event)
	// unattended runs (scheduled prompt tasks) have nobody to approve.
	unattended     bool
	telegramChatID *int64

	trace runTrace // guarded by mu
}

func (s *Service) startSession(ctx context.Context, req RunRequest) (*runState, error) {
	timer := observability.NewTimer()
	sid := req.SessionID
	if sid == 0 {
		newSid, err := s.Memory.CreateSession()
		if err != nil {
			return nil, fmt.Errorf("create session: %w", err)
		}
		sid = newSid
	}
	st := &runState{
		trace:          runTrace{started: time.Now(), query: req.Query},
		ctx:            ctx,
		unattended:     req.Unattended,
		telegramChatID: req.TelegramChatID,
		namespace:      req.Namespace,
		sid:            sid,
		timer:          timer,
		timings:        map[string]float64{},
		debug:          []string{},
	}

	// Tail of prior conversation — loaded BEFORE the current query is stored,
	// otherwise the tail would contain the query and it would be sent to the
	// LLM twice (once in the tail, once as the final user message).
	tail, err := s.Memory.LoadTail(sid, s.ContextTail)
	if err != nil {
		st.debug = append(st.debug, "[history] ERROR: load tail failed: "+err.Error())
	}
	timer.Mark("sqlite_load_tail_s")

	if err := s.Memory.AddMessage(sid, "user", req.Query); err != nil {
		return nil, fmt.Errorf("store user msg: %w", err)
	}
	timer.Mark("sqlite_add_user_s")

	// Initial vector search. AGENT_MEMORY_HITS=0 turns injection off; the
	// store's own default (5) would otherwise quietly apply.
	if s.MemoryHits <= 0 {
		st.debug = append(st.debug, "[memory] injection disabled (AGENT_MEMORY_HITS<=0)")
	} else if search, err := s.Memory.SearchMemoryIn(req.Query, s.MemoryHits, recallNamespaces(req.Namespace)); err == nil {
		st.memories = search.Hits
		for k, v := range search.Timings {
			st.timings["vector_search_"+k] = v
		}
	} else {
		st.debug = append(st.debug, "[memory] ERROR: vector search failed: "+err.Error())
	}

	// Build the tool table from sidecar skills + native skills + vector_*.
	skillList, err := s.Skills.List()
	if err != nil {
		st.debug = append(st.debug, "[skills] WARN: list failed: "+err.Error())
	}
	st.tools = map[string]Skill{}
	st.skillNames = map[string]bool{}
	st.toolNames = map[string]bool{
		"vector_add":    true,
		"vector_search": true,
	}
	st.tools["vector_add"] = Skill{
		Schema: skills.Skill{Name: "vector_add", Description: "Store a durable fact / decision / preference",
			Parameters: map[string]skills.Param{
				"text":     {Type: "string", Description: "The fact to remember", Required: true},
				"meta":     {Type: "object", Description: "Optional metadata (tags, source)"},
				"ttl_days": {Type: "number", Description: "Forget it after this many days (omit for the default lifetime)"},
			}},
		Execute: func(_ context.Context, args map[string]any) (any, error) {
			text, _ := args["text"].(string)
			// Copy rather than mutate: args is the model's envelope, which the
			// stream handler may be JSON-encoding concurrently (tool_call event).
			in, _ := args["meta"].(map[string]any)
			meta := make(map[string]any, len(in)+1)
			maps.Copy(meta, in)
			if _, ok := meta["session_id"]; !ok {
				meta["session_id"] = sid
			}
			opts := memory.AddOptions{Namespace: req.Namespace}
			if d := asFloat(args["ttl_days"]); d > 0 {
				opts.TTL = time.Duration(d * float64(24*time.Hour))
			}
			res, err := s.Memory.AddMemoryOpts(text, meta, opts)
			if err != nil {
				return nil, err
			}
			return res, nil
		},
	}
	st.tools["vector_search"] = Skill{
		Schema: skills.Skill{Name: "vector_search", Description: "Semantic search over stored memories",
			Parameters: map[string]skills.Param{
				"query": {Type: "string", Description: "What to look for", Required: true},
				"k":     {Type: "number", Description: "Number of results (default 5)"},
			}},
		Execute: func(_ context.Context, args map[string]any) (any, error) {
			query, _ := args["query"].(string)
			if query == "" {
				query, _ = args["q"].(string)
			}
			if query == "" {
				return map[string]any{"hits": []any{}, "error": "No query provided"}, nil
			}
			k := 5
			if v, ok := args["k"]; ok {
				k = int(asFloat(v))
				if k <= 0 {
					k = 5
				}
			}
			res, err := s.Memory.SearchMemoryIn(query, k, recallNamespaces(req.Namespace))
			if err != nil {
				return nil, err
			}
			return map[string]any{"hits": res.Hits}, nil
		},
	}

	st.tools["session_search"] = Skill{
		Schema: skills.Skill{Name: "session_search", Description: "Search earlier conversations (not this one) for messages containing all the given words; " +
			"use it when the user refers to something discussed before that was not stored with vector_add",
			Parameters: map[string]skills.Param{
				"query": {Type: "string", Description: "Words to look for", Required: true},
				"limit": {Type: "number", Description: "Max messages (default 10, max 50)"},
			}},
		Execute: func(_ context.Context, args map[string]any) (any, error) {
			query, _ := args["query"].(string)
			if strings.TrimSpace(query) == "" {
				return map[string]any{"hits": []any{}, "error": "query is required"}, nil
			}
			hits, err := s.Memory.SearchMessages(query, int(asFloat(args["limit"])), sid)
			if err != nil {
				return nil, err
			}
			if hits == nil {
				hits = []memory.MessageHit{}
			}
			return map[string]any{"count": len(hits), "hits": hits}, nil
		},
	}
	st.toolNames["session_search"] = true

	// Sidecar (Python) skills
	for _, sk := range skillList {
		name := sk.Name
		// Allow native skill (e.g. schedule_task) to override the sidecar version.
		if _, isNative := s.NativeSkills[name]; isNative {
			continue
		}
		skCopy := sk
		st.tools[name] = Skill{
			Schema: skCopy,
			Execute: func(ctx context.Context, args map[string]any) (any, error) {
				return s.Skills.ExecuteContext(ctx, skCopy.Name, args)
			},
		}
		st.skillNames[name] = true
		st.toolNames[name] = true
	}
	// Native skills (schedule_task lives here so it talks to the Go scheduler).
	for name, native := range s.NativeSkills {
		st.tools[name] = native
		st.skillNames[name] = true
		st.toolNames[name] = true
	}

	st.debug = append(st.debug, fmt.Sprintf("[init] tools=%v", keys(st.tools)))
	st.debug = append(st.debug, fmt.Sprintf("[init] skills_count=%d", len(st.skillNames)))

	// Tool retrieval: with a large catalogue only the skills relevant to
	// this query go into the prompt; find_tools fetches the rest on demand.
	systemPrompt := s.selectTools(ctx, st, req.Query, tail)
	if _, ok := s.Chat.(llm.ToolChatClient); ok && s.nativeWanted() {
		st.native = true
		st.toolSpecs = toolSpecs(st.offeredTools())
		systemPrompt += nativeAddendum
	}
	// Current time lets the LLM convert relative/local times ("at 3pm",
	// "in 20 minutes") into UTC cron expressions for schedule_task without
	// a datetime_skill round-trip. The scheduler evaluates cron in UTC.
	contextParts := []string{
		formatMemoryHits(st.memories),
		"Current UTC datetime: " + time.Now().UTC().Format("2006-01-02 15:04 (Monday)"),
	}
	if req.TelegramChatID != nil {
		contextParts = append(contextParts, fmt.Sprintf("Current Telegram chat_id: %d (use this for notify_telegram_chat_id when user asks for Telegram notifications)", *req.TelegramChatID))
	}
	st.messages = []llm.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "system", Content: strings.Join(contextParts, "\n")},
	}
	for _, m := range tail {
		c := m.Content
		if m.Role == "tool" {
			// Stored tool results are full-size; within a run they are capped
			// before reaching the model, so replay them capped too — one big
			// result would otherwise ride along in every later turn's prompt.
			c = capToolContent(c)
		}
		st.messages = append(st.messages, llm.Message{Role: m.Role, Content: c})
	}
	st.messages = append(st.messages, llm.Message{Role: "user", Content: req.Query})
	return st, nil
}

func (s *Service) fallbackResult(st *runState, answer string, step int, fallback bool) *RunResult {
	meta := s.buildMeta(st, step, fallback)
	return &RunResult{
		SessionID:   st.sid,
		Answer:      answer,
		Meta:        meta,
		Memories:    st.memories,
		DebugLog:    strings.Join(st.debug, "\n"),
		Attachments: st.attachments,
	}
}

func (s *Service) buildMeta(st *runState, step int, fallback bool) map[string]any {
	for k, v := range st.timer.AsMap() {
		st.timings[k] = v
	}
	out := map[string]any{
		"timings":    st.timings,
		"step_count": step,
		"model":      s.Chat.Model(),
		"tool_mode":  "envelope",
	}
	if st.native {
		out["tool_mode"] = "native"
	}
	out["tool_retrieval"] = nonempty(st.retrieval, "off")
	if st.offered != nil {
		st.mu.Lock()
		out["tools_offered"] = len(st.offered)
		st.mu.Unlock()
	}
	if fallback {
		out["fallback"] = true
	}
	if c := st.costMeta(s.Limit5H); c != nil {
		out["cost"] = c
	}
	// The primary model failed and the fallback answered (some of) the run.
	if m := st.fallbackModel(); m != "" {
		out["model"] = m
		out["model_fallback"] = true
	}
	return out
}

// recallNamespaces is what a run in namespace ns may read: its own memories
// plus the shared default namespace.
func recallNamespaces(ns string) []string {
	if ns == "" {
		return []string{""}
	}
	return []string{ns, ""}
}

// sensitiveSkills have their args and result redacted in the audit log. The
// model still receives the real result — only the persisted record is redacted,
// and /api/invocations serves that record with no authentication in front of
// it. jwt_inspect belongs here because its argument *is* a live bearer token.
var sensitiveSkills = map[string]bool{
	"password_gen":  true,
	"shell_command": true,
	"ssh_command":   true,
	"jwt_inspect":   true,
}

// eventArgs returns the args to publish in a tool_call event or debug line.
// It is a deep copy: the live map is handed to the tool, which may run while
// the SSE handler is still encoding the event, and concurrent map access is
// a fatal runtime error that recover() cannot catch. Sensitive skills are
// redacted, except shell_command and ssh_command: the command line is what an
// operator watching the stream most needs to see before trusting the answer,
// so it stays visible here and is redacted only in the audit log.
func eventArgs(name string, args map[string]any) map[string]any {
	if sensitiveSkills[name] && name != "shell_command" && name != "ssh_command" {
		return map[string]any{"redacted": true}
	}
	b, err := json.Marshal(args)
	if err != nil {
		return map[string]any{"unserializable": true}
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return map[string]any{"unserializable": true}
	}
	return out
}

// secretResult reports whether a skill's result is itself a secret (a
// generated password, a decoded live token). Such a result reaches the model
// in-band for the current run only; the debug log, the stream's tool_result
// event and the persisted session history all get a redacted stand-in.
func secretResult(name string) bool {
	return name == "password_gen" || name == "jwt_inspect"
}

// debugResult renders a tool result for the debug log and the stream's
// tool_result event, both of which reach the caller.
func debugResult(name string, result any, n int) string {
	if secretResult(name) {
		return "[redacted]"
	}
	return truncate(fmt.Sprint(result), n)
}

// historyResult is what a tool result is stored as in the session history,
// which /api/sessions/{sid}/messages serves and every later turn replays.
func historyResult(name string, result any) any {
	if secretResult(name) {
		return map[string]any{"redacted": true, "tool": name}
	}
	return result
}

// maxToolContentBytes caps a single tool message in the LLM context. Every
// later step resends the whole history, so one oversized result (a scraped
// page, a large MCP response) would otherwise overflow the context window
// and fail the run with a provider 400.
const maxToolContentBytes = 32 << 10

func capToolContent(s string) string {
	if len(s) <= maxToolContentBytes {
		return s
	}
	return truncate(s, maxToolContentBytes) + fmt.Sprintf("…[truncated %d bytes]", len(s)-maxToolContentBytes)
}

func (s *Service) buildSystemPrompt(tools map[string]Skill, skillNames map[string]bool) string {
	var skillSection string
	if len(skillNames) > 0 {
		// Sorted, not map order: an unstable skill list rewrites the system
		// prompt on every run, which defeats provider-side prompt caching and
		// makes identical queries produce different answers.
		names := make([]string, 0, len(skillNames))
		for name := range tools {
			if skillNames[name] {
				names = append(names, name)
			}
		}
		sort.Strings(names)

		lines := []string{"", "You also have skills (call them like tools):"}
		for _, name := range names {
			lines = append(lines, formatSkillLine(tools[name].Schema))
		}
		skillSection = strings.Join(lines, "\n")
	}
	base := fmt.Sprintf(systemPromptTemplate, skillSection)
	if s.ParallelEnabled {
		maxP := s.MaxParallel
		if maxP <= 0 {
			maxP = 4
		}
		base += fmt.Sprintf(parallelAddendum, maxP)
	}
	return base
}

func formatSkillLine(s skills.Skill) string {
	keys := make([]string, 0, len(s.Parameters))
	for k := range s.Parameters {
		keys = append(keys, k)
	}
	sort.Strings(keys) // stable parameter order — see buildSystemPrompt
	params := make([]string, 0, len(keys))
	for _, k := range keys {
		req := " (optional)"
		if s.Parameters[k].Required {
			req = " (required)"
		}
		params = append(params, k+req)
	}
	line := fmt.Sprintf("- %s(%s): %s", s.Name, strings.Join(params, ", "), s.Description)
	if s.Body != "" {
		bodyLines := strings.Split(s.Body, "\n")
		if len(bodyLines) > 5 {
			bodyLines = bodyLines[:5]
		}
		for _, bl := range bodyLines {
			line += "\n    " + strings.TrimSpace(bl)
		}
	}
	return line
}

func formatMemoryHits(hits []memory.MemoryHit) string {
	if len(hits) == 0 {
		return "Relevant memories: (none)"
	}
	var sb strings.Builder
	sb.WriteString("Relevant memories (semantic search):")
	for i, h := range hits {
		var tag string
		if h.Metadata != nil {
			if v, ok := h.Metadata["tag"].(string); ok {
				tag = v
			} else if v, ok := h.Metadata["type"].(string); ok {
				tag = v
			}
		}
		tagStr := ""
		if tag != "" {
			tagStr = "(" + tag + ") "
		}
		sb.WriteString(fmt.Sprintf("\n%d. [distance=%.4f] %s%s", i+1, h.Distance, tagStr, h.Text))
	}
	return sb.String()
}

// reasoningBlockRE matches a complete reasoning preamble such as
// "<think>...</think>", which narrating models emit before the JSON envelope
// despite response_format.  Braces inside such a block are not JSON.
var reasoningBlockRE = regexp.MustCompile(
	`(?is)<(?:thinking|think|reasoning|scratchpad)\b[^>]*>.*?</\s*(?:thinking|think|reasoning|scratchpad)\s*>`)

// danglingReasoningRE matches everything up to a closing reasoning tag that has
// no opener — some providers strip the opening tag but leave the close behind.
var danglingReasoningRE = regexp.MustCompile(`(?is)^.*?</\s*(?:thinking|think|reasoning|scratchpad)\s*>`)

// stripReasoningPreamble removes reasoning blocks so their contents cannot be
// mistaken for the model's JSON envelope.
func stripReasoningPreamble(text string) string {
	out := reasoningBlockRE.ReplaceAllString(text, " ")
	if danglingReasoningRE.MatchString(out) {
		out = danglingReasoningRE.ReplaceAllString(out, " ")
	}
	return strings.TrimSpace(out)
}

// jsonObjectCandidates returns every balanced top-level {...} span in text, in
// the order they appear.  Braces inside string literals are ignored, so a value
// like {"answer":"}"} scans correctly.  Unlike a greedy `\{.*\}` match this
// never welds a stray brace in surrounding prose onto the real envelope.
//
// A `{` in prose that never closes ("pick one of {a, b. Final: {...}") keeps
// the depth above zero to the end, hiding every object after it; the scan
// then restarts just past that brace. The restarts are capped so a reply made
// of thousands of unmatched braces cannot turn the scan quadratic.
func jsonObjectCandidates(text string) []string {
	var out []string
	for restarts := 0; ; restarts++ {
		found, unclosed := scanJSONObjects(text)
		out = append(out, found...)
		if unclosed < 0 || restarts >= maxUnclosedBraceRestarts {
			return out
		}
		text = text[unclosed+1:]
	}
}

const maxUnclosedBraceRestarts = 16

// scanJSONObjects is one pass of jsonObjectCandidates. unclosed is the offset
// of a top-level `{` that was still open when the text ran out, or -1.
func scanJSONObjects(text string) (out []string, unclosed int) {
	depth, start := 0, -1
	inString, escaped := false, false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			if depth > 0 {
				inString = true
			}
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			if depth == 0 {
				continue
			}
			depth--
			if depth == 0 && start >= 0 {
				out = append(out, text[start:i+1])
				start = -1
			}
		}
	}
	if depth > 0 && start >= 0 {
		return out, start
	}
	return out, -1
}

// unwrapRawModelJSON unwraps the legacy "raw_model_json" envelope so old
// history rows don't trip up the agent.
func unwrapRawModelJSON(data map[string]any) map[string]any {
	if len(data) != 1 {
		return data
	}
	inner, ok := data["raw_model_json"].(string)
	if !ok {
		return data
	}
	var nested map[string]any
	if err := json.Unmarshal([]byte(inner), &nested); err != nil {
		return data
	}
	return nested
}

// parseJSONSafely accepts either a clean JSON object or one embedded in noise —
// a "<think>" preamble, prose, or a ```json fence.  Reasoning preambles are
// stripped first, then the text is scanned for balanced top-level objects and
// the first one that both parses and carries a "type" field wins.
func parseJSONSafely(text string) (map[string]any, error) {
	t := strings.TrimSpace(text)
	cleaned := stripReasoningPreamble(t)

	var parseErr error
	if strings.HasPrefix(cleaned, "{") && strings.HasSuffix(cleaned, "}") {
		var data map[string]any
		err := json.Unmarshal([]byte(cleaned), &data)
		if err == nil {
			return unwrapRawModelJSON(data), nil
		}
		parseErr = err
	}

	var fallback map[string]any
	for _, candidate := range jsonObjectCandidates(cleaned) {
		var data map[string]any
		if err := json.Unmarshal([]byte(candidate), &data); err != nil {
			if parseErr == nil {
				parseErr = err
			}
			continue
		}
		data = unwrapRawModelJSON(data)
		if _, ok := data["type"]; ok {
			return data, nil
		}
		if fallback == nil {
			fallback = data
		}
	}
	if fallback != nil {
		return fallback, nil
	}
	if parseErr != nil {
		return nil, fmt.Errorf("parse json: %w", parseErr)
	}
	return nil, fmt.Errorf("model did not return JSON. Got: %s", truncate(t, 300))
}

// normalizeToolCall fixes malformed envelopes where the LLM uses the tool name
// as the "type" field, e.g. {"type":"weather","city":"London"}.  Mirrors the
// Python implementation.
func normalizeToolCall(data map[string]any, knownTools map[string]bool) map[string]any {
	t, _ := data["type"].(string)
	if t == "tool_call" || t == "final" {
		return data
	}
	if knownTools[t] {
		args, _ := data["args"].(map[string]any)
		if args == nil {
			args = map[string]any{}
			for k, v := range data {
				if k == "type" || k == "why" {
					continue
				}
				args[k] = v
			}
		}
		why, _ := data["why"].(string)
		if why == "" {
			why = "auto-recovered"
		}
		return map[string]any{"type": "tool_call", "tool": t, "args": args, "why": why}
	}
	if name, ok := data["tool"].(string); ok && knownTools[name] {
		data["type"] = "tool_call"
		if _, hasArgs := data["args"]; !hasArgs {
			args := map[string]any{}
			for k, v := range data {
				if k == "type" || k == "tool" || k == "why" {
					continue
				}
				args[k] = v
			}
			data["args"] = args
		}
		return data
	}
	return data
}

// finalAnswer extracts the user-facing text from a type="final" envelope.
// A final answer that comes out empty — no "answer" key at all, or an empty
// string — is never something to show the user: the web UI rendered a blank
// bubble and Telegram an "(empty answer)" placeholder while the model had
// usually put its reply under "text" or "result". Fall back to the same
// lenient extraction the malformed-envelope path uses.
func finalAnswer(data map[string]any) string {
	if a, ok := data["answer"].(string); ok && a != "" {
		return a
	}
	if a, ok := data["answer"]; ok && a != nil {
		if _, isStr := a.(string); !isStr {
			b, _ := json.MarshalIndent(a, "", "  ")
			return string(b)
		}
	}
	return bestAnswer(data)
}

func bestAnswer(data map[string]any) string {
	for _, k := range []string{"answer", "text", "result"} {
		if v, ok := data[k].(string); ok && v != "" {
			return v
		}
	}
	return "I had trouble processing that request. Please try rephrasing."
}

// truncate cuts s to at most n bytes without splitting a multi-byte rune.
// Truncated results travel to consumers that reject invalid UTF-8 (Telegram,
// JSON encoders), so a plain byte slice is not safe here.
//
// Only a trailing partial rune is trimmed — at most 3 bytes. Trimming until the
// whole prefix validates (the previous approach) emptied the result completely
// whenever the input already carried an invalid byte before the cut, which is
// how binary tool output — shell_command stdout, web_scrape of a non-UTF-8
// page — used to vanish from debug logs and stream events entirely.
func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	t := s[:n]
	for i := 0; i < utf8.UTFMax-1 && len(t) > 0; i++ {
		r, size := utf8.DecodeLastRuneInString(t)
		if r != utf8.RuneError || size > 1 {
			break // complete rune (or a genuine U+FFFD) — nothing to trim
		}
		t = t[:len(t)-1]
	}
	return t
}

func truncateJSON(v any, n int) string {
	b, _ := json.Marshal(v)
	return truncate(string(b), n)
}

func nonempty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// keys returns a map's keys in sorted order. The order is visible: these lists
// go into the "available tools" hint the model gets after calling something that
// does not exist, and into the debug log's tool inventory. Map order made both
// reshuffle on every run for no reason.
func keys[K cmp.Ordered, V any](m map[K]V) []K {
	out := make([]K, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func asFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	}
	return 0
}

func round3(v float64) float64 {
	return float64(int64(v*1000+0.5)) / 1000
}

// toolFollowup returns the user turn appended after each tool result.
// When the result contains an error key the message explicitly forbids the
// LLM from claiming success, preventing hallucinated "I stored it" replies.
func toolFollowup(toolName string, result any) string {
	if m, ok := result.(map[string]any); ok {
		if errMsg, _ := m["error"].(string); errMsg != "" {
			return fmt.Sprintf(
				"Tool %q FAILED with error: %s\n"+
					"You MUST tell the user that this operation failed. "+
					"Do NOT claim it succeeded.",
				toolName, errMsg,
			)
		}
	}
	return `Tool result received. If you now have all the information needed, return type="final". Otherwise call another tool.`
}

// batchCall is one entry in a tool_calls batch.
type batchCall struct {
	ID   string // native tool-call id; empty in envelope mode
	Name string
	Args map[string]any
	Why  string
	Step int
}

// batchResult is the outcome of executing one batchCall.
type batchResult struct {
	Call    batchCall
	Result  any
	Elapsed float64
	Atts    []Attachment
}

// executeBatch runs multiple tool calls. When s.ParallelEnabled is true and
// there is more than one call, they execute concurrently up to s.MaxParallel.
func (s *Service) executeBatch(state *runState, calls []batchCall) []batchResult {
	out := make([]batchResult, len(calls))
	if !s.ParallelEnabled || len(calls) == 1 {
		for i, c := range calls {
			out[i] = s.runOne(state, c)
		}
		return out
	}

	maxP := s.MaxParallel
	if maxP <= 0 {
		maxP = 4
	}
	sem := make(chan struct{}, maxP)
	var wg sync.WaitGroup
	for i, c := range calls {
		wg.Add(1)
		go func(i int, c batchCall) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i] = s.runOne(state, c)
		}(i, c)
	}
	wg.Wait()
	return out
}

// safeExecute runs one tool implementation and turns a panic into an ordinary
// error. Tool bodies handle arbitrary LLM-supplied arguments, so a bad value
// can reach an out-of-range slice or a nil dereference; that panic used to kill
// the whole process. Neither of the two paths a tool runs on is covered by the
// HTTP router's recover middleware: executeBatch spawns a goroutine per call,
// and the gateway starts RunStream on its own goroutine as well — and a panic
// on any goroutine other than the one the middleware wraps is fatal for the
// entire gateway, not just the request. A failed tool must degrade to a tool
// error the model can read, exactly like a returned error.
func safeExecute(ctx context.Context, exec func(context.Context, map[string]any) (any, error), name string, args map[string]any) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("agent: tool %q panicked: %v\n%s", name, r, debug.Stack())
			result = nil
			err = fmt.Errorf("tool %q crashed: %v", name, r)
		}
	}()
	return exec(ctx, args)
}

// runOne executes a single tool/skill call, writes a best-effort audit
// record (covering single, batch and parallel calls), and returns its result.
func (s *Service) runOne(state *runState, c batchCall) batchResult {
	kind := "unknown"
	if _, ok := state.tools[c.Name]; ok {
		if state.skillNames[c.Name] {
			kind = "skill"
		} else {
			kind = "tool"
		}
	}

	entry, ok := state.tools[c.Name]
	var result any
	var execErr error
	var dur time.Duration
	var denied *ApprovalDecision
	if ok && s.needsApproval(c.Name, entry, c.Args) {
		if d := s.awaitApproval(state, c); !d.Approved {
			denied = &d
		}
	}
	if denied != nil {
		execErr = fmt.Errorf("approval denied (%s)", denied.By)
		result = deniedResult(c.Name, *denied)
	} else if ok {
		state.addUsed(c.Name)
		t0 := time.Now()
		r, err := safeExecute(state.ctx, entry.Execute, c.Name, c.Args)
		dur = time.Since(t0)
		if err != nil {
			execErr = err
			result = map[string]any{"error": err.Error(), "tool": c.Name, "args": c.Args}
		} else {
			result = r
		}
	} else {
		result = map[string]any{"error": "Unknown tool/skill: " + c.Name, "available": keys(state.tools)}
	}
	elapsed := dur.Seconds()
	atts, cleaned := ExtractAttachments(c.Name, result)

	var auditArgs, auditResult any = c.Args, cleaned
	if sensitiveSkills[c.Name] {
		auditArgs = map[string]any{"redacted": true}
		auditResult = map[string]any{"redacted": true}
	}
	errMsg := ""
	if execErr != nil {
		errMsg = execErr.Error()
	}
	_ = s.Memory.AddInvocation(memory.AuditRecord{
		SessionID:  state.sid,
		Step:       c.Step,
		Skill:      c.Name,
		Kind:       kind,
		Args:       auditArgs,
		Result:     auditResult,
		ErrorMsg:   errMsg,
		DurationMS: dur.Milliseconds(),
		Why:        c.Why,
	})

	return batchResult{Call: c, Result: cleaned, Elapsed: elapsed, Atts: atts}
}

// maxBatch is the number of calls one tool_calls envelope may contain. The
// system prompt advertises this limit, but nothing stopped the model from
// ignoring it, so a runaway batch could fan out arbitrarily many concurrent
// tool executions (network scans, shell commands) from a single LLM reply.
func (s *Service) maxBatch() int {
	if s.MaxParallel > 0 {
		return s.MaxParallel
	}
	return 4
}

// capBatch enforces maxBatch, returning the kept calls and how many were
// dropped so the caller can tell the model what happened.
func (s *Service) capBatch(calls []batchCall) ([]batchCall, int) {
	limit := s.maxBatch()
	if len(calls) <= limit {
		return calls, 0
	}
	return calls[:limit], len(calls) - limit
}

// parseBatchCalls extracts the calls array from a tool_calls envelope.
func parseBatchCalls(data map[string]any) ([]batchCall, bool) {
	raw, ok := data["calls"]
	if !ok {
		return nil, false
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	out := make([]batchCall, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["tool"].(string)
		if name == "" {
			continue
		}
		args, _ := m["args"].(map[string]any)
		if args == nil {
			args = map[string]any{}
		}
		why, _ := m["why"].(string)
		id, _ := m["id"].(string)
		out = append(out, batchCall{ID: id, Name: name, Args: args, Why: why})
	}
	return out, len(out) > 0
}

// batchFollowup builds the user follow-up message after a parallel batch.
// dropped is the number of calls capBatch discarded for exceeding the batch
// limit; the model is told so it can re-issue them instead of assuming they ran.
func batchFollowup(results []batchResult, dropped int) string {
	var names []string
	for _, r := range results {
		names = append(names, r.Call.Name)
	}
	var sb strings.Builder
	sb.WriteString("Tool results received for: ")
	sb.WriteString(strings.Join(names, ", "))
	sb.WriteString(".\n")
	for _, r := range results {
		sb.WriteString(fmt.Sprintf("- %s: %s\n", r.Call.Name, truncate(fmt.Sprint(r.Result), 200)))
	}
	if dropped > 0 {
		sb.WriteString(fmt.Sprintf(
			"NOTE: %d further call(s) in that batch were NOT executed (batch limit is %d). "+
				"Request them in a following batch if you still need them.\n", dropped, len(results)))
	}
	sb.WriteString(`If you now have all the information needed, return type="final". Otherwise call another tool.`)
	return sb.String()
}

// ExtractAttachments inspects a tool result for binary artifacts (images) and
// returns them as Attachment values.  The original result map is modified
// in-place: the heavy base64 payload is replaced with a short human-readable
// summary so the LLM context doesn't blow up.
func ExtractAttachments(toolName string, result any) ([]Attachment, any) {
	m, ok := result.(map[string]any)
	if !ok {
		return nil, result
	}

	b64, hasB64 := m["image_base64"].(string)
	if !hasB64 || b64 == "" {
		return nil, result
	}

	format, _ := m["image_format"].(string)
	if format == "" {
		format = "png"
	}
	mime := "image/" + format
	filename := toolName + "." + format

	sizeBytes := 0
	if v, ok := m["size_bytes"]; ok {
		sizeBytes = int(asFloat(v))
	}

	att := Attachment{
		Type:     "image",
		Filename: filename,
		MimeType: mime,
		Base64:   b64,
	}

	// Replace the heavy fields with a compact summary for the LLM context.
	delete(m, "image_base64")
	delete(m, "data_uri")
	m["_image_attached"] = true
	if sizeBytes > 0 {
		m["_image_summary"] = fmt.Sprintf("%s image generated (%s, %d bytes) — will be delivered to user as a file", toolName, format, sizeBytes)
	} else {
		m["_image_summary"] = fmt.Sprintf("%s image generated (%s) — will be delivered to user as a file", toolName, format)
	}

	return []Attachment{att}, m
}
