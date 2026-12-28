package httpapi

// Request-tracking metrics on the write path: TTFT/generation duration,
// stop reason, served model, cache-creation/reasoning/web-tool token counters,
// client tool-call count, and error class. Derived from the wire contracts
// (usage objects, stop_reason/finish_reason) and the failure classification
// table, never from implementation output.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/tubeof/proxyllm/internal/provider"
	provideranthropic "github.com/tubeof/proxyllm/internal/provider/anthropic"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func TestTracking_NonStreamingChatMetrics(t *testing.T) {
	e := newEnv(t)
	// Reasoning tokens are a documented completion_tokens_details member.
	body := strings.Replace(string(golden(t, "openai/chat-response.json")),
		`"reasoning_tokens": 0`, `"reasoning_tokens": 7`, 1)
	e.mock.Enqueue(mockJSON(t, http.StatusOK, body))
	status, resp := e.post(t, "/v1/chat/completions", string(golden(t, "openai/chat-request.json")))
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", status, resp)
	}
	logs := e.requestLogs(t)
	if len(logs) != 1 {
		t.Fatalf("logs = %d, want 1", len(logs))
	}
	l := logs[0]
	if l.StopReason == nil || *l.StopReason != "tool_use" {
		t.Errorf("stop_reason = %v, want tool_use (finish_reason tool_calls)", l.StopReason)
	}
	if l.ToolCalls == nil || *l.ToolCalls != 1 {
		t.Errorf("tool_calls = %v, want 1", l.ToolCalls)
	}
	if l.ServedModel == nil || *l.ServedModel != "gpt-5" {
		t.Errorf("served_model = %v, want gpt-5", l.ServedModel)
	}
	if l.ReasoningTokens == nil || *l.ReasoningTokens != 7 {
		t.Errorf("reasoning_tokens = %v, want 7", l.ReasoningTokens)
	}
	// Cache-creation, web-tool and reasoning counters the upstream did not
	// report stay NULL ("not recorded"), never a fabricated zero.
	if l.CacheCreationTokens != nil {
		t.Errorf("omitted cache_creation_tokens must be nil, got %d", *l.CacheCreationTokens)
	}
	if l.WebSearchRequests != nil || l.WebFetchRequests != nil {
		t.Errorf("omitted web counters must be nil, got %v/%v", l.WebSearchRequests, l.WebFetchRequests)
	}
	if l.UsageInputCacheScope != nil {
		t.Errorf("unknown test provider type must leave usage_input_cache_scope nil, got %v", *l.UsageInputCacheScope)
	}
	if l.TTFTMS != nil || l.GenerationMS != nil {
		t.Errorf("non-streaming rows record no TTFT/generation: %v/%v", l.TTFTMS, l.GenerationMS)
	}
	if l.ErrorClass != nil {
		t.Errorf("successful row error_class = %v, want nil", *l.ErrorClass)
	}
}

func TestTracking_NonStreamingAnthropicMetrics(t *testing.T) {
	e := newClaudeEnv(t)
	// The mock upstream speaks OpenAI chat wire, so the cross-surface path
	// translates finish_reason/tool_calls into the Anthropic answer.
	e.mock.Enqueue(mockJSON(t, http.StatusOK, string(golden(t, "openai/chat-response.json"))))
	status, resp := e.post(t, "/v1/messages", string(golden(t, "anthropic/message-request.json")))
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", status, resp)
	}
	logs := e.requestLogs(t)
	if len(logs) != 1 {
		t.Fatalf("logs = %d, want 1", len(logs))
	}
	l := logs[0]
	if l.StopReason == nil || *l.StopReason != "tool_use" || l.ToolCalls == nil || *l.ToolCalls != 1 {
		t.Errorf("stop/tool = %v/%v, want tool_use/1", l.StopReason, l.ToolCalls)
	}
	if l.CacheCreationTokens != nil {
		t.Errorf("cache_creation_tokens = %v, want nil (unknown/Chat wire does not report cache creation)", *l.CacheCreationTokens)
	}
}

