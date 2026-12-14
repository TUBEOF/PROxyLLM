package routing_test

// Streaming-path emulation: ExecuteStream used to relay raw tool_use events
// for emulated web tools with no proxy-side answers (the emulation round-trip
// loop only ran on the complete path), which left a streaming client with a
// tool call nothing would ever answer. The contract: a streaming request whose
// tools include emulated defs runs the SAME emulation round-trip, opens the
// stream before the first model call, delivers each finished round as soon as
// the loop synthesizes it, and streams the text and thinking of a round while
// the model is still producing them.

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// TestExecuteStream_StreamEmulatesWebTools: streaming + emulated defs →
// server_tool_use + web_search_tool_result blocks synthesized into the
// event stream, then the final answer; honest usage; trace records it.
func TestExecuteStream_StreamEmulatesWebTools(t *testing.T) {
	p := &emulProvider{}
	emu := &fakeEmulator{searchAnswers: []string{`[
		{"URL":"https://go.dev/dl/","Title":"Go Downloads","EncryptedContent":"","PageAge":""}
	]`}}
	e := roundTripExecutor(p, emu)

	ch, cancel, trace, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "emul"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	var events []ir.StreamEvent
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				goto drained
			}
			events = append(events, ev)
		case <-time.After(2 * time.Second):
			t.Fatal("stream did not drain in time")
		}
	}
drained:
	// The synthesized events walk the content: ServerToolUsePart +
	// ServerToolResultPart must both appear as BlockStarts; the answer
	// text as a text delta; the stream ends with done.
	var sawUse, sawResult, sawText, sawDone bool
	for _, ev := range events {
		switch ev.Type {
		case ir.BlockStart:
			if u, ok := ev.Part.(ir.ServerToolUsePart); ok && u.Name == "web_search" {
				sawUse = true
			}
			if r, ok := ev.Part.(ir.ServerToolResultPart); ok && r.ToolName == "web_search" && !r.IsError {
				sawResult = true
			}
		case ir.Delta:
			if ev.Delta.Kind == ir.DeltaText && ev.Delta.Text == "done" {
				sawText = true
			}
		case ir.Done:
			sawDone = true
		}
	}
	if !sawUse || !sawResult || !sawText || !sawDone {
		t.Fatalf("stream events incomplete: sawUse=%v sawResult=%v sawText=%v sawDone=%v\n%+v",
			sawUse, sawResult, sawText, sawDone, events)
	}

	// The two rounds rode the provider's stream path; the complete dispatch
	// would buffer the answer and forfeit the round-wise delivery.
	if p.streamCalls != 2 {
		t.Fatalf("Stream calls = %d, want 2 (each round is read as a stream)", p.streamCalls)
	}
	if p.calls != 0 {
		t.Fatalf("Complete calls = %d, want 0 (the streamed request never buffers a round)", p.calls)
	}

	// Traced — never silent.
	found := false
	for _, ev := range trace.Events() {
		if ev.Type == routing.EventEmulatedTool {
			found = true
		}
	}
	if !found {
		t.Error("trace must record the emulated-tool substitution on the stream path")
	}
}

// The rounds ride the provider's stream path. A COMPLETE dispatch would read
// the chunked SSE body with the non-streaming decode, and the round's text
// would only exist after the whole answer — the delivery this path exists for
// needs the incremental events.
func TestExecuteStream_EmulatedRoundsRideTheStreamPath(t *testing.T) {
	p := &emulProvider{}
	emu := &fakeEmulator{searchAnswers: []string{`[]`}}
	e := roundTripExecutor(p, emu)

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "emul"}},
		func(r ir.Request) ir.Request { r.Stream = true; return r }(emulatedSearchRequest()))
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	for ev := range ch {
		_ = ev // drain
	}
	if p.streamCalls != 2 {
		t.Fatalf("Stream calls = %d, want 2 (both rounds ride the stream path)", p.streamCalls)
	}
	if p.calls != 0 {
		t.Fatalf("Complete calls = %d, want 0 (the rounds are not buffered dispatches)", p.calls)
	}
	if len(p.lastReq.Messages) == 0 {
		t.Fatal("the streamed dispatch lost the conversation")
	}
}

// gatedProvider holds the model's second answer until the test releases it,
// so the test can watch the stream while the emulation loop waits.
type gatedProvider struct {
	emulProvider
	release chan struct{}
}

func (p *gatedProvider) Complete(ctx context.Context, req ir.Request) (ir.Response, error) {
	if p.calls == 1 { // the first answer is in; this is the re-dispatch
		select {
		case <-p.release:
		case <-ctx.Done():
			return ir.Response{}, ctx.Err()
		}
	}
	return p.emulProvider.Complete(ctx, req)
}

func (p *gatedProvider) Stream(ctx context.Context, req ir.Request) (<-chan ir.StreamEvent, func(), error) {
	if p.streamCalls == 1 { // the first round is in; this is the re-dispatch
		select {
		case <-p.release:
		case <-ctx.Done():
			return nil, func() {}, ctx.Err()
		}
	}
	return p.emulProvider.Stream(ctx, req)
}

