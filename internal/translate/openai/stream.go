package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/tubeof/proxyllm/internal/translate"
	"github.com/tubeof/proxyllm/internal/translate/ir"
	"github.com/tubeof/proxyllm/internal/translate/sse"
)

// streamDecoder decodes the OpenAI chat-completions SSE stream into
// canonical IR events, using the shared WHATWG SSE reader.
//
// Chat streaming is data-only SSE terminated by the [DONE] sentinel. One
// wire chunk can map to zero, one, or two canonical events, so decoded
// events queue and Read hands them out one at a time. The machine:
//   - the first chunk (role assistant, typically empty content) → Start
//     (usage stays zero until the final usage chunk); the text and thinking
//     blocks open LAZILY on their first content delta — no empty blocks
//   - reasoning deltas (`delta.reasoning` / `delta.reasoning_content`,
//     OpenAI-compat thinking providers — Ollama emits `reasoning`, see
//     ollama/ollama#17911) STREAM incrementally: the first delta opens a
//     thinking block and each fragment becomes its own Delta(thinking) as it
//     arrives; the block closes before the first content or tool block the
//     upstream follows it with, at finish_reason, or before the terminal
//     MessageDelta. Reasoning that arrives while a text or tool block is open
//     BUFFERS and flushes as its own thinking block once that content block
//     closes (the wire streams blocks sequentially, and closing a text block
//     mid-sentence would slice it); with parallel tool calls it waits until
//     every open tool block stops, before the terminal MessageDelta.
//     Fragments arriving after finish_reason open a fresh streaming thinking
//     block, closed before MessageDelta. Fragments arriving after the
//     terminal MessageDelta (the usage chunk) are ignored, so no block event
//     follows message_delta.
//   - content deltas → Delta(text); empty content deltas skipped
//   - tool_calls entries assemble by index: a new index closes the
//     open block and opens a tool_use block (ID/name on the first entry);
//     argument fragments → Delta(tool_input)
//   - the finish_reason chunk → BlockStop (stop reason recorded)
//   - a chunk carrying usage → MessageDelta with the recorded stop reason;
//     when no usage chunk arrives, MessageDelta is emitted from [DONE]
//     with zero usage
//   - [DONE] → Done; Read returns io.EOF afterwards
type streamDecoder struct {
	reader *sse.Reader

	// queue holds canonical events decoded but not yet returned.
	queue []ir.StreamEvent

	started    bool            // Start emitted
	openBlock  int             // IR index of the open TEXT block; -1 = none
	openThink  int             // IR index of the open THINKING block; -1 = none
	blockCnt   int             // blocks opened so far (next index)
	toolBlocks map[int]int     // wire tool_calls index → IR index (open tool blocks)
	reasoning  strings.Builder // buffered reasoning fragments (see Read doc)
	finish     ir.StopReason   // recorded finish_reason ("" until seen)
	pendingMD  bool            // finish seen but MessageDelta not yet emitted
	usageSent  bool            // a usage chunk already produced the terminal MessageDelta
	done       bool            // [DONE] or terminal error decoded
}

func newStreamDecoder(r io.Reader) translate.StreamDecoder {
	return &streamDecoder{
		reader:    sse.NewReader(r),
		openBlock: -1,
		openThink: -1,
	}
}

