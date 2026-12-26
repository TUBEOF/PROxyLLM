package openai_test

// web_search_call contract (RED-GREEN): the Responses surface renders an
// emulated web search as the item the real API emits — verified 2026-11-02
// against the official SDK types and openresponses.org. Expectations derive
// from the official contract, never from this encoder's behaviour.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
	oa "github.com/tubeof/proxyllm/internal/translate/openai"
)

func TestEncodeResponse_WebSearchCallItem(t *testing.T) {
	raw, err := oa.ResponsesCodec{}.EncodeResponse(ir.Response{
		ID:    "resp_1",
		Model: "gpt-test",
		Content: []ir.Part{
			ir.ServerToolUsePart{
				ID:    "ws_1",
				Name:  "web_search",
				Input: json.RawMessage(`{"query":"wetter köln morgen"}`),
			},
			ir.ServerToolResultPart{ToolUseID: "ws_1", ToolName: "web_search"},
			ir.TextPart{Text: "Tomorrow: 12C, dry."},
		},
	})
	if err != nil {
		t.Fatalf("EncodeResponse: %v", err)
	}
	var doc struct {
		Output []struct {
			Type   string `json:"type"`
			ID     string `json:"id"`
			Status string `json:"status"`
			Action *struct {
				Type  string `json:"type"`
				Query string `json:"query"`
			} `json:"action"`
		} `json:"output"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode: %v (%s)", err, raw)
	}
	if len(doc.Output) < 2 {
		t.Fatalf("output = %+v, want the search item then the message", doc.Output)
	}
	item := doc.Output[0]
	if item.Type != "web_search_call" {
		t.Fatalf("output[0].type = %q, want web_search_call (%s)", item.Type, raw)
	}
	if item.ID != "ws_1" {
		t.Errorf("output[0].id = %q, want ws_1", item.ID)
	}
	if item.Status != "completed" {
		t.Errorf("output[0].status = %q, want completed", item.Status)
	}
	if item.Action == nil || item.Action.Type != "search" || item.Action.Query != "wetter köln morgen" {
		t.Errorf("output[0].action = %+v, want search with the model's query", item.Action)
	}
	if !strings.Contains(string(raw), `{"type":"output_text","text":"Tomorrow: 12C, dry.","annotations":[],"logprobs":[]}`) {
		t.Errorf("the final message was lost: %s", raw)
	}
}

func TestEncodeResponse_WebSearchReplayRoundTrip(t *testing.T) {
	// A client replaying the previous turn's search item must reach the
	// upstream conversation instead of being dropped: input→IR→encode
	// round-trips the item (the contract's restore-into-context path).
	in := []byte(`{"model":"gpt-test","input":[
		{"type":"message","role":"user","content":"und morgen?"},
		{"type":"web_search_call","id":"ws_9","status":"completed","action":{"type":"search","query":"wetter köln"}}
	]}`)
	req, err := oa.ResponsesCodec{}.DecodeRequest(in)
	if err != nil {
		t.Fatalf("DecodeRequest: %v", err)
	}
	var found bool
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			if c, ok := p.(ir.ServerToolUsePart); ok && c.Name == "web_search" && c.ID == "ws_9" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("the replayed web_search_call is lost after decode: %+v", req.Messages)
	}
	// Re-encode: the item renders back with the stored query; the answer
	// conversation keeps its order.
	raw, err := oa.ResponsesCodec{}.EncodeRequest(req)
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	var doc struct {
		Input []struct {
			Type   string `json:"type"`
			ID     string `json:"id"`
			Action *struct {
				Type  string `json:"type"`
				Query string `json:"query"`
			} `json:"action"`
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("re-decode: %v (%s)", err, raw)
	}
	ok := false
	for _, it := range doc.Input {
		if it.Type == "web_search_call" && it.ID == "ws_9" && it.Action != nil && it.Action.Query == "wetter köln" {
			ok = true
		}
	}
	if !ok {
		t.Fatalf("the re-encoded request lost the search item: %s", raw)
	}
}

// TestStreamEncode_WebSearchCallLifecycle: the search item's lifecycle rides
// the stream in order — item added, in_progress, searching, item done,
// completed — each event addressing the item by item_id/output_index and
// carrying its own consecutive sequence_number (streaming-events reference,
// accessed 2026-12-15).
func TestStreamEncode_WebSearchCallLifecycle(t *testing.T) {
	events := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-test"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.ServerToolUsePart{
			ID: "ws_1", Name: "web_search",
			Input: json.RawMessage(`{"query":"wetter köln morgen"}`),
		}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.BlockStart, Index: 1, Part: ir.TextPart{}},
		{Type: ir.Delta, Index: 1, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "answer"}},
		{Type: ir.BlockStop, Index: 1},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{Usage: ir.Usage{InputTokens: 3, OutputTokens: 7}}},
	}
	evs := parseSSEEvents(t, encodeResponsesAll(t, events))

	type searchEvent struct {
		Type        string `json:"type"`
		ItemID      string `json:"item_id"`
		OutputIndex *int   `json:"output_index"`
		Item        struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"item"`
	}

	// Every event names itself and the sequence_number series is gapless.
	for i, ev := range evs {
		var d struct {
			Type           string `json:"type"`
			SequenceNumber *int   `json:"sequence_number"`
		}
		if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
			t.Fatalf("event %d (%s) is not JSON: %v", i, ev.Name, err)
		}
		if d.Type != ev.Name {
			t.Errorf("event %d: SSE name %q != payload type %q", i, ev.Name, d.Type)
		}
		if d.SequenceNumber == nil {
			t.Fatalf("event %d (%s) carries no sequence_number", i, ev.Name)
		}
		if *d.SequenceNumber != i {
			t.Errorf("event %d (%s): sequence_number = %d, want %d (gapless)", i, ev.Name, *d.SequenceNumber, i)
		}
	}

	want := []string{
		"response.output_item.added",
		"response.web_search_call.in_progress",
		"response.web_search_call.searching",
		"response.output_item.done",
		"response.web_search_call.completed",
	}
	var lifecycle []string
	var itemID string
	for _, ev := range evs {
		var d searchEvent
		if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
			t.Fatalf("decode %s: %v", ev.Name, err)
		}
		isItem := d.Type == "response.output_item.added" || d.Type == "response.output_item.done"
		if isItem && d.Item.Type != "web_search_call" {
			continue
		}
		switch d.Type {
		case "response.output_item.added", "response.output_item.done":
			lifecycle = append(lifecycle, d.Type)
			itemID = d.Item.ID
			if itemID != "ws_0" {
				t.Errorf("%s item.id = %q, want ws_0", d.Type, itemID)
			}
		case "response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed":
			lifecycle = append(lifecycle, d.Type)
			if d.ItemID != itemID {
				t.Errorf("%s item_id = %q, want %q", d.Type, d.ItemID, itemID)
			}
			if d.OutputIndex == nil || *d.OutputIndex != 0 {
				t.Errorf("%s output_index = %v, want 0", d.Type, d.OutputIndex)
			}
		}
	}
	if len(lifecycle) != len(want) {
		t.Fatalf("web search lifecycle = %v, want %v", lifecycle, want)
	}
	for i := range want {
		if lifecycle[i] != want[i] {
			t.Fatalf("web search lifecycle = %v, want %v", lifecycle, want)
		}
	}
}