// TestExecuteStream_EmulatedRoundsArriveBeforeFinal: a streaming request with
// an emulated tool delivers the first round (the tool call and its answer)
// while the model is still working on the final answer.
func TestExecuteStream_EmulatedRoundsArriveBeforeFinal(t *testing.T) {
	p := &gatedProvider{release: make(chan struct{})}
	emu := &fakeEmulator{searchAnswers: []string{`[
		{"URL":"https://go.dev/dl/","Title":"Go Downloads","EncryptedContent":"","PageAge":""}
	]`}}
	e := roundTripExecutor(p, emu)

	type opened struct {
		ch     <-chan ir.StreamEvent
		cancel func()
		err    error
	}
	result := make(chan opened, 1)
	go func() {
		ch, cancel, _, err := e.ExecuteStream(context.Background(),
			[]routing.ChainEntry{{ProviderID: "emul"}}, emulatedSearchRequest())
		result <- opened{ch, cancel, err}
	}()

	var o opened
	select {
	case o = <-result:
	case <-time.After(2 * time.Second):
		close(p.release)
		r := <-result
		r.cancel()
		t.Fatal("ExecuteStream waits for the whole emulation loop before it returns a stream")
	}
	if o.err != nil {
		t.Fatalf("ExecuteStream: %v", o.err)
	}
	defer o.cancel()

	// The answered tool of round one must arrive while round two is still held back.
	var events []ir.StreamEvent
	for {
		select {
		case ev, ok := <-o.ch:
			if !ok {
				t.Fatalf("stream closed before the first round was delivered: %+v", events)
			}
			events = append(events, ev)
			if ev.Type == ir.BlockStart {
				if r, ok := ev.Part.(ir.ServerToolResultPart); ok && r.ToolName == "web_search" {
					goto roundOne
				}
			}
		case <-time.After(2 * time.Second):
			close(p.release)
			t.Fatalf("no answered tool while the second round is pending: %+v", events)
		}
	}
roundOne:
	for _, ev := range events {
		if ev.Type == ir.MessageDelta || ev.Type == ir.Done {
			t.Fatalf("the stream ended before the model's final answer: %+v", events)
		}
	}
	close(p.release)

	var sawText, sawDone bool
	for {
		select {
		case ev, ok := <-o.ch:
			if !ok {
				goto drained
			}
			if ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaText && ev.Delta.Text == "done" {
				sawText = true
			}
			if ev.Type == ir.Done {
				sawDone = true
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("stream did not finish after the release: %+v", events)
		}
	}
drained:
	if !sawText || !sawDone {
		t.Fatalf("final answer missing: sawText=%v sawDone=%v", sawText, sawDone)
	}
}

// TestExecuteStream_EmulatedEventSequence pins the event order of one
// emulated streaming request: the first round's tool call and its answer
// arrive before the final text, each block closed, the terminal pair last.
func TestExecuteStream_EmulatedEventSequence(t *testing.T) {
	p := &emulProvider{}
	emu := &fakeEmulator{searchAnswers: []string{`[
		{"URL":"https://go.dev/dl/","Title":"Go Downloads","EncryptedContent":"","PageAge":""}
	]`}}
	e := roundTripExecutor(p, emu)

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "emul"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	type step struct {
		typ   ir.StreamEventType
		index int
		part  ir.Part
		delta ir.DeltaKind
	}
	var got []step
	for ev := range ch {
		got = append(got, step{ev.Type, ev.Index, ev.Part, ev.Delta.Kind})
	}
	want := []step{
		{typ: ir.Start},
		{typ: ir.BlockStart, index: 0, part: ir.ServerToolUsePart{}},
		{typ: ir.Delta, index: 0, delta: ir.DeltaToolInput},
		{typ: ir.BlockStop, index: 0},
		{typ: ir.BlockStart, index: 1, part: ir.ServerToolResultPart{}},
		{typ: ir.BlockStop, index: 1},
		{typ: ir.BlockStart, index: 2, part: ir.TextPart{}},
		{typ: ir.Delta, index: 2, delta: ir.DeltaText},
		{typ: ir.BlockStop, index: 2},
		{typ: ir.MessageDelta},
		{typ: ir.Done},
	}
	if len(got) != len(want) {
		t.Fatalf("events = %d, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].typ != want[i].typ || got[i].index != want[i].index || got[i].delta != want[i].delta {
			t.Errorf("event %d = {type:%s index:%d delta:%s}, want {type:%s index:%d delta:%s}",
				i, got[i].typ, got[i].index, got[i].delta, want[i].typ, want[i].index, want[i].delta)
		}
		if want[i].part != nil {
			if got[i].part == nil || reflect.TypeOf(got[i].part) != reflect.TypeOf(want[i].part) {
				t.Errorf("event %d part = %T, want %T", i, got[i].part, want[i].part)
			}
		}
	}
	if u, ok := got[1].part.(ir.ServerToolUsePart); !ok || u.Name != "web_search" {
		t.Errorf("tool-use block = %+v, want web_search", got[1].part)
	}
	if r, ok := got[4].part.(ir.ServerToolResultPart); !ok || r.ToolName != "web_search" {
		t.Errorf("tool-result block = %+v, want web_search", got[4].part)
	}
	if ev := got[7].part; ev != nil {
		t.Errorf("text delta carried a part: %+v", ev)
	}
}

// failingProvider fails every dispatch.
type failingProvider struct{ calls int }

func (p *failingProvider) ID() string { return "fail" }
func (p *failingProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *failingProvider) RefreshCredentials(_ context.Context) error { return nil }
func (p *failingProvider) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	p.calls++
	return ir.Response{}, errors.New("upstream is down")
}
func (p *failingProvider) Stream(_ context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return nil, func() {}, errors.New("upstream is down")
}

// laterFailsProvider answers the first dispatch with a web_search call and
// fails every later one.
type laterFailsProvider struct{ calls int }

