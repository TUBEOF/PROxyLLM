package openai

// A client replaying an earlier turn's server-tool blocks (the Anthropic
// shape: server_tool_use + web_search_tool_result in the assistant turn)
// reaches a Responses upstream as the model's own web_search_call item and
// nothing else: results are output the client opts into (include
// web_search_call.results), not conversation input, so the result's address,
// title and model-facing payload never ride the request.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func TestEncodeRequest_ServerToolResultIsNotSentToResponsesUpstream(t *testing.T) {
	const callID = "srvtoolu_01Ab3cD4eF5g6h7I8j9k"
	result := ir.ServerToolResultPart{
		ToolUseID: callID,
		ToolName:  "web_search",
		Search: []ir.WebSearchResultItem{{
			URL:     "https://go.dev/dl/",
			Title:   "Downloads - The Go Programming Language",
			PageAge: "2026-09-01",
			Snippet: "Go 1.26.0 is the latest release.",
		}},
	}
	req := ir.Request{
		Model: "m",
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "what is the latest Go release?"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				ir.ServerToolUsePart{
					ID:    callID,
					Name:  "web_search",
					Input: json.RawMessage(`{"query":"latest Go release"}`),
				},
				result,
			}},
		},
	}
	out, err := ResponsesCodec{}.EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	type inputItem struct {
		Type    string          `json:"type"`
		ID      string          `json:"id"`
		Status  string          `json:"status"`
		CallID  string          `json:"call_id"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
		Output  json.RawMessage `json:"output"`
		Action  *struct {
			Query string `json:"query"`
		} `json:"action"`
	}
	var doc struct {
		Input []inputItem `json:"input"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, out)
	}
	items := doc.Input
	if len(items) != 2 {
		t.Fatalf("input items = %d, want 2 (user message, web_search_call; no item from the result): %s", len(items), out)
	}
	search := items[1]
	if search.Type != "web_search_call" || search.ID != callID || search.Status != "completed" {
		t.Fatalf("items[1] = %+v, want the model's completed web_search_call item", search)
	}
	if search.Action == nil || search.Action.Query != "latest Go release" {
		t.Errorf("web_search_call action = %+v, want the replayed search query", search.Action)
	}
	payload := ir.ServerToolResultPayload(ir.ToolCallPart{ID: callID, Name: "web_search"}, result)
	for _, gone := range []string{result.Search[0].URL, result.Search[0].Title, payload} {
		if strings.Contains(string(out), gone) {
			t.Errorf("the result reached the upstream input (%q): %s", gone, out)
		}
	}
	for _, it := range items {
		if it.Type == "function_call_output" || it.CallID != "" || it.Output != nil {
			t.Errorf("item %+v is a tool-result entry; the result must not be sent", it)
		}
	}
}
