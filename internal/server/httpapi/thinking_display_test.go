package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
)

// A client whose display request is "omitted" gets the answer's thinking
// block with EMPTY text (and the signature the target produced): the trace
// text stays with the proxy. Verified against the shipped CLI: an
// empty-text thinking block with a signature is accepted, answered and
// never retried.
func TestThinkingDisplay_OmittedKeepsTheBlockBlanksTheText(t *testing.T) {
	e := newClaudeEnv(t)
	e.mock.Enqueue(mockprovider.NewScript().SSEFrames(
		`data: {"id":"x","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"reasoning":"first"}}]}` + "\n\n" +
			`data: {"id":"x","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"content":"final"}}]}` + "\n\n" +
			`data: {"id":"x","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
			"data: [DONE]\n\n"))

	req := strings.Replace(claudeStreamReq(t), `"stream": true`,
		`"stream": true, "thinking": {"type": "enabled", "budget_tokens": 2048, "display": "omitted"}`, 1)
	status, body := e.postStream(t, "/v1/messages", req)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	if !strings.Contains(body, "thinking_delta") {
		t.Fatalf("no thinking delta (the block must stay, blank): %s", body)
	}
	for _, ev := range strings.Split(body, "\n\n") {
		if strings.Contains(ev, "thinking_delta") {
			d := sseEventData(body, "")
			_ = d
		}
	}
	// The model's trace text must never ride: the reasoning chunk ("first",
	// the model's own content here) text does not reach the client as
	// thinking text.
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, "thinking_delta") && strings.Contains(line, "first") {
			t.Errorf("a text-bearing thinking delta reached an omitted-display client: %s", line)
		}
	}
}

// "summarized" (and the protocol default) keep the trace text: the client
// asked to read it.
func TestThinkingDisplay_SummarizedKeepsTheText(t *testing.T) {
	e := newClaudeEnv(t)
	e.mock.Enqueue(mockprovider.NewScript().SSEFrames(
		`data: {"id":"x","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"reasoning":"thinking out loud"}}]}` + "\n\n" +
			`data: {"id":"x","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"content":"done"}}]}` + "\n\n" +
			`data: {"id":"x","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
			"data: [DONE]\n\n"))

	req := strings.Replace(claudeStreamReq(t), `"stream": true`,
		`"stream": true, "thinking": {"type": "enabled", "budget_tokens": 2048, "display": "summarized"}`, 1)
	status, body := e.postStream(t, "/v1/messages", req)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	if !strings.Contains(body, `"thinking":"thinking out loud"`) {
		t.Errorf("a summarized display lost the trace text: %s", body)
	}
}