// Read returns the next canonical event. It returns io.EOF after [DONE] (or
// a terminal error event) has been handed out, and at clean stream end.
func (d *streamDecoder) Read(_ context.Context) (ir.StreamEvent, error) {
	if len(d.queue) > 0 {
		ev := d.queue[0]
		d.queue = d.queue[1:]
		return ev, nil
	}
	if d.done {
		return ir.StreamEvent{}, io.EOF
	}
	for {
		ev, err := d.reader.Next()
		if err == io.EOF {
			return ir.StreamEvent{}, io.EOF
		}
		if err != nil {
			return ir.StreamEvent{}, fmt.Errorf("openai: stream read: %w", err)
		}
		if ev.IsComment {
			return ir.StreamEvent{Type: ir.Comment}, nil
		}
		if ev.Data == "[DONE]" {
			d.closeContentBlocks()
			d.flushReasoning()
			if d.pendingMD {
				// No usage chunk arrived: emit the terminal MessageDelta
				// with zero usage, still before Done.
				d.queue = append(d.queue, d.terminalMessageDelta(ir.Usage{}))
				d.pendingMD = false
			}
			d.queue = append(d.queue, ir.StreamEvent{Type: ir.Done})
			d.done = true
			out := d.queue[0]
			d.queue = d.queue[1:]
			return out, nil
		}
		var w wireChunk
		if err := json.Unmarshal([]byte(ev.Data), &w); err != nil {
			return ir.StreamEvent{}, fmt.Errorf("openai: decode stream chunk: %w", err)
		}
		d.mapChunk(&w)
		if len(d.queue) > 0 {
			out := d.queue[0]
			d.queue = d.queue[1:]
			return out, nil
		}
		// The chunk carried nothing canonical; read the next one.
	}
}

// wireChunk mirrors the chat.completion.chunk JSON shape.
type wireChunk struct {
	ID      string        `json:"id"`
	Model   string        `json:"model"`
	Choices []wireChoice  `json:"choices"`
	Usage   *wireUsage    `json:"usage,omitempty"`
	Error   *wireAPIError `json:"error,omitempty"`
}

func (d *streamDecoder) terminalMessageDelta(u ir.Usage) ir.StreamEvent {
	return ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{
		StopReason: d.finish,
		Usage:      u,
	}}
}