func (p *laterFailsProvider) ID() string { return "fail-later" }
func (p *laterFailsProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *laterFailsProvider) RefreshCredentials(_ context.Context) error { return nil }
func (p *laterFailsProvider) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	p.calls++
	if p.calls == 1 {
		return ir.Response{
			ID:         "m1",
			StopReason: ir.StopToolUse,
			Content: []ir.Part{
				ir.ToolCallPart{ID: "tc1", Name: "web_search", Input: []byte(`{"query":"go release"}`)},
			},
		}, nil
	}
	return ir.Response{}, errors.New("upstream is down")
}
func (p *laterFailsProvider) Stream(_ context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	p.calls++
	if p.calls == 1 {
		return streamEvents(
			ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "m1"}},
			ir.StreamEvent{Type: ir.BlockStart, Index: 0, Part: ir.ToolCallPart{ID: "tc1", Name: "web_search"}},
			ir.StreamEvent{Type: ir.Delta, Index: 0,
				Delta: ir.DeltaPayload{Kind: ir.DeltaToolInput, PartialJSON: `{"query":"go release"}`}},
			ir.StreamEvent{Type: ir.BlockStop, Index: 0},
			ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopToolUse}},
			ir.StreamEvent{Type: ir.Done},
		), func() {}, nil
	}
	return nil, func() {}, errors.New("upstream is down")
}

func streamEventTypes(events []ir.StreamEvent) []ir.StreamEventType {
	out := make([]ir.StreamEventType, len(events))
	for i, ev := range events {
		out[i] = ev.Type
	}
	return out
}

// TestExecuteStream_EmulatedFirstRoundErrorIsAnEvent: the stream opens before
// the first model call, so its failure is the stream's terminal error event,
// not an error value from ExecuteStream.
func TestExecuteStream_EmulatedFirstRoundErrorIsAnEvent(t *testing.T) {
	e := roundTripExecutor(&failingProvider{}, &fakeEmulator{})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "fail"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream must open the stream and report the failure in it: %v", err)
	}
	defer cancel()

	got := streamEventTypes(drainStream(t, ch))
	if len(got) != 2 || got[0] != ir.Start || got[1] != ir.Error {
		t.Fatalf("events = %v, want [start error]", got)
	}
}

// TestExecuteStream_EmulatedLaterRoundErrorKeepsEarlierRounds: a failure after
// a completed round leaves the delivered round on the client and terminates
// with the error event.
func TestExecuteStream_EmulatedLaterRoundErrorKeepsEarlierRounds(t *testing.T) {
	e := roundTripExecutor(&laterFailsProvider{}, &fakeEmulator{searchAnswers: []string{`[
		{"URL":"https://go.dev/dl/","Title":"Go Downloads","EncryptedContent":"","PageAge":""}
	]`}})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "fail-later"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	events := drainStream(t, ch)
	if len(events) < 2 || events[0].Type != ir.Start {
		t.Fatalf("events = %v, want a Start first", streamEventTypes(events))
	}
	resultAt, errorAt := -1, -1
	for i, ev := range events {
		if ev.Type == ir.BlockStart {
			if r, ok := ev.Part.(ir.ServerToolResultPart); ok && r.ToolName == "web_search" {
				resultAt = i
			}
		}
		if ev.Type == ir.Error {
			errorAt = i
		}
		if ev.Type == ir.MessageDelta || ev.Type == ir.Done {
			t.Fatalf("a failed request must not end with success events: %v", streamEventTypes(events))
		}
	}
	if resultAt < 0 || errorAt < 0 || resultAt > errorAt {
		t.Fatalf("events = %v, want the first round's result before the error", streamEventTypes(events))
	}
}

// TestExecuteStream_EmulatedLaterRoundDispatchFailureFailsOver: round one was
// delivered; the re-dispatch fails before any event with a plain transport
// error (no same-provider retry), so the chain fails over and the second entry
// answers the round. The delivered round stays on the client and the failover
// is traced.
func TestExecuteStream_EmulatedLaterRoundDispatchFailureFailsOver(t *testing.T) {
	p2 := &scriptedProvider{
		id: "p2",
		streamScript: [][]ir.StreamEvent{{
			{Type: ir.Start, Response: &ir.Response{ID: "m2"}},
			{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
			{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "failover answer"}},
			{Type: ir.BlockStop, Index: 0},
			{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
			{Type: ir.Done},
		}},
	}
	first := &laterFailsProvider{}
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry: regOf(first, p2),
		Health:   routing.NewHealthTracker(),
		Emulator: &fakeEmulator{searchAnswers: []string{`[
			{"URL":"https://go.dev/dl/","Title":"Go Downloads","EncryptedContent":"","PageAge":""}
		]`}},
		RetrySleeper: func(time.Duration) {},
	})

	ch, cancel, trace, err := e.ExecuteStream(context.Background(),
		chain("fail-later", "p2"), emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	events := drainStream(t, ch)
	if first.calls != 2 {
		t.Fatalf("first entry calls = %d, want 2 (round one, then the failed re-dispatch)", first.calls)
	}
	if p2.calls != 1 {
		t.Fatalf("second entry calls = %d, want 1 (it answers the re-dispatched round)", p2.calls)
	}
	if !hasEvent(trace, routing.EventFailover) {
		t.Error("trace must record the failover to the second chain entry")
	}
	var sawUse, sawResult, sawText bool
	for _, ev := range events {
		switch ev.Type {
		case ir.BlockStart:
			if u, ok := ev.Part.(ir.ServerToolUsePart); ok && u.Name == "web_search" {
				sawUse = true
			}
			if r, ok := ev.Part.(ir.ServerToolResultPart); ok && r.ToolName == "web_search" && !r.IsError {
				sawResult = true
			}
		case ir.Delta:
			if ev.Delta.Kind == ir.DeltaText && ev.Delta.Text == "failover answer" {
				sawText = true
			}
		}
	}
	if !sawUse || !sawResult || !sawText {
		t.Fatalf("stream lost round one or the failover answer: use=%v result=%v text=%v\n%v",
			sawUse, sawResult, sawText, streamEventTypes(events))
	}
}

