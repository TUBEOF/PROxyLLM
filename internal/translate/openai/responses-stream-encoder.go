package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/tubeof/proxyllm/internal/translate"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// responsesStreamEncoder encodes canonical IR events into the OpenAI
// Responses-API SSE wire format
// (developers.openai.com/api/reference/resources/responses/streaming-events,
// accessed 2026-12-15): named SSE events (`event:` + one `data:` line pair),
// unlike the chat-completions data-only wire. Wire conformance is pinned by
// the golden fixture testdata/golden/openai/responses-stream.sse and enforced
// via round trips through the fixture-verified Responses stream decoder.
//
// The encoder is a pure relay: it mints wire item ids and tracks open output
// items so delta events carry the correct item_id + output_index, but it
// accumulates NO content — content assembly is the DECODER's job, never the
// encoder's.
//
// Mapping (the exact inverse of responsesStreamDecoder.mapEvent):
//   - Start → response.created, then response.in_progress, each with a FULL
//     response snapshot in .response
//     (id, object:"response", status:"in_progress", model, created_at,
//     usage:null; the IR carries only id+model+usage, so the snapshot's
//     extra fields are sensible defaults — the decoder consumes only
//     id/model/usage from it)
//   - BlockStart(text) → response.output_item.added
//     {item:{id:"msg_n", type:"message", status:"in_progress",
//     role:"assistant", content:[]}}, then response.content_part.added
//     {item_id, output_index, content_index:0, part:{type:"output_text",
//     text:"", annotations:[]}}
//   - BlockStart(tool_use) → response.output_item.added
//     {item:{id:"fc_n", type:"function_call", call_id, name}} (function_call
//     items are FLAT — call_id + name at the item level, no
//     nested function wrapper)
//   - BlockStart(server_tool_use web_search) → response.output_item.added
//     {item:{id:"ws_n", type:"web_search_call", status:"in_progress"}}, then
//     response.web_search_call.in_progress and
//     response.web_search_call.searching {item_id, output_index}; a web_fetch
//     block has no item on this wire
//   - BlockStart(thinking) → response.output_item.added
//     {item:{id:"rs_n", type:"reasoning", status:"in_progress", summary:[]}},
//     then response.reasoning_summary_part.added {item_id, output_index,
//     summary_index:0, part:{type:"summary_text", text:""}}
//   - Delta(text) → response.output_text.delta
//     {item_id, output_index, content_index:0, delta}
//   - Delta(thinking) → response.reasoning_summary_text.delta
//     {item_id, output_index, summary_index:0, delta}
//   - Delta(tool_input) → response.function_call_arguments.delta
//     {item_id, output_index, delta}
//   - BlockStop(text) → response.output_text.done {item_id, output_index,
//     content_index:0, text}, then one
//     response.output_text.annotation.added per citation the BlockStop
//     carries ({item_id, output_index, content_index:0, annotation_index,
//     annotation:{type:"url_citation", url, title, start_index, end_index}}),
//     then response.content_part.done with the assembled part, then
//     response.output_item.done with the completed item
//   - BlockStop(tool_use) → response.function_call_arguments.done with the
//     assembled arguments string, then response.output_item.done
//   - BlockStop(server_tool_use web_search) → response.output_item.done, then
//     response.web_search_call.completed {item_id, output_index}
//   - BlockStop(thinking) → response.reasoning_summary_text.done
//     {item_id, output_index, summary_index:0, text}, then
//     response.reasoning_summary_part.done with the assembled part, then
//     response.output_item.done
//   - BlockStop(other) → response.output_item.done with the completed item
//   - MessageDelta → response.completed with the FULL final snapshot:
//     status:"completed", usage mapped from IR
//     {input_tokens, output_tokens, output_tokens_details:{reasoning_tokens},
//     total_tokens}, and an output array mirroring the emitted items (the
//     encoder accumulates just enough item metadata — id/type/status — to
//     reproduce the fixture's output array shape; text content is NOT
//     reassembled, it carries the concatenated deltas for message items since
//     the fixture's completed snapshot includes the full text)
//   - Done → no-op (response.completed is the terminal event; the fixture
//     stream ends there — Done carries nothing the wire doesn't already have)
//   - Error → event: error with FLAT {code, message, param} shape (Responses
//     error events are FLAT, unlike chat's nested error object)
//   - Ping/Comment/unknown kinds → a wire comment line (never
//     fail the stream on unknown kinds)
//
// Each Write flushes when the sink implements http.Flusher, so bytes reach
// the client as they arrive.

