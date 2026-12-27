package routing_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// Failover-executor contract tests, RED-GREEN. Derived from the documented
// early-stream and retry bounds:
//
//	Position  Early-stream failures (before first content byte: 408/429/5xx/
//	          TLS reset) are safe to retry/fail over. Mid-stream failures are
//	          never retried or swapped — stop cleanly, surface the error.
//	Budgets   Retry budgets: max 1–2 retries per provider, max 2–3 providers
//	          total, backoff ceiling 2–4 s, total timeout including TTFT.
//	Streams   A dispatch failure (nothing sent) retries the same provider
//	          within the budget, then fails over. Once an event has been
//	          delivered, a failure is terminal.
//
// The executor defaults below sit at the upper end of those bounds:
// MaxRetriesPerProvider=2 (the upper end of 1–2), MaxProviders=3,
// BackoffCeiling=3s (inside 2–4 s).

// scriptedProvider serves a queue of per-attempt results for the executor
// tests: behavior is scripted up front, never derived from the code under
// test.
type scriptedProvider struct {
	id string
	// caps: reported Capabilities (zero value = none; needed by rows that
	// combine scripted success behavior with a capability profile).
	caps provider.Capabilities
	// completeErrs: per-attempt Complete results (nil = success; entries
	// exhausted → success).
	completeErrs []error
	// streamErr: per-attempt Stream dispatch errors.
	streamErr []error
	// streamScript: per-attempt event sequences (default: start + done).
	streamScript [][]ir.StreamEvent

	calls       int
	cancelCalls int // invocations of the cancel func handed out by Stream
	// requests records each dispatched request (model identity assertions:
	// what wire name the executor stamped).
	requests []ir.Request
}

// Calls exposes the attempt counter to the pipeline determinism suite
// (which asserts attempted providers via the interface, not the type).
func (p *scriptedProvider) Calls() int { return p.calls }

func (p *scriptedProvider) ID() string                                 { return p.id }
func (p *scriptedProvider) Capabilities() provider.Capabilities        { return p.caps }
func (p *scriptedProvider) RefreshCredentials(_ context.Context) error { return nil }

func (p *scriptedProvider) Complete(_ context.Context, req ir.Request) (ir.Response, error) {
	i := p.calls
	p.calls++
	p.requests = append(p.requests, req)
	if i < len(p.completeErrs) && p.completeErrs[i] != nil {
		return ir.Response{}, p.completeErrs[i]
	}
	return ir.Response{ID: "ok"}, nil
}

// countingCancel returns a cancel func that records its invocations on p
// (leak probe: the executor must release a failed attempt's upstream
// resources when failing over).
func (p *scriptedProvider) countingCancel() func() {
	return func() { p.cancelCalls++ }
}

func (p *scriptedProvider) Stream(_ context.Context, req ir.Request) (<-chan ir.StreamEvent, func(), error) {
	i := p.calls
	p.calls++
	p.requests = append(p.requests, req)
	if i < len(p.streamErr) && p.streamErr[i] != nil {
		return nil, p.countingCancel(), p.streamErr[i]
	}
	script := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "ok"}},
		{Type: ir.Done},
	}
	if i < len(p.streamScript) && p.streamScript[i] != nil {
		script = p.streamScript[i]
	}
	ch := make(chan ir.StreamEvent, len(script))
	for _, ev := range script {
		ch <- ev
	}
	close(ch)
	return ch, p.countingCancel(), nil
}

// upErr builds a typed upstream error.
func upErr(status int, code string) error {
	return &provider.UpstreamError{HTTPStatus: status, Code: code, Message: "test"}
}

// newExecutor wires a fresh executor around the given providers.
func newExecutor(t *testing.T, provs ...provider.Provider) *routing.Executor {
	t.Helper()
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry: regOf(provs...),
		Health:   routing.NewHealthTracker(),
		// Backoff is behavior-relevant, not timing-relevant here: no real
		// waiting in tests (deterministic).
		RetrySleeper: func(time.Duration) {},
	})
	return e
}

// regOf builds a registry holding provs.
func regOf(provs ...provider.Provider) provider.Registry {
	reg := provider.NewRegistry()
	for _, p := range provs {
		reg.Register(p)
	}
	return reg
}

// hasEvent reports whether trace contains an event of the given type.
func hasEvent(trace *routing.Trace, typ routing.EventType) bool {
	for _, ev := range trace.Events() {
		if ev.Type == typ {
			return true
		}
	}
	return false
}

// chain builds a chain of provider IDs on one model.
func chain(ids ...string) []routing.ChainEntry {
	out := make([]routing.ChainEntry, len(ids))
	for i, id := range ids {
		out[i] = routing.ChainEntry{ProviderID: id, Model: "m"}
	}
	return out
}

// TestExecutor_NonStreaming_FailoverOnServerError: a 500 gets the initial
// attempt plus MaxRetriesPerProvider same-provider retries; only then does the
// chain move to the next entry.
func TestExecutor_NonStreaming_FailoverOnServerError(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{upErr(500, "server_error"), upErr(500, "server_error"), upErr(500, "server_error")}}
	p2 := &scriptedProvider{id: "p2"}
	e := newExecutor(t, p1, p2)

	resp, trace, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil || resp.ID != "ok" {
		t.Fatalf("Execute = %+v, %v; want p2 success", resp, err)
	}
	if p1.calls != 3 {
		t.Errorf("p1.calls = %d, want 3 (initial + MaxRetriesPerProvider)", p1.calls)
	}
	// The trace: attempt p1 → failed → retry → attempt p1 → failed → retry →
	// attempt p1 → failed → failover → attempt p2.
	events := trace.Events()
	want := []routing.EventType{
		routing.EventAttempt, routing.EventFailed, routing.EventRetry,
		routing.EventAttempt, routing.EventFailed, routing.EventRetry,
		routing.EventAttempt, routing.EventFailed, routing.EventFailover, routing.EventAttempt,
	}
	if len(events) < len(want) {
		t.Fatalf("trace events = %+v, want at least %v", events, want)
	}
	for i, wt := range want {
		if events[i].Type != wt {
			t.Errorf("event[%d] = %s, want %s (all: %+v)", i, events[i].Type, wt, events)
		}
	}
}

