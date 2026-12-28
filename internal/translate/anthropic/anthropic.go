// Package anthropic implements the Anthropic Messages API codec pair against
// the canonical IR. Wire shapes derive from the golden
// fixtures in testdata/golden/anthropic/ (docs.anthropic.com, accessed
// 2026-09-10).
package anthropic

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/tubeof/proxyllm/internal/translate"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// defaultMaxTokens is the fallback for cross-protocol requests that did not
// carry a max_tokens (the Anthropic wire requires the field and rejects 0).
const defaultMaxTokens = 4096

// Codec decodes and encodes Anthropic Messages wire bodies.
type Codec struct{}

// DecodeRequest decodes an Anthropic Messages request body into the IR.
func (Codec) DecodeRequest(raw []byte) (ir.Request, error) {
	var w wireRequest
	if err := json.Unmarshal(raw, &w); err != nil {
		return ir.Request{}, fmt.Errorf("anthropic: decode request: %w", err)
	}
	req := ir.Request{
		Model:          w.Model,
		MaxTokens:      w.MaxTokens,
		Temperature:    w.Temperature,
		TopP:           w.TopP,
		TopK:           w.TopK,
		StopSequences:  w.StopSequences,
		Stream:         w.Stream,
		Metadata:       w.Metadata,
		ServiceTier:    w.ServiceTier,
		SourceProtocol: "anthropic",
		Passthrough:    ir.UnknownFields(raw, anthropicRequestFields),
	}
	// The recorded gateway controls: an explicit effort rides the IR's
	// reasoning-effort field (the target encoder maps it), context edits
	// decode into the typed view the policy traces. Both fields ALSO stay
	// in the raw passthrough (they are not in anthropicRequestFields), so a
	// same-protocol round trip still carries the wire shape verbatim.
	if w.OutputConfig != nil && w.OutputConfig.Effort != "" {
		req.ReasoningEffort = w.OutputConfig.Effort
		req.MarkerEffortFromOutputConfig = true
	}
	if w.ContextManagement != nil {
		for _, edit := range w.ContextManagement.Edits {
			keep := ""
			if edit.Keep != nil {
				var ks string
				if json.Unmarshal(edit.Keep, &ks) == nil {
					keep = ks
				}
			}
			req.ContextManagement = append(req.ContextManagement, ir.ContextEdit{Type: edit.Type, Keep: keep})
		}
	}

	if w.Thinking != nil {
		req.Thinking = &ir.ThinkingConfig{
			Enabled:      w.Thinking.Type == "enabled",
			BudgetTokens: w.Thinking.BudgetTokens,
			Adaptive:     w.Thinking.Type == "adaptive",
			Display:      w.Thinking.Display,
		}
	}
	if w.System != nil {
		if w.System.Str != nil && *w.System.Str != "" {
			req.System = append(req.System, ir.TextPart{Text: *w.System.Str})
		}
		for _, b := range w.System.Blocks {
			if b.Type == "text" {
				req.System = append(req.System, ir.TextPart{
					Text:         b.Text,
					CacheControl: cacheControlFromWire(b.CacheControl),
				})
			}
		}
	}
	for _, wm := range w.Messages {
		msg := ir.Message{Role: ir.Role(wm.Role)}
		if wm.Content != nil {
			if wm.Content.Str != nil && *wm.Content.Str != "" {
				msg.Parts = append(msg.Parts, ir.TextPart{Text: *wm.Content.Str})
			}
			for _, b := range wm.Content.Blocks {
				if p, ok := partFromBlock(b); ok {
					msg.Parts = append(msg.Parts, p)
				}
			}
		}
		req.Messages = append(req.Messages, msg)
	}
	for _, wt := range w.Tools {
		req.Tools = append(req.Tools, toolFromWire(wt))
	}
	if w.ToolChoice != nil {
		req.ToolChoice = toolChoiceFromWire(w.ToolChoice)
	}
	return req, nil
}

