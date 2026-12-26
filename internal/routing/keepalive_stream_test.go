package routing_test

// Liveness on the emulated streaming path: the client should not sit in
// silence while the proxy works with no upstream connection open — during an
// emulated tool call (the search/page fetch runs locally, no provider stream
// exists) and while the walk waits out an announced window between rounds.
// The client's own line form is the relay's job; the executor emits ir.Ping,
// which every writer renders (Anthropic `ping`, an SSE comment line, a
// WebSocket Ping frame).

import (
	"context"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// delayedSearchEmulator holds the search answer so the test can observe the
// stream while the proxy is inside the emulator call.
type delayedSearchEmulator struct {
	fakeEmulator
	delay time.Duration
}

func (d *delayedSearchEmulator) Search(ctx context.Context, query string, st ir.ServerToolConfig) ([]ir.WebSearchResultItem, error) {
	select {
	case <-time.After(d.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return d.fakeEmulator.Search(ctx, query, st)
}

// keepaliveExecutor wires an executor with a short liveness interval.
func keepaliveExecutor(p provider.Provider, emu routing.Emulator, cfg routing.ExecutorConfig) *routing.Executor {
	cfg.Registry = regOf(p)
	if cfg.Health == nil {
		cfg.Health = routing.NewHealthTracker()
	}
	cfg.Emulator = emu
	cfg.KeepaliveInterval = 5 * time.Millisecond
	return routing.NewExecutor(cfg)
}

// TestExecuteStream_EmulatedSendsKeepalivesDuringToolCall: while the emulator
// answers a web_search, the open stream carries keepalives; the round's
// synthesized blocks and the final answer follow, and nothing is sent after
// the terminal event.
func TestExecuteStream_EmulatedSendsKeepalivesDuringToolCall(t *testing.T) {
	p := &emulProvider{}
	emu := &delayedSearchEmulator{
		delay: 100 * time.Millisecond,
		fakeEmulator: fakeEmulator{searchAnswers: []string{`[
			{"URL":"https://go.dev/dl/","Title":"Go Downloads","EncryptedContent":"","PageAge":""}
		]`}},
	}
	e := keepaliveExecutor(p, emu, routing.ExecutorConfig{})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "emul"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	events := drainStream(t, ch)

	pingAt := -1
	useAt := -1
	doneAt := -1
	for i, ev := range events {
		switch ev.Type {
		case ir.Ping:
			if pingAt < 0 {
				pingAt = i
			}
		case ir.Done:
			doneAt = i
		case ir.BlockStart:
			if u, ok := ev.Part.(ir.ServerToolUsePart); ok && u.Name == "web_search" && useAt < 0 {
				useAt = i
			}
		}
	}
	if pingAt < 0 {
		t.Fatalf("no keepalive while the emulator ran: %v", streamEventTypes(events))
	}
	if useAt < 0 {
		t.Fatalf("the answered tool block is missing: %v", streamEventTypes(events))
	}
	if pingAt > useAt {
		t.Errorf("keepalive at %d follows the tool block at %d; it must cover the emulator call before it",
			pingAt, useAt)
	}
	if doneAt != len(events)-1 {
		t.Errorf("Done at %d, want the final event (nothing after the terminal event): %v",
			doneAt, streamEventTypes(events))
	}
}

// TestExecuteStream_EmulatedSendsKeepalivesWhileWaitingForSlot: the walk
// pauses for an announced window between rounds; the already-open stream
// carries keepalives for the length of the wait, then the answer.
func TestExecuteStream_EmulatedSendsKeepalivesWhileWaitingForSlot(t *testing.T) {
	p := &scriptedProvider{id: "slot",
		streamErr: []error{announcedWaitErr(100 * time.Millisecond)},
		streamScript: [][]ir.StreamEvent{nil, {
			{Type: ir.Start, Response: &ir.Response{ID: "m1"}},
			{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
			{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "served"}},
			{Type: ir.BlockStop, Index: 0},
			{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
			{Type: ir.Done},
		}}}
	// BackoffCeiling below the announced window routes the attempt into the
	// announced-wait pass, which pays the wait with the real timer (the
	// injected sleeper is reserved for tests that do not want to wait).
	e := keepaliveExecutor(p, nil, routing.ExecutorConfig{BackoffCeiling: time.Millisecond})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "slot"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	events := drainStream(t, ch)

	pingAt, textAt := -1, -1
	for i, ev := range events {
		if ev.Type == ir.Ping && pingAt < 0 {
			pingAt = i
		}
		if ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaText && ev.Delta.Text == "served" && textAt < 0 {
			textAt = i
		}
	}
	if pingAt < 0 {
		t.Fatalf("no keepalive while the announced wait was paid: %v", streamEventTypes(events))
	}
	if textAt < 0 {
		t.Fatalf("the re-queried dispatch's answer is missing: %v", streamEventTypes(events))
	}
	if pingAt > textAt {
		t.Errorf("keepalive at %d follows the answer at %d; it must cover the wait before it", pingAt, textAt)
	}
	if last := events[len(events)-1]; last.Type != ir.Done {
		t.Errorf("last event = %s, want Done (nothing after the terminal event)", last.Type)
	}
}

// TestExecuteStream_PlainSendsKeepalivesWhileWaitingForSlot: a plain stream
// (no emulated tools) that pays an announced window before its first byte
// does not sit silent during the wait either: the caller's wire writer, once
// attached, keeps the client alive for the length of the wait.
func TestExecuteStream_PlainSendsKeepalivesWhileWaitingForSlot(t *testing.T) {
	p := &scriptedProvider{id: "plain",
		streamErr: []error{announcedWaitErr(100 * time.Millisecond)},
		streamScript: [][]ir.StreamEvent{nil, {
			{Type: ir.Start, Response: &ir.Response{ID: "m1"}},
			{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
			{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "served"}},
			{Type: ir.BlockStop, Index: 0},
			{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
			{Type: ir.Done},
		}}}
	// BackoffCeiling below the announced window routes the attempt into the
	// announced-wait pass, which pays the wait with the real timer (the
	// injected sleeper is reserved for tests that do not want to wait).
	e := keepaliveExecutor(p, nil, routing.ExecutorConfig{BackoffCeiling: time.Millisecond})

	writes := 0
	ctx := routing.WithKeepaliveWriter(context.Background(), func() error {
		writes++
		return nil
	})
	ch, cancel, _, err := e.ExecuteStream(ctx,
		chain("plain"), ir.Request{Model: "m", Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	events := drainStream(t, ch)

	if writes == 0 {
		t.Fatal("no keepalive while the plain stream paid its announced wait")
	}
	servedAt := -1
	for i, ev := range events {
		if ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaText && ev.Delta.Text == "served" {
			servedAt = i
		}
	}
	if servedAt < 0 {
		t.Fatalf("the re-queried dispatch's answer is missing: %v", streamEventTypes(events))
	}
	if last := events[len(events)-1]; last.Type != ir.Done {
		t.Errorf("last event = %s, want Done (nothing after the terminal event)", last.Type)
	}
}

// TestExecuteStream_EmulatedForwardsUpstreamPing: an upstream keepalive in the
// middle of a round is not swallowed by the emulation pump; the client
// receives it, in its own line form, between the round's normal events.
func TestExecuteStream_EmulatedForwardsUpstreamPing(t *testing.T) {
	p := &scriptedProvider{id: "ping", streamScript: [][]ir.StreamEvent{{
		{Type: ir.Start, Response: &ir.Response{ID: "m1"}},
		{Type: ir.Ping},
		{Type: ir.Comment},
		{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "ok"}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
		{Type: ir.Done},
	}}}
	e := keepaliveExecutor(p, nil, routing.ExecutorConfig{})

	ch, cancel, _, err := e.ExecuteStream(context.Background(),
		[]routing.ChainEntry{{ProviderID: "ping"}}, emulatedSearchRequest())
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()
	events := drainStream(t, ch)

	pingAt, commentAt, textAt := -1, -1, -1
	for i, ev := range events {
		switch ev.Type {
		case ir.Ping:
			if pingAt < 0 {
				pingAt = i
			}
		case ir.Comment:
			if commentAt < 0 {
				commentAt = i
			}
		case ir.Delta:
			if ev.Delta.Kind == ir.DeltaText && ev.Delta.Text == "ok" && textAt < 0 {
				textAt = i
			}
		}
	}
	if pingAt < 0 || commentAt < 0 {
		t.Fatalf("upstream keepalives were dropped: %v", streamEventTypes(events))
	}
	if pingAt > textAt || commentAt > textAt {
		t.Errorf("keepalive positions ping=%d comment=%d, answer=%d; the relay must keep the upstream order",
			pingAt, commentAt, textAt)
	}
}
