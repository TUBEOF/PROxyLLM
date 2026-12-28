// Package openai implements the OpenAI chat-completions codec pair against
// the canonical IR. Wire shapes derive from the golden
// fixtures in testdata/golden/openai/ (developers.openai.com, accessed
// 2026-09-10).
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

// Codec decodes and encodes OpenAI chat-completions wire bodies.
type Codec struct{}

// DecodeRequest decodes an OpenAI chat-completions request body into the IR.
func (Codec) DecodeRequest(raw []byte) (ir.Request, error) {
	var w wireRequest
	if err := json.Unmarshal(raw, &w); err != nil {
		return ir.Request{}, fmt.Errorf("openai: decode request: %w", err)
	}
	req := ir.Request{
		Model:             w.Model,
		MaxTokens:         w.MaxCompletionTokens,
		Temperature:       w.Temperature,
		TopP:              w.TopP,
		Stream:            w.Stream,
		StopSequences:     w.Stop,
		ResponseFormat:    w.ResponseFormat,
		Seed:              w.Seed,
		N:                 w.N,
		ParallelToolCalls: w.ParallelToolCalls,
		ServiceTier:       w.ServiceTier,
		PromptCacheKey:    w.PromptCacheKey,
		ReasoningEffort:   w.ReasoningEffort,
		User:              w.User,
		SourceProtocol:    "openai",
		Passthrough:       ir.UnknownFields(raw, chatRequestFields),
	}
	if req.ReasoningEffort != "" && req.Thinking == nil {
		req.Thinking = &ir.ThinkingConfig{Enabled: true}
	}
	if w.StreamOptions != nil {
		req.StreamOptions, _ = json.Marshal(w.StreamOptions)
	}
	if req.MaxTokens == 0 {
		req.MaxTokens = w.MaxTokens // the chat-wire field name
	}
	for _, wm := range w.Messages {
		switch wm.Role {
		case "system", "developer":
			// System/developer precedence collapses into the IR system
			// list in wire order.
			req.System = append(req.System, ir.TextPart{Text: wm.contentText()})
		case "user":
			req.Messages = append(req.Messages, ir.Message{
				Role:  ir.RoleUser,
				Parts: partsFromContent(wm.Content),
			})
		case "assistant":
			msg := ir.Message{Role: ir.RoleAssistant}
			msg.Parts = partsFromContent(wm.Content)
			for _, wtc := range wm.ToolCalls {
				msg.Parts = append(msg.Parts, toolCallFromWire(wtc))
			}
			req.Messages = append(req.Messages, msg)
		case "tool":
			tr := ir.ToolResultPart{
				ToolUseID: wm.ToolCallID,
				Content:   partsFromContent(wm.Content),
			}
			req.Messages = append(req.Messages, ir.Message{Role: ir.RoleTool, Parts: []ir.Part{tr}})
		}
	}
	for _, wt := range w.Tools {
		if wt.Function.Name != "" {
			req.Tools = append(req.Tools, ir.Tool{
				Name:        wt.Function.Name,
				Description: wt.Function.Description,
				InputSchema: wt.Function.Parameters,
			})
		}
	}
	if w.ToolChoice != nil {
		req.ToolChoice = toolChoiceFromWire(w.ToolChoice)
	}
	return req, nil
}

