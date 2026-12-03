package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// OllamaChat speaks to a local Ollama server's /api/chat endpoint and forces
// JSON-mode output (format=json).
type OllamaChat struct {
	callTracker
	baseURL string
	model   string
	client  *http.Client
}

func NewOllamaChat(baseURL, model string, timeoutSec float64) *OllamaChat {
	return &OllamaChat{
		baseURL: strings.TrimRight(baseURL, "/"),
		model:   model,
		client:  &http.Client{Timeout: time.Duration(timeoutSec * float64(time.Second))},
	}
}

func (o *OllamaChat) Model() string   { return o.model }
func (o *OllamaChat) BaseURL() string { return o.baseURL }

func (o *OllamaChat) CompleteJSON(messages []Message) (string, float64, error) {
	return o.CompleteJSONContext(context.Background(), messages)
}

// CompleteJSONContext is CompleteJSON bound to ctx.
func (o *OllamaChat) CompleteJSONContext(ctx context.Context, messages []Message) (string, float64, error) {
	t0 := time.Now()
	payload := map[string]any{
		"model":    o.model,
		"messages": messages,
		"stream":   false,
		"format":   "json",
		"options":  map[string]any{"temperature": 0.2},
	}
	body, status, err := o.postChat(ctx, payload)
	if err != nil {
		return "", time.Since(t0).Seconds(), err
	}
	if status >= 400 {
		return "", time.Since(t0).Seconds(), fmt.Errorf("ollama status %d: %s", status, truncate(string(body), 300))
	}
	var out struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", time.Since(t0).Seconds(), fmt.Errorf("ollama decode: %w", err)
	}
	return out.Message.Content, time.Since(t0).Seconds(), nil
}

// postChat POSTs payload to /api/chat and returns the body and status, and
// records the outcome as the client's last call.
func (o *OllamaChat) postChat(ctx context.Context, payload map[string]any) (raw []byte, status int, err error) {
	defer func() {
		callErr := err
		if callErr == nil && status >= 400 {
			callErr = fmt.Errorf("ollama status %d: %s", status, truncate(string(raw), 300))
		}
		o.noteCall(ctx, callErr)
	}()
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.baseURL+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return nil, 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := o.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("ollama post: %w", err)
	}
	defer resp.Body.Close()
	raw, err = readBody(resp.Body)
	if err != nil {
		return nil, 0, fmt.Errorf("ollama read body: %w", err)
	}
	if resp.StatusCode < 400 {
		reportUsage(ctx, raw, o.model, o.usageRecorder())
	}
	return raw, resp.StatusCode, nil
}

// maxResponseBytes caps how much of an LLM response body is read. Real
// completions are far smaller; the cap only stops a misbehaving or hostile
// endpoint from exhausting memory.
const maxResponseBytes = 16 << 20

// readBody reads at most maxResponseBytes from r, failing rather than
// silently truncating so the caller never decodes a cut-off JSON document.
func readBody(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxResponseBytes {
		return nil, fmt.Errorf("response exceeds %d bytes", maxResponseBytes)
	}
	return raw, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Back off to a rune boundary: the result lands in JSON error bodies and
	// Telegram messages, which reject or mangle a split UTF-8 sequence.
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
