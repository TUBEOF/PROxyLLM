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
// seen twice on real upstreams) must never reach the client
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
	textContent    strings.Builder
	signatures     []string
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
				r.textContent.WriteString(ev.Delta.Text)
				if strings.TrimSpace(ev.Delta.Text) != "" {
					r.textWithText++
				}
			case ir.DeltaThinking:
				r.thinkingText.WriteString(ev.Delta.Text)
			case ir.DeltaSignature:
				r.signatures = append(r.signatures, ev.Delta.Text)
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

// Case 10b: the same fragmented pair with both chunks carrying their own
// signature. The reference sends a THOUGHT block ONE signature_delta just
// before content_block_stop (docs.claude.com streaming, thinking delta), so
// the merged wire block carries exactly one — the later chunk's, whose
// signature rides the same position.
func TestStreamBlocks_MergedThinkingCarriesOneSignature(t *testing.T) {
	const sig1 = "EqQBCgIYAhIMc2lnLW9mLWZpcnN0"
	const sig2 = "EqQBCgIYAhIMc2lnLW9mLXNlY29uZA"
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
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"` + sig1 + `"}}`,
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
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"signature_delta","signature":"` + sig2 + `"}}`,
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
		t.Errorf("thinking blocks = %d, want 1", r.thinkingBlocks)
	}
	if len(r.signatures) != 1 {
		t.Errorf("signature deltas = %d (%v), want ONE for the merged thinking block — the reference sends one per block", len(r.signatures), r.signatures)
	}
	if len(r.signatures) == 1 && r.signatures[0] != sig2 {
		t.Errorf("signature = %q, want the later chunk's %q", r.signatures[0], sig2)
	}
	if r.thinkingText.String() != "first second" {
		t.Errorf("merged thinking = %q, want both fragments", r.thinkingText.String())
	}
}

// Case 11: a downstream-formatted upstream whose first text delta carries
// only whitespace and real text follows. The reference text block content
// is the exact concatenation of the text deltas, so the leading whitespace
// reaches the client — it only disappears when THIS block never carries
// anything but whitespace (that block vanishes as before).
func TestStreamBlocks_TextLeadingWhitespaceKeepsIt(t *testing.T) {
	wire := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"m1","role":"assistant","model":"m","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"\n\n"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello world"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	r := pipe(t, an.NewStreamDecoder, wire)
	if r.textBlocks != 1 {
		t.Errorf("text blocks = %d, want 1", r.textBlocks)
	}
	if got := r.textContent.String(); got != "\n\nHello world" {
		t.Errorf("text = %q, want the leading whitespace preserved (%q)", got, "\n\nHello world")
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