// TestExecutor_NonStreaming_ContentFilterNeverFailsOver: content_filter
// is terminal across the whole chain — the same prompt triggers the same
// filter elsewhere.
func TestExecutor_NonStreaming_ContentFilterNeverFailsOver(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{upErr(400, "content_filter")}}
	p2 := &scriptedProvider{id: "p2"}
	e := newExecutor(t, p1, p2)

	_, _, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err == nil {
		t.Fatal("content_filter must terminate the request, not fail over")
	}
	if p2.calls != 0 {
		t.Errorf("p2 was called %d times; content_filter must never reach the next provider", p2.calls)
	}
}

// TestExecutor_NonStreaming_RateLimitRetriesThenFailsOver: 429 retries
// the same provider within the budget, then fails over once the budget
// is spent (a rate limit retries the same provider, then the budget ends).
func TestExecutor_NonStreaming_RateLimitRetriesThenFailsOver(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{
		upErr(429, ""), upErr(429, ""), upErr(429, ""),
	}}
	p2 := &scriptedProvider{id: "p2"}
	e := newExecutor(t, p1, p2)

	_, trace, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil || p2.calls == 0 {
		t.Fatalf("Execute err = %v, p2.calls = %d; want success via p2 after budget exhaustion", err, p2.calls)
	}
	// Default budget: 2 retries on p1 before failover.
	if p1.calls != 3 {
		t.Errorf("p1.calls = %d, want 3 (initial + 2 retries)", p1.calls)
	}
	if !hasEvent(trace, routing.EventRetry) {
		t.Error("trace must record same-provider retries (never silent)")
	}
}

// TestExecutor_NonStreaming_RateLimitRetrySucceeds: when the same
// provider recovers within the budget, no failover happens at all.
func TestExecutor_NonStreaming_RateLimitRetrySucceeds(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{upErr(429, ""), nil}}
	p2 := &scriptedProvider{id: "p2"}
	e := newExecutor(t, p1, p2)

	resp, trace, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil || resp.ID != "ok" {
		t.Fatalf("Execute = %+v, %v; want p1 success on retry", resp, err)
	}
	if p2.calls != 0 {
		t.Errorf("p2.calls = %d; recovery within budget must not fail over", p2.calls)
	}
	if !hasEvent(trace, routing.EventRetry) {
		t.Error("trace must record the retry")
	}
}

// TestExecute_ServerErrorRetriesSameProviderThenFailsOver: a server error is
// retried on the same provider within the budget — a transient 500 recovers
// without a chain swap, a permanent one spends 1+MaxRetriesPerProvider
// attempts before the next entry serves.
func TestExecute_ServerErrorRetriesSameProviderThenFailsOver(t *testing.T) {
	t.Run("transient 500 recovers on the retry", func(t *testing.T) {
		p1 := &scriptedProvider{id: "p1", completeErrs: []error{upErr(500, "")}}
		p2 := &scriptedProvider{id: "p2"}
		e := newExecutor(t, p1, p2)

		resp, trace, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
		if err != nil || resp.ID != "ok" {
			t.Fatalf("Execute = %+v, %v; want p1 success on the retry", resp, err)
		}
		if p1.calls != 2 {
			t.Errorf("p1.calls = %d, want 2 (the 500 plus one same-provider retry)", p1.calls)
		}
		if p2.calls != 0 {
			t.Errorf("p2.calls = %d; recovery within the budget must not fail over", p2.calls)
		}
		if !hasEvent(trace, routing.EventRetry) {
			t.Error("trace must record the same-provider retry")
		}
	})

	t.Run("permanent 500 spends the budget before the next entry", func(t *testing.T) {
		p1 := &scriptedProvider{id: "p1", completeErrs: []error{upErr(500, ""), upErr(500, ""), upErr(500, "")}}
		p2 := &scriptedProvider{id: "p2"}
		e := newExecutor(t, p1, p2)

		resp, trace, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
		if err != nil || resp.ID != "ok" {
			t.Fatalf("Execute = %+v, %v; want p2 success after the spent budget", resp, err)
		}
		if p1.calls != 3 {
			t.Errorf("p1.calls = %d, want 3 (initial + MaxRetriesPerProvider)", p1.calls)
		}
		if p2.calls != 1 {
			t.Errorf("p2.calls = %d, want 1 (the entry after the spent budget)", p2.calls)
		}
		if !hasEvent(trace, routing.EventFailover) {
			t.Error("trace must record the failover after the retry budget")
		}
	})
}

// TestExecutor_NonStreaming_BudgetExhaustionTerminal: when the whole
// chain exhausts its budgets, the last attempt's error is the terminal
// error (no silent default, no endless loop).
func TestExecutor_NonStreaming_BudgetExhaustionTerminal(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{upErr(500, ""), upErr(500, ""), upErr(500, "")}}
	e := newExecutor(t, p1)

	_, _, err := e.Execute(context.Background(), chain("p1"), ir.Request{Model: "m"})
	if err == nil {
		t.Fatal("budget exhaustion must surface the terminal error")
	}
}

// TestExecutor_NonStreaming_ClientErrorTerminal: 401 never retried,
// never failed over.
func TestExecutor_NonStreaming_ClientErrorTerminal(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{upErr(401, "")}}
	p2 := &scriptedProvider{id: "p2"}
	e := newExecutor(t, p1, p2)

	_, _, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err == nil {
		t.Fatal("client error must be terminal")
	}
	if p2.calls != 0 {
		t.Errorf("p2.calls = %d; client error must never fail over", p2.calls)
	}
}

