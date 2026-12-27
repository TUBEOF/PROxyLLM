// Package streamsim is a test-only, deterministic, time-aware upstream
// simulator for the four streaming wire surfaces PROxyLLM consumes: Anthropic
// Messages SSE, OpenAI Chat Completions SSE, OpenAI Responses SSE and native
// Ollama /api/chat NDJSON. It serves real HTTP, flushes every wire frame as it
// is emitted, paces deltas and keepalives from its Config, injects HTTP and
// mid-stream faults, and records each request with per-event timestamps and
// exact wire bytes. It is never linked into the product binary.
//
// Sources and versions (read 2026-12-27 unless a fixture date is noted; the
// documentation pages are living references, the pinned SDK and schema
// versions come from go.mod and internal/e2e/testdata/schemas):
//   - Anthropic Messages streaming (event flow, ping, error event, deltas):
//     https://platform.claude.com/docs/en/build-with-claude/streaming
//     (docs.anthropic.com/en/api/messages-streaming redirects there);
//     event types cross-checked against anthropic-sdk-go v1.84.0 (go.mod).
//   - Anthropic HTTP error statuses, Retry-After and error body shape:
//     https://platform.claude.com/docs/en/api/errors
//   - OpenAI Chat Completions streaming chunks, usage chunk and [DONE]:
//     https://developers.openai.com/api/reference/resources/chat/subresources/completions/streaming-events
//     and https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
//   - OpenAI Responses streaming events (created, deltas, completed,
//     incomplete, error, failed) and response/output item fields:
//     https://developers.openai.com/api/reference/resources/responses/streaming-events
//     and openai-openapi 2.3.0 (commit 73e5f9e, accessed 2026-11-03) schema
//     extract internal/e2e/testdata/schemas/openai_responses_stream.json;
//     pinned client openai-go v3.111.0 (go.mod).
//   - OpenAI rate-limit headers (Retry-After) and error body:
//     https://developers.openai.com/api/docs/guides/rate-limits and
//     testdata/golden/openai/error.json (accessed 2026-09-10)
//   - Ollama /api/chat NDJSON chunks, done line and mid-stream error line:
//     https://docs.ollama.com/api/chat and https://docs.ollama.com/api/errors
//   - SSE comment lines (`: text`) are ignored by event-stream parsers:
//     https://html.spec.whatwg.org/multipage/server-sent-events.html
//
// Golden fixtures consulted (provenance in their .meta.json sidecars):
// anthropic/stream-events.sse, anthropic/stream-error.sse,
// openai/chat-stream.sse, openai/chat-stream-reasoning.sse,
// openai/chat-stream-tool-oneshot.sse, openai/responses-stream.sse and
// ollama/chat-stream.ndjson. The older openai/responses-stream.sse fixture
// omits output_text logprobs, which the pinned schema extract requires; the
// simulator emits the schema-required logprobs field.
//
// Unknown facts stay explicit: Ollama's API reference does not enumerate
// done_reason values; `stop` is the value shown in the docs example and the
// golden fixture, while `length` and `tool_calls` follow the repository
// codec mapping and are unverified against a live Ollama upstream (the
// fixture README marks the strings as live-smoke residual risk). Ollama has
// no documented keepalive event, so its keepalive is the fixture's valid
// empty-content assistant chunk rather than an invented event type. OpenAI's
// Chat Completions streaming reference documents no in-band error frame, so
// midstream_error on that surface aborts the connection mid-stream (the
// documented interrupted-stream failure: no final usage chunk and no [DONE]).
// OpenAI documents Retry-After on 429 and 503 overload; 529 is Anthropic's
// documented overload status, and the simulator serves it on the OpenAI and
// Ollama surfaces as a synthetic fault (unverified for those surfaces).
//
// Long-TTFT scenarios: long_ttft and long_ttft_keepalive flush the opening
// event immediately and delay the first content token by TTFT (keepalives
// arrive in between); silent_ttft withholds headers and the opening frame
// until TTFT, modelling an upstream that sends zero bytes until first token.
package streamsim

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Scenario names accepted as an exact model string or the last segment of
// a `<prefix>/<scenario>` model string.
const (
	ScenarioShort              = "short"
	ScenarioLongTTFT           = "long_ttft"
	ScenarioLongTTFTKeepalive  = "long_ttft_keepalive"
	ScenarioSilentTTFT         = "silent_ttft"
	ScenarioSlowText           = "slow_text"
	ScenarioSlowThinking       = "slow_thinking"
	ScenarioLongOutput         = "long_output"
	ScenarioToolCall           = "tool_call"
	ScenarioMaxTokens          = "max_tokens"
	ScenarioRateLimit          = "rate_limit_429"
	ScenarioOverloaded         = "overloaded_529"
	ScenarioMidstreamError     = "midstream_error"
	ScenarioTruncated          = "truncated"
	ScenarioMalformed          = "malformed"
	ScenarioFragmented         = "fragmented"
	defaultMaxRequests         = 256
	defaultMaxEventsPerRequest = 4096
	defaultRetryAfter          = time.Second
	defaultLongTokens          = 1200
	minLongTokens              = 1000
	maxBodyBytes               = 8 << 20
)

