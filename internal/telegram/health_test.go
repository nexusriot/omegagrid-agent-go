package telegram

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFormatStatus(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		err  error
		want []string
	}{
		{
			name: "metered with caps",
			raw: `{"ok":true,"chat":{"model":"kimi-k3","state":"ok","ago_s":125},
				"usage":{"metered":true,"windows":[
					{"label":"5-hour","has_limit":true,"percent":0},
					{"label":"weekly","has_limit":true,"percent":12.4},
					{"label":"monthly","has_limit":true,"percent":0.3}]}}`,
			want: []string{"status: ok", "Bot: gateway running, Telegram connected",
				"Usage: 5-hour 0%, weekly 12%, monthly <1%", "Main model kimi-k3: OK (last call 2m ago)"},
		},
		{
			name: "metered without caps",
			raw:  `{"ok":true,"chat":{"model":"kimi-k3","state":"unknown"},"usage":{"metered":true,"windows":[{"label":"5-hour","used":0.01128}]}}`,
			want: []string{"Usage: 5-hour 0.01128 used", "Main model kimi-k3: no calls since gateway start"},
		},
		{
			name: "unmetered provider, model failing",
			raw: `{"ok":true,"chat":{"model":"llama","state":"error","ago_s":30,"error":"ollama status 500"},
				"usage":{"metered":false,"windows":[{"label":"5-hour","calls":3,"tokens":12345}]}}`,
			want: []string{"status: degraded", "Usage: 5-hour 3 calls/12.3k tok", "Main model llama: ERROR 30s ago: ollama status 500"},
		},
		{
			name: "embeddings down",
			raw:  `{"ok":false,"embed_error":"connection refused","chat":{"model":"m","state":"ok"}}`,
			want: []string{"status: degraded", "Memory: embeddings down: connection refused"},
		},
		{
			name: "fallback active",
			raw: `{"ok":true,"chat":{"model":"kimi-k3","state":"error","ago_s":40,"error":"status 503"},
				"fallback":{"active":true,"serving":"qwen3:8b","served":3,"chain":[
					{"model":"kimi-k3","role":"primary","cooling":true,"until_s":250},
					{"model":"sonnet","role":"fallback","cooling":true,"until_s":250},
					{"model":"qwen3:8b","role":"fallback"}]}}`,
			want: []string{"status: degraded", "Main model kimi-k3: ERROR",
				"Fallback sonnet → qwen3:8b: ACTIVE, serving qwen3:8b, main model retried in 4m"},
		},
		{
			name: "fallback standby",
			raw: `{"ok":true,"chat":{"model":"kimi-k3","state":"ok","ago_s":5},"fallback":{"active":false,"serving":"kimi-k3","served":12,
				"chain":[{"model":"kimi-k3","role":"primary"},{"model":"qwen3:8b","role":"fallback"}]}}`,
			want: []string{"status: ok", "Fallback qwen3:8b: standby (12 calls served since start)"},
		},
		{
			name: "fallback pinned",
			raw: `{"ok":true,"chat":{"model":"kimi-k3","state":"ok","ago_s":5},"fallback":{"active":true,"forced":true,"serving":"qwen3:8b",
				"chain":[{"model":"kimi-k3","role":"primary"},{"model":"qwen3:8b","role":"fallback"}]}}`,
			want: []string{"Fallback qwen3:8b: PINNED, serving qwen3:8b"},
		},
		{
			name: "usage ledger unreadable, model unknown",
			raw:  `{"ok":true,"usage_error":"database is locked","chat":{"state":"unknown"}}`,
			want: []string{"Usage: unavailable: database is locked", "Main model (unknown): no calls since gateway start"},
		},
		{
			name: "gateway unreachable",
			err:  errors.New("dial tcp: connection refused"),
			want: []string{"status: down", "gateway unreachable: dial tcp: connection refused"},
		},
	}
	for _, tc := range cases {
		got := formatStatus([]byte(tc.raw), tc.err)
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: missing %q in:\n%s", tc.name, w, got)
			}
		}
	}
}

func TestHandleHealthQueriesGatewayStatus(t *testing.T) {
	var gotPath, gotAuth string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok":true,"chat":{"model":"kimi-k3","state":"ok","ago_s":5},
			"usage":{"metered":true,"windows":[{"label":"5-hour","has_limit":true,"percent":40}]}}`))
	}))
	defer gw.Close()
	f := newFakeTelegram(t)
	b := newTestBot(t, f, &AuthStore{}, gw.URL)
	b.agent = NewAgentClient(gw.URL, "tok")

	b.handle(command(1, "health", ""))

	if gotPath != "/api/status" || gotAuth != "Bearer tok" {
		t.Fatalf("gateway saw path %q auth %q", gotPath, gotAuth)
	}
	got := f.lastMessage(t)
	for _, want := range []string{"status: ok", "Usage: 5-hour 40%", "Main model kimi-k3: OK (last call 5s ago)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestHandleHealthGatewayError(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"missing token"}`))
	}))
	defer gw.Close()
	f := newFakeTelegram(t)
	b := newTestBot(t, f, &AuthStore{}, gw.URL)

	b.handle(command(1, "health", ""))
	got := f.lastMessage(t)
	if !strings.Contains(got, "status: down") || !strings.Contains(got, "gateway 401") {
		t.Fatalf("gateway error not reported: %q", got)
	}
}

func TestHandleHealthRefusesStrangers(t *testing.T) {
	f := newFakeTelegram(t)
	b := newTestBot(t, f, newAuthStore(t, 999), "http://unused")
	b.handle(command(1234, "health", ""))
	if got := f.lastMessage(t); !strings.Contains(got, "Access denied") {
		t.Fatalf("stranger got: %q", got)
	}
}

func TestFormatStatusUnreadable(t *testing.T) {
	if got := formatStatus([]byte("<html>"), nil); !strings.HasPrefix(got, "status: unknown") {
		t.Fatalf("got %q", got)
	}
}

func TestHumanAgoAndCount(t *testing.T) {
	for sec, want := range map[float64]string{0: "0s", 59: "59s", 60: "1m", 3599: "59m", 3600: "1h", 47 * 3600: "47h", 48 * 3600: "2d"} {
		if got := humanAgo(sec); got != want {
			t.Errorf("humanAgo(%v) = %q, want %q", sec, got, want)
		}
	}
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1.0k", 12345: "12.3k", 2_500_000: "2.5M"} {
		if got := humanCount(n); got != want {
			t.Errorf("humanCount(%d) = %q, want %q", n, got, want)
		}
	}
}