// EncodeRequest encodes an IR request into an Anthropic Messages body.
func (Codec) EncodeRequest(req ir.Request) ([]byte, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens
	}
	w := wireRequest{
		Model:         req.Model,
		MaxTokens:     maxTokens,
		Temperature:   req.Temperature,
		TopP:          req.TopP,
		TopK:          req.TopK,
		StopSequences: req.StopSequences,
		Stream:        req.Stream,
	}
	// Anthropic's metadata object only accepts user_id; forwarding arbitrary
	// OpenAI/Responses metadata would be a 400.
	if v, ok := req.Metadata["user_id"]; ok {
		w.Metadata = map[string]string{"user_id": v}
	}
	// service_tier is a closed enum on this wire.
	switch req.ServiceTier {
	case "auto", "standard_only":
		w.ServiceTier = req.ServiceTier
	}
	if len(req.System) > 0 {
		sys := &wireContent{}
		for _, tp := range req.System {
			sys.Blocks = append(sys.Blocks, wireBlock{
				Type:         "text",
				Text:         tp.Text,
				CacheControl: cacheControlToWire(tp.CacheControl),
			})
		}
		w.System = sys
	}
	for _, m := range req.Messages {
		role := string(m.Role)
		if m.Role == ir.RoleTool {
			// Anthropic has no tool role; tool results ride in user
			// messages as tool_result blocks.
			role = "user"
		}
		wm := wireMessage{Role: role, Content: &wireContent{}}
		for _, p := range m.Parts {
			wm.Content.Blocks = append(wm.Content.Blocks, blockFromPart(p))
		}
		w.Messages = append(w.Messages, wm)
	}
	for _, t := range req.Tools {
		w.Tools = append(w.Tools, toolToWire(t))
	}
	if req.ToolChoice != nil {
		w.ToolChoice = toolChoiceToWire(req.ToolChoice)
	}
	budget := 0
	if req.Thinking != nil {
		switch {
		case req.Thinking.Adaptive:
			w.Thinking = &wireThinking{Type: "adaptive", Display: req.Thinking.Display}
		case req.Thinking.Enabled:
			budget = req.Thinking.BudgetTokens
			if budget <= 0 {
				budget = ir.BudgetFromEffort(req.ReasoningEffort)
			}
			if budget <= 0 {
				budget = 2048
			}
		}
	} else if req.ReasoningEffort != "" {
		budget = ir.BudgetFromEffort(req.ReasoningEffort)
	}
	if budget > 0 {
		// Anthropic requires budget_tokens >= 1024 and < max_tokens, and
		// thinking tokens count toward max_tokens: keep the visible-output
		// reserve and omit thinking when no legal budget fits instead of
		// leaving the answer one token.
		if limit := maxTokens - ir.VisibleOutputReserveTokens; budget > limit {
			budget = limit
		}
		if budget >= ir.MinThinkingBudgetTokens {
			w.Thinking = &wireThinking{Type: "enabled", BudgetTokens: budget}
		}
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return nil, fmt.Errorf("anthropic: encode request: %w", err)
	}
	passthrough := adjustOutputConfigEffort(ir.PassthroughFor(req, "anthropic"), req.ReasoningEffort)
	return ir.MergePassthrough(raw, passthrough)
}

// anthropicOutputEffort maps an IR effort onto the Anthropic
// output_config.effort vocabulary (low, medium, high, xhigh, max —
// anthropic-sdk-python OutputConfigParam, accessed 2026-12-28). The IR's
// minimal tier has no Anthropic value and uses the lowest documented level.
func anthropicOutputEffort(effort string) string {
	if effort == "minimal" {
		return "low"
	}
	return effort
}

