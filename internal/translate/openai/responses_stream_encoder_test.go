package openai_test

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
	oa "github.com/tubeof/proxyllm/internal/translate/openai"
	"github.com/tubeof/proxyllm/internal/translate/sse"
	"github.com/tubeof/proxyllm/internal/translate/testutil"
)

// Responses-API stream-encoder contract tests, RED-GREEN.
// The encoder must produce the Responses-API named-SSE wire format
// (developers.openai.com/api/docs/api-reference/responses-streaming,
// accessed 2026-09-10) such that the package's own fixture-verified stream
// decoder reconstructs the canonical events (round-trip discipline).
//
// Spec-derived wire assertions follow the golden fixture
// testdata/golden/openai/responses-stream.sse. The fixture carries the FULL
// response snapshot on response.created/response.in_progress/response.completed,
// but the canonical IR only preserves id+model+usage — the encoder mints a
// minimal-but-conformant snapshot, so the round trip compares event-by-event
// (named events + canonical semantics), not raw bytes. The exact named-event
// shapes (event: response.created, event: response.output_text.delta, etc.)
// ARE asserted verbatim.

// encodeResponsesAll runs evs through a fresh Responses encoder over a buffer
// and returns the wire bytes.
func encodeResponsesAll(t *testing.T, evs []ir.StreamEvent) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := oa.NewResponsesStreamEncoder(&buf)
	for _, ev := range evs {
		if err := enc.Write(context.Background(), ev); err != nil {
			t.Fatalf("Write(%s): %v", ev.Type, err)
		}
	}
	return buf.Bytes()
}

// parseSSEEvents parses an SSE byte stream into a list of (name, data) pairs
// for named events, skipping comments. Used to compare wire shapes
// event-by-event rather than raw bytes (the encoder's response snapshot is
// minimal — the IR does not carry instructions/temperature/etc.).
func parseSSEEvents(t *testing.T, raw []byte) []sseNamedEvent {
	t.Helper()
	r := sse.NewReader(bytes.NewReader(raw))
	var out []sseNamedEvent
	for {
		ev, err := r.Next()
		if err != nil {
			break
		}
		if ev.IsComment {
			continue
		}
		out = append(out, sseNamedEvent{Name: ev.Name, Data: ev.Data})
	}
	return out
}

type sseNamedEvent struct {
	Name string
	Data string
}

// sseDataResponse is a minimal shape to pull .type, .response.status and the
// text-event addressing fields out of a named event's data payload.
type sseDataResponse struct {
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
	Response       *struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Model  string `json:"model"`
		Usage  *struct {
			InputTokens         int `json:"input_tokens"`
			OutputTokens        int `json:"output_tokens"`
			TotalTokens         int `json:"total_tokens"`
			OutputTokensDetails *struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"output_tokens_details,omitempty"`
		} `json:"usage,omitempty"`
	} `json:"response,omitempty"`
	ItemID       string `json:"item_id,omitempty"`
	OutputIndex  int    `json:"output_index,omitempty"`
	ContentIndex int    `json:"content_index,omitempty"`
	Item         *struct {
		Type   string `json:"type"`
		ID     string `json:"id"`
		CallID string `json:"call_id"`
		Name   string `json:"name"`
	} `json:"item,omitempty"`
	Part *struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"part,omitempty"`
	SummaryIndex int    `json:"summary_index,omitempty"`
	Delta        string `json:"delta,omitempty"`
	Text         string `json:"text,omitempty"`
	Arguments    string `json:"arguments,omitempty"`
}

// captureSink records the payloads the non-SSE (WebSocket) transport writes.
type captureSink struct{ data []string }

func (s *captureSink) Event(_, data string) error { s.data = append(s.data, data); return nil }
func (s *captureSink) Comment(string) error       { return nil }

// A Start without an id — an upstream that names no response, like the
// native Ollama wire — still produces an addressable response: the encoder
// mints one with the Responses prefix, the same id rides every snapshot and
// ResponseID, and a set id is relayed verbatim. A transport-minted id
// (WebSocket, idFixed) is never replaced.
func TestResponsesStreamEncoder_StartWithoutIDMintsOne(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{Model: "gpt-5"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "Hi"}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
	}
	var buf bytes.Buffer
	enc := oa.NewResponsesStreamEncoder(&buf)
	for _, ev := range evs {
		if err := enc.Write(context.Background(), ev); err != nil {
			t.Fatalf("Write(%s): %v", ev.Type, err)
		}
	}
	events := parseSSEEvents(t, buf.Bytes())
	var created, completed string
	for _, ev := range events {
		var d sseDataResponse
		if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
			t.Fatalf("event %s data not JSON: %v (%s)", ev.Name, err, ev.Data)
		}
		switch ev.Name {
		case "response.created":
			created = d.Response.ID
		case "response.completed":
			completed = d.Response.ID
		}
	}
	if !strings.HasPrefix(created, "resp_") || created == "resp_" {
		t.Errorf("response.created id = %q, want a minted resp_ id", created)
	}
	if completed != created {
		t.Errorf("response.completed id = %q, want the created id %q", completed, created)
	}
	if got := enc.ResponseID(); got != created {
		t.Errorf("ResponseID() = %q, want the wire id %q", got, created)
	}

	// A set upstream id stays untouched.
	var buf2 bytes.Buffer
	enc2 := oa.NewResponsesStreamEncoder(&buf2)
	if err := enc2.Write(context.Background(), ir.StreamEvent{
		Type: ir.Start, Response: &ir.Response{ID: "resp_upstream", Model: "gpt-5"},
	}); err != nil {
		t.Fatalf("Write(Start): %v", err)
	}
	if got := enc2.ResponseID(); got != "resp_upstream" {
		t.Errorf("ResponseID() = %q, want the upstream id verbatim", got)
	}

	// The WebSocket transport's fixed id is never replaced by the snapshot.
	sink := &captureSink{}
	enc3 := oa.NewResponsesStreamEncoderWithID(sink, "resp_fixed")
	if err := enc3.Write(context.Background(), ir.StreamEvent{
		Type: ir.Start, Response: &ir.Response{ID: "resp_upstream", Model: "gpt-5"},
	}); err != nil {
		t.Fatalf("Write(Start): %v", err)
	}
	if got := enc3.ResponseID(); got != "resp_fixed" {
		t.Errorf("ResponseID() = %q, want the transport id resp_fixed", got)
	}
	var d sseDataResponse
	if err := json.Unmarshal([]byte(sink.data[0]), &d); err != nil {
		t.Fatalf("response.created data not JSON: %v (%s)", err, sink.data[0])
	}
	if d.Response.ID != "resp_fixed" {
		t.Errorf("response.created id = %q, want the transport id resp_fixed", d.Response.ID)
	}
}

