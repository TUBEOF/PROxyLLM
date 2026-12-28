package openai

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// Upstream shapes around the reasoning trace (the Ollama and Anthropic-format
// shapes live in their packages) — the client-visible block stream must carry
// upstream order and no empty content blocks. Cases derived from the
// streaming reference (reasoning fragments may arrive interleaved or after
// finish_reason — the wire allows it, so a decoder must not assume an order).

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

// A reasoning-leading trace streams: each reasoning chunk is returned as its
// own Delta(thinking) before the next chunk is even read — the decoder must
// not wait for content, finish_reason or [DONE] to flush the trace.
func TestStreamDecode_ReasoningDeltasArrivePerChunk(t *testing.T) {
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
	})
	dec := NewStreamDecoder(pr)
	type result struct {
		ev  ir.StreamEvent
		err error
	}
	events := make(chan result, 16)
	go func() {
		for {
			ev, err := dec.Read(context.Background())
			events <- result{ev, err}
			if err != nil {
				return
			}
		}
	}()
	next := func() ir.StreamEvent {
		t.Helper()
		select {
		case r := <-events:
			if r.err != nil {
				t.Fatalf("Read: %v", r.err)
			}
			return r.ev
		case <-time.After(time.Second):
			t.Fatal("decoder blocked instead of streaming reasoning deltas as chunks arrive")
			return ir.StreamEvent{}
		}
	}

	if _, err := io.WriteString(pw, roleChunk()); err != nil {
		t.Fatalf("write role chunk: %v", err)
	}
	if ev := next(); ev.Type != ir.Start {
		t.Fatalf("first event = %v, want start", ev.Type)
	}
	if _, err := io.WriteString(pw, reasoningChunk("Let")); err != nil {
		t.Fatalf("write first reasoning chunk: %v", err)
	}
	if ev := next(); ev.Type != ir.BlockStart {
		t.Fatalf("event = %v, want block_start", ev.Type)
	} else if _, ok := ev.Part.(ir.ThinkingPart); !ok {
		t.Fatalf("opening block part = %T, want ir.ThinkingPart", ev.Part)
	}
	first := next()
	if first.Type != ir.Delta || first.Delta.Kind != ir.DeltaThinking || first.Delta.Text != "Let" {
		t.Fatalf("first thinking delta = %+v, want DeltaThinking %q before the stream continues", first, "Let")
	}
	// The first delta was received while the upstream stream is still open:
	// the decoder did not wait for the second chunk.
	if _, err := io.WriteString(pw, reasoningChunk(" me")); err != nil {
		t.Fatalf("write second reasoning chunk: %v", err)
	}
	second := next()
	if second.Type != ir.Delta || second.Delta.Kind != ir.DeltaThinking || second.Delta.Text != " me" {
		t.Errorf("second thinking delta = %+v, want DeltaThinking %q", second, " me")
	}
	if _, err := io.WriteString(pw, finishChunk()+"data: [DONE]\n\n"); err != nil {
		t.Fatalf("write finish: %v", err)
	}
	if ev := next(); ev.Type != ir.BlockStop {
		t.Errorf("after finish event = %v, want block_stop", ev.Type)
	}
}

// Empty reasoning deltas open no thinking block and add no delta.
func TestStream_EmptyReasoningDeltasOpenNoBlock(t *testing.T) {
	sse := roleChunk() +
		"data: {\"id\":\"r\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"r\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"\"},\"finish_reason\":null}]}\n\n" +
		finishChunk() + "data: [DONE]\n\n"
	evs := drainChat(t, sse)
	types := make([]string, len(evs))
	for i, ev := range evs {
		types[i] = string(ev.Type)
		if ev.Type == ir.BlockStart {
			t.Errorf("event %d: empty reasoning opened a block: %+v", i, ev)
		}
		if ev.Type == ir.Delta {
			t.Errorf("event %d: empty reasoning emitted a delta: %+v", i, ev)
		}
	}
	if strings.Join(types, ",") != "start,message_delta,done" {
		t.Errorf("event types = %v, want start,message_delta,done", types)
	}
}

// Reasoning arriving after finish_reason streams as its own thinking block,
// which closes before the terminal MessageDelta emitted by a usage chunk.
func TestStream_PostFinishReasoningClosesBeforeUsageMessageDelta(t *testing.T) {
	sse := roleChunk() + reasoningChunk("a") + finishChunk() + reasoningChunk("b") +
		"data: {\"id\":\"r\",\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"total_tokens\":3}}\n\n" +
		"data: [DONE]\n\n"
	evs := drainChat(t, sse)
	stopIdx, mdIdx := -1, -1
	for i, ev := range evs {
		if ev.Type == ir.MessageDelta {
			mdIdx = i
			if i+1 < len(evs) && evs[i+1].Type != ir.Done {
				t.Errorf("event %d after message_delta = %v, want only done", i+1, evs[i+1].Type)
			}
		}
		if ev.Type == ir.BlockStop && ev.Index == 1 {
			stopIdx = i
		}
	}
	if mdIdx < 0 {
		t.Fatalf("no message_delta: %+v", evs)
	}
	if stopIdx < 0 || stopIdx > mdIdx {
		t.Errorf("thinking block stop at %d, message_delta at %d: block must close first", stopIdx, mdIdx)
	}
}

