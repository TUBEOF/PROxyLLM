package httpapi

// WebSocket transport tests for GET /v1/responses. The HTTP surface is
// covered by responses_test.go; these tests pin the Codex CLI path: a
// response.create frame streams Responses events as JSON text frames, and a
// second response.create with previous_response_id sees the first turn.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
)

func TestResponsesWebSocket_TwoTurns(t *testing.T) {
	e := newEnv(t)
	e.mock.Enqueue(mockSSE(t, string(golden(t, "openai/chat-stream.sse"))))
	e.mock.Enqueue(mockSSE(t, string(golden(t, "openai/chat-stream.sse"))))

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/v1/responses"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.key}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	first := `{"type":"response.create","model":"gpt-5","input":"Hello","stream":true}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(first)); err != nil {
		t.Fatalf("write first: %v", err)
	}
	events, responseID := readWSEvents(t, ctx, conn)
	if responseID == "" || !strings.HasPrefix(responseID, "resp_") {
		t.Fatalf("response.created id = %q, want a resp_ id", responseID)
	}
	if got := joinedTextDeltas(events); !strings.Contains(got, "Hello") || !strings.Contains(got, " world") {
		t.Errorf("relayed text = %q, want the upstream Hello/world deltas", got)
	}
	// The argument lifecycle reaches the socket with its finalizing event:
	// the same encoder that writes the SSE frames writes these text frames.
	var sawArgsDone bool
	for _, ev := range events {
		if ev["type"] != "response.function_call_arguments.done" {
			continue
		}
		sawArgsDone = true
		if args, _ := ev["arguments"].(string); args != `{"location": "SF"}` {
			t.Errorf("function_call_arguments.done arguments = %q, want the assembled {\"location\": \"SF\"}", args)
		}
	}
	if !sawArgsDone {
		t.Error("the WebSocket transport did not relay response.function_call_arguments.done")
	}
	if completed := lastEvent(events); completed == nil || completed["type"] != "response.completed" {
		t.Fatalf("last event = %v, want response.completed", lastEvent(events))
	}

	second := `{"type":"response.create","model":"gpt-5","input":"Again","previous_response_id":"` + responseID + `","stream":true}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(second)); err != nil {
		t.Fatalf("write second: %v", err)
	}
	_, responseID2 := readWSEvents(t, ctx, conn)
	if responseID2 == "" || responseID2 == responseID {
		t.Errorf("second response id = %q, want a fresh id (first %q)", responseID2, responseID)
	}

	reqs := e.mock.Requests()
	if len(reqs) != 2 {
		t.Fatalf("upstream requests = %d, want 2", len(reqs))
	}
	body := reqs[1].Body
	if !strings.Contains(body, "Hello") || !strings.Contains(body, " world") {
		t.Errorf("second upstream body does not carry the first turn: %s", body)
	}
	if !strings.Contains(body, "Again") {
		t.Errorf("second upstream body does not carry the new input: %s", body)
	}
}

// TestResponsesWS_ErrorAfterPartialEndsTurn: a turn that fails after partial
// output must end on the wire. The socket stays open for the next turn, so a
// bare error event is not a turn end Codex can act on — the terminal
// response.failed event is.
func TestResponsesWS_ErrorAfterPartialEndsTurn(t *testing.T) {
	e := newEnv(t)
	firstDelta := `data: {"id":"x","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello"}}]}` + "\n\n"
	e.mock.Enqueue(mockprovider.NewScript().SSEFrames(firstDelta).Abort())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/v1/responses"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.key}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	frame := `{"type":"response.create","model":"gpt-5","input":"Hello","stream":true}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
		t.Fatalf("write: %v", err)
	}

	var sawText, sawError, sawFailed bool
	var failedResp map[string]any
	for !sawFailed {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("the turn did not end after the error (saw error=%v): %v", sawError, err)
		}
		if typ != websocket.MessageText {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Fatalf("frame not JSON: %v (%s)", err, data)
		}
		switch ev["type"] {
		case "response.output_text.delta":
			sawText = true
		case "error":
			sawError = true
		case "response.failed":
			sawFailed = true
			failedResp, _ = ev["response"].(map[string]any)
		}
	}
	if !sawText {
		t.Error("the partial text never reached the client")
	}
	if !sawError {
		t.Error("the client never received the error event")
	}
	if failedResp == nil || failedResp["status"] != "failed" {
		t.Fatalf("response.failed carries no failed response snapshot: %+v", failedResp)
	}
	if e, ok := failedResp["error"].(map[string]any); !ok || e["message"] == "" {
		t.Errorf("response.failed carries no error message: %+v", failedResp)
	}
}