// adjustOutputConfigEffort rewrites a same-protocol output_config.effort to
// the effective (policy-fitted) effort so a lowered or cleared effort reaches
// the upstream instead of the pre-fit value riding the raw passthrough. Other
// output_config members (e.g. format) and non-object values ride verbatim; an
// output_config left empty is dropped.
func adjustOutputConfigEffort(passthrough map[string]json.RawMessage, effort string) map[string]json.RawMessage {
	rawOC, ok := passthrough["output_config"]
	if !ok {
		return passthrough
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(rawOC, &obj); err != nil {
		return passthrough
	}
	rawEffort, has := obj["effort"]
	if !has {
		return passthrough
	}
	var recorded string
	parseErr := json.Unmarshal(rawEffort, &recorded)
	want := ""
	if effort != "" {
		want = anthropicOutputEffort(effort)
	}
	if parseErr == nil && recorded == want {
		return passthrough
	}
	out := make(map[string]json.RawMessage, len(passthrough))
	for k, v := range passthrough {
		out[k] = v
	}
	if want == "" {
		delete(obj, "effort")
	} else {
		enc, err := json.Marshal(want)
		if err != nil {
			return passthrough
		}
		obj["effort"] = enc
	}
	if len(obj) == 0 {
		delete(out, "output_config")
		return out
	}
	enc, err := json.Marshal(obj)
	if err != nil {
		return passthrough
	}
	out["output_config"] = enc
	return out
}

// DecodeResponse decodes an Anthropic Messages response body into the IR.
func (Codec) DecodeResponse(raw []byte) (ir.Response, error) {
	var w wireResponse
	if err := json.Unmarshal(raw, &w); err != nil {
		return ir.Response{}, fmt.Errorf("anthropic: decode response: %w", err)
	}
	resp := ir.Response{
		ID:           w.ID,
		Model:        w.Model,
		StopReason:   w.StopReason,
		StopSequence: w.StopSequence,
		Usage:        w.Usage.toIR(),
	}
	for _, b := range w.Content {
		if p, ok := partFromBlock(b); ok {
			resp.Content = append(resp.Content, p)
		}
	}
	return resp, nil
}

// EncodeResponse encodes an IR response into an Anthropic Messages body.
// The body IS the Message object the streaming message_start carries, so
// both surfaces share one struct (wireStartMessage — every member the
// schema requires, nulls explicit; see its comment).
func (Codec) EncodeResponse(resp ir.Response) ([]byte, error) {
	reason := stopReasonToWire(resp.StopReason)
	var seq *string
	if resp.StopSequence != "" {
		seq = &resp.StopSequence
	}
	msg := wireStartMessage{
		ID:           resp.ID,
		Type:         "message",
		Role:         "assistant",
		Model:        resp.Model,
		StopReason:   &reason,
		StopSequence: seq,
		// No container was created, no refusal detail and no cache
		// diagnostics: the required members carry explicit nulls.
		Container:   nil,
		StopDetails: nil,
		Diagnostics: nil,
		Usage:       usageToWire(usageWithServingDefaults(resp.Usage)),
	}
	calls := 0
	for _, p := range resp.Content {
		switch pt := p.(type) {
		case ir.TextPart:
			msg.Content = append(msg.Content, wireBlock{Type: "text", Text: pt.Text})
		case ir.ThinkingPart:
			// Signatures ride verbatim — never fabricated.
			msg.Content = append(msg.Content, wireBlock{
				Type:      "thinking",
				Thinking:  pt.Thinking,
				Signature: pt.Signature,
			})
		case ir.ToolCallPart:
			id := pt.ID
			if id == "" {
				// id-less call (native Ollama upstreams): the official
				// tool_use block requires an id — mint the nth of this
				// response (deterministic; the client replays it as
				// tool_use_id).
				id = fmt.Sprintf("toolu_%d", calls)
				calls++
			}
			msg.Content = append(msg.Content, wireBlock{
				Type:  "tool_use",
				ID:    id,
				Name:  pt.Name,
				Input: pt.Input,
			})
		case ir.ServerToolUsePart:
			msg.Content = append(msg.Content, wireBlock{
				Type:  "server_tool_use",
				ID:    pt.ID,
				Name:  pt.Name,
				Input: pt.Input,
			})
		case ir.ServerToolResultPart:
			msg.Content = append(msg.Content, serverToolResultToWire(pt))
		}
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("anthropic: encode response: %w", err)
	}
	return raw, nil
}

// stopReasonToWire maps an IR stop reason onto the Anthropic stop_reason
// vocabulary. OpenAI's content_filter has no Anthropic value; the documented
// closest is refusal ("when streaming classifiers intervene to handle
// potential policy violations" — anthropic-sdk-python StopReason, accessed
// 2026-12-28). Documented Anthropic values and unknown non-empty values ride
// verbatim; end_turn is the documented natural-stop fallback only for an
// empty reason.
func stopReasonToWire(s ir.StopReason) ir.StopReason {
	switch s {
	case ir.StopContentFilter:
		return ir.StopRefusal
	case "":
		return ir.StopEndTurn
	default:
		return s
	}
}

// NewStreamDecoder returns the Anthropic SSE stream decoder for r.
func NewStreamDecoder(r io.Reader) translate.StreamDecoder {
	return newStreamDecoder(r)
}

// ---- wire types (mirror the golden fixtures) ----

type wireCacheControl struct {
	Type string `json:"type"`
	TTL  string `json:"ttl,omitempty"`
}

type wireImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
	FileID    string `json:"file_id,omitempty"`
}

// wireContent is an Anthropic content value: a plain string, an array of
// typed blocks, or — for server-tool result blocks — a single block
// object (web_fetch's single web_fetch_result; both tools' error shapes).
type wireContent struct {
	Str    *string
	Blocks []wireBlock
	Obj    *wireBlock
}

func (c *wireContent) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		c.Str = &s
		return nil
	}
	if string(b) == "null" {
		return nil
	}
	if len(b) > 0 && b[0] == '{' {
		// Single-object content: server-tool result blocks (web_fetch's
		// web_fetch_result, both tools' *_tool_result_error shapes —
		// verified live 2026-09-12).
		var blk wireBlock
		if err := json.Unmarshal(b, &blk); err != nil {
			return err
		}
		c.Obj = &blk
		return nil
	}
	return json.Unmarshal(b, &c.Blocks)
}

func (c *wireContent) MarshalJSON() ([]byte, error) {
	if c.Str != nil {
		return json.Marshal(*c.Str)
	}
	if c.Obj != nil {
		return json.Marshal(*c.Obj)
	}
	if c.Blocks == nil {
		return []byte("[]"), nil
	}
	return json.Marshal(c.Blocks)
}

