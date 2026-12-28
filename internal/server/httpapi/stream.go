package httpapi

// Shared streaming relay for every client surface.
//
// A stream is dispatched off the request goroutine so the response can be
// held open while the upstream is silent — including an upstream that has
// not sent its own response headers yet. Headers are committed lazily, at the
// first wire frame (an upstream event or an idle keepalive): a dispatch
// failure that arrives before that keeps its HTTP error status, while one
// that arrives after the stream committed goes out as the surface's terminal
// stream error event.
//
// While waiting for the dispatch or for the next upstream event, the relay
// emits the encoder's own keepalive event (ir.Ping) every KeepaliveInterval:
// an Anthropic `ping` event on /v1/messages, an SSE comment on the OpenAI
// Chat and Responses wires, nothing on Ollama NDJSON (which has no comment
// channel). Upstream pings and comments arrive as IR events and are relayed
// in order; each frame resets the idle timer, and the timer is stopped at the
// terminal event so no keepalive ever follows it.

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// streamStart is the ExecuteStream result delivered to the relay loop.
type streamStart struct {
	ch     <-chan ir.StreamEvent
	cancel func()
	trace  *routing.Trace
	err    error
}

// streamOutcome is what the relay loop observed: the executor trace, the
// dispatch failure (if any), whether any frame reached the client, and the
// terminal usage/error of a dispatched stream.
type streamOutcome struct {
	trace     *routing.Trace
	startErr  error
	committed bool
	usage     *ir.Usage
	streamErr *ir.UpstreamError

	// Request-tracking metrics observed while relaying: time to the first
	// content event, the terminal stop reason, the client tool-call count and
	// whether any event was observed at all (a stream that never produced an
	// event records nothing).
	ttftMS          int64
	ttftSet         bool
	stopReason      ir.StopReason
	toolCalls       int64
	metricsRecorded bool
}

// streamPumpConfig configures one client stream.
type streamPumpConfig struct {
	ctx         context.Context
	enc         translate.StreamEncoder
	keepalive   time.Duration
	dispatch    <-chan streamStart
	commit      func()
	clientModel string
	ew          errorWriter
	// startedAt is the request start the latency measurement uses; the zero
	// value falls back to runStream's entry time.
	startedAt time.Time
	// onEvent observes each non-terminal event before it is encoded (answer
	// capture, block counts, history assembly).
	onEvent func(ir.StreamEvent)
	// afterError runs after a terminal stream error event is written
	// (Responses WebSocket's response.failed frame).
	afterError func(*ir.UpstreamError)
}

// startStream runs ExecuteStream off the request goroutine and returns the
// result channel plus a cancel for the dispatch context. The result channel
// is unbuffered: a relay that has already returned cancels the dispatch
// instead of leaving the goroutine parked or its upstream stream open.
func (a *api) startStream(ctx context.Context, chain []routing.ChainEntry, req ir.Request) (<-chan streamStart, func()) {
	dispatchCtx, cancel := context.WithCancel(ctx)
	out := make(chan streamStart)
	go func() {
		ch, streamCancel, trace, err := a.executor.ExecuteStream(dispatchCtx, chain, req)
		select {
		case out <- streamStart{ch: ch, cancel: streamCancel, trace: trace, err: err}:
		case <-dispatchCtx.Done():
			if streamCancel != nil {
				streamCancel()
			}
		}
	}()
	return out, cancel
}

// readyDispatch wraps an already-open stream as an immediately delivered
// dispatch result (the Responses WebSocket transport dispatches synchronously
// before relaying its turn).
func readyDispatch(ch <-chan ir.StreamEvent, trace *routing.Trace, cancel func()) <-chan streamStart {
	out := make(chan streamStart, 1)
	out <- streamStart{ch: ch, cancel: cancel, trace: trace}
	return out
}

