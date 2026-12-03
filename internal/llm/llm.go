// Package llm contains LLM chat client implementations.
//
// Every chat client implements ChatClient.CompleteJSON, which sends a list of
// {role, content} messages and returns the model's raw text response (expected
// to be a JSON object) along with the elapsed wall time in seconds. The agent
// loop is responsible for parsing the JSON.
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// Message is a single chat turn. ToolCalls (on an assistant turn) and
// ToolCallID / Name (on a role="tool" turn) are set only in native
// tool-calling mode; they are not part of the plain JSON form, and each
// client renders them in its own provider's wire shape.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"-"`
	ToolCallID string     `json:"-"`
	Name       string     `json:"-"`
}

// ChatClient is implemented by every LLM backend.
type ChatClient interface {
	CompleteJSON(messages []Message) (raw string, elapsedSec float64, err error)
	Model() string
	BaseURL() string
}

// ContextChatClient is implemented by backends that can abort a completion
// when ctx is cancelled. The agent prefers it over CompleteJSON so a client
// that disconnects stops paying for LLM time.
type ContextChatClient interface {
	CompleteJSONContext(ctx context.Context, messages []Message) (raw string, elapsedSec float64, err error)
}

// Complete calls CompleteJSONContext when c supports it, else CompleteJSON.
func Complete(ctx context.Context, c ChatClient, messages []Message) (string, float64, error) {
	if cc, ok := c.(ContextChatClient); ok {
		return cc.CompleteJSONContext(ctx, messages)
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	return c.CompleteJSON(messages)
}

// Usage is what one completion cost, when the backend reports it: token
// counts, plus — on the opencode relay only — the share of the subscription
// allowance it consumed (usage.opencode.allowance; list_cost is the same
// call at list price). Model is filled in by the client that made the call.
type Usage struct {
	PromptTokens     int64
	CompletionTokens int64
	Allowance        float64
	ListCost         float64
	BillingSource    string // opencode: "go" (subscription) or another tier
	Model            string
}

type usageSinkKey struct{}

// WithUsageSink returns a context whose completions report their token usage
// to fn. The agent uses it to total a run's tokens without every client
// method growing another return value.
func WithUsageSink(ctx context.Context, fn func(Usage)) context.Context {
	return context.WithValue(ctx, usageSinkKey{}, fn)
}

// parseUsage reads the usage from a response body — OpenAI chat completions
// (usage.prompt_tokens / completion_tokens), the Responses API
// (usage.input_tokens / output_tokens), Ollama (prompt_eval_count /
// eval_count) and opencode's usage.opencode block. ok is false when the body
// reports nothing.
func parseUsage(raw []byte) (u Usage, ok bool) {
	var body struct {
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			InputTokens      int64 `json:"input_tokens"`
			OutputTokens     int64 `json:"output_tokens"`
			OpenCode         *struct {
				BillingSource string  `json:"billing_source"`
				ListCost      float64 `json:"list_cost"`
				Allowance     float64 `json:"allowance"`
			} `json:"opencode"`
		} `json:"usage"`
		PromptEvalCount int64 `json:"prompt_eval_count"`
		EvalCount       int64 `json:"eval_count"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return Usage{}, false
	}
	u = Usage{
		PromptTokens:     body.Usage.PromptTokens + body.Usage.InputTokens + body.PromptEvalCount,
		CompletionTokens: body.Usage.CompletionTokens + body.Usage.OutputTokens + body.EvalCount,
	}
	if oc := body.Usage.OpenCode; oc != nil {
		u.Allowance, u.ListCost, u.BillingSource = oc.Allowance, oc.ListCost, oc.BillingSource
	}
	return u, u.PromptTokens > 0 || u.CompletionTokens > 0 || u.Allowance > 0 || u.ListCost > 0
}

// reportUsage parses raw's usage and hands it to ctx's sink, if it has one,
// and to rec (the client's process-wide recorder), if set.
func reportUsage(ctx context.Context, raw []byte, model string, rec func(Usage)) {
	fn, _ := ctx.Value(usageSinkKey{}).(func(Usage))
	if fn == nil && rec == nil {
		return
	}
	u, ok := parseUsage(raw)
	if !ok {
		return
	}
	u.Model = model
	if fn != nil {
		fn(u)
	}
	if rec != nil {
		rec(u)
	}
}

// CallStatus is the outcome of a client's most recent completion.
type CallStatus struct {
	At    time.Time
	OK    bool
	Error string
}

// StatusReporter is implemented by clients that remember their last call, so
// /health can say whether the model works without spending a request on it.
type StatusReporter interface {
	LastCall() (CallStatus, bool)
}

// UsageRecording is implemented by clients that can report every
// completion's usage to one process-wide recorder (the usage ledger behind
// the subscription-window percentages), not only to a per-run sink.
type UsageRecording interface {
	SetUsageRecorder(fn func(Usage))
}

// callTracker holds a client's usage recorder and last-call status. Embedded
// in the chat clients; safe for concurrent use.
type callTracker struct {
	mu       sync.Mutex
	recorder func(Usage)
	last     CallStatus
	hasLast  bool
}

// SetUsageRecorder installs fn as the recorder for every later completion.
func (t *callTracker) SetUsageRecorder(fn func(Usage)) {
	t.mu.Lock()
	t.recorder = fn
	t.mu.Unlock()
}

func (t *callTracker) usageRecorder() func(Usage) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.recorder
}

// LastCall returns the most recent completion's outcome; ok is false before
// the first one.
func (t *callTracker) LastCall() (CallStatus, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.last, t.hasLast
}

// noteCall records a completion's outcome. A call the caller cancelled says
// nothing about the model, so it leaves the previous status in place.
func (t *callTracker) noteCall(ctx context.Context, err error) {
	if err != nil && ctx.Err() != nil {
		return
	}
	st := CallStatus{At: time.Now(), OK: err == nil}
	if err != nil {
		st.Error = truncate(err.Error(), 300)
	}
	t.mu.Lock()
	t.last, t.hasLast = st, true
	t.mu.Unlock()
}

// ModelSetter is implemented by clients whose model can change at runtime
// (the Telegram /model command).
type ModelSetter interface {
	SetModel(model string) error
}

// SetModel switches c's model, when c supports it.
func SetModel(c ChatClient, model string) error {
	ms, ok := c.(ModelSetter)
	if !ok {
		return fmt.Errorf("%T cannot switch models at runtime", c)
	}
	return ms.SetModel(model)
}

// ModelLister is implemented by clients that can list the models their
// provider serves.
type ModelLister interface {
	ListModels(ctx context.Context) ([]string, error)
}

// ReportUsageForTest hands u to ctx's usage sink, as a completion would. For
// tests of code that consumes usage (the agent's run cost) with fake clients.
func ReportUsageForTest(ctx context.Context, u Usage) {
	if fn, _ := ctx.Value(usageSinkKey{}).(func(Usage)); fn != nil {
		fn(u)
	}
}
