package telegram

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// fakeGateway records requests and answers from per-route handlers.
type fakeGateway struct {
	mu     sync.Mutex
	calls  []string
	routes map[string]http.HandlerFunc // "METHOD /path"
	srv    *httptest.Server
	query  string // last agent query text
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	g := &fakeGateway{routes: map[string]http.HandlerFunc{}}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		g.mu.Lock()
		g.calls = append(g.calls, key+"?"+r.URL.RawQuery)
		h := g.routes[key]
		g.mu.Unlock()
		if key == "POST /api/query/stream" && h == nil {
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			g.mu.Lock()
			g.query, _ = req["query"].(string)
			g.mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: final\ndata: " + `{"event":"final","session_id":1,"answer":"ok","meta":{}}` + "\n\n"))
			return
		}
		if h == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"no route ` + key + `"}`))
			return
		}
		h(w, r)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGateway) on(key string, h http.HandlerFunc) {
	g.mu.Lock()
	g.routes[key] = h
	g.mu.Unlock()
}
func (g *fakeGateway) lastQuery() string { g.mu.Lock(); defer g.mu.Unlock(); return g.query }
func (g *fakeGateway) called(prefix string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func jsonReply(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
}

func TestRegisterCommands(t *testing.T) {
	f := newFakeTelegram(t)
	b := newTestBot(t, f, &AuthStore{}, "http://unused")
	b.registerCommands()
	var got string
	for _, c := range f.callLog() {
		if strings.HasPrefix(c, "setMyCommands") {
			got = c
		}
	}
	if got == "" {
		t.Fatalf("setMyCommands not called: %v", f.callLog())
	}
	for _, c := range botCommands {
		if c.Command == "" || c.Description == "" {
			t.Fatalf("incomplete command %+v", c)
		}
	}
}

func TestModelCommand(t *testing.T) {
	g := newFakeGateway(t)
	var posted map[string]any
	g.on("GET /api/model", func(w http.ResponseWriter, r *http.Request) {
		body := `{"provider":"opencode","primary":"kimi-k3","serving":"qwen3:8b","chain":["sonnet","qwen3:8b"],"forced":true}`
		if r.URL.Query().Get("list") == "1" {
			body = `{"provider":"opencode","primary":"kimi-k3","serving":"kimi-k3","available":["glm-5","kimi-k3"]}`
		}
		_, _ = w.Write([]byte(body))
	})
	g.on("POST /api/model", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&posted)
		if posted["model"] == "nope" {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"unknown model nope (pass force to set it anyway)"}`))
			return
		}
		_, _ = w.Write([]byte(`{"provider":"opencode","primary":"glm-5","serving":"glm-5"}`))
	})
	f := newFakeTelegram(t)
	auth := newAuthStore(t, 999)
	_ = auth.AddUser(1234)
	b := newTestBot(t, f, auth, g.srv.URL)

	b.handle(command(1234, "model", ""))
	got := f.lastMessage(t)
	for _, want := range []string{"Main model: kimi-k3", "Fallback chain: sonnet → qwen3:8b", "Now serving: qwen3:8b", "Pinned"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
	b.handle(command(1234, "model", "list"))
	if got := f.lastMessage(t); !strings.Contains(got, "- glm-5") {
		t.Fatalf("list: %q", got)
	}
	b.handle(command(1234, "model", "help"))
	if got := f.lastMessage(t); !strings.Contains(got, "Usage") {
		t.Fatalf("help: %q", got)
	}

	// Only the admin switches.
	b.handle(command(1234, "model", "glm-5"))
	if got := f.lastMessage(t); !strings.Contains(got, "Only the admin") || posted != nil {
		t.Fatalf("non-admin switch: %q %v", got, posted)
	}
	b.handle(command(999, "model", "glm-5"))
	if got := f.lastMessage(t); !strings.Contains(got, "Done.") || posted["model"] != "glm-5" || posted["force"] != false {
		t.Fatalf("admin switch: %q %v", got, posted)
	}
	b.handle(command(999, "model", "glm-5 force"))
	if posted["force"] != true {
		t.Fatalf("force not sent: %v", posted)
	}
	b.handle(command(999, "model", "fallback ON"))
	if posted["fallback"] != "on" || posted["model"] != "" {
		t.Fatalf("fallback pin: %v", posted)
	}
	b.handle(command(999, "model", "fallback"))
	if got := f.lastMessage(t); !strings.Contains(got, "Usage") {
		t.Fatalf("fallback without arg: %q", got)
	}
	b.handle(command(999, "model", "nope"))
	if got := f.lastMessage(t); !strings.Contains(got, "unknown model nope") {
		t.Fatalf("gateway error: %q", got)
	}
	b.handle(command(5555, "model", ""))
	if got := f.lastMessage(t); !strings.Contains(got, "Access denied") {
		t.Fatalf("stranger: %q", got)
	}
}