// TestResponsesStreamEncode_FullSequenceRoundTrip: decode the golden fixture,
// re-encode the canonical events, and assert the output round-trips back
// through the decoder to the same canonical sequence. Also assert the exact
// named-event types are present in the encoded wire.
func TestResponsesStreamEncode_FullSequenceRoundTrip(t *testing.T) {
	wire := testutil.LoadGolden(t, "openai/responses-stream.sse")
	want := testutil.LoadExpectedEvents(t, "openai/responses-stream.expected.json")

	// Decode the golden fixture → canonical events.
	decoded := testutil.DrainStreamDecoder(t, oa.NewResponsesStreamDecoder(bytes.NewReader(wire)))

	// The decoded events must match the golden expected sequence (sanity:
	// the decoder is fixture-verified; this proves our input is correct).
	testutil.AssertEventsEqual(t, "openai/responses-stream.sse", want, decoded)

	// Re-encode the canonical events → wire.
	encoded := encodeResponsesAll(t, decoded)

	// Assert the exact named-event types appear.
	events := parseSSEEvents(t, encoded)
	wantNames := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_text.delta",
		"response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.completed",
	}
	if len(events) != len(wantNames) {
		t.Fatalf("encoded event count = %d, want %d; events=%+v", len(events), len(wantNames), events)
	}
	for i, want := range wantNames {
		if events[i].Name != want {
			t.Errorf("encoded event %d: name = %q, want %q", i, events[i].Name, want)
		}
	}

	// Round trip: the fixture-verified decoder must reconstruct the exact
	// canonical sequence from the encoded wire.
	got := testutil.DrainStreamDecoder(t, oa.NewResponsesStreamDecoder(bytes.NewReader(encoded)))
	testutil.AssertEventsEqual(t, "responses-stream-encoder round-trip", want, got)
}

// TestResponsesStreamEncode_TextEventSequence: a text stream emits the
// official event sequence with consecutive sequence_number values
// (developers.openai.com/api/reference/resources/responses/streaming-events,
// accessed 2026-12-15): response.created → response.in_progress →
// response.output_item.added → response.content_part.added →
// response.output_text.delta ×N → response.output_text.done →
// response.content_part.done → response.output_item.done →
// response.completed. The lifecycle events address the item by
// item_id/output_index and the part by content_index.
func TestResponsesStreamEncode_TextEventSequence(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-5"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "Hi"}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: " there!"}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
	}
	events := parseSSEEvents(t, encodeResponsesAll(t, evs))
	wantNames := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_text.delta",
		"response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.completed",
	}
	if len(events) != len(wantNames) {
		t.Fatalf("encoded event count = %d, want %d; events=%+v", len(events), len(wantNames), events)
	}
	byName := make(map[string]sseDataResponse)
	for i, ev := range events {
		if ev.Name != wantNames[i] {
			t.Errorf("encoded event %d: name = %q, want %q", i, ev.Name, wantNames[i])
		}
		var d sseDataResponse
		if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
			t.Fatalf("event %s data not JSON: %v (%s)", ev.Name, err, ev.Data)
		}
		if d.SequenceNumber != i {
			t.Errorf("event %s sequence_number = %d, want %d", ev.Name, d.SequenceNumber, i)
		}
		if d.Type != ev.Name {
			t.Errorf("event %s payload type = %q", ev.Name, d.Type)
		}
		byName[ev.Name] = d
	}

	itemID := byName["response.output_item.added"].Item.ID
	if !strings.HasPrefix(itemID, "msg_") {
		t.Fatalf("output_item.added item id = %q, want msg_ prefix", itemID)
	}
	cpAdded := byName["response.content_part.added"]
	if cpAdded.ItemID != itemID || cpAdded.OutputIndex != 0 || cpAdded.ContentIndex != 0 {
		t.Errorf("content_part.added addressing = %q/%d/%d, want %q/0/0",
			cpAdded.ItemID, cpAdded.OutputIndex, cpAdded.ContentIndex, itemID)
	}
	if cpAdded.Part == nil || cpAdded.Part.Type != "output_text" || cpAdded.Part.Text != "" {
		t.Errorf("content_part.added part = %+v, want an empty output_text part", cpAdded.Part)
	}

	textDone := byName["response.output_text.done"]
	if textDone.ItemID != itemID || textDone.OutputIndex != 0 || textDone.ContentIndex != 0 {
		t.Errorf("output_text.done addressing = %q/%d/%d, want %q/0/0",
			textDone.ItemID, textDone.OutputIndex, textDone.ContentIndex, itemID)
	}
	if textDone.Text != "Hi there!" {
		t.Errorf("output_text.done text = %q, want the assembled Hi there!", textDone.Text)
	}

	cpDone := byName["response.content_part.done"]
	if cpDone.ItemID != itemID || cpDone.OutputIndex != 0 || cpDone.ContentIndex != 0 {
		t.Errorf("content_part.done addressing = %q/%d/%d, want %q/0/0",
			cpDone.ItemID, cpDone.OutputIndex, cpDone.ContentIndex, itemID)
	}
	if cpDone.Part == nil || cpDone.Part.Type != "output_text" || cpDone.Part.Text != "Hi there!" {
		t.Errorf("content_part.done part = %+v, want output_text Hi there!", cpDone.Part)
	}

	if done := byName["response.output_item.done"]; done.Item == nil || done.Item.ID != itemID {
		t.Errorf("output_item.done item = %+v, want %q", done.Item, itemID)
	}
}

