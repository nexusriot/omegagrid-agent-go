package llm

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// FallbackChat sends every call down a chain of clients: the primary first,
// then each fallback in order until one answers. A client that fails is
// skipped for the cooldown — its own retries already cost seconds per call,
// and a provider that just answered 429 or 5xx rarely recovers within one
// agent run — and is tried again on the first call after it.
//
// Errors the caller caused (a cancelled context) and ErrToolsUnsupported
// (the agent switches protocol on it) are returned as they are, never retried
// down the chain. When every client is cooling down they are all tried
// anyway, in order: an attempt beats failing without one.
type FallbackChat struct {
	clients  []ChatClient // [0] is the primary
	cooldown time.Duration
	now      func() time.Time // tests override

	mu         sync.Mutex
	tiers      []tierState
	served     int64     // calls a fallback has served
	lastServe  time.Time // when a fallback last served a call
	forceStart int       // first client tried; 0 = normal
	down       bool      // the primary has failed and not yet recovered
	outage     bool      // every client failed on the latest call
	onEvent    func(FallbackEvent)
}

type tierState struct {
	until  time.Time // skipped while now < until
	reason string    // the failure that started the cooldown
}

// NewFallbackChat chains primary with fallbacks, tried in order. cooldown <=
// 0 means every client is tried in order on every call.
func NewFallbackChat(primary ChatClient, cooldown time.Duration, fallbacks ...ChatClient) *FallbackChat {
	clients := append([]ChatClient{primary}, fallbacks...)
	return &FallbackChat{clients: clients, cooldown: cooldown, now: time.Now, tiers: make([]tierState, len(clients))}
}

// FallbackEvent reports a change in which client serves.
type FallbackEvent struct {
	Kind   string // "fallback" (primary failed, From→To), "recovered" (primary answers again), "outage" (every client failed)
	From   string
	To     string
	Reason string
}

// OnEvent installs fn, called (synchronously, outside locks) on every
// FallbackEvent. Used for alerts.
func (f *FallbackChat) OnEvent(fn func(FallbackEvent)) {
	f.mu.Lock()
	f.onEvent = fn
	f.mu.Unlock()
}

func (f *FallbackChat) emit(ev FallbackEvent) {
	f.mu.Lock()
	fn := f.onEvent
	f.mu.Unlock()
	if fn != nil {
		fn(ev)
	}
}

// Clients returns the chain, primary first.
func (f *FallbackChat) Clients() []ChatClient { return append([]ChatClient(nil), f.clients...) }

// Primary is the first client of the chain.
func (f *FallbackChat) Primary() ChatClient { return f.clients[0] }

// order returns the client indexes to try, available ones first (in chain
// order), then the cooling ones as a last resort.
func (f *FallbackChat) order(start int) []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceStart > start {
		start = f.forceStart
	}
	now := f.now()
	var ready, cooling []int
	for i := start; i < len(f.clients); i++ {
		if now.Before(f.tiers[i].until) {
			cooling = append(cooling, i)
		} else {
			ready = append(ready, i)
		}
	}
	return append(ready, cooling...)
}

// Model is the model the next call would go to first.
func (f *FallbackChat) Model() string { return f.clients[f.order(0)[0]].Model() }

func (f *FallbackChat) BaseURL() string { return f.clients[0].BaseURL() }

// SetModel switches the primary's model at runtime, when it supports it.
func (f *FallbackChat) SetModel(model string) error { return SetModel(f.clients[0], model) }

// ForceFallback pins the chain to start at its first fallback (on=true), so
// the primary is not called at all, or returns it to normal (on=false).
func (f *FallbackChat) ForceFallback(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forceStart = 0
	if on && len(f.clients) > 1 {
		f.forceStart = 1
	}
}

// TierStatus is one client of the chain, as /api/status reports it.
type TierStatus struct {
	Model   string
	Cooling bool
	Until   time.Time
	Reason  string
}