// TestExecutor_NonStreaming_HealthReportedPerAttempt: failures count
// toward the breaker; a success closes it again. The 500 is retried and the
// retry succeeds, so the walk reports one failure and then the success.
func TestExecutor_NonStreaming_HealthReportedPerAttempt(t *testing.T) {
	h := routing.NewHealthTracker()
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{upErr(500, "")}}
	p2 := &scriptedProvider{id: "p2"}
	e := routing.NewExecutor(routing.ExecutorConfig{Registry: regOf(p1, p2), Health: h})

	if _, _, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if h.Cooldown("p1") {
		t.Error("one failure must not open the breaker (threshold 3)")
	}
	h.ReportFailure("p1")
	h.ReportFailure("p1")
	h.ReportFailure("p1")
	if !h.Cooldown("p1") {
		t.Error("three consecutive failures must open the breaker")
	}
	if _, _, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"}); err != nil {
		t.Fatalf("Execute with open breaker: %v", err)
	}
	// p1 succeeded in the second Execute → breaker closed.
	if h.Cooldown("p1") {
		t.Error("success must reset the breaker")
	}
}

// TestExecutor_NonStreaming_RetryAfterHonoredAndCapped: a Retry-After the
// upstream advertises inside our backoff budget drives the retry delay.
func TestExecutor_NonStreaming_RetryAfterHonoredAndCapped(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{
		&provider.UpstreamError{HTTPStatus: 429, RetryAfter: 1200 * time.Millisecond, Message: "slow down"},
		nil,
	}}
	var slept []time.Duration
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p1),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
	})
	if _, _, err := e.Execute(context.Background(), chain("p1"), ir.Request{Model: "m"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(slept) != 1 || slept[0] != 1200*time.Millisecond {
		t.Errorf("slept = %v, want exactly [1.2s]", slept)
	}
}

// TestExecutor_NonStreaming_AnnouncedResetBeyondTheBudgetIsNotARetry: a
// provider that says it will be back in 90 seconds has told us it is not coming
// back within the three we are willing to wait. Sleeping the ceiling and asking
// again is a round trip against an account we already know is out; the account
// is cooled for as long as it asked, and the request moves on.
func TestExecutor_NonStreaming_AnnouncedResetBeyondTheBudgetIsNotARetry(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{
		&provider.UpstreamError{HTTPStatus: 429, RetryAfter: 90 * time.Second, Message: "daily quota reached"},
	}}
	p2 := &scriptedProvider{id: "p2"}

	var slept []time.Duration
	health := routing.NewHealthTracker()
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p1, p2),
		Health:       health,
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
	})

	if _, _, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(slept) != 0 {
		t.Errorf("slept = %v, want no wait: the reset is beyond anything we would wait for", slept)
	}
	if p1.calls != 1 {
		t.Errorf("p1 attempts = %d, want 1 (no retry inside a hopeless window)", p1.calls)
	}
	if p2.calls != 1 {
		t.Errorf("p2 attempts = %d, want 1 (the request moved on)", p2.calls)
	}
	if !health.Cooldown("p1") {
		t.Error("the account was not cooled for the window it announced")
	}
}

// TestExecutor_NonStreaming_ExponentialBackoffWithoutRetryAfter: with no
// Retry-After, retries back off exponentially from the base, capped by
// the ceiling.
func TestExecutor_NonStreaming_ExponentialBackoffWithoutRetryAfter(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{
		upErr(429, ""), upErr(429, ""), upErr(429, ""),
	}}
	p2 := &scriptedProvider{id: "p2"}
	var slept []time.Duration
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p1, p2),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
		RetryBackoff: 200 * time.Millisecond,
	})
	if _, _, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	// attempt 1 backoff = base; attempt 2 backoff = base*2.
	want := []time.Duration{200 * time.Millisecond, 400 * time.Millisecond}
	if len(slept) != len(want) {
		t.Fatalf("slept = %v, want %v", slept, want)
	}
	for i, w := range want {
		if slept[i] != w {
			t.Errorf("slept[%d] = %v, want %v", i, slept[i], w)
		}
	}
}

// TestExecutor_Stream_DispatchFailover: a dispatch 500 (before any event)
// spends the same-provider retry budget, then fails over to the next chain
// entry.
func TestExecutor_Stream_DispatchFailover(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", streamErr: []error{upErr(500, ""), upErr(500, ""), upErr(500, "")}}
	p2 := &scriptedProvider{id: "p2"}
	e := newExecutor(t, p1, p2)

	ch, cancel, trace, err := e.ExecuteStream(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	for range ch {
	}
	if p1.calls != 3 {
		t.Errorf("p1.calls = %d, want 3 (initial + MaxRetriesPerProvider)", p1.calls)
	}
	if p2.calls == 0 {
		t.Error("dispatch failure must fail over to p2 after the retry budget")
	}
	if !hasEvent(trace, routing.EventFailover) {
		t.Error("trace must record the failover")
	}
}

// TestExecutor_Stream_MidStreamNoSwap: once an event has been delivered,
// an error is terminal — the stream stops, no swap.
func TestExecutor_Stream_MidStreamNoSwap(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", streamScript: [][]ir.StreamEvent{{
		{Type: ir.Start, Response: &ir.Response{ID: "s"}},
		{Type: ir.Error, Error: &ir.UpstreamError{Message: "mid-stream"}},
	}}}
	p2 := &scriptedProvider{id: "p2"}
	e := newExecutor(t, p1, p2)

	ch, cancel, trace, err := e.ExecuteStream(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	sawError := false
	for ev := range ch {
		if ev.Type == ir.Error {
			sawError = true
		}
	}
	if !sawError {
		t.Fatal("mid-stream error must surface as a terminal Error event")
	}
	if p2.calls != 0 {
		t.Errorf("p2.calls = %d; mid-stream failure must never swap providers", p2.calls)
	}
	if hasEvent(trace, routing.EventFailover) {
		t.Error("trace must not show a failover after streaming started")
	}
}

