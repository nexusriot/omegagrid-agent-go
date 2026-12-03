package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Gateway calls behind /model, /memory and file uploads.

const (
	apiTimeout    = 30 * time.Second
	uploadTimeout = 3 * time.Minute // a 20 MB upload, or a long voice note to transcribe
)

// apiError is a non-2xx gateway reply.
type apiError struct {
	Status int
	Body   string
}

func (e *apiError) Error() string {
	var m struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(e.Body), &m) == nil && m.Error != "" {
		return fmt.Sprintf("gateway %d: %s", e.Status, m.Error)
	}
	return fmt.Sprintf("gateway %d: %s", e.Status, strings.TrimSpace(truncateRunes(e.Body, 300)))
}

// call sends one request and decodes a 2xx JSON reply into out (if non-nil).
func (c *AgentClient) call(method, path string, body io.Reader, contentType string, timeout time.Duration, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return &apiError{Status: resp.StatusCode, Body: string(raw)}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func (c *AgentClient) callJSON(method, path string, in, out any) error {
	var body io.Reader
	ct := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, ct = bytes.NewReader(b), "application/json"
	}
	return c.call(method, path, body, ct, apiTimeout, out)
}

// ModelInfo mirrors GET /api/model.
type ModelInfo struct {
	Provider  string   `json:"provider"`
	Primary   string   `json:"primary"`
	Serving   string   `json:"serving"`
	Chain     []string `json:"chain"`
	Forced    bool     `json:"forced"`
	Available []string `json:"available"`
	ListError string   `json:"list_error"`
}

// GetModel fetches the model state; list asks for the provider's models.
func (c *AgentClient) GetModel(list bool) (*ModelInfo, error) {
	var mi ModelInfo
	p := "/api/model"
	if list {
		p += "?list=1"
	}
	return &mi, c.callJSON(http.MethodGet, p, nil, &mi)
}

// SetModel switches the primary model, or the fallback pin (fallback "on" /
// "off"); the other argument is left empty.
func (c *AgentClient) SetModel(model, fallback string, force bool) (*ModelInfo, error) {
	var mi ModelInfo
	return &mi, c.callJSON(http.MethodPost, "/api/model",
		map[string]any{"model": model, "fallback": fallback, "force": force}, &mi)
}

// MemoryItem mirrors memory.MemoryHit.
type MemoryItem struct {
	ID       string         `json:"id"`
	Text     string         `json:"text"`
	Metadata map[string]any `json:"metadata"`
}

// Namespace is the memory's namespace ("" = the shared default).
func (m MemoryItem) Namespace() string {
	ns, _ := m.Metadata["namespace"].(string)
	return ns
}

// ListMemories returns the newest memories in namespace and their total.
func (c *AgentClient) ListMemories(namespace string, limit int) ([]MemoryItem, int, error) {
	var out struct {
		Hits  []MemoryItem `json:"hits"`
		Total int          `json:"total"`
	}
	q := url.Values{"namespace": {namespace}, "limit": {fmt.Sprint(limit)}}
	err := c.callJSON(http.MethodGet, "/api/memory?"+q.Encode(), nil, &out)
	return out.Hits, out.Total, err
}

// SearchMemories searches namespace only.
func (c *AgentClient) SearchMemories(namespace, query string, k int) ([]MemoryItem, error) {
	var out struct {
		Hits []MemoryItem `json:"hits"`
	}
	err := c.callJSON(http.MethodPost, "/api/memory/search",
		map[string]any{"query": query, "k": k, "namespaces": []string{namespace}}, &out)
	return out.Hits, err
}

// GetMemory returns one memory, or nil when it does not exist.
func (c *AgentClient) GetMemory(id string) (*MemoryItem, error) {
	var out struct {
		Hit MemoryItem `json:"hit"`
	}
	err := c.callJSON(http.MethodGet, "/api/memory/"+url.PathEscape(id), nil, &out)
	if ae, ok := err.(*apiError); ok && ae.Status == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out.Hit, nil
}

// DeleteMemory deletes one memory.
func (c *AgentClient) DeleteMemory(id string) error {
	return c.callJSON(http.MethodDelete, "/api/memory/"+url.PathEscape(id), nil, nil)
}

func multipartFile(filename string, data []byte, fields map[string]string) (io.Reader, string, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return nil, "", err
	}
	if _, err := fw.Write(data); err != nil {
		return nil, "", err
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return &body, mw.FormDataContentType(), nil
}

// UploadFile stores data in the gateway workspace under dir; returns its path.
func (c *AgentClient) UploadFile(dir, filename string, data []byte) (string, error) {
	body, ct, err := multipartFile(filename, data, map[string]string{"dir": dir})
	if err != nil {
		return "", err
	}
	var out struct {
		Path string `json:"path"`
	}
	if err := c.call(http.MethodPost, "/api/files", body, ct, uploadTimeout, &out); err != nil {
		return "", err
	}
	return out.Path, nil
}

// Transcribe turns an audio file into text through the gateway's STT backend.
func (c *AgentClient) Transcribe(filename string, data []byte) (string, error) {
	body, ct, err := multipartFile(filename, data, nil)
	if err != nil {
		return "", err
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := c.call(http.MethodPost, "/api/transcribe", body, ct, uploadTimeout, &out); err != nil {
		return "", err
	}
	return out.Text, nil
}
