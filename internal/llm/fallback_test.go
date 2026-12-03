package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeChat is a scripted client: it fails with err when set, else answers
// reply. It counts calls and can report usage and a last call.
type fakeChat struct {
	callTracker
	model   string
	reply   string
	err     error
	noTools bool

	mu    sync.Mutex
	calls int
}

func (c *fakeChat) Model() string   { return c.model }
func (c *fakeChat) BaseURL() string { return "http://" + c.model }
func (c *fakeChat) CompleteJSON(m []Message) (string, float64, error) {
	return c.CompleteJSONContext(context.Background(), m)
}
func (c *fakeChat) CompleteJSONContext(ctx context.Context, _ []Message) (string, float64, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	c.noteCall(ctx, c.err)
	if c.err != nil {
		return "", 0, c.err
	}
	if rec := c.usageRecorder(); rec != nil {
		rec(Usage{Model: c.model, PromptTokens: 1})
	}
	return c.reply, 0.1, nil
}
func (c *fakeChat) CompleteTools(ctx context.Context, m []Message, _ []ToolSpec) (Completion, error) {
	if c.noTools {
		return Completion{}, ErrToolsUnsupported
	}
	raw, el, err := c.CompleteJSONContext(ctx, m)
	return Completion{Content: raw, ElapsedSec: el}, err
}
func (c *fakeChat) n() int { c.mu.Lock(); defer c.mu.Unlock(); return c.calls }

// plainClient implements only ChatClient (no context, no tools).
type plainClient struct{ model, reply string }

func (p plainClient) CompleteJSON([]Message) (string, float64, error) { return p.reply, 0, nil }
func (p plainClient) Model() string                                   { return p.model }
func (p plainClient) BaseURL() string                                 { return "" }

var hi = []Message{{Role: "user", Content: "hi"}}

func newPair(cooldown time.Duration) (*FallbackChat, *fakeChat, *fakeChat, *time.Time) {
	p := &fakeChat{model: "kimi", reply: "primary"}
	s := &fakeChat{model: "llama", reply: "secondary"}
	f := NewFallbackChat(p, cooldown, s)
	clock := time.Unix(1_800_000_000, 0)
	f.now = func() time.Time { return clock }
	return f, p, s, &clock
}

func TestFallbackPrimaryHealthy(t *testing.T) {
	f, p, s, _ := newPair(time.Minute)
	raw, _, err := f.CompleteJSON(hi)
	if err != nil || raw != "primary" || p.n() != 1 || s.n() != 0 {
		t.Fatalf("raw %q err %v primary %d secondary %d", raw, err, p.n(), s.n())
	}
	if f.Model() != "kimi" || f.BaseURL() != "http://kimi" || f.State().Active {
		t.Fatalf("model %s, state %+v", f.Model(), f.State())
	}
}

func TestFallbackSwitchesAndCoolsDown(t *testing.T) {
	f, p, s, clock := newPair(time.Minute)
	var events []FallbackEvent
	f.OnEvent(func(ev FallbackEvent) { events = append(events, ev) })
	p.err = errors.New("openai status 429: quota exceeded")

	var served string
	ctx := WithServedSink(context.Background(), func(m string) { served = m })
	raw, _, err := f.CompleteJSONContext(ctx, hi)
	if err != nil || raw != "secondary" || served != "llama" {
		t.Fatalf("raw %q err %v served %q", raw, err, served)
	}
	st := f.State()
	if !st.Active || st.ServingModel != "llama" || st.Served != 1 || !st.Tiers[0].Cooling ||
		!strings.Contains(st.Tiers[0].Reason, "quota exceeded") || !st.Tiers[0].Until.Equal(clock.Add(time.Minute)) {
		t.Fatalf("state after switch: %+v", st)
	}
	if len(events) != 1 || events[0].Kind != "fallback" || events[0].From != "kimi" || events[0].To != "llama" {
		t.Fatalf("events %+v", events)
	}
	if f.Model() != "llama" {
		t.Fatalf("Model during cooldown = %s", f.Model())
	}

	// During the cooldown the primary is not called at all, and no new event fires.
	*clock = clock.Add(30 * time.Second)
	if raw, _, _ := f.CompleteJSON(hi); raw != "secondary" || p.n() != 1 || len(events) != 1 {
		t.Fatalf("cooldown call: raw %q, primary calls %d, events %d", raw, p.n(), len(events))
	}

	// After it, a recovered primary serves again and says so.
	*clock = clock.Add(31 * time.Second)
	p.err = nil
	if raw, _, _ := f.CompleteJSON(hi); raw != "primary" || p.n() != 2 || s.n() != 2 {
		t.Fatalf("after cooldown: raw %q primary %d secondary %d", raw, p.n(), s.n())
	}
	if f.State().Active || f.Model() != "kimi" {
		t.Fatalf("still active after recovery: %+v", f.State())
	}
	if len(events) != 2 || events[1].Kind != "recovered" || events[1].From != "kimi" {
		t.Fatalf("events %+v", events)
	}
}

