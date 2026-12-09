// The Ollama wire's tool-result contract, derived from the /api/chat
// reference (docs.ollama.com, accessed 2026-12-06): a tool result rides a
// role:"tool" message. Anthropic decodes tool_result blocks into a user
// message (often beside reminder text), and the OpenAI chat encoder already
// splits that shape out — this encoder must do the same or native Ollama
// models never see the tool output.
package ollama

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func TestOllamaRequest_AnthropicToolResultBecomesToolMessage(t *testing.T) {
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
	out, err := (Codec{}).EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var w struct {
		Messages []wireMessage `json:"messages"`
	}
	if err := json.Unmarshal(out, &w); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var got []string
	for _, m := range w.Messages {
		got = append(got, m.Role+":"+m.Content)
	}
	joined := strings.Join(got, " | ")
	if len(w.Messages) != 3 {
		t.Fatalf("messages = %d (%s), want 3 (user, assistant, tool)", len(w.Messages), joined)
	}
	tool := w.Messages[2]
	if tool.Role != "tool" || !strings.Contains(tool.Content, "PROXYLLM-TOOL-OUTPUT-MARKER") {
		t.Errorf("message 2 = %s:%s, want tool with the tool output", tool.Role, tool.Content)
	}
}

func TestOllamaRequest_ToolResultBesideTextSplits(t *testing.T) {
	req := ir.Request{
		Model: "m",
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{
				ir.ToolResultPart{ToolUseID: "call_a", Content: []ir.Part{ir.TextPart{Text: "A-OUTPUT"}}},
				ir.TextPart{Text: "reminder text"},
			}},
		},
	}
	out, err := (Codec{}).EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var w struct {
		Messages []wireMessage `json:"messages"`
	}
	if err := json.Unmarshal(out, &w); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(w.Messages) != 2 {
		t.Fatalf("messages = %d, want 2 (tool, user): %s", len(w.Messages), out)
	}
	if w.Messages[0].Role != "tool" || !strings.Contains(w.Messages[0].Content, "A-OUTPUT") {
		t.Errorf("message 0 = %s:%s, want tool with the output", w.Messages[0].Role, w.Messages[0].Content)
	}
	if w.Messages[1].Role != "user" || !strings.Contains(w.Messages[1].Content, "reminder text") {
		t.Errorf("message 1 = %s:%s, want user with the reminder text", w.Messages[1].Role, w.Messages[1].Content)
	}
}