// streamCommit returns the lazy header commit: the success status and headers
// are written and flushed once, immediately before the first wire frame.
func streamCommit(w http.ResponseWriter) func() {
	return func() {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
}

// streamErrorFields maps a dispatch failure onto the surface's stream error
// event fields once the response has committed to a stream.
func streamErrorFields(ew errorWriter, err error) *ir.UpstreamError {
	if errors.Is(err, routing.ErrChainOverloaded) && ew.overloadStatus > 0 {
		msg, _ := overloadMessage(err)
		return &ir.UpstreamError{Type: ew.overloadType, Message: msg}
	}
	_, errType, msg := mapRouteError(err)
	return &ir.UpstreamError{Type: errType, Message: msg}
}

// runStream drives one client stream from dispatch through the terminal
// event. It owns the only writer to enc, so frames and keepalives never
// interleave.
func runStream(cfg streamPumpConfig) (out streamOutcome) {
	startedAt := cfg.startedAt
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	committed := false
	var timer *time.Timer
	var tick <-chan time.Time
	if cfg.keepalive > 0 {
		timer = time.NewTimer(cfg.keepalive)
		defer timer.Stop()
		tick = timer.C
	}
	reset := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(cfg.keepalive)
	}
	commitOnce := func() {
		if committed {
			return
		}
		committed = true
		if cfg.commit != nil {
			cfg.commit()
		}
	}
	write := func(ev ir.StreamEvent) error {
		commitOnce()
		return cfg.enc.Write(cfg.ctx, ev)
	}

	dispatch := cfg.dispatch
	var ch <-chan ir.StreamEvent
	var cancel func()
	defer func() {
		out.committed = committed
		if cancel != nil {
			cancel()
		}
	}()

	for {
		select {
		case <-cfg.ctx.Done():
			return out
		case res := <-dispatch:
			dispatch = nil
			out.trace = res.trace
			cancel = res.cancel
			if res.err != nil {
				out.startErr = res.err
				if !committed {
					return out
				}
				// Headers are already on the wire: the failure becomes the
				// surface's terminal stream error event instead of an HTTP
				// error status that can no longer be sent.
				_ = write(ir.StreamEvent{Type: ir.Error, Error: streamErrorFields(cfg.ew, res.err)})
				return out
			}
			ch = res.ch
			reset()
		case <-tick:
			if err := write(ir.StreamEvent{Type: ir.Ping}); err != nil {
				return out
			}
			if timer != nil {
				timer.Reset(cfg.keepalive)
			}
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			if ev.Type == ir.Start {
				if ev.Response == nil {
					ev.Response = &ir.Response{}
				}
				ev.Response.Model = cfg.clientModel
			}
			if ev.Type == ir.Error {
				if ev.Error == nil {
					ev.Error = &ir.UpstreamError{}
				}
				if ev.Error.Type == "" {
					ev.Error.Type = errTypeUpstream
				}
				out.streamErr = ev.Error
				_ = write(ev)
				if cfg.afterError != nil {
					cfg.afterError(ev.Error)
				}
				return out
			}
			out.metricsRecorded = true
			if !out.ttftSet && isFirstContentEvent(ev) {
				t := time.Since(startedAt).Milliseconds()
				if t < 0 {
					t = 0
				}
				out.ttftMS, out.ttftSet = t, true
			}
			if ev.Type == ir.BlockStart {
				if _, ok := ev.Part.(ir.ToolCallPart); ok {
					out.toolCalls++
				}
			}
			if ev.Type == ir.MessageDelta && ev.MessageDelta != nil {
				if ev.MessageDelta.StopReason != "" {
					out.stopReason = ev.MessageDelta.StopReason
				}
				u := ev.MessageDelta.Usage
				out.usage = &u
			}
			if cfg.onEvent != nil {
				cfg.onEvent(ev)
			}
			if err := write(ev); err != nil {
				return out
			}
			if ev.Type == ir.Done {
				return out
			}
			reset()
		}
	}
}

// isFirstContentEvent reports whether ev carries the model's first output
// token/content: a non-empty text/thinking/tool-input delta, or the start of
// a tool-call block (which announces the call before any input delta).
func isFirstContentEvent(ev ir.StreamEvent) bool {
	switch ev.Type {
	case ir.Delta:
		switch ev.Delta.Kind {
		case ir.DeltaText, ir.DeltaThinking:
			return ev.Delta.Text != ""
		case ir.DeltaToolInput:
			return ev.Delta.PartialJSON != ""
		}
	case ir.BlockStart:
		switch ev.Part.(type) {
		case ir.ToolCallPart, ir.ServerToolUsePart:
			return true
		}
	}
	return false
}
