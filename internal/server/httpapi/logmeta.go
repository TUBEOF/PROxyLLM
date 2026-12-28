package httpapi

// logMeta is the per-request metadata writeRequestLog persists. It rides
// the request context (set once at each surface's decode site) so the ~20
// writeRequestLog call sites stay untouched — protocol, features, and the
// conversation key are known where the request body is, not where the log
// row is written.
//
// beginRequest recomputes routing.RequiredCapabilities although the run* handlers
// compute it again for ResolveChainFor: it is a pure, cheap function and
// duplicating the call keeps the run* signatures untouched — do NOT
// "deduplicate" this by threading meta through their params.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/tubeof/proxyllm/internal/auth"
	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/reqlog"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// Protocol surface identifiers stored in request_logs.protocol.
const (
	protocolAnthropic       = "anthropic"
	protocolOpenAI          = "openai"
	protocolOpenAIResponses = "openai-responses"
	protocolOllama          = "ollama"
)

// settingKeyCapturePayloads is the operator's switch for storing the
// conversation and the answer beside each log row (the storage package owns the
// key; the admin API reads the same constant).
const settingKeyCapturePayloads = storage.RequestPayloadLoggingKey

type logMeta struct {
	Protocol string // one of the protocol* constants
	Features provider.Capabilities
	ConvKey  string // deterministic conversation derivation input
	RunID    string // "" until beginRequest registered an in-flight entry

	// Payload capture (Logs page): the conversation the request
	// carried and the answer it produced, held as IR values until the log row
	// is written. Holding the values — rather than encoded text — is the point:
	// encoding and redaction are real work, and they belong off the request path
	// (see capturePayload), where no client is waiting on them.
	//
	// Pointers to the setter's own copies, never to a caller's local: the
	// capture runs on its own goroutine, after the handler has returned.
	//
	// Either may be nil (capture off, or nothing to capture).
	capturedReq  *ir.Request
	capturedResp *ir.Response

	// finish deregisters the in-flight entry (nil without a Stream wired).
	// It lives here so writeRequestLog — every terminal path's single
	// choke point — owns the exactly-once handoff.
	finish func(row reqlog.LogRow)

	// blocks is the streamed answer's block counter (features.blocks): the
	// thinking/text counts the relay saw. nil without blocks streamed.
	blocks *streamBlocks

	// Request-tracking metrics captured from the answer (schema v11). nil
	// means "not recorded" for that row, distinct from a recorded zero.
	ttftMS       *int64
	generationMS *int64
	stopReason   *string
	toolCalls    *int64

	// abandoned marks a request whose client left or whose own budget ran
	// out; its terminal error class is client_abort regardless of an earlier
	// failed attempt in the trace.
	abandoned bool
}

type logMetaCtxKey struct{}

// marshalFeatures renders the derived capability set as the request_logs
// features JSON (booleans the WebUI drawer renders as badges), plus — when
// the answer streamed content blocks — the blocks counter (thinking/text;
// features.blocks).
func marshalFeatures(c provider.Capabilities, blocks *streamBlocks) json.RawMessage {
	feat := map[string]any{
		"streaming":  c.Streaming,
		"tools":      c.Tools,
		"thinking":   c.Thinking,
		"web_search": c.WebSearch,
		"web_fetch":  c.WebFetch,
		"vision":     c.Vision,
	}
	if blocks != nil && blocks.present() {
		feat["blocks"] = map[string]int{
			"thinking": blocks.thinking,
			"text":     blocks.text,
		}
	}
	raw, err := json.Marshal(feat)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return raw
}

func metaFromCtx(ctx context.Context) *logMeta {
	meta, _ := ctx.Value(logMetaCtxKey{}).(*logMeta)
	return meta
}

// beginRequest annotates the request with its log meta (protocol +
// content-derived features + conversation key) and registers the in-flight
// entry when a Stream is wired (nil keeps every existing test green). The
// returned request carries the updated context — handlers use it in place
// of r from this point on. raw is the undecoded wire body (the
// conversation hints metadata/previous_response_id ride it — the surface
// codecs have no IR field for them).
func (a *api) beginRequest(r *http.Request, protocol string, raw []byte, req ir.Request) *http.Request {
	meta := &logMeta{
		Protocol: protocol,
		Features: routing.RequiredCapabilities(req),
		ConvKey:  a.conversationKey(r, protocol, raw, req),
	}
	if a.stream != nil {
		in := reqlog.Inflight{
			ClientKeyID: auth.ClientKeyIDFromContext(r.Context()),
			Model:       req.Model,
			Protocol:    protocol,
		}
		var runID string
		meta.finish, runID = a.stream.Start(in)
		meta.RunID = runID
	}
	// The client key identity is known here and nowhere else as cheaply, and
	// the routing layer needs it for one thing: keeping cached image
	// descriptions inside the client they came from. Every surface decodes
	// through here, so this is where it enters the context.
	ctx := routing.WithClientKeyID(r.Context(), auth.ClientKeyIDFromContext(r.Context()))
	// Allow-listed surface headers (anthropic-version/beta, openai-beta,
	// x-stainless-*) ride the context to the provider HeaderHooks.
	ctx = provider.WithForwardedHeaders(ctx, r.Header)
	r = r.WithContext(context.WithValue(ctx, logMetaCtxKey{}, meta))
	// The conversation is known here and nowhere else as cheaply. Only the
	// reference is taken; encoding it is deferred to the payload write.
	a.captureRequest(r.Context(), req)
	return r
}

