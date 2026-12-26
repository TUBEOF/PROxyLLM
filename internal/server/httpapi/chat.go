package httpapi

// POST /v1/chat/completions: the
// OpenAI chat surface. The client body decodes through the chat codec into
// IR, routes, executes, and re-encodes into the chat wire — same-surface
// relay with the per-model compat policy applied first.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tubeof/proxyllm/internal/auth"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate"
	"github.com/tubeof/proxyllm/internal/translate/ir"
	"github.com/tubeof/proxyllm/internal/translate/openai"
)

// chatProbe is the raw-body probe for reasoning_effort: the chat
// codec has no wire field for it (the chat surface never forwards effort
// hints upstream verbatim), but the compat policy must see the intent —
// a block/strip policy is decided by the client's thinking request, not
// by what the codec kept.
type chatProbe struct {
	ReasoningEffort string `json:"reasoning_effort"`
}

// handleChat serves POST /v1/chat/completions (streaming + non-streaming).
func (a *api) handleChat(w http.ResponseWriter, r *http.Request) {
	ew := openAIErrorWriter()
	raw, ok := readBody(w, r, ew)
	if !ok {
		a.writeRequestLog(r.Context(), auth.ClientKeyIDFromContext(r.Context()), "", "",
			http.StatusRequestEntityTooLarge, 0, nil, nil, "request body exceeds the 32MB limit")
		return
	}

	// Decode through the surface codec.
	codec := openai.Codec{}
	req, err := codec.DecodeRequest(raw)
	if err != nil {
		status, msg := a.writeDecodeError(w, openAIErrorWriter(), err)
		a.writeRequestLog(r.Context(), auth.ClientKeyIDFromContext(r.Context()),
			"", "", status, 0, nil, nil, msg)
		return
	}

	// Probe the raw body for reasoning_effort: translate to the IR
	// Thinking intent so ApplyCompat governs it.
	var probe chatProbe
	if json.Unmarshal(raw, &probe) == nil && probe.ReasoningEffort != "" {
		if req.Thinking == nil {
			req.Thinking = &ir.ThinkingConfig{Enabled: true}
		}
	}

	// Log-meta annotation + in-flight registration (Logs-page redesign):
	// one call at the decode site — the ~20 writeRequestLog call sites
	// read the meta from the request context.
	r2 := a.beginRequest(r, protocolOpenAI, raw, req)

	a.runChat(w, r2, raw, req)
}

// runChat executes the shared pipeline for the chat surface. r arrives
// annotated (logmeta: protocol/features/conversation + in-flight
// registration) — every writeRequestLog call site below reads the meta
// from its context. GET /v1/models stays unlogged by design: no upstream
// dispatch, no usage, no conversation context.
func (a *api) runChat(w http.ResponseWriter, r *http.Request, raw []byte, req ir.Request) {
	ew := openAIErrorWriter()

	ctx := r.Context()
	keyID := auth.ClientKeyIDFromContext(ctx)

	if err := routing.RequireMessages(req); err != nil {
		_, _ = a.writeRouteError(w, ew, err)
		a.writeRequestLog(ctx, keyID, req.Model, "", http.StatusBadRequest, 0,
			nil, nil, redactedMessage(err))
		return
	}

	compat := a.compatFor(ctx, req.Model)
	req, compatTrace, err := routing.ApplyCompat(compat, req)
	if err != nil {
		// ErrThinkingBlocked → 400 error body + log row (never silent).
		_, _ = a.writeRouteError(w, ew, err)
		a.writeRequestLog(ctx, keyID, req.Model, "", http.StatusBadRequest, 0,
			nil, routeTrace(compatTrace), redactedMessage(err))
		return
	}

	chain, routerTrace, err := a.router.ResolveChainFor(req.Model,
		routing.RequiredCapabilities(req), routing.WithKeyID(keyID), routing.WithRequestContext(ctx))
	if err != nil {
		_, _ = a.writeRouteError(w, ew, err)
		a.writeRequestLog(ctx, keyID, req.Model, "", ew.errorStatus(err), 0,
			nil, routeTrace(compatTrace, routerTrace), redactedMessage(err))
		return
	}

	// Model identity: resolve the chain entries' routing ID to the wire
	// name; req.Model stays the client-facing ID (echoed to the client + logged).
	resolveTrace := &routing.Trace{}
	chain = a.resolveChainWireModels(ctx, chain, resolveTrace)

	if req.Stream {
		a.streamChat(w, r, keyID, req, chain, compatTrace, routerTrace, resolveTrace)
		return
	}

	start := time.Now()
	resp, execTrace, err := a.executor.Execute(ctx, chain, req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		// Executor failures carry their trace — log the row from it.
		_, msg := a.writeRouteError(w, ew, err)
		a.writeRequestLog(ctx, keyID, req.Model, lastProvider(execTrace),
			ew.errorStatus(err), latency, nil,
			routeTrace(compatTrace, routerTrace, resolveTrace, execTrace), msg)
		return
	}

	// Echo the requested model name (see messages.go).
	resp.Model = req.Model
	// Capture the answer the client is about to receive (see capture.go).
	captureResponse(ctx, resp)
	out, err := openai.Codec{}.EncodeResponse(resp)
	if err != nil {
		_, msg := a.writeRouteError(w, ew, err)
		a.writeRequestLog(ctx, keyID, req.Model, lastProvider(execTrace),
			http.StatusInternalServerError, latency, nil,
			routeTrace(compatTrace, routerTrace, resolveTrace, execTrace), msg)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)

	usage := resp.Usage
	a.writeRequestLog(ctx, keyID, req.Model, lastProvider(execTrace),
		http.StatusOK, latency, &usage,
		routeTrace(compatTrace, routerTrace, resolveTrace, execTrace), "")
}

