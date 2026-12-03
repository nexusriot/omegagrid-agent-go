package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestReportUsageShapes(t *testing.T) {
	cases := map[string]Usage{
		`{"usage":{"prompt_tokens":12,"completion_tokens":3}}`:   {PromptTokens: 12, CompletionTokens: 3},
		`{"usage":{"input_tokens":40,"output_tokens":9}}`:        {PromptTokens: 40, CompletionTokens: 9},
		`{"prompt_eval_count":100,"eval_count":20,"message":{}}`: {PromptTokens: 100, CompletionTokens: 20},
		// Verbatim shape from the opencode Go relay.
		`{"usage":{"prompt_tokens":89,"completion_tokens":1,"cost":0,"opencode":{"billing_source":"go","list_cost":0.000282,"allowance":0.001128,"tokens":{"input":89}}}}`: {
			PromptTokens: 89, CompletionTokens: 1, Allowance: 0.001128, ListCost: 0.000282, BillingSource: "go", Model: "m"},
		`{"choices":[]}`: {},
		`not json`:       {},
	}
	for body, want := range cases {
		var got Usage
		ctx := WithUsageSink(context.Background(), func(u Usage) { got = u })
		reportUsage(ctx, []byte(body), "m", nil)
		if want != (Usage{}) && want.Model == "" {
			want.Model = "m"
		}
		if got != want {
			t.Errorf("%s: got %+v want %+v", body, got, want)
		}
	}
	reportUsage(context.Background(), []byte(`{"usage":{"prompt_tokens":1}}`), "m", nil) // no sink: no panic
}

func TestOpenAIReportsUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}],"usage":{"prompt_tokens":7,"completion_tokens":2}}`))
	}))
	defer srv.Close()
	c := NewOpenAIChat("k", srv.URL, "m", "", "", nil, 5)
	var got Usage
	ctx := WithUsageSink(context.Background(), func(u Usage) { got = u })
	if _, _, err := c.CompleteJSONContext(ctx, []Message{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if got != (Usage{PromptTokens: 7, CompletionTokens: 2, Model: "m"}) {
		t.Fatalf("usage %+v", got)
	}
}

// The process-wide recorder sees every completion — with or without a
// per-run sink — and the client remembers whether its last call worked.
func TestRecorderAndLastCall(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"Invalid credential"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}],"usage":{"prompt_tokens":5,"completion_tokens":1,"opencode":{"billing_source":"go","allowance":0.5}}}`))
	}))
	defer srv.Close()
	c := NewOpenCodeChat("k", srv.URL, "kimi", "", nil, 5)
	if _, ok := c.LastCall(); ok {
		t.Fatal("LastCall before any call")
	}
	var recorded []Usage
	c.SetUsageRecorder(func(u Usage) { recorded = append(recorded, u) })

	if _, _, err := c.CompleteJSONContext(context.Background(), []Message{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if len(recorded) != 1 || recorded[0].Allowance != 0.5 || recorded[0].Model != "kimi" || recorded[0].BillingSource != "go" {
		t.Fatalf("recorded %+v", recorded)
	}
	if st, ok := c.LastCall(); !ok || !st.OK {
		t.Fatalf("last call after success: %+v %v", st, ok)
	}

	fail.Store(true)
	if _, _, err := c.CompleteJSONContext(context.Background(), []Message{{Role: "user", Content: "hi"}}); err == nil {
		t.Fatal("want error on 401")
	}
	st, _ := c.LastCall()
	if st.OK || !strings.Contains(st.Error, "Invalid credential") {
		t.Fatalf("last call after 401: %+v", st)
	}
	if len(recorded) != 1 {
		t.Fatalf("failed call was recorded: %+v", recorded)
	}

	// A call the caller cancelled says nothing about the model.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _ = c.CompleteJSONContext(ctx, []Message{{Role: "user", Content: "hi"}})
	if st2, _ := c.LastCall(); st2 != st {
		t.Fatalf("cancelled call overwrote status: %+v", st2)
	}
}

// Ollama records its last call (an HTTP error counts as a failure) and
// reports usage to the recorder like the OpenAI-compatible clients do.
func TestOllamaRecorderAndLastCall(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`model not loaded`))
			return
		}
		_, _ = w.Write([]byte(`{"message":{"content":"{}"},"prompt_eval_count":11,"eval_count":4}`))
	}))
	defer srv.Close()
	c := NewOllamaChat(srv.URL, "llama", 5)
	var recorded []Usage
	c.SetUsageRecorder(func(u Usage) { recorded = append(recorded, u) })

	if _, _, err := c.CompleteJSON([]Message{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if len(recorded) != 1 || recorded[0] != (Usage{PromptTokens: 11, CompletionTokens: 4, Model: "llama"}) {
		t.Fatalf("recorded %+v", recorded)
	}
	if st, ok := c.LastCall(); !ok || !st.OK {
		t.Fatalf("last call after success: %+v %v", st, ok)
	}

	fail.Store(true)
	if _, _, err := c.CompleteJSON([]Message{{Role: "user", Content: "hi"}}); err == nil {
		t.Fatal("want error on 500")
	}
	st, _ := c.LastCall()
	if st.OK || !strings.Contains(st.Error, "500") || !strings.Contains(st.Error, "model not loaded") {
		t.Fatalf("last call after 500: %+v", st)
	}
	if len(recorded) != 1 {
		t.Fatalf("failed call was recorded: %+v", recorded)
	}
}

// Both clients advertise the optional interfaces the gateway type-asserts on.
func TestClientsImplementStatusInterfaces(t *testing.T) {
	for _, c := range []ChatClient{NewOllamaChat("http://x", "m", 1), NewOpenAIChat("k", "http://x", "m", "", "", nil, 1)} {
		if _, ok := c.(StatusReporter); !ok {
			t.Errorf("%T is not a StatusReporter", c)
		}
		if _, ok := c.(UsageRecording); !ok {
			t.Errorf("%T is not UsageRecording", c)
		}
	}
}

func TestOllamaSetAndListModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			_, _ = w.Write([]byte(`{"models":[{"name":"qwen3:8b"},{"name":"llama3:latest"}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c := NewOllamaChat(srv.URL, "llama3:latest", 5)
	names, err := c.ListModels(context.Background())
	if err != nil || strings.Join(names, ",") != "qwen3:8b,llama3:latest" {
		t.Fatalf("names %v err %v", names, err)
	}
	if err := SetModel(c, "qwen3:8b"); err != nil || c.Model() != "qwen3:8b" {
		t.Fatalf("SetModel: %v %s", err, c.Model())
	}
	if err := c.SetModel(""); err == nil {
		t.Fatal("empty model accepted")
	}
	bad := NewOllamaChat(srv.URL+"/nope", "m", 5)
	if _, err := bad.ListModels(context.Background()); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("404 list: %v", err)
	}
}
