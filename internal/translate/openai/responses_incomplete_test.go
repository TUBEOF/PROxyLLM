// A truncated Responses stream is terminal-incomplete, not complete. The
// streaming reference defines `response.incomplete` as the terminal event
// with `status:"incomplete"` and `incomplete_details.reason:"max_output_tokens"`
// (developers.openai.com/api/reference/resources/responses, accessed
// 2026-12-06): the non-streaming envelope already renders this shape
// (EncodeResponse), so a stream ending on a max-tokens stop must match it —
// the ChatGPT/Codex backend terminates a truncated answer with the
// incomplete event, and `response.completed` would tell clients the answer
// is whole.
package openai

import (
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

type incompleteBuffer struct {
	b strings.Builder
}

func (w *incompleteBuffer) Write(p []byte) (int, error) { return w.b.Write(p) }
func (w *incompleteBuffer) Flush()                      {}

func TestResponsesStream_MaxTokensEndsIncomplete(t *testing.T) {
	sink := &incompleteBuffer{}
	enc := NewResponsesStreamEncoder(sink)
	ctx := t.Context()
	if err := enc.Write(ctx, ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "r", Model: "m"}}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := enc.Write(ctx, ir.StreamEvent{Type: ir.MessageDelta,
		MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopMaxTokens}}); err != nil {
		t.Fatalf("message delta: %v", err)
	}
	out := sink.b.String()
	if strings.Contains(out, "response.completed") {
		t.Errorf("truncated stream ended with response.completed: %s", out)
	}
	for _, want := range []string{`"type":"response.incomplete"`, `"status":"incomplete"`, `"reason":"max_output_tokens"`} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %s: %s", want, out)
		}
	}
}