var scenarioSet = map[string]bool{
	ScenarioShort:             true,
	ScenarioLongTTFT:          true,
	ScenarioLongTTFTKeepalive: true,
	ScenarioSilentTTFT:        true,
	ScenarioSlowText:          true,
	ScenarioSlowThinking:      true,
	ScenarioLongOutput:        true,
	ScenarioToolCall:          true,
	ScenarioMaxTokens:         true,
	ScenarioRateLimit:         true,
	ScenarioOverloaded:        true,
	ScenarioMidstreamError:    true,
	ScenarioTruncated:         true,
	ScenarioMalformed:         true,
	ScenarioFragmented:        true,
}

// Config controls timing, faults and recording bounds. Zero timing values
// mean no delay; New normalises only bounds and the Retry-After floor so
// tests can construct small deterministic configurations directly.
type Config struct {
	// TTFT is the long-TTFT delay: from the opening event to the first
	// content token in long_ttft/long_ttft_keepalive, and from request start
	// to headers and opening frame in silent_ttft.
	TTFT time.Duration
	// InterToken is the gap between consecutive token deltas in the slow
	// and long-output scenarios.
	InterToken time.Duration
	// KeepaliveInterval is the cadence of keepalives during the
	// long_ttft_keepalive wait.
	KeepaliveInterval time.Duration
	// FragmentDelay is the delay between the partial writes of one frame in
	// the fragmented scenario.
	FragmentDelay time.Duration
	// RetryAfter is emitted, rounded up to whole seconds, on 429/529.
	RetryAfter time.Duration
	// LongTokens is the token count for long_output (at least 1000).
	LongTokens int
	// MaxRequests bounds the recorded request ring; oldest records drop.
	MaxRequests int
	// MaxEventsPerRequest bounds recorded events per request; extra events
	// are still served on the wire but not recorded.
	MaxEventsPerRequest int
}

// DefaultConfig returns realistic local-instance defaults, including a
// long TTFT above 30 seconds.
func DefaultConfig() Config {
	return Config{
		TTFT:                35 * time.Second,
		InterToken:          2 * time.Millisecond,
		KeepaliveInterval:   5 * time.Second,
		FragmentDelay:       2 * time.Millisecond,
		RetryAfter:          2 * time.Second,
		LongTokens:          defaultLongTokens,
		MaxRequests:         defaultMaxRequests,
		MaxEventsPerRequest: defaultMaxEventsPerRequest,
	}
}

// Event is one logical wire event emitted by the simulator: a complete SSE
// frame, one NDJSON line, an HTTP error body, or a truncation marker.
type Event struct {
	Kind      string        `json:"kind"`
	At        time.Duration `json:"at_ns"`
	Wire      string        `json:"wire"`
	Fragments int           `json:"fragments,omitempty"`
}

// Record is the inspection view of one simulated request.
type Record struct {
	Path           string            `json:"path"`
	Model          string            `json:"model"`
	Scenario       string            `json:"scenario"`
	Headers        map[string]string `json:"headers"`
	StartedAt      time.Time         `json:"started_at"`
	Events         []Event           `json:"events"`
	DisconnectedAt *time.Time        `json:"disconnected_at,omitempty"`
	FinalStatus    int               `json:"final_status"`
}