// EncodeRequest encodes an IR request into an OpenAI chat-completions body.
func (Codec) EncodeRequest(req ir.Request) ([]byte, error) {
	w := wireRequest{
		Model:               req.Model,
		MaxCompletionTokens: req.MaxTokens,
		Temperature:         req.Temperature,
		TopP:                req.TopP,
		Stream:              req.Stream,
		Stop:                req.StopSequences,
		ResponseFormat:      chatResponseFormat(req.ResponseFormat),
		Seed:                req.Seed,
		// n is deliberately not forwarded: the response codecs relay only
		// choice 0, so asking the upstream for more choices would bill the
		// operator and silently discard all but the first.
		ParallelToolCalls: req.ParallelToolCalls,
		ServiceTier:       req.ServiceTier,
		PromptCacheKey:    req.PromptCacheKey,
		ReasoningEffort:   req.ReasoningEffort,
		User:              req.User,
	}
	// Ask the upstream to close a streamed response with a usage chunk.
	// Without it an OpenAI-compatible upstream reports no token counts at
	// all on the stream, and the request log can only record zeros — the
	// log's token/TPS columns are useless. Only meaningful while streaming
	// (the field is otherwise ignored, and some upstreams reject it on a
	// non-streaming request), so it rides the Stream flag.
	if req.Stream {
		w.StreamOptions = &wireStreamOptions{IncludeUsage: true}
		if len(req.StreamOptions) > 0 {
			var so wireStreamOptions
			if json.Unmarshal(req.StreamOptions, &so) == nil {
				w.StreamOptions = &so
			}
		}
	}
	for _, sys := range req.System {
		w.Messages = append(w.Messages, wireMessage{Role: "system", Content: wireContent{Str: &sys.Text}})
	}
	for _, m := range req.Messages {
		wm := wireMessage{Role: string(m.Role)}
		var after []wireMessage // messages that follow this one immediately
		switch m.Role {
		case ir.RoleSystem:
			// A system-role message inside messages (Claude Code appends
			// one for hook output / injected reminders; the Anthropic
			// codec decodes it verbatim). Falls through to the OpenAI
			// chat system message — and must never leave the zero-value
			// wireContent whose marshal is "content":null (Ollama 400
			// invalid message content type: <nil>).
			var sb strings.Builder
			for _, p := range m.Parts {
				if tp, ok := p.(ir.TextPart); ok {
					sb.WriteString(tp.Text)
				}
			}
			text := sb.String()
			wm.Content = wireContent{Str: &text}
		case ir.RoleUser:
			// Anthropic carries tool results inside a user message, sometimes
			// beside reminder text (Claude Code appends one per turn). The
			// chat wire requires role:"tool" with the matching tool_call_id
			// for each result, so emit those first and keep the remaining
			// user content as its own message. A user message without tool
			// results keeps the plain path (including the empty-content
			// shape).
			rest := make([]ir.Part, 0, len(m.Parts))
			hasResult := false
			for _, p := range m.Parts {
				tr, ok := p.(ir.ToolResultPart)
				if !ok {
					rest = append(rest, p)
					continue
				}
				hasResult = true
				w.Messages = append(w.Messages, wireMessage{
					Role:       "tool",
					ToolCallID: tr.ToolUseID,
					Content:    contentFromParts(tr.Content),
				})
			}
			if !hasResult {
				wm.Content = contentFromParts(m.Parts)
			} else if len(rest) > 0 {
				wm.Content = contentFromParts(rest)
			} else {
				continue
			}
		case ir.RoleAssistant:
			wm.Content = contentFromParts(m.Parts)
			histCalls := 0
			type serverCall struct {
				use ir.ServerToolUsePart
				id  string // the wire id, minted when the part carried none
			}
			var srvCalls []serverCall
			var srvResults []ir.ServerToolResultPart
			for _, p := range m.Parts {
				switch pt := p.(type) {
				case ir.ToolCallPart:
					histCalls++
					wm.ToolCalls = append(wm.ToolCalls, toolCallToWire(pt, histCalls))
				case ir.ServerToolUsePart:
					histCalls++
					wc := toolCallToWire(ir.ToolCallPart(pt), histCalls)
					srvCalls = append(srvCalls, serverCall{use: pt, id: wc.ID})
					wm.ToolCalls = append(wm.ToolCalls, wc)
				case ir.ServerToolResultPart:
					srvResults = append(srvResults, pt)
				}
			}
			// A replayed server-tool exchange has no block on this wire:
			// each use rides the assistant message as a function call and
			// its result follows as role:"tool" in call order, carrying the
			// model-facing payload the emulation rounds use — the model must
			// read where its earlier answer came from.
			for _, c := range srvCalls {
				for i, res := range srvResults {
					if res.ToolUseID != c.use.ID {
						continue
					}
					srvResults = append(srvResults[:i], srvResults[i+1:]...)
					after = append(after, serverToolResultMessage(c.id,
						ir.ToolCallPart{ID: c.id, Name: c.use.Name, Input: c.use.Input}, res))
					break
				}
			}
			for _, res := range srvResults {
				after = append(after, serverToolResultMessage(res.ToolUseID,
					ir.ToolCallPart{ID: res.ToolUseID, Name: res.ToolName}, res))
			}
		case ir.RoleTool:
			wm.Role = "tool"
			for _, p := range m.Parts {
				if tr, ok := p.(ir.ToolResultPart); ok {
					wm.ToolCallID = tr.ToolUseID
					wm.Content = contentFromParts(tr.Content)
				}
			}
		}
		w.Messages = append(w.Messages, wm)
		w.Messages = append(w.Messages, after...)
	}
	for _, t := range req.Tools {
		schema := t.InputSchema
		if len(schema) == 0 || string(schema) == "null" {
			// omitempty on an empty schema drops the field upstream —
			// a function tool without any parameters object can be
			// rejected by strict providers; {} is the documented
			// "no parameters" shape.
			schema = json.RawMessage(`{}`)
		}
		w.Tools = append(w.Tools, wireTool{
			Type: "function",
			Function: wireFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  schema,
			},
		})
	}
	if req.ToolChoice != nil {
		w.ToolChoice = toolChoiceToWire(req.ToolChoice)
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return nil, fmt.Errorf("openai: encode request: %w", err)
	}
	return ir.MergePassthrough(raw, ir.PassthroughFor(req, "openai"))
}

