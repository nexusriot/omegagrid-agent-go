package bookmark

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/nexusriot/omegagrid-agent-go/internal/memory"
)

// fakeStore keeps memories in a slice; search matches by substring.
type fakeStore struct {
	hits      []memory.MemoryHit
	n         int
	failStore bool // embeddings down: adds and updates fail
}

func (f *fakeStore) UpdateMemory(id string, text *string, meta map[string]any) (*memory.MemoryHit, error) {
	if f.failStore {
		return nil, fmt.Errorf("embed: connection refused")
	}
	for i, h := range f.hits {
		if h.ID != id {
			continue
		}
		md := map[string]any{}
		for k, v := range h.Metadata {
			md[k] = v
		}
		for k, v := range meta {
			if v == nil {
				delete(md, k)
			} else {
				md[k] = v
			}
		}
		f.hits[i] = memory.MemoryHit{ID: id, Text: *text, Metadata: md}
		return &f.hits[i], nil
	}
	return nil, nil
}

func (f *fakeStore) AddMemoryOpts(text string, meta map[string]any, _ memory.AddOptions) (*memory.AddResult, error) {
	if f.failStore {
		return nil, fmt.Errorf("embed: connection refused")
	}
	f.n++
	id := fmt.Sprint(f.n)
	f.hits = append(f.hits, memory.MemoryHit{ID: id, Text: text, Metadata: meta})
	return &memory.AddResult{MemoryID: id}, nil
}

func (f *fakeStore) SearchMemoryIn(q string, k int, _ []string) (*memory.SearchResult, error) {
	var out []memory.MemoryHit
	for _, h := range f.hits {
		if strings.Contains(strings.ToLower(h.Text), strings.ToLower(q)) {
			out = append(out, h)
		}
	}
	// A non-bookmark memory competes for the slots.
	out = append(out, memory.MemoryHit{ID: "x", Text: q, Metadata: map[string]any{"type": "note"}})
	return &memory.SearchResult{Hits: out}, nil
}

func (f *fakeStore) ListMemoriesFilter(memory.ListFilter, int, int) ([]memory.MemoryHit, int, error) {
	return f.hits, len(f.hits), nil
}

func (f *fakeStore) DeleteMemory(id string) (bool, error) {
	for i, h := range f.hits {
		if h.ID == id {
			f.hits = append(f.hits[:i], f.hits[i+1:]...)
			return true, nil
		}
	}
	return false, nil
}

func TestBookmarkLifecycle(t *testing.T) {
	st := &fakeStore{}
	s := &Skill{Store: st, Fetch: func(_ context.Context, u string) (string, string, string, error) {
		return "Go generics explained", "A tour of type parameters", "", nil
	}}
	ctx := context.Background()
	r := s.Execute(ctx, map[string]any{"action": "add", "url": "Go.dev/blog/generics#top", "tags": []any{"Go", "#lang"}, "summary": "Type parameters intro"}).(map[string]any)
	if r["saved"] != true || r["url"] != "https://go.dev/blog/generics" {
		t.Fatalf("add: %v", r)
	}
	if !strings.Contains(st.hits[0].Text, "About: Type parameters intro") || st.hits[0].Metadata["tags"] != ",go,lang," {
		t.Fatalf("stored: %+v", st.hits[0])
	}
	// Re-adding replaces rather than duplicates.
	r = s.Execute(ctx, map[string]any{"action": "add", "url": "https://go.dev/blog/generics"}).(map[string]any)
	if r["replaced"] != 1 || len(st.hits) != 1 {
		t.Fatalf("re-add: %v (%d stored)", r, len(st.hits))
	}
	if !strings.Contains(st.hits[0].Text, "A tour of type parameters") {
		t.Fatal("description not used when no summary")
	}
	if _, ok := st.hits[0].Metadata["tags"]; ok {
		t.Fatalf("old tags kept on re-add without tags: %v", st.hits[0].Metadata)
	}
	sr := s.Execute(ctx, map[string]any{"action": "search", "query": "generics"}).(map[string]any)
	if sr["count"] != 1 {
		t.Fatalf("search: %v", sr)
	}
	l := s.Execute(ctx, map[string]any{"action": "list", "tags": "nope"}).(map[string]any)
	if l["count"] != 0 {
		t.Fatalf("tag filter: %v", l)
	}
	d := s.Execute(ctx, map[string]any{"action": "delete", "url": "https://go.dev/blog/generics"}).(map[string]any)
	if d["deleted"] != 1 || len(st.hits) != 0 {
		t.Fatalf("delete: %v", d)
	}
	if e := s.Execute(ctx, map[string]any{"action": "add", "url": "ftp://x"}).(map[string]any); e["error"] == nil {
		t.Fatal("ftp accepted")
	}
}

// A re-add that cannot be stored must leave the existing bookmark alone.
func TestBookmarkReAddFailureKeepsOld(t *testing.T) {
	st := &fakeStore{}
	s := &Skill{Store: st, Fetch: func(context.Context, string) (string, string, string, error) {
		return "Title", "Desc", "", nil
	}}
	ctx := context.Background()
	s.Execute(ctx, map[string]any{"action": "add", "url": "https://example.com/a", "tags": "x"})
	st.failStore = true
	r := s.Execute(ctx, map[string]any{"action": "add", "url": "https://example.com/a", "tags": "x,y"}).(map[string]any)
	if r["error"] == nil {
		t.Fatalf("failed store reported success: %v", r)
	}
	if len(st.hits) != 1 || st.hits[0].Metadata["tags"] != ",x," {
		t.Fatalf("old bookmark lost or changed: %+v", st.hits)
	}
	st.failStore = false
	r = s.Execute(ctx, map[string]any{"action": "add", "url": "https://example.com/a", "tags": "x,y"}).(map[string]any)
	if r["saved"] != true || len(st.hits) != 1 || st.hits[0].Metadata["tags"] != ",x,y," {
		t.Fatalf("re-add with new tags: %v %+v", r, st.hits)
	}
}