// TestExecuteStream_EmulatedFirstRound429RetriesSameProvider: the first
// round's dispatch answered 429 before any event, so the same chain entry is
// retried within the budget instead of failing over.
func TestExecuteStream_EmulatedFirstRound429RetriesSameProvider(t *testing.T) {
	p := &emulProvider{streamErrs: []error{upErr(429, "")}}
	p2 := &scriptedProvider{id: "p2"}
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p, p2),
		Health:       routing.NewHealthTracker(),
		Emulator:     &fakeEmulator{searchAnswers: []string{`[]`}},
		RetrySleeper: func(time.Duration) {},
	})

	ch, cancel, trace, err := e.ExecuteStream(context.Background(),
		chain("emul", "p2"), emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	events := drainStream(t, ch)
	if p.streamCalls != 3 {
		t.Fatalf("stream calls = %d, want 3 (429, retried first round, final round)", p.streamCalls)
	}
	if p2.calls != 0 {
		t.Errorf("p2.calls = %d, want 0 — the retry stays on the first chain entry", p2.calls)
	}
	if !hasEvent(trace, routing.EventRetry) {
		t.Error("trace must record the same-provider retry")
	}
	sawText := false
	for _, ev := range events {
		if ev.Type == ir.Delta && ev.Delta.Text == "done" {
			sawText = true
		}
	}
	if !sawText {
		t.Fatalf("events = %v, want the retried round's final answer", streamEventTypes(events))
	}
}

// TestExecuteStream_EmulatedLaterRound429RetriesSameProvider: round one was
// delivered; the second round's dispatch answered 429 before any event, so
// the same chain entry retries the round rather than failing the request.
func TestExecuteStream_EmulatedLaterRound429RetriesSameProvider(t *testing.T) {
	p := &emulProvider{streamErrs: []error{nil, upErr(429, "")}}
	p2 := &scriptedProvider{id: "p2"}
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p, p2),
		Health:       routing.NewHealthTracker(),
		Emulator:     &fakeEmulator{searchAnswers: []string{`[]`}},
		RetrySleeper: func(time.Duration) {},
	})

	ch, cancel, trace, err := e.ExecuteStream(context.Background(),
		chain("emul", "p2"), emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	events := drainStream(t, ch)
	if p.streamCalls != 3 {
		t.Fatalf("stream calls = %d, want 3 (first round, 429, retried second round)", p.streamCalls)
	}
	if p2.calls != 0 {
		t.Errorf("p2.calls = %d, want 0 — the retry stays on the first chain entry", p2.calls)
	}
	if !hasEvent(trace, routing.EventRetry) {
		t.Error("trace must record the same-provider retry")
	}
	var sawResult, sawText, sawDone bool
	for _, ev := range events {
		if ev.Type == ir.BlockStart {
			if r, ok := ev.Part.(ir.ServerToolResultPart); ok && r.ToolName == "web_search" {
				sawResult = true
			}
		}
		if ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaText && ev.Delta.Text == "done" {
			sawText = true
		}
		if ev.Type == ir.Done {
			sawDone = true
		}
	}
	if !sawResult || !sawText || !sawDone {
		t.Fatalf("stream events incomplete: result=%v text=%v done=%v\n%v",
			sawResult, sawText, sawDone, streamEventTypes(events))
	}
}

// thinkingRoundProvider thinks out loud before its web_search call; the
// request never enabled thinking, so the block must not reach the client.
type thinkingRoundProvider struct{ calls int }

func (p *thinkingRoundProvider) ID() string { return "thinker" }
func (p *thinkingRoundProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *thinkingRoundProvider) RefreshCredentials(_ context.Context) error { return nil }
func (p *thinkingRoundProvider) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	p.calls++
	if p.calls == 1 {
		return ir.Response{
			ID:         "m1",
			StopReason: ir.StopToolUse,
			Content: []ir.Part{
				ir.ThinkingPart{Thinking: "pondering the query"},
				ir.ToolCallPart{ID: "tc1", Name: "web_search", Input: []byte(`{"query":"go release"}`)},
			},
		}, nil
	}
	return ir.Response{ID: "m2", StopReason: ir.StopEndTurn, Content: []ir.Part{ir.TextPart{Text: "done"}}}, nil
}
func (p *thinkingRoundProvider) Stream(_ context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	p.calls++
	if p.calls == 1 {
		return streamEvents(
			ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "m1"}},
			ir.StreamEvent{Type: ir.BlockStart, Index: 0, Part: ir.ThinkingPart{}},
			ir.StreamEvent{Type: ir.Delta, Index: 0,
				Delta: ir.DeltaPayload{Kind: ir.DeltaThinking, Text: "pondering the query"}},
			ir.StreamEvent{Type: ir.BlockStop, Index: 0},
			ir.StreamEvent{Type: ir.BlockStart, Index: 1, Part: ir.ToolCallPart{ID: "tc1", Name: "web_search"}},
			ir.StreamEvent{Type: ir.Delta, Index: 1,
				Delta: ir.DeltaPayload{Kind: ir.DeltaToolInput, PartialJSON: `{"query":"go release"}`}},
			ir.StreamEvent{Type: ir.BlockStop, Index: 1},
			ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopToolUse}},
			ir.StreamEvent{Type: ir.Done},
		), func() {}, nil
	}
	return streamEvents(
		ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "m2"}},
		ir.StreamEvent{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		ir.StreamEvent{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "done"}},
		ir.StreamEvent{Type: ir.BlockStop, Index: 0},
		ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
		ir.StreamEvent{Type: ir.Done},
	), func() {}, nil
}

