package httpapi

// A provider's additional names are alternative spellings of its model IDs,
// and the compat policy lookup must follow that hop the routing follows: a
// request sent BY an additional name through each surface reads the landed
// model row's policy, never the derived defaults. The distinguishing policy
// here is the row's capability DERIVED thinking handling — the row carries
// capabilities {"thinking":true}, so compatFor derives the
// map-to-reasoning-effort policy, while a request whose lookup misses the row
// takes the strip default — not a compat override. One test per surface —
// chat completions, Anthropic messages, Responses (HTTP and WebSocket), and
// the native Ollama chat — each pinning the visible wire effect: under the
// row's model policy the upstream receives the client's effort / mapped
// thinking, under the strip default it receives none.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/storage"
)

// additionalNameEnv assembles the environment one request-by-additional-name
// needs: the model routes under its main prefix ("main/gpt-5"), so "ax" is
// the additional name that resolves to it, and the landed row is
// thinking-capable — the capability that derives the map-to-reasoning-effort
// policy (no compat blob on the row: the policy is derived, not stored).
func additionalNameEnv(t *testing.T) *env {
	t.Helper()
	e := newEnvWithRules(t, routing.Rule{
		MatchModel: "main/gpt-5",
		Chain:      []string{"mock-main"},
		Priority:   100,
		Enabled:    true,
	})
	e.router.SetTagAliases(map[string]string{"ax": "main"})
	if err := e.store.PutModel(context.Background(), storage.Model{
		ID:           "main/gpt-5",
		ProviderID:   "mock-main",
		Name:         "main/gpt-5",
		Capabilities: json.RawMessage(`{"thinking":true}`),
	}); err != nil {
		t.Fatalf("seed model main/gpt-5: %v", err)
	}
	return e
}

// assertEffortUpstream asserts the mock upstream's request carried the
// client's effort, not the strip default's removal: mock-main dispatches on
// the OpenAI chat wire, where ir.ReasoningEffort is the reasoning_effort
// field — and that field is exactly the knob the two policies disagree on.
// The map-to-reasoning-effort policy preserves a client-set effort (and maps
// an Anthropic thinking budget onto it); the strip default clears
// ir.ReasoningEffort with the thinking parameter, so the upstream receives
// none.
func assertEffortUpstream(t *testing.T, e *env, what string) {
	t.Helper()
	reqs := e.mock.Requests()
	if len(reqs) != 1 {
		t.Fatalf("%s: upstream saw %d requests, want 1", what, len(reqs))
	}
	var upstream struct {
		ReasoningEffort string `json:"reasoning_effort"`
	}
	if err := json.Unmarshal([]byte(reqs[0].Body), &upstream); err != nil {
		t.Fatalf("%s: upstream body not chat-wire JSON: %v (%s)", what, err, reqs[0].Body)
	}
	if upstream.ReasoningEffort != "high" {
		t.Errorf("%s: upstream reasoning_effort = %q, want \"high\" (the additional-name spelling must read the landed row's capability-derived policy, not the strip default)", what, upstream.ReasoningEffort)
	}
}

