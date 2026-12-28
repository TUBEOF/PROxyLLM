// Responses-API codec pair against the canonical IR. Wire shapes derive
// from the golden fixtures in testdata/golden/openai/responses-*
// (developers.openai.com/api/reference/resources/responses/methods/create,
// accessed 2026-09-10) and the streaming reference
// (developers.openai.com/api/docs/api-reference/responses-streaming,
// accessed 2026-09-10). The ChatGPT/Codex backend's required request
// envelope — `store` always present and false — is pinned by
// testdata/golden/openai-codex/responses-request.json (codex-rs, accessed
// 2026-10-17).
//
// Key wire differences from chat-completions:
//   - `input` is a plain string or a typed item array (not `messages`).
//   - `instructions` carries the system prompt (plus system-role items).
//   - function tools are FLAT: {type:"function", name, ...} with no nested
//     function wrapper, and tool_choice objects are {type:"function", name}.
//   - tool calls are first-class `function_call` output items keyed by
//     `call_id`; results come back as `function_call_output` items.
//   - usage is {input_tokens, output_tokens, output_tokens_details:
//     {reasoning_tokens}, total_tokens}.
package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/tubeof/proxyllm/internal/translate"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// ResponsesCodec decodes and encodes OpenAI Responses-API wire bodies.
type ResponsesCodec struct{}

// DecodeRequest decodes a Responses-API request body into the IR.
func (ResponsesCodec) DecodeRequest(raw []byte) (ir.Request, error) {
	var w responsesWireRequest
	if err := json.Unmarshal(raw, &w); err != nil {
		return ir.Request{}, fmt.Errorf("openai/responses: decode request: %w", err)
	}
	req := ir.Request{
		Model:              w.Model,
		MaxTokens:          w.MaxOutputTokens,
		Temperature:        w.Temperature,
		TopP:               w.TopP,
		Stream:             w.Stream,
		ToolChoice:         responsesToolChoiceFromWire(w.ToolChoice),
		PreviousResponseID: w.PreviousResponseID,
		ParallelToolCalls:  w.ParallelToolCalls,
		ServiceTier:        w.ServiceTier,
		Include:            w.Include,
		Metadata:           w.Metadata,
		ClientMetadata:     w.ClientMetadata,
		PromptCacheKey:     w.PromptCacheKey,
		StreamOptions:      w.StreamOptions,
		SourceProtocol:     "openai-responses",
		Passthrough:        ir.UnknownFields(raw, responsesRequestFields),
	}
	if w.Text != nil {
		req.ResponseFormat = w.Text.Format
		req.TextVerbosity = w.Text.Verbosity
	}
	if w.Instructions != "" {
		// instructions is the Responses system prompt.
		req.System = append(req.System, ir.TextPart{Text: w.Instructions})
	}
	if w.Input != nil {
		for _, item := range w.Input.Items {
			req.Messages = append(req.Messages, responsesMessageFromItem(item)...)
		}
		if w.Input.Str != nil {
			req.Messages = append(req.Messages, ir.Message{
				Role:  ir.RoleUser,
				Parts: []ir.Part{ir.TextPart{Text: *w.Input.Str}},
			})
		}
	}
	for _, wt := range w.Tools {
		if wt.Name != "" {
			req.Tools = append(req.Tools, ir.Tool{
				Name:        wt.Name,
				Description: wt.Description,
				InputSchema: wt.Parameters,
			})
			continue
		}
		// A built-in server tool (web_search / web_search_preview /
		// web_fetch): the compat layer converts it into an emulated client
		// tool when the target cannot serve it natively.
		family := ir.Tool{Type: wt.Type}.ServerToolName()
		if family == "" {
			continue
		}
		req.Tools = append(req.Tools, ir.Tool{
			Name:        family,
			Type:        wt.Type,
			Description: wt.Description,
			ServerTool:  &ir.ServerToolConfig{},
		})
	}
	if w.Reasoning != nil && w.Reasoning.Effort != "" {
		// reasoning.effort marks enabled thinking AND carries the effort:
		// the compat layer may later nil Thinking, so the level must ride
		// ReasoningEffort rather than being reconstructed from a bool.
		req.Thinking = &ir.ThinkingConfig{Enabled: true}
		req.ReasoningEffort = w.Reasoning.Effort
	}
	if w.Reasoning != nil {
		req.ReasoningSummary = w.Reasoning.Summary
	}
	return req, nil
}

