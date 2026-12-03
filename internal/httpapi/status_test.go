package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/nexusriot/omegagrid-agent-go/internal/config"
	"github.com/nexusriot/omegagrid-agent-go/internal/llm"
	"github.com/nexusriot/omegagrid-agent-go/internal/memory"
)

// /api/status sums the opencode allowance the chat client reported into the
// subscription windows and reports the model's last call.
func TestStatusReportsWindowsAndLastCall(t *testing.T) {
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"embeddings":[[0.1,0.2,0.3]]}`))
	}))
	defer ollama.Close()
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}],"usage":{"prompt_tokens":89,"completion_tokens":1,"opencode":{"billing_source":"go","allowance":3}}}`))
	}))
	defer relay.Close()

	dir := t.TempDir()
	cfg := config.Config{
		DataDir: dir, Provider: "opencode",
		AgentDB: filepath.Join(dir, "agent.sqlite3"), VectorDir: filepath.Join(dir, "chromem"), VectorCollection: "test",
		EmbedProvider: "ollama", OllamaURL: ollama.URL, OllamaEmbedModel: "e", OllamaTimeoutSec: 2,
		DedupDistance: 0.05, AuditMaxBlobBytes: 65536,
		OpenCodeLimit5H: 12, OpenCodeLimitWeekly: 30, // monthly cap left unknown
		APIToken: "secret",
	}
	mem, err := memory.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mem.Close() })
	chat := llm.NewOpenCodeChat("k", relay.URL, "kimi-k3", "", nil, 5)
	chat.SetUsageRecorder(func(u llm.Usage) {
		_ = mem.AddLLMUsage(memory.LLMUsage{Model: u.Model, Allowance: u.Allowance, PromptTokens: u.PromptTokens})
	})
	d := Deps{Cfg: cfg, Memory: mem, Chat: chat}
	h := NewRouter(d)

	get := func(auth bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/api/status", nil)
		if auth {
			r.Header.Set("Authorization", "Bearer secret")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := get(false); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/status: %d, want 401", w.Code)
	}

	var before struct {
		Chat chatStatus `json:"chat"`
	}
	_ = json.Unmarshal(get(true).Body.Bytes(), &before)
	if before.Chat.State != "unknown" || before.Chat.Model != "kimi-k3" {
		t.Fatalf("before any call: %+v", before.Chat)
	}

	if _, _, err := chat.CompleteJSONContext(context.Background(), []llm.Message{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	w := get(true)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var out struct {
		Chat  chatStatus `json:"chat"`
		Usage struct {
			Metered bool          `json:"metered"`
			Windows []usageWindow `json:"windows"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Chat.State != "ok" {
		t.Fatalf("chat after call: %+v", out.Chat)
	}
	if !out.Usage.Metered || len(out.Usage.Windows) != 3 {
		t.Fatalf("usage: %+v", out.Usage)
	}
	want := map[string]struct {
		pct      float64
		hasLimit bool
	}{"5h": {25, true}, "weekly": {10, true}, "monthly": {0, false}}
	for _, win := range out.Usage.Windows {
		exp := want[win.Name]
		if win.Used != 3 || win.Calls != 1 || win.HasLimit != exp.hasLimit || math.Abs(win.Percent-exp.pct) > 1e-9 {
			t.Errorf("%s: %+v, want used 3, percent %v, has_limit %v", win.Name, win, exp.pct, exp.hasLimit)
		}
	}
}

// plainChat is a ChatClient without the optional status interface.
type plainChat struct{}

func (plainChat) CompleteJSON([]llm.Message) (string, float64, error) { return "{}", 0, nil }
func (plainChat) Model() string                                       { return "llama3" }
func (plainChat) BaseURL() string                                     { return "http://ollama" }

// Providers without an allowance get call/token counts and no percentage;
// a client that cannot report its last call shows as unknown.
func TestStatusUnmeteredProvider(t *testing.T) {
	d := newTestDeps(t) // provider ollama, embeddings unreachable
	d.Chat = plainChat{}
	d.Cfg.OpenCodeLimit5H = 10 // ignored: nothing meters allowance here
	_ = d.Memory.AddLLMUsage(memory.LLMUsage{Model: "llama3", PromptTokens: 100, CompletionTokens: 20})

	code, out := doJSON(t, NewRouter(d), "GET", "/api/status", "")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if out["ok"] != false || out["embed_error"] == nil {
		t.Errorf("embeddings are down but ok=%v embed_error=%v", out["ok"], out["embed_error"])
	}
	chat := out["chat"].(map[string]any)
	if chat["state"] != "unknown" || chat["model"] != "llama3" {
		t.Errorf("chat = %v", chat)
	}
	usage := out["usage"].(map[string]any)
	if usage["metered"] != false {
		t.Errorf("ollama reported as metered: %v", usage)
	}
	w0 := usage["windows"].([]any)[0].(map[string]any)
	if w0["calls"] != float64(1) || w0["tokens"] != float64(120) {
		t.Errorf("5h window = %v, want 1 call / 120 tokens", w0)
	}
}

// A broken ledger must not take the status endpoint down with it.
func TestStatusReportsUsageError(t *testing.T) {
	d := newTestDeps(t)
	d.Chat = plainChat{}
	_ = d.Memory.Close()
	code, out := doJSON(t, NewRouter(d), "GET", "/api/status", "")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if out["usage_error"] == nil || out["usage"] != nil {
		t.Fatalf("closed ledger: usage=%v usage_error=%v", out["usage"], out["usage_error"])
	}
}

// downChat always fails, standing in for a primary provider that is down.
type downChat struct{ plainChat }

func (downChat) CompleteJSON([]llm.Message) (string, float64, error) {
	return "", 0, errors.New("status 503")
}
func (downChat) Model() string { return "kimi-k3" }

func TestStatusReportsFallback(t *testing.T) {
	d := newTestDeps(t)
	f := llm.NewFallbackChat(downChat{}, time.Minute, plainChat{})
	d.Chat = f
	h := NewRouter(d)

	_, out := doJSON(t, h, "GET", "/api/status", "")
	fb := out["fallback"].(map[string]any)
	chain := fb["chain"].([]any)
	if fb["serving"] != "kimi-k3" || fb["active"] != false || fb["served"] != float64(0) || len(chain) != 2 ||
		chain[1].(map[string]any)["model"] != "llama3" || chain[1].(map[string]any)["role"] != "fallback" {
		t.Fatalf("standby fallback = %v", fb)
	}
	if out["chat"].(map[string]any)["model"] != "kimi-k3" {
		t.Fatalf("chat = %v", out["chat"])
	}

	if _, _, err := f.CompleteJSON([]llm.Message{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	_, out = doJSON(t, h, "GET", "/api/status", "")
	fb = out["fallback"].(map[string]any)
	primary := fb["chain"].([]any)[0].(map[string]any)
	if fb["active"] != true || fb["serving"] != "llama3" || fb["served"] != float64(1) ||
		primary["cooling"] != true || primary["reason"] != "status 503" {
		t.Fatalf("active fallback = %v", fb)
	}
	if u := primary["until_s"].(float64); u <= 0 || u > 60 {
		t.Fatalf("until_s = %v", u)
	}
	if fb["last_ago_s"] == nil {
		t.Fatalf("last_ago_s missing: %v", fb)
	}
	// The main-model line keeps naming the primary while the fallback serves.
	if out["chat"].(map[string]any)["model"] != "kimi-k3" {
		t.Fatalf("chat during fallback = %v", out["chat"])
	}

	// Without a fallback the key is absent.
	d.Chat = plainChat{}
	if _, out := doJSON(t, NewRouter(d), "GET", "/api/status", ""); out["fallback"] != nil {
		t.Fatalf("fallback reported without one: %v", out["fallback"])
	}
}
