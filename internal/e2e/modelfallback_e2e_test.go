package e2e

// Linked per-model fallback acceptance: the routed provider's chain is
// exhausted with 429s and the operator-linked model on a second provider
// answers. The client keeps the requested model name in the response, and
// the stored route_trace records the model_fallback switch.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"

	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
)

// TestModelFallback_SecondProviderAnswers drives one chat completion through
// the assembled proxy: the rule chain names mock-main, which rejects all
// three same-provider attempts with 429, then the stored link moves the
// request to mock-alt with the target row's wire name. The response echoes
// the requested model, never the target's.
func TestModelFallback_SecondProviderAnswers(t *testing.T) {
	ctx := context.Background()
	main, alt := mockprovider.New(t), mockprovider.New(t)
	e := newEnvWithUpstreams(t,
		[]routing.Rule{{MatchModel: "src-model", Chain: []string{"mock-main"}, Priority: 100, Enabled: true}},
		mockUpstream{id: "mock-main", mock: main},
		mockUpstream{id: "mock-alt", mock: alt},
	)

	// The source row's wire name equals its ID; the target row's differs, so
	// the dispatch proves the row's name is used, not the stored model ID.
	for _, m := range []storage.Model{
		{ID: "src-model", ProviderID: "mock-main", Name: "src-model"},
		{ID: "target-model", ProviderID: "mock-alt", Name: "target-wire"},
	} {
		if err := e.store.PutModel(ctx, m); err != nil {
			t.Fatalf("seed model %s: %v", m.ID, err)
		}
	}
	e.putModelFallbacks(t, "src-model", []string{"target-model"})

	// 429 is a same-provider retry class: the default budget is three
	// attempts before the chain counts as exhausted.
	for i := 0; i < 3; i++ {
		main.Enqueue(mockJSON(t, 429, string(golden(t, "openai/error.json"))))
	}
	alt.Enqueue(mockJSON(t, 200, chatResponseBody(t)))

	cc, err := e.openai.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
		Model:    "src-model",
		Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("What's the weather in Paris?")},
	})
	if err != nil {
		t.Fatalf("chat completion: %v", err)
	}
	if cc.Model != "src-model" {
		t.Errorf("response model = %q, want the requested src-model (the target's name must never reach the client)", cc.Model)
	}
	if len(cc.Choices) != 1 || cc.Choices[0].Message.Content != "I'll check the weather for you." {
		t.Fatalf("answer = %+v, want the linked model's golden reply", cc.Choices)
	}

	// The routed provider was asked first and spent its retry budget on the
	// requested model; the answering provider saw the target row's wire name.
	first := main.Requests()
	if len(first) != 3 {
		t.Errorf("routed provider requests = %d, want the 1+2 retry budget", len(first))
	}
	for _, r := range first {
		if got := requestModel(t, r.Body); got != "src-model" {
			t.Errorf("routed provider received model %q, want src-model", got)
		}
	}
	second := alt.Requests()
	if len(second) != 1 {
		t.Fatalf("fallback provider requests = %d, want exactly 1", len(second))
	}
	if got := requestModel(t, second[0].Body); got != "target-wire" {
		t.Errorf("fallback provider received model %q, want the target row's wire name target-wire", got)
	}

	row := waitForRequestLog(t, e)
	if row.Status != 200 {
		t.Errorf("request log status = %d, want 200", row.Status)
	}
	if row.Model != "src-model" {
		t.Errorf("request log model = %q, want the client-requested src-model", row.Model)
	}
	if row.ProviderID != "mock-alt" {
		t.Errorf("request log provider = %q, want the answering mock-alt", row.ProviderID)
	}
	if !traceModelFallback(t, row.RouteTrace, "src-model", "target-model") {
		t.Errorf("route_trace = %s, want a model_fallback event src-model → target-model", row.RouteTrace)
	}
}

// requestModel decodes the model field of one recorded upstream body.
func requestModel(t *testing.T, body string) string {
	t.Helper()
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal([]byte(body), &probe); err != nil {
		t.Fatalf("upstream body is not JSON: %v (%s)", err, body)
	}
	return probe.Model
}

// waitForRequestLog returns the stored row the request path writes after the
// response has already reached the client.
func waitForRequestLog(t *testing.T, e *env) storage.RequestLog {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if logs := e.requestLogs(t); len(logs) > 0 {
			return logs[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no request_logs row written")
	return storage.RequestLog{}
}

// traceModelFallback reports whether the route_trace records the source →
// target model switch.
func traceModelFallback(t *testing.T, raw json.RawMessage, from, to string) bool {
	t.Helper()
	var trace struct {
		Events []struct {
			Type string `json:"type"`
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"events"`
	}
	if err := json.Unmarshal(raw, &trace); err != nil {
		t.Fatalf("route_trace not JSON: %v (%s)", err, raw)
	}
	for _, ev := range trace.Events {
		if ev.Type == "model_fallback" && ev.From == from && ev.To == to {
			return true
		}
	}
	return false
}