func TestFormatModelInfoListLimits(t *testing.T) {
	many := make([]string, 70)
	for i := range many {
		many[i] = "m"
	}
	if got := formatModelInfo(&ModelInfo{Primary: "a", Serving: "a", Available: many}, true); !strings.Contains(got, "… and 10 more") {
		t.Fatalf("got %q", got)
	}
	if got := formatModelInfo(&ModelInfo{Primary: "a", Serving: "a", ListError: "no list"}, true); !strings.Contains(got, "unavailable (no list)") {
		t.Fatalf("got %q", got)
	}
}

func memoryGateway(t *testing.T) (*fakeGateway, *[]string) {
	g := newFakeGateway(t)
	deleted := &[]string{}
	g.on("GET /api/memory", func(w http.ResponseWriter, r *http.Request) {
		if ns := r.URL.Query().Get("namespace"); ns != "telegram:user:1234" {
			t.Errorf("listed namespace %q", ns)
		}
		_, _ = w.Write([]byte(`{"hits":[
			{"id":"m1","text":"User's server is web1","metadata":{"namespace":"telegram:user:1234","source":"auto-extract"}},
			{"id":"m2","text":"Prefers metric","metadata":{"namespace":"telegram:user:1234"}}],"total":7}`))
	})
	g.on("POST /api/memory/search", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["query"] != "server" || req["namespaces"].([]any)[0] != "telegram:user:1234" {
			t.Errorf("search %v", req)
		}
		_, _ = w.Write([]byte(`{"hits":[{"id":"m1","text":"User's server is web1","metadata":{"namespace":"telegram:user:1234"}}]}`))
	})
	g.on("GET /api/memory/m1", jsonReply(`{"hit":{"id":"m1","text":"User's server is web1","metadata":{"namespace":"telegram:user:1234"}}}`))
	g.on("GET /api/memory/other", jsonReply(`{"hit":{"id":"other","text":"someone else's","metadata":{"namespace":"telegram:user:42"}}}`))
	g.on("DELETE /api/memory/m1", func(w http.ResponseWriter, _ *http.Request) {
		*deleted = append(*deleted, "m1")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	return g, deleted
}

func TestMemoryCommand(t *testing.T) {
	g, deleted := memoryGateway(t)
	f := newFakeTelegram(t)
	b := newTestBot(t, f, &AuthStore{}, g.srv.URL)
	b.SetMemoryScope("user")

	b.handle(command(1234, "memory", "forget 1"))
	if got := f.lastMessage(t); !strings.Contains(got, "run /memory first") {
		t.Fatalf("forget before list: %q", got)
	}
	b.handle(command(1234, "memory", ""))
	got := f.lastMessage(t)
	for _, want := range []string{"2 of 7 memories", "1. User's server is web1 (learned)", "2. Prefers metric", "/memory forget <n>"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
	b.handle(command(1234, "memory", "search server"))
	if got := f.lastMessage(t); !strings.Contains(got, `1 matches for "server"`) {
		t.Fatalf("search: %q", got)
	}
	b.handle(command(1234, "memory", "forget 1"))
	if got := f.lastMessage(t); !strings.Contains(got, "Forgotten: User's server is web1") || len(*deleted) != 1 {
		t.Fatalf("forget: %q %v", got, *deleted)
	}
	b.handle(command(1234, "memory", "forget 9"))
	if got := f.lastMessage(t); !strings.Contains(got, "No item 9") {
		t.Fatalf("bad number: %q", got)
	}
	// Another user's memory, or a missing one, cannot be forgotten.
	b.handle(command(1234, "memory", "forget other"))
	b.handle(command(1234, "memory", "forget ghost"))
	if got := f.lastMessage(t); !strings.Contains(got, "No such memory") || len(*deleted) != 1 {
		t.Fatalf("foreign/missing: %q %v", got, *deleted)
	}
	for _, args := range []string{"search", "forget", "bogus"} {
		b.handle(command(1234, "memory", args))
		if got := f.lastMessage(t); !strings.Contains(got, "Usage") {
			t.Fatalf("%q: %q", args, got)
		}
	}
}

func TestMemoryForgetSharedScopeNeedsAdmin(t *testing.T) {
	g, deleted := memoryGateway(t)
	g.on("GET /api/memory/s1", jsonReply(`{"hit":{"id":"s1","text":"shared fact","metadata":{}}}`))
	g.on("DELETE /api/memory/s1", func(w http.ResponseWriter, _ *http.Request) {
		*deleted = append(*deleted, "s1")
		w.WriteHeader(404)
	})
	f := newFakeTelegram(t)
	auth := newAuthStore(t, 999)
	_ = auth.AddUser(1234)
	b := newTestBot(t, f, auth, g.srv.URL) // shared scope

	b.handle(command(1234, "memory", "forget s1"))
	if got := f.lastMessage(t); !strings.Contains(got, "only the admin") || len(*deleted) != 0 {
		t.Fatalf("non-admin shared forget: %q", got)
	}
	b.handle(command(999, "memory", "forget s1"))
	if got := f.lastMessage(t); !strings.Contains(got, "No such memory") || len(*deleted) != 1 {
		t.Fatalf("admin forget racing a delete: %q %v", got, *deleted)
	}
}

func TestMemoryListGatewayErrors(t *testing.T) {
	g := newFakeGateway(t)
	g.on("GET /api/memory/x", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) })
	f := newFakeTelegram(t)
	b := newTestBot(t, f, &AuthStore{}, g.srv.URL)
	b.handle(command(1, "memory", ""))
	if got := f.lastMessage(t); !strings.Contains(got, "Error: gateway 404") {
		t.Fatalf("list error: %q", got)
	}
	b.handle(command(1, "memory", "search x"))
	if got := f.lastMessage(t); !strings.Contains(got, "Error") {
		t.Fatalf("search error: %q", got)
	}
	b.handle(command(1, "memory", "forget x"))
	if got := f.lastMessage(t); !strings.Contains(got, "Error: gateway 500") {
		t.Fatalf("get error: %q", got)
	}
	g.on("GET /api/memory", jsonReply(`{"hits":[],"total":0}`))
	b.handle(command(1, "memory", ""))
	if got := f.lastMessage(t); !strings.Contains(got, "Nothing stored") {
		t.Fatalf("empty: %q", got)
	}
}

