package httpapi

// POST /v1/messages (+ ?beta=true path match), POST
// /v1/messages/count_tokens (heuristic estimate), and the Anthropic-shaped
// half of GET /v1/models. The mock upstream in tests speaks OpenAI chat
// wire — this surface is where the cross-surface translation contract is
// proven.

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tubeof/proxyllm/internal/auth"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/anthropic"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// handleMessages serves POST /v1/messages (streaming + non-streaming).
// The ServeMux pattern matches the path only, so ?beta=true rides along
// naturally.
func (a *api) handleMessages(w http.ResponseWriter, r *http.Request) {
	ew := anthropicErrorWriter()

	raw, ok := readBody(w, r, ew)
	if !ok {
		a.writeRequestLog(r.Context(), auth.ClientKeyIDFromContext(r.Context()), "", "",
			http.StatusRequestEntityTooLarge, 0, nil, nil, "request body exceeds the 32MB limit")
		return
	}

	req, err := anthropic.Codec{}.DecodeRequest(raw)
	if err != nil {
		status, msg := a.writeDecodeError(w, ew, err)
		a.writeRequestLog(r.Context(), auth.ClientKeyIDFromContext(r.Context()),
			"", "", status, 0, nil, nil, msg)
		return
	}

	// Log-meta annotation + in-flight registration (Logs-page redesign).
	r = a.beginRequest(r, protocolAnthropic, raw, req)

	ctx := r.Context()
	keyID := auth.ClientKeyIDFromContext(ctx)

	// Global non-Claude switch (ADR-008): gate before compat/routing
	// so block dispatches nothing. The gate's events ride the same trace
	// the compat application builds — one route_trace, never silent.
	compatTrace := &routing.Trace{}
	if err := a.applyNonClaudeGate(ctx, req.Model, compatTrace); err != nil {
		_, _ = a.writeRouteError(w, ew, err)
		a.writeRequestLog(ctx, keyID, req.Model, "", http.StatusBadRequest, 0,
			nil, routeTrace(compatTrace), redactedMessage(err))
		return
	}

	if err := routing.RequireMessages(req); err != nil {
		_, _ = a.writeRouteError(w, ew, err)
		a.writeRequestLog(ctx, keyID, req.Model, "", http.StatusBadRequest, 0,
			nil, routeTrace(compatTrace), redactedMessage(err))
		return
	}

	compat := a.compatFor(ctx, req.Model)
	req, applyTrace, err := routing.ApplyCompat(compat, req)
	if err != nil {
		// ErrThinkingBlocked → 400 error envelope + log row.
		_, _ = a.writeRouteError(w, ew, err)
		a.writeRequestLog(ctx, keyID, req.Model, "", http.StatusBadRequest, 0,
			nil, routeTrace(compatTrace, applyTrace), redactedMessage(err))
		return
	}

	chain, routerTrace, err := a.router.ResolveChainFor(req.Model,
		routing.RequiredCapabilities(req), routing.WithKeyID(keyID), routing.WithRequestContext(ctx))
	if err != nil {
		_, _ = a.writeRouteError(w, ew, err)
		a.writeRequestLog(ctx, keyID, req.Model, "", ew.errorStatus(err), 0,
			nil, routeTrace(compatTrace, applyTrace, routerTrace), redactedMessage(err))
		return
	}

	// Model identity: the chain entries' routing ID resolves to the
	// upstream wire name for dispatch; req.Model (the client-facing ID) is
	// unchanged for the client echo and the log row.
	resolveTrace := &routing.Trace{}
	chain = a.resolveChainWireModels(ctx, chain, resolveTrace)

	if req.Stream {
		a.streamMessages(w, r, keyID, req, chain, compatTrace, applyTrace, routerTrace, resolveTrace)
		return
	}

	start := time.Now()
	resp, execTrace, err := a.executor.Execute(ctx, chain, req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		_, msg := a.writeRouteError(w, ew, err)
		a.writeRequestLog(ctx, keyID, req.Model, lastProvider(execTrace),
			ew.errorStatus(err), latency, nil,
			routeTrace(compatTrace, applyTrace, routerTrace, resolveTrace, execTrace), msg)
		return
	}

	// The client-facing response echoes the requested model name —
	// never the upstream-internal one (alias/routed model names stay
	// invisible to the client).
	resp.Model = req.Model
	// Capture the answer the client is about to receive, under the same model
	// name it sees.
	captureResponse(ctx, resp)
	out, err := anthropic.Codec{}.EncodeResponse(resp)
	if err != nil {
		_, msg := a.writeRouteError(w, ew, err)
		a.writeRequestLog(ctx, keyID, req.Model, lastProvider(execTrace),
			http.StatusInternalServerError, latency, nil,
			routeTrace(compatTrace, applyTrace, routerTrace, resolveTrace, execTrace), msg)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)

	usage := resp.Usage
	applyResponseMetrics(ctx, resp)
	a.writeRequestLog(ctx, keyID, req.Model, lastProvider(execTrace),
		http.StatusOK, latency, &usage,
		routeTrace(compatTrace, applyTrace, routerTrace, resolveTrace, execTrace), "")
}