// chatResponseFormat normalizes the IR response_format for the chat wire.
// A Responses text.format ({type, name, schema}) is wrapped into the chat
// {type:"json_schema", json_schema:{...}} shape; a text format is omitted.
func chatResponseFormat(raw json.RawMessage) json.RawMessage {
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
	if _, ok := m["json_schema"]; ok {
		return raw // already chat-shaped
	}
	var typ string
	_ = json.Unmarshal(m["type"], &typ)
	if typ == "" || typ == "object" {
		// A bare JSON schema (Ollama format) becomes a chat json_schema.
		wrapped, err := json.Marshal(map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": "response", "schema": raw},
		})
		if err == nil {
			return wrapped
		}
		return raw
	}
	if typ == "text" {
		return nil
	}
	if typ != "json_schema" {
		return raw
	}
	inner := make(map[string]json.RawMessage)
	for _, k := range []string{"name", "schema", "strict", "description"} {
		if v, ok := m[k]; ok {
			inner[k] = v
		}
	}
	wrapped, err := json.Marshal(map[string]any{
		"type":        "json_schema",
		"json_schema": inner,
	})
	if err != nil {
		return raw
	}
	return wrapped
}

// DecodeResponse decodes an OpenAI chat-completions response body into the IR.
func (Codec) DecodeResponse(raw []byte) (ir.Response, error) {
	var w wireResponse
	if err := json.Unmarshal(raw, &w); err != nil {
		return ir.Response{}, fmt.Errorf("openai: decode response: %w", err)
	}
	resp := ir.Response{
		ID:    w.ID,
		Model: w.Model,
		Usage: usageFromWire(w.Usage),
	}
	if len(w.Choices) > 0 {
		resp.StopReason = stopReasonFromWire(w.Choices[0].FinishReason)
		msg := w.Choices[0].Message
		if msg != nil {
			// Reasoning trace first (reasoning models serve the trace
			// before the answer; a reasoning field on a message with no
			// trace must not fabricate an empty block).
			if r := msg.reasoningText(); r != "" {
				resp.Content = append(resp.Content, ir.ThinkingPart{Thinking: r})
			}
			if msg.Content.Str != nil && *msg.Content.Str != "" {
				resp.Content = append(resp.Content, ir.TextPart{Text: *msg.Content.Str})
			}
			for _, wt := range msg.ToolCalls {
				resp.Content = append(resp.Content, toolCallFromWire(wt))
			}
		}
	}
	return resp, nil
}