// TestExecutor_Stream_NeverRetriedAfterFirstEvent: a stream that already
// delivered an event is terminal on failure — no same-provider retry and no
// failover, because the client holds partial output.
func TestExecutor_Stream_NeverRetriedAfterFirstEvent(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", streamScript: [][]ir.StreamEvent{{
		{Type: ir.Start, Response: &ir.Response{ID: "ok"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "partial"}},
		{Type: ir.Error, Error: &ir.UpstreamError{Message: "upstream cut the stream"}},
	}}}
	p2 := &scriptedProvider{id: "p2"}
	e := newExecutor(t, p1, p2)

	ch, cancel, trace, err := e.ExecuteStream(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	events := drainStream(t, ch)
	if p1.calls != 1 {
		t.Errorf("p1.calls = %d, want exactly 1 — a delivered stream is never retried", p1.calls)
	}
	if p2.calls != 0 {
		t.Errorf("p2.calls = %d, want 0 — a delivered stream never swaps providers", p2.calls)
	}
	if hasEvent(trace, routing.EventRetry) {
		t.Error("trace must not record a retry after the first event")
	}
	if hasEvent(trace, routing.EventFailover) {
		t.Error("trace must not record a failover after the first event")
	}
	sawText, sawError := false, false
	for _, ev := range events {
		if ev.Type == ir.Delta && ev.Delta.Text == "partial" {
			sawText = true
		}
		if ev.Type == ir.Error {
			sawError = true
		}
	}
	if !sawText || !sawError {
		t.Fatalf("events = %v, want the partial text and the terminal error", streamEventTypes(events))
	}
}

// TestExecutor_Stream_SingleProviderDispatchExhaustion: with a
// single-entry chain, a stream dispatch error terminates the request.
func TestExecutor_Stream_SingleProviderDispatchExhaustion(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", streamErr: []error{
		errors.New("connection refused"), errors.New("connection refused"), errors.New("connection refused"),
	}}
	e := newExecutor(t, p1)

	_, _, _, err := e.ExecuteStream(context.Background(), chain("p1"), ir.Request{Model: "m"})
	if err == nil {
		t.Fatal("dispatch failure with an exhausted chain must be terminal")
	}
}

// TestExecutor_Stream_RateLimitRetriesSameProvider: a 429-class dispatch
// failure delivered no event, so the same provider is retried within the
// budget; the retried dispatch streams normally.
func TestExecutor_Stream_RateLimitRetriesSameProvider(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", streamErr: []error{upErr(429, "")},
		streamScript: [][]ir.StreamEvent{nil, {
			{Type: ir.Start, Response: &ir.Response{ID: "ok"}},
			{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
			{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "hello"}},
			{Type: ir.BlockStop, Index: 0},
			{Type: ir.Done},
		}}}
	e := newExecutor(t, p1)

	ch, cancel, trace, err := e.ExecuteStream(context.Background(), chain("p1"), ir.Request{Model: "m"})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	events := drainStream(t, ch)
	if p1.calls != 2 {
		t.Errorf("p1.calls = %d, want 2 (the 429 attempt plus one retry)", p1.calls)
	}
	if !hasEvent(trace, routing.EventRetry) {
		t.Error("trace must record the same-provider retry")
	}
	sawText := false
	for _, ev := range events {
		if ev.Type == ir.Delta && ev.Delta.Text == "hello" {
			sawText = true
		}
	}
	if !sawText {
		t.Fatalf("stream events = %v, want the retried dispatch's text", streamEventTypes(events))
	}
}