// fileServer serves Telegram file downloads.
func fileServer(t *testing.T, body []byte, status int) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func mediaMsg(chatID int64) *tgbotapi.Message {
	return &tgbotapi.Message{MessageID: 1, Chat: &tgbotapi.Chat{ID: chatID, Type: "private"}, From: &tgbotapi.User{ID: chatID}}
}

func TestDocumentIsUploadedAndAnnounced(t *testing.T) {
	g := newFakeGateway(t)
	var gotDir, gotName, gotBody string
	g.on("POST /api/files", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		gotDir = r.FormValue("dir")
		f, hdr, _ := r.FormFile("file")
		b, _ := io.ReadAll(f)
		gotName, gotBody = hdr.Filename, string(b)
		_, _ = w.Write([]byte(`{"ok":true,"path":"uploads/telegram/1/1-report.csv"}`))
	})
	files := fileServer(t, []byte("a,b\n"), 200)
	f := newFakeTelegram(t)
	b := newTestBot(t, f, &AuthStore{}, g.srv.URL)
	b.fileURL = func(id string) (string, error) { return files.URL + "/" + id, nil }

	msg := mediaMsg(1)
	msg.Document = &tgbotapi.Document{FileID: "doc1", FileName: "report.csv", MimeType: "text/csv", FileSize: 4}
	msg.Caption = "sum column b"
	b.handle(msg)

	if gotDir != "telegram/1" || gotName != "report.csv" || gotBody != "a,b\n" {
		t.Fatalf("upload dir %q name %q body %q", gotDir, gotName, gotBody)
	}
	q := g.lastQuery()
	for _, want := range []string{"sum column b", `"uploads/telegram/1/1-report.csv"`, "text/csv", `original name "report.csv"`} {
		if !strings.Contains(q, want) {
			t.Fatalf("query missing %q: %q", want, q)
		}
	}
}