// TestResponsesWS_ReasoningSummaryEvents: the reasoning-summary lifecycle
// reaches the socket with its finalizing events — the same encoder that
// writes the SSE frames writes these text frames.
func TestResponsesWS_ReasoningSummaryEvents(t *testing.T) {
	e := newEnv(t)
	e.mock.Enqueue(mockSSE(t, string(golden(t, "openai/chat-stream-reasoning.sse"))))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/v1/responses"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.key}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	frame := `{"type":"response.create","model":"gpt-5","input":"spell star","stream":true,"reasoning":{"effort":"medium"}}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
		t.Fatalf("write: %v", err)
	}
	events, _ := readWSEvents(t, ctx, conn)

	var itemID string
	var outputIndex float64
	var summary strings.Builder
	var lifecycle []string
	for _, ev := range events {
		switch ev["type"] {
		case "response.output_item.added":
			if item, ok := ev["item"].(map[string]any); ok && item["type"] == "reasoning" {
				itemID, _ = item["id"].(string)
				outputIndex, _ = ev["output_index"].(float64)
			}
		case "response.reasoning_summary_part.added":
			lifecycle = append(lifecycle, "part.added")
			part, _ := ev["part"].(map[string]any)
			if ev["item_id"] != itemID || ev["output_index"] != outputIndex || ev["summary_index"] != float64(0) ||
				part == nil || part["type"] != "summary_text" || part["text"] != "" {
				t.Errorf("reasoning_summary_part.added = %v, want the empty summary part on %s/%v/0", ev, itemID, outputIndex)
			}
		case "response.reasoning_summary_text.delta":
			lifecycle = append(lifecycle, "delta")
			d, _ := ev["delta"].(string)
			summary.WriteString(d)
		case "response.reasoning_summary_text.done":
			lifecycle = append(lifecycle, "text.done")
			if ev["item_id"] != itemID || ev["summary_index"] != float64(0) || ev["text"] != summary.String() || summary.Len() == 0 {
				t.Errorf("reasoning_summary_text.done = %v, want the assembled %q", ev, summary.String())
			}
		case "response.reasoning_summary_part.done":
			lifecycle = append(lifecycle, "part.done")
			part, _ := ev["part"].(map[string]any)
			if part == nil || part["type"] != "summary_text" || part["text"] != summary.String() {
				t.Errorf("reasoning_summary_part.done = %v, want the assembled %q", ev, summary.String())
			}
		}
	}
	if itemID == "" {
		t.Fatal("no reasoning output_item.added reached the socket")
	}
	want := []string{"part.added", "delta", "text.done", "part.done"}
	if len(lifecycle) != len(want) {
		t.Fatalf("reasoning lifecycle = %v, want %v", lifecycle, want)
	}
	for i := range want {
		if lifecycle[i] != want[i] {
			t.Fatalf("reasoning lifecycle = %v, want %v", lifecycle, want)
		}
	}
	if !strings.Contains(summary.String(), "Let me check the spelling first.") {
		t.Errorf("assembled reasoning summary = %q, want the golden reasoning text", summary.String())
	}
}

func TestResponsesWebSocket_PlainGetIs405(t *testing.T) {
	e := newEnv(t)
	status, _ := e.get(t, "/v1/responses")
	if status != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", status)
	}
}