// TestExecutor_Stream_RateLimitRetryThenFailover: a provider that keeps
// answering 429 gets the initial attempt plus MaxRetriesPerProvider retries;
// the next chain entry then serves the stream.
func TestExecutor_Stream_RateLimitRetryThenFailover(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", streamErr: []error{upErr(429, ""), upErr(429, ""), upErr(429, "")}}
	p2 := &scriptedProvider{id: "p2"}
	e := newExecutor(t, p1, p2)

	ch, cancel, trace, err := e.ExecuteStream(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	for range ch {
	}
	if p1.calls != 3 {
		t.Errorf("p1.calls = %d, want 3 (initial attempt plus the retry budget)", p1.calls)
	}
	if p2.calls != 1 {
		t.Errorf("p2.calls = %d, want 1 (the chain entry after the budget)", p2.calls)
	}
	if p1.cancelCalls != 3 {
		t.Errorf("p1 cancel calls = %d, want 3 — every failed attempt's cancel must run", p1.cancelCalls)
	}
	if !hasEvent(trace, routing.EventRetry) {
		t.Error("trace must record the same-provider retries")
	}
	if !hasEvent(trace, routing.EventFailover) {
		t.Error("trace must record the failover after the retry budget")
	}
}

// TestExecuteStream_ServerErrorRetriesSameProviderBeforeFirstByte: a dispatch
// 500 delivered no event, so the stream path retries the same provider exactly
// as the complete path does; the spent budget then hands the stream to the
// next entry.
func TestExecuteStream_ServerErrorRetriesSameProviderBeforeFirstByte(t *testing.T) {
	t.Run("transient 500 recovers on the retry", func(t *testing.T) {
		p1 := &scriptedProvider{id: "p1", streamErr: []error{upErr(500, "")},
			streamScript: [][]ir.StreamEvent{nil, {
				{Type: ir.Start, Response: &ir.Response{ID: "ok"}},
				{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
				{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "hello"}},
				{Type: ir.BlockStop, Index: 0},
				{Type: ir.Done},
			}}}
		p2 := &scriptedProvider{id: "p2"}
		e := newExecutor(t, p1, p2)

		ch, cancel, trace, err := e.ExecuteStream(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
		if err != nil {
			t.Fatalf("ExecuteStream: %v", err)
		}
		defer cancel()
		events := drainStream(t, ch)
		if p1.calls != 2 {
			t.Errorf("p1.calls = %d, want 2 (the 500 plus one same-provider retry)", p1.calls)
		}
		if p2.calls != 0 {
			t.Errorf("p2.calls = %d; recovery within the budget must not fail over", p2.calls)
		}
		if !hasEvent(trace, routing.EventRetry) {
			t.Error("trace must record the same-provider retry")
		}
		sawText := false
		for _, ev := range events {
			if ev.Type == ir.Delta && ev.Delta.Text == "hello" {
				sawText = true
			}
		}
		if !sawText {
			t.Fatalf("stream events = %v, want the retried dispatch's text", streamEventTypes(events))
		}
	})

	t.Run("permanent 500 spends the budget before the next entry", func(t *testing.T) {
		p1 := &scriptedProvider{id: "p1", streamErr: []error{upErr(500, ""), upErr(500, ""), upErr(500, "")}}
		p2 := &scriptedProvider{id: "p2"}
		e := newExecutor(t, p1, p2)

		ch, cancel, trace, err := e.ExecuteStream(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
		if err != nil {
			t.Fatalf("ExecuteStream: %v", err)
		}
		defer cancel()
		drainStream(t, ch)
		if p1.calls != 3 {
			t.Errorf("p1.calls = %d, want 3 (initial + MaxRetriesPerProvider)", p1.calls)
		}
		if p2.calls != 1 {
			t.Errorf("p2.calls = %d, want 1 (the entry after the spent budget)", p2.calls)
		}
		if !hasEvent(trace, routing.EventFailover) {
			t.Error("trace must record the failover after the retry budget")
		}
	})
}

// TestExecutor_Stream_CancelReleasedOnFailover: a dispatch-failure
// failover must release the failed attempt's upstream resources — the
// cancel func returned alongside the dispatch error must be invoked: an
// early-stream failover must not leak the aborted attempt's connection).
func TestExecutor_Stream_CancelReleasedOnFailover(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", streamErr: []error{upErr(500, ""), upErr(500, ""), upErr(500, "")}}
	p2 := &scriptedProvider{id: "p2"}
	e := newExecutor(t, p1, p2)

	ch, cancel, _, err := e.ExecuteStream(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	for range ch {
	}
	if p1.cancelCalls != 3 {
		t.Errorf("p1 cancel calls = %d, want 3 — every failed attempt's cancel must run", p1.cancelCalls)
	}
	if p2.cancelCalls != 0 {
		t.Errorf("p2 cancel calls = %d, want 0 — the serving attempt's cancel belongs to the caller", p2.cancelCalls)
	}
}

// TestExecutor_ReportStreamOutcome_MidStreamFailureCounts: a
// dispatch that succeeds but fails mid-stream must still count as a
// breaker failure. ExecuteStream reports success at dispatch (the
// stream is never retried); once httpapi has relayed the stream it calls
// ReportStreamOutcome to correct the record. The caller of this method
// is the HTTP layer, so the test drives it directly, exactly as httpapi
// will (dispatch success → drain → outcome callback).
func TestExecutor_ReportStreamOutcome_MidStreamFailureCounts(t *testing.T) {
	h := routing.NewHealthTracker()
	p1 := &scriptedProvider{id: "p1", streamScript: [][]ir.StreamEvent{{
		{Type: ir.Start, Response: &ir.Response{ID: "s"}},
		{Type: ir.Error, Error: &ir.UpstreamError{Message: "mid-stream"}},
	}}}
	e := routing.NewExecutor(routing.ExecutorConfig{Registry: regOf(p1), Health: h})

	ch, cancel, _, err := e.ExecuteStream(context.Background(), chain("p1"), ir.Request{Model: "m"})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	for range ch {
	}
	cancel()

	// Dispatch success was reported; the breaker must not be open yet.
	if h.Cooldown("p1") {
		t.Fatal("breaker open before the mid-stream outcome was reported")
	}

	// httpapi relays the stream, sees the Error event, and reports the
	// outcome with the upstream error (same threshold-3 pattern as the
	// non-streaming health test).
	e.ReportStreamOutcome("p1", &ir.UpstreamError{Message: "mid-stream"})
	if h.Cooldown("p1") {
		t.Fatal("one failure must not open the breaker (threshold 3)")
	}
	h.ReportFailure("p1")
	h.ReportFailure("p1")
	if !h.Cooldown("p1") {
		t.Error("mid-stream failure must count toward the breaker like any other failure")
	}
}

// TestExecutor_ReportStreamOutcome_CleanStreamKeepsSuccess: a clean
// stream outcome reports success — and stays idempotent with the
// dispatch-time success report (no double-counting, no flap).
func TestExecutor_ReportStreamOutcome_CleanStreamKeepsSuccess(t *testing.T) {
	h := routing.NewHealthTracker()
	p1 := &scriptedProvider{id: "p1"}
	e := routing.NewExecutor(routing.ExecutorConfig{Registry: regOf(p1), Health: h})

	ch, cancel, _, err := e.ExecuteStream(context.Background(), chain("p1"), ir.Request{Model: "m"})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	for range ch {
	}
	cancel()

	// Two failures so far; a clean outcome must NOT open the breaker —
	// the dispatch success and the outcome success agree.
	h.ReportFailure("p1")
	h.ReportFailure("p1")
	e.ReportStreamOutcome("p1", nil)
	if h.Cooldown("p1") {
		t.Error("clean stream outcome must leave the breaker closed (2 failures, threshold 3)")
	}
}

// TestExecutor_ReportStreamOutcome_EmptyProviderNoop: httpapi resolves
// the provider from the trace; an empty ID (no attempt recorded) must be
// a no-op, not a panic or a report against "".
func TestExecutor_ReportStreamOutcome_EmptyProviderNoop(t *testing.T) {
	h := routing.NewHealthTracker()
	p1 := &scriptedProvider{id: "p1"}
	e := routing.NewExecutor(routing.ExecutorConfig{Registry: regOf(p1), Health: h})

	e.ReportStreamOutcome("", &ir.UpstreamError{Message: "no provider"})
	e.ReportStreamOutcome("", nil)
	if h.Cooldown("") {
		t.Error("empty provider ID must not register any health entry")
	}
}

// TestExecutor_Stream_CancelReleasedOnRateLimitRetry: a 429-class dispatch
// failure is retried on the same provider, and the failed attempt's cancel
// must run before the retry (an early-stream retry must not leak the aborted
// attempt's connection).
func TestExecutor_Stream_CancelReleasedOnRateLimitRetry(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", streamErr: []error{upErr(429, "")}}
	p2 := &scriptedProvider{id: "p2"}
	e := newExecutor(t, p1, p2)

	ch, cancel, _, err := e.ExecuteStream(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	for range ch {
	}
	if p1.cancelCalls != 1 {
		t.Errorf("p1 cancel calls = %d, want 1 — the 429 attempt's cancel must run before the retry", p1.cancelCalls)
	}
	if p2.calls != 0 {
		t.Errorf("p2.calls = %d, want 0 — the retry succeeds on the first chain entry", p2.calls)
	}
}

// announcedWaitErr is a 429 that names the window it needs.
func announcedWaitErr(wait time.Duration) error {
	return &provider.UpstreamError{HTTPStatus: 429, RetryAfter: wait, Message: "slow down"}
}

// announcedServerErr is a 503 that announced the same window shape a rate
// limit would: the contrast for the rate-limit-only account cooldown.
func announcedServerErr(status int) error {
	return &provider.UpstreamError{HTTPStatus: status, RetryAfter: 5 * time.Second, Message: "overloaded"}
}

// retryReason reports whether the trace holds a retry for providerID whose
// reason contains want.
func retryReason(trace *routing.Trace, providerID, want string) bool {
	for _, ev := range trace.Events() {
		if ev.Type == routing.EventRetry && ev.ProviderID == providerID && strings.Contains(ev.Reason, want) {
			return true
		}
	}
	return false
}

// attemptCount counts the trace's attempt events for providerID.
func attemptCount(trace *routing.Trace, providerID string) int {
	n := 0
	for _, ev := range trace.Events() {
		if ev.Type == routing.EventAttempt && ev.ProviderID == providerID {
			n++
		}
	}
	return n
}

// TestExecute_AnnouncedWaitFailsOverBeforeWaiting: an announced wait beyond
// the retry budget cools the account, and a healthy next entry serves at once —
// the wait is not paid when another account can answer.
func TestExecute_AnnouncedWaitFailsOverBeforeWaiting(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{announcedWaitErr(5 * time.Second)}}
	p2 := &scriptedProvider{id: "p2"}
	var slept []time.Duration
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p1, p2),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
	})

	resp, trace, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil || resp.ID != "ok" {
		t.Fatalf("Execute = %+v, %v; want p2 success", resp, err)
	}
	if p1.calls != 1 {
		t.Errorf("p1.calls = %d, want 1 (a wait beyond the ceiling never retries in place)", p1.calls)
	}
	if len(slept) != 0 {
		t.Errorf("slept = %v, want no wait while another entry could serve", slept)
	}
	if p2.calls != 1 {
		t.Errorf("p2.calls = %d, want 1", p2.calls)
	}
	if !retryReason(trace, "p1", "cooling the account") {
		t.Errorf("trace = %+v, want a retry naming the account cooldown", trace.Events())
	}
	if attemptCount(trace, "p1") != 1 {
		t.Errorf("trace p1 attempts = %d, want 1", attemptCount(trace, "p1"))
	}
}

// TestExecute_AnnouncedWaitFailsOverBeforeWaitingServerError: the same
// failover shape applies ONLY to rate limits. A announced-wait server error
// (503 with a Retry-After beyond the ceiling) waits the backoff and re-asks
// the same provider within its budget — the account is neither cooled nor
// skipped, and the first entry serves the request. This case fails against a
// reading that cools the account for every announced wait.
func TestExecute_AnnouncedWaitFailsOverBeforeWaitingServerError(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{announcedServerErr(http.StatusServiceUnavailable), nil}}
	p2 := &scriptedProvider{id: "p2"}
	var slept []time.Duration
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p1, p2),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
	})

	resp, trace, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil || resp.ID != "ok" {
		t.Fatalf("Execute = %+v, %v; want the same-provider retry to serve", resp, err)
	}
	if p1.calls != 2 {
		t.Errorf("p1.calls = %d, want 2 (a server error waits the backoff, it does not cool the account)", p1.calls)
	}
	if p2.calls != 0 {
		t.Errorf("p2.calls = %d, want 0 (the chain never moves for a retryable server error)", p2.calls)
	}
	if len(slept) != 1 || slept[0] != 3*time.Second {
		t.Errorf("slept = %v, want [3s] (the announced wait capped by the 3s backoff ceiling)", slept)
	}
	if !retryReason(trace, "p1", "server_error") {
		t.Errorf("trace = %+v, want the retry reason to name the server_error class", trace.Events())
	}
}

