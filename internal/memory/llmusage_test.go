package memory

import (
	"math"
	"testing"
)

func TestLLMUsageWindows(t *testing.T) {
	c := newRunsClient(t)
	now := nowSec()
	for _, u := range []LLMUsage{
		{TS: now - 60, Model: "kimi", PromptTokens: 10, CompletionTokens: 2, Allowance: 0.25},
		{TS: now - 3*3600, Model: "kimi", PromptTokens: 5, Allowance: 0.5},
		{TS: now - 3*86400, Model: "kimi", Allowance: 1},
		{TS: now - 40*86400, Model: "kimi", Allowance: 100}, // outside every window
	} {
		if err := c.AddLLMUsage(u); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		since float64
		calls int64
		allow float64
	}{
		{now - 3600, 1, 0.25},
		{now - 5*3600, 2, 0.75},
		{now - 7*86400, 3, 1.75},
	} {
		got, err := c.LLMUsageSince(tc.since)
		if err != nil {
			t.Fatal(err)
		}
		if got.Calls != tc.calls || math.Abs(got.Allowance-tc.allow) > 1e-9 {
			t.Errorf("since -%.0fs: got %+v, want %d calls / %v", now-tc.since, got, tc.calls, tc.allow)
		}
	}
	empty, err := c.LLMUsageSince(now + 10)
	if err != nil || empty.Calls != 0 || empty.Allowance != 0 {
		t.Fatalf("empty window: %+v %v", empty, err)
	}
}

// Rows older than the retention are pruned when the store opens.
func TestLLMUsageRetention(t *testing.T) {
	c := newRunsClient(t)
	now := nowSec()
	_ = c.AddLLMUsage(LLMUsage{TS: now - llmUsageRetention.Seconds() - 60, Allowance: 9})
	_ = c.AddLLMUsage(LLMUsage{TS: now - 31*86400, Allowance: 1}) // past the monthly window, within retention
	if err := initLLMUsageTable(c.hist.db); err != nil {
		t.Fatal(err)
	}
	got, err := c.LLMUsageSince(0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Calls != 1 || got.Allowance != 1 {
		t.Fatalf("after prune: %+v, want only the in-retention row", got)
	}
	// AddLLMUsage stamps rows that come without a time.
	if err := c.AddLLMUsage(LLMUsage{Allowance: 2}); err != nil {
		t.Fatal(err)
	}
	if recent, _ := c.LLMUsageSince(now - 5); recent.Calls != 1 || recent.Allowance != 2 {
		t.Fatalf("zero-TS row not stamped now: %+v", recent)
	}
}
