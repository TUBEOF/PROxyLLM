package httpapi

// Incremental thinking on the Anthropic client surface: reasoning chunks from
// an OpenAI-compatible upstream reach the client as separate thinking_delta
// events with real pacing between them, not as one block flushed at the end.
// Anthropic's streaming reference defines thinking_delta as incremental —
// successive thinking values concatenate — inside a block opened by
// content_block_start and closed by content_block_stop
// (https://platform.claude.com/docs/en/build-with-claude/streaming, accessed
// 2026-12-27).

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
)

func reasoningFrame(text string) string {
	return `{"id":"x","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"reasoning":"` + text + `"}}]}`
}

func TestStreamThinking_MultipleThinkingDeltasWithTiming(t *testing.T) {
	const gap = 80 * time.Millisecond
	e := newClaudeEnv(t)
	e.mock.Enqueue(mockprovider.NewScript().
		Chunk(`{"id":"x","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"role":"assistant"}}]}`).
		Chunk(reasoningFrame("Let")).
		Delay(gap).
		Chunk(reasoningFrame(" me")).
		Delay(gap).
		Chunk(reasoningFrame(" think")).
		Delay(gap).
		Chunk(`{"id":"x","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`).
		Chunk("[DONE]"))

	req := strings.Replace(claudeStreamReq(t), `"stream": true`,
		`"stream": true, "thinking": {"type": "enabled", "budget_tokens": 2048}`, 1)
	resp, start := e.openTimed(t, context.Background(), "/v1/messages", req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	defer func() { _ = resp.Body.Close() }()
	chunks, raw := readTimedBody(t, resp, start)

	if n := strings.Count(raw, `"type":"thinking_delta"`); n != 3 {
		t.Fatalf("thinking_delta events = %d, want 3 (one per reasoning chunk): %s", n, raw)
	}
	// Successive deltas concatenate to the upstream trace, in order.
	var thinking strings.Builder
	for _, part := range strings.Split(raw, "data: ") {
		if !strings.Contains(part, `"type":"thinking_delta"`) {
			continue
		}
		switch {
		case strings.Contains(part, `"thinking":"Let"`):
			thinking.WriteString("Let")
		case strings.Contains(part, `"thinking":" me"`):
			thinking.WriteString(" me")
		case strings.Contains(part, `"thinking":" think"`):
			thinking.WriteString(" think")
		default:
			t.Errorf("unexpected thinking_delta payload: %s", part)
		}
	}
	if thinking.String() != "Let me think" {
		t.Errorf("thinking text = %q, want %q", thinking.String(), "Let me think")
	}
	times := patternTimes(chunks, `"type":"thinking_delta"`)
	if len(times) != 3 {
		t.Fatalf("recorded thinking_delta times = %d, want 3", len(times))
	}
	for i := 1; i < len(times); i++ {
		if d := times[i] - times[i-1]; d < gap/2 {
			t.Errorf("thinking_delta gap %d = %v, want >= %v (streamed as the upstream paced them)", i, d, gap/2)
		}
	}
	if strings.Contains(raw, `"type":"text_delta"`) {
		t.Errorf("thinking-only stream leaked a text delta: %s", raw)
	}
	if !strings.HasSuffix(raw, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n") {
		t.Errorf("stream does not end with message_stop: %s", raw)
	}
}