// HeaderAllowlist names the request headers recorded per request. Credential
// headers (Authorization, x-api-key and friends) are deliberately absent.
var HeaderAllowlist = []string{
	"content-type",
	"accept",
	"anthropic-version",
	"anthropic-beta",
	"user-agent",
}

// Server is the streamsim HTTP handler.
type Server struct {
	cfg Config

	mu      sync.Mutex
	records []*Record
}

// New returns a Server using the given configuration.
func New(cfg Config) *Server {
	if cfg.RetryAfter <= 0 {
		cfg.RetryAfter = defaultRetryAfter
	}
	if cfg.LongTokens < minLongTokens {
		cfg.LongTokens = defaultLongTokens
	}
	if cfg.MaxRequests <= 0 {
		cfg.MaxRequests = defaultMaxRequests
	}
	if cfg.MaxEventsPerRequest <= 0 {
		cfg.MaxEventsPerRequest = defaultMaxEventsPerRequest
	}
	return &Server{cfg: cfg}
}

// ServeHTTP routes the simulated upstream endpoints and the inspection API.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/messages":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.serveStream(w, r, surfaceAnthropic)
	case "/v1/chat/completions":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.serveStream(w, r, surfaceOpenAIChat)
	case "/v1/responses":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.serveStream(w, r, surfaceOpenAIResponses)
	case "/api/chat":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.serveStream(w, r, surfaceOllama)
	case "/__sim/requests":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.serveRequests(w)
	case "/__sim/reset":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.mu.Lock()
		s.records = nil
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case "/healthz":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) serveRequests(w http.ResponseWriter) {
	records := s.snapshot()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(records)
}

func (s *Server) snapshot() []Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Record, 0, len(s.records))
	for _, rec := range s.records {
		cp := *rec
		cp.Events = append([]Event(nil), rec.Events...)
		if cp.Events == nil {
			cp.Events = []Event{}
		}
		cp.Headers = make(map[string]string, len(rec.Headers))
		for k, v := range rec.Headers {
			cp.Headers[k] = v
		}
		if rec.DisconnectedAt != nil {
			t := *rec.DisconnectedAt
			cp.DisconnectedAt = &t
		}
		out = append(out, cp)
	}
	return out
}