// TestResponsesStreamEncode_CreatedSnapshotShape: response.created and the
// response.in_progress that follows it carry the full response snapshot with
// id, object:"response", status:"in_progress", model, and usage:null
// (fixture lines 2, 5).
func TestResponsesStreamEncode_CreatedSnapshotShape(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{
			ID:    "resp_abc123",
			Model: "gpt-5",
		}},
	}
	encoded := encodeResponsesAll(t, evs)
	events := parseSSEEvents(t, encoded)
	if len(events) != 2 || events[0].Name != "response.created" || events[1].Name != "response.in_progress" {
		t.Fatalf("events = %+v, want response.created then response.in_progress", events)
	}
	var ip sseDataResponse
	if err := json.Unmarshal([]byte(events[1].Data), &ip); err != nil {
		t.Fatalf("unmarshal response.in_progress data: %v", err)
	}
	if ip.Type != "response.in_progress" || ip.Response == nil || ip.Response.ID != "resp_abc123" || ip.Response.Status != "in_progress" {
		t.Errorf("response.in_progress = %+v, want the in_progress snapshot for resp_abc123", ip)
	}
	if !strings.Contains(events[1].Data, `"usage":null`) {
		t.Errorf("response.in_progress must carry usage:null, got: %s", events[1].Data)
	}
	var d sseDataResponse
	if err := json.Unmarshal([]byte(events[0].Data), &d); err != nil {
		t.Fatalf("unmarshal response.created data: %v", err)
	}
	if d.Type != "response.created" {
		t.Errorf("type = %q, want response.created", d.Type)
	}
	if d.Response == nil {
		t.Fatal("response snapshot missing")
	}
	if d.Response.ID != "resp_abc123" {
		t.Errorf("response.id = %q, want resp_abc123", d.Response.ID)
	}
	if d.Response.Model != "gpt-5" {
		t.Errorf("response.model = %q, want gpt-5", d.Response.Model)
	}
	if d.Response.Status != "in_progress" {
		t.Errorf("response.status = %q, want in_progress", d.Response.Status)
	}
	// usage must be JSON null on response.created (fixture line 2).
	if !strings.Contains(events[0].Data, `"usage":null`) {
		t.Errorf("response.created must carry usage:null, got: %s", events[0].Data)
	}
	// object must be "response" (fixture line 2).
	if !strings.Contains(events[0].Data, `"object":"response"`) {
		t.Errorf("response.created must carry object:\"response\", got: %s", events[0].Data)
	}
}

// TestResponsesStreamEncode_MessageItemShape: BlockStart with ir.TextPart →
// response.output_item.added with {item:{id:"msg_...", type:"message",
// status:"in_progress", role:"assistant", content:[]}} (fixture line 8).
func TestResponsesStreamEncode_MessageItemShape(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-5"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
	}
	encoded := encodeResponsesAll(t, evs)
	events := parseSSEEvents(t, encoded)

	// Find the output_item.added event.
	var added *sseNamedEvent
	for i := range events {
		if events[i].Name == "response.output_item.added" {
			added = &events[i]
			break
		}
	}
	if added == nil {
		t.Fatalf("no response.output_item.added in %v", events)
	}
	var d sseDataResponse
	if err := json.Unmarshal([]byte(added.Data), &d); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if d.OutputIndex != 0 {
		t.Errorf("output_index = %d, want 0", d.OutputIndex)
	}
	if d.Item == nil {
		t.Fatal("item missing")
	}
	if d.Item.Type != "message" {
		t.Errorf("item.type = %q, want message", d.Item.Type)
	}
	if d.Item.ID == "" || !strings.HasPrefix(d.Item.ID, "msg_") {
		t.Errorf("item.id = %q, want msg_ prefix", d.Item.ID)
	}
	// content must be an empty array (fixture line 8).
	if !strings.Contains(added.Data, `"content":[]`) {
		t.Errorf("item.content must be [], got: %s", added.Data)
	}
	if !strings.Contains(added.Data, `"status":"in_progress"`) {
		t.Errorf("item.status must be in_progress, got: %s", added.Data)
	}
	if !strings.Contains(added.Data, `"role":"assistant"`) {
		t.Errorf("item.role must be assistant, got: %s", added.Data)
	}
}

// TestResponsesStreamEncode_TextDeltaShape: Delta(text) →
// response.output_text.delta with {item_id, output_index, content_index,
// delta} (fixture line 14).
func TestResponsesStreamEncode_TextDeltaShape(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-5"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "Hi"}},
	}
	encoded := encodeResponsesAll(t, evs)
	events := parseSSEEvents(t, encoded)

	var delta *sseNamedEvent
	for i := range events {
		if events[i].Name == "response.output_text.delta" {
			delta = &events[i]
			break
		}
	}
	if delta == nil {
		t.Fatalf("no response.output_text.delta in %v", events)
	}
	var d sseDataResponse
	if err := json.Unmarshal([]byte(delta.Data), &d); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if d.Type != "response.output_text.delta" {
		t.Errorf("type = %q, want response.output_text.delta", d.Type)
	}
	if d.Delta != "Hi" {
		t.Errorf("delta = %q, want Hi", d.Delta)
	}
	if d.OutputIndex != 0 {
		t.Errorf("output_index = %d, want 0", d.OutputIndex)
	}
	if !strings.Contains(delta.Data, `"item_id":"`) {
		t.Errorf("item_id missing, got: %s", delta.Data)
	}
	if !strings.Contains(delta.Data, `"content_index":0`) {
		t.Errorf("content_index missing/wrong, got: %s", delta.Data)
	}
}

