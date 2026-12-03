//go:build e2e

package e2e

// End-to-end coverage for the fallback chain, runtime model switching,
// /api/status usage, per-run cost meta, workspace uploads, speech-to-text and
// the scheduler's quota guard. The gateway is configured (compose / host
// mode) with FALLBACK_PROVIDER=ollama, FALLBACK_CHAT_MODEL=e2e-fallback,
// FALLBACK_COOLDOWN_SEC=0 and STT_BASE_URL pointing at mockllm; the locked
// gateway additionally has OPENCODE_LIMIT_5H=10 and
// SCHEDULER_QUOTA_GUARD_PCT=50.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"
)

// scriptFull loads the mock with failing models and a per-reply allowance.
func scriptFull(t *testing.T, failModels []string, allowance float64, replies ...string) {
	t.Helper()
	status, body := req(t, "POST", mockURL()+"/__control/script", map[string]any{
		"replies": replies, "fail_models": failModels, "allowance": allowance,
	})
	mustOK(t, status, body, "script mockllm")
}

// mockChatModels lists the model of every chat request since the last script.
func mockChatModels(t *testing.T) []string {
	t.Helper()
	status, body := req(t, "GET", mockURL()+"/__control/requests", nil)
	mustOK(t, status, body, "read mock requests")
	chats, _ := body["chats"].([]any)
	out := make([]string, 0, len(chats))
	for _, c := range chats {
		cm, _ := c.(map[string]any)
		m, _ := cm["model"].(string)
		out = append(out, m)
	}
	return out
}

// upload POSTs one multipart file (plus fields) and decodes the JSON reply.
func upload(t *testing.T, url, filename string, data []byte, fields map[string]string) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(data)
	_ = mw.Close()
	httpReq, err := http.NewRequest(http.MethodPost, url, &buf)
	if err != nil {
		t.Fatal(err)
	}
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := client.Do(httpReq)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func statusFallback(t *testing.T, base string) map[string]any {
	t.Helper()
	status, body := req(t, "GET", base+"/api/status", nil)
	mustOK(t, status, body, "status")
	fb, _ := body["fallback"].(map[string]any)
	if fb == nil {
		t.Fatalf("/api/status has no fallback block: %v", body)
	}
	return fb
}

// The primary model failing is invisible to the caller: the chain answers
// with the fallback, says so in meta, and /api/status counts it.
func TestFallbackChainServesWhenPrimaryFails(t *testing.T) {
	before, _ := statusFallback(t, baseURL())["served"].(float64)

	scriptFull(t, []string{"e2e-model"}, 0, "Fallback says hi.")
	status, body := req(t, "POST", baseURL()+"/api/query", map[string]any{"query": "hello " + unique(t)})
	mustOK(t, status, body, "query with failing primary")
	if body["answer"] != "Fallback says hi." {
		t.Fatalf("answer = %v", body["answer"])
	}
	meta := metaOf(t, body)
	if meta["model_fallback"] != true || meta["model"] != "e2e-fallback" {
		t.Fatalf("meta = %v", meta)
	}
	models := mockChatModels(t)
	if len(models) < 2 || models[0] != "e2e-model" || models[1] != "e2e-fallback" {
		t.Fatalf("chat calls went to %v, want e2e-model (503) then e2e-fallback", models)
	}

	fb := statusFallback(t, baseURL())
	if served, _ := fb["served"].(float64); served < before+1 {
		t.Fatalf("fallback served %v, before %v", served, before)
	}
	chain, _ := fb["chain"].([]any)
	if len(chain) != 2 {
		t.Fatalf("chain = %v", chain)
	}
	if first, _ := chain[0].(map[string]any); first["model"] != "e2e-model" || first["role"] != "primary" {
		t.Fatalf("chain[0] = %v", first)
	}

	// The primary recovers: with FALLBACK_COOLDOWN_SEC=0 the next call is its.
	scriptFull(t, nil, 0, "Primary is back.")
	status, body = req(t, "POST", baseURL()+"/api/query", map[string]any{"query": "again " + unique(t)})
	mustOK(t, status, body, "query after recovery")
	if meta := metaOf(t, body); meta["model_fallback"] == true || body["answer"] != "Primary is back." {
		t.Fatalf("after recovery: answer %v meta %v", body["answer"], meta)
	}
	if models := mockChatModels(t); len(models) == 0 || models[0] != "e2e-model" {
		t.Fatalf("after recovery the chat went to %v", models)
	}

	// Every tier failing is an error, not a silent empty answer.
	scriptFull(t, []string{"e2e-model", "e2e-fallback"}, 0)
	status, body = req(t, "POST", baseURL()+"/api/query", map[string]any{"query": "doomed " + unique(t)})
	if status == http.StatusOK && body["error"] == nil {
		t.Fatalf("outage answered as if fine: %d %v", status, body)
	}
	// The client gets a generic error; the cause is on /api/status.
	status, body = req(t, "GET", baseURL()+"/api/status", nil)
	mustOK(t, status, body, "status after outage")
	if chat, _ := body["chat"].(map[string]any); chat["state"] != "error" || !strings.Contains(fmt.Sprint(chat["error"]), "503") {
		t.Fatalf("chat status after outage = %v", chat)
	}
	scriptFull(t, nil, 0)
}