// streamChat relays an upstream stream to the chat-wire client: data-only
// SSE frames, [DONE] terminal, per-event flush.
func (a *api) streamChat(w http.ResponseWriter, r *http.Request, keyID string, req ir.Request, chain []routing.ChainEntry, traces ...*routing.Trace) {
	// Declare the event-stream response up front, before any dispatch
	// (a pre-stream failure below still substitutes a real error).
	writeSSEHeaders(w)

	ew := openAIErrorWriter()

	ctx := r.Context()

	start := time.Now()
	// The walk (its announced wait above all) runs inside the call below, so
	// a keepalive during it can only reach the client through a wire write:
	// once one went out the SSE body is open, and a later walk failure ends
	// the stream as its error event, not as an HTTP error.
	var keptAlive atomic.Bool
	ctx = routing.WithKeepaliveWriter(ctx, func() error {
		keptAlive.Store(true)
		return writeSSEKeepalive(w)
	})
	ch, cancel, execTrace, err := a.executor.ExecuteStream(ctx, chain, req)
	if err != nil {
		// Pre-stream failure: a normal HTTP error is still possible.
		_, errType, msg := streamErrorFields(ew, err)
		if keptAlive.Load() {
			enc := openai.NewStreamEncoder(w)
			_ = enc.Write(ctx, ir.StreamEvent{Type: ir.Error,
				Error: &ir.UpstreamError{Type: errType, Message: msg}})
		} else {
			_, msg = a.writeRouteError(w, ew, err)
		}
		a.writeRequestLog(ctx, keyID, req.Model, lastProvider(execTrace),
			ew.errorStatus(err), time.Since(start).Milliseconds(), nil,
			routeTrace(append(traces, execTrace)...), msg)
		return
	}
	defer cancel()

	enc := openai.NewStreamEncoder(w)
	var terminalUsage *ir.Usage
	var streamErr *ir.UpstreamError
	var answer strings.Builder
	counts := &streamBlocks{}
	relayStream(ctx, ch, enc, &terminalUsage, &streamErr, req.Model, &answer, counts)
	// Capture the answer the client streamed (see capture.go).
	captureResponseText(ctx, req.Model, answer.String())
	// Mid-stream outcome correction (4a): dispatch success was reported
	// at ExecuteStream; a stream that failed mid-stream still counts as
	// a breaker failure.
	latency := time.Since(start).Milliseconds()
	status := http.StatusOK
	// features.blocks: the answer's block sequence rides the row.
	if meta := metaFromCtx(ctx); meta != nil && counts.present() {
		meta.blocks = counts
	}
	var errMsg string
	if streamErr != nil {
		// ErrorRedacted contract: credential shapes never persist raw.
		errMsg = redactUpstreamMessage(streamErr.Message)
		// The dispatch succeeded, so the row needs this event to read as a
		// mid-stream failure (never as an ordinary dispatch outcome).
		execTrace.StreamFailed(lastProvider(execTrace), errMsg)
	}
	// An abandoned request is still logged — it really happened — but it is
	// neither a success nor a failure for the provider, because nothing was
	// learned about it. Reporting the dispatch success again here would clear a
	// breaker the client's own departure had nothing to do with.
	if gone, abandoned := abandonmentStatus(ctx); abandoned {
		status = gone
	} else {
		// Mid-stream outcome correction (4a): dispatch success was reported at
		// ExecuteStream; a stream that failed mid-stream still counts as a
		// breaker failure.
		a.executor.ReportStreamOutcome(lastProvider(execTrace), streamErr)
	}
	var usageArg *ir.Usage
	if terminalUsage != nil {
		usageArg = terminalUsage
	}
	a.writeRequestLog(ctx, keyID, req.Model, lastProvider(execTrace),
		status, latency, usageArg,
		routeTrace(append(traces, execTrace)...), errMsg)
}