func TestPhotoWithoutCaptionUsesLargestSize(t *testing.T) {
	g := newFakeGateway(t)
	var gotName string
	g.on("POST /api/files", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		_, hdr, _ := r.FormFile("file")
		gotName = hdr.Filename
		_, _ = w.Write([]byte(`{"path":"uploads/p.jpg"}`))
	})
	var asked string
	files := fileServer(t, []byte("JPEG"), 200)
	f := newFakeTelegram(t)
	b := newTestBot(t, f, &AuthStore{}, g.srv.URL)
	b.fileURL = func(id string) (string, error) { asked = id; return files.URL, nil }
	msg := mediaMsg(1)
	msg.Photo = []tgbotapi.PhotoSize{{FileID: "small", FileSize: 10}, {FileID: "big", FileSize: 40}}
	b.handle(msg)
	if asked != "big" || gotName != "photo.jpg" || !strings.Contains(g.lastQuery(), "I sent you a file") {
		t.Fatalf("asked %q name %q query %q", asked, gotName, g.lastQuery())
	}
}

func TestVoiceIsTranscribed(t *testing.T) {
	g := newFakeGateway(t)
	g.on("POST /api/transcribe", jsonReply(`{"ok":true,"text":"what is the weather"}`))
	files := fileServer(t, []byte("OggS"), 200)
	f := newFakeTelegram(t)
	b := newTestBot(t, f, &AuthStore{}, g.srv.URL)
	b.fileURL = func(string) (string, error) { return files.URL, nil }
	msg := mediaMsg(1)
	msg.Voice = &tgbotapi.Voice{FileID: "v", MimeType: "audio/ogg", FileSize: 4}
	b.handle(msg)
	if g.lastQuery() != "what is the weather" {
		t.Fatalf("query %q", g.lastQuery())
	}
	found := false
	for _, m := range f.messages() {
		if m == "🎙 what is the weather" {
			found = true
		}
	}
	if !found || g.called("POST /api/files") {
		t.Fatalf("messages %v", f.messages())
	}
}