func TestResponsesWebSocket_RejectsUnknownFrame(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/v1/responses"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.key}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"nonsense"}`)); err != nil {
		t.Fatalf("write: %v", err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var ev struct {
		Type string `json:"type"`
		Code string `json:"code"`
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		t.Fatalf("frame not JSON: %v (%s)", err, data)
	}
	if ev.Type != "error" || ev.Code == "" {
		t.Fatalf("frame = %s, want a typed error event", data)
	}
}

func TestResponsesWebSocket_UnknownPreviousID(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/v1/responses"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.key}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	frame := `{"type":"response.create","model":"gpt-5","input":"hi","previous_response_id":"resp_missing"}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
		t.Fatalf("write: %v", err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var ev struct {
		Type string `json:"type"`
		Code string `json:"code"`
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		t.Fatalf("frame not JSON: %v (%s)", err, data)
	}
	if ev.Type != "error" || ev.Code != "not_found_error" {
		t.Fatalf("frame = %s, want not_found_error", data)
	}
	if got := len(e.mock.Requests()); got != 0 {
		t.Fatalf("upstream requests = %d, want 0 for an unknown previous id", got)
	}
}

// readWSEvents reads text frames until response.completed (or a terminal
// error). It returns the events and the response id from response.created.
func readWSEvents(t *testing.T, ctx context.Context, conn *websocket.Conn) ([]map[string]any, string) {
	t.Helper()
	var events []map[string]any
	var responseID string
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if typ != websocket.MessageText {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Fatalf("frame not JSON: %v (%s)", err, data)
		}
		events = append(events, ev)
		switch ev["type"] {
		case "response.created":
			if resp, ok := ev["response"].(map[string]any); ok {
				responseID, _ = resp["id"].(string)
			}
		case "response.completed":
			return events, responseID
		case "error":
			t.Fatalf("terminal error event: %s", data)
		}
	}
}

func joinedTextDeltas(events []map[string]any) string {
	var b strings.Builder
	for _, ev := range events {
		if ev["type"] != "response.output_text.delta" {
			continue
		}
		if d, ok := ev["delta"].(string); ok {
			b.WriteString(d)
		}
	}
	return b.String()
}

func lastEvent(events []map[string]any) map[string]any {
	if len(events) == 0 {
		return nil
	}
	return events[len(events)-1]
}

// TestResponsesWS_EmulatedRoundsArriveEarly: over the WebSocket transport the
// first round's web_search_call frame reaches the client while the model is
// still working on the final answer.
func TestResponsesWS_EmulatedRoundsArriveEarly(t *testing.T) {
	e, _ := newHoldEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/v1/responses"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.key}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	frame := `{"type":"response.create","model":"hold-model","input":"search the web","stream":true,` +
		`"tools":[{"type":"function","name":"WebSearch","parameters":{"type":"object","properties":{"query":{"type":"string"}}}}]}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
		t.Fatalf("write: %v", err)
	}

	frames := readWSUntil(t, ctx, conn, `"type":"web_search_call"`)
	if !strings.Contains(strings.Join(frames, "\n"), "response.created") {
		t.Fatalf("the stream did not open with a response.created: %v", frames)
	}
	for _, f := range frames {
		if strings.Contains(f, `"delta":"done"`) {
			t.Fatalf("the final answer arrived although the model still holds it: %s", f)
		}
	}

	// The search lifecycle rides the same encoder the SSE surface uses: the
	// item closes with completed after its done event, addressed by item_id.
	frames = append(frames, readWSUntil(t, ctx, conn, `"type":"response.web_search_call.completed"`)...)
	want := []string{
		"response.output_item.added",
		"response.web_search_call.in_progress",
		"response.web_search_call.searching",
		"response.output_item.done",
		"response.web_search_call.completed",
	}
	var lifecycle []string
	var itemID string
	for _, f := range frames {
		var ev struct {
			Type   string `json:"type"`
			ItemID string `json:"item_id"`
			Item   struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			} `json:"item"`
		}
		if err := json.Unmarshal([]byte(f), &ev); err != nil {
			t.Fatalf("frame is not JSON: %v (%s)", err, f)
		}
		switch ev.Type {
		case "response.output_item.added", "response.output_item.done":
			if ev.Item.Type == "web_search_call" {
				lifecycle = append(lifecycle, ev.Type)
				itemID = ev.Item.ID
			}
		case "response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed":
			lifecycle = append(lifecycle, ev.Type)
			if ev.ItemID != itemID {
				t.Errorf("%s item_id = %q, want %q", ev.Type, ev.ItemID, itemID)
			}
		}
	}
	if len(lifecycle) != len(want) {
		t.Fatalf("web search lifecycle over the socket = %v, want %v", lifecycle, want)
	}
	for i := range want {
		if lifecycle[i] != want[i] {
			t.Fatalf("web search lifecycle over the socket = %v, want %v", lifecycle, want)
		}
	}
}

// sequenceParitySearchRound is the first model round of the parity request:
// the claimed WebSearch call the proxy answers itself.
const sequenceParitySearchRound = `data: {"id":"chatcmpl-parity-search","object":"chat.completion.chunk","created":1757500000,"model":"gpt-5","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_search","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"go\"}"}}]},"finish_reason":null}]}

data: {"id":"chatcmpl-parity-search","object":"chat.completion.chunk","created":1757500000,"model":"gpt-5","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: {"id":"chatcmpl-parity-search","object":"chat.completion.chunk","created":1757500000,"model":"gpt-5","choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}

data: [DONE]
`

// sequenceParityAnswerRound is the re-dispatched round: reasoning, text and a
// client tool call, so the stream carries every lifecycle the encoder emits.
const sequenceParityAnswerRound = `data: {"id":"chatcmpl-parity-answer","object":"chat.completion.chunk","created":1757500000,"model":"gpt-5","choices":[{"index":0,"delta":{"role":"assistant","reasoning":"Let me check the spelling first. "},"finish_reason":null}]}