func TestFallbackChainOfThree(t *testing.T) {
	p := &fakeChat{model: "kimi", err: errors.New("503")}
	zen := &fakeChat{model: "sonnet", err: errors.New("401")}
	local := &fakeChat{model: "llama", reply: "local"}
	f := NewFallbackChat(p, time.Minute, zen, local)
	raw, _, err := f.CompleteJSON(hi)
	if err != nil || raw != "local" {
		t.Fatalf("raw %q err %v", raw, err)
	}
	st := f.State()
	if st.ServingModel != "llama" || !st.Tiers[0].Cooling || !st.Tiers[1].Cooling || st.Tiers[2].Cooling {
		t.Fatalf("state %+v", st)
	}
	// While both are cooling, calls go straight to the third.
	_, _, _ = f.CompleteJSON(hi)
	if p.n() != 1 || zen.n() != 1 || local.n() != 2 {
		t.Fatalf("calls %d/%d/%d", p.n(), zen.n(), local.n())
	}
	if len(f.Clients()) != 3 || f.Primary() != ChatClient(p) {
		t.Fatal("Clients/Primary")
	}
}

func TestFallbackAllCoolingStillTries(t *testing.T) {
	f, p, s, _ := newPair(time.Minute)
	var events []FallbackEvent
	f.OnEvent(func(ev FallbackEvent) { events = append(events, ev) })
	p.err, s.err = errors.New("primary 503"), errors.New("connection refused")
	_, _, err := f.CompleteJSON(hi)
	if err == nil || !strings.Contains(err.Error(), "every model failed") ||
		!strings.Contains(err.Error(), "connection refused") || !strings.Contains(err.Error(), "primary 503") {
		t.Fatalf("err = %v", err)
	}
	if f.State().Served != 0 {
		t.Fatalf("a failed call was counted: %+v", f.State())
	}
	if len(events) != 1 || events[0].Kind != "outage" {
		t.Fatalf("events %+v", events)
	}
	// Everything is cooling, but a call still tries the chain in order —
	// and a repeat outage does not alert again.
	_, _, _ = f.CompleteJSON(hi)
	if p.n() != 2 || s.n() != 2 || len(events) != 1 {
		t.Fatalf("calls %d/%d events %d", p.n(), s.n(), len(events))
	}
	// The fallback coming back ends the outage with a fallback event.
	s.err = nil
	if raw, _, _ := f.CompleteJSON(hi); raw != "secondary" {
		t.Fatalf("raw %q", raw)
	}
	if len(events) != 2 || events[1].Kind != "fallback" || events[1].To != "llama" {
		t.Fatalf("events %+v", events)
	}
}

func TestFallbackSingleClientError(t *testing.T) {
	f := NewFallbackChat(&fakeChat{model: "solo", err: errors.New("down")}, time.Minute)
	if _, _, err := f.CompleteJSON(hi); err == nil || err.Error() != "solo: down" {
		t.Fatalf("err = %v", err)
	}
}