// GET/POST /api/model: list the provider's models, switch the primary at
// runtime, refuse unknown names, and pin / release the fallback chain.
func TestModelSwitchingAtRuntime(t *testing.T) {
	status, body := req(t, "GET", baseURL()+"/api/model?list=1", nil)
	mustOK(t, status, body, "get model")
	if body["primary"] != "e2e-model" || body["provider"] != "ollama" {
		t.Fatalf("model = %v", body)
	}
	if chain := fmt.Sprint(body["chain"]); !strings.Contains(chain, "e2e-fallback") {
		t.Fatalf("chain = %v", body["chain"])
	}
	if avail := fmt.Sprint(body["available"]); !strings.Contains(avail, "e2e-alt") {
		t.Fatalf("available = %v (mockllm /api/tags)", body["available"])
	}
	t.Cleanup(func() {
		req(t, "POST", baseURL()+"/api/model", map[string]any{"fallback": "off"})
		req(t, "POST", baseURL()+"/api/model", map[string]any{"model": "e2e-model"})
	})

	status, body = req(t, "POST", baseURL()+"/api/model", map[string]any{"model": "no-such-model"})
	if status != http.StatusBadRequest || !strings.Contains(fmt.Sprint(body), "e2e-alt") {
		t.Fatalf("unknown model: %d %v", status, body)
	}

	status, body = req(t, "POST", baseURL()+"/api/model", map[string]any{"model": "e2e-alt"})
	mustOK(t, status, body, "switch model")
	if body["primary"] != "e2e-alt" {
		t.Fatalf("after switch = %v", body)
	}
	scriptFull(t, nil, 0, "Alt model answering.")
	status, body = req(t, "POST", baseURL()+"/api/query", map[string]any{"query": "who are you " + unique(t)})
	mustOK(t, status, body, "query on switched model")
	if models := mockChatModels(t); len(models) == 0 || models[0] != "e2e-alt" {
		t.Fatalf("switched model not used: %v", models)
	}

	status, body = req(t, "POST", baseURL()+"/api/model", map[string]any{"fallback": "on"})
	mustOK(t, status, body, "pin fallback")
	if body["forced"] != true || body["serving"] != "e2e-fallback" {
		t.Fatalf("pinned = %v", body)
	}
	scriptFull(t, nil, 0, "Pinned fallback answering.")
	status, body = req(t, "POST", baseURL()+"/api/query", map[string]any{"query": "pinned " + unique(t)})
	mustOK(t, status, body, "query while pinned")
	if models := mockChatModels(t); len(models) == 0 || models[0] != "e2e-fallback" {
		t.Fatalf("pinned run went to %v", models)
	}
	if fb := statusFallback(t, baseURL()); fb["forced"] != true {
		t.Fatalf("status while pinned = %v", fb)
	}

	status, body = req(t, "POST", baseURL()+"/api/model", map[string]any{"fallback": "off"})
	mustOK(t, status, body, "release fallback")
	if body["forced"] == true {
		t.Fatalf("still pinned: %v", body)
	}
	if status, body = req(t, "POST", baseURL()+"/api/model", map[string]any{"fallback": "sideways"}); status != http.StatusBadRequest {
		t.Fatalf("bad fallback value: %d %v", status, body)
	}
}

// Every run carries meta.cost, and /api/status sums the ledger the runs wrote.
func TestRunCostAndUsageStatus(t *testing.T) {
	scriptFull(t, nil, 0.25, "Costed answer.")
	status, body := req(t, "POST", baseURL()+"/api/query", map[string]any{"query": "cost me " + unique(t)})
	mustOK(t, status, body, "query")
	cost, _ := metaOf(t, body)["cost"].(map[string]any)
	if cost == nil {
		t.Fatalf("no meta.cost: %v", metaOf(t, body))
	}
	if p, _ := cost["prompt_tokens"].(float64); p < 100 {
		t.Fatalf("prompt_tokens = %v (mockllm reports 100 per call)", cost["prompt_tokens"])
	}
	if a, _ := cost["allowance"].(float64); a < 0.25 {
		t.Fatalf("allowance = %v", cost["allowance"])
	}
	if _, ok := cost["percent_5h"]; ok {
		t.Fatalf("percent_5h without OPENCODE_LIMIT_5H: %v", cost)
	}

	status, body = req(t, "GET", baseURL()+"/api/status", nil)
	mustOK(t, status, body, "status")
	usage, _ := body["usage"].(map[string]any)
	windows, _ := usage["windows"].([]any)
	if len(windows) != 3 || usage["metered"] != false {
		t.Fatalf("usage = %v", usage)
	}
	w5, _ := windows[0].(map[string]any)
	if w5["name"] != "5h" {
		t.Fatalf("first window = %v", w5)
	}
	if calls, _ := w5["calls"].(float64); calls < 1 {
		t.Fatalf("5h calls = %v", w5)
	}
	if tok, _ := w5["tokens"].(float64); tok < 120 {
		t.Fatalf("5h tokens = %v", w5)
	}
	if used, _ := w5["used"].(float64); used < 0.25 {
		t.Fatalf("5h used = %v", w5)
	}
	chat, _ := body["chat"].(map[string]any)
	if chat["state"] != "ok" || chat["model"] != "e2e-model" {
		t.Fatalf("chat = %v", chat)
	}
	scriptFull(t, nil, 0)
}

