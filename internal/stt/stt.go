// Package stt transcribes audio through an OpenAI-compatible
// POST /audio/transcriptions endpoint (OpenAI, Groq, faster-whisper-server,
// LocalAI and others speak it), for Telegram voice messages.
package stt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
)

// ErrNotConfigured is returned when no STT_BASE_URL is set.
var ErrNotConfigured = errors.New("speech-to-text is not configured (STT_BASE_URL)")

// Client is one transcription backend.
type Client struct {
	baseURL, apiKey, model string
	http                   *http.Client
}

// New returns a client, or nil when baseURL is empty.
func New(baseURL, apiKey, model string, timeoutSec float64) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil
	}
	if timeoutSec <= 0 {
		timeoutSec = 120
	}
	return &Client{baseURL: baseURL, apiKey: apiKey, model: model,
		http: &http.Client{Timeout: time.Duration(timeoutSec * float64(time.Second))}}
}

// Transcribe sends audio (filename carries the format: voice.ogg) and
// returns the text.
func (c *Client) Transcribe(ctx context.Context, filename string, audio []byte) (string, error) {
	if c == nil {
		return "", ErrNotConfigured
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(audio); err != nil {
		return "", err
	}
	_ = mw.WriteField("model", c.model)
	_ = mw.WriteField("response_format", "json")
	if err := mw.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/audio/transcriptions", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("stt: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("stt read: %w", err)
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("stt status %d: %s", resp.StatusCode, clip(string(raw), 300))
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		// Some servers ignore response_format and answer plain text.
		return strings.TrimSpace(string(raw)), nil
	}
	return strings.TrimSpace(out.Text), nil
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