type wireBlock struct {
	// Raw is the block's exact wire bytes, captured on decode: a block the
	// IR does not model (the ToolSearch result's tool_reference blocks)
	// re-emits verbatim instead of losing its fields to a partial model.
	Raw          json.RawMessage   `json:"-"`
	Type         string            `json:"type"`
	Text         string            `json:"text,omitempty"`
	Thinking     string            `json:"thinking,omitempty"`
	Signature    string            `json:"signature,omitempty"`
	ID           string            `json:"id,omitempty"`
	Name         string            `json:"name,omitempty"`
	Input        json.RawMessage   `json:"input,omitempty"`
	ToolUseID    string            `json:"tool_use_id,omitempty"`
	Content      *wireContent      `json:"content,omitempty"`
	IsError      bool              `json:"is_error,omitempty"`
	CacheControl *wireCacheControl `json:"cache_control,omitempty"`
	Source       *wireImageSource  `json:"source,omitempty"`
	ErrorCode    string            `json:"error_code,omitempty"`
	URL          string            `json:"url,omitempty"`
	Title        string            `json:"title,omitempty"`
	// EncryptedContent is web_search_result's opaque provider payload.
	EncryptedContent string         `json:"encrypted_content,omitempty"`
	PageAge          string         `json:"page_age,omitempty"`
	RetrievedAt      string         `json:"retrieved_at,omitempty"`
	Citations        *wireCitations `json:"citations,omitempty"`
}

type wireMessage struct {
	Role    string       `json:"role"`
	Content *wireContent `json:"content"`
}

// wireTool is a client tool definition (function-shaped) or a server-tool
// definition (a dated type string plus its knobs). Server-tool defs carry no
// input_schema.
type wireTool struct {
	DeferLoading     bool              `json:"defer_loading,omitempty"` // deferred tool (ToolSearch)
	Type             string            `json:"type,omitempty"`          // server tools only
	Name             string            `json:"name"`
	Description      string            `json:"description,omitempty"`
	InputSchema      json.RawMessage   `json:"input_schema,omitempty"`
	MaxUses          int               `json:"max_uses,omitempty"`
	AllowedDomains   []string          `json:"allowed_domains,omitempty"`
	BlockedDomains   []string          `json:"blocked_domains,omitempty"`
	UserLocation     *wireUserLocation `json:"user_location,omitempty"`
	Citations        *wireCitations    `json:"citations,omitempty"`
	MaxContentTokens int               `json:"max_content_tokens,omitempty"`
}

// UnmarshalJSON captures the exact block bytes first; every decode below
// reads the typed fields of an alias, so unknown types keep their unknown
// members verbatim for the round trip.
func (b *wireBlock) UnmarshalJSON(data []byte) error {
	b.Raw = append(json.RawMessage(nil), data...)
	type alias wireBlock
	return json.Unmarshal(data, (*alias)(b))
}

// MarshalJSON re-emits an unknown block's captured bytes; a modeled block
// serializes from its fields.
func (b wireBlock) MarshalJSON() ([]byte, error) {
	if len(b.Raw) > 0 {
		return append(json.RawMessage(nil), b.Raw...), nil
	}
	type alias wireBlock
	return json.Marshal(alias(b))
}

type wireUserLocation struct {
	Type     string `json:"type"`
	City     string `json:"city,omitempty"`
	Region   string `json:"region,omitempty"`
	Country  string `json:"country,omitempty"`
	Timezone string `json:"timezone,omitempty"`
}

// wireCitations accepts the two documented shapes of the `citations` key:
// the text-citation ARRAY on an assistant text block (Claude Code replays it
// in later requests), and the source-config OBJECT {"enabled":true} on a
// document or server-tool definition. The IR does not model text citations,
// so a decoded text block forwards its text without them; array preserves
// the shape for a same-wire re-encode instead of failing the request.
type wireCitations struct {
	Enabled bool
	array   json.RawMessage
}

func (c *wireCitations) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		c.array = append(c.array[:0], trimmed...)
		return nil
	}
	var obj struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return err
	}
	c.Enabled = obj.Enabled
	return nil
}

func (c *wireCitations) MarshalJSON() ([]byte, error) {
	if c.array != nil {
		return c.array, nil
	}
	return json.Marshal(struct {
		Enabled bool `json:"enabled"`
	}{Enabled: c.Enabled})
}

type wireToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

type wireThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
	Display      string `json:"display,omitempty"`
}