// responsesStreamEncoderState is the state machine for the encoder. It is
// split out so the state is visible in the type (and testable in isolation).
type responsesStreamEncoder struct {
	sink EventSink

	// idFixed keeps a transport-minted response id (WebSocket) instead of
	// taking the upstream response id from the Start event.
	idFixed bool

	// Response id/model captured from Start; appear on every snapshot.
	id    string
	model string

	// createdAt is the Unix timestamp minted on Start (the wire timestamp of
	// this response; the decoder does not consume it semantically).
	createdAt int64

	// openItems tracks the wire output items opened by BlockStart and not yet
	// closed by BlockStop. The index into this slice is the IR block index;
	// each entry carries the minted wire item id + the item kind + accumulated
	// text (for message items, to reproduce the completed snapshot's content).
	openItems []*responsesEncItem

	// completedItems holds items that have been closed by BlockStop, for the
	// final response.completed output array.
	completedItems []*responsesEncItem

	// itemCounter mints unique wire item ids (msg_0, fc_0, rs_0, ...).
	itemCounter int

	// mintedCalls counts id-less tool calls; the official function_call
	// item requires a call_id, so one is minted per such call.
	mintedCalls int

	// seq is the Responses stream sequence_number. Every event carries the
	// next value; clients use it to order/replay the stream.
	seq int
}

// responsesEncItem is one tracked output item on the encoder side.
type responsesEncItem struct {
	wireID      string          // minted wire item id (msg_n / fc_n / rs_n / ws_n)
	kind        string          // "message" | "function_call" | "reasoning" | "web_search_call"
	callID      string          // function_call only
	name        string          // function_call only
	query       string          // web_search_call only: the action's search query
	text        string          // accumulated text for message/reasoning items
	annotations []ir.Annotation // message items only: citations of the text
	outputIx    int             // output_index on the wire
}

// NewResponsesStreamEncoder returns the OpenAI Responses-API SSE stream
// encoder for w.
func NewResponsesStreamEncoder(w io.Writer) StreamEncoderWithID {
	return &responsesStreamEncoder{sink: sseEventSink{w: w}}
}

// EventSink receives one serialized Responses event. The SSE transport writes
// "event:" + "data:" frames; the WebSocket transport writes the data payload
// as one text frame (the payload already carries its "type").
type EventSink interface {
	Event(name, data string) error
	Comment(text string) error
}

// StreamEncoderWithID is a Responses stream encoder that exposes the response
// id stamped on the wire — the WebSocket state machine keys per-connection
// conversation history by it.
type StreamEncoderWithID interface {
	translate.StreamEncoder
	ResponseID() string

	// WriteFailed writes the terminal response.failed event that ends a
	// failed turn. The SSE transport also ends at EOF; the WebSocket
	// transport stays open for the next turn, so its relay must close the
	// turn explicitly or the client waits for a terminal event that never
	// comes.
	WriteFailed(ctx context.Context, err *ir.UpstreamError) error
}

// NewResponsesStreamEncoderWithID returns the encoder for a non-SSE sink
// (WebSocket) with a fixed response id.
func NewResponsesStreamEncoderWithID(sink EventSink, id string) StreamEncoderWithID {
	return &responsesStreamEncoder{sink: sink, id: id, idFixed: true}
}

// ResponseID returns the id stamped on the wire.
func (e *responsesStreamEncoder) ResponseID() string { return e.id }

// Write encodes one canonical event onto the wire.
func (e *responsesStreamEncoder) Write(ctx context.Context, ev ir.StreamEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch ev.Type {
	case ir.Start:
		if ev.Response != nil {
			if !e.idFixed && ev.Response.ID != "" {
				e.id = ev.Response.ID
			}
			e.model = ev.Response.Model
		}
		// An upstream that names no response (native Ollama's wire has no id
		// field) still owes the client an addressable one — the HTTP history
		// keys the turn by it. A transport-minted id (WebSocket, idFixed) and
		// a set upstream id are relayed verbatim.
		if !e.idFixed && e.id == "" {
			e.id = translate.MintID("resp_")
		}
		if e.createdAt == 0 {
			e.createdAt = time.Now().Unix()
		}
		if err := e.emitEvent("response.created", e.progressSnapshot("response.created")); err != nil {
			return err
		}
		return e.emitEvent("response.in_progress", e.progressSnapshot("response.in_progress"))
	case ir.BlockStart:
		return e.emitBlockStart(ev)
	case ir.Delta:
		return e.emitDelta(ev)
	case ir.BlockStop:
		return e.emitBlockStop(ev)
	case ir.MessageDelta:
		return e.emitCompleted(ev)
	case ir.Done:
		// response.completed is the terminal event; Done is a no-op (the
		// fixture stream ends with response.completed as the final event).
		return nil
	case ir.Error:
		return e.emitError(ev)
	case ir.Ping, ir.Comment:
		return e.emitComment("")
	default:
		// Unknown event kinds relay as wire comments.
		return e.emitComment("")
	}
}