type simRequest struct {
	Model         string `json:"model"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

func (s *Server) serveStream(w http.ResponseWriter, r *http.Request, surface surface) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		s.writeErrorResponse(w, surface, http.StatusBadRequest, "")
		return
	}
	var req simRequest
	if err := json.Unmarshal(body, &req); err != nil {
		s.writeErrorResponse(w, surface, http.StatusBadRequest, "")
		return
	}
	scenario := resolveScenario(req.Model)
	if scenario == ScenarioRateLimit || scenario == ScenarioOverloaded {
		status := http.StatusTooManyRequests
		if scenario == ScenarioOverloaded {
			status = 529
		}
		rec := s.beginRequest(r, req.Model, scenario)
		s.setStatus(rec, status)
		s.writeErrorResponse(w, surface, status, retryAfterHeader(s.cfg.RetryAfter))
		s.appendEvent(rec, Event{
			Kind: "http_error",
			At:   time.Since(rec.StartedAt),
			Wire: errorBody(surface, status),
		})
		return
	}

	includeUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
	rec := s.beginRequest(r, req.Model, scenario)
	sess := &session{
		srv:          s,
		w:            w,
		r:            r,
		rec:          rec,
		start:        rec.StartedAt,
		surface:      surface,
		model:        req.Model,
		includeUsage: includeUsage,
		fragment:     scenario == ScenarioFragmented,
	}
	if f, ok := w.(http.Flusher); ok {
		sess.flusher = f
	}
	if scenario != ScenarioSilentTTFT {
		sess.writeStreamHeaders()
	}

	if err := sess.run(scenario); err != nil {
		switch {
		case errors.Is(err, errTruncate):
			sess.recordOnly("truncated")
			panic(http.ErrAbortHandler)
		case errors.Is(err, errDisconnected):
			// Disconnect time was recorded where the cancellation or write
			// failure was observed.
		default:
			sess.recordOnly("internal_error")
		}
	}
}

func resolveScenario(model string) string {
	if scenarioSet[model] {
		return model
	}
	if i := strings.LastIndexByte(model, '/'); i >= 0 {
		if candidate := model[i+1:]; scenarioSet[candidate] {
			return candidate
		}
	}
	return ScenarioShort
}

func (s *Server) beginRequest(r *http.Request, model, scenario string) *Record {
	headers := make(map[string]string, len(HeaderAllowlist))
	for _, name := range HeaderAllowlist {
		if v := r.Header.Get(name); v != "" {
			headers[name] = v
		}
	}
	rec := &Record{
		Path:      r.URL.Path,
		Model:     model,
		Scenario:  scenario,
		Headers:   headers,
		StartedAt: time.Now(),
		Events:    []Event{},
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, rec)
	if len(s.records) > s.cfg.MaxRequests {
		s.records = append([]*Record(nil), s.records[len(s.records)-s.cfg.MaxRequests:]...)
	}
	return rec
}

func (s *Server) setStatus(rec *Record, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec.FinalStatus = status
}

func (s *Server) appendEvent(rec *Record, ev Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(rec.Events) >= s.cfg.MaxEventsPerRequest {
		return
	}
	rec.Events = append(rec.Events, ev)
}

func (s *Server) markDisconnected(rec *Record, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec.DisconnectedAt == nil {
		rec.DisconnectedAt = &at
	}
}

// writeErrorResponse writes a surface-shaped JSON error response before any
// stream bytes and sets Retry-After when retryAfter is non-empty.
func (s *Server) writeErrorResponse(w http.ResponseWriter, surface surface, status int, retryAfter string) {
	body := errorBody(surface, status)
	if status == http.StatusBadRequest {
		body = badRequestBody(surface, "invalid request body")
	}
	w.Header().Set("Content-Type", "application/json")
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func errorBody(surface surface, status int) string {
	switch surface {
	case surfaceAnthropic:
		typ := "overloaded_error"
		msg := "Overloaded"
		if status == http.StatusTooManyRequests {
			typ = "rate_limit_error"
			msg = "Rate limit exceeded"
		}
		return jsonString(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    typ,
				"message": msg,
			},
			"request_id": "req_sim",
		})
	case surfaceOllama:
		if status == http.StatusTooManyRequests {
			return jsonString(map[string]any{"error": "rate limit exceeded"})
		}
		return jsonString(map[string]any{"error": "Overloaded"})
	default:
		if status == http.StatusTooManyRequests {
			return jsonString(map[string]any{
				"error": map[string]any{
					"message": "Rate limit reached for requests. Please try again later.",
					"type":    "rate_limit_exceeded",
					"code":    "rate_limit_exceeded",
					"param":   nil,
				},
			})
		}
		return jsonString(map[string]any{
			"error": map[string]any{
				"message": "Overloaded",
				"type":    "server_error",
				"code":    "server_error",
				"param":   nil,
			},
		})
	}
}

func badRequestBody(surface surface, message string) string {
	switch surface {
	case surfaceAnthropic:
		return jsonString(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "invalid_request_error",
				"message": message,
			},
			"request_id": "req_sim",
		})
	case surfaceOllama:
		return jsonString(map[string]any{"error": message})
	default:
		return jsonString(map[string]any{
			"error": map[string]any{
				"message": message,
				"type":    "invalid_request_error",
				"code":    "invalid_request_error",
				"param":   nil,
			},
		})
	}
}

func retryAfterHeader(d time.Duration) string {
	secs := int(math.Ceil(d.Seconds()))
	if secs < 0 {
		secs = 0
	}
	return strconv.Itoa(secs)
}

func jsonString(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		// All sim payloads are plain JSON values; a marshal failure is a
		// programming error, not a request-dependent condition.
		panic(fmt.Sprintf("streamsim: marshal payload: %v", err))
	}
	return string(raw)
}

var (
	errDisconnected = errors.New("streamsim: client disconnected")
	errTruncate     = errors.New("streamsim: truncate stream")
)

type session struct {
	srv            *Server
	w              http.ResponseWriter
	r              *http.Request
	rec            *Record
	start          time.Time
	surface        surface
	model          string
	includeUsage   bool
	fragment       bool
	flusher        http.Flusher
	headersWritten bool
}

func (sess *session) writeStreamHeaders() {
	if sess.headersWritten {
		return
	}
	sess.headersWritten = true
	h := sess.w.Header()
	if sess.surface == surfaceOllama {
		h.Set("Content-Type", "application/x-ndjson")
	} else {
		h.Set("Content-Type", "text/event-stream")
	}
	h.Set("Cache-Control", "no-cache")
	sess.w.WriteHeader(http.StatusOK)
	if sess.flusher != nil {
		sess.flusher.Flush()
	}
	sess.srv.setStatus(sess.rec, http.StatusOK)
}

func (sess *session) sleep(d time.Duration) error {
	ctx := sess.r.Context()
	if d <= 0 {
		if ctx.Err() != nil {
			sess.disconnect()
			return errDisconnected
		}
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		if ctx.Err() != nil {
			sess.disconnect()
			return errDisconnected
		}
		return nil
	case <-ctx.Done():
		sess.disconnect()
		return errDisconnected
	}
}

func (sess *session) disconnect() {
	sess.srv.markDisconnected(sess.rec, time.Now())
}

func (sess *session) writeFrame(kind, frame string) error {
	if sess.r.Context().Err() != nil {
		sess.disconnect()
		return errDisconnected
	}
	at := time.Since(sess.start)
	parts := []string{frame}
	if sess.fragment {
		parts = splitFragments(frame)
	}
	for i, part := range parts {
		if _, err := io.WriteString(sess.w, part); err != nil {
			sess.disconnect()
			return errDisconnected
		}
		if sess.flusher != nil {
			sess.flusher.Flush()
		}
		if i < len(parts)-1 && sess.srv.cfg.FragmentDelay > 0 {
			if err := sess.sleep(sess.srv.cfg.FragmentDelay); err != nil {
				return err
			}
		}
	}
	sess.srv.appendEvent(sess.rec, Event{Kind: kind, At: at, Wire: frame, Fragments: len(parts)})
	return nil
}

func (sess *session) recordOnly(kind string) {
	sess.srv.appendEvent(sess.rec, Event{Kind: kind, At: time.Since(sess.start)})
}

func splitFragments(frame string) []string {
	if len(frame) < 3 {
		return []string{frame}
	}
	const n = 3
	step := len(frame) / n
	parts := make([]string, 0, n)
	for i := 0; i < n-1; i++ {
		parts = append(parts, frame[i*step:(i+1)*step])
	}
	parts = append(parts, frame[(n-1)*step:])
	return parts
}

func (sess *session) run(scenario string) error {
	ops := newWireOps(sess)
	switch scenario {
	case ScenarioLongTTFT:
		if err := ops.open(); err != nil {
			return err
		}
		if err := sess.sleep(sess.srv.cfg.TTFT); err != nil {
			return err
		}
		return sess.shortAnswerBody(ops)
	case ScenarioLongTTFTKeepalive:
		if err := ops.open(); err != nil {
			return err
		}
		if err := sess.waitWithKeepalive(sess.srv.cfg.TTFT, ops); err != nil {
			return err
		}
		return sess.shortAnswerBody(ops)
	case ScenarioSilentTTFT:
		if err := sess.sleep(sess.srv.cfg.TTFT); err != nil {
			return err
		}
		sess.writeStreamHeaders()
		return sess.shortAnswer(ops)
	case ScenarioSlowText:
		if err := ops.open(); err != nil {
			return err
		}
		if err := ops.textStart(); err != nil {
			return err
		}
		if err := sess.emitPaced(slowTextTokens, ops.textDelta); err != nil {
			return err
		}
		if err := ops.textStop(); err != nil {
			return err
		}
		return ops.finish(stopEnd)
	case ScenarioSlowThinking:
		if err := ops.open(); err != nil {
			return err
		}
		if err := ops.thinkingStart(); err != nil {
			return err
		}
		if err := sess.emitPaced(slowThinkingTokens, ops.thinkingDelta); err != nil {
			return err
		}
		if err := ops.thinkingSignature(); err != nil {
			return err
		}
		if err := ops.thinkingStop(); err != nil {
			return err
		}
		return ops.finish(stopEnd)
	case ScenarioLongOutput:
		if err := ops.open(); err != nil {
			return err
		}
		if err := ops.textStart(); err != nil {
			return err
		}
		tokens := longOutputTokens(sess.srv.cfg.LongTokens)
		if err := sess.emitPaced(tokens, ops.textDelta); err != nil {
			return err
		}
		if err := ops.textStop(); err != nil {
			return err
		}
		return ops.finish(stopEnd)
	case ScenarioToolCall:
		if err := ops.open(); err != nil {
			return err
		}
		if err := ops.toolStart(); err != nil {
			return err
		}
		for _, frag := range toolArgumentFragments {
			if err := ops.toolDelta(frag); err != nil {
				return err
			}
		}
		if err := ops.toolStop(); err != nil {
			return err
		}
		return ops.finish(stopToolCalls)
	case ScenarioMaxTokens:
		if err := ops.open(); err != nil {
			return err
		}
		if err := ops.textStart(); err != nil {
			return err
		}
		for _, tok := range maxTokensTokens {
			if err := ops.textDelta(tok); err != nil {
				return err
			}
		}
		if err := ops.textStop(); err != nil {
			return err
		}
		return ops.finish(stopLength)
	case ScenarioMidstreamError:
		if err := ops.open(); err != nil {
			return err
		}
		if err := ops.textStart(); err != nil {
			return err
		}
		if err := ops.textDelta("Partial"); err != nil {
			return err
		}
		return ops.streamError("simulated mid-stream error")
	case ScenarioTruncated:
		if err := ops.open(); err != nil {
			return err
		}
		if err := ops.textStart(); err != nil {
			return err
		}
		if err := ops.textDelta("Partial"); err != nil {
			return err
		}
		return errTruncate
	case ScenarioMalformed:
		if err := ops.open(); err != nil {
			return err
		}
		if err := ops.textStart(); err != nil {
			return err
		}
		if err := ops.textDelta("Partial"); err != nil {
			return err
		}
		return ops.malformed()
	case ScenarioFragmented:
		return sess.shortAnswer(ops)
	default:
		return sess.shortAnswer(ops)
	}
}

func (sess *session) shortAnswer(ops wireOps) error {
	if err := ops.open(); err != nil {
		return err
	}
	return sess.shortAnswerBody(ops)
}

// shortAnswerBody emits the text block and terminal events of the short
// answer on an already-opened stream.
func (sess *session) shortAnswerBody(ops wireOps) error {
	if err := ops.textStart(); err != nil {
		return err
	}
	for _, tok := range shortTokens {
		if err := ops.textDelta(tok); err != nil {
			return err
		}
	}
	if err := ops.textStop(); err != nil {
		return err
	}
	return ops.finish(stopEnd)
}

func (sess *session) emitPaced(tokens []string, emit func(string) error) error {
	for i, tok := range tokens {
		if i > 0 {
			if err := sess.sleep(sess.srv.cfg.InterToken); err != nil {
				return err
			}
		}
		if err := emit(tok); err != nil {
			return err
		}
	}
	return nil
}

func (sess *session) waitWithKeepalive(total time.Duration, ops wireOps) error {
	interval := sess.srv.cfg.KeepaliveInterval
	if interval <= 0 {
		return sess.sleep(total)
	}
	remaining := total
	for remaining > 0 {
		step := interval
		if step > remaining {
			step = remaining
		}
		if err := sess.sleep(step); err != nil {
			return err
		}
		remaining -= step
		if remaining > 0 {
			if err := ops.keepalive(); err != nil {
				return err
			}
		}
	}
	return nil
}

const (
	stopEnd       = "stop"
	stopToolCalls = "tool_calls"
	stopLength    = "length"
)

var (
	shortTokens    = []string{"Hello", " world"}
	slowTextTokens = []string{
		"Slow", " text", " stream", " tokens",
	}
	slowThinkingTokens = []string{
		"Let", " me", " think", " carefully",
	}
	maxTokensTokens       = []string{"Truncated", " answer"}
	toolArgumentFragments = []string{
		`{"location":`,
		`"San Francisco"}`,
	}
)

func longOutputTokens(n int) []string {
	if n < minLongTokens {
		n = minLongTokens
	}
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf(" tok%d", i+1)
	}
	return out
}