// TestResponsesStreamEncode_CompletedShape: MessageDelta →
// response.completed with status:"completed", usage mapped from IR, and
// output array mirroring the emitted message item (fixture line 29).
// Done is a no-op (the stream ends with response.completed).
func TestResponsesStreamEncode_CompletedShape(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-5"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "Hi"}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{
			StopReason: ir.StopEndTurn,
			Usage:      ir.Usage{InputTokens: 37, OutputTokens: 11, ReasoningTokens: 0},
		}},
		{Type: ir.Done},
	}
	encoded := encodeResponsesAll(t, evs)
	events := parseSSEEvents(t, encoded)

	// The last event must be response.completed (not a separate done event).
	if len(events) == 0 {
		t.Fatal("no events emitted")
	}
	last := events[len(events)-1]
	if last.Name != "response.completed" {
		t.Fatalf("last event = %q, want response.completed", last.Name)
	}
	var d sseDataResponse
	if err := json.Unmarshal([]byte(last.Data), &d); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if d.Type != "response.completed" {
		t.Errorf("type = %q, want response.completed", d.Type)
	}
	if d.Response == nil {
		t.Fatal("response snapshot missing")
	}
	if d.Response.Status != "completed" {
		t.Errorf("status = %q, want completed", d.Response.Status)
	}
	if d.Response.Usage == nil {
		t.Fatal("usage missing on response.completed")
	}
	if d.Response.Usage.InputTokens != 37 || d.Response.Usage.OutputTokens != 11 {
		t.Errorf("usage in/out = %d/%d, want 37/11", d.Response.Usage.InputTokens, d.Response.Usage.OutputTokens)
	}
	if d.Response.Usage.TotalTokens != 48 {
		t.Errorf("total_tokens = %d, want 48", d.Response.Usage.TotalTokens)
	}
	if d.Response.Usage.OutputTokensDetails == nil ||
		d.Response.Usage.OutputTokensDetails.ReasoningTokens != 0 {
		t.Errorf("output_tokens_details.reasoning_tokens wrong, got: %+v", d.Response.Usage.OutputTokensDetails)
	}
	// output array must contain the completed message item (fixture line 29).
	if !strings.Contains(last.Data, `"output":[{`) {
		t.Errorf("response.completed must carry output array with items, got: %s", last.Data)
	}
	if !strings.Contains(last.Data, `"type":"message"`) {
		t.Errorf("output must contain a message item, got: %s", last.Data)
	}
	if !strings.Contains(last.Data, `"status":"completed"`) {
		t.Errorf("output item must have status completed, got: %s", last.Data)
	}
}

// ---- mappings NOT covered by the golden fixture (meta.json note) ----

// TestResponsesStreamEncode_FunctionCallItem: BlockStart with
// ir.ToolCallPart → response.output_item.added with
// {type:"function_call", call_id, name}; Delta(tool_input) →
// response.function_call_arguments.delta.
func TestResponsesStreamEncode_FunctionCallItem(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-5"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.ToolCallPart{
			ID:   "call_1",
			Name: "get_weather",
		}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{
			Kind:        ir.DeltaToolInput,
			PartialJSON: `{"location":"SF"}`,
		}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{
			StopReason: ir.StopToolUse,
			Usage:      ir.Usage{InputTokens: 10, OutputTokens: 3},
		}},
		{Type: ir.Done},
	}
	encoded := encodeResponsesAll(t, evs)
	events := parseSSEEvents(t, encoded)

	// response.output_item.added must carry a function_call item.
	var added *sseNamedEvent
	for i := range events {
		if events[i].Name == "response.output_item.added" {
			added = &events[i]
			break
		}
	}
	if added == nil {
		t.Fatalf("no response.output_item.added in %v", events)
	}
	if !strings.Contains(added.Data, `"type":"function_call"`) {
		t.Errorf("item.type must be function_call, got: %s", added.Data)
	}
	if !strings.Contains(added.Data, `"call_id":"call_1"`) {
		t.Errorf("item.call_id must be call_1, got: %s", added.Data)
	}
	if !strings.Contains(added.Data, `"name":"get_weather"`) {
		t.Errorf("item.name must be get_weather, got: %s", added.Data)
	}

	// response.function_call_arguments.delta must carry the fragment.
	var argDelta *sseNamedEvent
	for i := range events {
		if events[i].Name == "response.function_call_arguments.delta" {
			argDelta = &events[i]
			break
		}
	}
	if argDelta == nil {
		t.Fatalf("no response.function_call_arguments.delta in %v", events)
	}
	var d sseDataResponse
	if err := json.Unmarshal([]byte(argDelta.Data), &d); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if d.Delta != `{"location":"SF"}` {
		t.Errorf("delta = %q, want {\"location\":\"SF\"}", d.Delta)
	}

	// Round trip through the decoder.
	got := testutil.DrainStreamDecoder(t, oa.NewResponsesStreamDecoder(bytes.NewReader(encoded)))
	if len(got) < 4 {
		t.Fatalf("round trip produced %d events, want >= 4", len(got))
	}
	if got[1].Type != ir.BlockStart {
		t.Fatalf("event 1 = %s, want block_start", got[1].Type)
	}
	tc, ok := got[1].Part.(ir.ToolCallPart)
	if !ok {
		t.Fatalf("event 1 part = %T, want ir.ToolCallPart", got[1].Part)
	}
	if tc.ID != "call_1" || tc.Name != "get_weather" {
		t.Errorf("tool_use id/name = %q/%q, want call_1/get_weather", tc.ID, tc.Name)
	}
	if got[2].Type != ir.Delta || got[2].Delta.Kind != ir.DeltaToolInput ||
		got[2].Delta.PartialJSON != `{"location":"SF"}` {
		t.Errorf("event 2 delta = %+v, want tool_input {\"location\":\"SF\"}", got[2].Delta)
	}
}