// EncodeRequest encodes an IR request into a Responses-API body.
func (ResponsesCodec) EncodeRequest(req ir.Request) ([]byte, error) {
	w := responsesWireRequest{
		Model:           req.Model,
		MaxOutputTokens: req.MaxTokens,
		Temperature:     req.Temperature,
		TopP:            req.TopP,
		Stream:          req.Stream,
		ToolChoice:      responsesToolChoiceToWire(req.ToolChoice),
		// No upstream is ever asked to retain a request — and the codex
		// backend rejects a body that leaves the field unset (see the field
		// comment on responsesWireRequest.Store).
		Store: false,

		PreviousResponseID: req.PreviousResponseID,
		ParallelToolCalls:  req.ParallelToolCalls,
		ServiceTier:        req.ServiceTier,
		Include:            req.Include,
		Metadata:           req.Metadata,
		ClientMetadata:     req.ClientMetadata,
		PromptCacheKey:     req.PromptCacheKey,
		StreamOptions:      req.StreamOptions,
	}
	if len(req.ResponseFormat) > 0 || req.TextVerbosity != "" {
		w.Text = &responsesWireText{
			Format:    responsesTextFormat(req.ResponseFormat),
			Verbosity: req.TextVerbosity,
		}
	}
	if len(req.System) > 0 {
		texts := make([]string, 0, len(req.System))
		for _, sys := range req.System {
			texts = append(texts, sys.Text)
		}
		w.Instructions = strings.Join(texts, "\n\n")
	}
	input := &responsesWireInput{}
	for _, m := range req.Messages {
		input.Items = append(input.Items, responsesItemsFromMessage(m)...)
	}
	w.Input = input
	for _, t := range req.Tools {
		if t.Type != "" && !t.Emulated {
			// A native built-in server tool keeps only its wire type; the
			// built-in object has no name/description/parameters.
			w.Tools = append(w.Tools, responsesWireTool{Type: t.Type})
			continue
		}
		w.Tools = append(w.Tools, responsesWireTool{
			Type:        "function",
			Name:        t.Name,
			Description: t.Description,
			Parameters:  t.InputSchema,
		})
	}
	if req.ReasoningEffort != "" {
		w.Reasoning = &responsesWireReasoning{Effort: req.ReasoningEffort, Summary: req.ReasoningSummary}
	} else if req.Thinking != nil && req.Thinking.Enabled {
		w.Reasoning = &responsesWireReasoning{Effort: effortFor(req), Summary: req.ReasoningSummary}
	} else if len(req.ReasoningSummary) > 0 {
		w.Reasoning = &responsesWireReasoning{Summary: req.ReasoningSummary}
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return nil, fmt.Errorf("openai/responses: encode request: %w", err)
	}
	return ir.MergePassthrough(raw, ir.PassthroughFor(req, "openai-responses"))
}

// responsesTextFormat normalizes the IR response_format for the Responses
// wire. A chat response_format ({type:"json_schema", json_schema:{...}}) is
// unwrapped into the Responses text.format shape; simple types pass through.
func responsesTextFormat(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil && s == "json" {
			return json.RawMessage(`{"type":"json_object"}`)
		}
		return raw
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return raw
	}
	innerRaw, ok := m["json_schema"]
	if !ok {
		var typ string
		_ = json.Unmarshal(m["type"], &typ)
		if typ == "" || typ == "object" {
			// A bare JSON schema (Ollama format) becomes a Responses
			// text.format json_schema.
			wrapped, err := json.Marshal(map[string]any{
				"type": "json_schema", "name": "response", "schema": raw,
			})
			if err == nil {
				return wrapped
			}
		}
		return raw // already Responses-shaped (or a simple type)
	}
	var inner map[string]json.RawMessage
	if json.Unmarshal(innerRaw, &inner) != nil {
		return raw
	}
	out := map[string]json.RawMessage{"type": json.RawMessage(`"json_schema"`)}
	for k, v := range inner {
		if k != "type" {
			out[k] = v
		}
	}
	merged, err := json.Marshal(out)
	if err != nil {
		return raw
	}
	return merged
}

// DecodeResponse decodes a Responses-API response body into the IR.
func (ResponsesCodec) DecodeResponse(raw []byte) (ir.Response, error) {
	var w responsesWireResponse
	if err := json.Unmarshal(raw, &w); err != nil {
		return ir.Response{}, fmt.Errorf("openai/responses: decode response: %w", err)
	}
	resp := ir.Response{
		ID:    w.ID,
		Model: w.Model,
		Usage: responsesUsageFromWire(w.Usage),
	}
	hasToolCall := false
	for _, item := range w.Output {
		switch item.Type {
		case "message":
			resp.Content = append(resp.Content, responsesPartsFromContent(item.Content)...)
		case "function_call":
			hasToolCall = true
			resp.Content = append(resp.Content, ir.ToolCallPart{
				ID:    item.CallID,
				Name:  item.Name,
				Input: json.RawMessage(item.Arguments),
			})
		case "reasoning":
			// Reasoning items carry summary text + encrypted_content;
			// the encrypted content rides verbatim as the signature (never
			// fabricated).
			resp.Content = append(resp.Content, ir.ThinkingPart{
				Thinking:  responsesSummaryText(item.Summary),
				Signature: item.EncryptedContent,
			})
		}
	}
	switch w.Status {
	case "incomplete":
		resp.StopReason = incompleteStopReason(w.IncompleteDetails)
	default:
		if hasToolCall {
			resp.StopReason = ir.StopToolUse
		} else {
			resp.StopReason = ir.StopEndTurn
		}
	}
	return resp, nil
}