// EncodeResponse encodes an IR response into an OpenAI chat-completions body.
func (Codec) EncodeResponse(resp ir.Response) ([]byte, error) {
	w := wireResponse{
		ID:      resp.ID,
		Object:  "chat.completion",
		Model:   resp.Model,
		Created: time.Now().Unix(),
		Usage:   usageToWire(resp.Usage),
	}
	msg := &wireMessage{Role: "assistant"}
	calls := 0
	for _, p := range resp.Content {
		switch pt := p.(type) {
		case ir.TextPart:
			msg.Content = wireContent{Str: &pt.Text}
		case ir.ToolCallPart:
			calls++
			msg.ToolCalls = append(msg.ToolCalls, toolCallToWire(pt, calls))
		}
	}
	finish := "stop"
	if resp.StopReason != "" {
		finish = stopReasonToWire(resp.StopReason)
	}
	w.Choices = []wireChoice{{
		Index:        0,
		Message:      msg,
		FinishReason: finish,
		Logprobs:     nil, // explicit null: not requested on this surface
	}}
	raw, err := json.Marshal(w)
	if err != nil {
		return nil, fmt.Errorf("openai: encode response: %w", err)
	}
	return raw, nil
}

// NewStreamDecoder returns the OpenAI chat-completions SSE stream decoder for r.
func NewStreamDecoder(r io.Reader) translate.StreamDecoder {
	return newStreamDecoder(r)
}

// ---- wire types (mirror the golden fixtures) ----

// wireContent is an OpenAI message content value: a plain string, null, or
// an array of typed parts.
type wireContent struct {
	Str    *string
	Parts  []wireContentPart
	IsNull bool
}

func (c *wireContent) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		c.IsNull = true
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

func (c wireContent) MarshalJSON() ([]byte, error) {
	if c.Str != nil {
		return json.Marshal(*c.Str)
	}
	if c.IsNull && c.Parts == nil {
		return []byte("null"), nil
	}
	return json.Marshal(c.Parts)
}

type wireContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *wireImageURL `json:"image_url,omitempty"`
}

type wireImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

type wireToolCall struct {
	Index    int          `json:"index,omitempty"` // streaming only
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function wireFunction `json:"function"`
}

type wireFunction struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Parameters is the tool's JSON schema. omitempty would drop an empty
	// schema upstream — a strict provider (schema-less function tool) is
	// rejected; the absent-schema case normalizes to {} (schema present
	// but empty object, the OpenAI request shape for "no validation").
	Parameters json.RawMessage `json:"parameters,omitempty"`
	Arguments  string          `json:"arguments,omitempty"` // chat: JSON string
}