func TestVoiceFailures(t *testing.T) {
	files := fileServer(t, []byte("OggS"), 200)
	cases := []struct {
		name  string
		route http.HandlerFunc
		want  string
	}{
		{"stt off", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"error":"speech-to-text is not configured"}`))
		}, "Voice messages are not enabled"},
		{"stt error", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(502)
			_, _ = w.Write([]byte(`{"error":"backend down"}`))
		}, "Could not transcribe the voice message: gateway 502: backend down"},
		{"silence", jsonReply(`{"text":"  "}`), "couldn't make out any speech"},
	}
	for _, tc := range cases {
		g := newFakeGateway(t)
		g.on("POST /api/transcribe", tc.route)
		f := newFakeTelegram(t)
		b := newTestBot(t, f, &AuthStore{}, g.srv.URL)
		b.fileURL = func(string) (string, error) { return files.URL, nil }
		msg := mediaMsg(1)
		msg.Voice = &tgbotapi.Voice{FileID: "v"}
		b.handle(msg)
		if got := f.lastMessage(t); !strings.Contains(got, tc.want) || g.lastQuery() != "" {
			t.Errorf("%s: %q (query %q)", tc.name, got, g.lastQuery())
		}
	}
}

func TestMediaFailures(t *testing.T) {
	g := newFakeGateway(t)
	g.on("POST /api/files", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(507)
		_, _ = w.Write([]byte(`{"error":"workspace limit"}`))
	})
	f := newFakeTelegram(t)
	b := newTestBot(t, f, &AuthStore{}, g.srv.URL)

	big := mediaMsg(1)
	big.Document = &tgbotapi.Document{FileID: "d", FileSize: 25 << 20}
	b.handle(big)
	if got := f.lastMessage(t); !strings.Contains(got, "25.0 MB") || !strings.Contains(got, "20 MB") {
		t.Fatalf("too big: %q", got)
	}

	doc := mediaMsg(1)
	doc.Document = &tgbotapi.Document{FileID: "d", FileName: "a.txt"}
	b.fileURL = func(string) (string, error) {
		return "", errors.New("getFile https://api.telegram.org/bottest-token/x failed")
	}
	b.handle(doc)
	if got := f.lastMessage(t); !strings.Contains(got, "Could not download") || strings.Contains(got, "test-token") {
		t.Fatalf("getFile error (token must be redacted): %q", got)
	}

	missing := fileServer(t, nil, 404)
	b.fileURL = func(string) (string, error) { return missing.URL, nil }
	b.handle(doc)
	if got := f.lastMessage(t); !strings.Contains(got, "HTTP 404") {
		t.Fatalf("download 404: %q", got)
	}

	b.fileURL = func(string) (string, error) { return "http://127.0.0.1:1/bottest-token/x", nil }
	b.handle(doc)
	if got := f.lastMessage(t); !strings.Contains(got, "Could not download") || strings.Contains(got, "test-token") {
		t.Fatalf("download transport error: %q", got)
	}

	ok := fileServer(t, []byte("x"), 200)
	b.fileURL = func(string) (string, error) { return ok.URL, nil }
	b.handle(doc)
	if got := f.lastMessage(t); !strings.Contains(got, "Could not store the file: gateway 507: workspace limit") || g.lastQuery() != "" {
		t.Fatalf("upload error: %q", got)
	}

	audio := mediaMsg(1)
	audio.Audio = &tgbotapi.Audio{FileID: "a", MimeType: "audio/mpeg"}
	if mf, _ := pickMedia(audio); mf.name != "audio" || mf.voice {
		t.Fatalf("audio media %+v", mf)
	}
	if _, ok := pickMedia(mediaMsg(1)); ok || hasMedia(mediaMsg(1)) {
		t.Fatal("empty message has media")
	}
}

func TestMediaRefusesStrangers(t *testing.T) {
	f := newFakeTelegram(t)
	b := newTestBot(t, f, newAuthStore(t, 999), "http://unused")
	msg := mediaMsg(1234)
	msg.Document = &tgbotapi.Document{FileID: "d"}
	b.handle(msg)
	if got := f.lastMessage(t); !strings.Contains(got, "Access denied") {
		t.Fatalf("stranger: %q", got)
	}
	for _, name := range []string{"model", "memory"} {
		b.handle(command(1234, name, ""))
		if got := f.lastMessage(t); !strings.Contains(got, "Access denied") {
			t.Fatalf("/%s stranger: %q", name, got)
		}
	}
}

func TestCostFooter(t *testing.T) {
	cases := []struct {
		meta map[string]any
		want string
	}{
		{map[string]any{}, ""},
		{map[string]any{"cost": map[string]any{"percent_5h": 0.42}}, "· ≈0.4% of 5h"},
		{map[string]any{"cost": map[string]any{"percent_5h": 0.01}}, "· <0.1% of 5h"},
		{map[string]any{"cost": map[string]any{"prompt_tokens": 1200.0, "completion_tokens": 300.0}}, "· 1.5k tok"},
		{map[string]any{"cost": map[string]any{}}, ""},
		{map[string]any{"model": "qwen3:8b", "model_fallback": true, "cost": map[string]any{"prompt_tokens": 5.0}}, "· 5 tok · via fallback qwen3:8b"},
	}
	for _, tc := range cases {
		if got := costFooter(tc.meta); got != tc.want {
			t.Errorf("costFooter(%v) = %q, want %q", tc.meta, got, tc.want)
		}
	}
}

// The footer rides on answers, and TELEGRAM_SHOW_COST=off drops it.
func TestAnswerCarriesCostFooter(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: final\ndata: " +
			`{"event":"final","session_id":1,"answer":"hi","meta":{"cost":{"percent_5h":2.5}}}` + "\n\n"))
	}))
	defer gw.Close()
	f := newFakeTelegram(t)
	b := newTestBot(t, f, &AuthStore{}, gw.URL)
	b.handle(&tgbotapi.Message{MessageID: 1, Chat: &tgbotapi.Chat{ID: 1, Type: "private"}, Text: "hello"})
	if got := f.lastMessage(t); got != "hi\n\n· ≈2.5% of 5h" {
		t.Fatalf("with footer: %q", got)
	}
	b.SetShowCost(false)
	b.handle(&tgbotapi.Message{MessageID: 1, Chat: &tgbotapi.Chat{ID: 1, Type: "private"}, Text: "hello"})
	if got := f.lastMessage(t); got != "hi" {
		t.Fatalf("without footer: %q", got)
	}
}

func TestAPIErrorFormatting(t *testing.T) {
	if e := (&apiError{Status: 500, Body: "  plain failure "}); e.Error() != "gateway 500: plain failure" {
		t.Fatalf("%q", e.Error())
	}
	if e := (&apiError{Status: 400, Body: `{"error":"bad"}`}); e.Error() != "gateway 400: bad" {
		t.Fatalf("%q", e.Error())
	}
	if humanBytes(500) != "500 B" || humanBytes(2048) != "2.0 KB" {
		t.Fatal("humanBytes")
	}
}

func TestFilePromptUnknownType(t *testing.T) {
	p := filePrompt("", "uploads/x", mediaFile{name: "x"}, 3)
	if !strings.Contains(p, "unknown type") || !strings.Contains(p, "3 B") {
		t.Fatalf("prompt %q", p)
	}
}

// The gateway client surfaces transport failures, HTTP errors (as *apiError,
// with the token sent) and undecodable bodies from every new endpoint.
func TestGatewayAPIErrors(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/api/model":
			_, _ = w.Write([]byte("not json"))
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
		}
	}))
	c := NewAgentClient(srv.URL, "tok")
	if _, err := c.GetModel(false); err == nil {
		t.Fatal("GetModel decoded garbage")
	}
	var ae *apiError
	if _, err := c.UploadFile("d", "f.txt", []byte("x")); !errors.As(err, &ae) || ae.Status != 500 {
		t.Fatalf("UploadFile err = %v", err)
	}
	if _, err := c.Transcribe("v.ogg", []byte("x")); !errors.As(err, &ae) {
		t.Fatalf("Transcribe err = %v", err)
	}
	if err := c.DeleteMemory("id"); !errors.As(err, &ae) {
		t.Fatalf("DeleteMemory err = %v", err)
	}
	for _, a := range auth {
		if a != "Bearer tok" {
			t.Fatalf("auth header = %q", a)
		}
	}
	srv.Close()
	if _, err := c.GetModel(true); err == nil || errors.As(err, &ae) {
		t.Fatalf("closed gateway err = %v", err)
	}
	if _, _, err := c.ListMemories("", 5); err == nil {
		t.Fatal("ListMemories on a closed gateway")
	}
}