// EncodeResponse encodes an IR response into a Responses-API body. The
// envelope reuses the streaming snapshot's shape (the same official schema
// governs both), so every schema-required member is present.
func (ResponsesCodec) EncodeResponse(resp ir.Response) ([]byte, error) {
	status := "completed"
	var details *responsesIncompleteDetails
	switch resp.StopReason {
	case ir.StopMaxTokens, ir.StopContentFilter, ir.StopPauseTurn:
		status = "incomplete"
		details = &responsesIncompleteDetails{Reason: incompleteReasonForStop(resp.StopReason)}
	}
	w := responsesResponseEnvelope(status, resp.ID, resp.Model, time.Now().Unix())
	w.Usage = responsesUsageToWire(resp.Usage)
	w.IncompleteDetails = details
	calls := 0
	for _, p := range resp.Content {
		switch pt := p.(type) {
		case ir.TextPart:
			w.Output = append(w.Output, responsesMessageItem(pt.Text, pt.Annotations, w.Output))
		case ir.ToolCallPart:
			calls++
			args := string(pt.Input)
			if args == "" {
				args = "{}"
			}
			callID := pt.ID
			if callID == "" {
				// id-less call (native Ollama upstreams): the official
				// function_call item requires call_id — mint call_<n>.
				callID = fmt.Sprintf("call_%d", calls-1)
			}
			w.Output = append(w.Output, responsesWireItem{
				Type:      "function_call",
				CallID:    callID,
				Name:      pt.Name,
				Arguments: args,
			})
		case ir.ThinkingPart:
			w.Output = append(w.Output, responsesReasoningItem(pt.Thinking, pt.Signature, w.Output))
		case ir.ServerToolUsePart:
			// web_search rendering per the Responses contract: one item per
			// use, status completed, the action carrying the query the model
			// searched. web_fetch has no sibling item type in the contract,
			// so it stays unrepresented here (the Anthropic surface renders
			// both; the Chat/Ollama surfaces drop both — matrix, translation
			// matrix).
			if pt.Name != "web_search" {
				continue
			}
			var in struct {
				Query string `json:"query"`
			}
			_ = json.Unmarshal(pt.Input, &in)
			w.Output = append(w.Output, responsesWireItem{
				Type:   "web_search_call",
				ID:     pt.ID,
				Status: "completed",
				Action: &responsesWireSearchAction{Type: "search", Query: in.Query},
			})
		case ir.ServerToolResultPart:
			// The result block carries no item of its own on this wire: the
			// search item above is the client-visible fact, and results are
			// opt-in (include web_search_call.results). Nothing is dropped
			// that the contract expects here.
			continue
		}
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return nil, fmt.Errorf("openai/responses: encode response: %w", err)
	}
	return raw, nil
}

// responsesResponseEnvelope builds the shared response envelope skeleton:
// every member the official schema requires with its documented neutral
// value (the streaming snapshots carry the identical set).
func responsesResponseEnvelope(status, id, model string, createdAt int64) *responsesWireResponse {
	return &responsesWireResponse{
		ID:                id,
		Object:            "response",
		CreatedAt:         createdAt,
		Status:            status,
		Error:             nil,
		IncompleteDetails: nil,
		Instructions:      "",
		Tools:             []json.RawMessage{},
		ParallelToolCalls: true,
		Metadata:          map[string]string{},
		ToolChoice:        &responsesToolChoice{Str: strPtr("auto")},
		Temperature:       floatPtr(1.0),
		TopP:              floatPtr(1.0),
		AccessPrograms:    nil,
		Model:             model,
		Output:            []responsesWireItem{},
	}
}

// responsesMessageItem builds a completed message item; the item id is
// minted per envelope (the official items carry ids).
func responsesMessageItem(text string, annotations []ir.Annotation, soFar []responsesWireItem) responsesWireItem {
	return responsesWireItem{
		ID:     fmt.Sprintf("msg_%d", responsesItemsOfKind("message", soFar)),
		Type:   "message",
		Status: "completed",
		Role:   "assistant",
		// An output message's content is a typed part array
		// ([{"type":"output_text","text":...}]), never a plain string
		// (a plain string is an *input* shorthand).
		Content: &responsesWireContent{Parts: []responsesWirePart{outputTextPart(text, annotations)}},
	}
}

// responsesReasoningItem builds a reasoning item; encrypted_content is the
// upstream-encrypted payload (rides verbatim, never fabricated). summary is
// required on the official item: the accumulated summary text when present,
// otherwise an empty array — the shape the in-flight wire uses.
func responsesReasoningItem(thinking, signature string, soFar []responsesWireItem) responsesWireItem {
	item := responsesWireItem{
		ID:               fmt.Sprintf("rs_%d", responsesItemsOfKind("reasoning", soFar)),
		Type:             "reasoning",
		EncryptedContent: signature,
	}
	item.Summary = []responsesWirePart{}
	if thinking != "" {
		item.Summary = []responsesWirePart{{Type: "summary_text", Text: thinking}}
	}
	return item
}

// responsesItemsOfKind counts the items of one kind already built — the id
// minting mirrors the streaming encoder's counters (msg_n / fc_n / rs_n).
func responsesItemsOfKind(kind string, items []responsesWireItem) int {
	n := 0
	for _, it := range items {
		if it.Type == kind {
			n++
		}
	}
	return n
}

func strPtr(s string) *string     { return &s }
func floatPtr(f float64) *float64 { return &f }

// NewResponsesStreamDecoder returns the Responses-API SSE stream decoder for r.
func NewResponsesStreamDecoder(r io.Reader) translate.StreamDecoder {
	return newResponsesStreamDecoder(r)
}

// ---- wire types (mirror the golden fixtures) ----

// responsesWireInput is the request `input`: a plain string or an item array.
type responsesWireInput struct {
	Str   *string
	Items []responsesWireItem
}

func (in *responsesWireInput) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		in.Str = &s
		return nil
	}
	return json.Unmarshal(b, &in.Items)
}