func TestAdditionalName_ChatCompletionsAppliesTheModelPolicy(t *testing.T) {
	e := additionalNameEnv(t)
	e.mock.Enqueue(mockJSON(t, http.StatusOK, string(golden(t, "openai/chat-response.json"))))
	// reasoning_effort decodes straight into ir.ReasoningEffort on the chat
	// wire: the map-to-reasoning-effort policy lets it ride (no budget to
	// remap), the strip default removes it as a thinking request on the
	// reasoning wire.
	status, body := e.post(t, "/v1/chat/completions",
		`{"model":"ax/gpt-5","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	assertEffortUpstream(t, e, "chat completions")
}

func TestAdditionalName_AnthropicMessagesAppliesTheModelPolicy(t *testing.T) {
	e := additionalNameEnv(t)
	e.mock.Enqueue(mockJSON(t, http.StatusOK, string(golden(t, "openai/chat-response.json"))))
	// thinking{budget_tokens} is the messages wire's native thinking
	// parameter. Only the map-to-reasoning-effort policy turns the budget
	// into an upstream effort (8192 → "high", ir.EffortFromBudget's top
	// tier); the strip default removes the thinking parameter entirely, so
	// the effort the upstream sees distinguishes the policies.
	status, body := e.postAnthropic(t, "/v1/messages",
		`{"model":"ax/gpt-5","max_tokens":16384,"thinking":{"type":"enabled","budget_tokens":8192},"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	assertEffortUpstream(t, e, "anthropic messages")
}

func TestAdditionalName_ResponsesAppliesTheModelPolicy(t *testing.T) {
	e := additionalNameEnv(t)
	e.mock.Enqueue(mockJSON(t, http.StatusOK, string(golden(t, "openai/chat-response.json"))))
	// reasoning.effort is the Responses wire's native effort field and
	// decodes into ir.ReasoningEffort: it rides the map-to-reasoning-effort
	// policy and is removed by the strip default.
	status, body := e.post(t, "/v1/responses",
		`{"model":"ax/gpt-5","input":"hi","reasoning":{"effort":"high"}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	assertEffortUpstream(t, e, "responses")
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

	// reasoning.effort rides the WebSocket transport's response.create frame
	// the same way it rides the HTTP body: preserved by the landed row's
	// map-to-reasoning-effort policy, removed by the strip default.
	frame := `{"type":"response.create","model":"ax/gpt-5","input":"Hello","stream":true,"reasoning":{"effort":"high"}}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
		t.Fatalf("write create: %v", err)
	}
	events, responseID := readWSEvents(t, ctx, conn)
	if responseID == "" {
		t.Fatalf("response.created carried no id (events %d)", len(events))
	}
	assertEffortUpstream(t, e, "responses websocket")
}

// TestAdditionalName_OllamaChatAppliesTheModelPolicy pins the policy on the
// native Ollama chat surface. The Ollama wire carries think as a boolean or a
// level string, and both decode onto the IR Enabled flag with no budget
// (internal/translate/ollama: "decode stays qualitative") — so the
// capability-derived map policy has no budget to remap and the strip default
// removes the parameter, and BOTH dispatch the same upstream request: the
// upstream body cannot distinguish the policies here. The distinguishing
// observable is the policy's route_trace disposition in the request log: the
// strip default records thinking_handling=strip for every thinking request,
// while the landed row's map policy leaves no strip disposition behind.
func TestAdditionalName_OllamaChatAppliesTheModelPolicy(t *testing.T) {
	e := additionalNameEnv(t)
	e.mock.Enqueue(mockJSON(t, http.StatusOK, string(golden(t, "openai/chat-response.json"))))
	status, body := e.post(t, "/api/chat",
		`{"model":"ax/gpt-5","messages":[{"role":"user","content":"hi"}],"stream":false,"think":true}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	reqs := e.mock.Requests()
	if len(reqs) != 1 {
		t.Fatalf("upstream saw %d requests, want 1", len(reqs))
	}
	logs, err := e.store.ListRequestLogs(context.Background(), 1)
	if err != nil {
		t.Fatalf("request logs: %v", err)
	}
	if len(logs) != 1 {
		t.Fatalf("request log rows = %d, want 1", len(logs))
	}
	var trace struct {
		Events []struct {
			Type string `json:"type"`
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"events"`
	}
	if err := json.Unmarshal(logs[0].RouteTrace, &trace); err != nil {
		t.Fatalf("route trace not JSON: %v (%s)", err, logs[0].RouteTrace)
	}
	for _, ev := range trace.Events {
		if ev.Type == "compat_policy" && ev.From == "thinking_handling" {
			t.Errorf("route trace records the thinking disposition %+v — the additional-name spelling must pick up the landed row's capability-derived policy, not the strip default", ev)
		}
	}
}