// TestExecuteStream_EmulatedRoundHonorsThinkingRule: the thinking rule
// applies to every round as the stream sends it — an unsolicited thinking
// block is dropped before the client ever sees its BlockStart.
func TestExecuteStream_EmulatedRoundHonorsThinkingRule(t *testing.T) {
	e := roundTripExecutor(&thinkingRoundProvider{}, &fakeEmulator{searchAnswers: []string{`[
		{"URL":"https://go.dev/dl/","Title":"Go Downloads","EncryptedContent":"","PageAge":""}
	]`}})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "thinker"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	var sawUse, sawText bool
	for _, ev := range drainStream(t, ch) {
		if ev.Type == ir.BlockStart {
			if _, ok := ev.Part.(ir.ThinkingPart); ok {
				t.Fatalf("unsolicited thinking block reached the stream: %+v", ev)
			}
			if u, ok := ev.Part.(ir.ServerToolUsePart); ok && u.Name == "web_search" {
				sawUse = true
			}
		}
		if ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaThinking {
			t.Fatalf("unsolicited thinking delta reached the stream: %+v", ev)
		}
		if ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaText && ev.Delta.Text == "done" {
			sawText = true
		}
	}
	if !sawUse || !sawText {
		t.Fatalf("stream lost the round's answer: sawUse=%v sawText=%v", sawUse, sawText)
	}
}

// splitTextProvider streams its answer in two text deltas and holds the
// second until the test releases it.
type splitTextProvider struct {
	release chan struct{}
	calls   int
}

func (p *splitTextProvider) ID() string { return "split" }
func (p *splitTextProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *splitTextProvider) RefreshCredentials(_ context.Context) error { return nil }
func (p *splitTextProvider) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	return ir.Response{ID: "m1", StopReason: ir.StopEndTurn, Content: []ir.Part{ir.TextPart{Text: "firstsecond"}}}, nil
}
func (p *splitTextProvider) Stream(ctx context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	p.calls++
	ch := make(chan ir.StreamEvent)
	go func() {
		defer close(ch)
		send := func(ev ir.StreamEvent) bool {
			select {
			case ch <- ev:
				return true
			case <-ctx.Done():
				return false
			}
		}
		if !send(ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "m1"}}) ||
			!send(ir.StreamEvent{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}}) ||
			!send(ir.StreamEvent{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "first"}}) {
			return
		}
		select {
		case <-p.release:
		case <-ctx.Done():
			return
		}
		if !send(ir.StreamEvent{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "second"}}) ||
			!send(ir.StreamEvent{Type: ir.BlockStop, Index: 0}) ||
			!send(ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}}) {
			return
		}
		send(ir.StreamEvent{Type: ir.Done})
	}()
	return ch, func() {}, nil
}

// TestExecuteStream_EmulatedTextStreamsWithinRound: the text of a round
// reaches the client while the model is still producing the rest of it.
func TestExecuteStream_EmulatedTextStreamsWithinRound(t *testing.T) {
	p := &splitTextProvider{release: make(chan struct{})}
	e := roundTripExecutor(p, &fakeEmulator{})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "split"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	var got strings.Builder
	held := false
	for !held {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("stream closed before the held text arrived: %q", got.String())
			}
			if ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaText {
				got.WriteString(ev.Delta.Text)
				held = got.String() == "first"
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no text while the model still produces it: %q", got.String())
		}
	}
	close(p.release)

	var sawDelta, sawDone bool
	for ev := range ch {
		if ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaText && ev.Delta.Text == "second" {
			sawDelta = true
		}
		if ev.Type == ir.Done {
			sawDone = true
		}
	}
	if !sawDelta || !sawDone {
		t.Fatalf("the released text or the terminal events are missing: sawDelta=%v sawDone=%v", sawDelta, sawDone)
	}
}

// emptyTextProvider streams a text block that never carries content before
// the real answer — a shape the complete decoders discard.
type emptyTextProvider struct{}

func (p *emptyTextProvider) ID() string { return "empty-text" }
func (p *emptyTextProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *emptyTextProvider) RefreshCredentials(_ context.Context) error { return nil }
func (p *emptyTextProvider) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	return ir.Response{}, errors.New("the streamed request must not buffer a round")
}
func (p *emptyTextProvider) Stream(_ context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return streamEvents(
		ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "m1"}},
		ir.StreamEvent{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		ir.StreamEvent{Type: ir.BlockStop, Index: 0},
		ir.StreamEvent{Type: ir.BlockStart, Index: 1, Part: ir.TextPart{}},
		ir.StreamEvent{Type: ir.Delta, Index: 1, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "done"}},
		ir.StreamEvent{Type: ir.BlockStop, Index: 1},
		ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
		ir.StreamEvent{Type: ir.Done},
	), func() {}, nil
}

// TestExecuteStream_EmulatedEmptyTextBlockIsNotSent: an empty text block is
// discarded from the stream as the complete decoders discard it — no
// BlockStart, Delta or BlockStop — and the next block takes its wire index
// without losing its text.
func TestExecuteStream_EmulatedEmptyTextBlockIsNotSent(t *testing.T) {
	e := roundTripExecutor(&emptyTextProvider{}, &fakeEmulator{})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "empty-text"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	events := drainStream(t, ch)
	var starts, deltas, stops []ir.StreamEvent
	for _, ev := range events {
		switch ev.Type {
		case ir.BlockStart:
			starts = append(starts, ev)
		case ir.Delta:
			deltas = append(deltas, ev)
		case ir.BlockStop:
			stops = append(stops, ev)
		}
	}
	if len(starts) != 1 {
		t.Fatalf("BlockStart count = %d, want 1 (the empty text block is not sent): %v",
			len(starts), streamEventTypes(events))
	}
	if _, ok := starts[0].Part.(ir.TextPart); !ok {
		t.Fatalf("BlockStart part = %#v, want the answer text", starts[0].Part)
	}
	if len(deltas) != 1 || deltas[0].Delta.Kind != ir.DeltaText || deltas[0].Delta.Text != "done" {
		t.Fatalf("deltas = %+v, want exactly the answer text %q", deltas, "done")
	}
	if len(stops) != 1 {
		t.Fatalf("BlockStop count = %d, want 1: %v", len(stops), streamEventTypes(events))
	}
	if starts[0].Index != deltas[0].Index || starts[0].Index != stops[0].Index {
		t.Fatalf("block indexes: start=%d delta=%d stop=%d, want one block",
			starts[0].Index, deltas[0].Index, stops[0].Index)
	}
}