func (in responsesWireInput) MarshalJSON() ([]byte, error) {
	if in.Str != nil {
		return json.Marshal(*in.Str)
	}
	return json.Marshal(in.Items)
}

// responsesWireContent is a message item's `content`: a plain string or a
// part array (input_text/output_text/input_image).
type responsesWireContent struct {
	Str   *string
	Parts []responsesWirePart
}

func (c *responsesWireContent) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		c.Str = &s
		return nil
	}
	return json.Unmarshal(b, &c.Parts)
}

func (c responsesWireContent) MarshalJSON() ([]byte, error) {
	if c.Str != nil {
		return json.Marshal(*c.Str)
	}
	if c.Parts == nil {
		return []byte("null"), nil
	}
	return json.Marshal(c.Parts)
}

type responsesWirePart struct {
	Type string `json:"type"`
	// text is required on both input_text and output_text parts; empty
	// text stays present as "" (the OutputTextContent schema requires the
	// key even for the degradation-empty message item).
	Text     string `json:"text"`
	ImageURL string `json:"image_url,omitempty"`
	Detail   string `json:"detail,omitempty"`

	// Annotations/Logprobs are schema-required members of an output_text
	// part (the official example carries empty arrays). Pointers so the
	// shared part struct omits both on *input* parts (InputTextContent has
	// neither) and emits present-but-empty on output_text parts. Annotations
	// carries the proxy's own citations; upstream logprobs are not tracked by
	// the IR this build carries.
	Annotations *[]responsesWireAnnotation `json:"annotations,omitempty"`
	Logprobs    *[]json.RawMessage         `json:"logprobs,omitempty"`
}

// responsesWireAnnotation is one URLCitation entry of an output_text part's
// annotations array (openai-openapi 2.3.0 UrlCitationBody): every member is
// required.
type responsesWireAnnotation struct {
	Type       string `json:"type"`
	URL        string `json:"url"`
	Title      string `json:"title"`
	StartIndex int    `json:"start_index"`
	EndIndex   int    `json:"end_index"`
}

// wireAnnotations renders the IR citations as url_citation objects. The
// schema requires the array, so an empty result stays an empty non-nil slice.
func wireAnnotations(annotations []ir.Annotation) *[]responsesWireAnnotation {
	out := make([]responsesWireAnnotation, 0, len(annotations))
	for _, a := range annotations {
		out = append(out, responsesWireAnnotation{
			Type:       "url_citation",
			URL:        a.URL,
			Title:      a.Title,
			StartIndex: a.Start,
			EndIndex:   a.End,
		})
	}
	return &out
}

// outputTextPart renders the output_text part of a completed message item,
// with the schema-required annotations/logprobs arrays — the annotations the
// routing layer resolved, empty when it resolved none.
func outputTextPart(text string, annotations []ir.Annotation) responsesWirePart {
	lp := []json.RawMessage{}
	return responsesWirePart{Type: "output_text", Text: text, Annotations: wireAnnotations(annotations), Logprobs: &lp}
}

// responsesWireItem is one input or output item: message, function_call,
// function_call_output, or reasoning.
type responsesWireItem struct {
	Type   string `json:"type"`
	ID     string `json:"id,omitempty"`
	Status string `json:"status,omitempty"`
	Role   string `json:"role,omitempty"`

	Content *responsesWireContent `json:"content,omitempty"`

	// function_call / function_call_output.
	CallID    string                `json:"call_id,omitempty"`
	Name      string                `json:"name,omitempty"`
	Arguments string                `json:"arguments,omitempty"`
	Output    *responsesWireContent `json:"output,omitempty"`

	// reasoning items.
	Summary          []responsesWirePart `json:"summary,omitempty"`
	EncryptedContent string              `json:"encrypted_content,omitempty"`

	// web_search_call: the item the real Responses API emits for a server-
	// executed web search (verified 2026-11-02 against the OpenAI SDK types
	// and openresponses.org: id, status, action{type:"search",query}).
	// The item carries no results — citations ride the message's
	// output_text annotations; the same shape round-trips as an input item.
	Action *responsesWireSearchAction `json:"action,omitempty"`
}

// responsesWireSearchAction is web_search_call's action object. Only the
// search variant is produced by emulation; the wire may carry open_page and
// find_in_page variants on replay, which decode raw and re-emit untouched.
type responsesWireSearchAction struct {
	Type  string `json:"type"`
	Query string `json:"query,omitempty"`

	// Raw preserves an action whose type the proxy does not produce —
	// verbatim in, verbatim out.
	Raw map[string]json.RawMessage `json:"-"`
}

func (a *responsesWireSearchAction) UnmarshalJSON(b []byte) error {
	if err := json.Unmarshal(b, &a.Raw); err != nil {
		return err
	}
	if t, ok := a.Raw["type"]; ok {
		_ = json.Unmarshal(t, &a.Type)
	}
	if q, ok := a.Raw["query"]; ok {
		_ = json.Unmarshal(q, &a.Query)
	}
	return nil
}

func (a responsesWireSearchAction) MarshalJSON() ([]byte, error) {
	if a.Raw != nil {
		return json.Marshal(a.Raw)
	}
	body := map[string]any{"type": a.Type}
	if a.Query != "" {
		body["query"] = a.Query
	}
	return json.Marshal(body)
}