// streamMessages relays an upstream stream as named Anthropic events,
// terminating with message_stop. Mid-stream upstream failures
// keep HTTP 200 (the SSE stream already started) and surface as
// `event: error` with a normalized error type.
func (a *api) streamMessages(w http.ResponseWriter, r *http.Request, keyID string, req ir.Request, chain []routing.ChainEntry, traces ...*routing.Trace) {
	// Declare the event-stream response up front, before any dispatch
	// (a pre-stream failure below still substitutes a real error).
	writeSSEHeaders(w)

	ew := anthropicErrorWriter()

	ctx := r.Context()

	start := time.Now()
	enc := anthropic.NewStreamEncoder(w)
	dispatch, stopDispatch := a.startStream(ctx, chain, req)
	defer stopDispatch()
	var answer strings.Builder
	counts := &streamBlocks{}
	out := runStream(streamPumpConfig{
		ctx:         ctx,
		enc:         enc,
		keepalive:   a.executor.KeepaliveInterval(),
		dispatch:    dispatch,
		commit:      streamCommit(w),
		clientModel: req.Model,
		ew:          ew,
		startedAt:   start,
		onEvent: func(ev ir.StreamEvent) {
			switch ev.Part.(type) {
			case ir.ThinkingPart:
				counts.thinking++
			case ir.TextPart:
				counts.text++
			}
			if ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaText {
				answer.WriteString(ev.Delta.Text)
			}
		},
	})
	execTrace := out.trace
	if out.startErr != nil && !out.committed {
		_, msg := a.writeRouteError(w, ew, out.startErr)
		a.writeRequestLog(ctx, keyID, req.Model, lastProvider(execTrace),
			ew.errorStatus(out.startErr), time.Since(start).Milliseconds(), nil,
			routeTrace(append(traces, execTrace)...), msg)
		return
	}
	// features.blocks: the answer's block sequence rides the row.
	if meta := metaFromCtx(ctx); meta != nil && counts.present() {
		meta.blocks = counts
	}
	// Capture the answer the client streamed (see capture.go).
	captureResponseText(ctx, req.Model, answer.String())
	// Mid-stream outcome correction (4a): dispatch success was reported
	// at ExecuteStream; a stream that failed mid-stream still counts as
	// a breaker failure.
	var errMsg string
	if out.startErr != nil {
		// Headers were already committed: the failure went out as the
		// stream's terminal error event.
		errMsg = redactUpstreamMessage(streamErrorFields(ew, out.startErr).Message)
	} else if out.streamErr != nil {
		// ErrorRedacted contract: credential shapes never persist raw.
		errMsg = redactUpstreamMessage(out.streamErr.Message)
		// The dispatch succeeded, so the row needs this event to read as a
		// mid-stream failure (never as an ordinary dispatch outcome).
		execTrace.StreamFailed(lastProvider(execTrace), errMsg)
	}
	// An abandoned request is still logged — it really happened — but it is
	// neither a success nor a failure for the provider, because nothing was
	// learned about it. Reporting the dispatch success again here would clear a
	// breaker the client's own departure had nothing to do with.
	status := http.StatusOK
	if gone, abandoned := abandonmentStatus(ctx); abandoned {
		status = gone
		if meta := metaFromCtx(ctx); meta != nil {
			meta.abandoned = true
		}
	} else if out.startErr == nil {
		// Mid-stream outcome correction (4a): dispatch success was reported at
		// ExecuteStream; a stream that failed mid-stream still counts as a
		// breaker failure.
		a.executor.ReportStreamOutcome(lastProvider(execTrace), out.streamErr)
	}
	latency := time.Since(start).Milliseconds()
	applyStreamMetrics(ctx, out, latency)
	a.writeRequestLog(ctx, keyID, req.Model, lastProvider(execTrace),
		status, latency, out.usage,
		routeTrace(append(traces, execTrace)...), errMsg)
}

// handleCountTokens serves POST /v1/messages/count_tokens. With an
// OpenAI-shaped upstream, native Anthropic counting is impossible, so the
// heuristic estimate (chars/4 over the decoded text) answers — marked
// `estimation: "heuristic"`, never presented as an exact count. The
// heuristic runs locally with no upstream dispatch, but the request is
// still observable: a log row with the estimate records it.
func (a *api) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	ew := anthropicErrorWriter()

	raw, ok := readBody(w, r, ew)
	if !ok {
		a.writeRequestLog(r.Context(), auth.ClientKeyIDFromContext(r.Context()), "", "",
			http.StatusRequestEntityTooLarge, 0, nil, nil, "request body exceeds the 32MB limit")
		return
	}

	req, err := anthropic.Codec{}.DecodeRequest(raw)
	if err != nil {
		status, msg := a.writeDecodeError(w, ew, err)
		a.writeRequestLog(r.Context(), auth.ClientKeyIDFromContext(r.Context()),
			"", "", status, 0, nil, nil, msg)
		return
	}

	// Observable request: the heuristic runs locally, but the
	// row still records it — annotated without in-flight registration
	// (no upstream dispatch to trace).
	r = a.beginRequest(r, protocolAnthropic, raw, req)

	estimate := req.EstimateTokens()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"input_tokens":` + strconv.Itoa(estimate) +
		`,"estimation":"heuristic"}`))

	a.writeRequestLog(r.Context(), auth.ClientKeyIDFromContext(r.Context()),
		req.Model, "", http.StatusOK, 0, nil, nil, "")
}

// The estimator itself lives in the IR package (ir.Request.EstimateTokens):
// the routing executor's capability-fallback
// context gate compares the same figure against a fallback model's declared
// window, and two copies of a heuristic drift apart silently.