// TestResponsesStreamEncode_FunctionCallArgumentsAccumulate (RED-GREEN):
// fragmented tool-argument deltas must reassemble in the
// response.completed snapshot. Spec: the Responses completed snapshot
// carries the function_call item with the FULL assembled arguments
// string (fixture testdata/golden/openai/responses-stream.sse documents
// completed snapshots as full state; OpenAI stream function-calls
// fragment arguments across many function_call_arguments.delta events).
// The encoder must accumulate DeltaToolInput fragments just as it does
// DeltaText, or every completed function_call ships arguments:"" — and a
// Responses client re-issuing the tool call from the snapshot calls the
// tool with no arguments at all.
func TestResponsesStreamEncode_FunctionCallArgumentsAccumulate(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-5"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.ToolCallPart{
			ID:   "call_1",
			Name: "get_weather",
		}},
		// Arguments arrive fragmented, as they do on the wire.
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{
			Kind:        ir.DeltaToolInput,
			PartialJSON: `{"loc`,
		}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{
			Kind:        ir.DeltaToolInput,
			PartialJSON: `ation":"SF"}`,
		}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{
			StopReason: ir.StopToolUse,
			Usage:      ir.Usage{InputTokens: 10, OutputTokens: 3},
		}},
		{Type: ir.Done},
	}
	encoded := encodeResponsesAll(t, evs)
	events := parseSSEEvents(t, encoded)

	var completed *sseNamedEvent
	for i := range events {
		if events[i].Name == "response.completed" {
			completed = &events[i]
			break
		}
	}
	if completed == nil {
		t.Fatalf("no response.completed in %v", events)
	}
	want := `{"location":"SF"}`
	var snap struct {
		Response struct {
			Output []struct {
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"output"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(completed.Data), &snap); err != nil {
		t.Fatalf("decode completed snapshot: %v", err)
	}
	if len(snap.Response.Output) != 1 {
		t.Fatalf("completed snapshot must carry exactly one output item, got %d: %s", len(snap.Response.Output), completed.Data)
	}
	if snap.Response.Output[0].Type != "function_call" || snap.Response.Output[0].CallID != "call_1" || snap.Response.Output[0].Name != "get_weather" {
		t.Errorf("unexpected function_call item: %+v", snap.Response.Output[0])
	}
	if snap.Response.Output[0].Arguments != want {
		t.Errorf("completed snapshot must carry assembled arguments %q, got %q", want, snap.Response.Output[0].Arguments)
	}
}

// TestResponsesStreamEncode_FunctionCallEventSequence: a function-call stream
// emits the official argument lifecycle
// (developers.openai.com/api/reference/resources/responses/streaming-events,
// accessed 2026-12-15): response.output_item.added →
// response.function_call_arguments.delta ×N →
// response.function_call_arguments.done, which carries the complete arguments
// string and addresses the item by item_id/output_index →
// response.output_item.done → response.completed. The done event takes its
// place in the consecutive sequence_number series.
func TestResponsesStreamEncode_FunctionCallEventSequence(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-5"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.ToolCallPart{
			ID:   "call_1",
			Name: "get_weather",
		}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{
			Kind:        ir.DeltaToolInput,
			PartialJSON: `{"loc`,
		}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{
			Kind:        ir.DeltaToolInput,
			PartialJSON: `ation":"SF"}`,
		}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{
			StopReason: ir.StopToolUse,
			Usage:      ir.Usage{InputTokens: 10, OutputTokens: 3},
		}},
		{Type: ir.Done},
	}
	events := parseSSEEvents(t, encodeResponsesAll(t, evs))
	wantNames := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.done",
		"response.output_item.done",
		"response.completed",
	}
	if len(events) != len(wantNames) {
		t.Fatalf("encoded event count = %d, want %d; events=%+v", len(events), len(wantNames), events)
	}
	byName := make(map[string]sseDataResponse)
	for i, ev := range events {
		if ev.Name != wantNames[i] {
			t.Errorf("encoded event %d: name = %q, want %q", i, ev.Name, wantNames[i])
		}
		var d sseDataResponse
		if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
			t.Fatalf("event %s data not JSON: %v (%s)", ev.Name, err, ev.Data)
		}
		if d.SequenceNumber != i {
			t.Errorf("event %s sequence_number = %d, want %d", ev.Name, d.SequenceNumber, i)
		}
		if d.Type != ev.Name {
			t.Errorf("event %s payload type = %q", ev.Name, d.Type)
		}
		byName[ev.Name] = d
	}

	added := byName["response.output_item.added"]
	if added.Item == nil {
		t.Fatal("output_item.added item missing")
	}
	itemID := added.Item.ID
	if !strings.HasPrefix(itemID, "fc_") {
		t.Fatalf("output_item.added item id = %q, want fc_ prefix", itemID)
	}
	argsDone := byName["response.function_call_arguments.done"]
	if argsDone.ItemID != itemID || argsDone.OutputIndex != 0 {
		t.Errorf("function_call_arguments.done addressing = %q/%d, want %q/0",
			argsDone.ItemID, argsDone.OutputIndex, itemID)
	}
	if argsDone.Arguments != `{"location":"SF"}` {
		t.Errorf("function_call_arguments.done arguments = %q, want the assembled {\"location\":\"SF\"}", argsDone.Arguments)
	}
}

// TestResponsesStreamEncode_ReasoningItem: BlockStart with ir.ThinkingPart →
// response.output_item.added with type:"reasoning".
func TestResponsesStreamEncode_ReasoningItem(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-5"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.ThinkingPart{}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaThinking, Text: "hmm"}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{
			StopReason: ir.StopEndTurn,
			Usage:      ir.Usage{InputTokens: 5, OutputTokens: 2},
		}},
		{Type: ir.Done},
	}
	encoded := encodeResponsesAll(t, evs)
	events := parseSSEEvents(t, encoded)

	var added *sseNamedEvent
	for i := range events {
		if events[i].Name == "response.output_item.added" {
			added = &events[i]
			break
		}
	}
	if added == nil {
		t.Fatalf("no response.output_item.added in %v", events)
	}
	if !strings.Contains(added.Data, `"type":"reasoning"`) {
		t.Errorf("item.type must be reasoning, got: %s", added.Data)
	}

	// reasoning_summary_text.delta must carry the thinking fragment.
	var sumDelta *sseNamedEvent
	for i := range events {
		if events[i].Name == "response.reasoning_summary_text.delta" {
			sumDelta = &events[i]
			break
		}
	}
	if sumDelta == nil {
		t.Fatalf("no response.reasoning_summary_text.delta in %v", events)
	}
	var d sseDataResponse
	if err := json.Unmarshal([]byte(sumDelta.Data), &d); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if d.Delta != "hmm" {
		t.Errorf("delta = %q, want hmm", d.Delta)
	}
}