// POST /api/files lands in the workspace, where the agent's file skills read
// it; paths are sanitised; POST /api/transcribe goes through STT_BASE_URL.
func TestUploadAndTranscribe(t *testing.T) {
	content := "uploaded via e2e " + unique(t)
	status, body := upload(t, baseURL()+"/api/files", "../../notes report.txt", []byte(content),
		map[string]string{"dir": "telegram/../../42"})
	mustOK(t, status, body, "upload")
	path, _ := body["path"].(string)
	if !strings.HasPrefix(path, "uploads/telegram/42/") || !strings.HasSuffix(path, "-notes_report.txt") || strings.Contains(path, "..") {
		t.Fatalf("path = %q", path)
	}
	status, body = req(t, "POST", baseURL()+"/api/skills/file_read/invoke", map[string]any{"args": map[string]any{"path": path}})
	mustOK(t, status, body, "file_read the upload")
	if !strings.Contains(fmt.Sprint(body["result"]), content) {
		t.Fatalf("file_read = %v", body)
	}

	if status, raw := reqRaw(t, "POST", baseURL()+"/api/files", map[string]any{"not": "multipart"}); status != http.StatusBadRequest {
		t.Fatalf("JSON body to /api/files: %d %s", status, truncate(raw))
	}

	audio := bytes.Repeat([]byte("OggS"), 64)
	status, body = upload(t, baseURL()+"/api/transcribe", "voice.ogg", audio, nil)
	mustOK(t, status, body, "transcribe")
	if want := "transcript of voice.ogg (256 bytes, model whisper-1)"; body["text"] != want {
		t.Fatalf("text = %v, want %q", body["text"], want)
	}

	if lockedURL() != "" {
		status, body = upload(t, lockedURL()+"/api/transcribe", "voice.ogg", audio, nil)
		if status != http.StatusServiceUnavailable {
			t.Fatalf("transcribe without STT: %d %v", status, body)
		}
	}
}

// The locked gateway has OPENCODE_LIMIT_5H=10 and SCHEDULER_QUOTA_GUARD_PCT=50.
// Once runs have used 60% of the window, run cost meta shows the share,
// /api/status shows the percentage, and a scheduled prompt task runs on the
// fallback model instead of the main one.
func TestSchedulerQuotaGuardUsesFallback(t *testing.T) {
	if lockedURL() == "" {
		t.Skip("E2E_LOCKED_URL not set")
	}
	if err := waitReady(lockedURL()+"/health", 60*time.Second); err != nil {
		t.Fatalf("locked gateway not ready: %v", err)
	}

	scriptFull(t, nil, 6, "Expensive answer.")
	status, body := req(t, "POST", lockedURL()+"/api/query", map[string]any{"query": "spend " + unique(t)})
	mustOK(t, status, body, "costly query")
	cost, _ := metaOf(t, body)["cost"].(map[string]any)
	if p, _ := cost["percent_5h"].(float64); p < 60 {
		t.Fatalf("meta.cost = %v, want percent_5h >= 60", cost)
	}

	status, body = req(t, "GET", lockedURL()+"/api/status", nil)
	mustOK(t, status, body, "locked status")
	usage, _ := body["usage"].(map[string]any)
	windows, _ := usage["windows"].([]any)
	w5, _ := windows[0].(map[string]any)
	if pct, _ := w5["percent"].(float64); w5["has_limit"] != true || pct < 60 {
		t.Fatalf("5h window = %v", w5)
	}

	status, task := req(t, "POST", lockedURL()+"/api/scheduler/tasks", map[string]any{
		"name": "e2e guarded " + unique(t), "cron_expr": "0 0 1 1 *", "prompt": "write the digest",
	})
	mustOK(t, status, task, "create prompt task")
	path := fmt.Sprintf("%s/api/scheduler/tasks/%d", lockedURL(), int(task["id"].(float64)))
	t.Cleanup(func() { req(t, "DELETE", path, nil) })

	scriptFull(t, nil, 0, "Digest from the spare model.")
	status, body = req(t, "POST", path+"/run", nil)
	mustOK(t, status, body, "run now")
	if body["ok"] != true || body["result"] != "Digest from the spare model." {
		t.Fatalf("run = %v", body)
	}
	models := mockChatModels(t)
	if len(models) == 0 {
		t.Fatal("the guarded task made no chat call")
	}
	for _, m := range models {
		if m != "e2e-fallback" {
			t.Fatalf("guarded task called %v, want only e2e-fallback", models)
		}
	}
	scriptFull(t, nil, 0)
}