// dialRefused is a connection error the executor must recognize as retryable:
// the dial never completed, a second attempt against the same host is worth
// its backoff.
func dialRefused() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
}

// TestExecute_ServerErrorAnnouncedWaitRetriesSameProvider — server errors
// (408, 5xx, 529) are the same-provider retry class for every announced wait
// shape: the account is neither cooled nor skipped, the backoff is the
// announced wait capped by the ceiling, and the retry reason names the class.
// (The rate-limit 429 is the contrasting class: beyond the ceiling it cools
// the account — TestExecute_AnnouncedWaitFailsOverBeforeWaiting.)
func TestExecute_ServerErrorAnnouncedWaitRetriesSameProvider(t *testing.T) {
	cases := []struct {
		name   string
		status int
	}{
		{"408 request timeout", http.StatusRequestTimeout},
		{"500 internal server error", http.StatusInternalServerError},
		{"529 overloaded", 529},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p1 := &scriptedProvider{id: "p1", completeErrs: []error{announcedServerErr(tc.status), nil}}
			p2 := &scriptedProvider{id: "p2"}
			var slept []time.Duration
			e := routing.NewExecutor(routing.ExecutorConfig{
				Registry:     regOf(p1, p2),
				Health:       routing.NewHealthTracker(),
				RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
			})

			resp, trace, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
			if err != nil || resp.ID != "ok" {
				t.Fatalf("Execute = %+v, %v; want the same-provider retry to serve", resp, err)
			}
			if p1.calls != 2 || p2.calls != 0 {
				t.Errorf("p1.calls = %d, p2.calls = %d, want 2/0 (the server error waits the backoff and retries in place)", p1.calls, p2.calls)
			}
			if len(slept) != 1 || slept[0] != 3*time.Second {
				t.Errorf("slept = %v, want [3s] (announced wait capped by the ceiling)", slept)
			}
			if !retryReason(trace, "p1", "server_error") {
				t.Errorf("trace = %+v, want the retry reason to name the server_error class", trace.Events())
			}
		})
	}
}