// errorAfterTextProvider streams some text and then a terminal error.
type errorAfterTextProvider struct{}

func (p *errorAfterTextProvider) ID() string { return "cut" }
func (p *errorAfterTextProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *errorAfterTextProvider) RefreshCredentials(_ context.Context) error { return nil }
func (p *errorAfterTextProvider) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	return ir.Response{}, errors.New("upstream is down")
}
func (p *errorAfterTextProvider) Stream(_ context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return streamEvents(
		ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "m1"}},
		ir.StreamEvent{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		ir.StreamEvent{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "partial"}},
		ir.StreamEvent{Type: ir.Error, Error: &ir.UpstreamError{Message: "upstream cut the stream"}},
	), func() {}, nil
}

// TestExecuteStream_EmulatedRoundErrorAfterTextKeepsStreamedText: a failure
// after the round's first text keeps the text with the client and terminates
// with the error event, never a provider swap.
func TestExecuteStream_EmulatedRoundErrorAfterTextKeepsStreamedText(t *testing.T) {
	p2 := &scriptedProvider{id: "p2"}
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry: regOf(&errorAfterTextProvider{}, p2),
		Health:   routing.NewHealthTracker(),
		Emulator: &fakeEmulator{},
	})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		chain("cut", "p2"), emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	events := drainStream(t, ch)
	if p2.calls != 0 {
		t.Errorf("p2.calls = %d, want 0 — a mid-stream failure must not fail over", p2.calls)
	}
	var sawText bool
	errorAt := -1
	for i, ev := range events {
		if ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaText && ev.Delta.Text == "partial" {
			sawText = true
		}
		if ev.Type == ir.Error {
			errorAt = i
		}
		if ev.Type == ir.MessageDelta || ev.Type == ir.Done {
			t.Fatalf("a failed round must not end with success events: %v", streamEventTypes(events))
		}
	}
	if !sawText {
		t.Fatalf("the text streamed before the failure was lost: %v", streamEventTypes(events))
	}
	if errorAt < 0 || errorAt != len(events)-1 {
		t.Fatalf("events = %v, want the error event last", streamEventTypes(events))
	}
}

// noDoneProvider ends its round after MessageDelta: the upstream channel
// closes with neither Done nor Error.
type noDoneProvider struct{ calls int }

func (p *noDoneProvider) ID() string { return "no-done" }
func (p *noDoneProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *noDoneProvider) RefreshCredentials(_ context.Context) error { return nil }
func (p *noDoneProvider) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	return ir.Response{}, errors.New("the streamed request must not buffer a round")
}
func (p *noDoneProvider) Stream(_ context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	p.calls++
	return streamEvents(
		ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "m1"}},
		ir.StreamEvent{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		ir.StreamEvent{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "partial"}},
		ir.StreamEvent{Type: ir.BlockStop, Index: 0},
		ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
	), func() {}, nil
}

// TestExecuteStream_EmulatedRoundWithoutDoneIsAnError: a round whose upstream
// stream closes without Done or Error is a broken stream, not a finished
// round. The text already on the wire stays with the client, the stream
// terminates with the error event, and no success events follow.
func TestExecuteStream_EmulatedRoundWithoutDoneIsAnError(t *testing.T) {
	e := roundTripExecutor(&noDoneProvider{}, &fakeEmulator{})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "no-done"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	events := drainStream(t, ch)
	var sawText bool
	errorAt := -1
	for i, ev := range events {
		if ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaText && ev.Delta.Text == "partial" {
			sawText = true
		}
		if ev.Type == ir.Error {
			errorAt = i
		}
		if ev.Type == ir.MessageDelta || ev.Type == ir.Done {
			t.Fatalf("a round without a terminal event must not end with success events: %v", streamEventTypes(events))
		}
	}
	if !sawText {
		t.Fatalf("the text streamed before the close was lost: %v", streamEventTypes(events))
	}
	if errorAt < 0 {
		t.Fatalf("events = %v, want an error event for the missing terminal event", streamEventTypes(events))
	}
	if ue := events[errorAt].Error; ue == nil || !strings.Contains(ue.Message, "terminal event") {
		t.Fatalf("error = %+v, want a message naming the missing terminal event", events[errorAt].Error)
	}
}

// TestExecuteStream_EmulatedStartEventCarriesIDAndModel pins the Start
// snapshot executeEmulatedAsStream opens with: every writer relays
// Start.Response.ID and Start.Response.Model verbatim
// (message_start.message.id/model, the Chat chunk id, response.created), so
// an empty id leaves every surface without one.
func TestExecuteStream_EmulatedStartEventCarriesIDAndModel(t *testing.T) {
	p := &emulProvider{}
	e := roundTripExecutor(p, &fakeEmulator{searchAnswers: []string{`[]`}})
	req := emulatedSearchRequest()

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "emul"}}, req)
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	events := drainStream(t, ch)
	if len(events) == 0 || events[0].Type != ir.Start || events[0].Response == nil {
		t.Fatalf("events = %v, want a Start with a response snapshot first", streamEventTypes(events))
	}
	start := events[0].Response
	if start.ID == "" {
		t.Error("Start.Response.ID is empty: the writers relay it as the message id")
	}
	if !strings.HasPrefix(start.ID, "msg_") {
		t.Errorf("Start.Response.ID = %q, want the msg_ prefix", start.ID)
	}
	if start.Model != req.Model {
		t.Errorf("Start.Response.Model = %q, want the request model %q", start.Model, req.Model)
	}
}