// WriteFailed encodes the terminal response.failed event:
// status:"failed" with the error object, usage null — the official shape
// (testdata/…/openai_responses_stream.json, "response.failed").
func (e *responsesStreamEncoder) WriteFailed(ctx context.Context, ue *ir.UpstreamError) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resp := e.baseSnapshot("failed")
	er := &wireAPIError{Type: "upstream_error", Message: "upstream error", Code: "server_error"}
	if ue != nil {
		if ue.Type != "" {
			er.Type = ue.Type
		}
		if ue.Message != "" {
			er.Message = ue.Message
		}
		if ue.Code != "" {
			er.Code = ue.Code
		}
	}
	resp.Error = er
	raw, err := json.Marshal(struct {
		Type     string           `json:"type"`
		Response *respEncSnapshot `json:"response"`
	}{Type: "response.failed", Response: resp})
	if err != nil {
		return fmt.Errorf("openai/responses: encode response.failed event: %w", err)
	}
	return e.emitEvent("response.failed", string(raw))
}

// emitBlockStart maps a BlockStart onto response.output_item.added.
func (e *responsesStreamEncoder) emitBlockStart(ev ir.StreamEvent) error {
	ix := e.itemCounter
	e.itemCounter++
	item := &responsesEncItem{
		outputIx: len(e.openItems),
	}
	switch p := ev.Part.(type) {
	case ir.TextPart:
		item.wireID = fmt.Sprintf("msg_%d", ix)
		item.kind = "message"
		e.openItems = append(e.openItems, item)
		if err := e.emitEvent("response.output_item.added", e.outputItemAddedMessage(item)); err != nil {
			return err
		}
		return e.emitEvent("response.content_part.added", e.contentPartEvent("response.content_part.added", item, ""))
	case ir.ToolCallPart:
		item.wireID = fmt.Sprintf("fc_%d", ix)
		item.kind = "function_call"
		item.callID = p.ID
		if item.callID == "" {
			// id-less call (native Ollama upstreams): the official
			// function_call item requires call_id — mint call_<n>.
			item.callID = fmt.Sprintf("call_%d", e.mintedCalls)
			e.mintedCalls++
		}
		item.name = p.Name
		e.openItems = append(e.openItems, item)
		return e.emitEvent("response.output_item.added", e.outputItemAddedFunctionCall(item))
	case ir.ThinkingPart:
		item.wireID = fmt.Sprintf("rs_%d", ix)
		item.kind = "reasoning"
		e.openItems = append(e.openItems, item)
		if err := e.emitEvent("response.output_item.added", e.outputItemAddedReasoning(item)); err != nil {
			return err
		}
		// The summary part opens before its first delta (streaming-events
		// reference, accessed 2026-12-15).
		return e.emitEvent("response.reasoning_summary_part.added",
			e.reasoningSummaryPartEvent("response.reasoning_summary_part.added", item, ""))
	case ir.ServerToolUsePart:
		if p.Name != "web_search" {
			// web_fetch and friends have no item type this wire defines
			// (verified 2026-11-02) - the slot keeps later deltas aligned.
			e.openItems = append(e.openItems, nil)
			return e.emitComment("")
		}
		var in struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(p.Input, &in)
		item.wireID = fmt.Sprintf("ws_%d", ix)
		item.kind = "web_search_call"
		item.query = in.Query
		e.openItems = append(e.openItems, item)
		if err := e.emitEvent("response.output_item.added", e.outputItemAddedSearch(item)); err != nil {
			return err
		}
		// The search lifecycle progresses while the call is open: initiated,
		// then executing (streaming-events reference, accessed 2026-12-15).
		if err := e.emitEvent("response.web_search_call.in_progress",
			e.webSearchCallEvent("response.web_search_call.in_progress", item)); err != nil {
			return err
		}
		return e.emitEvent("response.web_search_call.searching",
			e.webSearchCallEvent("response.web_search_call.searching", item))
	default:
		// Unknown part kind: keep an index slot so later IR indices still
		// line up (deltas address openItems by the IR index), and relay as
		// comment. Without the slot an emulated tool block prepended to the
		// content would swallow every delta of the answer that follows it.
		e.openItems = append(e.openItems, nil)
		return e.emitComment("")
	}
}

// emitDelta maps a Delta onto the appropriate named delta event.
func (e *responsesStreamEncoder) emitDelta(ev ir.StreamEvent) error {
	if ev.Index < 0 || ev.Index >= len(e.openItems) {
		// No open item for this index; drop.
		return e.emitComment("")
	}
	item := e.openItems[ev.Index]
	if item == nil {
		// The slot was closed by BlockStop (which leaves a nil
		// placeholder so indices stay stable); a delta for a closed item
		// must not panic on malformed upstream interleavings.
		return e.emitComment("")
	}
	switch ev.Delta.Kind {
	case ir.DeltaText:
		item.text += ev.Delta.Text
		return e.emitEvent("response.output_text.delta",
			e.textDelta(item, ev.Delta.Text))
	case ir.DeltaThinking:
		item.text += ev.Delta.Text
		return e.emitEvent("response.reasoning_summary_text.delta",
			e.reasoningDelta(item, ev.Delta.Text))
	case ir.DeltaToolInput:
		// Accumulate for the completed snapshot's arguments (function_call
		// items are FLAT): the completed snapshot carries the FULL
		// assembled arguments string, so fragments must be collected like
		// DeltaText — arguments:"" would make a client re-issuing the tool
		// call from the snapshot call the tool with no arguments.
		item.text += ev.Delta.PartialJSON
		return e.emitEvent("response.function_call_arguments.delta",
			e.toolInputDelta(item, ev.Delta.PartialJSON))
	case ir.DeltaSignature:
		// No dedicated wire channel for reasoning signatures in the stream;
		// drop, exactly like the chat encoder's thinking/signature
		// degradation.
		return nil
	default:
		return e.emitComment("")
	}
}

