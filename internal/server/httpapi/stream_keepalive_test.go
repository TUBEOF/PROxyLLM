package httpapi

// Stream liveness: a silent upstream (a long first-token wait, a request the
// upstream answers with no headers at all) must not leave the client in
// silence. Headers commit at the first keepalive or frame, keepalives follow
// the configured cadence in each surface's own wire form, upstream pings and
// comments still relay in order, and no keepalive follows the terminal event.
//
// Sources (checked 2026-12-27; living documentation, no dated edition):
//   - Anthropic streaming events, including `ping` anywhere in the stream:
//     https://platform.claude.com/docs/en/build-with-claude/streaming
//   - Claude Code gateway compatibility (relayed pings are the bytes that
//     reset the idle watchdog): https://code.claude.com/docs/en/llm-gateway-protocol
//   - Claude Code streaming idle watchdogs (byte-level, event-level, body
//     idle): https://code.claude.com/docs/en/network-config
//   - SSE comments (`: text`) are ignored by event-stream parsers:
//     https://html.spec.whatwg.org/multipage/server-sent-events.html

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/provider"
	provideranthropic "github.com/tubeof/proxyllm/internal/provider/anthropic"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
	"github.com/tubeof/proxyllm/internal/testutil/streamsim"
)

type timedChunk struct {
	at time.Duration
	s  string
}

func (e *env) openTimed(t *testing.T, ctx context.Context, path, body string) (*http.Response, time.Time) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.key)
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	return resp, start
}

// readTimedBody reads the response body to EOF, recording each read's time
// offset from the request start.
func readTimedBody(t *testing.T, resp *http.Response, start time.Time) ([]timedChunk, string) {
	t.Helper()
	buf := make([]byte, 4096)
	var chunks []timedChunk
	var body strings.Builder
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			s := string(buf[:n])
			chunks = append(chunks, timedChunk{at: time.Since(start), s: s})
			body.WriteString(s)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read stream body: %v", err)
		}
	}
	return chunks, body.String()
}

// patternTimes reports when pattern first appears in the concatenated chunks,
// tolerating a pattern split across two reads.
func patternTimes(chunks []timedChunk, pattern string) []time.Duration {
	var out []time.Duration
	var acc strings.Builder
	searched := 0
	for _, c := range chunks {
		acc.WriteString(c.s)
		text := acc.String()
		for {
			i := strings.Index(text[searched:], pattern)
			if i < 0 {
				break
			}
			out = append(out, c.at)
			searched += i + len(pattern)
		}
		if keep := len(text) - (len(pattern) - 1); searched > keep && keep >= 0 {
			searched = keep
		}
	}
	return out
}

// newSimEnv builds an env routed to a live streamsim upstream for one scenario
// model, and returns the env with the simulator's base URL.
func newSimEnv(t *testing.T, cfg streamsim.Config, scenario string, keepalive time.Duration) (*env, string) {
	t.Helper()
	sim := streamsim.New(cfg)
	srv := httptest.NewServer(sim)
	t.Cleanup(srv.Close)
	e := newEnvFull(t, nil, keepalive, []provider.Provider{
		provideranthropic.New("sim-anthropic", srv.URL, "sim-key", provider.Capabilities{
			Streaming: true, Tools: true, Thinking: true,
		}),
	}, routing.Rule{
		MatchModel: scenario,
		Chain:      []string{"sim-anthropic"},
		Priority:   100,
		Enabled:    true,
	})
	return e, srv.URL
}

