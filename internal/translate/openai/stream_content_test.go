// Chat stream edge cases derived from the streaming reference
// (developers.openai.com/api/docs/guides/streaming, accessed 2026-12-06):
// a choice delta is one object whose `content` and `tool_calls` are
// independent members — a chunk may carry both (the reference does not
// forbid it) and a usage-bearing chunk may follow the finish_reason chunk.
package openai

import (
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func drainChat(t *testing.T, sse string) []ir.StreamEvent {
	t.Helper()
	dec := NewStreamDecoder(strings.NewReader(sse))
	var out []ir.StreamEvent
	for {
		ev, err := dec.Read(t.Context())
		if err != nil {
			return out
		}
		out = append(out, ev)
	}
}

func TestChatStream_ContentAndToolCallsInOneChunk(t *testing.T) {
	sse := "data: {\"id\":\"r\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"r\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"I will read the file. \",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"Read\",\"arguments\":\"{}\"}}]},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"r\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"
	evs := drainChat(t, sse)
	var text string
	var started, stop int
	for _, ev := range evs {
		switch {
		case ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaText:
			text += ev.Delta.Text
		case ev.Type == ir.BlockStart:
			if _, ok := ev.Part.(ir.ToolCallPart); ok {
				started++
			}
		case ev.Type == ir.BlockStop:
			stop++
		}
	}
	if text != "I will read the file. " {
		t.Errorf("text = %q, want the content text", text)
	}
	if started != 1 {
		t.Errorf("tool blocks = %d, want 1", started)
	}
	if stop < 1 {
		t.Errorf("block stops = %d, want at least the text block closed", stop)
	}
}

func TestChatStream_SecondUsageChunkIsIgnored(t *testing.T) {
	sse := "data: {\"id\":\"r\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"r\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"r\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n" +
		"data: {\"id\":\"r\",\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7,\"total_tokens\":18}}\n\n" +
		"data: [DONE]\n\n"
	evs := drainChat(t, sse)
	var deltas []ir.MessageDeltaPayload
	var dones int
	for _, ev := range evs {
		switch {
		case ev.Type == ir.MessageDelta && ev.MessageDelta != nil:
			deltas = append(deltas, *ev.MessageDelta)
		case ev.Type == ir.Done:
			dones++
		}
	}
	if len(deltas) != 1 || deltas[0].Usage.OutputTokens != 5 {
		t.Fatalf("message deltas = %+v, want one with usage 5", deltas)
	}
	if dones != 1 {
		t.Fatalf("done events = %d, want 1", dones)
	}
}