// emitBlockStop maps a BlockStop onto response.output_item.done.
func (e *responsesStreamEncoder) emitBlockStop(ev ir.StreamEvent) error {
	if ev.Index < 0 || ev.Index >= len(e.openItems) {
		return e.emitComment("")
	}
	item := e.openItems[ev.Index]
	if item == nil {
		// A closed slot or an unrepresentable part: nothing to emit.
		return e.emitComment("")
	}
	item.annotations = ev.Annotations
	if item.kind == "message" {
		// The text is final once its block closes: close the text and its
		// part before the item, with the citations between
		// (developers.openai.com/api/reference/resources/responses/
		// streaming-events, accessed 2026-12-15).
		if err := e.emitEvent("response.output_text.done", e.outputTextDone(item)); err != nil {
			return err
		}
		for i, ann := range item.annotations {
			if err := e.emitEvent("response.output_text.annotation.added",
				e.annotationAdded(item, i, ann)); err != nil {
				return err
			}
		}
		if err := e.emitEvent("response.content_part.done", e.contentPartEvent("response.content_part.done", item, item.text)); err != nil {
			return err
		}
	}
	if item.kind == "function_call" {
		// The arguments are final once the call closes: finalize them before
		// the item (streaming-events reference, accessed 2026-12-15).
		if err := e.emitEvent("response.function_call_arguments.done", e.functionCallArgumentsDone(item)); err != nil {
			return err
		}
	}
	if item.kind == "reasoning" {
		// The summary is final once its block closes: close the text and its
		// part before the item (streaming-events reference, accessed
		// 2026-12-15).
		if err := e.emitEvent("response.reasoning_summary_text.done", e.reasoningSummaryTextDone(item)); err != nil {
			return err
		}
		if err := e.emitEvent("response.reasoning_summary_part.done",
			e.reasoningSummaryPartEvent("response.reasoning_summary_part.done", item, item.text)); err != nil {
			return err
		}
	}
	// Move to completed for the final output array.
	e.completedItems = append(e.completedItems, item)
	// Close the slot; leave a nil placeholder so indices stay stable.
	e.openItems[ev.Index] = nil
	if err := e.emitEvent("response.output_item.done", e.outputItemDone(item)); err != nil {
		return err
	}
	if item.kind == "web_search_call" {
		// The call is complete once its item is final (streaming-events
		// reference, accessed 2026-12-15).
		return e.emitEvent("response.web_search_call.completed",
			e.webSearchCallEvent("response.web_search_call.completed", item))
	}
	return nil
}

// emitCompleted maps a MessageDelta onto the terminal snapshot event: the
// complete snapshot for a natural stop, and — per the streaming reference
// (developers.openai.com/api/reference/resources/responses, accessed
// 2026-12-06; incomplete_details.reason enum accessed 2026-12-28) —
// `response.incomplete` with `status:"incomplete"` and the documented
// incomplete_details.reason when the answer was cut off
// (max_output_tokens/content_filter/steered). The non-streaming envelope
// (EncodeResponse) renders the same split.
func (e *responsesStreamEncoder) emitCompleted(ev ir.StreamEvent) error {
	var md *ir.MessageDeltaPayload
	if ev.MessageDelta != nil {
		md = ev.MessageDelta
	}
	u := ir.Usage{}
	if md != nil {
		u = md.Usage
	}
	name := "response.completed"
	resp := e.baseSnapshot("completed")
	if md != nil {
		switch md.StopReason {
		case ir.StopMaxTokens, ir.StopContentFilter, ir.StopPauseTurn:
			// Cut off, not finished: the same terminal shape the codex
			// backend sends — clients must know the answer was cut off.
			name = "response.incomplete"
			resp.Status = "incomplete"
			resp.IncompleteDetails = &responsesIncompleteDetails{Reason: incompleteReasonForStop(md.StopReason)}
		}
	}
	resp.Usage = &responsesWireUsage{
		InputTokens:         u.InputTokens,
		OutputTokens:        u.OutputTokens,
		InputTokensDetails:  responsesWireUsageDetails{CachedTokens: u.CacheReadInputTokens, CacheWriteTokens: u.CacheCreationInputTokens},
		OutputTokensDetails: responsesWireUsageDetails{ReasoningTokens: u.ReasoningTokens},
		TotalTokens:         u.InputTokens + u.OutputTokens,
	}
	resp.Output = e.buildCompletedOutput()
	raw, _ := json.Marshal(struct {
		Type     string           `json:"type"`
		Response *respEncSnapshot `json:"response"`
	}{
		Type:     name,
		Response: resp,
	})
	return e.emitEvent(name, string(raw))
}