// TestResponsesStreamEncode_ReasoningEventSequence: a thinking stream emits
// the official reasoning-summary lifecycle
// (developers.openai.com/api/reference/resources/responses/streaming-events,
// accessed 2026-12-15): response.output_item.added →
// response.reasoning_summary_part.added → response.reasoning_summary_text.delta
// ×N → response.reasoning_summary_text.done →
// response.reasoning_summary_part.done → response.output_item.done →
// response.completed. The part is addressed by item_id/output_index/
// summary_index; part.added carries the empty part, and text.done and
// part.done carry the assembled summary.
func TestResponsesStreamEncode_ReasoningEventSequence(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-5"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.ThinkingPart{}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaThinking, Text: "Let me"}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaThinking, Text: " think."}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
		{Type: ir.Done},
	}
	encoded := encodeResponsesAll(t, evs)
	events := parseSSEEvents(t, encoded)
	wantNames := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.reasoning_summary_part.added",
		"response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done",
		"response.reasoning_summary_part.done",
		"response.output_item.done",
		"response.completed",
	}
	if len(events) != len(wantNames) {
		t.Fatalf("encoded event count = %d, want %d; events=%+v", len(events), len(wantNames), events)
	}
	byName := make(map[string]sseDataResponse)
	var summary strings.Builder
	for i, ev := range events {
		if ev.Name != wantNames[i] {
			t.Errorf("encoded event %d: name = %q, want %q", i, ev.Name, wantNames[i])
		}
		var d sseDataResponse
		if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
			t.Fatalf("event %s data not JSON: %v (%s)", ev.Name, err, ev.Data)
		}
		if d.SequenceNumber != i {
			t.Errorf("event %s sequence_number = %d, want %d", ev.Name, d.SequenceNumber, i)
		}
		if d.Type != ev.Name {
			t.Errorf("event %s payload type = %q", ev.Name, d.Type)
		}
		switch ev.Name {
		case "response.reasoning_summary_part.added",
			"response.reasoning_summary_text.done",
			"response.reasoning_summary_part.done":
			// The summary lifecycle addresses the part by summary_index;
			// content_index belongs to the output_text / reasoning_text
			// events (streaming-events reference, accessed 2026-12-15).
			if strings.Contains(ev.Data, `"content_index"`) {
				t.Errorf("%s must not carry content_index, got: %s", ev.Name, ev.Data)
			}
		case "response.reasoning_summary_text.delta":
			summary.WriteString(d.Delta)
		}
		byName[ev.Name] = d
	}

	added := byName["response.output_item.added"]
	if added.Item == nil || !strings.HasPrefix(added.Item.ID, "rs_") {
		t.Fatalf("output_item.added item = %+v, want an rs_ reasoning item", added.Item)
	}
	itemID := added.Item.ID

	partAdded := byName["response.reasoning_summary_part.added"]
	if partAdded.ItemID != itemID || partAdded.OutputIndex != added.OutputIndex || partAdded.SummaryIndex != 0 {
		t.Errorf("reasoning_summary_part.added addressing = %q/%d/%d, want %q/%d/0",
			partAdded.ItemID, partAdded.OutputIndex, partAdded.SummaryIndex, itemID, added.OutputIndex)
	}
	if partAdded.Part == nil || partAdded.Part.Type != "summary_text" || partAdded.Part.Text != "" {
		t.Errorf("reasoning_summary_part.added part = %+v, want an empty summary_text part", partAdded.Part)
	}

	textDone := byName["response.reasoning_summary_text.done"]
	if textDone.ItemID != itemID || textDone.OutputIndex != added.OutputIndex || textDone.SummaryIndex != 0 {
		t.Errorf("reasoning_summary_text.done addressing = %q/%d/%d, want %q/%d/0",
			textDone.ItemID, textDone.OutputIndex, textDone.SummaryIndex, itemID, added.OutputIndex)
	}
	if textDone.Text != summary.String() || textDone.Text != "Let me think." {
		t.Errorf("reasoning_summary_text.done text = %q, want the assembled %q", textDone.Text, summary.String())
	}

	partDone := byName["response.reasoning_summary_part.done"]
	if partDone.ItemID != itemID || partDone.OutputIndex != added.OutputIndex || partDone.SummaryIndex != 0 {
		t.Errorf("reasoning_summary_part.done addressing = %q/%d/%d, want %q/%d/0",
			partDone.ItemID, partDone.OutputIndex, partDone.SummaryIndex, itemID, added.OutputIndex)
	}
	if partDone.Part == nil || partDone.Part.Type != "summary_text" || partDone.Part.Text != textDone.Text {
		t.Errorf("reasoning_summary_part.done part = %+v, want summary_text %q", partDone.Part, textDone.Text)
	}

	if done := byName["response.output_item.done"]; done.Item == nil || done.Item.ID != itemID {
		t.Errorf("output_item.done item = %+v, want %q", done.Item, itemID)
	}

	// The package's decoder must reconstruct the canonical sequence from the
	// encoded wire: the summary lifecycle is redundant with the deltas.
	got := testutil.DrainStreamDecoder(t, oa.NewResponsesStreamDecoder(bytes.NewReader(encoded)))
	testutil.AssertEventsEqual(t, "reasoning lifecycle round-trip", evs, got)
}

