package scheduler

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func minuteAt(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return ts.UTC()
}

func TestPendingMinutesFirstTick(t *testing.T) {
	r := &Runner{}
	now := minuteAt(t, "2026-07-30 12:00")
	got := r.pendingMinutes(now)
	if len(got) != 1 || !got[0].Equal(now) {
		t.Fatalf("first tick = %v, want [%v]", got, now)
	}
}

func TestPendingMinutesFillsDriftGap(t *testing.T) {
	// A 60s ticker drifts: fire at 12:00:59.8, next fire at 12:02:00.1. The
	// 12:01 minute was never evaluated and anything scheduled for it was lost.
	r := &Runner{lastMinute: minuteAt(t, "2026-07-30 12:00")}
	got := r.pendingMinutes(minuteAt(t, "2026-07-30 12:03"))

	want := []string{"2026-07-30 12:01", "2026-07-30 12:02", "2026-07-30 12:03"}
	if len(got) != len(want) {
		t.Fatalf("pendingMinutes = %v, want %d entries", got, len(want))
	}
	for i, w := range want {
		if !got[i].Equal(minuteAt(t, w)) {
			t.Fatalf("pendingMinutes[%d] = %v, want %v", i, got[i], w)
		}
	}
}

func TestPendingMinutesSameMinuteTwice(t *testing.T) {
	// Sub-minute tick intervals must not re-evaluate a minute already handled.
	now := minuteAt(t, "2026-07-30 12:00")
	r := &Runner{lastMinute: now}
	got := r.pendingMinutes(now)
	if len(got) != 1 || !got[0].Equal(now) {
		t.Fatalf("pendingMinutes = %v, want [%v]", got, now)
	}
}

func TestPendingMinutesCapsCatchup(t *testing.T) {
	// A host asleep for a day must not replay a day of cron minutes.
	r := &Runner{lastMinute: minuteAt(t, "2026-07-29 12:00")}
	now := minuteAt(t, "2026-07-30 12:00")
	got := r.pendingMinutes(now)
	if len(got) != maxCatchupMinutes {
		t.Fatalf("len(pendingMinutes) = %d, want %d", len(got), maxCatchupMinutes)
	}
	if !got[len(got)-1].Equal(now) {
		t.Fatalf("last minute = %v, want %v", got[len(got)-1], now)
	}
}

func TestLatestMatch(t *testing.T) {
	minutes := []time.Time{
		minuteAt(t, "2026-07-30 12:01"),
		minuteAt(t, "2026-07-30 12:02"),
	}
	if got, ok := latestMatch("2 12 * * *", minutes); !ok || !got.Equal(minutes[1]) {
		t.Fatalf("latestMatch = %v, %v; want 12:02", got, ok)
	}
	if got, ok := latestMatch("* * * * *", minutes); !ok || !got.Equal(minutes[1]) {
		t.Fatalf("every-minute task: latestMatch = %v, want the newest swept minute", got)
	}
	if got, ok := latestMatch("1 12 * * *", minutes); !ok || !got.Equal(minutes[0]) {
		t.Fatalf("latestMatch = %v, %v; want 12:01", got, ok)
	}
	if _, ok := latestMatch("5 12 * * *", minutes); ok {
		t.Fatal("12:05 expression must not match a 12:01-12:02 window")
	}
}

// A task whose cron matches several swept minutes must still run only once.
func TestTickRunsMissedTaskExactlyOnce(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "sched.sqlite3"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	if _, err := store.Create("every minute", "* * * * *", "reminder",
		map[string]any{"message": "hi"}, nil, false); err != nil {
		t.Fatalf("Create: %v", err)
	}

	var runs int
	r := NewRunner(store, func(context.Context, string, map[string]any) (any, error) {
		runs++
		return map[string]any{"ok": true}, nil
	}, "", time.Minute)

	// Pretend the previous tick was five minutes ago.
	r.lastMinute = time.Now().UTC().Truncate(time.Minute).Add(-5 * time.Minute)
	r.tick()

	if runs != 1 {
		t.Fatalf("task ran %d times across a 5-minute catch-up, want 1", runs)
	}

	// The same minute must not fire again on the following tick.
	r.tick()
	if runs != 1 {
		t.Fatalf("task ran %d times after a repeat tick in the same minute, want 1", runs)
	}
}

func TestTruncateUTF8KeepsContentWithInvalidBytes(t *testing.T) {
	// Binary-ish payloads used to come back empty: the old loop trimmed until
	// the whole prefix validated, and an invalid byte early on ate everything.
	in := "result: \xff\xfe ok"
	got := truncateUTF8(in, 100)
	if got == "" {
		t.Fatal("truncateUTF8 dropped the entire payload")
	}
	if !containsAll(got, "result:", "ok") {
		t.Fatalf("truncateUTF8(%q) = %q, want the readable text preserved", in, got)
	}
	if !isValidUTF8(got) {
		t.Fatalf("truncateUTF8 returned invalid UTF-8: %q", got)
	}
}