type wireRequest struct {
	Model         string            `json:"model"`
	MaxTokens     int               `json:"max_tokens"`
	Temperature   *float64          `json:"temperature,omitempty"`
	TopP          *float64          `json:"top_p,omitempty"`
	TopK          *int              `json:"top_k,omitempty"`
	StopSequences []string          `json:"stop_sequences,omitempty"`
	Stream        bool              `json:"stream,omitempty"`
	Thinking      *wireThinking     `json:"thinking,omitempty"`
	System        *wireContent      `json:"system,omitempty"`
	Messages      []wireMessage     `json:"messages"`
	Tools         []wireTool        `json:"tools,omitempty"`
	ToolChoice    *wireToolChoice   `json:"tool_choice,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	ServiceTier   string            `json:"service_tier,omitempty"`

	// The recorded gateway controls (Claude Code 2.1.337's aliased-model
	// requests carry them).
	OutputConfig      *wireOutputConfig      `json:"output_config,omitempty"`
	ContextManagement *wireContextManagement `json:"context_management,omitempty"`
}

// wireOutputConfig carries the recorded effort knob.
type wireOutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

// wireContextManagement carries the recorded edit list; Keep stays raw so a
// token-count keep decodes without erroring and reads as unsupported.

type wireContextManagement struct {
	Edits []struct {
		Type string          `json:"type"`
		Keep json.RawMessage `json:"keep"`
	} `json:"edits"`
}

// anthropicRequestFields is the set of top-level members the codec
// translates. Everything else rides ir.Request.Passthrough.
var anthropicRequestFields = map[string]bool{
	"model": true, "max_tokens": true, "temperature": true, "top_p": true,
	"top_k": true, "stop_sequences": true, "stream": true, "thinking": true,
	"system": true, "messages": true, "tools": true, "tool_choice": true,
	"metadata": true, "service_tier": true,
}

type wireResponse struct {
	ID           string        `json:"id"`
	Type         string        `json:"type"`
	Role         string        `json:"role"`
	Model        string        `json:"model"`
	Content      []wireBlock   `json:"content"`
	StopReason   ir.StopReason `json:"stop_reason,omitempty"`
	StopSequence string        `json:"stop_sequence,omitempty"`
	Usage        wireUsage     `json:"usage"`
}

// wireUsage mirrors the Anthropic usage object (cache fields plus the
// server-tool counters): cache fields are explicit zeros on the wire,
// server-tool counters nest under server_tool_use. The SDK v1.84 schema
// also requires the cache_creation TTL breakdown, output_tokens_details,
// and the serving metadata strings on every usage object.
type wireUsage struct {
	InputTokens              int                  `json:"input_tokens"`
	OutputTokens             int                  `json:"output_tokens"`
	CacheCreationInputTokens int                  `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int                  `json:"cache_read_input_tokens"`
	CacheCreation            *wireCacheCreation   `json:"cache_creation"`
	OutputTokensDetails      *wireOutputTokensDet `json:"output_tokens_details"`
	ServerToolUse            *wireServerToolUse   `json:"server_tool_use"`
	ServiceTier              string               `json:"service_tier"`
	InferenceGeo             string               `json:"inference_geo"`
	Speed                    string               `json:"speed"`
	// Ephemeral* decode the flat counters the API returns beside the nested
	// golden fixtures); a decoder prefers the nested cache_creation object
	// when present. With omitempty they never re-emit on a modern encode.
	Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens,omitempty"`
	Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens,omitempty"`

	// cacheCreationSet records whether cache_creation_input_tokens was
	// present on the decoded wire object (including an explicit zero).
	cacheCreationSet bool
}

func (w *wireUsage) UnmarshalJSON(data []byte) error {
	type wireUsageAlias wireUsage
	var a wireUsageAlias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	_, set := keys["cache_creation_input_tokens"]
	*w = wireUsage(a)
	w.cacheCreationSet = set
	return nil
}

// wireCacheCreation is the cache_creation TTL breakdown
// (ephemeral_5m_input_tokens / ephemeral_1h_input_tokens, both required).
type wireCacheCreation struct {
	Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens"`
	Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
}

// wireOutputTokensDetails is the output_tokens_details breakdown
// (thinking_tokens, required).
type wireOutputTokensDet struct {
	ThinkingTokens int  `json:"thinking_tokens"`
	thinkingSet    bool // whether thinking_tokens was present (even zero)
}

