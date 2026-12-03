package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nexusriot/omegagrid-agent-go/internal/llm"
	"github.com/nexusriot/omegagrid-agent-go/internal/memory"
)

func TestRunTraceRecorded(t *testing.T) {
	rec := &recordingSkill{result: "ok"}
	svc := newMinimalService(t, &mockLLM{responses: []string{
		`{"type":"tool_call","tool":"probe","args":{"x":"a"}}`,
		`{"type":"final","answer":"done"}`,
	}})
	svc.NativeSkills = map[string]Skill{"probe": rec.native("probe")}
	res, err := svc.Run(RunRequest{Query: "check a", MaxSteps: 4})
	if err != nil {
		t.Fatal(err)
	}
	runs, total, err := svc.Memory.ListRuns(memory.RunFilter{})
	if err != nil || total != 1 {
		t.Fatalf("runs=%d err=%v", total, err)
	}
	r := runs[0]
	if r.SessionID != res.SessionID || r.Outcome != "final" || r.Steps != 2 || r.LLMCalls != 2 ||
		r.Query != "check a" || len(r.Used) != 1 || r.Used[0] != "probe" || r.Retrieval != "off" {
		t.Fatalf("trace %+v", r)
	}
	byTool, n, _ := svc.Memory.ListRuns(memory.RunFilter{Tool: "probe"})
	if n != 1 || len(byTool) != 1 {
		t.Fatalf("tool filter: %d", n)
	}
	if _, n, _ := svc.Memory.ListRuns(memory.RunFilter{Tool: "prob"}); n != 0 {
		t.Fatal("tool filter matched a prefix")
	}
}

func TestRunTraceStreamOutcomes(t *testing.T) {
	svc := newMinimalService(t, &mockLLM{responses: []string{
		`{"type":"tool_call","tool":"nope","args":{}}`,
		`{"type":"tool_call","tool":"nope","args":{}}`,
	}})
	out := make(chan Event, 32)
	go svc.RunStream(context.Background(), RunRequest{Query: "loop", MaxSteps: 2}, out)
	collectEvents(out)
	runs, _, _ := svc.Memory.ListRuns(memory.RunFilter{})
	if len(runs) != 1 || runs[0].Outcome != "max_steps" || runs[0].Steps != 2 {
		t.Fatalf("runs %+v", runs)
	}
	// An unknown tool is not "used".
	if len(runs[0].Used) != 0 {
		t.Fatalf("used %v", runs[0].Used)
	}
}

