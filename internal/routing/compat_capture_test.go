// stripThinkingBlocks must not rewrite a capture that still points at the
// same backing array: beginRequest stores a shallow copy of the request for
// the log payload BEFORE the compat pass runs, and an in-place
// Parts[:0] filter writes through the shared backing array — the stored
// conversation then shows the thinking block gone and the last part
// duplicated ([thinking, text, tool_use] → [text, tool_use, tool_use]).
package routing

import (
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func TestApplyCompat_StripThinkingDoesNotAliasTheRequest(t *testing.T) {
	req := ir.Request{Messages: []ir.Message{{
		Role: ir.RoleAssistant,
		Parts: []ir.Part{
			ir.ThinkingPart{Thinking: "trace"},
			ir.TextPart{Text: "ANSWER"},
			ir.ToolCallPart{ID: "t1", Name: "Read"},
		},
	}}}
	captured := req // the same shallow copy beginRequest stores
	compat := Compat{ThinkingHandling: ThinkingStrip}
	out, _, err := ApplyCompat(compat, req)
	if err != nil {
		t.Fatalf("apply compat: %v", err)
	}
	if len(captured.Messages) != 1 || len(captured.Messages[0].Parts) != 3 {
		t.Fatalf("captured request mutated: %v", captured.Messages[0].Parts)
	}
	kind0 := partName(captured.Messages[0].Parts[0])
	if kind0 != "thinking" {
		t.Errorf("captured first part = %s, want the thinking block intact", kind0)
	}
	_ = out
}

func partName(p ir.Part) string {
	switch p.(type) {
	case ir.ThinkingPart:
		return "thinking"
	case ir.TextPart:
		return "text"
	case ir.ToolCallPart:
		return "tool_call"
	}
	return "?"
}
