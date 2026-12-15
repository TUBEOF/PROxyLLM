package e2e

// Matrix extras: the web-tool exchange as a real client replays it. The
// Anthropic surface answers an emulated web_search in the server-tool shape
// (server_tool_use + web_search_tool_result); the next request carries those
// blocks back — Claude Code does — without the page content the client wire
// has no field for. A chat upstream must still receive the result's address
// and title, plus the excerpt the tool-result cache restores.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"
)

const (
	historyReplayQuery   = "weather in Cologne tomorrow"
	historyReplayURL     = "https://example.test/cologne"
	historyReplayTitle   = "Cologne forecast"
	historyReplaySnippet = "12C sunny tomorrow"
	historyReplayFollow  = "Which source did you use?"
)

// TestMatrix_WebEmulation_HistoryReplay runs the two-turn flow a client
// makes of the Anthropic surface: turn 1 answers through the emulated
// web_search the proxy performs, and turn 2 repeats the server-tool blocks
// back in the history. The second request the chat upstream receives must
// carry the search result's address and title — and, through the cache, the
// excerpt the replayed block does not.
func TestMatrix_WebEmulation_HistoryReplay(t *testing.T) {
	ctx := context.Background()
	up := upstream{ID: "chat-history-up", Type: "custom-openai"}
	e := newMatrixEnvEmulatedCached(t, up)

	// Turn 1, first round: the model calls the claimed web_search tool.
	// Exactly once, so the re-dispatch falls through to the text answer.
	e.ms.Upsert(t, once(expectation("OPENAI", up.ID, "/v1/chat/completions", map[string]any{
		"streaming":  true,
		"stopReason": "tool_calls",
		"toolCalls": []map[string]any{{
			"id":        "call_hist_1",
			"name":      "web_search",
			"arguments": `{"query":"` + historyReplayQuery + `"}`,
		}},
	})))
	// The web-tool backend answers the search.
	e.ms.Upsert(t, map[string]any{
		"httpRequest":  map[string]any{"method": "POST", "path": "/v2/search"},
		"httpResponse": map[string]any{"statusCode": 200, "body": `{"success":true,"data":{"web":[{"title":"Cologne forecast","url":"https://example.test/cologne","description":"12C sunny tomorrow"}]}}`},
	})
	// Turn 1's re-dispatch and turn 2 both read a text answer.
	e.ms.Upsert(t, expectation("OPENAI", up.ID, "/v1/chat/completions", chatCompletion(
		"Cologne: 12C sunny, see "+historyReplayURL, true)))

	// Turn 1: a streaming Messages request declaring Claude Code's WebSearch
	// client tool, which the claim serves as the emulated family.
	tools := []anthropic.ToolUnionParam{{
		OfTool: &anthropic.ToolParam{
			Name: "WebSearch",
			InputSchema: anthropic.ToolInputSchemaParam{
				Properties: map[string]any{"query": map[string]any{"type": "string"}},
			},
		},
	}}
	first := anthropic.MessageNewParams{
		MaxTokens: 256,
		Model:     up.ID,
		Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(historyReplayQuery))},
		Tools:     tools,
	}
	stream := e.anthrop.Messages.NewStreaming(ctx, first)
	toolID, answer, sawResult := drainWebStream(t, stream)
	if toolID == "" {
		t.Fatal("turn 1 carried no server_tool_use block to replay")
	}
	if !sawResult {
		t.Fatal("turn 1 carried no web_search_tool_result block to replay")
	}
	if !strings.Contains(answer, historyReplayURL) {
		t.Fatalf("turn 1 answer = %q, want the search-cited text", answer)
	}

	// Turn 2: the client sends the earlier exchange back, stripped exactly as
	// its wire carries it — address, title and no page content.
	history := anthropic.MessageParam{
		Role: anthropic.MessageParamRoleAssistant,
		Content: []anthropic.ContentBlockParamUnion{
			anthropic.NewServerToolUseBlock(toolID,
				map[string]any{"query": historyReplayQuery},
				anthropic.ServerToolUseBlockParamNameWebSearch),
			anthropic.NewWebSearchToolResultBlock([]anthropic.WebSearchResultBlockParam{{
				URL:   historyReplayURL,
				Title: historyReplayTitle,
			}}, toolID),
			anthropic.NewTextBlock(answer),
		},
	}
	second := anthropic.MessageNewParams{
		MaxTokens: 256,
		Model:     up.ID,
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(historyReplayQuery)),
			history,
			anthropic.NewUserMessage(anthropic.NewTextBlock(historyReplayFollow)),
		},
		Tools: tools,
	}
	stream = e.anthrop.Messages.NewStreaming(ctx, second)
	if _, answer, _ = drainWebStream(t, stream); !strings.Contains(answer, historyReplayURL) {
		t.Fatalf("turn 2 answer = %q, want the follow-up text", answer)
	}

	// The second turn's chat request is the one carrying the follow-up; it
	// must keep the replayed exchange as a function call and its tool answer.
	body := chainedUpstreamBody(t, e, "/v1/chat/completions", historyReplayFollow)
	var wire struct {
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &wire); err != nil {
		t.Fatalf("turn 2 upstream body is not JSON: %v (%s)", err, body)
	}
	var callSeen, resultSeen bool
	for _, m := range wire.Messages {
		if m.Role == "assistant" {
			for _, call := range m.ToolCalls {
				if call.ID == toolID && call.Function.Name == "web_search" {
					callSeen = true
				}
			}
		}
		if m.Role != "tool" || m.ToolCallID != toolID {
			continue
		}
		resultSeen = true
		content := string(m.Content)
		for _, want := range []string{historyReplayURL, historyReplayTitle, historyReplaySnippet} {
			if !strings.Contains(content, want) {
				t.Errorf("turn 2 tool result lost %q: %s", want, content)
			}
		}
	}
	if !callSeen {
		t.Errorf("turn 2 upstream body carries no web_search call with the replayed id: %s", body)
	}
	if !resultSeen {
		t.Errorf("turn 2 upstream body carries no tool result for the replayed id: %s", body)
	}

	// The emulated search was served once, from the model's query.
	var searches int
	for _, r := range e.ms.Requests(t) {
		if r.Path != "/v2/search" {
			continue
		}
		searches++
		if got := upstreamJSON(t, r)["query"]; got != historyReplayQuery {
			t.Errorf("web-tool query = %v, want the model's query", got)
		}
	}
	if searches != 1 {
		t.Errorf("web-tool /v2/search requests = %d, want 1", searches)
	}
}

// drainWebStream reads one Messages stream to its end and returns the
// server_tool_use block's id, the answer text and whether a
// web_search_tool_result block arrived.
func drainWebStream(t *testing.T, stream *ssestream.Stream[anthropic.MessageStreamEventUnion]) (toolID, text string, sawResult bool) {
	t.Helper()
	defer func() { _ = stream.Close() }()
	var b strings.Builder
	for stream.Next() {
		ev := stream.Current()
		switch ev.Type {
		case "content_block_start":
			var raw struct {
				ContentBlock struct {
					Type      string `json:"type"`
					ID        string `json:"id"`
					ToolUseID string `json:"tool_use_id"`
				} `json:"content_block"`
			}
			if json.Unmarshal([]byte(ev.RawJSON()), &raw) == nil {
				switch raw.ContentBlock.Type {
				case "server_tool_use":
					toolID = raw.ContentBlock.ID
				case "web_search_tool_result":
					sawResult = true
				}
			}
		case "content_block_delta":
			if ev.Delta.Type == "text_delta" {
				b.WriteString(ev.Delta.Text)
			}
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("messages stream: %v", err)
	}
	return toolID, b.String(), sawResult
}