func TestRunTraceCancelledStream(t *testing.T) {
	svc := newMinimalService(t, &mockLLM{responses: []string{`{"type":"final","answer":"x"}`}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := make(chan Event) // unbuffered: nobody reads, so the run stops at once
	svc.RunStream(ctx, RunRequest{Query: "gone", MaxSteps: 2}, out)
	runs, _, _ := svc.Memory.ListRuns(memory.RunFilter{})
	if len(runs) != 1 || runs[0].Outcome != "cancelled" {
		t.Fatalf("runs %+v", runs)
	}
}

// failingLLM always errors, standing in for a primary provider that is down.
type failingLLM struct{}

func (failingLLM) CompleteJSON([]llm.Message) (string, float64, error) {
	return "", 0, errors.New("status 503")
}
func (failingLLM) Model() string   { return "kimi" }
func (failingLLM) BaseURL() string { return "" }

// A run answered by the fallback model says so in its meta and trace.
func TestRunRecordsFallbackModel(t *testing.T) {
	chat := llm.NewFallbackChat(failingLLM{}, time.Minute, &mockLLM{responses: []string{`{"type":"final","answer":"hi"}`}})
	svc := newMinimalService(t, chat)
	svc.ToolMode = "envelope"
	res, err := svc.Run(RunRequest{Query: "hello", MaxSteps: 3})
	if err != nil {
		t.Fatal(err)
	}
	if res.Meta["model"] != "mock-llm" || res.Meta["model_fallback"] != true {
		t.Fatalf("meta = %v", res.Meta)
	}
	runs, _, _ := svc.Memory.ListRuns(memory.RunFilter{})
	if len(runs) != 1 || runs[0].Model != "mock-llm" {
		t.Fatalf("runs = %+v", runs)
	}

	// A run the primary answers carries no fallback marker.
	plain := newMinimalService(t, &mockLLM{})
	res, _ = plain.Run(RunRequest{Query: "hello", MaxSteps: 3})
	if _, ok := res.Meta["model_fallback"]; ok || res.Meta["model"] != "mock-llm" {
		t.Fatalf("primary meta = %v", res.Meta)
	}
}

// primaryTools is a primary that supports native tools but is down.
type primaryTools struct{ failingLLM }

func (primaryTools) CompleteTools(context.Context, []llm.Message, []llm.ToolSpec) (llm.Completion, error) {
	return llm.Completion{}, errors.New("status 503")
}

// A fallback without native tools switches only the current run to the JSON
// envelope; the process keeps native mode for when the primary returns.
func TestToollessFallbackDoesNotLatchEnvelope(t *testing.T) {
	chat := llm.NewFallbackChat(primaryTools{}, time.Minute, &mockLLM{responses: []string{`{"type":"final","answer":"hi"}`}})
	svc := newMinimalService(t, chat)
	res, err := svc.Run(RunRequest{Query: "hello", MaxSteps: 3})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "hi" || res.Meta["tool_mode"] != "envelope" {
		t.Fatalf("answer %q meta %v", res.Answer, res.Meta)
	}
	if svc.nativeOff.Load() {
		t.Fatal("the fallback's missing tools latched the whole process to the envelope")
	}
}

// usageLLM answers like the opencode relay: final answer, with usage.
type usageLLM struct{ allowance float64 }

func (u usageLLM) CompleteJSONContext(ctx context.Context, _ []llm.Message) (string, float64, error) {
	llm.ReportUsageForTest(ctx, llm.Usage{PromptTokens: 100, CompletionTokens: 20, Allowance: u.allowance})
	return `{"type":"final","answer":"hi"}`, 0, nil
}
func (u usageLLM) CompleteJSON(m []llm.Message) (string, float64, error) {
	return u.CompleteJSONContext(context.Background(), m)
}
func (usageLLM) Model() string   { return "kimi" }
func (usageLLM) BaseURL() string { return "" }

func TestRunMetaCost(t *testing.T) {
	svc := newMinimalService(t, usageLLM{allowance: 0.5})
	svc.ToolMode = "envelope"
	svc.Limit5H = 10
	res, err := svc.Run(RunRequest{Query: "hello", MaxSteps: 3})
	if err != nil {
		t.Fatal(err)
	}
	c, ok := res.Meta["cost"].(map[string]any)
	if !ok || c["prompt_tokens"] != int64(100) || c["completion_tokens"] != int64(20) || c["allowance"] != 0.5 || c["percent_5h"] != 5.0 {
		t.Fatalf("cost = %v", res.Meta["cost"])
	}
	// No cap: allowance without a percentage; no allowance: tokens only.
	svc = newMinimalService(t, usageLLM{allowance: 0.5})
	svc.ToolMode = "envelope"
	res, _ = svc.Run(RunRequest{Query: "hello", MaxSteps: 3})
	if c := res.Meta["cost"].(map[string]any); c["percent_5h"] != nil || c["allowance"] != 0.5 {
		t.Fatalf("uncapped cost = %v", c)
	}
	svc = newMinimalService(t, usageLLM{})
	svc.ToolMode = "envelope"
	res, _ = svc.Run(RunRequest{Query: "hello", MaxSteps: 3})
	if c := res.Meta["cost"].(map[string]any); c["allowance"] != nil || c["prompt_tokens"] != int64(100) {
		t.Fatalf("token-only cost = %v", c)
	}
	// A backend that reports nothing leaves cost out.
	res, _ = newMinimalService(t, &mockLLM{}).Run(RunRequest{Query: "hello", MaxSteps: 3})
	if _, ok := res.Meta["cost"]; ok {
		t.Fatalf("cost without usage: %v", res.Meta["cost"])
	}
}
