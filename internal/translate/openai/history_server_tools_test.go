package openai

// A client that replays an earlier answer's server-tool blocks in the
// history (the Anthropic shape: server_tool_use + web_search_tool_result in
// the assistant turn) reaches a chat target through the function exchange:
// the use is a tool call on the assistant message, the result a role:"tool"
// message keyed by the same call id. Without it the model never sees where
// its earlier answer came from.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

type chatHistoryMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

func decodeChatHistory(t *testing.T, raw []byte) []chatHistoryMessage {
	t.Helper()
	var wire struct {
		Messages []chatHistoryMessage `json:"messages"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return wire.Messages
}

func TestEncodeRequest_ServerToolHistorySurvivesChatWire(t *testing.T) {
	req := ir.Request{
		Model: "m",
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "what is the latest Go release?"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				ir.ServerToolUsePart{
					ID:    "srvtoolu_01Ab3cD4eF5g6h7I8j9k",
					Name:  "web_search",
					Input: json.RawMessage(`{"query":"latest Go release"}`),
				},
				ir.ServerToolResultPart{
					ToolUseID: "srvtoolu_01Ab3cD4eF5g6h7I8j9k",
					ToolName:  "web_search",
					Search: []ir.WebSearchResultItem{{
						URL:     "https://go.dev/dl/",
						Title:   "Downloads - The Go Programming Language",
						PageAge: "2026-09-01",
						Snippet: "Go 1.26.0 is the latest release.",
					}},
				},
				ir.TextPart{Text: "The latest Go release is 1.26.0."},
			}},
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "thanks"}}},
		},
	}
	out, err := Codec{}.EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	msgs := decodeChatHistory(t, out)
	if len(msgs) != 4 {
		t.Fatalf("messages = %d, want 4 (user, assistant, tool, user): %s", len(msgs), out)
	}
	assistant := msgs[1]
	if assistant.Role != "assistant" || len(assistant.ToolCalls) != 1 {
		t.Fatalf("assistant message = %+v, want role assistant with one tool call", assistant)
	}
	call := assistant.ToolCalls[0]
	if call.ID != "srvtoolu_01Ab3cD4eF5g6h7I8j9k" || call.Type != "function" || call.Function.Name != "web_search" {
		t.Errorf("tool call = %+v, want function web_search carrying the server-tool id", call)
	}
	if !strings.Contains(call.Function.Arguments, "latest Go release") {
		t.Errorf("tool call arguments = %q, want the search query", call.Function.Arguments)
	}
	tool := msgs[2]
	if tool.Role != "tool" || tool.ToolCallID != "srvtoolu_01Ab3cD4eF5g6h7I8j9k" {
		t.Fatalf("message after the assistant turn = %+v, want role tool with the call id", tool)
	}
	content := string(tool.Content)
	if !strings.Contains(content, "https://go.dev/dl/") {
		t.Errorf("tool content = %s, want the result's address", content)
	}
	if !strings.Contains(content, "Downloads - The Go Programming Language") {
		t.Errorf("tool content = %s, want the result's title", content)
	}
	if !strings.Contains(content, "srvtoolu_01Ab3cD4eF5g6h7I8j9k") {
		t.Errorf("tool content = %s, want the payload's tool_use_id", content)
	}
	last := msgs[3]
	if last.Role != "user" || !strings.Contains(string(last.Content), "thanks") {
		t.Errorf("last message = %+v, want the unchanged user turn", last)
	}
}

func TestEncodeRequest_ServerToolResultInUserMessage(t *testing.T) {
	// The Anthropic reference shape keeps the server-tool result in the
	// user turn that follows the answer. A chat upstream requires every
	// function call answered, so the result rides the wire there too.
	req := ir.Request{
		Model: "m",
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "what is the latest Go release?"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				ir.ServerToolUsePart{
					ID:    "srvtoolu_01Ab3cD4eF5g6h7I8j9k",
					Name:  "web_search",
					Input: json.RawMessage(`{"query":"latest Go release"}`),
				},
				ir.TextPart{Text: "let me look that up."},
			}},
			{Role: ir.RoleUser, Parts: []ir.Part{
				ir.ServerToolResultPart{
					ToolUseID: "srvtoolu_01Ab3cD4eF5g6h7I8j9k",
					ToolName:  "web_search",
					Search: []ir.WebSearchResultItem{{
						URL:     "https://go.dev/dl/",
						Title:   "Downloads - The Go Programming Language",
						PageAge: "2026-09-01",
						Snippet: "Go 1.26.0 is the latest release.",
					}},
				},
				ir.TextPart{Text: "and now my actual question"},
			}},
		},
	}
	out, err := Codec{}.EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	msgs := decodeChatHistory(t, out)
	if len(msgs) != 4 {
		t.Fatalf("messages = %d, want 4 (user, assistant, tool, user): %s", len(msgs), out)
	}
	roles := []string{}
	for _, m := range msgs {
		roles = append(roles, m.Role)
	}
	if strings.Join(roles, ",") != "user,assistant,tool,user" {
		t.Fatalf("roles = %v, want user,assistant,tool,user", roles)
	}
	tool := msgs[2]
	if tool.Role != "tool" || tool.ToolCallID != "srvtoolu_01Ab3cD4eF5g6h7I8j9k" {
		t.Fatalf("third message = %+v, want role tool answering the server-tool call", tool)
	}
	content := string(tool.Content)
	if !strings.Contains(content, "https://go.dev/dl/") {
		t.Errorf("tool content = %s, want the result's address", content)
	}
	if !strings.Contains(content, "Downloads - The Go Programming Language") {
		t.Errorf("tool content = %s, want the result's title", content)
	}
	if !strings.Contains(content, "srvtoolu_01Ab3cD4eF5g6h7I8j9k") {
		t.Errorf("tool content = %s, want the payload's tool_use_id", content)
	}
	last := msgs[3]
	if last.Role != "user" || !strings.Contains(string(last.Content), "and now my actual question") {
		t.Errorf("last message = %+v, want the remaining user text", last)
	}
}

func TestEncodeRequest_ServerToolHistoryMintsCallID(t *testing.T) {
	req := ir.Request{
		Model: "m",
		Messages: []ir.Message{
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				ir.ServerToolUsePart{Name: "web_fetch", Input: json.RawMessage(`{"url":"https://example.test/"}`)},
				ir.ServerToolResultPart{
					ToolName: "web_fetch",
					Fetch:    &ir.WebFetchContent{URL: "https://example.test/", Title: "Example"},
				},
			}},
		},
	}
	out, err := Codec{}.EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	msgs := decodeChatHistory(t, out)
	if len(msgs) != 2 {
		t.Fatalf("messages = %d, want 2 (assistant, tool): %s", len(msgs), out)
	}
	if len(msgs[0].ToolCalls) != 1 {
		t.Fatalf("assistant tool calls = %d, want 1", len(msgs[0].ToolCalls))
	}
	minted := msgs[0].ToolCalls[0].ID
	if minted != "call_0" {
		t.Errorf("minted call id = %q, want call_0 (the existing pattern)", minted)
	}
	if msgs[1].Role != "tool" || msgs[1].ToolCallID != minted {
		t.Errorf("tool message = %+v, want tool_call_id %q (the minted id)", msgs[1], minted)
	}
}