func (d *wireOutputTokensDet) UnmarshalJSON(data []byte) error {
	var raw struct {
		ThinkingTokens *int `json:"thinking_tokens"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.ThinkingTokens != nil {
		d.ThinkingTokens = *raw.ThinkingTokens
		d.thinkingSet = true
	}
	return nil
}

type wireServerToolUse struct {
	WebSearchRequests int  `json:"web_search_requests"`
	WebFetchRequests  int  `json:"web_fetch_requests"`
	webSearchSet      bool // whether web_search_requests was present (even zero)
	webFetchSet       bool // whether web_fetch_requests was present (even zero)
}

func (w *wireServerToolUse) UnmarshalJSON(data []byte) error {
	var raw struct {
		WebSearchRequests *int `json:"web_search_requests"`
		WebFetchRequests  *int `json:"web_fetch_requests"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.WebSearchRequests != nil {
		w.WebSearchRequests = *raw.WebSearchRequests
		w.webSearchSet = true
	}
	if raw.WebFetchRequests != nil {
		w.WebFetchRequests = *raw.WebFetchRequests
		w.webFetchSet = true
	}
	return nil
}

func (w wireUsage) toIR() ir.Usage {
	u := ir.Usage{
		InputTokens:              w.InputTokens,
		OutputTokens:             w.OutputTokens,
		CacheCreationInputTokens: w.CacheCreationInputTokens,
		CacheReadInputTokens:     w.CacheReadInputTokens,
		ServiceTier:              w.ServiceTier,
		InferenceGeo:             w.InferenceGeo,
		Speed:                    w.Speed,
	}
	// Nested cache_creation (v1.84+); the flat counters fill the
	// same IR fields when the object is absent.
	if w.CacheCreation != nil {
		u.Ephemeral5mInputTokens = w.CacheCreation.Ephemeral5mInputTokens
		u.Ephemeral1hInputTokens = w.CacheCreation.Ephemeral1hInputTokens
	} else {
		u.Ephemeral5mInputTokens = w.Ephemeral5mInputTokens
		u.Ephemeral1hInputTokens = w.Ephemeral1hInputTokens
	}
	u.CacheCreationReported = w.cacheCreationSet
	if w.OutputTokensDetails != nil {
		u.ReasoningTokens = w.OutputTokensDetails.ThinkingTokens
		u.ReasoningTokensReported = w.OutputTokensDetails.thinkingSet
	}
	if w.ServerToolUse != nil {
		u.WebSearchRequests = w.ServerToolUse.WebSearchRequests
		u.WebFetchRequests = w.ServerToolUse.WebFetchRequests
		u.WebSearchRequestsReported = w.ServerToolUse.webSearchSet
		u.WebFetchRequestsReported = w.ServerToolUse.webFetchSet
	}
	return u
}

// usageToWire renders the schema-required usage object: the TTL breakdown,
// output_tokens_details and server_tool_use are present even at zero. The
// serving metadata strings ride the IR verbatim ("" when the upstream wire
// carried none — the streaming IR round trip stays identity); the
// non-streaming surface applies the reference's neutral serving values on
// top (usageWithServingDefaults, platform.claude.com/docs/en/api/messages/
// create accessed 2026-11-03).
func usageToWire(u ir.Usage) wireUsage {
	return wireUsage{
		InputTokens:              u.InputTokens,
		OutputTokens:             u.OutputTokens,
		CacheCreationInputTokens: u.CacheCreationInputTokens,
		CacheReadInputTokens:     u.CacheReadInputTokens,
		CacheCreation: &wireCacheCreation{
			Ephemeral5mInputTokens: u.Ephemeral5mInputTokens,
			Ephemeral1hInputTokens: u.Ephemeral1hInputTokens,
		},
		OutputTokensDetails: &wireOutputTokensDet{ThinkingTokens: u.ReasoningTokens},
		ServerToolUse: &wireServerToolUse{
			WebSearchRequests: u.WebSearchRequests,
			WebFetchRequests:  u.WebFetchRequests,
		},
		ServiceTier:  u.ServiceTier,
		InferenceGeo: u.InferenceGeo,
		Speed:        u.Speed,
	}
}

// usageWithServingDefaults fills unset serving metadata with the reference's
// neutral values for the non-streaming Message surface (whose schema
// requires the keys with plain strings): standard tier, standard speed,
// global region — the documented defaults, never a fabricated count.
func usageWithServingDefaults(u ir.Usage) ir.Usage {
	if u.ServiceTier == "" {
		u.ServiceTier = "standard"
	}
	if u.Speed == "" {
		u.Speed = "standard"
	}
	if u.InferenceGeo == "" {
		u.InferenceGeo = "global"
	}
	return u
}

// ---- conversions ----

// toolFromWire converts a wire tool definition. Server-tool defs keep their
// dated type string verbatim — the wire type is an open list, so an
// unrecognized value has to survive a re-encode — and surface their knobs via
// ServerTool; client tools stay function-shaped.
func toolFromWire(w wireTool) ir.Tool {
	t := ir.Tool{
		Name:         w.Name,
		Description:  w.Description,
		InputSchema:  w.InputSchema,
		Type:         w.Type,
		DeferLoading: w.DeferLoading,
	}
	if w.Type != "" {
		st := &ir.ServerToolConfig{
			MaxUses:          w.MaxUses,
			AllowedDomains:   w.AllowedDomains,
			BlockedDomains:   w.BlockedDomains,
			CitationsEnabled: w.Citations != nil && w.Citations.Enabled,
			MaxContentTokens: w.MaxContentTokens,
		}
		if w.UserLocation != nil {
			st.UserLocation = &ir.UserLocation{
				Type:     w.UserLocation.Type,
				City:     w.UserLocation.City,
				Region:   w.UserLocation.Region,
				Country:  w.UserLocation.Country,
				Timezone: w.UserLocation.Timezone,
			}
		}
		t.ServerTool = st
	}
	return t
}

// toolToWire re-encodes a tool definition. Server-tool knobs ride back out
// only when the IR carries a ServerTool config (a bare Type string on a
// degraded cross-protocol tool def emits just type+name).
func toolToWire(t ir.Tool) wireTool {
	w := wireTool{
		DeferLoading: t.DeferLoading,
		Type:         t.Type,
		Name:         t.Name,
		Description:  t.Description,
		InputSchema:  t.InputSchema,
	}
	if st := t.ServerTool; st != nil {
		w.MaxUses = st.MaxUses
		w.AllowedDomains = st.AllowedDomains
		w.BlockedDomains = st.BlockedDomains
		w.MaxContentTokens = st.MaxContentTokens
		if st.CitationsEnabled {
			w.Citations = &wireCitations{Enabled: true}
		}
		if st.UserLocation != nil {
			w.UserLocation = &wireUserLocation{
				Type:     st.UserLocation.Type,
				City:     st.UserLocation.City,
				Region:   st.UserLocation.Region,
				Country:  st.UserLocation.Country,
				Timezone: st.UserLocation.Timezone,
			}
		}
	}
	return w
}

func cacheControlFromWire(w *wireCacheControl) *ir.CacheControl {
	if w == nil {
		return nil
	}
	return &ir.CacheControl{Type: w.Type, TTL: w.TTL}
}

func cacheControlToWire(c *ir.CacheControl) *wireCacheControl {
	if c == nil {
		return nil
	}
	return &wireCacheControl{Type: c.Type, TTL: c.TTL}
}

func toolChoiceFromWire(w *wireToolChoice) *ir.ToolChoice {
	tc := &ir.ToolChoice{Type: ir.ToolChoiceType(w.Type)}
	switch tc.Type {
	case ir.ToolChoiceAuto, ir.ToolChoiceAny, ir.ToolChoiceNone:
	case ir.ToolChoiceTool:
		tc.Name = w.Name
	default:
		// Unknown choice types ride through as raw types; routing
		// validates against the model table.
	}
	return tc
}

func toolChoiceToWire(tc *ir.ToolChoice) *wireToolChoice {
	return &wireToolChoice{Type: string(tc.Type), Name: tc.Name}
}

// partFromBlock converts a wire content block into an IR part. Unknown block
// types report ok=false: the IR has no representation for them, so they drop
// with a documented degradation. Making them survive a round trip is the
// passthrough layer's job, and that lands with the routing layer.
func partFromBlock(b wireBlock) (ir.Part, bool) {
	switch b.Type {
	case "text":
		return ir.TextPart{Text: b.Text, CacheControl: cacheControlFromWire(b.CacheControl)}, true
	case "thinking":
		return ir.ThinkingPart{Thinking: b.Thinking, Signature: b.Signature}, true
	case "image":
		if b.Source == nil {
			return nil, false
		}
		return ir.ImagePart{
			Source:    b.Source.Type, // "base64" | "url" | "file"
			MediaType: b.Source.MediaType,
			Data:      b.Source.Data,
			URL:       b.Source.URL,
			FileID:    b.Source.FileID,
		}, true
	case "tool_use":
		return ir.ToolCallPart{ID: b.ID, Name: b.Name, Input: b.Input}, true
	case "server_tool_use":
		return ir.ServerToolUsePart{ID: b.ID, Name: b.Name, Input: b.Input}, true
	case "web_search_tool_result", "web_fetch_tool_result":
		res := ir.ServerToolResultPart{ToolUseID: b.ToolUseID}
		if b.Type == "web_search_tool_result" {
			res.ToolName = "web_search"
		} else {
			res.ToolName = "web_fetch"
		}
		if b.Content == nil {
			return res, true
		}
		switch {
		case b.Content.Obj != nil && strings.HasSuffix(b.Content.Obj.Type, "_tool_result_error"):
			// Error shape: single error object with error_code.
			res.IsError = true
			res.ErrorCode = b.Content.Obj.ErrorCode
		case b.Content.Obj != nil:
			// web_fetch success: single web_fetch_result object with a
			// nested document content block (source text|base64). Title
			// and citations live on the nested document, not the outer
			// result object (verified live 2026-09-12).
			obj := b.Content.Obj
			fc := &ir.WebFetchContent{
				URL:         obj.URL,
				RetrievedAt: obj.RetrievedAt,
			}
			if obj.Content != nil && obj.Content.Obj != nil {
				doc := obj.Content.Obj
				fc.Title = doc.Title
				fc.CitationsEnabled = doc.Citations != nil && doc.Citations.Enabled
				if doc.Source != nil {
					fc.Source = doc.Source.Type
					fc.MediaType = doc.Source.MediaType
					fc.Data = doc.Source.Data
				}
			}
			res.Fetch = fc
		default:
			// web_search success: array of web_search_result blocks.
			for _, cb := range b.Content.Blocks {
				if cb.Type != "web_search_result" {
					continue
				}
				res.Search = append(res.Search, ir.WebSearchResultItem{
					URL:              cb.URL,
					Title:            cb.Title,
					EncryptedContent: cb.EncryptedContent,
					PageAge:          cb.PageAge,
				})
			}
		}
		return res, true
	case "tool_result":
		tr := ir.ToolResultPart{
			ToolUseID:    b.ToolUseID,
			IsError:      b.IsError,
			CacheControl: cacheControlFromWire(b.CacheControl),
		}
		if b.Content != nil {
			if b.Content.Str != nil && *b.Content.Str != "" {
				tr.Content = append(tr.Content, ir.TextPart{Text: *b.Content.Str})
			} else {
				for _, cb := range b.Content.Blocks {
					if p, ok := partFromBlock(cb); ok {
						tr.Content = append(tr.Content, p)
					}
				}
			}
		}
		return tr, true
	default:
		// An unrecognized block rides the IR verbatim (its captured wire
		// bytes): a same-protocol round trip preserves it — the ToolSearch
		// result's tool_reference blocks are the recorded shape. A crossing
		// codec drops it with the result's text.
		return ir.UnknownBlockPart{Type: b.Type, Raw: b.Raw}, true
	}
}

// serverToolResultToWire encodes a ServerToolResultPart back into its wire
// shape, reproducing the asymmetry: web_search content is an ARRAY of
// web_search_result blocks, web_fetch content a SINGLE result object, and
// errors a single *_tool_result_error object (verified live 2026-09-12).
func serverToolResultToWire(p ir.ServerToolResultPart) wireBlock {
	blkType := "web_search_tool_result"
	if p.ToolName == "web_fetch" {
		blkType = "web_fetch_tool_result"
	}
	b := wireBlock{Type: blkType, ToolUseID: p.ToolUseID}
	switch {
	case p.IsError:
		errType := "web_search_tool_result_error"
		if p.ToolName == "web_fetch" {
			errType = "web_fetch_tool_result_error"
		}
		b.Content = &wireContent{Obj: &wireBlock{Type: errType, ErrorCode: p.ErrorCode}}
	case p.ToolName == "web_fetch":
		if p.Fetch == nil {
			// A web_fetch result part carrying no payload is not a fetch
			// result. The reference defines no empty success shape for the
			// family, so the documented `unavailable` error is the only
			// faithful encoding — falling through to the search branch would
			// answer a `web_fetch` server_tool_use with a web_search-shaped
			// content array.
			b.Content = &wireContent{Obj: &wireBlock{
				Type:      "web_fetch_tool_result_error",
				ErrorCode: "unavailable",
			}}
			return b
		}
		res := &wireBlock{
			Type:        "web_fetch_result",
			URL:         p.Fetch.URL,
			RetrievedAt: p.Fetch.RetrievedAt,
		}
		doc := &wireBlock{
			Type:   "document",
			Title:  p.Fetch.Title,
			Source: &wireImageSource{Type: p.Fetch.Source, MediaType: p.Fetch.MediaType, Data: p.Fetch.Data},
		}
		if p.Fetch.CitationsEnabled {
			doc.Citations = &wireCitations{Enabled: true}
		}
		res.Content = &wireContent{Obj: doc}
		b.Content = &wireContent{Obj: res}
	default:
		content := &wireContent{Blocks: []wireBlock{}}
		for _, item := range p.Search {
			content.Blocks = append(content.Blocks, wireBlock{
				Type:             "web_search_result",
				URL:              item.URL,
				Title:            item.Title,
				EncryptedContent: item.EncryptedContent,
				PageAge:          item.PageAge,
			})
		}
		b.Content = content
	}
	return b
}

func blockFromPart(p ir.Part) wireBlock {
	switch pt := p.(type) {
	case ir.UnknownBlockPart:
		// Verbatim: the captured wire bytes ride back out exactly as the
		// client sent them.
		return wireBlock{Raw: append(json.RawMessage(nil), pt.Raw...)}
	case ir.TextPart:
		return wireBlock{Type: "text", Text: pt.Text, CacheControl: cacheControlToWire(pt.CacheControl)}
	case ir.ThinkingPart:
		return wireBlock{Type: "thinking", Thinking: pt.Thinking, Signature: pt.Signature}
	case ir.ImagePart:
		return wireBlock{Type: "image", Source: &wireImageSource{
			Type:      pt.Source,
			MediaType: pt.MediaType,
			Data:      pt.Data,
			URL:       pt.URL,
			FileID:    pt.FileID,
		}}
	case ir.ToolCallPart:
		return wireBlock{Type: "tool_use", ID: pt.ID, Name: pt.Name, Input: pt.Input}
	case ir.ServerToolUsePart:
		return wireBlock{Type: "server_tool_use", ID: pt.ID, Name: pt.Name, Input: pt.Input}
	case ir.ServerToolResultPart:
		return serverToolResultToWire(pt)
	case ir.ToolResultPart:
		content := &wireContent{}
		if len(pt.Content) == 1 {
			if tp, ok := pt.Content[0].(ir.TextPart); ok && tp.CacheControl == nil {
				content.Str = &tp.Text
				return wireBlock{
					Type:         "tool_result",
					ToolUseID:    pt.ToolUseID,
					Content:      content,
					IsError:      pt.IsError,
					CacheControl: cacheControlToWire(pt.CacheControl),
				}
			}
		}
		for _, cp := range pt.Content {
			content.Blocks = append(content.Blocks, blockFromPart(cp))
		}
		return wireBlock{
			Type:         "tool_result",
			ToolUseID:    pt.ToolUseID,
			Content:      content,
			IsError:      pt.IsError,
			CacheControl: cacheControlToWire(pt.CacheControl),
		}
	default:
		return wireBlock{Type: "text"}
	}
}