type wireMessage struct {
	Role    string      `json:"role"`
	Content wireContent `json:"content"`
	// Reasoning carries the reasoning trace from OpenAI-compat providers
	// that serve thinking on the chat surface. Field names vary: Ollama
	// streams `reasoning` and returns `reasoning_content` non-streaming
	// (issue ollama/ollama#17911 documents the asymmetry), DeepSeek-style
	// providers use `reasoning_content` in both. Both decode into these
	// fields; callers merge via reasoningText().
	Reasoning        string         `json:"reasoning,omitempty"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
	ToolCalls        []wireToolCall `json:"tool_calls,omitempty"`
}

// reasoningText returns the message's reasoning trace regardless of which
// wire field carried it (never both in practice; reasoning wins).
func (m wireMessage) reasoningText() string {
	if m.Reasoning != "" {
		return m.Reasoning
	}
	return m.ReasoningContent
}

func (m wireMessage) contentText() string {
	if m.Content.Str != nil {
		return *m.Content.Str
	}
	// Block-form system content concatenates text parts.
	var sb strings.Builder
	for _, p := range m.Content.Parts {
		if p.Type == "text" {
			sb.WriteString(p.Text)
		}
	}
	return sb.String()
}

type wireTool struct {
	Type     string       `json:"type"`
	Function wireFunction `json:"function"`
}

type wireToolChoice struct {
	// raw is the original value: a string ("auto") or an object.
	Str    *string
	Object *wireToolChoiceObject
}

type wireToolChoiceObject struct {
	Type     string       `json:"type"`
	Function wireFunction `json:"function"`
}

func (c *wireToolChoice) UnmarshalJSON(b []byte) error {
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

func (c wireToolChoice) MarshalJSON() ([]byte, error) {
	if c.Str != nil {
		return json.Marshal(*c.Str)
	}
	return json.Marshal(c.Object)
}

type wireRequest struct {
	Model               string             `json:"model"`
	Messages            []wireMessage      `json:"messages"`
	Tools               []wireTool         `json:"tools,omitempty"`
	ToolChoice          *wireToolChoice    `json:"tool_choice,omitempty"`
	MaxCompletionTokens int                `json:"max_completion_tokens,omitempty"`
	MaxTokens           int                `json:"max_tokens,omitempty"`
	Temperature         *float64           `json:"temperature,omitempty"`
	TopP                *float64           `json:"top_p,omitempty"`
	Stream              bool               `json:"stream,omitempty"`
	StreamOptions       *wireStreamOptions `json:"stream_options,omitempty"`
	Stop                stringOrArray      `json:"stop,omitempty"`
	ResponseFormat      json.RawMessage    `json:"response_format,omitempty"`
	Seed                *int               `json:"seed,omitempty"`
	N                   *int               `json:"n,omitempty"`
	ParallelToolCalls   *bool              `json:"parallel_tool_calls,omitempty"`
	ServiceTier         string             `json:"service_tier,omitempty"`
	PromptCacheKey      string             `json:"prompt_cache_key,omitempty"`
	ReasoningEffort     string             `json:"reasoning_effort,omitempty"`
	User                string             `json:"user,omitempty"`
}

// stringOrArray accepts the chat API's `string | string[] | null` stop field.
// The reference allows a single string; unmarshalling it into []string
// outright would reject a legal client request.
type stringOrArray []string

func (s *stringOrArray) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var v string
		if err := json.Unmarshal(trimmed, &v); err != nil {
			return err
		}
		*s = []string{v}
		return nil
	}
	var v []string
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return err
	}
	*s = v
	return nil
}

// chatRequestFields is the set of top-level members the codec translates.
// Everything else rides ir.Request.Passthrough for same-protocol re-encodes.
var chatRequestFields = map[string]bool{
	"model": true, "messages": true, "tools": true, "tool_choice": true,
	"max_completion_tokens": true, "max_tokens": true, "temperature": true,
	"top_p": true, "stream": true, "stream_options": true, "stop": true,
	"response_format": true, "seed": true, "n": true,
	"parallel_tool_calls": true, "service_tier": true,
	"prompt_cache_key": true, "reasoning_effort": true, "user": true,
}

// wireStreamOptions carries the OpenAI stream_options object. include_usage
// appends a final chunk whose usage object holds the turn's token counts —
// the only way a streamed response reports them.
type wireStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type wireUsageDetails struct {
	CachedTokens    int  `json:"cached_tokens,omitempty"`
	ReasoningTokens int  `json:"reasoning_tokens,omitempty"`
	reasoningSet    bool // whether reasoning_tokens was present (even zero)
}

func (d *wireUsageDetails) UnmarshalJSON(data []byte) error {
	var raw struct {
		CachedTokens    *int `json:"cached_tokens"`
		ReasoningTokens *int `json:"reasoning_tokens"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.CachedTokens != nil {
		d.CachedTokens = *raw.CachedTokens
	}
	if raw.ReasoningTokens != nil {
		d.ReasoningTokens = *raw.ReasoningTokens
		d.reasoningSet = true
	}
	return nil
}