// TestStreamEncode_WebFetchHasNoSearchLifecycle: a page fetch has no
// web_search_call item on this wire, so neither the item nor its lifecycle
// events appear; the answer that follows still streams.
func TestStreamEncode_WebFetchHasNoSearchLifecycle(t *testing.T) {
	events := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-test"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.ServerToolUsePart{
			ID: "wf_1", Name: "web_fetch",
			Input: json.RawMessage(`{"url":"https://example.com"}`),
		}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.BlockStart, Index: 1, Part: ir.TextPart{}},
		{Type: ir.Delta, Index: 1, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "answer"}},
		{Type: ir.BlockStop, Index: 1},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
	}
	evs := parseSSEEvents(t, encodeResponsesAll(t, events))
	var sawText bool
	for _, ev := range evs {
		if strings.Contains(ev.Name, "web_search") || strings.Contains(ev.Data, "web_search_call") {
			t.Fatalf("web_fetch leaked a web search event: %s %s", ev.Name, ev.Data)
		}
		if ev.Name == "response.output_text.delta" && strings.Contains(ev.Data, `"delta":"answer"`) {
			sawText = true
		}
	}
	if !sawText {
		t.Fatalf("the answer after the fetch did not stream: %+v", evs)
	}
}

func TestStreamEncode_WebSearchCallItem(t *testing.T) {
	events := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-test"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.ServerToolUsePart{
			ID: "ws_1", Name: "web_search",
			Input: json.RawMessage(`{"query":"wetter köln morgen"}`),
		}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.BlockStart, Index: 1, Part: ir.TextPart{}},
		{Type: ir.Delta, Index: 1, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "answer"}},
		{Type: ir.BlockStop, Index: 1},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{Usage: ir.Usage{InputTokens: 3, OutputTokens: 7}}},
	}
	out := string(encodeResponsesAll(t, events))
	for _, want := range []string{
		`"type":"web_search_call"`,
		`"id":"ws_0"`,
		`"status":"in_progress"`,
		`"query":"wetter köln morgen"`,
		`"type":"search"`,
		`"status":"completed"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stream %q missing %q", out, want)
		}
	}
	if strings.Count(out, `"type":"web_search_call"`) != 3 {
		t.Errorf("web_search_call items = %d, want 3 (added + done + completed snapshot)",
			strings.Count(out, `"type":"web_search_call"`))
	}
}
