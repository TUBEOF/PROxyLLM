package httpapi

// Request-tracking metrics on the write path: TTFT/generation duration,
// stop reason, served model, cache-creation/reasoning/web-tool token counters,
// client tool-call count, and error class. Derived from the wire contracts
// (usage objects, stop_reason/finish_reason) and the failure classification
// table, never from implementation output.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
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
	if l.CacheCreationTokens == nil || *l.CacheCreationTokens != 0 ||
		l.WebSearchRequests == nil || *l.WebSearchRequests != 0 ||
		l.WebFetchRequests == nil || *l.WebFetchRequests != 0 {
		t.Errorf("recorded-zero token counters must be non-nil zeros: creation=%v web=%v/%v",
			l.CacheCreationTokens, l.WebSearchRequests, l.WebFetchRequests)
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
	if l.CacheCreationTokens == nil || *l.CacheCreationTokens != 0 {
		t.Errorf("cache_creation_tokens = %v, want recorded 0 (upstream reports no cache creation)", l.CacheCreationTokens)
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