// TestResponsesStreamEncode_ErrorEvent: terminal ir.Error →
// event: error with FLAT {code, message, param} shape (Responses error
// events are FLAT, unlike chat).
func TestResponsesStreamEncode_ErrorEvent(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-5"}},
		{Type: ir.Error, Error: &ir.UpstreamError{
			Code:    "server_error",
			Message: "The server had an error.",
		}},
	}
	encoded := encodeResponsesAll(t, evs)
	events := parseSSEEvents(t, encoded)

	var errEvent *sseNamedEvent
	for i := range events {
		if events[i].Name == "error" {
			errEvent = &events[i]
			break
		}
	}
	if errEvent == nil {
		t.Fatalf("no error event in %v", events)
	}
	// FLAT shape: {type, code, message, param} at top level.
	if !strings.Contains(errEvent.Data, `"type":"error"`) {
		t.Errorf("error event must carry type:\"error\", got: %s", errEvent.Data)
	}
	if !strings.Contains(errEvent.Data, `"code":"server_error"`) {
		t.Errorf("error event must carry code:\"server_error\", got: %s", errEvent.Data)
	}
	if !strings.Contains(errEvent.Data, `"message":"The server had an error."`) {
		t.Errorf("error event must carry message, got: %s", errEvent.Data)
	}
	// Must NOT have a nested error object (unlike chat wire).
	if strings.Contains(errEvent.Data, `"error":{`) {
		t.Errorf("error event must be FLAT (no nested error object), got: %s", errEvent.Data)
	}

	// Round trip: decoder reconstructs the terminal error.
	got := testutil.DrainStreamDecoder(t, oa.NewResponsesStreamDecoder(bytes.NewReader(encoded)))
	if len(got) != 2 || got[1].Type != ir.Error {
		t.Fatalf("round trip = %d events, want start + error", len(got))
	}
	if got[1].Error == nil || got[1].Error.Code != "server_error" ||
		got[1].Error.Message != "The server had an error." {
		t.Errorf("round trip error = %+v", got[1].Error)
	}
}

// TestResponsesStreamEncode_UnknownKindComment: unknown event kind → comment
// line (never fail the stream on unknown kinds).
func TestResponsesStreamEncode_UnknownKindComment(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.StreamEventType("bogus_kind")},
	}
	encoded := encodeResponsesAll(t, evs)
	// Must produce a comment line (starts with ':').
	if !bytes.HasPrefix(encoded, []byte(":")) {
		t.Errorf("unknown kind must relay as a comment line, got: %q", encoded)
	}
}

// TestResponsesStreamEncode_ServerToolBlocksKeepLaterText: the emulation loop
// prepends server_tool_use/result blocks to the final answer. The Responses
// wire cannot represent them directly, but their index slots must not shift
// the answer: the text deltas and the completed snapshot carry the answer.
func TestResponsesStreamEncode_ServerToolBlocksKeepLaterText(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "m"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.ServerToolUsePart{ID: "srv_1", Name: "web_search"}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.BlockStart, Index: 1, Part: ir.ServerToolResultPart{ToolUseID: "srv_1", ToolName: "web_search"}},
		{Type: ir.BlockStop, Index: 1},
		{Type: ir.BlockStart, Index: 2, Part: ir.TextPart{}},
		{Type: ir.Delta, Index: 2, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "Antwort"}},
		{Type: ir.BlockStop, Index: 2},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
	}
	events := parseSSEEvents(t, encodeResponsesAll(t, evs))

	var delta, completed string
	for _, ev := range events {
		switch ev.Name {
		case "response.output_text.delta":
			delta = ev.Data
		case "response.completed":
			completed = ev.Data
		}
	}
	if !strings.Contains(delta, `"delta":"Antwort"`) {
		t.Errorf("answer delta missing after server-tool blocks, got %q", delta)
	}
	if !strings.Contains(completed, `"text":"Antwort"`) {
		t.Errorf("completed snapshot must carry the answer text, got %q", completed)
	}
}

// TestResponsesStreamEncode_PingComment: Ping/Comment → comment line.
func TestResponsesStreamEncode_PingComment(t *testing.T) {
	for _, typ := range []ir.StreamEventType{ir.Ping, ir.Comment} {
		evs := []ir.StreamEvent{{Type: typ}}
		encoded := encodeResponsesAll(t, evs)
		if !bytes.HasPrefix(encoded, []byte(":")) {
			t.Errorf("%s must relay as a comment line, got: %q", typ, encoded)
		}
	}
}

// wireCitation is the UrlCitationBody member set
// (openai-openapi 2.3.0 / streaming-events reference, accessed 2026-12-15).
type wireCitation struct {
	Type       string `json:"type"`
	URL        string `json:"url"`
	Title      string `json:"title"`
	StartIndex int    `json:"start_index"`
	EndIndex   int    `json:"end_index"`
}

// citationEvent pulls the addressing and the annotation-carrying members out of
// one named event's data payload.
type citationEvent struct {
	Type            string        `json:"type"`
	SequenceNumber  int           `json:"sequence_number"`
	ItemID          string        `json:"item_id"`
	OutputIndex     int           `json:"output_index"`
	ContentIndex    int           `json:"content_index"`
	AnnotationIndex *int          `json:"annotation_index"`
	Annotation      *wireCitation `json:"annotation"`
	Text            string        `json:"text"`
	Part            *struct {
		Type        string         `json:"type"`
		Text        string         `json:"text"`
		Annotations []wireCitation `json:"annotations"`
	} `json:"part"`
	Item *struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Content []struct {
			Type        string         `json:"type"`
			Text        string         `json:"text"`
			Annotations []wireCitation `json:"annotations"`
		} `json:"content"`
	} `json:"item"`
	Response *struct {
		Output []struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Content []struct {
				Type        string         `json:"type"`
				Text        string         `json:"text"`
				Annotations []wireCitation `json:"annotations"`
			} `json:"content"`
		} `json:"output"`
	} `json:"response"`
}