// readBody reads the request body with the shared limits. One extra byte
// is read past the cap so truncation is detected and reported as 413 —
// a silently truncated body would otherwise surface as a confusing JSON
// decode error (input validation).
func readBody(w http.ResponseWriter, r *http.Request, ew errorWriter) ([]byte, bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		ew.write(w, http.StatusBadRequest, errTypeInvalidRequest, "unable to read request body")
		return nil, false
	}
	if len(raw) > maxBodyBytes {
		ew.write(w, http.StatusRequestEntityTooLarge, errTypeInvalidRequest,
			"request body exceeds the 32MB limit")
		return nil, false
	}
	return raw, true
}

// maxBodyBytes caps request bodies (input validation).
const maxBodyBytes = 32 << 20

// streamBlocks counts the content blocks a relayed stream carried — the
// features.blocks field on the request row ("de(n)kt, keine Ausgabe, denkt
// weiter" reports read off it: thinking:N text:M).
type streamBlocks struct {
	thinking, text int
}

// recorded on the row only when the answer actually had blocks.
func (c *streamBlocks) present() bool { return c != nil && c.thinking+c.text > 0 }

// relayStream forwards canonical events to the client encoder until the
// upstream channel closes, capturing the terminal usage and any terminal
// error for the request-log row. Mid-stream errors keep HTTP 200 (the SSE
// stream already started) and terminate with a protocol-conform error
// event; an empty error type is normalized (the transport pump reports
// body-read failures with the message only). The Start event's model is
// rewritten to clientModel: the client's requested model name is echoed
// (alias routing), never the upstream-internal name.
//
// answer accumulates the streamed text for the log's payload capture; a nil
// builder skips the accumulation (the caller that does not want the answer
// pays nothing for it).
func relayStream(ctx context.Context, ch <-chan ir.StreamEvent, enc translate.StreamEncoder, terminalUsage **ir.Usage, streamErr **ir.UpstreamError, clientModel string, answer *strings.Builder, counts *streamBlocks) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if counts != nil {
				switch ev.Part.(type) {
				case ir.ThinkingPart:
					counts.thinking++
				case ir.TextPart:
					counts.text++
				}
			}
			if ev.Type == ir.Start {
				if ev.Response == nil {
					ev.Response = &ir.Response{}
				}
				ev.Response.Model = clientModel
			}
			if ev.Type == ir.Error {
				if ev.Error != nil {
					if ev.Error.Type == "" {
						ev.Error.Type = errTypeUpstream
					}
					*streamErr = ev.Error
				}
				// The error event is terminal — nothing may
				// follow it on the wire, so stop relaying even if a
				// misbehaving provider kept the channel open.
				_ = enc.Write(ctx, ev)
				return
			}
			if ev.Type == ir.MessageDelta && ev.MessageDelta != nil {
				u := ev.MessageDelta.Usage
				*terminalUsage = &u
			}
			if answer != nil && ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaText {
				answer.WriteString(ev.Delta.Text)
			}
			// A failed client write (disconnect) must stop the pump —
			// keep relaying only while the client is actually receiving.
			if enc.Write(ctx, ev) != nil {
				return
			}
		}
	}
}