func simRequests(t *testing.T, simURL string) []streamsim.Record {
	t.Helper()
	resp, err := http.Get(simURL + "/__sim/requests")
	if err != nil {
		t.Fatalf("sim requests: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out []streamsim.Record
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode sim requests: %v", err)
	}
	return out
}

const anthropicStreamBody = `{"model":%q,"max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`

// An upstream that flushes its opening event and then sleeps must not leave
// the Anthropic stream silent: pings reach the client at the configured
// cadence between message_start and the content.
func TestStreamKeepalive_SilentUpstreamAfterOpeningEvent(t *testing.T) {
	const interval = 20 * time.Millisecond
	e, _ := newSimEnv(t, streamsim.Config{TTFT: 200 * time.Millisecond}, "long_ttft", interval)
	resp, start := e.openTimed(t, context.Background(), "/v1/messages",
		fmt.Sprintf(anthropicStreamBody, "long_ttft"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	defer func() { _ = resp.Body.Close() }()
	chunks, raw := readTimedBody(t, resp, start)

	startIdx := strings.Index(raw, "event: message_start")
	contentIdx := strings.Index(raw, "event: content_block_start")
	if startIdx < 0 || contentIdx < 0 || contentIdx <= startIdx {
		t.Fatalf("expected message_start before content_block_start: %s", raw)
	}
	if n := strings.Count(raw[startIdx:contentIdx], "event: ping"); n < 3 {
		t.Fatalf("pings between message_start and content_block_start = %d, want >= 3 at %v cadence (body %s)",
			n, interval, raw)
	}
	pingTimes := patternTimes(chunks, "event: ping")
	if len(pingTimes) < 3 {
		t.Fatalf("recorded ping times = %d, want >= 3", len(pingTimes))
	}
	for i := 1; i < len(pingTimes); i++ {
		gap := pingTimes[i] - pingTimes[i-1]
		if gap < interval/4 || gap > 15*interval {
			t.Errorf("ping gap %v outside cadence bounds around %v", gap, interval)
		}
	}
	// The stream still finishes with the complete terminal sequence.
	if !strings.HasSuffix(raw, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n") {
		t.Errorf("stream does not end with message_stop: %s", raw)
	}
}

// An upstream that withholds its response headers entirely until first token
// still triggers prompt client headers and keepalives.
func TestStreamKeepalive_WithheldUpstreamHeaders(t *testing.T) {
	const (
		ttft     = 400 * time.Millisecond
		interval = 20 * time.Millisecond
	)
	e, _ := newSimEnv(t, streamsim.Config{TTFT: ttft}, "silent_ttft", interval)
	resp, start := e.openTimed(t, context.Background(), "/v1/messages",
		fmt.Sprintf(anthropicStreamBody, "silent_ttft"))
	headersAt := time.Since(start)
	if headersAt > 250*time.Millisecond {
		t.Fatalf("response headers after %v, want prompt (well before the upstream's %v TTFT)", headersAt, ttft)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	defer func() { _ = resp.Body.Close() }()
	chunks, raw := readTimedBody(t, resp, start)
	pingTimes := patternTimes(chunks, "event: ping")
	if len(pingTimes) < 3 {
		t.Fatalf("pings while the upstream withheld headers = %d, want >= 3", len(pingTimes))
	}
	msgStart := strings.Index(raw, "event: message_start")
	if msgStart < 0 {
		t.Fatalf("no message_start after the wait: %s", raw)
	}
	if n := strings.Count(raw[:msgStart], "event: ping"); n < 3 {
		t.Fatalf("pings before message_start = %d, want >= 3", n)
	}
	if !strings.HasSuffix(raw, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n") {
		t.Errorf("stream does not end with message_stop: %s", raw)
	}
}

// Upstream pings relay in order and are not swallowed; they also reset the
// proxy's own idle timer so it does not double the cadence.
func TestStreamKeepalive_UpstreamPingRelayedInOrder(t *testing.T) {
	const (
		ttft             = 150 * time.Millisecond
		upstreamInterval = 30 * time.Millisecond
		proxyInterval    = 500 * time.Millisecond
	)
	e, simURL := newSimEnv(t, streamsim.Config{TTFT: ttft, KeepaliveInterval: upstreamInterval},
		"long_ttft_keepalive", proxyInterval)
	resp, start := e.openTimed(t, context.Background(), "/v1/messages",
		fmt.Sprintf(anthropicStreamBody, "long_ttft_keepalive"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	defer func() { _ = resp.Body.Close() }()
	chunks, raw := readTimedBody(t, resp, start)
	pingTimes := patternTimes(chunks, "event: ping")
	msgStart := strings.Index(raw, "event: message_start")
	content := strings.Index(raw, "event: content_block_start")
	if msgStart < 0 || content < 0 || content <= msgStart {
		t.Fatalf("expected message_start before content_block_start: %s", raw)
	}
	// Every upstream keepalive must arrive, between message_start and the
	// first content, in the upstream's own cadence — this is a relay of the
	// upstream pings, not a proxy-generated substitute (the proxy's own
	// interval is far longer than this wait).
	upstreamPings := 0
	for _, rec := range simRequests(t, simURL) {
		if rec.Scenario != "long_ttft_keepalive" {
			continue
		}
		for _, ev := range rec.Events {
			if ev.Kind == "keepalive" {
				upstreamPings++
			}
		}
	}
	if upstreamPings < 3 {
		t.Fatalf("simulator recorded %d keepalives, want >= 3", upstreamPings)
	}
	if len(pingTimes) != upstreamPings {
		t.Fatalf("relayed pings = %d, upstream sent %d; body %s", len(pingTimes), upstreamPings, raw)
	}
	if n := strings.Count(raw[:msgStart], "event: ping"); n != 0 {
		t.Errorf("%d pings before message_start: %s", n, raw)
	}
	if n := strings.Count(raw[content:], "event: ping"); n != 0 {
		t.Errorf("%d pings after content started: %s", n, raw)
	}
	for i := 1; i < len(pingTimes); i++ {
		gap := pingTimes[i] - pingTimes[i-1]
		if gap < upstreamInterval/4 || gap > 12*upstreamInterval {
			t.Errorf("relayed ping gap %v, want the upstream cadence around %v", gap, upstreamInterval)
		}
	}
	if gap := pingTimes[0]; gap < upstreamInterval/2 {
		t.Errorf("first upstream ping after %v, want around %v", gap, upstreamInterval)
	}
}

// No keepalive may follow the terminal event, even if the upstream keeps its
// connection open afterwards.
func TestStreamKeepalive_NoPingAfterTerminalEvent(t *testing.T) {
	e := newEnvWithKeepalive(t, 15*time.Millisecond)
	e.mock.Enqueue(mockprovider.NewScript().
		SSEFrames(string(golden(t, "openai/chat-stream.sse"))).
		Delay(400 * time.Millisecond))
	resp, start := e.openTimed(t, context.Background(), "/v1/messages",
		fmt.Sprintf(anthropicStreamBody, "gpt-5"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	defer func() { _ = resp.Body.Close() }()
	_, raw := readTimedBody(t, resp, start)
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Errorf("stream stayed open %v after the terminal event (upstream held the connection 400ms)", elapsed)
	}
	stopIdx := strings.Index(raw, "event: message_stop")
	if stopIdx < 0 {
		t.Fatalf("no message_stop: %s", raw)
	}
	if tail := raw[stopIdx:]; strings.Contains(tail, "event: ping") || strings.Contains(tail, ":\n") {
		t.Errorf("keepalive emitted after message_stop: %q", tail)
	}
}

// The OpenAI Chat wire has no ping event; its keepalive is a WHATWG-ignored
// SSE comment line, not a fabricated event type.
func TestStreamKeepalive_OpenAIChatUsesSSEComments(t *testing.T) {
	e := newEnvWithKeepalive(t, 15*time.Millisecond)
	opening := `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}` + "\n\n"
	rest := `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}` + "\n\n" +
		`data: [DONE]` + "\n\n"
	e.mock.Enqueue(mockprovider.NewScript().SSEFrames(opening).Delay(120 * time.Millisecond).SSEFrames(rest))
	body := `{"model":"gpt-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp, start := e.openTimed(t, context.Background(), "/v1/chat/completions", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	defer func() { _ = resp.Body.Close() }()
	_, raw := readTimedBody(t, resp, start)
	if strings.Contains(raw, "event: ping") {
		t.Errorf("chat wire carries a fabricated ping event: %s", raw)
	}
	if !strings.Contains(raw, ":\n\n") {
		t.Errorf("no SSE comment keepalive on the chat wire: %s", raw)
	}
	// Every frame before [DONE] must still be a data chunk or a comment line.
	for _, frame := range strings.Split(raw, "\n\n") {
		if frame == "" {
			continue
		}
		if strings.HasPrefix(frame, "data: ") || strings.HasPrefix(frame, ":") {
			continue
		}
		t.Errorf("non-SSE frame on chat wire: %q", frame)
	}
}

// The Responses SSE wire likewise carries keepalives as SSE comments, never a
// fabricated event type.
func TestStreamKeepalive_ResponsesUsesSSEComments(t *testing.T) {
	e := newEnvWithKeepalive(t, 15*time.Millisecond)
	opening := `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}` + "\n\n"
	rest := `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}` + "\n\n" +
		`data: [DONE]` + "\n\n"
	e.mock.Enqueue(mockprovider.NewScript().SSEFrames(opening).Delay(120 * time.Millisecond).SSEFrames(rest))
	body := `{"model":"gpt-5","input":"hi","stream":true}`
	resp, start := e.openTimed(t, context.Background(), "/v1/responses", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	defer func() { _ = resp.Body.Close() }()
	_, raw := readTimedBody(t, resp, start)
	if strings.Contains(raw, "event: ping") {
		t.Errorf("Responses wire carries a fabricated ping event: %s", raw)
	}
	if !strings.Contains(raw, ":\n\n") {
		t.Errorf("no SSE comment keepalive on the Responses wire: %s", raw)
	}
}

// Ollama NDJSON has no comment channel: keepalives must not corrupt the wire
// with non-JSON bytes.
func TestStreamKeepalive_OllamaStaysValidNDJSON(t *testing.T) {
	e := newEnvWithKeepalive(t, 15*time.Millisecond)
	opening := `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}` + "\n\n"
	rest := `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}` + "\n\n" +
		`data: [DONE]` + "\n\n"
	e.mock.Enqueue(mockprovider.NewScript().SSEFrames(opening).Delay(120 * time.Millisecond).SSEFrames(rest))
	body := `{"model":"gpt-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp, start := e.openTimed(t, context.Background(), "/api/chat", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	defer func() { _ = resp.Body.Close() }()
	chunks, raw := readTimedBody(t, resp, start)
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	var contentAt time.Duration
	foundContent, foundDone := false, false
	for _, line := range lines {
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Errorf("non-JSON NDJSON line from keepalive: %q (%v)", line, err)
		}
		if msg, ok := obj["message"].(map[string]any); ok && msg["content"] == "hi" {
			foundContent = true
		}
		if obj["done"] == true {
			foundDone = true
			if obj["done_reason"] != "stop" {
				t.Errorf("done_reason = %v, want stop", obj["done_reason"])
			}
		}
	}
	if !foundContent || !foundDone {
		t.Fatalf("NDJSON missing content/done (content=%v done=%v): %s", foundContent, foundDone, raw)
	}
	if len(lines) != 3 {
		t.Errorf("NDJSON lines = %d, want framing + content + done (no keepalive line): %s", len(lines), raw)
	}
	// The silence between the framing line and the delayed content must carry
	// no bytes: Ollama's wire has no comment/keepalive channel (negative
	// control for the no-emission contract; this path already emitted nothing
	// before the keepalive work).
	for _, c := range chunks {
		if strings.Contains(c.s, `"content":"hi"`) {
			contentAt = c.at
			break
		}
	}
	if contentAt > 0 && contentAt < 100*time.Millisecond {
		t.Errorf("content arrived at %v, want the 120ms upstream delay with no keepalive bytes in between", contentAt)
	}
}

// A dispatch failure before any frame is committed keeps its HTTP error
// status; the same failure after a keepalive committed the stream becomes the
// protocol's stream error event with HTTP 200.
func TestStreamKeepalive_ErrorBeforeAndAfterHeaders(t *testing.T) {
	t.Run("before headers", func(t *testing.T) {
		e := newEnvWithKeepalive(t, 500*time.Millisecond)
		e.mock.Enqueue(mockprovider.NewScript().Fail(400,
			`{"error":{"message":"bad request","type":"invalid_request_error"}}`, ""))
		resp, _ := e.openTimed(t, context.Background(), "/v1/messages",
			fmt.Sprintf(anthropicStreamBody, "gpt-5"))
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 before headers committed (body %s)", resp.StatusCode, body)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
	})

	t.Run("after headers", func(t *testing.T) {
		e := newEnvWithKeepalive(t, 20*time.Millisecond)
		e.mock.Enqueue(mockprovider.NewScript().WithholdHeaders(120*time.Millisecond).Fail(400,
			`{"error":{"message":"bad request","type":"invalid_request_error"}}`, ""))
		resp, start := e.openTimed(t, context.Background(), "/v1/messages",
			fmt.Sprintf(anthropicStreamBody, "gpt-5"))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 once headers committed as a stream", resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Errorf("Content-Type = %q, want text/event-stream", ct)
		}
		defer func() { _ = resp.Body.Close() }()
		_, raw := readTimedBody(t, resp, start)
		if !strings.Contains(raw, "event: ping") {
			t.Fatalf("no keepalive before the delayed failure: %s", raw)
		}
		errIdx := strings.Index(raw, "event: error")
		if errIdx < 0 {
			t.Fatalf("no stream error event after headers committed: %s", raw)
		}
		if !strings.Contains(raw[:errIdx], "event: ping") {
			t.Errorf("ping did not precede the error event: %s", raw)
		}
		if !strings.Contains(raw[errIdx:], "bad request") {
			t.Errorf("error event lost the provider message: %s", raw)
		}
		if strings.Contains(raw, "event: message_stop") {
			t.Errorf("a failed stream must not end with message_stop: %s", raw)
		}
	})
}

// A slow upstream failure — a 429 or 529 that answers only after the
// keepalive committed the stream — cannot become an HTTP error status
// anymore: the client sees HTTP 200, keepalives, and the surface's terminal
// stream error event, with no Retry-After header on the committed response.
func TestStreamKeepalive_SlowRateLimitAfterCommitBecomesStreamError(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		retry    string
		wireType string
		message  string
	}{
		{name: "429", status: http.StatusTooManyRequests, retry: "1", wireType: "rate_limit_error", message: "rate limited, retry later"},
		{name: "529", status: 529, wireType: "server_error", message: "overloaded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnvWithKeepalive(t, 20*time.Millisecond)
			errBody := fmt.Sprintf(`{"error":{"message":%q,"type":%q}}`, tc.message, tc.wireType)
			// The executor's per-provider retry budget is 3 attempts; each
			// attempt withholds its headers past the first keepalive tick.
			for i := 0; i < 3; i++ {
				e.mock.Enqueue(mockprovider.NewScript().
					WithholdHeaders(80*time.Millisecond).
					Fail(tc.status, errBody, tc.retry))
			}
			resp, start := e.openTimed(t, context.Background(), "/v1/messages",
				fmt.Sprintf(anthropicStreamBody, "gpt-5"))
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200 after the stream committed", resp.StatusCode)
			}
			if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
				t.Errorf("Content-Type = %q, want text/event-stream", ct)
			}
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				t.Errorf("Retry-After = %q after commit, want none", ra)
			}
			defer func() { _ = resp.Body.Close() }()
			_, raw := readTimedBody(t, resp, start)
			errIdx := strings.Index(raw, "event: error")
			if errIdx < 0 {
				t.Fatalf("slow %d became no stream error event: %s", tc.status, raw)
			}
			if !strings.Contains(raw[:errIdx], "event: ping") {
				t.Errorf("keepalive did not precede the slow %d error event: %s", tc.status, raw)
			}
			if !strings.Contains(raw[errIdx:], tc.wireType) || !strings.Contains(raw[errIdx:], tc.message) {
				t.Errorf("error event lost type/message for slow %d: %s", tc.status, raw)
			}
			if strings.Contains(raw, "event: message_stop") {
				t.Errorf("a failed stream must not end with message_stop: %s", raw)
			}
		})
	}
}

// A client that disconnects while the upstream is still withholding headers
// releases the upstream request and logs the abandonment.
func TestStreamKeepalive_DisconnectCleansUp(t *testing.T) {
	const interval = 20 * time.Millisecond
	e, simURL := newSimEnv(t, streamsim.Config{TTFT: 5 * time.Second}, "silent_ttft", interval)
	ctx, cancel := context.WithCancel(context.Background())
	resp, _ := e.openTimed(t, ctx, "/v1/messages",
		fmt.Sprintf(anthropicStreamBody, "silent_ttft"))
	buf := make([]byte, 256)
	if _, err := resp.Body.Read(buf); err != nil {
		t.Fatalf("read first keepalive: %v", err)
	}
	cancel()
	_ = resp.Body.Close()

	deadline := time.Now().Add(5 * time.Second)
	for {
		logs := e.requestLogs(t)
		if len(logs) > 0 && logs[0].Status == statusClientClosedRequest {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("abandoned stream not logged as %d: %+v", statusClientClosedRequest, logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for {
		recs := simRequests(t, simURL)
		if len(recs) > 0 && recs[0].DisconnectedAt != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("upstream request not canceled after client disconnect: %+v", recs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