// responsesWireTool is a FLAT function tool: no nested function wrapper.
type responsesWireTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

// responsesToolChoice is the tool_choice value: a string or a flat
// {type:"function", name} object.
type responsesToolChoice struct {
	Str    *string
	Object *responsesToolChoiceObject
}

type responsesToolChoiceObject struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

func (c *responsesToolChoice) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		c.Str = &s
		return nil
	}
	return json.Unmarshal(b, &c.Object)
}

func (c responsesToolChoice) MarshalJSON() ([]byte, error) {
	if c.Str != nil {
		return json.Marshal(*c.Str)
	}
	return json.Marshal(c.Object)
}

type responsesWireReasoning struct {
	Effort  string          `json:"effort,omitempty"`
	Summary json.RawMessage `json:"summary,omitempty"`
}

type responsesWireText struct {
	Format    json.RawMessage `json:"format,omitempty"`
	Verbosity string          `json:"verbosity,omitempty"`
}

type responsesWireRequest struct {
	Model           string                  `json:"model"`
	Input           *responsesWireInput     `json:"input"`
	Instructions    string                  `json:"instructions,omitempty"`
	Tools           []responsesWireTool     `json:"tools,omitempty"`
	ToolChoice      *responsesToolChoice    `json:"tool_choice,omitempty"`
	MaxOutputTokens int                     `json:"max_output_tokens,omitempty"`
	Temperature     *float64                `json:"temperature,omitempty"`
	TopP            *float64                `json:"top_p,omitempty"`
	Reasoning       *responsesWireReasoning `json:"reasoning,omitempty"`
	Stream          bool                    `json:"stream,omitempty"`

	PreviousResponseID string             `json:"previous_response_id,omitempty"`
	ParallelToolCalls  *bool              `json:"parallel_tool_calls,omitempty"`
	ServiceTier        string             `json:"service_tier,omitempty"`
	Include            []string           `json:"include,omitempty"`
	Metadata           map[string]string  `json:"metadata,omitempty"`
	ClientMetadata     map[string]string  `json:"client_metadata,omitempty"`
	PromptCacheKey     string             `json:"prompt_cache_key,omitempty"`
	StreamOptions      json.RawMessage    `json:"stream_options,omitempty"`
	Text               *responsesWireText `json:"text,omitempty"`

	// Store is the Responses API's request-retention flag. Always false, and
	// deliberately NOT omitempty: (i) the proxy never asks an upstream to
	// retain a request, and (ii) the ChatGPT/Codex backend REQUIRES the field
	// to be present and false — a body without it is answered
	// 400 {"detail":"Store must be set to false"} (observed live 2026-10-17).
	// codex-rs declares it without a skip attribute and sets it false on every
	// request (codex-api/src/common.rs, core/src/client.rs); transcribed into
	// testdata/golden/openai-codex/responses-request.json. Adding omitempty or
	// a *bool here would silently reopen that 400 — the contract test
	// TestResponsesEncodeRequest_StoreIsFalse pins it.
	Store bool `json:"store"`
}

// responsesRequestFields is the set of top-level members the codec translates.
var responsesRequestFields = map[string]bool{
	"model": true, "input": true, "instructions": true, "tools": true,
	"tool_choice": true, "max_output_tokens": true, "temperature": true,
	"top_p": true, "reasoning": true, "stream": true,
	"previous_response_id": true, "parallel_tool_calls": true,
	"service_tier": true, "include": true, "metadata": true,
	"client_metadata": true, "prompt_cache_key": true,
	"stream_options": true, "text": true, "store": true,
	// The WebSocket envelope adds type:"response.create"; it is not a
	// Responses body field and must never ride the upstream request.
	"type": true,
}

// responsesWireUsageDetails carries both details objects' counters: the
// input-side details require cached_tokens + cache_write_tokens, the
// output-side reasoning_tokens (official 2026-11 schema) — the extra keys
// are permitted members of the other side's object, so one shared struct
// keeps decode tolerant and encode complete.
type responsesWireUsageDetails struct {
	CachedTokens     int  `json:"cached_tokens"`
	CacheWriteTokens int  `json:"cache_write_tokens"`
	ReasoningTokens  int  `json:"reasoning_tokens"`
	cacheWriteSet    bool // whether cache_write_tokens was present (even zero)
	reasoningSet     bool // whether reasoning_tokens was present (even zero)
}