func TestTracking_StreamingChatMetrics(t *testing.T) {
	e := newEnv(t)
	e.mock.Enqueue(mockSSE(t, string(golden(t, "openai/chat-stream.sse"))))
	status, body := e.postStream(t, "/v1/chat/completions", streamReq(t, string(golden(t, "openai/chat-request.json"))))
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", status, body)
	}
	logs := e.requestLogs(t)
	if len(logs) != 1 {
		t.Fatalf("logs = %d, want 1", len(logs))
	}
	l := logs[0]
	if l.TTFTMS == nil || l.GenerationMS == nil {
		t.Fatalf("stream must record ttft and generation: %v/%v", l.TTFTMS, l.GenerationMS)
	}
	if *l.TTFTMS+*l.GenerationMS != l.LatencyMS {
		t.Errorf("ttft+generation = %d, want latency %d", *l.TTFTMS+*l.GenerationMS, l.LatencyMS)
	}
	if l.StopReason == nil || *l.StopReason != "tool_use" {
		t.Errorf("stream stop_reason = %v, want tool_use", l.StopReason)
	}
	if l.ToolCalls == nil || *l.ToolCalls != 1 {
		t.Errorf("stream tool_calls = %v, want 1", l.ToolCalls)
	}
	if l.ServedModel == nil || *l.ServedModel != "gpt-5" {
		t.Errorf("served_model = %v, want gpt-5", l.ServedModel)
	}
	if l.ErrorClass != nil {
		t.Errorf("successful stream error_class = %v, want nil", *l.ErrorClass)
	}
}

func TestTracking_ErrorClassFromStatusAndTrace(t *testing.T) {
	t.Run("upstream classification", func(t *testing.T) {
		e := newEnv(t)
		e.mock.Enqueue(mockFail(t, http.StatusInternalServerError, string(golden(t, "openai/error.json"))))
		e.post(t, "/v1/chat/completions", string(golden(t, "openai/chat-request.json")))
		logs := e.requestLogs(t)
		if len(logs) != 1 {
			t.Fatalf("logs = %d, want 1", len(logs))
		}
		l := logs[0]
		// The trace's last failed event is the terminal attempt (the mock's
		// later retries answer a bare 500 after the first body-coded reply).
		if l.ErrorClass == nil || *l.ErrorClass != "server_error" {
			t.Errorf("error_class = %v, want server_error (terminal trace failure)", l.ErrorClass)
		}
		if l.ToolCalls != nil || l.TTFTMS != nil || l.CacheCreationTokens != nil {
			t.Errorf("failed request must not fabricate metrics: %+v", l)
		}
	})
	t.Run("unrouted model", func(t *testing.T) {
		e := newEnv(t)
		req := strings.Replace(string(golden(t, "openai/chat-request.json")), `"model": "gpt-5"`, `"model": "no-such-model"`, 1)
		status, _ := e.post(t, "/v1/chat/completions", req)
		if status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", status)
		}
		logs := e.requestLogs(t)
		if len(logs) != 1 || logs[0].ErrorClass == nil || *logs[0].ErrorClass != "client_error" {
			t.Errorf("unrouted error_class = %+v, want client_error", logs)
		}
		if logs[0].ServedModel != nil {
			t.Errorf("unrouted row served_model = %v, want nil", *logs[0].ServedModel)
		}
	})
	t.Run("mid-stream error", func(t *testing.T) {
		e := newEnv(t)
		frames := "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hi\"},\"finish_reason\":null}]}\n\n" +
			"data: {\"error\":{\"message\":\"stream cut\",\"type\":\"server_error\"}}\n\n"
		e.mock.Enqueue(mockprovider.NewScript().SSEFrames(frames))
		status, body := e.postStream(t, "/v1/chat/completions", streamReq(t, string(golden(t, "openai/chat-request.json"))))
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", status, body)
		}
		logs := e.requestLogs(t)
		if len(logs) != 1 {
			t.Fatalf("logs = %d, want 1", len(logs))
		}
		l := logs[0]
		if l.ErrorClass == nil || *l.ErrorClass != "stream_error" {
			t.Errorf("mid-stream error_class = %v, want stream_error", l.ErrorClass)
		}
		if l.TTFTMS == nil {
			t.Error("content before the mid-stream failure must record TTFT")
		}
	})
}

