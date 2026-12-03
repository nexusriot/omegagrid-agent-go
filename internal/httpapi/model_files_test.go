package httpapi

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/omegagrid-agent-go/internal/llm"
	"github.com/nexusriot/omegagrid-agent-go/internal/stt"
)

func newModelDeps(t *testing.T) (Deps, *llm.FallbackChat) {
	t.Helper()
	models := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"kimi-k3"},{"id":"glm-5"}]}`))
	}))
	t.Cleanup(models.Close)
	d := newTestDeps(t)
	d.Cfg.Provider = "opencode"
	f := llm.NewFallbackChat(llm.NewOpenAIChat("k", models.URL, "kimi-k3", "", "", nil, 5), time.Minute, plainChat{})
	d.Chat = f
	return d, f
}

func TestModelEndpoints(t *testing.T) {
	d, f := newModelDeps(t)
	h := NewRouter(d)

	code, out := doJSON(t, h, "GET", "/api/model?list=1", "")
	if code != 200 || out["primary"] != "kimi-k3" || out["provider"] != "opencode" ||
		out["chain"].([]any)[0] != "llama3" || len(out["available"].([]any)) != 2 {
		t.Fatalf("get: %d %v", code, out)
	}
	if _, out := doJSON(t, h, "GET", "/api/model", ""); out["available"] != nil {
		t.Fatalf("listed without list=1: %v", out)
	}

	code, out = doJSON(t, h, "POST", "/api/model", `{"model":"glm-5"}`)
	if code != 200 || out["primary"] != "glm-5" || f.Primary().Model() != "glm-5" {
		t.Fatalf("switch: %d %v", code, out)
	}
	code, out = doJSON(t, h, "POST", "/api/model", `{"model":"nope"}`)
	if code != 400 || !strings.Contains(out["error"].(string), "unknown model") || len(out["available"].([]any)) != 2 {
		t.Fatalf("unknown model: %d %v", code, out)
	}
	if code, out = doJSON(t, h, "POST", "/api/model", `{"model":"nope","force":true}`); code != 200 || out["primary"] != "nope" {
		t.Fatalf("forced unknown model: %d %v", code, out)
	}

	code, out = doJSON(t, h, "POST", "/api/model", `{"fallback":"on"}`)
	if code != 200 || out["forced"] != true || out["serving"] != "llama3" {
		t.Fatalf("pin: %d %v", code, out)
	}
	if code, out = doJSON(t, h, "POST", "/api/model", `{"fallback":"off"}`); code != 200 || out["forced"] != false {
		t.Fatalf("release: %d %v", code, out)
	}
	for body, want := range map[string]int{`{"fallback":"maybe"}`: 400, `{}`: 400, `not json`: 400} {
		if code, _ := doJSON(t, h, "POST", "/api/model", body); code != want {
			t.Errorf("%s: %d, want %d", body, code, want)
		}
	}
}

func TestModelEndpointsWithoutChain(t *testing.T) {
	d := newTestDeps(t)
	d.Chat = plainChat{}
	h := NewRouter(d)
	code, out := doJSON(t, h, "GET", "/api/model?list=1", "")
	if code != 200 || out["primary"] != "llama3" || out["list_error"] == nil || out["chain"] != nil {
		t.Fatalf("get: %d %v", code, out)
	}
	if code, _ := doJSON(t, h, "POST", "/api/model", `{"fallback":"on"}`); code != http.StatusConflict {
		t.Fatalf("pin without chain: %d", code)
	}
	if code, _ := doJSON(t, h, "POST", "/api/model", `{"model":"x"}`); code != http.StatusConflict {
		t.Fatalf("switch on a fixed client: %d", code)
	}
	// An Ollama primary switches without a chain.
	d.Chat = llm.NewOllamaChat("http://127.0.0.1:19999", "llama3", 0.2)
	if code, out := doJSON(t, NewRouter(d), "POST", "/api/model", `{"model":"qwen3:8b"}`); code != 200 || out["primary"] != "qwen3:8b" {
		t.Fatalf("ollama switch (list unreachable): %d %v", code, out)
	}
}

func upload(t *testing.T, h http.Handler, path, field, filename string, data []byte, fields map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	if field != "" {
		fw, _ := mw.CreateFormFile(field, filename)
		_, _ = fw.Write(data)
	}
	_ = mw.Close()
	r := httptest.NewRequest("POST", path, &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestFileUpload(t *testing.T) {
	d := newTestDeps(t)
	d.Cfg.SkillWorkspaceDir = filepath.Join(t.TempDir(), "ws")
	d.Cfg.SkillWorkspaceMaxMB = 1
	h := NewRouter(d)

	w := upload(t, h, "/api/files", "file", "../../etc/pass wd.csv", []byte("a,b\n1,2\n"), map[string]string{"dir": "telegram/42/../../x"})
	if w.Code != 200 {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	var out struct {
		Path string `json:"path"`
		Size int    `json:"size"`
	}
	_ = jsonUnmarshal(w.Body.Bytes(), &out)
	if !strings.HasPrefix(out.Path, "uploads/telegram/42/x/") || !strings.HasSuffix(out.Path, "-pass_wd.csv") || out.Size != 8 {
		t.Fatalf("path %q size %d", out.Path, out.Size)
	}
	got, err := os.ReadFile(filepath.Join(d.Cfg.SkillWorkspaceDir, out.Path))
	if err != nil || string(got) != "a,b\n1,2\n" {
		t.Fatalf("stored %q %v", got, err)
	}

	// The workspace cap applies.
	if w := upload(t, h, "/api/files", "file", "big.bin", bytes.Repeat([]byte{1}, 1<<20), nil); w.Code != http.StatusInsufficientStorage {
		t.Fatalf("over the cap: %d %s", w.Code, w.Body)
	}
	// So does the per-file cap.
	if w := upload(t, h, "/api/files", "file", "huge.bin", bytes.Repeat([]byte{1}, maxUploadBytes+1), nil); w.Code != http.StatusRequestEntityTooLarge && w.Code != http.StatusBadRequest {
		t.Fatalf("over 20 MB: %d", w.Code)
	}
	if w := upload(t, h, "/api/files", "", "", nil, map[string]string{"dir": "x"}); w.Code != 400 {
		t.Fatalf("no file: %d", w.Code)
	}
	r := httptest.NewRequest("POST", "/api/files", strings.NewReader("plain"))
	rw := httptest.NewRecorder()
	h.ServeHTTP(rw, r)
	if rw.Code != 400 {
		t.Fatalf("not multipart: %d", rw.Code)
	}
	d.Cfg.SkillWorkspaceDir = ""
	if w := upload(t, NewRouter(d), "/api/files", "file", "a.txt", []byte("x"), nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("no workspace: %d", w.Code)
	}
}

func TestUploadPath(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, tc := range []struct{ dir, name, want string }{
		{"telegram/1", "photo.jpg", "uploads/telegram/1/1700000000-photo.jpg"},
		{"", "", "uploads/1700000000-file"},
		{"../..", "..", "uploads/1700000000-file"},
		{"a b/ c", "ünï cödé.pdf", "uploads/a_b/c/1700000000-n_c_d_.pdf"},
	} {
		if got := uploadPath(tc.dir, tc.name, now); got != tc.want {
			t.Errorf("uploadPath(%q, %q) = %q, want %q", tc.dir, tc.name, got, tc.want)
		}
	}
}

func TestTranscribe(t *testing.T) {
	var gotModel, gotName string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		gotModel = r.FormValue("model")
		if _, hdr, err := r.FormFile("file"); err == nil {
			gotName = hdr.Filename
		}
		_, _ = w.Write([]byte(`{"text":" check the backups "}`))
	}))
	defer backend.Close()
	d := newTestDeps(t)
	h := NewRouter(d)
	if w := upload(t, h, "/api/transcribe", "file", "voice.ogg", []byte("OggS"), nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("without STT: %d", w.Code)
	}
	d.STT = stt.New(backend.URL, "", "whisper-1", 5)
	h = NewRouter(d)
	w := upload(t, h, "/api/transcribe", "file", "voice.ogg", []byte("OggS"), nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"text":"check the backups"`) || gotModel != "whisper-1" || gotName != "voice.ogg" {
		t.Fatalf("transcribe: %d %s model %q name %q", w.Code, w.Body, gotModel, gotName)
	}
	backend.Close()
	if w := upload(t, h, "/api/transcribe", "file", "voice.ogg", []byte("OggS"), nil); w.Code != http.StatusBadGateway {
		t.Fatalf("backend down: %d", w.Code)
	}
	if w := upload(t, h, "/api/transcribe", "", "", nil, nil); w.Code != 400 {
		t.Fatalf("no file: %d", w.Code)
	}
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

// A workspace path that is not a directory fails cleanly; an unset size cap
// means the 100 MB default.
func TestFileUploadWorkspaceErrors(t *testing.T) {
	d := newTestDeps(t)
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	d.Cfg.SkillWorkspaceDir = notDir
	if w := upload(t, NewRouter(d), "/api/files", "file", "a.txt", []byte("x"), nil); w.Code != http.StatusInternalServerError {
		t.Fatalf("workspace is a file: %d %s", w.Code, w.Body)
	}
	d.Cfg.SkillWorkspaceDir, d.Cfg.SkillWorkspaceMaxMB = filepath.Join(t.TempDir(), "ws"), 0
	if w := upload(t, NewRouter(d), "/api/files", "file", "a.txt", []byte("x"), nil); w.Code != 200 {
		t.Fatalf("default cap: %d %s", w.Code, w.Body)
	}
}