// TestExecuteStream_EmulatedErrorEventCarriesTypedFields pins streamErrorEvent:
// the terminal Error event relays the typed upstream type, code and message
// instead of a message-only error. A 401 is terminal (client_error): one
// dispatch, no retry.
func TestExecuteStream_EmulatedErrorEventCarriesTypedFields(t *testing.T) {
	p := &scriptedProvider{id: "typed-fail", streamErr: []error{&provider.UpstreamError{
		HTTPStatus: 401, Type: "authentication_error", Code: "invalid_api_key", Message: "bad key",
	}}}
	e := roundTripExecutor(p, &fakeEmulator{})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "typed-fail"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream must open the stream and report the failure in it: %v", err)
	}
	defer cancel()

	events := drainStream(t, ch)
	if len(events) != 2 || events[0].Type != ir.Start || events[1].Type != ir.Error {
		t.Fatalf("events = %v, want [start error]", streamEventTypes(events))
	}
	ue := events[1].Error
	if ue == nil {
		t.Fatal("error event carries no error payload")
	}
	if ue.Type != "authentication_error" || ue.Code != "invalid_api_key" || ue.Message != "bad key" {
		t.Errorf("error = {type:%q code:%q message:%q}, want {authentication_error invalid_api_key bad key}",
			ue.Type, ue.Code, ue.Message)
	}
	if p.calls != 1 {
		t.Errorf("stream calls = %d, want 1 (a 401 is terminal, never retried)", p.calls)
	}
}

// usageRoundsProvider reports each round's usage only in the round's terminal
// MessageDelta (the Start event carries none), so the stream's final usage
// must be the sum of both rounds.
type usageRoundsProvider struct{ calls int }

func (p *usageRoundsProvider) ID() string { return "usage-rounds" }
func (p *usageRoundsProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *usageRoundsProvider) RefreshCredentials(_ context.Context) error { return nil }
func (p *usageRoundsProvider) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	return ir.Response{}, errors.New("the streamed request must not buffer a round")
}
func (p *usageRoundsProvider) Stream(_ context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	p.calls++
	if p.calls == 1 {
		return streamEvents(
			ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "m1"}},
			ir.StreamEvent{Type: ir.BlockStart, Index: 0, Part: ir.ToolCallPart{ID: "tc1", Name: "web_search"}},
			ir.StreamEvent{Type: ir.Delta, Index: 0,
				Delta: ir.DeltaPayload{Kind: ir.DeltaToolInput, PartialJSON: `{"query":"go release"}`}},
			ir.StreamEvent{Type: ir.BlockStop, Index: 0},
			ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{
				StopReason: ir.StopToolUse,
				Usage:      ir.Usage{InputTokens: 10, OutputTokens: 5, CacheReadInputTokens: 7},
			}},
			ir.StreamEvent{Type: ir.Done},
		), func() {}, nil
	}
	return streamEvents(
		ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "m2"}},
		ir.StreamEvent{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		ir.StreamEvent{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "done"}},
		ir.StreamEvent{Type: ir.BlockStop, Index: 0},
		ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{
			StopReason: ir.StopEndTurn,
			Usage:      ir.Usage{InputTokens: 3, OutputTokens: 2},
		}},
		ir.StreamEvent{Type: ir.Done},
	), func() {}, nil
}

// TestExecuteStream_EmulatedUsageSumsAcrossRounds pins the cross-round
// addUsage in executeWithEmulation: each round reports its tokens only in its
// terminal MessageDelta, and the stream's final MessageDelta carries the sum
// of both rounds. Without the per-round addUsage the final event would report
// only the last round's usage.
func TestExecuteStream_EmulatedUsageSumsAcrossRounds(t *testing.T) {
	e := roundTripExecutor(&usageRoundsProvider{}, &fakeEmulator{searchAnswers: []string{`[]`}})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "usage-rounds"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	deltas := 0
	var final *ir.MessageDeltaPayload
	for _, ev := range drainStream(t, ch) {
		if ev.Type == ir.MessageDelta {
			deltas++
			final = ev.MessageDelta
		}
	}
	if deltas != 1 || final == nil {
		t.Fatalf("MessageDelta events = %d, want the single terminal one", deltas)
	}
	if final.Usage.InputTokens != 13 || final.Usage.OutputTokens != 7 || final.Usage.CacheReadInputTokens != 7 {
		t.Errorf("final usage = {input:%d output:%d cache_read:%d}, want {13 7 7} (both rounds summed)",
			final.Usage.InputTokens, final.Usage.OutputTokens, final.Usage.CacheReadInputTokens)
	}
}

// splitUsageProvider reports input and cache counters in the round's Start
// event and only the output counter in its terminal MessageDelta — the split
// some upstreams use.
type splitUsageProvider struct{}

func (p *splitUsageProvider) ID() string { return "split-usage" }
func (p *splitUsageProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *splitUsageProvider) RefreshCredentials(_ context.Context) error { return nil }
func (p *splitUsageProvider) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	return ir.Response{}, errors.New("the streamed request must not buffer a round")
}
func (p *splitUsageProvider) Stream(_ context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return streamEvents(
		ir.StreamEvent{Type: ir.Start, Response: &ir.Response{
			ID:    "m1",
			Usage: ir.Usage{InputTokens: 10, CacheReadInputTokens: 7},
		}},
		ir.StreamEvent{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		ir.StreamEvent{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "done"}},
		ir.StreamEvent{Type: ir.BlockStop, Index: 0},
		ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{
			StopReason: ir.StopEndTurn,
			Usage:      ir.Usage{OutputTokens: 5},
		}},
		ir.StreamEvent{Type: ir.Done},
	), func() {}, nil
}

