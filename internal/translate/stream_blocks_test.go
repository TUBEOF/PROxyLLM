package translate_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate"
	an "github.com/tubeof/proxyllm/internal/translate/anthropic"
	"github.com/tubeof/proxyllm/internal/translate/ir"
	ol "github.com/tubeof/proxyllm/internal/translate/ollama"
)

// The client-visible block shapes, end to end: upstream wire decoded to IR,
// then encoded onto the Anthropic client wire. Two measured upstream shapes
// (2026-12-10 plan measurement cases 8 and 10) must never reach the client
// fragmented or with empty content blocks:
//   - Ollama: thinking, a whitespace-only text chunk, thinking again
//   - Anthropic format: thinking, an EMPTY text block, thinking again
// The pair merges into ONE thinking block, and no text block is announced
// that never carries text.

// pipe runs src through its decoder and the Anthropic client encoder, then
// re-parses the wire (the same client the CLI is) into a block report.
type blockReport struct {
	thinkingBlocks int
	textBlocks     int
	textWithText   int
	thinkingText   strings.Builder
	droppedWire    []string
}

func pipe(t *testing.T, src func(io.Reader) translate.StreamDecoder, wire string) blockReport {
	t.Helper()
	dec := src(strings.NewReader(wire))
	var buf strings.Builder
	enc := an.NewStreamEncoder(&buf)
	for {
		ev, err := dec.Read(context.Background())
		if err != nil {
			break
		}
		if err := enc.Write(context.Background(), ev); err != nil {
			t.Fatalf("encode: %v", err)
		}
	}
	r := blockReport{}
	reparse := an.NewStreamDecoder(strings.NewReader(buf.String()))
	for {
		ev, err := reparse.Read(context.Background())
		if err != nil {
			break
		}
		switch ev.Type {
		case ir.BlockStart:
			switch ev.Part.(type) {
			case ir.ThinkingPart:
				r.thinkingBlocks++
			case ir.TextPart:
				r.textBlocks++
			}
		case ir.Delta:
			switch ev.Delta.Kind {
			case ir.DeltaText:
				if strings.TrimSpace(ev.Delta.Text) != "" {
					r.textWithText++
				}
			case ir.DeltaThinking, ir.DeltaSignature:
				r.thinkingText.WriteString(ev.Delta.Text)
			}
		case ir.Comment:
			r.droppedWire = append(r.droppedWire, "comment")
		}
	}
	return r
}

// Case 8: an Ollama upstream (native NDJSON) emitting think, a whitespace
// content chunk, think again — the client sees ONE thinking block and no
// text block at all.
func TestStreamBlocks_OllamaWhitespaceTextBetweenThinking(t *testing.T) {
	wire := strings.Join([]string{
		`{"model":"m","message":{"role":"assistant","content":" "},"done":false}`,
		`{"model":"m","message":{"role":"assistant","thinking":"first "},"done":false}`,
		`{"model":"m","message":{"role":"assistant","thinking":"second"},"done":false}`,
		`{"model":"m","message":{"role":"assistant"},"done":true}`,
	}, "\n") + "\n"
	r := pipe(t, ol.NewStreamDecoder, wire)
	if r.thinkingBlocks != 1 {
		t.Errorf("thinking blocks = %d, want 1: thinking text=%q", r.thinkingBlocks, r.thinkingText.String())
	}
	if r.textBlocks != 0 {
		t.Errorf("text blocks = %d, want 0 (the whitespace chunk is no content): %+v", r.textBlocks, r.droppedWire)
	}
	if r.thinkingText.String() != "first second" {
		t.Errorf("merged thinking = %q, want both fragments", r.thinkingText.String())
	}
}

// Case 10: an Anthropic-format upstream emitting thinking, an empty text
// block, thinking again — the client sees ONE thinking block and no text
// block at all.
func TestStreamBlocks_AnthropicEmptyTextBetweenThinking(t *testing.T) {
	wire := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"m1","role":"assistant","model":"m","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"first "}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":1}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"thinking_delta","thinking":"second"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":2}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	r := pipe(t, an.NewStreamDecoder, wire)
	if r.thinkingBlocks != 1 {
		t.Errorf("thinking blocks = %d, want 1 (adjacent thinking merges over an empty text block)", r.thinkingBlocks)
	}
	if r.textBlocks != 0 {
		t.Errorf("text blocks = %d, want 0", r.textBlocks)
	}
	if r.thinkingText.String() != "first second" {
		t.Errorf("merged thinking = %q, want both fragments", r.thinkingText.String())
	}
}

// The guard against over-merging: real text between two thinking blocks
// keeps two thinking blocks and carries the text.
func TestStreamBlocks_RealTextBetweenThinkingIsNotMerged(t *testing.T) {
	wire := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"m1","role":"assistant","model":"m","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"first "}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"real answer"}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"thinking_delta","thinking":"second"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	r := pipe(t, an.NewStreamDecoder, wire)
	if r.thinkingBlocks != 2 {
		t.Errorf("thinking blocks = %d, want 2 (real text separates them)", r.thinkingBlocks)
	}
	if r.textBlocks != 1 || r.textWithText != 1 {
		t.Errorf("text blocks = %d with %d carrying text, want 1/1", r.textBlocks, r.textWithText)
	}
}