data: {"id":"chatcmpl-parity-answer","object":"chat.completion.chunk","created":1757500000,"model":"gpt-5","choices":[{"index":0,"delta":{"reasoning":"S-t-a-r."},"finish_reason":null}]}

data: {"id":"chatcmpl-parity-answer","object":"chat.completion.chunk","created":1757500000,"model":"gpt-5","choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":null}]}

data: {"id":"chatcmpl-parity-answer","object":"chat.completion.chunk","created":1757500000,"model":"gpt-5","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":null}]}

data: {"id":"chatcmpl-parity-answer","object":"chat.completion.chunk","created":1757500000,"model":"gpt-5","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_abc123","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}

data: {"id":"chatcmpl-parity-answer","object":"chat.completion.chunk","created":1757500000,"model":"gpt-5","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"location\": \"SF\"}"}}]},"finish_reason":null}]}

data: {"id":"chatcmpl-parity-answer","object":"chat.completion.chunk","created":1757500000,"model":"gpt-5","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: {"id":"chatcmpl-parity-answer","object":"chat.completion.chunk","created":1757500000,"model":"gpt-5","choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":20,"completion_tokens":10,"total_tokens":30}}

data: [DONE]
`

// TestResponsesWS_EventSequenceMatchesSSE: the same request over SSE and over
// the WebSocket yields the same Responses event sequence. Both transports run
// the same codec and encoder; only the frame envelope differs, so every event
// must match on its type, its sequence_number and the fields addressing it in
// the output tree. The request spans the whole streaming lifecycle: an
// emulated web search round, then an answer carrying reasoning, text and a
// client tool call.
func TestResponsesWS_EventSequenceMatchesSSE(t *testing.T) {
	e := newEnv(t)
	e.exec.SetEmulator(&stubEmulator{})
	e.handler.SetClientWebTools(DefaultClientWebTools())

	const request = `{"model":"gpt-5","input":"search the web and answer","stream":true,` +
		`"reasoning":{"effort":"medium"},` +
		`"tools":[{"type":"function","name":"WebSearch","parameters":{"type":"object","properties":{"query":{"type":"string"}}}}]}`

	// Each transport dispatches twice: the claimed web search and the final
	// answer.
	enqueueRounds := func() {
		e.mock.Enqueue(
			mockSSE(t, sequenceParitySearchRound),
			mockSSE(t, sequenceParityAnswerRound),
		)
	}

	enqueueRounds()
	status, body := e.postStream(t, "/v1/responses", request)
	if status != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200 (body %s)", status, body)
	}
	var sseEvents []map[string]json.RawMessage
	for _, frame := range parseSSEEvents(body) {
		var payload map[string]json.RawMessage
		if err := json.Unmarshal([]byte(frame.data), &payload); err != nil {
			t.Fatalf("SSE frame %q is not JSON: %v (%s)", frame.name, err, frame.data)
		}
		if got := eventTypeOf(payload); got != frame.name {
			t.Fatalf("SSE frame name %q != payload type %q", frame.name, got)
		}
		sseEvents = append(sseEvents, payload)
	}

	enqueueRounds()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/v1/responses"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.key}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create",`+strings.TrimPrefix(request, "{"))); err != nil {
		t.Fatalf("write: %v", err)
	}
	var wsEvents []map[string]json.RawMessage
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read after %d frames: %v", len(wsEvents), err)
		}
		if typ != websocket.MessageText {
			continue
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("WebSocket frame is not JSON: %v (%s)", err, data)
		}
		if eventTypeOf(payload) == "error" {
			t.Fatalf("terminal error frame: %s", data)
		}
		wsEvents = append(wsEvents, payload)
		if eventTypeOf(payload) == "response.completed" {
			break
		}
	}

	// A stream that silently lost a lifecycle would make the comparison
	// vacuous: name what has to cross the socket.
	wsTypes := responsesEventTypes(wsEvents)
	for _, want := range []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.reasoning_summary_part.added",
		"response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done",
		"response.reasoning_summary_part.done",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.done",
		"response.web_search_call.in_progress",
		"response.web_search_call.searching",
		"response.web_search_call.completed",
		"response.completed",
	} {
		if !slices.Contains(wsTypes, want) {
			t.Errorf("the WebSocket stream never relayed %s (relayed %v)", want, wsTypes)
		}
	}

	if len(sseEvents) != len(wsEvents) {
		t.Fatalf("event count: SSE %d, WebSocket %d\nSSE %v\nWS %v",
			len(sseEvents), len(wsEvents), responsesEventTypes(sseEvents), wsTypes)
	}
	for i := range sseEvents {
		sse, ws := responsesEventAddress(t, sseEvents[i]), responsesEventAddress(t, wsEvents[i])
		if sse != ws {
			t.Fatalf("event %d differs:\n SSE %s\n  WS %s", i, sse, ws)
		}
	}
	if got := wsTypes[len(wsTypes)-1]; got != "response.completed" {
		t.Fatalf("last WebSocket event = %s, want response.completed", got)
	}
}