// mapChunk appends the canonical events for one wire chunk to the queue.
func (d *streamDecoder) mapChunk(w *wireChunk) {
	if w.Error != nil {
		d.queue = append(d.queue, ir.StreamEvent{Type: ir.Error, Error: &ir.UpstreamError{
			Type:    w.Error.Type,
			Message: w.Error.Message,
		}})
		d.done = true
		return
	}
	if !d.started {
		// First chunk: Start (usage zero until the final usage chunk). The
		// TEXT and THINKING BLOCKS OPEN LAZILY (on their first content
		// delta) — an eager open would announce an empty block to
		// thinking-only or tool-only answers and precede a thinking trace
		// the upstream emitted first.
		d.started = true
		d.queue = append(d.queue,
			ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: w.ID, Model: w.Model}})
	}
	if len(w.Choices) == 0 {
		d.emitUsage(w.Usage)
		return
	}
	ch := w.Choices[0]
	if ch.Delta != nil && ch.Delta.Reasoning != "" {
		d.emitReasoning(ch.Delta.Reasoning)
	} else if ch.Delta != nil && ch.Delta.ReasoningContent != "" {
		d.emitReasoning(ch.Delta.ReasoningContent)
	}
	if ch.Delta != nil && ch.Delta.Content.Str != nil && *ch.Delta.Content.Str != "" {
		// Content delta; only while a text block is open (a tool block
		// having been opened means the text block was closed). A still-open
		// thinking block closes FIRST, before this block opens.
		if len(d.toolBlocks) == 0 && d.openBlock < 0 {
			d.closeThinkingBlock()
			d.flushReasoning()
			d.openTextBlock()
		}
		if d.openBlock >= 0 && len(d.toolBlocks) == 0 {
			d.queue = append(d.queue, ir.StreamEvent{Type: ir.Delta, Index: d.openBlock,
				Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: *ch.Delta.Content.Str}})
		}
	}
	if ch.Delta != nil && len(ch.Delta.ToolCalls) > 0 {
		// Content and tool_calls are independent members of one chunk —
		// both must be processed (before the tool call opens its block, the
		// content delta rides the still-open text block).
		for _, tc := range ch.Delta.ToolCalls {
			if d.toolBlocks == nil {
				d.toolBlocks = make(map[int]int)
			}
			block, open := d.toolBlocks[tc.Index]
			if !open {
				// First entry for this index: close the open text/thinking
				// block, then open the tool_use block — blocks stay
				// sequential. Buffered reasoning flushes only when no tool
				// block is open: with parallel tool calls it waits for the
				// tool blocks to stop at finish_reason, never opening a
				// thinking block in front of an open tool block's stop.
				if d.openBlock >= 0 {
					d.queue = append(d.queue, ir.StreamEvent{Type: ir.BlockStop, Index: d.openBlock})
					d.openBlock = -1
				}
				d.closeThinkingBlock()
				if len(d.toolBlocks) == 0 {
					d.flushReasoning()
				}
				block = d.blockCnt
				d.blockCnt++
				d.toolBlocks[tc.Index] = block
				d.queue = append(d.queue, ir.StreamEvent{Type: ir.BlockStart, Index: block,
					Part: ir.ToolCallPart{ID: tc.ID, Name: tc.Function.Name}})
				// The ANCHOR delta may already carry the complete arguments
				// — one-shot shape (ollama.com/v1): the whole JSON string in
				// one chunk, where the spec allows appends to a fresh index
				// too. Dropping it produces a tool_use with empty input —
				// clients reject that as invalid tool parameters.
				if tc.Function.Arguments != "" {
					d.queue = append(d.queue, ir.StreamEvent{Type: ir.Delta, Index: block,
						Delta: ir.DeltaPayload{Kind: ir.DeltaToolInput, PartialJSON: tc.Function.Arguments}})
				}
			} else if tc.Function.Arguments != "" {
				// Argument fragment for this index's tool block.
				d.queue = append(d.queue, ir.StreamEvent{Type: ir.Delta, Index: block,
					Delta: ir.DeltaPayload{Kind: ir.DeltaToolInput, PartialJSON: tc.Function.Arguments}})
			}
		}
	}
	if ch.FinishReason != "" {
		d.finish = stopReasonFromWire(ch.FinishReason)
		d.pendingMD = true
		// Close the thinking block, the text block and every open tool block,
		// in open order: text first (its BlockStop already ran when the first
		// tool opened, so only emit if still open), then the tool blocks in
		// ascending IR index.
		d.closeContentBlocks()
		// Reasoning buffered while a content or tool block was open flushes
		// here — its own trace around the upstream's terminal marker, after
		// every tool stop and before the terminal MessageDelta. Fragments
		// after finish_reason open a fresh streaming thinking block instead.
		d.flushReasoning()
	}
	// A chunk may carry usage alongside or without choices (stream_options
	// include_usage); it closes out the MessageDelta.
	d.emitUsage(w.Usage)
}

// emitReasoning maps one reasoning delta: while no text or tool block is
// open the thinking block streams each fragment as it arrives; after content
// opened, the fragment buffers (see the type doc) so the text block is never
// split. Fragments arriving after the terminal MessageDelta are ignored.
func (d *streamDecoder) emitReasoning(text string) {
	if text == "" || d.usageSent {
		return
	}
	if d.openBlock >= 0 || len(d.toolBlocks) > 0 {
		remaining := maxReasoningBuffer - d.reasoning.Len()
		if remaining <= 0 {
			return
		}
		if len(text) > remaining {
			// Truncate to the remaining budget at a rune boundary so the
			// buffer never overshoots the cap.
			cut := remaining
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
			text = text[:cut]
		}
		if text != "" {
			d.reasoning.WriteString(text)
		}
		return
	}
	if d.reasoning.Len() > 0 {
		// Drain an earlier buffered interleaved trace before this fresh
		// streaming trace so arrival order is preserved.
		d.flushReasoning()
	}
	if d.openThink < 0 {
		d.openThink = d.blockCnt
		d.blockCnt++
		d.queue = append(d.queue, ir.StreamEvent{Type: ir.BlockStart, Index: d.openThink, Part: ir.ThinkingPart{}})
	}
	d.queue = append(d.queue, ir.StreamEvent{Type: ir.Delta, Index: d.openThink,
		Delta: ir.DeltaPayload{Kind: ir.DeltaThinking, Text: text}})
}

