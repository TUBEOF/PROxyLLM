// Server-tool history on the native /api/chat wire, derived from the pinned
// reference (ollama/ollama docs/api.md at b207a5a, read 2026-12-15): an
// assistant turn replays as tool_calls entries (function name plus OBJECT
// arguments) and its result as a role:"tool" message carrying tool_name and
// the result in content. The native wire defines no tool-call id, so neither
// message replays one.
package ollama

import (
	"encoding/json"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func TestEncodeRequest_ServerToolHistorySurvivesOllamaWire(t *testing.T) {
	const (
		query = "where does go test cache live"
		url   = "https://example.com/go-test-cache?ref=history"
		title = "The Go test cache"
	)
	req := ir.Request{
		Model: "llama3.3",
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "where did that answer come from?"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				ir.ServerToolUsePart{ID: "srvtoolu_1", Name: "web_search", Input: json.RawMessage(`{"query":"` + query + `"}`)},
				ir.TextPart{Text: "The cache lives under GOCACHE."},
			}},
			{Role: ir.RoleUser, Parts: []ir.Part{
				ir.ServerToolResultPart{ToolUseID: "srvtoolu_1", ToolName: "web_search",
					Search: []ir.WebSearchResultItem{{URL: url, Title: title, PageAge: "3 days"}}},
			}},
		},
	}
	out, err := (Codec{}).EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var w struct {
		Messages []struct {
			Role      string `json:"role"`
			Content   string `json:"content"`
			ToolName  string `json:"tool_name"`
			ToolCalls []struct {
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &w); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(w.Messages) != 3 {
		t.Fatalf("messages = %d, want 3 (user, assistant, tool): %s", len(w.Messages), out)
	}
	assistant := w.Messages[1]
	if assistant.Role != "assistant" || len(assistant.ToolCalls) != 1 {
		t.Fatalf("assistant = %+v, want one tool_calls entry", assistant)
	}
	call := assistant.ToolCalls[0].Function
	if call.Name != "web_search" {
		t.Errorf("tool_calls[0].function.name = %q, want web_search", call.Name)
	}
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(call.Arguments, &args); err != nil || args.Query != query {
		t.Errorf("tool_calls[0].function.arguments = %s (err %v), want query %q", call.Arguments, err, query)
	}
	tool := w.Messages[2]
	if tool.Role != "tool" || tool.ToolName != "web_search" {
		t.Fatalf("message 2 = %+v, want role tool with tool_name web_search", tool)
	}
	var payload struct {
		ToolUseID string `json:"tool_use_id"`
		Content   []struct {
			URL   string `json:"url"`
			Title string `json:"title"`
		} `json:"content"`
	}
	if err := json.Unmarshal([]byte(tool.Content), &payload); err != nil {
		t.Fatalf("tool content is not the result payload: %v (%s)", err, tool.Content)
	}
	if payload.ToolUseID != "srvtoolu_1" || len(payload.Content) != 1 ||
		payload.Content[0].URL != url || payload.Content[0].Title != title {
		t.Errorf("tool content = %s, want the search result for %s (%s)", tool.Content, url, title)
	}
}
