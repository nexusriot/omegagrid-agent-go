package stt

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTranscribe(t *testing.T) {
	var auth, model string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("path %s", r.URL.Path)
		}
		auth = r.Header.Get("Authorization")
		_ = r.ParseMultipartForm(1 << 20)
		model = r.FormValue("model")
		switch r.FormValue("model") {
		case "plain":
			_, _ = w.Write([]byte("  plain text reply \n"))
		case "broken":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"bad audio"}`))
		default:
			_, _ = w.Write([]byte(`{"text":" hello there "}`))
		}
	}))
	defer srv.Close()

	c := New(srv.URL+"/v1/", "key", "whisper-1", 0)
	text, err := c.Transcribe(context.Background(), "voice.ogg", []byte("OggS"))
	if err != nil || text != "hello there" || auth != "Bearer key" || model != "whisper-1" {
		t.Fatalf("text %q err %v auth %q model %q", text, err, auth, model)
	}
	if text, err := New(srv.URL+"/v1", "", "plain", 5).Transcribe(context.Background(), "v.ogg", nil); err != nil || text != "plain text reply" {
		t.Fatalf("plain: %q %v", text, err)
	}
	if auth != "" {
		t.Fatalf("auth sent without a key: %q", auth)
	}
	if _, err := New(srv.URL+"/v1", "", "broken", 5).Transcribe(context.Background(), "v.ogg", nil); err == nil || !strings.Contains(err.Error(), "bad audio") {
		t.Fatalf("400: %v", err)
	}
}

func TestNotConfigured(t *testing.T) {
	c := New("  ", "k", "m", 5)
	if c != nil {
		t.Fatal("client without a URL")
	}
	if _, err := c.Transcribe(context.Background(), "v.ogg", nil); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v", err)
	}
	if _, err := New("http://127.0.0.1:1", "", "m", 1).Transcribe(context.Background(), "v.ogg", nil); err == nil {
		t.Fatal("unreachable backend")
	}
}

func TestClip(t *testing.T) {
	if clip("héllo", 2) != "hé" || clip("ok", 5) != "ok" {
		t.Fatal("clip")
	}
}