// FallbackState is what /api/status reports about the chain.
type FallbackState struct {
	PrimaryModel string
	ServingModel string // the client the next call goes to first
	Active       bool   // a fallback is serving instead of the primary
	Forced       bool   // ForceFallback(true) is in effect
	Tiers        []TierStatus
	Served       int64     // calls the fallbacks have served since start
	LastServed   time.Time // zero if they never have
}

// State snapshots the chain for status reporting.
func (f *FallbackChat) State() FallbackState {
	serving := f.order(0)[0]
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	st := FallbackState{
		PrimaryModel: f.clients[0].Model(), ServingModel: f.clients[serving].Model(),
		Active: serving != 0, Forced: f.forceStart > 0,
		Served: f.served, LastServed: f.lastServe,
	}
	for i, c := range f.clients {
		t := TierStatus{Model: c.Model()}
		if now.Before(f.tiers[i].until) {
			t.Cooling, t.Until, t.Reason = true, f.tiers[i].until, f.tiers[i].reason
		}
		st.Tiers = append(st.Tiers, t)
	}
	return st
}

// LastCall reports the primary's last call: /health's "main model" line.
func (f *FallbackChat) LastCall() (CallStatus, bool) {
	if sr, ok := f.clients[0].(StatusReporter); ok {
		return sr.LastCall()
	}
	return CallStatus{}, false
}

// SetUsageRecorder installs fn on every client, so the usage ledger sees
// every completion whichever client served it.
func (f *FallbackChat) SetUsageRecorder(fn func(Usage)) {
	for _, c := range f.clients {
		if r, ok := c.(UsageRecording); ok {
			r.SetUsageRecorder(fn)
		}
	}
}

// ListModels lists the primary's models, when it can.
func (f *FallbackChat) ListModels(ctx context.Context) ([]string, error) {
	if l, ok := f.clients[0].(ModelLister); ok {
		return l.ListModels(ctx)
	}
	return nil, errors.New("the primary provider cannot list its models")
}

// shouldFallback reports whether err warrants trying the next client.
func shouldFallback(ctx context.Context, err error) bool {
	return err != nil && ctx.Err() == nil && !errors.Is(err, ErrToolsUnsupported)
}

// run tries the chain in order until a client answers. call invokes one.
func run[T any](f *FallbackChat, ctx context.Context, call func(int, ChatClient) (T, error)) (T, error) {
	start := 0
	if skipPrimary(ctx) && len(f.clients) > 1 {
		start = 1
	}
	var zero T
	var errs []string
	var firstFail *FallbackEvent
	for _, i := range f.order(start) {
		c := f.clients[i]
		out, err := call(i, c)
		if err == nil {
			f.succeeded(ctx, i, firstFail)
			return out, nil
		}
		if !shouldFallback(ctx, err) {
			return zero, err
		}
		reason := truncate(err.Error(), 300)
		f.mu.Lock()
		f.tiers[i] = tierState{until: f.now().Add(f.cooldown), reason: reason}
		primaryFirstFail := i == 0 && !f.down
		if i == 0 {
			f.down = true
		}
		f.mu.Unlock()
		if primaryFirstFail {
			firstFail = &FallbackEvent{Kind: "fallback", From: c.Model(), Reason: reason}
		}
		errs = append(errs, c.Model()+": "+truncate(err.Error(), 200))
		if len(f.clients) > 1 {
			log.Printf("llm: %s failed (%s); trying the next model, cooldown %s", c.Model(), truncate(err.Error(), 200), f.cooldown)
		}
	}
	f.mu.Lock()
	newOutage := !f.outage
	f.outage = true
	f.mu.Unlock()
	if newOutage && len(f.clients) > 1 {
		f.emit(FallbackEvent{Kind: "outage", From: f.clients[0].Model(), Reason: strings.Join(errs, "; ")})
	}
	if len(errs) == 1 {
		return zero, fmt.Errorf("%s", errs[0])
	}
	return zero, fmt.Errorf("every model failed: %s", strings.Join(errs, "; "))
}

