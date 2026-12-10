package openai

import (
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// The five measured upstream shapes (plan measurement cases 1–4; the Ollama
// and Anthropic-format shapes live in their packages) — the client-visible
// block stream must carry upstream order and no empty content blocks.
// Cases derived from the streaming reference (reasoning fragments may arrive
// interleaved or after finish_reason — the wire allows it, so a decoder must
// not assume an order).

func roleChunk() string {
	return "data: {\"id\":\"r\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n"
}

func reasoningChunk(text string) string {
	return "data: {\"id\":\"r\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"" + text + "\"},\"finish_reason\":null}]}\n\n"
}

func contentChunk(text string) string {
	return "data: {\"id\":\"r\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"" + text + "\"},\"finish_reason\":null}]}\n\n"
}

func finishChunk() string {
	return "data: {\"id\":\"r\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
}

func toolCallChunk() string {
	return "data: {\"id\":\"r\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"Read\",\"arguments\":\"{}\"}}]},\"finish_reason\":null}]}\n\n"
}

// No content_block_start of type text without a text_delta after it — an
// empty text block (thinking-only answers, pre-thinking starts) reads to the
// client as a broken message.
func TestStream_NoEmptyTextBlock(t *testing.T) {
	cases := map[string]string{
		"thinking only":               reasoningChunk("pondering") + finishChunk() + "data: [DONE]\n\n",
		"thinking, finish, thinking":  reasoningChunk("one") + finishChunk() + reasoningChunk("two") + "data: [DONE]\n\n",
		"thinking then thinking+text": reasoningChunk("first") + reasoningChunk("second") + contentChunk("answer") + finishChunk() + "data: [DONE]\n\n",
		"thinking then tool call":     reasoningChunk("tool choice") + toolCallChunk() + finishChunk() + "data: [DONE]\n\n",
		"thinking, text, tool":        reasoningChunk("plan") + contentChunk("say ") + toolCallChunk() + finishChunk() + "data: [DONE]\n\n",
	}
	for name, sse := range cases {
		t.Run(name, func(t *testing.T) {
			evs := drainChat(t, roleChunk()+sse)
			var sawTextDelta bool
			var pendingText *int
			for _, ev := range evs {
				switch {
				case ev.Type == ir.BlockStart:
					if _, ok := ev.Part.(ir.TextPart); ok {
						idx := ev.Index
						pendingText = &idx
					}
				case ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaText:
					sawTextDelta = true
					if pendingText != nil && *pendingText == ev.Index {
						pendingText = nil
					}
				case ev.Type == ir.Error:
					t.Fatalf("stream errored: %+v", ev.Error)
				}
			}
			if pendingText != nil {
				t.Errorf("case %q: text content_block_start %d has no text_delta (empty text block): %+v", name, *pendingText, evs)
			}
			_ = sawTextDelta
		})
	}
}

// Upstream order: a reasoning trace that precedes the content is served as a
// thinking block BEFORE the text/tool blocks — never after them.
func TestStream_ThinkingBeforeContentBlocks(t *testing.T) {
	evs := drainChat(t, roleChunk()+reasoningChunk("plan the sentence")+
		contentChunk("answer text")+toolCallChunk()+finishChunk()+"data: [DONE]\n\n")
	sawMessageDelta := false
	var textIdx, toolIdx = -1, -1
	var firstStart *ir.StreamEvent
	for i, ev := range evs {
		if ev.Type == ir.MessageDelta {
			sawMessageDelta = true
			continue
		}
		if sawMessageDelta && ev.Type != ir.Done && ev.Type != ir.BlockStop && ev.Type != ir.Comment {
			t.Fatalf("event %v (%d) after message_delta, want none: %+v", ev.Type, i, evs)
		}
		if ev.Type != ir.BlockStart {
			continue
		}
		if firstStart == nil {
			firstStart = &evs[i]
		}
		if _, ok := ev.Part.(ir.TextPart); ok && textIdx < 0 {
			textIdx = ev.Index
		}
		if _, ok := ev.Part.(ir.ToolCallPart); ok && toolIdx < 0 {
			toolIdx = ev.Index
		}
	}
	if !sawMessageDelta {
		t.Fatalf("no message_delta: %+v", evs)
	}
	if textIdx < 0 || toolIdx < 0 {
		t.Fatalf("missing blocks: text=%d tool=%d", textIdx, toolIdx)
	}
	if firstStart == nil {
		t.Fatal("no block started")
	}
	first := *firstStart
	if _, ok := first.Part.(ir.ThinkingPart); !ok {
		t.Fatalf("first opened block is not thinking: %+v", evs)
	}
	if first.Index >= textIdx || textIdx >= toolIdx {
		t.Errorf("block order = thinking@%d text@%d tool@%d, want thinking < text < tool", first.Index, textIdx, toolIdx)
	}
}

// After message_delta only message_stop may follow — no block, no delta.
func TestStream_AfterMessageDeltaOnlyDone(t *testing.T) {
	sse := roleChunk() + reasoningChunk("start") + finishChunk() + reasoningChunk("more") + "data: [DONE]\n\n"
	evs := drainChat(t, sse)
	mdSeen := false
	for _, ev := range evs {
		if mdSeen {
			switch ev.Type {
			case ir.Done:
			default:
				t.Fatalf("event %v after message_delta, want only message_stop: full stream %+v", ev.Type, evs)
			}
		}
		if ev.Type == ir.MessageDelta {
			mdSeen = true
		}
	}
	if !mdSeen {
		t.Fatalf("no message_delta: %+v", evs)
	}
}

// Fragments arriving after the upstream's terminal marker form their OWN
// thinking block (the trace the model wrote around its end-of-answer
// marker) — the request row counts both traces, and the client-side merge
// folds them into one block where the surface allows it.
func TestStream_PostFinishReasoningIsItsOwnBlock(t *testing.T) {
	evs := drainChat(t, roleChunk()+reasoningChunk("one")+finishChunk()+
		reasoningChunk("two")+"data: [DONE]\n\n")
	thinkingDeltas := []string{}
	sawMessageDelta := false
	thinkingStops := 0
	for _, ev := range evs {
		if ev.Type == ir.MessageDelta {
			sawMessageDelta = true
		}
		if ev.Type == ir.BlockStop {
			thinkingStops++
		}
		if ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaThinking {
			thinkingDeltas = append(thinkingDeltas, ev.Delta.Text)
		}
	}
	if !sawMessageDelta {
		t.Fatalf("no message_delta: %+v", evs)
	}
	if strings.Join(thinkingDeltas, "") != "onetwo" {
		t.Errorf("thinking fragments = %q, want both in order", thinkingDeltas)
	}
	if thinkingStops != 2 {
		t.Errorf("block stops = %d, want 2 (two traces: before and after the finish marker)", thinkingStops)
	}
}