func TestFallbackSkipsCallerErrors(t *testing.T) {
	f, _, s, _ := newPair(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := f.CompleteJSONContext(ctx, hi); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if s.n() != 0 || f.State().Active {
		t.Fatal("a cancelled call fell back")
	}
}

func TestFallbackForceAndSkipPrimary(t *testing.T) {
	f, p, s, _ := newPair(time.Minute)
	if raw, _, _ := f.CompleteJSONContext(WithSkipPrimary(context.Background()), hi); raw != "secondary" || p.n() != 0 {
		t.Fatalf("skip primary: raw %q primary calls %d", raw, p.n())
	}
	f.ForceFallback(true)
	st := f.State()
	if !st.Forced || !st.Active || f.Model() != "llama" {
		t.Fatalf("forced state %+v", st)
	}
	if raw, _, _ := f.CompleteJSON(hi); raw != "secondary" || p.n() != 0 || s.n() != 2 {
		t.Fatalf("forced call: raw %q", raw)
	}
	f.ForceFallback(false)
	if raw, _, _ := f.CompleteJSON(hi); raw != "primary" || f.State().Forced {
		t.Fatalf("released: raw %q", raw)
	}
	// Forcing a chain without fallbacks, or skipping its primary, is a no-op.
	solo := NewFallbackChat(&fakeChat{model: "solo", reply: "solo"}, time.Minute)
	solo.ForceFallback(true)
	if raw, _, _ := solo.CompleteJSONContext(WithSkipPrimary(context.Background()), hi); raw != "solo" || solo.State().Forced {
		t.Fatalf("solo: %q %+v", raw, solo.State())
	}
}

func TestFallbackTools(t *testing.T) {
	f, p, s, _ := newPair(time.Minute)

	// ErrToolsUnsupported from the primary goes back to the agent, which switches protocol.
	p.noTools = true
	if _, err := f.CompleteTools(context.Background(), hi, nil); !errors.Is(err, ErrToolsUnsupported) || errors.Is(err, ErrFallbackToolsUnsupported) {
		t.Fatalf("err = %v", err)
	}
	if s.n() != 0 {
		t.Fatal("tools-unsupported fell back")
	}

	p.noTools, p.err = false, errors.New("500")
	comp, err := f.CompleteTools(context.Background(), hi, nil)
	if err != nil || comp.Content != "secondary" {
		t.Fatalf("comp %+v err %v", comp, err)
	}

	// A fallback without native tools reports it as the fallback's lack.
	g := NewFallbackChat(&fakeChat{model: "a", err: errors.New("down")}, time.Minute, plainClient{model: "b"})
	if _, err := g.CompleteTools(context.Background(), hi, nil); !errors.Is(err, ErrToolsUnsupported) || !errors.Is(err, ErrFallbackToolsUnsupported) {
		t.Fatalf("plain secondary: %v", err)
	}
	if raw, _, err := g.CompleteJSON(hi); err != nil || raw != "" {
		t.Fatalf("plain secondary JSON: %q %v", raw, err)
	}
	h := NewFallbackChat(&fakeChat{model: "a", err: errors.New("down")}, time.Minute, &fakeChat{model: "b", noTools: true})
	if _, err := h.CompleteTools(context.Background(), hi, nil); !errors.Is(err, ErrFallbackToolsUnsupported) {
		t.Fatalf("toolless secondary: %v", err)
	}
}

func TestFallbackStatusAndUsage(t *testing.T) {
	f, p, _, _ := newPair(0) // no cooldown: primary tried every call
	if _, ok := f.LastCall(); ok {
		t.Fatal("LastCall before any call")
	}
	var models []string
	f.SetUsageRecorder(func(u Usage) { models = append(models, u.Model) })

	_, _, _ = f.CompleteJSON(hi)
	p.err = errors.New("down")
	_, _, _ = f.CompleteJSON(hi)
	if strings.Join(models, ",") != "kimi,llama" {
		t.Fatalf("recorded %v", models)
	}
	st, ok := f.LastCall()
	if !ok || st.OK || st.Error != "down" {
		t.Fatalf("LastCall reports the primary: %+v", st)
	}
	if f.State().Active {
		t.Fatal("zero cooldown left the fallback active")
	}
	p.err = nil
	if raw, _, _ := f.CompleteJSON(hi); raw != "primary" {
		t.Fatalf("zero cooldown did not retry the primary: %q", raw)
	}
	// A primary that cannot report its last call reports none.
	if _, ok := NewFallbackChat(plainClient{model: "x"}, 0, p).LastCall(); ok {
		t.Fatal("plain primary reported a last call")
	}
}

func TestFallbackSetAndListModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("list request %s auth %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"kimi-k3"},{"id":"glm-5"}]}`))
	}))
	defer srv.Close()
	f := NewFallbackChat(NewOpenAIChat("k", srv.URL, "kimi-k3", "", "", nil, 5), time.Minute, plainClient{model: "b"})
	names, err := f.ListModels(context.Background())
	if err != nil || strings.Join(names, ",") != "kimi-k3,glm-5" {
		t.Fatalf("names %v err %v", names, err)
	}
	if err := f.SetModel("glm-5"); err != nil || f.Model() != "glm-5" || f.State().PrimaryModel != "glm-5" {
		t.Fatalf("SetModel: %v, model %s", err, f.Model())
	}
	if err := f.SetModel("  "); err == nil {
		t.Fatal("empty model accepted")
	}
	g := NewFallbackChat(plainClient{model: "a"}, time.Minute)
	if err := g.SetModel("x"); err == nil {
		t.Fatal("plain client switched models")
	}
	if _, err := g.ListModels(context.Background()); err == nil {
		t.Fatal("plain client listed models")
	}
}

// Concurrent calls during a switch must not race (run with -race).
func TestFallbackConcurrent(t *testing.T) {
	f, p, _, _ := newPair(time.Minute)
	f.now = time.Now
	f.OnEvent(func(FallbackEvent) {})
	p.err = errors.New("down")
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if raw, _, err := f.CompleteJSON(hi); err != nil || raw != "secondary" {
				t.Errorf("raw %q err %v", raw, err)
			}
			_ = f.State()
			_ = f.Model()
		}()
	}
	wg.Wait()
}