// eventTypeOf returns one event's type field ("" when absent).
func eventTypeOf(ev map[string]json.RawMessage) string {
	var typ string
	_ = json.Unmarshal(ev["type"], &typ)
	return typ
}

func responsesEventTypes(events []map[string]json.RawMessage) []string {
	out := make([]string, len(events))
	for i, ev := range events {
		out[i] = eventTypeOf(ev)
	}
	return out
}

// responsesEventAddress renders the transport-independent identity of one
// Responses event: its type, its sequence_number and the fields addressing it
// in the output tree. The response snapshots are excluded — created/completed
// carry the stream id, which the SSE surface relays and the socket replaces
// with its fixed per-turn mint; it is not an address.
func responsesEventAddress(t *testing.T, ev map[string]json.RawMessage) string {
	t.Helper()
	out := map[string]json.RawMessage{}
	for _, key := range []string{"type", "sequence_number", "item_id", "output_index", "content_index", "summary_index"} {
		if v, ok := ev[key]; ok {
			out[key] = v
		}
	}
	if raw, ok := ev["item"]; ok {
		var item map[string]json.RawMessage
		if err := json.Unmarshal(raw, &item); err != nil {
			t.Fatalf("event item is not an object: %v (%s)", err, raw)
		}
		for _, key := range []string{"id", "type", "call_id"} {
			if v, ok := item[key]; ok {
				out["item."+key] = v
			}
		}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal event address: %v", err)
	}
	return string(raw)
}

// TestWSConn_KeepalivePingFrame: the WebSocket transport has no comment
// frame, so a keepalive comment (an executor liveness ping, or an upstream
// SSE comment relayed downstream) goes out as the protocol's Ping frame.
func TestWSConn_KeepalivePingFrame(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	serverErr := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			serverErr <- err
			return
		}
		defer func() { _ = c.Close(websocket.StatusNormalClosure, "") }()
		// Ping waits for the peer's Pong, which this side reads here.
		c.CloseRead(context.Background())
		serverErr <- (&wsConn{c: c}).Comment("")
	}))
	defer srv.Close()

	pinged := make(chan struct{}, 1)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		OnPingReceived: func(context.Context, []byte) bool {
			select {
			case pinged <- struct{}{}:
			default:
			}
			return true
		},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
	conn.CloseRead(ctx)

	select {
	case <-pinged:
	case err := <-serverErr:
		t.Fatalf("no WebSocket Ping frame: Comment returned %v", err)
	case <-ctx.Done():
		t.Fatal("no WebSocket Ping frame within the deadline")
	}
}

// TestResponsesWS_KeepalivePingDuringSilence: in a live response turn the
// shared relay emits ir.Ping while the upstream is silent; over WebSocket
// that becomes a Ping frame, and a client that answers the Pong keeps the
// turn alive to response.completed.
func TestResponsesWS_KeepalivePingDuringSilence(t *testing.T) {
	e := newEnvWithKeepalive(t, 20*time.Millisecond)
	opening := `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}` + "\n\n"
	rest := `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}` + "\n\n" +
		`data: [DONE]` + "\n\n"
	e.mock.Enqueue(mockprovider.NewScript().SSEFrames(opening).Delay(120 * time.Millisecond).SSEFrames(rest))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var pings atomic.Int64
	wsURL := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/v1/responses"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.key}},
		OnPingReceived: func(context.Context, []byte) bool {
			pings.Add(1)
			return true // auto-Pong so the server's Ping does not stall
		},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	frame := `{"type":"response.create","model":"gpt-5","input":"Hello","stream":true}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
		t.Fatalf("write: %v", err)
	}
	events, _ := readWSEvents(t, ctx, conn)
	if got := joinedTextDeltas(events); !strings.Contains(got, "hi") {
		t.Errorf("relayed text = %q, want hi", got)
	}
	if last := lastEvent(events); last == nil || last["type"] != "response.completed" {
		t.Fatalf("last event = %v, want response.completed", last)
	}
	if pings.Load() < 1 {
		t.Error("no WebSocket Ping frame reached the client during the upstream silence")
	}
}