func waitForRequestLog(t *testing.T, e *env) storage.RequestLog {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		logs := e.requestLogs(t)
		if len(logs) > 0 {
			return logs[0]
		}
		if time.Now().After(deadline) {
			t.Fatal("no request log row was written")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTracking_StreamingParityAllSurfaces(t *testing.T) {
	stream := string(golden(t, "openai/chat-stream.sse"))
	t.Run("anthropic messages", func(t *testing.T) {
		e := newClaudeEnv(t)
		e.mock.Enqueue(mockSSE(t, stream))
		status, body := e.postStream(t, "/v1/messages", claudeStreamReq(t))
		if status != http.StatusOK {
			t.Fatalf("status = %d (%s)", status, body)
		}
		l := e.requestLogs(t)[0]
		if l.TTFTMS == nil || l.GenerationMS == nil {
			t.Errorf("messages stream ttft/gen = %v/%v", l.TTFTMS, l.GenerationMS)
		}
		if l.StopReason == nil || *l.StopReason != "tool_use" || l.ToolCalls == nil || *l.ToolCalls != 1 {
			t.Errorf("messages stop/tool = %v/%v", l.StopReason, l.ToolCalls)
		}
		if l.ServedModel == nil || *l.ServedModel != "claude-sonnet-5" {
			t.Errorf("messages served_model = %v", l.ServedModel)
		}
	})
	t.Run("responses http", func(t *testing.T) {
		e := newEnv(t)
		e.mock.Enqueue(mockSSE(t, stream))
		req := strings.Replace(string(golden(t, "openai/responses-request.json")), `"stream": false`, `"stream": true`, 1)
		status, body := e.postStream(t, "/v1/responses", req)
		if status != http.StatusOK {
			t.Fatalf("status = %d (%s)", status, body)
		}
		l := e.requestLogs(t)[0]
		if l.TTFTMS == nil || l.GenerationMS == nil || l.StopReason == nil || *l.StopReason != "tool_use" ||
			l.ToolCalls == nil || *l.ToolCalls != 1 {
			t.Errorf("responses stream metrics = %+v", l)
		}
	})
	t.Run("ollama", func(t *testing.T) {
		e := newEnv(t)
		e.mock.Enqueue(mockSSE(t, stream))
		status, body := e.postStream(t, "/api/chat", `{"model":"gpt-5","messages":[{"role":"user","content":"hi"}],"stream":true}`)
		if status != http.StatusOK {
			t.Fatalf("status = %d (%s)", status, body)
		}
		l := e.requestLogs(t)[0]
		if l.TTFTMS == nil || l.GenerationMS == nil || l.StopReason == nil || *l.StopReason != "tool_use" ||
			l.ToolCalls == nil || *l.ToolCalls != 1 {
			t.Errorf("ollama stream metrics = %+v", l)
		}
	})
	t.Run("responses websocket", func(t *testing.T) {
		e := newEnv(t)
		e.mock.Enqueue(mockSSE(t, stream))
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
		frame := `{"type":"response.create","model":"gpt-5","input":"Hello","stream":true}`
		if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
			t.Fatalf("write: %v", err)
		}
		readWSEvents(t, ctx, conn)
		l := waitForRequestLog(t, e)
		if l.TTFTMS == nil || l.GenerationMS == nil || l.StopReason == nil || *l.StopReason != "tool_use" ||
			l.ToolCalls == nil || *l.ToolCalls != 1 {
			t.Errorf("responses ws stream metrics = %+v", l)
		}
	})
}

func TestIsFirstContentEvent(t *testing.T) {
	cases := []struct {
		name string
		ev   irStreamEvent
		want bool
	}{
		{"empty text delta", irStreamEvent{typ: "delta", kind: "text", text: ""}, false},
		{"text delta", irStreamEvent{typ: "delta", kind: "text", text: "x"}, true},
		{"empty thinking delta", irStreamEvent{typ: "delta", kind: "thinking", text: ""}, false},
		{"thinking delta", irStreamEvent{typ: "delta", kind: "thinking", text: "t"}, true},
		{"empty tool input delta", irStreamEvent{typ: "delta", kind: "tool_input", partial: ""}, false},
		{"tool input delta", irStreamEvent{typ: "delta", kind: "tool_input", partial: "{}"}, true},
		{"empty text block start", irStreamEvent{typ: "block_start", part: "text"}, false},
		{"tool block start", irStreamEvent{typ: "block_start", part: "tool"}, true},
		{"server tool block start", irStreamEvent{typ: "block_start", part: "server_tool"}, true},
		{"message delta", irStreamEvent{typ: "message_delta"}, false},
		{"done", irStreamEvent{typ: "done"}, false},
	}
	for _, tc := range cases {
		ev := tc.ev.streamEvent()
		if got := isFirstContentEvent(ev); got != tc.want {
			t.Errorf("%s: isFirstContentEvent = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// irStreamEvent builds the tiny subset of ir.StreamEvent the classifier reads
// without importing ir into the table above twice.
type irStreamEvent struct {
	typ     string
	kind    string
	text    string
	partial string
	part    string
}

func (c irStreamEvent) streamEvent() ir.StreamEvent {
	ev := ir.StreamEvent{Type: ir.StreamEventType(c.typ)}
	switch c.typ {
	case "delta":
		ev.Delta = ir.DeltaPayload{Kind: ir.DeltaKind(c.kind), Text: c.text, PartialJSON: c.partial}
	case "block_start":
		switch c.part {
		case "text":
			ev.Part = ir.TextPart{}
		case "tool":
			ev.Part = ir.ToolCallPart{ID: "call"}
		case "server_tool":
			ev.Part = ir.ServerToolUsePart{ID: "srv", Name: "web_fetch"}
		}
	}
	return ev
}

func TestTracking_TTFTWithRealDelay(t *testing.T) {
	t.Run("header delay raises ttft", func(t *testing.T) {
		e := newEnv(t)
		e.mock.Enqueue(mockprovider.NewScript().
			WithholdHeaders(150 * time.Millisecond).
			SSEFrames(string(golden(t, "openai/chat-stream.sse"))))
		status, body := e.postStream(t, "/v1/chat/completions", streamReq(t, string(golden(t, "openai/chat-request.json"))))
		if status != http.StatusOK {
			t.Fatalf("status = %d (%s)", status, body)
		}
		l := e.requestLogs(t)[0]
		if l.TTFTMS == nil || *l.TTFTMS < 100 {
			t.Errorf("ttft = %v, want >= 100ms with a 150ms header delay", l.TTFTMS)
		}
		if l.GenerationMS == nil || *l.GenerationMS < 0 || *l.TTFTMS+*l.GenerationMS != l.LatencyMS {
			t.Errorf("ttft/gen/latency = %v/%v/%d", l.TTFTMS, l.GenerationMS, l.LatencyMS)
		}
	})
	t.Run("tail delay raises generation", func(t *testing.T) {
		e := newEnv(t)
		first := `data: {"id":"x","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"content":"Hi"}}]}` + "\n\n"
		tail := `data: {"id":"x","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
			`data: {"id":"x","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}` + "\n\n" + "data: [DONE]\n\n"
		e.mock.Enqueue(mockprovider.NewScript().
			SSEFrames(first).
			Delay(150 * time.Millisecond).
			SSEFrames(tail))
		status, body := e.postStream(t, "/v1/chat/completions", streamReq(t, string(golden(t, "openai/chat-request.json"))))
		if status != http.StatusOK {
			t.Fatalf("status = %d (%s)", status, body)
		}
		l := e.requestLogs(t)[0]
		if l.TTFTMS == nil || l.GenerationMS == nil {
			t.Fatalf("ttft/gen nil: %+v", l)
		}
		if *l.TTFTMS >= 100 {
			t.Errorf("ttft = %dms, want < 100ms (first content arrives immediately)", *l.TTFTMS)
		}
		if *l.GenerationMS < 100 {
			t.Errorf("generation = %dms, want >= 100ms for the 150ms tail delay", *l.GenerationMS)
		}
	})
}

func TestTracking_UsageNormalizationRecordedOnWrite(t *testing.T) {
	cases := []struct {
		providerType string
		wantScope    string
	}{
		{"custom-openai", storage.InputCacheInclusiveRead},
		{"ollama-native", storage.InputCacheInclusiveRead},
		{"codex-oauth", storage.InputCacheInclusiveReadWrite},
		{"anthropic", storage.InputCacheExclusive},
	}
	for _, tc := range cases {
		t.Run(tc.providerType, func(t *testing.T) {
			mock2 := mockprovider.New(t)
			caps := provider.Capabilities{Streaming: true, Tools: true}
			e := newEnvFull(t, nil, 0, []provider.Provider{mock2.Provider("acc-wire", caps)},
				routing.Rule{MatchModel: "gpt-5", Chain: []string{"acc-wire"}, Priority: 100, Enabled: true})
			if err := e.store.EnsureProvider(context.Background(), "acc-wire", tc.providerType, "Acc Wire"); err != nil {
				t.Fatal(err)
			}
			mock2.Enqueue(mockJSON(t, http.StatusOK, string(golden(t, "openai/chat-response.json"))))
			status, body := e.post(t, "/v1/chat/completions", string(golden(t, "openai/chat-request.json")))
			if status != http.StatusOK {
				t.Fatalf("status = %d (%s)", status, body)
			}
			l := waitForRequestLog(t, e)
			if l.UsageInputCacheScope == nil || *l.UsageInputCacheScope != tc.wantScope {
				t.Errorf("stored scope = %v, want %q", l.UsageInputCacheScope, tc.wantScope)
			}
		})
	}
}

func TestTracking_OllamaAndResponsesWSMidStreamErrorClass(t *testing.T) {
	frames := "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hi\"}}]}\n\n" +
		"data: {\"error\":{\"message\":\"stream cut\",\"type\":\"server_error\"}}\n\n"
	t.Run("ollama", func(t *testing.T) {
		e := newEnv(t)
		e.mock.Enqueue(mockprovider.NewScript().SSEFrames(frames))
		status, body := e.postStream(t, "/api/chat", `{"model":"gpt-5","messages":[{"role":"user","content":"hi"}],"stream":true}`)
		if status != http.StatusOK {
			t.Fatalf("status = %d (%s)", status, body)
		}
		l := waitForRequestLog(t, e)
		if l.ErrorClass == nil || *l.ErrorClass != "stream_error" {
			t.Errorf("ollama mid-stream error_class = %v, want stream_error (trace %s)", l.ErrorClass, l.RouteTrace)
		}
		if l.TTFTMS == nil {
			t.Error("ollama mid-stream failure after content must record TTFT")
		}
	})
	t.Run("responses websocket", func(t *testing.T) {
		e := newEnv(t)
		e.mock.Enqueue(mockprovider.NewScript().SSEFrames(frames))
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
		frame := `{"type":"response.create","model":"gpt-5","input":"Hello","stream":true}`
		if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
			t.Fatalf("write: %v", err)
		}
		// Read until the turn ends (response.failed after the error frame).
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("read before turn end: %v", err)
			}
			var ev struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(data, &ev) == nil && ev.Type == "response.failed" {
				break
			}
		}
		l := waitForRequestLog(t, e)
		if l.ErrorClass == nil || *l.ErrorClass != "stream_error" {
			t.Errorf("ws mid-stream error_class = %v, want stream_error (trace %s)", l.ErrorClass, l.RouteTrace)
		}
	})
}

func TestTracking_FailoverThenMidStreamAndAbandonment(t *testing.T) {
	caps := provider.Capabilities{Streaming: true, Tools: true}
	newFailoverEnv := func(t *testing.T) (*env, *mockprovider.Server) {
		t.Helper()
		mock2 := mockprovider.New(t)
		e := newEnvFull(t, nil, 0, []provider.Provider{mock2.Provider("mock-second", caps)},
			routing.Rule{MatchModel: "gpt-5", Chain: []string{"mock-main", "mock-second"}, Priority: 100, Enabled: true})
		if err := e.store.EnsureProvider(context.Background(), "mock-second", "custom-openai", "Second"); err != nil {
			t.Fatal(err)
		}
		// insufficient_quota fails over immediately (no same-provider retry).
		e.mock.Enqueue(mockFail(t, http.StatusPaymentRequired,
			`{"error":{"message":"quota exhausted","type":"insufficient_quota","code":"insufficient_quota"}}`))
		return e, mock2
	}
	t.Run("failover then mid-stream error", func(t *testing.T) {
		e, mock2 := newFailoverEnv(t)
		frames := "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hi\"}}]}\n\n" +
			"data: {\"error\":{\"message\":\"stream cut\",\"type\":\"server_error\"}}\n\n"
		mock2.Enqueue(mockprovider.NewScript().SSEFrames(frames))
		status, body := e.postStream(t, "/v1/chat/completions", streamReq(t, string(golden(t, "openai/chat-request.json"))))
		if status != http.StatusOK {
			t.Fatalf("status = %d (%s)", status, body)
		}
		l := waitForRequestLog(t, e)
		if l.ErrorClass == nil || *l.ErrorClass != "stream_error" {
			t.Errorf("error_class = %v, want stream_error despite earlier failover (trace %s)", l.ErrorClass, l.RouteTrace)
		}
		if !strings.Contains(string(l.RouteTrace), "insufficient_quota") ||
			!strings.Contains(string(l.RouteTrace), "stream_error") {
			t.Errorf("trace missing failover or stream_error event: %s", l.RouteTrace)
		}
	})
	t.Run("failover then abandoned", func(t *testing.T) {
		e, mock2 := newFailoverEnv(t)
		mock2.Enqueue(mockprovider.NewScript().
			Chunk(`{"id":"c1","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"content":"hello"}}]}`).
			Delay(1500 * time.Millisecond).
			Chunk(`{"id":"c2","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`))
		body := `{"model":"gpt-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		ctx, cancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.srv.URL+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+e.key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		buf := make([]byte, 64)
		if _, err := resp.Body.Read(buf); err != nil {
			t.Fatalf("first event read: %v", err)
		}
		cancel()
		_ = resp.Body.Close()
		l := waitForRequestLog(t, e)
		if l.Status != statusClientClosedRequest {
			t.Errorf("status = %d, want %d", l.Status, statusClientClosedRequest)
		}
		if l.ErrorClass == nil || *l.ErrorClass != "client_abort" {
			t.Errorf("error_class = %v, want client_abort despite earlier failover (trace %s)", l.ErrorClass, l.RouteTrace)
		}
	})
}

func TestTracking_TerminalErrorClassPrecedence(t *testing.T) {
	events := []routing.Event{
		{Type: routing.EventAttempt, ProviderID: "a"},
		{Type: routing.EventFailed, ProviderID: "a", Class: routing.ClassRateLimit, FailurePosition: routing.PreStream},
		{Type: routing.EventFailover, From: "a", To: "b"},
		{Type: routing.EventAttempt, ProviderID: "b"},
	}
	// Abandonment wins over an earlier failover failure.
	if c := terminalErrorClass(statusClientClosedRequest, "The client closed the request before an answer was complete.", events, false); c == nil || *c != "client_abort" {
		t.Errorf("499 class = %v, want client_abort", c)
	}
	if c := terminalErrorClass(http.StatusGatewayTimeout, "The request exceeded the time allowed for it.", events, true); c == nil || *c != "client_abort" {
		t.Errorf("504 abandonment class = %v, want client_abort", c)
	}
	// A non-terminal earlier failed attempt must not leak through when the
	// trace's last event is not a failed event.
	if c := terminalErrorClass(http.StatusBadGateway, "gateway failed", events, false); c == nil || *c != "server_error" {
		t.Errorf("stale failure class = %v, want status fallback server_error", c)
	}
	// A terminal failed event supplies its class.
	terminal := append(append([]routing.Event{}, events...),
		routing.Event{Type: routing.EventFailed, ProviderID: "b", Class: routing.ClassRateLimit, FailurePosition: routing.PreStream})
	if c := terminalErrorClass(http.StatusTooManyRequests, "rate limited", terminal, false); c == nil || *c != "rate_limit" {
		t.Errorf("terminal failure class = %v, want rate_limit", c)
	}
	// A mid-stream failure wins as stream_error even after an earlier failover.
	mid := append(append([]routing.Event{}, terminal...),
		routing.Event{Type: routing.EventFailed, ProviderID: "b", Class: routing.ClassStreamError, FailurePosition: routing.MidStream})
	if c := terminalErrorClass(http.StatusOK, "stream cut", mid, false); c == nil || *c != "stream_error" {
		t.Errorf("mid-stream class = %v, want stream_error", c)
	}
	if c := terminalErrorClass(http.StatusNotFound, "", nil, false); c == nil || *c != "client_error" {
		t.Errorf("404 fallback class = %v, want client_error", c)
	}
	// A 504 without the abandonment marker is an upstream/gateway failure,
	// not a client abort merely because its text mentions time.
	if c := terminalErrorClass(http.StatusGatewayTimeout, "The request exceeded the time allowed for it.", nil, false); c == nil || *c != "server_error" {
		t.Errorf("non-abandoned 504 class = %v, want server_error", c)
	}
}

func chatResponseWithoutDetails(t *testing.T) string {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(golden(t, "openai/chat-response.json"), &obj); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	usage, _ := obj["usage"].(map[string]any)
	delete(usage, "completion_tokens_details")
	delete(usage, "prompt_tokens_details")
	out, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestTracking_OptionalCounterPresenceAcrossSurfaces(t *testing.T) {
	t.Run("chat explicit zero reasoning", func(t *testing.T) {
		e := newEnv(t)
		e.mock.Enqueue(mockJSON(t, http.StatusOK, string(golden(t, "openai/chat-response.json"))))
		if status, body := e.post(t, "/v1/chat/completions", string(golden(t, "openai/chat-request.json"))); status != http.StatusOK {
			t.Fatalf("status = %d (%s)", status, body)
		}
		l := e.requestLogs(t)[0]
		// The fixture carries completion_tokens_details.reasoning_tokens: 0.
		if l.ReasoningTokens == nil || *l.ReasoningTokens != 0 {
			t.Errorf("reasoning_tokens = %v, want recorded 0", l.ReasoningTokens)
		}
		if l.CacheCreationTokens != nil || l.WebSearchRequests != nil || l.WebFetchRequests != nil {
			t.Errorf("chat wire must leave unreported cache/web counters nil: %+v", l)
		}
	})
	t.Run("chat omitted optional counters", func(t *testing.T) {
		e := newEnv(t)
		e.mock.Enqueue(mockJSON(t, http.StatusOK, chatResponseWithoutDetails(t)))
		if status, body := e.post(t, "/v1/chat/completions", string(golden(t, "openai/chat-request.json"))); status != http.StatusOK {
			t.Fatalf("status = %d (%s)", status, body)
		}
		l := e.requestLogs(t)[0]
		if l.ReasoningTokens != nil || l.CacheCreationTokens != nil ||
			l.WebSearchRequests != nil || l.WebFetchRequests != nil {
			t.Errorf("omitted chat counters must be nil: reasoning=%v cc=%v web=%v/%v",
				l.ReasoningTokens, l.CacheCreationTokens, l.WebSearchRequests, l.WebFetchRequests)
		}
	})
	t.Run("ollama omitted optional counters", func(t *testing.T) {
		e := newEnv(t)
		e.mock.Enqueue(mockJSON(t, http.StatusOK, chatResponseWithoutDetails(t)))
		if status, body := e.post(t, "/api/chat", `{"model":"gpt-5","messages":[{"role":"user","content":"hi"}],"stream":false}`); status != http.StatusOK {
			t.Fatalf("status = %d (%s)", status, body)
		}
		l := e.requestLogs(t)[0]
		if l.ReasoningTokens != nil || l.CacheCreationTokens != nil ||
			l.WebSearchRequests != nil || l.WebFetchRequests != nil {
			t.Errorf("omitted ollama counters must be nil: reasoning=%v cc=%v web=%v/%v",
				l.ReasoningTokens, l.CacheCreationTokens, l.WebSearchRequests, l.WebFetchRequests)
		}
	})
	runAnthropicWire := func(t *testing.T, upstreamBody string) storage.RequestLog {
		t.Helper()
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(upstreamBody))
		}))
		t.Cleanup(upstream.Close)
		e := newEnvFull(t, nil, 0, []provider.Provider{
			provideranthropic.New("acc-anth-wire", upstream.URL, "sim-key", provider.Capabilities{
				Streaming: true, Tools: true, Thinking: true,
			}),
		}, routing.Rule{MatchModel: "claude-sonnet-4-6", Chain: []string{"acc-anth-wire"}, Priority: 100, Enabled: true})
		if err := e.store.EnsureProvider(context.Background(), "acc-anth-wire", "anthropic", "Anthropic Wire"); err != nil {
			t.Fatal(err)
		}
		body := `{"model":"claude-sonnet-4-6","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
		status, resp := e.postAnthropic(t, "/v1/messages", body)
		if status != http.StatusOK {
			t.Fatalf("status = %d (%s)", status, resp)
		}
		return waitForRequestLog(t, e)
	}
	t.Run("anthropic explicit zero details", func(t *testing.T) {
		l := runAnthropicWire(t, `{"id":"m","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],
			"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1,
			"cache_creation_input_tokens":0,"cache_read_input_tokens":0,
			"output_tokens_details":{"thinking_tokens":0},
			"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0}}}`)
		if l.CacheCreationTokens == nil || *l.CacheCreationTokens != 0 {
			t.Errorf("cache_creation_tokens = %v, want recorded 0", l.CacheCreationTokens)
		}
		if l.ReasoningTokens == nil || *l.ReasoningTokens != 0 {
			t.Errorf("reasoning_tokens = %v, want recorded 0", l.ReasoningTokens)
		}
		if l.WebSearchRequests == nil || *l.WebSearchRequests != 0 ||
			l.WebFetchRequests == nil || *l.WebFetchRequests != 0 {
			t.Errorf("web counters = %v/%v, want recorded 0/0", l.WebSearchRequests, l.WebFetchRequests)
		}
		if l.UsageInputCacheScope == nil || *l.UsageInputCacheScope != storage.InputCacheExclusive {
			t.Errorf("scope = %v, want exclusive", l.UsageInputCacheScope)
		}
	})
	t.Run("anthropic omitted optional counters", func(t *testing.T) {
		l := runAnthropicWire(t, `{"id":"m","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],
			"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
		if l.CacheCreationTokens != nil || l.ReasoningTokens != nil ||
			l.WebSearchRequests != nil || l.WebFetchRequests != nil {
			t.Errorf("omitted anthropic counters must be nil: cc=%v reasoning=%v web=%v/%v",
				l.CacheCreationTokens, l.ReasoningTokens, l.WebSearchRequests, l.WebFetchRequests)
		}
	})
}

type trackingEmulator struct{}

func (trackingEmulator) Search(context.Context, string, ir.ServerToolConfig) ([]ir.WebSearchResultItem, error) {
	return []ir.WebSearchResultItem{{URL: "https://example.com/page", Title: "Example Page"}}, nil
}

func (trackingEmulator) Fetch(_ context.Context, url string, _ ir.ServerToolConfig) (*ir.WebFetchContent, error) {
	return &ir.WebFetchContent{URL: url, Title: "Example", Source: "text", MediaType: "text/plain", Data: "example body"}, nil
}

// Emulated web tool counters are produced inside the routing loop, not by a
// decoder: presence flags must be set on those increments (and survive
// addUsage/mergeUsage) so logs and stats store the counts and tool filters
// match. An upstream explicit-zero reasoning counter must also survive the
// cross-round aggregation.
func TestTracking_EmulatedWebToolCountersReachLogsAndStats(t *testing.T) {
	callJSON := func(id, name, args string) string {
		return `{"id":"` + id + `","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_` + name + `","type":"function","function":{"name":"` + name + `","arguments":` + strconvQuoteJSON(args) + `}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7,"completion_tokens_details":{"reasoning_tokens":0}}}`
	}
	answerJSON := `{"id":"r2","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":9,"total_tokens":17}}`

	statsFor := func(t *testing.T, e *env, log storage.RequestLog, tool string) storage.StatsResult {
		t.Helper()
		res, err := e.store.QueryStats(context.Background(), storage.RequestLogFilter{
			Since: log.Timestamp - 10, Until: log.Timestamp + 10, Tool: tool,
		}, storage.StatsBucketHour, 10, 0)
		if err != nil {
			t.Fatalf("QueryStats(tool=%s): %v", tool, err)
		}
		return res
	}

	t.Run("emulated web_search", func(t *testing.T) {
		e := newAliasWebToolEnv(t)
		e.exec.SetEmulator(trackingEmulator{})
		e.mock.Enqueue(mockJSON(t, http.StatusOK, callJSON("r1", "web_search", `{"query":"go"}`)),
			mockJSON(t, http.StatusOK, answerJSON))
		req := `{"model":"ollama-cloud/m","input":"search for go","stream":false,"tools":[{"type":"web_search"}]}`
		status, body := e.post(t, "/v1/responses", req)
		if status != http.StatusOK {
			t.Fatalf("status = %d (%s)", status, body)
		}
		l := waitForRequestLog(t, e)
		if l.WebSearchRequests == nil || *l.WebSearchRequests != 1 {
			t.Fatalf("log web_search_requests = %v, want recorded 1", l.WebSearchRequests)
		}
		if l.WebFetchRequests != nil {
			t.Errorf("log web_fetch_requests = %v, want nil (never reported)", *l.WebFetchRequests)
		}
		if l.ReasoningTokens == nil || *l.ReasoningTokens != 0 {
			t.Errorf("log reasoning_tokens = %v, want explicit zero carried through emulation", l.ReasoningTokens)
		}
		res := statsFor(t, e, l, "web_search")
		if res.Totals.Requests != 1 || res.Totals.Tokens.WebSearchRequests == nil ||
			*res.Totals.Tokens.WebSearchRequests != 1 ||
			res.Totals.Tokens.WebFetchRequests != nil ||
			res.Totals.Tokens.ReasoningTokens == nil || *res.Totals.Tokens.ReasoningTokens != 0 {
			t.Errorf("stats web_search = %+v", res.Totals)
		}
		if other := statsFor(t, e, l, "web_fetch"); other.Totals.Requests != 0 {
			t.Errorf("web_fetch filter matched %d requests, want 0", other.Totals.Requests)
		}
		if any := statsFor(t, e, l, "any"); any.Totals.Requests != 1 {
			t.Errorf("any-tool filter matched %d requests, want 1", any.Totals.Requests)
		}
	})

	t.Run("emulated web_fetch", func(t *testing.T) {
		e := newAliasWebToolEnv(t)
		e.exec.SetEmulator(trackingEmulator{})
		e.mock.Enqueue(mockJSON(t, http.StatusOK, callJSON("f1", "web_fetch", `{"url":"https://example.com"}`)),
			mockJSON(t, http.StatusOK, answerJSON))
		status, body := e.post(t, "/v1/messages", webFetchRequest)
		if status != http.StatusOK {
			t.Fatalf("status = %d (%s)", status, body)
		}
		l := waitForRequestLog(t, e)
		if l.WebFetchRequests == nil || *l.WebFetchRequests != 1 {
			t.Fatalf("log web_fetch_requests = %v, want recorded 1", l.WebFetchRequests)
		}
		if l.WebSearchRequests != nil {
			t.Errorf("log web_search_requests = %v, want nil (never reported)", *l.WebSearchRequests)
		}
		res := statsFor(t, e, l, "web_fetch")
		if res.Totals.Requests != 1 || res.Totals.Tokens.WebFetchRequests == nil ||
			*res.Totals.Tokens.WebFetchRequests != 1 ||
			res.Totals.Tokens.WebSearchRequests != nil {
			t.Errorf("stats web_fetch = %+v", res.Totals)
		}
		if other := statsFor(t, e, l, "web_search"); other.Totals.Requests != 0 {
			t.Errorf("web_search filter matched %d requests, want 0", other.Totals.Requests)
		}
	})
}

func strconvQuoteJSON(s string) string { return strconv.Quote(s) }