// ---- snapshot builders ----

// progressSnapshot builds the response.created / response.in_progress payload:
// full snapshot with status in_progress and usage null (fixture lines 2, 5).
func (e *responsesStreamEncoder) progressSnapshot(eventType string) string {
	resp := e.baseSnapshot("in_progress")
	resp.Usage = nil // both progress events carry usage:null
	resp.Output = []responsesWireItem{}
	raw, _ := json.Marshal(struct {
		Type     string           `json:"type"`
		Response *respEncSnapshot `json:"response"`
	}{
		Type:     eventType,
		Response: resp,
	})
	return string(raw)
}

// buildCompletedOutput assembles the output array for response.completed from
// the tracked completed items. Message items carry their accumulated text as
// an output_text part (mirroring the fixture line 29).
func (e *responsesStreamEncoder) buildCompletedOutput() []responsesWireItem {
	out := make([]responsesWireItem, 0, len(e.completedItems))
	for _, item := range e.completedItems {
		switch item.kind {
		case "message":
			out = append(out, responsesWireItem{
				ID:     item.wireID,
				Type:   "message",
				Status: "completed",
				Role:   "assistant",
				Content: &responsesWireContent{
					Parts: []responsesWirePart{outputTextPart(item.text, item.annotations)},
				},
			})
		case "function_call":
			out = append(out, responsesWireItem{
				ID:        item.wireID,
				Type:      "function_call",
				Status:    "completed",
				CallID:    item.callID,
				Name:      item.name,
				Arguments: item.text,
			})
		case "reasoning":
			// summary is schema-required on the official reasoning item.
			rs := responsesWireItem{
				ID:     item.wireID,
				Type:   "reasoning",
				Status: "completed",
			}
			rs.Summary = []responsesWirePart{}
			if item.text != "" {
				rs.Summary = []responsesWirePart{{Type: "summary_text", Text: item.text}}
			}
			out = append(out, rs)
		case "web_search_call":
			out = append(out, responsesWireItem{
				ID:     item.wireID,
				Type:   "web_search_call",
				Status: "completed",
				Action: &responsesWireSearchAction{Type: "search", Query: item.query},
			})
		}
	}
	return out
}

// baseSnapshot is the shared response snapshot skeleton for created/completed.
// The fields mirror the golden fixture's field set (lines 2, 29); the IR does
// not carry instructions/temperature/etc., so those are sensible defaults.
func (e *responsesStreamEncoder) baseSnapshot(status string) *respEncSnapshot {
	return &respEncSnapshot{
		ID:                 e.id,
		Object:             "response",
		CreatedAt:          e.createdAt,
		Status:             status,
		Error:              nil,
		IncompleteDetails:  nil,
		Instructions:       "",
		MaxOutputTokens:    nil,
		Model:              e.model,
		Output:             []responsesWireItem{},
		ParallelToolCalls:  true,
		PreviousResponseID: nil,
		Reasoning:          respEncReasoning{},
		Store:              true,
		Temperature:        1.0,
		Text:               respEncText{Format: respEncTextFormat{Type: "text"}},
		ToolChoice:         "auto",
		Tools:              []json.RawMessage{},
		TopP:               1.0,
		Truncation:         "disabled",
		User:               nil,
		Metadata:           map[string]any{},
	}
}

// respEncSnapshot is the encoder-side response snapshot, mirroring the
// fixture's field set and order. Unlike the decoder's responsesWireResponse
// (which tolerates absent fields), this struct reproduces the exact wire
// shape the fixture carries.
type respEncSnapshot struct {
	ID                 string                      `json:"id"`
	Object             string                      `json:"object"`
	CreatedAt          int64                       `json:"created_at"`
	Status             string                      `json:"status"`
	Error              *wireAPIError               `json:"error"`
	IncompleteDetails  *responsesIncompleteDetails `json:"incomplete_details"`
	Instructions       string                      `json:"instructions"`
	MaxOutputTokens    *int                        `json:"max_output_tokens"`
	AccessPrograms     *json.RawMessage            `json:"access_programs"`
	Model              string                      `json:"model"`
	Output             []responsesWireItem         `json:"output"`
	ParallelToolCalls  bool                        `json:"parallel_tool_calls"`
	PreviousResponseID *string                     `json:"previous_response_id"`
	Reasoning          respEncReasoning            `json:"reasoning"`
	Store              bool                        `json:"store"`
	Temperature        float64                     `json:"temperature"`
	Text               respEncText                 `json:"text"`
	ToolChoice         string                      `json:"tool_choice"`
	Tools              []json.RawMessage           `json:"tools"`
	TopP               float64                     `json:"top_p"`
	Truncation         string                      `json:"truncation"`
	Usage              *responsesWireUsage         `json:"usage"`
	User               *string                     `json:"user"`
	Metadata           map[string]any              `json:"metadata"`
}