// TestResponsesStreamEncode_UrlCitationAnnotations: a text block closing with
// citations emits one response.output_text.annotation.added per citation
// between response.output_text.done and response.content_part.done
// (streaming-events reference / openai-openapi 2.3.0
// ResponseOutputTextAnnotationAddedEvent, accessed 2026-12-15). Each event
// addresses the annotation by item_id, output_index, content_index and
// annotation_index; the citation itself is a UrlCitationBody whose
// start_index/end_index are character offsets, end exclusive. The citations
// ride the content_part.done part, the output_item.done item and the
// response.completed snapshot too, and every event keeps the gap-free
// sequence_number series.
func TestResponsesStreamEncode_UrlCitationAnnotations(t *testing.T) {
	const text = "See https://example.com/page and https://example.org/x."
	want := []wireCitation{
		{Type: "url_citation", URL: "https://example.com/page", Title: "Example", StartIndex: 4, EndIndex: 28},
		{Type: "url_citation", URL: "https://example.org/x", Title: "Org", StartIndex: 33, EndIndex: 54},
	}
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-5"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "See "}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "https://example.com/page"}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: " and https://example.org/x"}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "."}},
		{Type: ir.BlockStop, Index: 0, Annotations: []ir.Annotation{
			{URL: "https://example.com/page", Title: "Example", Start: 4, End: 28},
			{URL: "https://example.org/x", Title: "Org", Start: 33, End: 54},
		}},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
		{Type: ir.Done},
	}
	events := parseSSEEvents(t, encodeResponsesAll(t, evs))
	wantNames := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_text.delta",
		"response.output_text.delta",
		"response.output_text.delta",
		"response.output_text.done",
		"response.output_text.annotation.added",
		"response.output_text.annotation.added",
		"response.content_part.done",
		"response.output_item.done",
		"response.completed",
	}
	if len(events) != len(wantNames) {
		t.Fatalf("encoded event count = %d, want %d; events=%+v", len(events), len(wantNames), events)
	}

	var itemID string
	var got, partDone, itemDone, snapshot []wireCitation
	for i, ev := range events {
		if ev.Name != wantNames[i] {
			t.Errorf("encoded event %d: name = %q, want %q", i, ev.Name, wantNames[i])
		}
		var d citationEvent
		if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
			t.Fatalf("event %s data not JSON: %v (%s)", ev.Name, err, ev.Data)
		}
		if d.SequenceNumber != i {
			t.Errorf("event %s sequence_number = %d, want %d", ev.Name, d.SequenceNumber, i)
		}
		if d.Type != ev.Name {
			t.Errorf("event %s payload type = %q", ev.Name, d.Type)
		}
		switch ev.Name {
		case "response.output_item.added":
			if d.Item != nil {
				itemID = d.Item.ID
			}
		case "response.output_text.annotation.added":
			if d.ItemID != itemID || d.OutputIndex != 0 || d.ContentIndex != 0 {
				t.Errorf("annotation.added addressing = %q/%d/%d, want %q/0/0",
					d.ItemID, d.OutputIndex, d.ContentIndex, itemID)
			}
			if d.AnnotationIndex == nil || *d.AnnotationIndex != len(got) {
				t.Errorf("annotation_index = %v, want %d", d.AnnotationIndex, len(got))
			}
			if d.Annotation == nil {
				t.Fatal("annotation.added carries no annotation object")
			}
			got = append(got, *d.Annotation)
		case "response.output_text.done":
			if d.Text != text {
				t.Errorf("output_text.done text = %q, want %q", d.Text, text)
			}
		case "response.content_part.done":
			if d.Part == nil {
				t.Fatal("content_part.done carries no part")
			}
			partDone = d.Part.Annotations
		case "response.output_item.done":
			if d.Item == nil || len(d.Item.Content) != 1 {
				t.Fatalf("output_item.done item = %+v, want a message item with one content part", d.Item)
			}
			itemDone = d.Item.Content[0].Annotations
		case "response.completed":
			if d.Response == nil || len(d.Response.Output) != 1 {
				t.Fatalf("response.completed output = %+v, want one message item", d.Response)
			}
			if d.Response.Output[0].ID != itemID || d.Response.Output[0].Type != "message" {
				t.Errorf("completed output item = %+v, want message %q", d.Response.Output[0], itemID)
			}
			if len(d.Response.Output[0].Content) != 1 || d.Response.Output[0].Content[0].Text != text {
				t.Fatalf("completed message content = %+v, want the assembled text", d.Response.Output[0].Content)
			}
			snapshot = d.Response.Output[0].Content[0].Annotations
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stream annotations = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(partDone, want) {
		t.Errorf("content_part.done annotations = %+v, want %+v", partDone, want)
	}
	if !reflect.DeepEqual(itemDone, want) {
		t.Errorf("output_item.done annotations = %+v, want %+v", itemDone, want)
	}
	if !reflect.DeepEqual(snapshot, want) {
		t.Errorf("response.completed annotations = %+v, want %+v", snapshot, want)
	}
}

// TestResponsesStreamEncode_NoAnnotationsKeepsEmptyArrays: a text block
// without citations keeps the schema-required, officially-empty annotations
// array — the annotation lifecycle is not invented.
func TestResponsesStreamEncode_NoAnnotationsKeepsEmptyArrays(t *testing.T) {
	evs := []ir.StreamEvent{
		{Type: ir.Start, Response: &ir.Response{ID: "resp_1", Model: "gpt-5"}},
		{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "Hi"}},
		{Type: ir.BlockStop, Index: 0},
		{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
	}
	events := parseSSEEvents(t, encodeResponsesAll(t, evs))
	for _, ev := range events {
		if ev.Name == "response.output_text.annotation.added" {
			t.Errorf("annotation event emitted without annotations: %s", ev.Data)
		}
	}
	if len(events) != 9 {
		t.Errorf("event count = %d, want the 9-event text lifecycle", len(events))
	}
}
