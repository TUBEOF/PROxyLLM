package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
)

// A mid-stream failure must be readable off the request row: the trace
// carries a failed event with the stream_error class and the mid_stream
// position (a dispatch already succeeded and streamed the first byte —
// the row must not read as an ordinary dispatch failure).
func TestStreamError_RowRecordsClassAndPosition(t *testing.T) {
	e := newClaudeEnv(t)
	// Thinking block first, then a provider error frame mid-stream (plan
	// measurement case 16: "denkt, keine Ausgabe, Fehler").
	frames := "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"I will check the tool list.\"}}]}\n\n" +
		"data: {\"error\":{\"message\":\"This model does not support tool use\",\"type\":\"invalid_request_error\",\"code\":\"tool_not_supported\"}}\n\n"
	e.mock.Enqueue(mockprovider.NewScript().SSEFrames(frames))

	status, body := e.postStream(t, "/v1/messages", claudeStreamReq(t))
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (SSE already started, body %s)", status, body)
	}

	logs := e.requestLogs(t)
	if len(logs) != 1 {
		t.Fatalf("request rows = %d, want 1", len(logs))
	}
	var trace struct {
		Events []struct {
			Type            string `json:"type"`
			Class           string `json:"class"`
			FailurePosition string `json:"failure_position"`
		} `json:"events"`
	}
	if err := json.Unmarshal(logs[0].RouteTrace, &trace); err != nil {
		t.Fatalf("route trace not JSON: %v (%s)", err, logs[0].RouteTrace)
	}
	found := false
	for _, ev := range trace.Events {
		if ev.Type == "failed" && ev.Class == "stream_error" && ev.FailurePosition == "mid_stream" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no failed event with class stream_error and position mid_stream: %s", logs[0].RouteTrace)
	}
}

// A provider's mid-stream error message reaches the client word for word —
// Claude Code matches failures on the original text, and a paraphrase hides
// the provider's own meaning. (If the proxy ever rewrites such a message, it
// must mark the rewrite with the capability_rejected: prefix — that contract
// is the reason verbatim is the default.)
func TestStreamError_ProviderMessageVerbatim(t *testing.T) {
	const providerMessage = "This model does not support tool use"
	e := newClaudeEnv(t)
	frames := "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"check\"}}]}\n\n" +
		"data: {\"error\":{\"message\":\"" + providerMessage + "\",\"type\":\"invalid_request_error\"}}\n\n"
	e.mock.Enqueue(mockprovider.NewScript().SSEFrames(frames))

	status, body := e.postStream(t, "/v1/messages", claudeStreamReq(t))
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (SSE already started, body %s)", status, body)
	}
	if !strings.Contains(body, `"error"`) {
		t.Fatalf("no error event relayed: %s", body)
	}
	if !strings.Contains(body, providerMessage) {
		t.Errorf("provider error message not relayed verbatim: %s", body)
	}
}
