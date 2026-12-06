// The Responses wire's tool-result contract, derived from the API reference
// (developers.openai.com/api/reference/resources/responses, accessed
// 2026-12-06): a tool result is a `function_call_output` INPUT item keyed by
// call_id, not content on a user message. Anthropic and Ollama decode tool
// results into ToolResultPart parts (Anthropic's arrive beside reminder text
// in a user message), and the OpenAI chat encoder already splits them out —
// this encoder must do the same or the model never sees the tool output.
package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func decodeResponsesInput(t *testing.T, raw []byte) (messages []struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	CallID  string          `json:"call_id"`
	Output  json.RawMessage `json:"output"`
	Content json.RawMessage `json:"content"`
}) {
	t.Helper()
	var w struct {
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := json.Unmarshal(w.Input, &messages); err != nil {
		t.Fatalf("unmarshal input %s: %v", w.Input, err)
	}
	return messages
}

func TestResponsesRequest_AnthropicToolResultBecomesCallOutput(t *testing.T) {
	req := ir.Request{
		Model: "m",
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "hi"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				ir.ToolCallPart{ID: "toolu_1", Name: "Bash", Input: json.RawMessage(`{}`)},
			}},
			{Role: ir.RoleUser, Parts: []ir.Part{
				ir.ToolResultPart{ToolUseID: "toolu_1", Content: []ir.Part{
					ir.TextPart{Text: "PROXYLLM-TOOL-OUTPUT-MARKER"},
				}},
			}},
		},
	}
	out, err := ResponsesCodec{}.EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	messages := decodeResponsesInput(t, out)
	var result []string
	var types []string
	for _, m := range messages {
		types = append(types, m.Type)
		if m.Type != "function_call_output" {
			continue
		}
		if len(result) > 0 {
			t.Fatalf("two function_call_output items: %s", out)
		}
		result = []string{m.CallID, string(m.Output)}
	}
	if len(result) == 0 {
		t.Fatalf("input types = %v, want a function_call_output", types)
	}
	if result[0] != "toolu_1" {
		t.Errorf("function_call_output call_id = %q, want toolu_1", result[0])
	}
	if !strings.Contains(result[1], "PROXYLLM-TOOL-OUTPUT-MARKER") {
		t.Errorf("function_call_output output = %s, want the tool output", result[1])
	}
}

func TestResponsesRequest_ToolResultBesideTextSplits(t *testing.T) {
	req := ir.Request{
		Model: "m",
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{
				ir.ToolResultPart{ToolUseID: "call_a", Content: []ir.Part{ir.TextPart{Text: "A-OUTPUT"}}},
				ir.TextPart{Text: "reminder text"},
			}},
		},
	}
	out, err := ResponsesCodec{}.EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	messages := decodeResponsesInput(t, out)
	if len(messages) != 2 {
		t.Fatalf("items = %d, want 2 (function_call_output, user): %s", len(messages), out)
	}
	if messages[0].Type != "function_call_output" || messages[0].CallID != "call_a" {
		t.Errorf("item 0 = %s call_id %q, want function_call_output call_a", messages[0].Type, messages[0].CallID)
	}
	if messages[1].Type != "message" || messages[1].Role != "user" ||
		!strings.Contains(string(messages[1].Content), "reminder text") {
		t.Errorf("item 1 = %s %s %s, want user message with the reminder text", messages[1].Type, messages[1].Role, messages[1].Content)
	}
}