func TestTruncateUTF8DoesNotSplitRunes(t *testing.T) {
	in := "日本語テキスト"
	got := truncateUTF8(in, 7) // 7 bytes = 2 full runes + 1 partial
	if !isValidUTF8(got) {
		t.Fatalf("truncateUTF8 split a rune: %q", got)
	}
	if len(got) > 7 {
		t.Fatalf("truncateUTF8 returned %d bytes, want <= 7", len(got))
	}
	if got != "日本" {
		t.Fatalf("truncateUTF8 = %q, want %q", got, "日本")
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func isValidUTF8(s string) bool {
	for _, r := range s {
		if r == 0xFFFD {
			return false
		}
	}
	return true
}

// A slot that fell inside a restart used to be dropped: a new process only
// looked at the current minute. It now resumes from the persisted heartbeat.
func TestTickCatchesUpAcrossRestart(t *testing.T) {
	store := newTestStore(t)
	now := time.Now().UTC().Truncate(time.Minute)
	slot := now.Add(-2 * time.Minute)
	expr := slot.Format("4 15 2 1") + " *"
	task, err := store.CreateTask(TaskSpec{Name: "reminder", CronExpr: expr, Skill: "x", OneShot: true})
	if err != nil {
		t.Fatal(err)
	}
	created := float64(now.Add(-time.Hour).Unix())
	if _, err := store.db.Exec(`UPDATE scheduled_tasks SET created_at = ? WHERE id = ?`, created, task.ID); err != nil {
		t.Fatal(err)
	}
	// The previous process last swept the minute before the slot.
	if err := store.SetHeartbeat(slot.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	ran := 0
	r := NewRunner(store, func(context.Context, string, map[string]any) (any, error) { ran++; return "ok", nil }, "", time.Minute)
	r.tick()
	if ran != 1 {
		t.Fatalf("missed slot ran %d times, want 1", ran)
	}
	if hb, _ := store.Heartbeat(); hb.Before(now) {
		t.Fatalf("heartbeat = %v, want %v", hb, now)
	}
	// A second new process sweeps nothing new.
	r2 := NewRunner(store, func(context.Context, string, map[string]any) (any, error) { ran++; return "ok", nil }, "", time.Minute)
	r2.tick()
	if ran != 1 {
		t.Fatalf("slot ran again after another restart (%d)", ran)
	}
}

// Catch-up must not fire a task for a minute before it was created.
func TestTickCatchupSkipsSlotsBeforeCreation(t *testing.T) {
	store := newTestStore(t)
	now := time.Now().UTC().Truncate(time.Minute)
	slot := now.Add(-2 * time.Minute)
	if _, err := store.CreateTask(TaskSpec{Name: "new", CronExpr: slot.Format("4 15 2 1") + " *", Skill: "x"}); err != nil {
		t.Fatal(err)
	}
	_ = store.SetHeartbeat(slot.Add(-time.Minute))
	ran := 0
	NewRunner(store, func(context.Context, string, map[string]any) (any, error) { ran++; return "ok", nil }, "", time.Minute).tick()
	if ran != 0 {
		t.Fatalf("task fired for a slot before it existed")
	}
}

// Spring forward (2026-03-08, New York: 02:00 EST → 03:00 EDT): a fixed-time
// job at 02:30 runs at the first minute after the jump; wildcard jobs and
// other fixed times are unaffected.
func TestDSTSpringForwardRunsSkippedFixedTime(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip(err)
	}
	afterJump := minuteAt(t, "2026-03-08 07:00") // 03:00 EDT
	for expr, want := range map[string]bool{
		"30 2 * * *":   true,
		"0,45 2 8 3 *": true,
		"30 3 * * *":   false,
		"*/30 2 * * *": false, // wildcard minute: elapsed time, no catch-up
		"30 2 * * 1":   false, // the skipped day is a Sunday
		"30 2 9 3 *":   false,
	} {
		if _, got := latestMatchIn(expr, []time.Time{afterJump}, ny); got != want {
			t.Errorf("%q at the jump: got %v, want %v", expr, got, want)
		}
	}
	// Away from the jump nothing extra matches.
	if _, got := latestMatchIn("30 2 * * *", []time.Time{minuteAt(t, "2026-03-09 07:00")}, ny); got {
		t.Error("matched on an ordinary day")
	}
}

// Fall back (2026-11-01, New York: 02:00 EDT → 01:00 EST): 01:30 occurs twice;
// a fixed-time job runs at the first one only.
func TestDSTFallBackRunsFixedTimeOnce(t *testing.T) {
	first := float64(minuteAt(t, "2026-11-01 05:30").Unix()) // 01:30 EDT
	second := minuteAt(t, "2026-11-01 06:30")                // 01:30 EST
	task := &Task{CronExpr: "30 1 * * *", Timezone: "America/New_York", LastRunAt: &first}
	if _, err := time.LoadLocation(task.Timezone); err != nil {
		t.Skip(err)
	}
	if !repeatsWallMinute(task, second) {
		t.Fatal("fixed-time job ran again at the repeated 01:30")
	}
	if repeatsWallMinute(task, minuteAt(t, "2026-11-02 06:30")) {
		t.Fatal("next day's run suppressed")
	}
	wild := &Task{CronExpr: "*/30 * * * *", Timezone: "America/New_York", LastRunAt: &first}
	if repeatsWallMinute(wild, second) {
		t.Fatal("wildcard job suppressed; it follows elapsed time")
	}
}