// TestExecute_ConnectionErrorRetriesSameProvider: a refused dial is worth a
// second attempt on the same provider before the chain moves (the path may
// return within the budget) — permanent connect failures (unresolvable name,
// rejected certificate) fail over at once instead.
func TestExecute_ConnectionErrorRetriesSameProvider(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{dialRefused(), nil}}
	p2 := &scriptedProvider{id: "p2"}
	var slept []time.Duration
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p1, p2),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
	})

	resp, trace, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil || resp.ID != "ok" {
		t.Fatalf("Execute = %+v, %v; want the same-provider retry to serve", resp, err)
	}
	if p1.calls != 2 || p2.calls != 0 {
		t.Errorf("p1.calls = %d, p2.calls = %d, want 2/0 (the refused dial retries the same provider first)", p1.calls, p2.calls)
	}
	if len(slept) != 1 {
		t.Errorf("slept = %v, want one backoff before the retry", slept)
	}
	if !retryReason(trace, "p1", "network") {
		t.Errorf("trace = %+v, want the retry reason to name the network class", trace.Events())
	}
}

// TestExecuteStream_ServerErrorAnnouncedWaitRetriesSameProvider: the stream
// path applies the same rule before its first byte — a stream that fails to
// dispatch with a server error waits the backoff and re-asks the same
// provider, on the reason naming the class.
func TestExecuteStream_ServerErrorAnnouncedWaitRetriesSameProvider(t *testing.T) {
	p1 := &scriptedProvider{id: "p1",
		streamErr: []error{announcedServerErr(http.StatusServiceUnavailable), nil}}
	p2 := &scriptedProvider{id: "p2"}
	var slept []time.Duration
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p1, p2),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
	})

	ch, cancel, trace, err := e.ExecuteStream(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	drainStream(t, ch)
	if p1.calls != 2 || p2.calls != 0 {
		t.Errorf("p1.calls = %d, p2.calls = %d, want 2/0 (the server error waits the backoff and retries in place)", p1.calls, p2.calls)
	}
	if len(slept) != 1 || slept[0] != 3*time.Second {
		t.Errorf("slept = %v, want [3s] (announced wait capped by the ceiling)", slept)
	}
	if !retryReason(trace, "p1", "server_error") {
		t.Errorf("trace = %+v, want the retry reason to name the server_error class", trace.Events())
	}
}

// TestExecuteStream_ConnectionErrorRetriesSameProvider: the stream path's
// counterpart of the dial rule — a refused dial retries the same provider
// before the chain moves.
func TestExecuteStream_ConnectionErrorRetriesSameProvider(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", streamErr: []error{dialRefused(), nil}}
	p2 := &scriptedProvider{id: "p2"}
	var slept []time.Duration
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p1, p2),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
	})

	ch, cancel, trace, err := e.ExecuteStream(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	drainStream(t, ch)
	if p1.calls != 2 || p2.calls != 0 {
		t.Errorf("p1.calls = %d, p2.calls = %d, want 2/0 (the refused dial retries the same provider first)", p1.calls, p2.calls)
	}
	if !retryReason(trace, "p1", "network") {
		t.Errorf("trace = %+v, want the retry reason to name the network class", trace.Events())
	}
}

// TestExecute_AnnouncedWaitIsHonouredWhenNoProviderIsLeft: when the chain
// exhausted with nothing but announced waits, the proxy waits the announced
// window once and asks that account again — the only remaining way to answer.
func TestExecute_AnnouncedWaitIsHonouredWhenNoProviderIsLeft(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{announcedWaitErr(5 * time.Second), nil}}
	var slept []time.Duration
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p1),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
	})

	resp, trace, err := e.Execute(context.Background(), chain("p1"), ir.Request{Model: "m"})
	if err != nil || resp.ID != "ok" {
		t.Fatalf("Execute = %+v, %v; want the honoured wait to serve", resp, err)
	}
	if p1.calls != 2 {
		t.Errorf("p1.calls = %d, want 2 (the cooled attempt plus one query after the wait)", p1.calls)
	}
	if len(slept) != 1 || slept[0] != 5*time.Second {
		t.Errorf("slept = %v, want exactly [5s]", slept)
	}
	if attemptCount(trace, "p1") != 2 {
		t.Errorf("trace p1 attempts = %d, want 2 (the final query counts)", attemptCount(trace, "p1"))
	}
	if !retryReason(trace, "p1", "announced wait honoured") {
		t.Errorf("trace = %+v, want the wait recorded with its reason", trace.Events())
	}
}