// Interleaved reasoning followed by a tool call keeps valid block order: the
// open text block closes before the buffered reasoning opens its thinking
// block, which closes before the tool block opens — no two blocks are open at
// once and no text delta is lost or reordered.
func TestStream_InterleavedReasoningBeforeToolKeepsBlockOrder(t *testing.T) {
	sse := roleChunk() + contentChunk("partial ") + reasoningChunk("think after text") +
		toolCallChunk() + finishChunk() + "data: [DONE]\n\n"
	evs := drainChat(t, sse)

	open := -1
	text, thinking := "", ""
	for i, ev := range evs {
		switch ev.Type {
		case ir.BlockStart:
			if open >= 0 {
				t.Errorf("event %d: block %d started while block %d is still open", i, ev.Index, open)
			}
			open = ev.Index
		case ir.Delta:
			if ev.Index != open {
				t.Errorf("event %d: delta for block %d while block %d is open", i, ev.Index, open)
			}
			switch ev.Delta.Kind {
			case ir.DeltaText:
				text += ev.Delta.Text
			case ir.DeltaThinking:
				thinking += ev.Delta.Text
			}
		case ir.BlockStop:
			if ev.Index != open {
				t.Errorf("event %d: block_stop for block %d while block %d is open", i, ev.Index, open)
			}
			open = -1
		}
	}
	if open >= 0 {
		t.Errorf("stream ended with block %d still open: %+v", open, evs)
	}
	if text != "partial " {
		t.Errorf("text = %q, want the text block intact", text)
	}
	if thinking != "think after text" {
		t.Errorf("thinking = %q, want the interleaved trace preserved", thinking)
	}
}

// Parallel tool calls with reasoning between them keep valid block order:
// buffered reasoning waits until every open tool block has stopped (at
// finish_reason) instead of opening a thinking block in front of a still-open
// tool block's stop.
func TestStream_InterleavedReasoningAcrossToolCallsKeepsBlockOrder(t *testing.T) {
	secondTool := "data: {\"id\":\"r\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"call_2\",\"type\":\"function\",\"function\":{\"name\":\"Read\",\"arguments\":\"{}\"}}]},\"finish_reason\":null}]}\n\n"
	sse := roleChunk() + toolCallChunk() + reasoningChunk("between tools") + secondTool +
		finishChunk() + "data: [DONE]\n\n"
	evs := drainChat(t, sse)

	toolIndexes := map[int]bool{}
	thinkStart, lastToolStop, md := -1, -1, -1
	var thinkText strings.Builder
	for i, ev := range evs {
		switch ev.Type {
		case ir.BlockStart:
			if _, ok := ev.Part.(ir.ToolCallPart); ok {
				toolIndexes[ev.Index] = true
			}
			if _, ok := ev.Part.(ir.ThinkingPart); ok {
				thinkStart = i
			}
		case ir.BlockStop:
			if toolIndexes[ev.Index] {
				lastToolStop = i
			}
		case ir.Delta:
			if ev.Delta.Kind == ir.DeltaThinking {
				thinkText.WriteString(ev.Delta.Text)
			}
		case ir.MessageDelta:
			md = i
		}
	}
	if thinkStart < 0 {
		t.Fatalf("no thinking block in %+v", evs)
	}
	if lastToolStop < 0 || lastToolStop > thinkStart {
		t.Errorf("thinking block starts at %d before all tool blocks stopped (last tool stop %d): %+v", thinkStart, lastToolStop, evs)
	}
	if thinkText.String() != "between tools" {
		t.Errorf("thinking = %q, want %q", thinkText.String(), "between tools")
	}
	if md < 0 || md < thinkStart {
		t.Errorf("message_delta at %d must follow the flushed thinking block at %d", md, thinkStart)
	}
	for i, ev := range evs {
		if md >= 0 && i > md && ev.Type != ir.Done {
			t.Errorf("event %d after message_delta = %v, want only done", i, ev.Type)
		}
	}
}

// Reasoning chunks arriving after the terminal usage chunk's message_delta
// are ignored: no block event may follow message_delta.
func TestStream_ReasoningAfterUsageIsIgnored(t *testing.T) {
	sse := roleChunk() + reasoningChunk("a") + finishChunk() +
		"data: {\"id\":\"r\",\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"total_tokens\":3}}\n\n" +
		reasoningChunk("late") + "data: [DONE]\n\n"
	evs := drainChat(t, sse)

	md, starts, stops := -1, 0, 0
	var thinking strings.Builder
	for i, ev := range evs {
		switch ev.Type {
		case ir.BlockStart:
			starts++
		case ir.BlockStop:
			stops++
		case ir.Delta:
			if ev.Delta.Kind == ir.DeltaThinking {
				thinking.WriteString(ev.Delta.Text)
			}
		case ir.MessageDelta:
			md = i
		}
		if md >= 0 && i > md && ev.Type != ir.Done {
			t.Errorf("event %d after message_delta = %v, want only done", i, ev.Type)
		}
	}
	if md < 0 {
		t.Fatalf("no message_delta: %+v", evs)
	}
	if thinking.String() != "a" {
		t.Errorf("thinking text = %q, want %q (post-usage reasoning ignored)", thinking.String(), "a")
	}
	if starts != 1 || stops != 1 {
		t.Errorf("block starts/stops = %d/%d, want 1/1", starts, stops)
	}
}