// closeThinkingBlock closes the streaming thinking block, if one is open.
func (d *streamDecoder) closeThinkingBlock() {
	if d.openThink < 0 {
		return
	}
	d.queue = append(d.queue, ir.StreamEvent{Type: ir.BlockStop, Index: d.openThink})
	d.openThink = -1
}

// closeContentBlocks closes every open thinking, text and tool block in wire
// order: thinking, text, then the open tool blocks in ascending IR index.
func (d *streamDecoder) closeContentBlocks() {
	d.closeThinkingBlock()
	if d.openBlock >= 0 {
		d.queue = append(d.queue, ir.StreamEvent{Type: ir.BlockStop, Index: d.openBlock})
		d.openBlock = -1
	}
	if len(d.toolBlocks) > 0 {
		indices := make([]int, 0, len(d.toolBlocks))
		for _, block := range d.toolBlocks {
			indices = append(indices, block)
		}
		sort.Ints(indices)
		for _, block := range indices {
			d.queue = append(d.queue, ir.StreamEvent{Type: ir.BlockStop, Index: block})
		}
		d.toolBlocks = nil
	}
}

// openTextBlock lazily opens the text content block at the next IR index. An
// eager open (announced with the first chunk) hands the client an empty text
// block for thinking-only answers and inverts the upstream's block order
// around the reasoning trace.
func (d *streamDecoder) openTextBlock() {
	if d.openBlock >= 0 {
		return
	}
	d.openBlock = d.blockCnt
	d.blockCnt++
	d.queue = append(d.queue, ir.StreamEvent{Type: ir.BlockStart, Index: d.openBlock, Part: ir.TextPart{}})
}

// maxReasoningBuffer bounds the buffered interleaved reasoning trace: a
// runaway upstream pumping delta.reasoning fragments while a content or tool
// block is open must not grow decoder memory without limit. A trace beyond
// the cap is TRUNCATED (fragments trimmed to the remaining budget, never
// flushed mid-stream — a mid-stream flush would violate block sequencing: the
// content block is still open, and a new content_block_start before its stop
// is a wire violation). 8 MiB is far beyond any real thinking trace (Anthropic
// budgets cap at ~128k tokens ≈ 0.5 MB of text).
const maxReasoningBuffer = 8 << 20

// flushReasoning emits the buffered interleaved reasoning trace as ONE
// thinking block after the content block that held it closed. No-op without
// buffered fragments. Reasoning arrives before the terminal MessageDelta —
// the model's trace precedes its answer.
func (d *streamDecoder) flushReasoning() {
	if d.reasoning.Len() == 0 {
		return
	}
	text := d.reasoning.String()
	d.reasoning.Reset()
	idx := d.blockCnt
	d.blockCnt++
	d.queue = append(d.queue,
		ir.StreamEvent{Type: ir.BlockStart, Index: idx, Part: ir.ThinkingPart{}},
		ir.StreamEvent{Type: ir.Delta, Index: idx,
			Delta: ir.DeltaPayload{Kind: ir.DeltaThinking, Text: text}},
		ir.StreamEvent{Type: ir.BlockStop, Index: idx},
	)
}

func (d *streamDecoder) emitUsage(u *wireUsage) {
	if u == nil || d.usageSent {
		return
	}
	d.usageSent = true
	// Every open block closes and the buffered reasoning trace flushes BEFORE
	// the terminal MessageDelta: the terminal sequence ends with the stop
	// reason, never an open block after it. Reasoning fragments arriving
	// after this point are ignored (see emitReasoning).
	d.closeContentBlocks()
	d.flushReasoning()
	d.queue = append(d.queue, d.terminalMessageDelta(usageFromWire(*u)))
	d.pendingMD = false
}