// TestExecuteStream_EmulatedUsageMergesStartAndDelta pins pumpRound's usage
// merge: an upstream that reports input and cache counters in the Start event
// and only the output counter in the terminal MessageDelta keeps the Start's
// counters in the stream's final usage. The terminal event must merge
// field-wise — never replace the Start usage, and never sum, because the
// reference's message_delta.usage may repeat the cumulative input counters.
func TestExecuteStream_EmulatedUsageMergesStartAndDelta(t *testing.T) {
	e := roundTripExecutor(&splitUsageProvider{}, &fakeEmulator{searchAnswers: []string{`[]`}})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "split-usage"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	var final *ir.MessageDeltaPayload
	for _, ev := range drainStream(t, ch) {
		if ev.Type == ir.MessageDelta {
			final = ev.MessageDelta
		}
	}
	if final == nil {
		t.Fatal("stream ended without a terminal MessageDelta")
	}
	if final.Usage.InputTokens != 10 || final.Usage.OutputTokens != 5 || final.Usage.CacheReadInputTokens != 7 {
		t.Errorf("final usage = {input:%d output:%d cache_read:%d}, want {10 5 7} (Start counters kept, terminal output wins)",
			final.Usage.InputTokens, final.Usage.OutputTokens, final.Usage.CacheReadInputTokens)
	}
}

// thinkingOnlyProvider streams a thinking block then its text answer, with no
// tool call for the loop to answer.
type thinkingOnlyProvider struct{}

func (p *thinkingOnlyProvider) ID() string { return "thinking-only" }
func (p *thinkingOnlyProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *thinkingOnlyProvider) RefreshCredentials(_ context.Context) error { return nil }
func (p *thinkingOnlyProvider) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	return ir.Response{}, errors.New("the streamed request must not buffer a round")
}
func (p *thinkingOnlyProvider) Stream(_ context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return streamEvents(
		ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "m1"}},
		ir.StreamEvent{Type: ir.BlockStart, Index: 0, Part: ir.ThinkingPart{}},
		ir.StreamEvent{Type: ir.Delta, Index: 0,
			Delta: ir.DeltaPayload{Kind: ir.DeltaThinking, Text: "pondering the query"}},
		ir.StreamEvent{Type: ir.BlockStop, Index: 0},
		ir.StreamEvent{Type: ir.BlockStart, Index: 1, Part: ir.TextPart{}},
		ir.StreamEvent{Type: ir.Delta, Index: 1, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "done"}},
		ir.StreamEvent{Type: ir.BlockStop, Index: 1},
		ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
		ir.StreamEvent{Type: ir.Done},
	), func() {}, nil
}

// TestExecuteStream_EmulatedRequestedThinkingIsDelivered pins pumpRound's
// display=omitted branch: a request that enabled thinking gets the thinking
// block, but with one empty delta — the provider's thinking text must not
// reach the wire.
func TestExecuteStream_EmulatedRequestedThinkingIsDelivered(t *testing.T) {
	req := emulatedSearchRequest()
	req.ThinkingRequested = true
	req.MarkerThinkingDisplayOmitted = true
	e := roundTripExecutor(&thinkingOnlyProvider{}, &fakeEmulator{})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "thinking-only"}}, req)
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	events := drainStream(t, ch)
	thinkingStarts, thinkingDeltas, thinkingStops := 0, 0, 0
	thinkingIndex := -1
	for i, ev := range events {
		switch ev.Type {
		case ir.BlockStart:
			if _, ok := ev.Part.(ir.ThinkingPart); ok {
				thinkingStarts++
				thinkingIndex = ev.Index
			}
		case ir.Delta:
			if ev.Delta.Kind == ir.DeltaThinking {
				thinkingDeltas++
				if ev.Delta.Text != "" {
					t.Errorf("thinking delta text = %q, want empty (display=omitted)", ev.Delta.Text)
				}
			}
		case ir.BlockStop:
			if ev.Index == thinkingIndex {
				thinkingStops++
			}
		}
		// The provider's reasoning must not appear anywhere on the wire.
		if ev.Delta.Text == "pondering the query" {
			t.Errorf("event %d leaked the provider's thinking text: %+v", i, ev)
		}
		if tp, ok := ev.Part.(ir.ThinkingPart); ok && tp.Thinking != "" {
			t.Errorf("event %d leaked the provider's thinking text: %+v", i, ev)
		}
	}
	if thinkingStarts != 1 || thinkingDeltas != 1 || thinkingStops != 1 {
		t.Fatalf("thinking blocks = start:%d delta:%d stop:%d, want one of each: %v",
			thinkingStarts, thinkingDeltas, thinkingStops, streamEventTypes(events))
	}
}

// A cancellation arriving while the emulated round trip is still running
// must not deadlock: the stream closes (with at most an error event) and
// ExecuteStream's returned cancel releases everything.
func TestExecuteStream_StreamEmulationRespectsCancel(t *testing.T) {
	p := &emulProvider{}
	emu := &fakeEmulator{searchAnswers: []string{`[]`}}
	e := roundTripExecutor(p, emu)

	ctx, c := context.WithCancel(context.Background())
	ch, cancel, _, err := e.ExecuteStream(ctx,
		[]routing.ChainEntry{{ProviderID: "emul"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	c()

	// The channel must close promptly; any events before that are legal
	// (already-dispatched rounds may have produced some).
	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return // closed — no deadlock, no leak
			}
		case <-deadline:
			t.Fatal("emulated stream did not close after cancellation")
		}
	}
}