// succeeded books a successful call on client i and emits the events the
// transition implies.
func (f *FallbackChat) succeeded(ctx context.Context, i int, firstFail *FallbackEvent) {
	f.mu.Lock()
	wasOutage := f.outage
	f.outage = false
	recovered := i == 0 && f.down
	if i == 0 {
		f.down = false
	} else {
		f.served++
		f.lastServe = f.now()
	}
	f.mu.Unlock()
	if i > 0 {
		noteServed(ctx, f.clients[i].Model())
	}
	switch {
	case firstFail != nil && i > 0:
		firstFail.To = f.clients[i].Model()
		f.emit(*firstFail)
	case wasOutage && i > 0:
		f.emit(FallbackEvent{Kind: "fallback", From: f.clients[0].Model(), To: f.clients[i].Model(),
			Reason: "service restored on a fallback after an outage"})
	}
	if recovered {
		f.emit(FallbackEvent{Kind: "recovered", From: f.clients[0].Model()})
	}
}

func (f *FallbackChat) CompleteJSON(messages []Message) (string, float64, error) {
	return f.CompleteJSONContext(context.Background(), messages)
}

type completeResult struct {
	raw     string
	elapsed float64
}

// CompleteJSONContext implements ContextChatClient.
func (f *FallbackChat) CompleteJSONContext(ctx context.Context, messages []Message) (string, float64, error) {
	r, err := run(f, ctx, func(_ int, c ChatClient) (completeResult, error) {
		raw, el, err := Complete(ctx, c, messages)
		return completeResult{raw, el}, err
	})
	return r.raw, r.elapsed, err
}

// CompleteTools implements ToolChatClient. A client without native tools
// answers ErrToolsUnsupported, which the agent handles by switching to the
// JSON envelope.
func (f *FallbackChat) CompleteTools(ctx context.Context, messages []Message, tools []ToolSpec) (Completion, error) {
	return run(f, ctx, func(i int, c ChatClient) (Completion, error) {
		var comp Completion
		var err error
		if tc, ok := c.(ToolChatClient); ok {
			comp, err = tc.CompleteTools(ctx, messages, tools)
		} else {
			err = fmt.Errorf("%s: %w", c.Model(), ErrToolsUnsupported)
		}
		if i > 0 && errors.Is(err, ErrToolsUnsupported) {
			// Only a stand-in lacks tools: the agent should switch to the
			// envelope for this run, not for the rest of the process.
			err = fmt.Errorf("%w: %w", ErrFallbackToolsUnsupported, err)
		}
		return comp, err
	})
}

// ErrFallbackToolsUnsupported wraps ErrToolsUnsupported when it came from a
// fallback model, whose lack of native tools says nothing about the primary.
var ErrFallbackToolsUnsupported = errors.New("fallback model does not support native tool calling")

type servedSinkKey struct{}

// WithServedSink returns a context whose completions report the model that
// served them when it was not the primary one, so a run can say it was
// answered by a fallback.
func WithServedSink(ctx context.Context, fn func(model string)) context.Context {
	return context.WithValue(ctx, servedSinkKey{}, fn)
}

func noteServed(ctx context.Context, model string) {
	if fn, _ := ctx.Value(servedSinkKey{}).(func(string)); fn != nil {
		fn(model)
	}
}

type skipPrimaryKey struct{}

// WithSkipPrimary returns a context whose completions start at the first
// fallback, leaving the primary's quota alone (the scheduler's quota guard).
// Without a fallback chain it has no effect.
func WithSkipPrimary(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipPrimaryKey{}, true)
}

func skipPrimary(ctx context.Context) bool {
	v, _ := ctx.Value(skipPrimaryKey{}).(bool)
	return v
}
