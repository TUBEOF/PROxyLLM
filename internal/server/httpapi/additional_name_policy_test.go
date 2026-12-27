package httpapi

// A provider's additional names are alternative spellings of its model IDs,
// and the compat policy lookup must follow that hop the routing follows: a
// request sent BY an additional name through each surface reads the landed
// model row's policy, never the derived defaults. One test per surface —
// chat completions, Anthropic messages, Responses (HTTP and WebSocket), and
// the native Ollama chat — each pinning the same visible wire effect: the
// row's max_tokens_clamp caps what reaches the upstream.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/tubeof/proxyllm/internal/routing"
)

// additionalNameEnv assembles the environment one request-by-additional-name
// needs: the model routes under its main prefix ("main/gpt-5"), so "ax" is
// the additional name that resolves to it, and the landed row carries one
// distinguishing policy — max_tokens_clamp 1024.
func additionalNameEnv(t *testing.T) *env {
	t.Helper()
	e := newEnvWithRules(t, routing.Rule{
		MatchModel: "main/gpt-5",
		Chain:      []string{"mock-main"},
		Priority:   100,
		Enabled:    true,
	})
	e.router.SetTagAliases(map[string]string{"ax": "main"})
	e.seedModel(t, "main/gpt-5", json.RawMessage(`{"max_tokens_clamp":1024}`))
	return e
}

// assertClampedUpstream asserts the mock upstream's request carried the
// row's clamp, not the client-typed 4096.
func assertClampedUpstream(t *testing.T, e *env, what string) {
	t.Helper()
	reqs := e.mock.Requests()
	if len(reqs) != 1 {
		t.Fatalf("%s: upstream saw %d requests, want 1", what, len(reqs))
	}
	var upstream struct {
		MaxCompletionTokens int `json:"max_completion_tokens"`
	}
	if err := json.Unmarshal([]byte(reqs[0].Body), &upstream); err != nil {
		t.Fatalf("%s: upstream body not chat-wire JSON: %v (%s)", what, err, reqs[0].Body)
	}
	if upstream.MaxCompletionTokens != 1024 {
		t.Errorf("%s: upstream max_completion_tokens = %d, want 1024 (the additional-name spelling must read the landed row's clamp, not the defaults)", what, upstream.MaxCompletionTokens)
	}
}

func TestAdditionalName_ChatCompletionsAppliesTheModelPolicy(t *testing.T) {
	e := additionalNameEnv(t)
	e.mock.Enqueue(mockJSON(t, http.StatusOK, string(golden(t, "openai/chat-response.json"))))
	status, body := e.post(t, "/v1/chat/completions",
		`{"model":"ax/gpt-5","messages":[{"role":"user","content":"hi"}],"max_completion_tokens":4096}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	assertClampedUpstream(t, e, "chat completions")
}

func TestAdditionalName_AnthropicMessagesAppliesTheModelPolicy(t *testing.T) {
	e := additionalNameEnv(t)
	e.mock.Enqueue(mockJSON(t, http.StatusOK, string(golden(t, "openai/chat-response.json"))))
	status, body := e.postAnthropic(t, "/v1/messages",
		`{"model":"ax/gpt-5","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	assertClampedUpstream(t, e, "anthropic messages")
}

func TestAdditionalName_ResponsesAppliesTheModelPolicy(t *testing.T) {
	e := additionalNameEnv(t)
	e.mock.Enqueue(mockJSON(t, http.StatusOK, string(golden(t, "openai/chat-response.json"))))
	status, body := e.post(t, "/v1/responses",
		`{"model":"ax/gpt-5","input":"hi","max_output_tokens":4096}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	assertClampedUpstream(t, e, "responses")
}

func TestAdditionalName_ResponsesWebSocketAppliesTheModelPolicy(t *testing.T) {
	e := additionalNameEnv(t)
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

	frame := `{"type":"response.create","model":"ax/gpt-5","input":"Hello","stream":true,"max_output_tokens":4096}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
		t.Fatalf("write create: %v", err)
	}
	if _, responseID := readWSEvents(t, ctx, conn); responseID != "" {
		// The turn ended; the upstream check below is what the test pins.
	}
	assertClampedUpstream(t, e, "responses websocket")
}

func TestAdditionalName_OllamaChatAppliesTheModelPolicy(t *testing.T) {
	e := additionalNameEnv(t)
	e.mock.Enqueue(mockJSON(t, http.StatusOK, string(golden(t, "openai/chat-response.json"))))
	status, body := e.post(t, "/api/chat",
		`{"model":"ax/gpt-5","messages":[{"role":"user","content":"hi"}],"stream":false,"options":{"num_predict":4096}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	assertClampedUpstream(t, e, "ollama chat")
}