type respEncReasoning struct {
	Effort  *string `json:"effort"`
	Summary *string `json:"summary"`
}

type respEncText struct {
	Format respEncTextFormat `json:"format"`
}

type respEncTextFormat struct {
	Type string `json:"type"`
}

// ---- event payload builders ----

func (e *responsesStreamEncoder) outputItemAddedMessage(item *responsesEncItem) string {
	raw, _ := json.Marshal(struct {
		Type        string            `json:"type"`
		OutputIndex int               `json:"output_index"`
		Item        responsesWireItem `json:"item"`
	}{
		Type:        "response.output_item.added",
		OutputIndex: item.outputIx,
		Item: responsesWireItem{
			ID:      item.wireID,
			Type:    "message",
			Status:  "in_progress",
			Role:    "assistant",
			Content: &responsesWireContent{Parts: []responsesWirePart{}},
		},
	})
	return string(raw)
}

func (e *responsesStreamEncoder) outputItemAddedFunctionCall(item *responsesEncItem) string {
	raw, _ := json.Marshal(struct {
		Type        string `json:"type"`
		OutputIndex int    `json:"output_index"`
		Item        struct {
			ID        string `json:"id"`
			Type      string `json:"type"`
			Status    string `json:"status"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"item"`
	}{
		Type:        "response.output_item.added",
		OutputIndex: item.outputIx,
		Item: struct {
			ID        string `json:"id"`
			Type      string `json:"type"`
			Status    string `json:"status"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{
			ID:     item.wireID,
			Type:   "function_call",
			Status: "in_progress",
			CallID: item.callID,
			Name:   item.name,
			// arguments is schema-required on the function_call item; the
			// fragment assembly via function_call_arguments.delta follows.
			Arguments: "",
		},
	})
	return string(raw)
}

func (e *responsesStreamEncoder) outputItemAddedSearch(item *responsesEncItem) string {
	raw, _ := json.Marshal(struct {
		Type        string            `json:"type"`
		OutputIndex int               `json:"output_index"`
		Item        responsesWireItem `json:"item"`
	}{
		Type:        "response.output_item.added",
		OutputIndex: item.outputIx,
		Item: responsesWireItem{
			ID:     item.wireID,
			Type:   "web_search_call",
			Status: "in_progress",
		},
	})
	return string(raw)
}

func (e *responsesStreamEncoder) outputItemAddedReasoning(item *responsesEncItem) string {
	raw, _ := json.Marshal(struct {
		Type        string `json:"type"`
		OutputIndex int    `json:"output_index"`
		Item        struct {
			ID      string              `json:"id"`
			Type    string              `json:"type"`
			Status  string              `json:"status"`
			Summary []responsesWirePart `json:"summary"`
		} `json:"item"`
	}{
		Type:        "response.output_item.added",
		OutputIndex: item.outputIx,
		Item: struct {
			ID      string              `json:"id"`
			Type    string              `json:"type"`
			Status  string              `json:"status"`
			Summary []responsesWirePart `json:"summary"`
		}{
			ID:     item.wireID,
			Type:   "reasoning",
			Status: "in_progress",
			// summary is schema-required on the reasoning item; the summary
			// deltas follow (summary_text assembled by the client).
			Summary: []responsesWirePart{},
		},
	})
	return string(raw)
}

// webSearchCallEvent builds the web_search_call lifecycle events
// (in_progress / searching / completed) addressing the search item by
// item_id + output_index; emitEvent stamps the sequence_number.
func (e *responsesStreamEncoder) webSearchCallEvent(eventType string, item *responsesEncItem) string {
	raw, _ := json.Marshal(struct {
		Type        string `json:"type"`
		ItemID      string `json:"item_id"`
		OutputIndex int    `json:"output_index"`
	}{
		Type:        eventType,
		ItemID:      item.wireID,
		OutputIndex: item.outputIx,
	})
	return string(raw)
}

// contentPartEvent builds response.content_part.added / .done for a message
// item's single output_text part.
func (e *responsesStreamEncoder) contentPartEvent(eventType string, item *responsesEncItem, text string) string {
	raw, _ := json.Marshal(struct {
		Type         string            `json:"type"`
		ItemID       string            `json:"item_id"`
		OutputIndex  int               `json:"output_index"`
		ContentIndex int               `json:"content_index"`
		Part         responsesWirePart `json:"part"`
	}{
		Type:         eventType,
		ItemID:       item.wireID,
		OutputIndex:  item.outputIx,
		ContentIndex: 0,
		Part:         outputTextPart(text, item.annotations),
	})
	return string(raw)
}

// annotationAdded builds response.output_text.annotation.added for one
// citation of a message item's output_text part (streaming-events reference
// and openai-openapi 2.3.0 ResponseOutputTextAnnotationAddedEvent, accessed
// 2026-12-15). annotation_index orders the citations within the part.
func (e *responsesStreamEncoder) annotationAdded(item *responsesEncItem, index int, a ir.Annotation) string {
	raw, _ := json.Marshal(struct {
		Type            string                  `json:"type"`
		ItemID          string                  `json:"item_id"`
		OutputIndex     int                     `json:"output_index"`
		ContentIndex    int                     `json:"content_index"`
		AnnotationIndex int                     `json:"annotation_index"`
		Annotation      responsesWireAnnotation `json:"annotation"`
	}{
		Type:            "response.output_text.annotation.added",
		ItemID:          item.wireID,
		OutputIndex:     item.outputIx,
		ContentIndex:    0,
		AnnotationIndex: index,
		Annotation: responsesWireAnnotation{
			Type:       "url_citation",
			URL:        a.URL,
			Title:      a.Title,
			StartIndex: a.Start,
			EndIndex:   a.End,
		},
	})
	return string(raw)
}

// outputTextDone builds response.output_text.done with the assembled text of
// the item (logprobs is schema-required on the event; the IR does not track
// token logprobs, so it carries the empty array).
func (e *responsesStreamEncoder) outputTextDone(item *responsesEncItem) string {
	raw, _ := json.Marshal(struct {
		Type         string            `json:"type"`
		ItemID       string            `json:"item_id"`
		OutputIndex  int               `json:"output_index"`
		ContentIndex int               `json:"content_index"`
		Text         string            `json:"text"`
		Logprobs     []json.RawMessage `json:"logprobs"`
	}{
		Type:         "response.output_text.done",
		ItemID:       item.wireID,
		OutputIndex:  item.outputIx,
		ContentIndex: 0,
		Text:         item.text,
		Logprobs:     []json.RawMessage{},
	})
	return string(raw)
}

// functionCallArgumentsDone builds response.function_call_arguments.done with
// the complete assembled arguments string.
func (e *responsesStreamEncoder) functionCallArgumentsDone(item *responsesEncItem) string {
	raw, _ := json.Marshal(struct {
		Type        string `json:"type"`
		ItemID      string `json:"item_id"`
		OutputIndex int    `json:"output_index"`
		Arguments   string `json:"arguments"`
	}{
		Type:        "response.function_call_arguments.done",
		ItemID:      item.wireID,
		OutputIndex: item.outputIx,
		Arguments:   item.text,
	})
	return string(raw)
}

func (e *responsesStreamEncoder) textDelta(item *responsesEncItem, text string) string {
	raw, _ := json.Marshal(struct {
		Type         string `json:"type"`
		ItemID       string `json:"item_id"`
		OutputIndex  int    `json:"output_index"`
		ContentIndex int    `json:"content_index"`
		Delta        string `json:"delta"`
		// logprobs is schema-required on the official delta (the official
		// example carries `[]`); token logprobs are not tracked by the IR.
		Logprobs []json.RawMessage `json:"logprobs"`
	}{
		Type:         "response.output_text.delta",
		ItemID:       item.wireID,
		OutputIndex:  item.outputIx,
		ContentIndex: 0,
		Delta:        text,
		Logprobs:     []json.RawMessage{},
	})
	return string(raw)
}

func (e *responsesStreamEncoder) reasoningDelta(item *responsesEncItem, text string) string {
	raw, _ := json.Marshal(struct {
		Type         string `json:"type"`
		ItemID       string `json:"item_id"`
		OutputIndex  int    `json:"output_index"`
		SummaryIndex int    `json:"summary_index"`
		Delta        string `json:"delta"`
	}{
		Type:         "response.reasoning_summary_text.delta",
		ItemID:       item.wireID,
		OutputIndex:  item.outputIx,
		SummaryIndex: 0,
		Delta:        text,
	})
	return string(raw)
}

// reasoningSummaryPartEvent builds response.reasoning_summary_part.added /
// .done for a reasoning item's single summary part.
func (e *responsesStreamEncoder) reasoningSummaryPartEvent(eventType string, item *responsesEncItem, text string) string {
	raw, _ := json.Marshal(struct {
		Type         string            `json:"type"`
		ItemID       string            `json:"item_id"`
		OutputIndex  int               `json:"output_index"`
		SummaryIndex int               `json:"summary_index"`
		Part         responsesWirePart `json:"part"`
	}{
		Type:         eventType,
		ItemID:       item.wireID,
		OutputIndex:  item.outputIx,
		SummaryIndex: 0,
		Part:         responsesWirePart{Type: "summary_text", Text: text},
	})
	return string(raw)
}

// reasoningSummaryTextDone builds response.reasoning_summary_text.done with
// the assembled summary text.
func (e *responsesStreamEncoder) reasoningSummaryTextDone(item *responsesEncItem) string {
	raw, _ := json.Marshal(struct {
		Type         string `json:"type"`
		ItemID       string `json:"item_id"`
		OutputIndex  int    `json:"output_index"`
		SummaryIndex int    `json:"summary_index"`
		Text         string `json:"text"`
	}{
		Type:         "response.reasoning_summary_text.done",
		ItemID:       item.wireID,
		OutputIndex:  item.outputIx,
		SummaryIndex: 0,
		Text:         item.text,
	})
	return string(raw)
}

func (e *responsesStreamEncoder) toolInputDelta(item *responsesEncItem, fragment string) string {
	raw, _ := json.Marshal(struct {
		Type        string `json:"type"`
		ItemID      string `json:"item_id"`
		OutputIndex int    `json:"output_index"`
		Delta       string `json:"delta"`
	}{
		Type:        "response.function_call_arguments.delta",
		ItemID:      item.wireID,
		OutputIndex: item.outputIx,
		Delta:       fragment,
	})
	return string(raw)
}

func (e *responsesStreamEncoder) outputItemDone(item *responsesEncItem) string {
	wireItem := responsesWireItem{
		ID:     item.wireID,
		Type:   item.kind,
		Status: "completed",
	}
	switch item.kind {
	case "message":
		wireItem.Role = "assistant"
		wireItem.Content = &responsesWireContent{
			Parts: []responsesWirePart{outputTextPart(item.text, item.annotations)},
		}
	case "function_call":
		wireItem.CallID = item.callID
		wireItem.Name = item.name
		wireItem.Arguments = item.text
	case "reasoning":
		// summary is schema-required on the reasoning item: the accumulated
		// summary text, or the empty array the official in-flight shape uses.
		wireItem.Summary = []responsesWirePart{}
		if item.text != "" {
			wireItem.Summary = []responsesWirePart{{Type: "summary_text", Text: item.text}}
		}
	case "web_search_call":
		wireItem.Action = &responsesWireSearchAction{Type: "search", Query: item.query}
	}
	raw, _ := json.Marshal(struct {
		Type        string            `json:"type"`
		OutputIndex int               `json:"output_index"`
		Item        responsesWireItem `json:"item"`
	}{
		Type:        "response.output_item.done",
		OutputIndex: item.outputIx,
		Item:        wireItem,
	})
	return string(raw)
}

// emitError maps a terminal ir.Error onto the FLAT Responses error event
// ({type, code, message, param} at top level — no nested error object,
// unlike the chat wire).
func (e *responsesStreamEncoder) emitError(ev ir.StreamEvent) error {
	type flatError struct {
		Type    string  `json:"type"`
		Code    string  `json:"code,omitempty"`
		Message string  `json:"message"`
		Param   *string `json:"param"`
	}
	fe := flatError{Type: "error", Param: nil}
	if ev.Error != nil {
		fe.Code = ev.Error.Code
		fe.Message = ev.Error.Message
	}
	if fe.Message == "" {
		fe.Message = "upstream error"
	}
	raw, err := json.Marshal(fe)
	if err != nil {
		return fmt.Errorf("openai/responses: encode error event: %w", err)
	}
	return e.emitEvent("error", string(raw))
}

// ---- wire I/O ----

// emitEvent writes one named event through the transport sink, stamping the
// Responses sequence_number without each payload builder having to know it.
func (e *responsesStreamEncoder) emitEvent(name, data string) error {
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(data), &m) == nil {
		m["sequence_number"] = json.RawMessage(strconv.Itoa(e.seq))
		e.seq++
		if encoded, err := json.Marshal(m); err == nil {
			data = string(encoded)
		}
	}
	return e.sink.Event(name, data)
}

// emitComment writes one wire comment through the transport sink.
func (e *responsesStreamEncoder) emitComment(text string) error {
	return e.sink.Comment(text)
}

// sseEventSink writes the Responses SSE wire frames.
type sseEventSink struct{ w io.Writer }

func (s sseEventSink) Event(name, data string) error {
	return s.writeRaw("event: " + name + "\ndata: " + data + "\n\n")
}

func (s sseEventSink) Comment(text string) error {
	if text != "" {
		text = " " + text
	}
	return s.writeRaw(":" + text + "\n\n")
}

func (s sseEventSink) writeRaw(raw string) error {
	if _, err := io.WriteString(s.w, raw); err != nil {
		return fmt.Errorf("openai/responses: encode stream: %w", err)
	}
	if f, ok := s.w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}