type wireUsage struct {
	PromptTokens            int               `json:"prompt_tokens"`
	CompletionTokens        int               `json:"completion_tokens"`
	TotalTokens             int               `json:"total_tokens"`
	PromptTokensDetails     *wireUsageDetails `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *wireUsageDetails `json:"completion_tokens_details,omitempty"`
}

type wireChoice struct {
	Index        int          `json:"index"`
	Message      *wireMessage `json:"message,omitempty"`
	Delta        *wireMessage `json:"delta,omitempty"`
	FinishReason string       `json:"finish_reason"`
	// Logprobs is the per-choice logprobs member: null when the surface
	// did not request them (the official example emits `"logprobs": null`;
	// the key is schema-required on every choice). Upstream-reported token
	// logprobs would need IR threading this build does not carry.
	Logprobs *json.RawMessage `json:"logprobs"`
}

type wireResponse struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Model   string        `json:"model"`
	Created int64         `json:"created"`
	Choices []wireChoice  `json:"choices"`
	Usage   wireUsage     `json:"usage"`
	Error   *wireAPIError `json:"error,omitempty"`
}

type wireAPIError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
}

// ---- conversions ----

func partsFromContent(c wireContent) []ir.Part {
	var parts []ir.Part
	if c.Str != nil && *c.Str != "" {
		parts = append(parts, ir.TextPart{Text: *c.Str})
	}
	for _, p := range c.Parts {
		switch p.Type {
		case "text":
			parts = append(parts, ir.TextPart{Text: p.Text})
		case "image_url":
			if p.ImageURL == nil {
				continue
			}
			// A data: URI is split into payload + media type here; keeping
			// the whole URI in URL would lose the bytes on re-encode.
			parts = append(parts, imagePartFromURL(p.ImageURL.URL, p.ImageURL.Detail))
		}
	}
	return parts
}

func contentFromParts(parts []ir.Part) wireContent {
	var c wireContent
	text := ""
	hasText := false
	for _, p := range parts {
		switch pt := p.(type) {
		case ir.TextPart:
			if hasText {
				c.Parts = append(c.Parts, wireContentPart{Type: "text", Text: pt.Text})
				continue
			}
			text, hasText = pt.Text, true
		case ir.ImagePart:
			// A Files-API file-source image (Source "file") names a file the
			// origin Anthropic account holds; this wire cannot fetch it, and
			// an image_url with an empty URL is invalid on the wire — the
			// part drops as the documented degradation (matrix catalog №2).
			if pt.Source == "file" && pt.Data == "" {
				continue
			}
			c.Parts = append(c.Parts, wireContentPart{Type: "image_url", ImageURL: &wireImageURL{
				URL:    imageURL(pt),
				Detail: pt.Detail,
			}})
		case ir.ToolCallPart:
			// Assembled by the caller into ToolCalls; not content parts.
		case ir.ToolResultPart:
			if tp, ok := anyTextPart(pt.Content); ok {
				text, hasText = tp, true
			}
		}
	}
	if len(c.Parts) > 0 {
		if hasText {
			c.Parts = append([]wireContentPart{{Type: "text", Text: text}}, c.Parts...)
		}
		return c
	}
	if hasText {
		c.Str = &text
		return c
	}
	// No encodable content (e.g. an assistant turn carrying only tool
	// calls — the standard agent-loop history shape): emit the empty
	// string, never null. Ollama's OpenAI-compatibility endpoint rejects
	// null content with HTTP 400 "invalid message content type: <nil>"
	// (ollama openai/openai.go: "invalid message content type: %T" on
	// the nil interface; mnfst/manifest#2721 reproduces it on
	// ollama-cloud, magnitudedev/magnitude#42 locally). Genuine OpenAI
	// accepts both, and partsFromContent decodes "" and null to the
	// same zero parts, so the round trip is invariant.
	empty := ""
	c.Str = &empty
	return c
}

func anyTextPart(parts []ir.Part) (string, bool) {
	for _, p := range parts {
		if tp, ok := p.(ir.TextPart); ok {
			return tp.Text, true
		}
	}
	return "", false
}

func imageURL(p ir.ImagePart) string {
	if p.Source == "base64" || p.Data != "" {
		return "data:" + p.MediaType + ";base64," + p.Data
	}
	return p.URL
}

func toolCallFromWire(w wireToolCall) ir.ToolCallPart {
	return ir.ToolCallPart{
		ID:    w.ID,
		Name:  w.Function.Name,
		Input: json.RawMessage(w.Function.Arguments),
	}
}

// toolCallToWire renders a tool call. The official tool_call object requires
// an id; an id-less call (upstreams like native Ollama carry none) mints the
// nth `call_<n>` of this response — deterministic, and the client replays it
// as tool_call_id.
func toolCallToWire(tc ir.ToolCallPart, ordinal int) wireToolCall {
	args := string(tc.Input)
	if args == "" {
		args = "{}"
	}
	id := tc.ID
	if id == "" {
		id = fmt.Sprintf("call_%d", ordinal-1)
	}
	return wireToolCall{
		ID:       id,
		Type:     "function",
		Function: wireFunction{Name: tc.Name, Arguments: args},
	}
}

// serverToolResultMessage renders a replayed server-tool result as the chat
// wire's role:"tool" answer to its call, with the model-facing payload
// (tool_use_id, search array or fetch object) as the content.
func serverToolResultMessage(toolCallID string, call ir.ToolCallPart, res ir.ServerToolResultPart) wireMessage {
	payload := ir.ServerToolResultPayload(call, res)
	return wireMessage{Role: "tool", ToolCallID: toolCallID, Content: wireContent{Str: &payload}}
}

func toolChoiceFromWire(w *wireToolChoice) *ir.ToolChoice {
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
		return &ir.ToolChoice{Type: ir.ToolChoiceTool, Name: w.Object.Function.Name}
	}
	return nil
}

func toolChoiceToWire(tc *ir.ToolChoice) *wireToolChoice {
	switch tc.Type {
	case ir.ToolChoiceAuto, ir.ToolChoiceNone, ir.ToolChoiceAny:
		s := map[ir.ToolChoiceType]string{
			ir.ToolChoiceAuto: "auto",
			ir.ToolChoiceNone: "none",
			ir.ToolChoiceAny:  "required",
		}[tc.Type]
		return &wireToolChoice{Str: &s}
	case ir.ToolChoiceTool:
		return &wireToolChoice{Object: &wireToolChoiceObject{
			Type:     "function",
			Function: wireFunction{Name: tc.Name},
		}}
	default:
		return nil
	}
}

func usageFromWire(w wireUsage) ir.Usage {
	u := ir.Usage{
		InputTokens:  w.PromptTokens,
		OutputTokens: w.CompletionTokens,
	}
	if w.PromptTokensDetails != nil {
		u.CacheReadInputTokens = w.PromptTokensDetails.CachedTokens
	}
	if w.CompletionTokensDetails != nil {
		u.ReasoningTokens = w.CompletionTokensDetails.ReasoningTokens
		u.ReasoningTokensReported = w.CompletionTokensDetails.reasoningSet
	}
	return u
}

func usageToWire(u ir.Usage) wireUsage {
	w := wireUsage{
		PromptTokens:     u.InputTokens,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      u.InputTokens + u.OutputTokens,
	}
	if u.CacheReadInputTokens != 0 {
		w.PromptTokensDetails = &wireUsageDetails{CachedTokens: u.CacheReadInputTokens}
	}
	if u.ReasoningTokens != 0 {
		w.CompletionTokensDetails = &wireUsageDetails{ReasoningTokens: u.ReasoningTokens}
	}
	return w
}

func stopReasonFromWire(s string) ir.StopReason {
	switch s {
	case "stop":
		return ir.StopEndTurn
	case "length":
		return ir.StopMaxTokens
	case "tool_calls", "function":
		return ir.StopToolUse
	case "content_filter":
		return ir.StopContentFilter
	case "refusal":
		return ir.StopRefusal
	default:
		return ""
	}
}

func stopReasonToWire(s ir.StopReason) string {
	switch s {
	case ir.StopEndTurn:
		return "stop"
	case ir.StopMaxTokens:
		return "length"
	case ir.StopToolUse:
		return "tool_calls"
	case ir.StopContentFilter:
		return "content_filter"
	case ir.StopRefusal:
		return "refusal"
	case ir.StopStopSequence:
		return "stop"
	default:
		return "stop"
	}
}