func (d *responsesWireUsageDetails) UnmarshalJSON(data []byte) error {
	var raw struct {
		CachedTokens     *int `json:"cached_tokens"`
		CacheWriteTokens *int `json:"cache_write_tokens"`
		ReasoningTokens  *int `json:"reasoning_tokens"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.CachedTokens != nil {
		d.CachedTokens = *raw.CachedTokens
	}
	if raw.CacheWriteTokens != nil {
		d.CacheWriteTokens = *raw.CacheWriteTokens
		d.cacheWriteSet = true
	}
	if raw.ReasoningTokens != nil {
		d.ReasoningTokens = *raw.ReasoningTokens
		d.reasoningSet = true
	}
	return nil
}

type responsesWireUsage struct {
	InputTokens         int                       `json:"input_tokens"`
	OutputTokens        int                       `json:"output_tokens"`
	InputTokensDetails  responsesWireUsageDetails `json:"input_tokens_details"`
	OutputTokensDetails responsesWireUsageDetails `json:"output_tokens_details"`
	TotalTokens         int                       `json:"total_tokens"`
}

// responsesWireResponse is the full client-facing response envelope.
// Every member the official schema requires (access_programs, created_at,
// error, incomplete_details, instructions, tools, parallel_tool_calls,
// metadata, tool_choice, temperature, top_p — plus id/object/status/model/
// output/usage) is present on the wire; unknown-when-untracked members emit
// their documented neutral values (null / auto / 1.0 / true) exactly like
// the streaming snapshots.
// responsesIncompleteDetails is the documented incomplete_details object;
// reason is one of max_output_tokens, max_messages, content_filter, steered or
// reasoning_deadline_exceeded (developers.openai.com/api/reference/resources/responses
// schema, accessed 2026-12-28).
type responsesIncompleteDetails struct {
	Reason string `json:"reason"`
}

// incompleteStopReason maps the documented incomplete_details.reason (pinned
// schema 2.3.0: max_output_tokens, max_messages, content_filter, steered —
// openai-responses schema meta, accessed 2026-11-03) onto the IR:
// max_output_tokens is the token cut-off; content_filter is the safety filter;
// steered (safe-boundary WebSocket pause) and max_messages (message-limit
// cut-off) are resumable pauses; an absent or unrecognized reason reads as
// max_tokens so the client still sees the answer as incomplete. Reasons added
// after the pinned schema (e.g. reasoning_deadline_exceeded in the 2026-12
// persistent-reasoning guide) are unverified against the pinned schema and
// take that conservative default.
func incompleteStopReason(d *responsesIncompleteDetails) ir.StopReason {
	if d != nil {
		switch d.Reason {
		case "content_filter":
			return ir.StopContentFilter
		case "steered", "max_messages":
			return ir.StopPauseTurn
		}
	}
	return ir.StopMaxTokens
}

// incompleteReasonForStop is the inverse of incompleteStopReason for the
// encode side.
func incompleteReasonForStop(s ir.StopReason) string {
	switch s {
	case ir.StopContentFilter:
		return "content_filter"
	case ir.StopPauseTurn:
		return "steered"
	default:
		return "max_output_tokens"
	}
}

type responsesWireResponse struct {
	ID                string                      `json:"id"`
	Object            string                      `json:"object"`
	CreatedAt         int64                       `json:"created_at"`
	Status            string                      `json:"status"`
	Error             *wireAPIError               `json:"error"`
	IncompleteDetails *responsesIncompleteDetails `json:"incomplete_details"`
	Instructions      string                      `json:"instructions"`
	Tools             []json.RawMessage           `json:"tools"`
	ParallelToolCalls bool                        `json:"parallel_tool_calls"`
	Metadata          map[string]string           `json:"metadata"`
	ToolChoice        *responsesToolChoice        `json:"tool_choice"`
	Temperature       *float64                    `json:"temperature"`
	TopP              *float64                    `json:"top_p"`
	AccessPrograms    *json.RawMessage            `json:"access_programs"`
	Model             string                      `json:"model"`
	Output            []responsesWireItem         `json:"output"`
	Usage             *responsesWireUsage         `json:"usage"`
}

// ---- conversions ----

// responsesMessageFromItem maps one input item onto IR messages.
func responsesMessageFromItem(item responsesWireItem) []ir.Message {
	switch item.Type {
	case "message":
		switch item.Role {
		case "system", "developer":
			if item.Content != nil {
				if text := responsesContentText(item.Content); text != "" {
					return []ir.Message{{Role: ir.RoleSystem, Parts: []ir.Part{ir.TextPart{Text: text}}}}
				}
			}
			return nil
		case "assistant":
			return []ir.Message{{
				Role:  ir.RoleAssistant,
				Parts: responsesPartsFromContent(item.Content),
			}}
		default: // user
			return []ir.Message{{
				Role:  ir.RoleUser,
				Parts: responsesPartsFromContent(item.Content),
			}}
		}
	case "function_call":
		// call_id keys the call; arguments is a JSON string.
		return []ir.Message{{
			Role: ir.RoleAssistant,
			Parts: []ir.Part{ir.ToolCallPart{
				ID:    item.CallID,
				Name:  item.Name,
				Input: json.RawMessage(item.Arguments),
			}},
		}}
	case "function_call_output":
		content := responsesPartsFromContent(item.Output)
		if content == nil {
			content = []ir.Part{ir.TextPart{}}
		}
		return []ir.Message{{
			Role: ir.RoleTool,
			Parts: []ir.Part{ir.ToolResultPart{
				ToolUseID: item.CallID,
				Content:   content,
			}},
		}}
	case "reasoning":
		return []ir.Message{{
			Role: ir.RoleAssistant,
			Parts: []ir.Part{ir.ThinkingPart{
				Thinking:  responsesSummaryText(item.Summary),
				Signature: item.EncryptedContent,
			}},
		}}
	case "web_search_call":
		// A client replaying the previous turn's search item (the contract's
		// restore-into-context path) must reach the upstream as part of the
		// conversation instead of being silently dropped. The IR carries it
		// as the server-tool use it is: the action's raw JSON rides Input,
		// and the same-wire encoder re-renders the item.
		action := responsesActionInput(item.Action)
		if action == "" {
			return nil
		}
		return []ir.Message{{
			Role: ir.RoleAssistant,
			Parts: []ir.Part{ir.ServerToolUsePart{
				ID:    item.ID,
				Name:  "web_search",
				Input: json.RawMessage(action),
			}},
		}}
	default:
		return nil
	}
}

// responsesActionInput flattens the item's action object into the JSON the
// IR's ServerToolUsePart.Input carries (the same shape the encoder reads the
// search query back out of).
func responsesActionInput(action *responsesWireSearchAction) string {
	if action == nil {
		return ""
	}
	raw, err := json.Marshal(action)
	if err != nil || len(raw) == 0 {
		return ""
	}
	return string(raw)
}

// responsesActionFromInput rebuilds the action object from the input JSON a
// decoded ServerToolUsePart carries (decode(encode(x)) symmetry).
func responsesActionFromInput(input json.RawMessage) *responsesWireSearchAction {
	if len(input) == 0 {
		return nil
	}
	var a responsesWireSearchAction
	if err := json.Unmarshal(input, &a); err != nil {
		return nil
	}
	return &a
}

// responsesItemsFromMessage maps one IR message onto input items.
func responsesItemsFromMessage(m ir.Message) []responsesWireItem {
	switch m.Role {
	case ir.RoleSystem:
		// System prompt rides in `instructions` (encode side); system
		// messages have no Responses input equivalent beyond system-role
		// items, which decode consumes above.
		var text string
		for _, p := range m.Parts {
			if tp, ok := p.(ir.TextPart); ok {
				if text != "" {
					text += "\n\n"
				}
				text += tp.Text
			}
		}
		return []responsesWireItem{{Type: "message", Role: "system", Content: &responsesWireContent{Str: &text}}}
	case ir.RoleUser:
		// Anthropic carries tool results inside a user message, sometimes
		// beside reminder text (the chat encoder splits the same shape —
		// openai.go EncodeRequest, RoleUser): emit one function_call_output
		// item per result (the API reference requires call_id + output;
		// accessed 2026-12-06) and keep the remaining user content as its
		// own user item.
		var items []responsesWireItem
		rest := make([]ir.Part, 0, len(m.Parts))
		for _, p := range m.Parts {
			tr, ok := p.(ir.ToolResultPart)
			if !ok {
				rest = append(rest, p)
				continue
			}
			items = append(items, responsesWireItem{
				Type:   "function_call_output",
				CallID: tr.ToolUseID,
				Output: responsesContentFromParts(tr.Content, "output_text"),
			})
		}
		if len(rest) > 0 {
			items = append(items, responsesWireItem{
				Type:    "message",
				Role:    "user",
				Content: responsesContentFromParts(rest, "input_text"),
			})
		}
		return items
	case ir.RoleAssistant:
		var items []responsesWireItem
		var textParts []ir.Part
		for _, p := range m.Parts {
			switch pt := p.(type) {
			case ir.ToolCallPart:
				args := string(pt.Input)
				if args == "" {
					args = "{}"
				}
				items = append(items, responsesWireItem{
					Type:      "function_call",
					CallID:    pt.ID,
					Name:      pt.Name,
					Arguments: args,
				})
			case ir.ThinkingPart:
				item := responsesWireItem{Type: "reasoning"}
				if pt.Thinking != "" {
					item.Summary = []responsesWirePart{{Type: "summary_text", Text: pt.Thinking}}
				}
				item.EncryptedContent = pt.Signature
				items = append(items, item)
			case ir.ServerToolUsePart:
				// The replayed search item: the contract restores it into
				// the context (input item web_search_call with its action).
				if pt.Name != "web_search" {
					break
				}
				items = append(items, responsesWireItem{
					Type:   "web_search_call",
					ID:     pt.ID,
					Status: "completed",
					Action: responsesActionFromInput(pt.Input),
				})
			case ir.ServerToolResultPart:
				// Results are output the client opts into (include
				// web_search_call.results), never conversation input: the
				// result block has no input item on this wire. Keeping it in
				// textParts would emit an empty message item, which this wire
				// forbids.
				continue
			default:
				textParts = append(textParts, pt)
			}
		}
		if len(textParts) > 0 {
			items = append(items, responsesWireItem{
				Type:    "message",
				Status:  "completed",
				Role:    "assistant",
				Content: responsesContentFromParts(textParts, "output_text"),
			})
		}
		return items
	case ir.RoleTool:
		var items []responsesWireItem
		for _, p := range m.Parts {
			if tr, ok := p.(ir.ToolResultPart); ok {
				items = append(items, responsesWireItem{
					Type:   "function_call_output",
					CallID: tr.ToolUseID,
					Output: responsesContentFromParts(tr.Content, "output_text"),
				})
			}
		}
		return items
	default:
		return nil
	}
}

func responsesPartsFromContent(c *responsesWireContent) []ir.Part {
	if c == nil {
		return nil
	}
	var parts []ir.Part
	if c.Str != nil && *c.Str != "" {
		parts = append(parts, ir.TextPart{Text: *c.Str})
	}
	for _, p := range c.Parts {
		switch p.Type {
		case "input_text", "output_text", "summary_text", "refusal":
			parts = append(parts, ir.TextPart{Text: p.Text})
		case "input_image":
			// Same data:-URI split as the chat decoder — the whole URI must
			// not ride in URL, or the payload is lost on re-encode.
			parts = append(parts, imagePartFromURL(p.ImageURL, p.Detail))
		}
	}
	return parts
}

func responsesContentFromParts(parts []ir.Part, textType string) *responsesWireContent {
	if len(parts) == 0 {
		return nil
	}
	if len(parts) == 1 {
		if tp, ok := parts[0].(ir.TextPart); ok {
			s := tp.Text
			return &responsesWireContent{Str: &s}
		}
	}
	c := &responsesWireContent{}
	for _, p := range parts {
		switch pt := p.(type) {
		case ir.TextPart:
			c.Parts = append(c.Parts, responsesWirePart{Type: textType, Text: pt.Text})
		case ir.ImagePart:
			// Same file-source degradation as the chat encoder: the id
			// names a file this wire cannot fetch, and an input_image with
			// an empty URL is invalid (matrix catalog №2).
			if pt.Source == "file" && pt.Data == "" {
				continue
			}
			c.Parts = append(c.Parts, responsesWirePart{
				Type:     "input_image",
				ImageURL: imageURL(pt),
				Detail:   pt.Detail,
			})
		}
	}
	if c.Parts == nil {
		return nil
	}
	return c
}

func responsesContentText(c *responsesWireContent) string {
	if c.Str != nil {
		return *c.Str
	}
	var out []string
	for _, p := range c.Parts {
		if p.Type == "input_text" || p.Type == "output_text" {
			out = append(out, p.Text)
		}
	}
	return strings.Join(out, "\n\n")
}

func responsesSummaryText(summary []responsesWirePart) string {
	var out []string
	for _, p := range summary {
		if p.Type == "summary_text" {
			out = append(out, p.Text)
		}
	}
	return strings.Join(out, "\n")
}

func responsesToolChoiceFromWire(w *responsesToolChoice) *ir.ToolChoice {
	if w == nil {
		return nil
	}
	if w.Str != nil {
		switch *w.Str {
		case "auto":
			return &ir.ToolChoice{Type: ir.ToolChoiceAuto}
		case "none":
			return &ir.ToolChoice{Type: ir.ToolChoiceNone}
		case "required":
			return &ir.ToolChoice{Type: ir.ToolChoiceAny}
		}
		return nil
	}
	if w.Object != nil && w.Object.Type == "function" {
		return &ir.ToolChoice{Type: ir.ToolChoiceTool, Name: w.Object.Name}
	}
	return nil
}

func responsesToolChoiceToWire(tc *ir.ToolChoice) *responsesToolChoice {
	if tc == nil {
		return nil
	}
	switch tc.Type {
	case ir.ToolChoiceAuto, ir.ToolChoiceNone, ir.ToolChoiceAny:
		s := map[ir.ToolChoiceType]string{
			ir.ToolChoiceAuto: "auto",
			ir.ToolChoiceNone: "none",
			ir.ToolChoiceAny:  "required",
		}[tc.Type]
		return &responsesToolChoice{Str: &s}
	case ir.ToolChoiceTool:
		return &responsesToolChoice{Object: &responsesToolChoiceObject{
			Type: "function",
			Name: tc.Name,
		}}
	default:
		return nil
	}
}

func responsesUsageFromWire(w *responsesWireUsage) ir.Usage {
	if w == nil {
		return ir.Usage{}
	}
	u := ir.Usage{
		InputTokens:              w.InputTokens,
		OutputTokens:             w.OutputTokens,
		CacheReadInputTokens:     w.InputTokensDetails.CachedTokens,
		CacheCreationInputTokens: w.InputTokensDetails.CacheWriteTokens,
		ReasoningTokens:          w.OutputTokensDetails.ReasoningTokens,
		CacheCreationReported:    w.InputTokensDetails.cacheWriteSet,
		ReasoningTokensReported:  w.OutputTokensDetails.reasoningSet,
	}
	return u
}

// responsesUsageToWire renders usage with the official detail objects always
// present: cached_tokens ← IR cache reads, cache_write_tokens ← IR cache
// writes, reasoning_tokens ← IR reasoning (explicit zeros when unreported).
func responsesUsageToWire(u ir.Usage) *responsesWireUsage {
	w := &responsesWireUsage{
		InputTokens:         u.InputTokens,
		OutputTokens:        u.OutputTokens,
		InputTokensDetails:  responsesWireUsageDetails{CachedTokens: u.CacheReadInputTokens, CacheWriteTokens: u.CacheCreationInputTokens},
		OutputTokensDetails: responsesWireUsageDetails{ReasoningTokens: u.ReasoningTokens},
		TotalTokens:         u.InputTokens + u.OutputTokens,
	}
	return w
}

// effortFromBudget reconstructs a reasoning effort level from the IR budget
// (inverse of the budget-less decode; thresholds mirror the ollama codec's
// budget→effort mapping).
func effortFromBudget(budget int) string {
	switch {
	case budget >= 8192:
		return "high"
	case budget >= 4096:
		return "medium"
	case budget > 0:
		return "low"
	default:
		return "medium"
	}
}

// effortFor picks the reasoning effort for a request: the compat-policy
// mapping (ir.ReasoningEffort, set by routing) wins over the
// codec's own budget heuristic — the policy layer owns the decision so it
// is observable in route_trace, never silent.
func effortFor(req ir.Request) string {
	if req.ReasoningEffort != "" {
		return req.ReasoningEffort
	}
	return effortFromBudget(req.Thinking.BudgetTokens)
}