// TestExecute_AnnouncedWaitAboveCapEndsRequest: a wait beyond the 30-second
// cap is not paid — the request ends with the upstream's 429.
func TestExecute_AnnouncedWaitAboveCapEndsRequest(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{announcedWaitErr(60 * time.Second)}}
	var slept []time.Duration
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p1),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
	})

	_, _, err := e.Execute(context.Background(), chain("p1"), ir.Request{Model: "m"})
	if err == nil {
		t.Fatal("an announced wait beyond the cap must end the request")
	}
	if len(slept) != 0 {
		t.Errorf("slept = %v, want no wait beyond the cap", slept)
	}
	if p1.calls != 1 {
		t.Errorf("p1.calls = %d, want 1", p1.calls)
	}
	var ue *provider.UpstreamError
	if !errors.As(err, &ue) || ue.HTTPStatus != 429 {
		t.Errorf("err = %v, want the upstream 429 surfaced", err)
	}
}

// TestExecute_AnnouncedWaitWithinCapIsPaid: the contrast to the cap — a wait
// inside it IS paid on a chain where no other entry can serve, and the
// re-queried entry answers the request. Without this half the cap test could
// pass against an executor that never waits at all.
func TestExecute_AnnouncedWaitWithinCapIsPaid(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{announcedWaitErr(5 * time.Second), nil}}
	var slept []time.Duration
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p1),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
	})

	resp, _, err := e.Execute(context.Background(), chain("p1"), ir.Request{Model: "m"})
	if err != nil || resp.ID != "ok" {
		t.Fatalf("Execute = %+v, %v; want the paid wait to serve", resp, err)
	}
	if len(slept) != 1 || slept[0] != 5*time.Second {
		t.Errorf("slept = %v, want exactly [5s] — a request inside the cap waits (the above-cap case must still end)", slept)
	}
	if p1.calls != 2 {
		t.Errorf("p1.calls = %d, want 2 (the cooled attempt plus the re-query)", p1.calls)
	}
}

// TestExecuteStream_AnnouncedWaitIsHonouredWhenNoProviderIsLeft: the stream
// path pays the same one announced wait before the first byte; the channel it
// returns is the re-queried entry's, and the account stays set aside for the
// window it announced despite the successful bypass.
func TestExecuteStream_AnnouncedWaitIsHonouredWhenNoProviderIsLeft(t *testing.T) {
	p1 := &scriptedProvider{id: "p1",
		streamErr: []error{announcedWaitErr(5 * time.Second)},
		streamScript: [][]ir.StreamEvent{nil, {
			{Type: ir.Start, Response: &ir.Response{ID: "ok"}},
			{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
			{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "hello"}},
			{Type: ir.BlockStop, Index: 0},
			{Type: ir.Done},
		}}}
	var slept []time.Duration
	h := routing.NewHealthTracker()
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p1),
		Health:       h,
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
	})

	ch, cancel, trace, err := e.ExecuteStream(context.Background(), chain("p1"), ir.Request{Model: "m"})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	events := drainStream(t, ch)
	if p1.calls != 2 {
		t.Errorf("p1.calls = %d, want 2 (the cooled dispatch plus one after the wait)", p1.calls)
	}
	if len(slept) != 1 || slept[0] != 5*time.Second {
		t.Errorf("slept = %v, want exactly [5s]", slept)
	}
	if !retryReason(trace, "p1", "announced wait honoured") {
		t.Errorf("trace = %+v, want the wait recorded with its reason", trace.Events())
	}
	sawText := false
	for _, ev := range events {
		if ev.Type == ir.Delta && ev.Delta.Text == "hello" {
			sawText = true
		}
	}
	if !sawText {
		t.Fatalf("stream events = %v, want the re-queried dispatch's text", streamEventTypes(events))
	}
	// The bypass answered this request; it did not lift the announced window.
	if !h.Cooldown("p1") {
		t.Fatal("the successful bypass must leave the account cooled for the announced window")
	}
	e.ReportStreamOutcome("p1", nil)
	if !h.Cooldown("p1") {
		t.Error("a clean bypass outcome must not lift the announced window")
	}
}

// TestExecute_AnnouncedWaitPicksTheShortestWindow: with more than one cooled
// account the request pays the shortest announced window — the account that
// will serve soonest — and asks only that one again.
func TestExecute_AnnouncedWaitPicksTheShortestWindow(t *testing.T) {
	p1 := &scriptedProvider{id: "p1", completeErrs: []error{announcedWaitErr(10 * time.Second)}}
	p2 := &scriptedProvider{id: "p2", completeErrs: []error{announcedWaitErr(5 * time.Second), nil}}
	var slept []time.Duration
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p1, p2),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
	})

	resp, trace, err := e.Execute(context.Background(), chain("p1", "p2"), ir.Request{Model: "m"})
	if err != nil || resp.ID != "ok" {
		t.Fatalf("Execute = %+v, %v; want the shortest wait to serve", resp, err)
	}
	if len(slept) != 1 || slept[0] != 5*time.Second {
		t.Errorf("slept = %v, want exactly [5s] (the shortest announced window)", slept)
	}
	if p1.calls != 1 {
		t.Errorf("p1.calls = %d, want 1 (its longer window is not paid)", p1.calls)
	}
	if p2.calls != 2 {
		t.Errorf("p2.calls = %d, want 2 (the cooled attempt plus the re-query)", p2.calls)
	}
	if !retryReason(trace, "p2", "announced wait honoured") {
		t.Errorf("trace = %+v, want the wait recorded against p2", trace.Events())
	}
}
