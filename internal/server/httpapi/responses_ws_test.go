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
	"strings"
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