// finishInflight hands the terminal row to the in-flight tracker (never
// fails, never double-fires — Stream.finish is idempotent; nil-safe for
// requests without wired Stream or pre-registration rows).
func (a *api) finishInflight(meta *logMeta, row reqlog.LogRow) {
	if meta == nil || meta.finish == nil {
		return
	}
	meta.finish(row)
}

// applyResponseMetrics records the non-streaming answer's stop reason and
// client tool-call count on the request's log meta.
func applyResponseMetrics(ctx context.Context, resp ir.Response) {
	meta := metaFromCtx(ctx)
	if meta == nil {
		return
	}
	if resp.StopReason != "" {
		s := string(resp.StopReason)
		meta.stopReason = &s
	}
	n := countClientToolCalls(resp.Content)
	meta.toolCalls = &n
}

func countClientToolCalls(parts []ir.Part) int64 {
	var n int64
	for _, p := range parts {
		if _, ok := p.(ir.ToolCallPart); ok {
			n++
		}
	}
	return n
}

// applyStreamMetrics records what the relay observed on a committed stream:
// tool-call count, stop reason, and TTFT + generation duration (latency minus
// TTFT when a first content event was seen). A pre-stream failure records
// nothing.
func applyStreamMetrics(ctx context.Context, out streamOutcome, latencyMS int64) {
	meta := metaFromCtx(ctx)
	if meta == nil || !out.metricsRecorded {
		return
	}
	n := out.toolCalls
	meta.toolCalls = &n
	if out.stopReason != "" {
		s := string(out.stopReason)
		meta.stopReason = &s
	}
	if out.ttftSet {
		t := out.ttftMS
		if t < 0 {
			t = 0
		}
		g := latencyMS - t
		if g < 0 {
			g = 0
		}
		meta.ttftMS = &t
		meta.generationMS = &g
	}
}

// parseTraceEvents decodes route_trace once, returning the resolved served
// wire model (the last model_resolved.To) and the event slice so callers can
// derive both trace facts without unmarshalling the JSON twice.
func parseTraceEvents(trace json.RawMessage) (*string, []routing.Event) {
	if len(trace) == 0 {
		return nil, nil
	}
	var t chainTrace
	if err := json.Unmarshal(trace, &t); err != nil {
		return nil, nil
	}
	events := make([]routing.Event, 0, len(t.Events))
	var served string
	for _, raw := range t.Events {
		var ev routing.Event
		if json.Unmarshal(raw, &ev) != nil {
			continue
		}
		events = append(events, ev)
		if ev.Type == routing.EventModelResolved && ev.To != "" {
			served = ev.To
		}
	}
	if served == "" {
		return nil, events
	}
	return &served, events
}

// terminalErrorClass derives the request-level error class with terminal
// outcome precedence: abandonment (client left or own deadline) wins as
// client_abort; a mid-stream failure wins as stream_error; only a terminal
// final failed event may contribute its routing class; otherwise the HTTP
// status is the fallback. A successful request with no error text has nil.
func terminalErrorClass(status int, errMsg string, events []routing.Event) *string {
	if status < 400 && errMsg == "" {
		return nil
	}
	if status == statusClientClosedRequest ||
		(status == http.StatusGatewayTimeout && (errMsg == "" || strings.Contains(errMsg, "time allowed for it"))) {
		s := "client_abort"
		return &s
	}
	for _, ev := range events {
		if ev.Type == routing.EventFailed && ev.FailurePosition == routing.MidStream {
			s := "stream_error"
			return &s
		}
	}
	if status < 400 && errMsg != "" {
		s := "stream_error"
		return &s
	}
	if n := len(events); n > 0 {
		last := events[n-1]
		if last.Type == routing.EventFailed && last.Class != "" {
			s := string(last.Class)
			return &s
		}
	}
	var class string
	switch {
	case status == http.StatusTooManyRequests:
		class = "rate_limit"
	case status == http.StatusRequestTimeout || status >= 500:
		class = "server_error"
	case status >= 400 && status < 500:
		class = "client_error"
	case errMsg != "":
		class = "stream_error"
	default:
		class = "server_error"
	}
	return &class
}
