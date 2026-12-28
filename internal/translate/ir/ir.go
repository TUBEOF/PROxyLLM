// Package ir defines the canonical internal representation (IR) that all
// protocol codecs translate to and from. Hub-and-spoke: every protocol
// contributes a codec pair instead of N·(N−1) pairwise converters, so adding
// a provider adds one codec pair, never changes the others.
//
// Design rules (binding):
//   - Lossless-ish with explicit degradation: wire fields with no IR
//     equivalent ride in per-level extras maps and are re-emitted on
//     same-protocol round trips; crossing protocols drops them with a
//     debug log naming the exact field path. Documented per field in
//     docs/reference/translation-matrix.md (written with the codecs).
//   - Thinking blocks carry opaque signatures verbatim; codecs never
//     fabricate signature material.
//   - Cache markers are structural IR state, not passthrough.
package ir

import (
	"encoding/json"
	"strings"
)

// Role is a message role, normalized across protocols.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool" // OpenAI tool result messages
)

// StopReason normalizes the terminal reason across protocols (Anthropic:
// end_turn/tool_use/max_tokens/stop_sequence/pause_turn/refusal/
// model_context_window_exceeded; OpenAI: stop/length/tool_calls/
// content_filter; Ollama done_reason).
type StopReason string

const (
	StopEndTurn       StopReason = "end_turn" // natural completion ("stop")
	StopToolUse       StopReason = "tool_use" // model requests tool calls
	StopMaxTokens     StopReason = "max_tokens"
	StopStopSequence  StopReason = "stop_sequence"
	StopContentFilter StopReason = "content_filter"
	StopRefusal       StopReason = "refusal"
	StopPauseTurn     StopReason = "pause_turn"
	StopContextWindow StopReason = "model_context_window_exceeded"
)

// CacheControl is the Anthropic prompt-caching marker — structural IR state
// so Anthropic→Anthropic requests forward it verbatim and other directions
// drop it with a logged degradation.
type CacheControl struct {
	Type string // "ephemeral"
	TTL  string // "5m" | "1h"; "" = protocol default
}

// Part is a typed content part. Variants are closed: text, image, tool call,
// tool result, thinking.
type Part interface{ part() }

// TextPart is textual content (or a system prompt block).
type TextPart struct {
	Text         string
	CacheControl *CacheControl

	// Annotations are the citations the proxy resolved in Text against the
	// web sources it answered for the same request (its emulated web_search /
	// web_fetch calls). Only the OpenAI Responses wire has a citation channel
	// for them; the other protocols drop the field without touching their
	// wire.
	Annotations []Annotation
}

// ImagePart unifies Anthropic image blocks (base64 or URL source) and
// OpenAI image_url parts (URL or data: URI). The two wire forms are
// semantically interchangeable; codecs normalize on decode and reconstruct
// the protocol-appropriate form on encode.
type ImagePart struct {
	// Source is "base64", "url" or "file". Data: URIs from OpenAI decode to
	// base64 parts with MediaType set.
	Source    string
	MediaType string // image/png, image/jpeg, image/gif, image/webp
	Data      string // base64 payload when Source == "base64"
	URL       string // http(s) URL when Source == "url"
	// FileID is the Files-API upload reference when Source == "file". It is
	// opaque and account-scoped: the id rides for same-protocol round trips
	// (an origin account resolves it); a crossing protocol drops the image,
	// because no other wire can name the file.
	FileID string
	// Detail is the OpenAI fidelity hint (low/high/original/auto);
	// "" = protocol default.
	Detail string
}

// ToolCallPart is a model-initiated tool invocation. Input is a JSON object;
// during stream assembly it may be a partial JSON fragment.
type ToolCallPart struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolResultPart is the client-side answer to a ToolCallPart. Content holds
// text/image parts of the tool output.
type ToolResultPart struct {
	ToolUseID    string
	Content      []Part
	IsError      bool
	CacheControl *CacheControl
}

// ThinkingPart is extended-thinking content with its opaque signature
// (the Anthropic block form) or OpenAI reasoning items with
// encrypted_content.
// Signatures ride verbatim — never fabricated, never recomputed.
type ThinkingPart struct {
	Thinking  string
	Signature string
}

func (TextPart) part()             {}
func (ImagePart) part()            {}
func (ToolCallPart) part()         {}
func (ToolResultPart) part()       {}
func (ThinkingPart) part()         {}
func (ServerToolUsePart) part()    {}
func (ServerToolResultPart) part() {}

// UnknownBlockPart carries a wire content block the IR does not model —
// the ToolSearch result's tool_reference blocks are the recorded example —
// so a same-protocol round trip preserves it verbatim. A crossing codec
// drops it with the result's text (no other wire names the block).
type UnknownBlockPart struct {
	Type string
	Raw  json.RawMessage
}

func (UnknownBlockPart) part() {}

// ServerToolUsePart is an Anthropic server-tool invocation: unlike
// ToolCallPart it executes on provider infrastructure (or, when emulated, on
// the proxy's web-tool backend) and needs no client tool_result.
// Input is the raw tool input object; Name is the stable family name
// ("web_search" / "web_fetch").
type ServerToolUsePart struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// WebSearchResultItem is one entry of a web_search_tool_result content
// array (verified live 2026-09-12: content is an ARRAY of these blocks,
// unlike web_fetch's single object).
type WebSearchResultItem struct {
	URL              string
	Title            string
	EncryptedContent string // provider-encrypted page content, opaque to the proxy
	PageAge          string // "" when unknown
	// Snippet is the backend's plain-text excerpt of the page. The client
	// wire has no field for it (the Anthropic web_search_result block carries
	// url/title/page_age/encrypted_content only), but the emulation loop hands
	// it to the MODEL on the re-dispatch round — without it a search-only
	// client (Codex has no web_fetch) gets titles and cannot answer anything
	// that needs page content.
	Snippet string
}

// WebFetchContent is the normalized page payload of a web_fetch_tool_result
// (single web_fetch_result object). Source mirrors the Anthropic document
// block: text sources carry MediaType "text/plain" with the text in Data;
// PDF sources arrive as base64 Data with MediaType "application/pdf".
type WebFetchContent struct {
	URL              string
	Title            string
	Source           string // "text" | "base64"
	MediaType        string // "text/plain" | "application/pdf"
	Data             string // text payload (Source "text") or base64 payload ("base64")
	CitationsEnabled bool
	RetrievedAt      string // RFC 3339; "" when unknown
}

// ServerToolResultPart is the result of a server-tool invocation, paired
// with a ServerToolUsePart by ToolUseID. IsError distinguishes the wire's
// web_search_tool_result_error / web_fetch_tool_result_error shapes;
// ErrorCode carries the provider error code (invalid_tool_input,
// unavailable, max_uses_exceeded, too_many_requests, query_too_long,
// url_too_long, url_not_allowed, url_not_in_prior_context,
// url_not_accessible, unsupported_content_type).
type ServerToolResultPart struct {
	ToolUseID string
	ToolName  string // "web_search" | "web_fetch"
	IsError   bool
	ErrorCode string // set when IsError

	// Web_search carries an array of results; web_fetch a single page
	// object — the wire asymmetry is normalized here.
	Search []WebSearchResultItem
	Fetch  *WebFetchContent
}

// Message is one conversation turn. Tool results from Anthropic user
// messages decode into ToolResultPart parts; OpenAI role:"tool" messages
// decode into single-part messages whose part is a ToolResultPart.
type Message struct {
	Role  Role
	Parts []Part
}

// UserLocation is the web_search approximate-geolocation hint: type
// "approximate" plus city/region/country/timezone.
type UserLocation struct {
	Type     string // "approximate"
	City     string
	Region   string
	Country  string
	Timezone string
}

// ContextEdit is one recorded context_management edit. The clearing edit
// with keep=all equals what the proxy already does (past turns' thinking is
// never re-carried): the accepted no-op. Every other keep is served with a
// trace event naming that the edit did not happen.
type ContextEdit struct {
	Type string
	// Keep is the recorded keep value ("all", a token count, …); "" when
	// the wire shape was not a plain string.
	Keep string
}

// ServerToolConfig carries the server-tool definition knobs the web-tool
// emulation layer enforces (max_uses, domain filters, user_location,
// citations, max_content_tokens). All optional; zero values = provider
// defaults.
type ServerToolConfig struct {
	MaxUses          int
	AllowedDomains   []string
	BlockedDomains   []string
	UserLocation     *UserLocation
	CitationsEnabled bool
	MaxContentTokens int
}

// Tool is a tool definition. Client tools are function-shaped; server
// tools carry a dated type string in the family web_search_20250305 /
// web_fetch_20250910 — the family name, not the date suffix, is the stable
// identity.
type Tool struct {
	Name        string
	Description string
	InputSchema json.RawMessage

	// Type is the server-tool type string ("" for regular client tools).
	// It rides verbatim for Anthropic→Anthropic round trips: the wire type
	// is an open list, so an unrecognized value has to survive re-encode.
	// The compat policy maps a known family to a capability or an emulated
	// client tool.
	Type string

	// ServerTool carries the server-tool definition knobs when Type is a
	// server-tool family; nil for client tools.
	ServerTool *ServerToolConfig

	// DeferLoading carries a tool definition's defer_loading flag (the
	// ToolSearch deferred-tools shape): an Anthropic→Anthropic round trip
	// re-emits it verbatim; a crossing protocol drops it with the tool.
	DeferLoading bool

	// Emulated marks a tool definition the emulation layer injected
	// (or converted from a native server-tool def under the
	// emulate-firecrawl compat policy). The executor's tool-call
	// round-trip loop recognizes model tool calls against it and answers
	// them via the configured web-tool accounts instead of surfacing them to the
	// client. False on everything decoded from a wire request — an
	// emulator-injected tool never rides back out to a client.
	Emulated bool
}

// serverToolFamilyPrefixes maps wire type-string prefixes to the stable
// server-tool family name: dated suffixes rotate, families don't.
var serverToolFamilyPrefixes = []string{"web_search_", "web_fetch_"}

// ServerToolName returns the stable server-tool family name for a
// server-tool type string ("web_search" / "web_fetch"), or "" when the
// tool is a regular client tool or an unrecognized server tool.
func (t Tool) ServerToolName() string {
	// The OpenAI Responses wire uses the undated family names
	// ("web_search", "web_fetch") while Anthropic uses dated type strings.
	switch t.Type {
	case "web_search":
		return "web_search"
	case "web_fetch":
		return "web_fetch"
	}
	for _, prefix := range serverToolFamilyPrefixes {
		if strings.HasPrefix(t.Type, prefix) {
			return strings.TrimSuffix(prefix, "_")
		}
	}
	return ""
}

// ToolChoiceType enumerates tool-selection policies.
type ToolChoiceType string

const (
	ToolChoiceAuto ToolChoiceType = "auto"
	ToolChoiceAny  ToolChoiceType = "any"
	ToolChoiceTool ToolChoiceType = "tool"
	ToolChoiceNone ToolChoiceType = "none"
)

// ToolChoice selects tool behavior for a request.
type ToolChoice struct {
	Type ToolChoiceType
	Name string // required when Type == ToolChoiceTool
}

// ThinkingConfig is the extended-thinking request parameter:
// budget_tokens >= 1024 when Enabled, or adaptive mode.
type ThinkingConfig struct {
	Enabled      bool
	BudgetTokens int
	Adaptive     bool

	// Display is the client's recorded display request ("omitted" — the
	// answer's thinking blocks must carry empty text, the trace text stays
	// with the proxy; "summarized" — the client wants the trace text; ""
	// — the protocol default, text as the target produced it).
	Display string
}

// MinThinkingBudgetTokens is the minimum enabled thinking budget Anthropic
// documents: budget_tokens must be >= 1024 and less than max_tokens, and
// thinking tokens count toward max_tokens
// (platform.claude.com/docs/en/build-with-claude/extended-thinking, accessed
// 2026-12-28; anthropic-sdk-python ThinkingConfigEnabledParam).
const MinThinkingBudgetTokens = 1024

// VisibleOutputReserveTokens is the visible answer the proxy keeps when it
// derives or clamps a reasoning budget against a request's max_tokens:
// reasoning tokens count toward the output limit on every supported target
// (Anthropic thinking tokens count toward max_tokens; OpenAI
// max_output_tokens and max_completion_tokens include reasoning tokens —
// developers.openai.com/api/reference/resources/responses, accessed
// 2026-12-28).
const VisibleOutputReserveTokens = 1024

// EffortFromBudget maps a thinking budget_tokens to a reasoning-effort level.
// Tiers follow the shared codec heuristic (high >= 8192, medium >= 4096,
// low > 0); a zero budget has no effort mapping ("" — callers keep their
// protocol default).
func EffortFromBudget(budget int) string {
	switch {
	case budget >= 8192:
		return "high"
	case budget >= 4096:
		return "medium"
	case budget > 0:
		return "low"
	default:
		return ""
	}
}

// BudgetFromEffort maps a reasoning-effort level onto the documented thinking
// budget tiering — the inverse of EffortFromBudget for the tiers the proxy
// derives, extended to the minimal and max spellings. xhigh (OpenAI's tier
// above high, also documented by Anthropic's output_config.effort) is treated
// as the top tier rather than exempted from budget fitting.
func BudgetFromEffort(effort string) int {
	switch effort {
	case "minimal":
		return 1024
	case "low":
		return 2048
	case "medium":
		return 4096
	case "high":
		return 8192
	case "xhigh", "max":
		return 16384
	default:
		return 0
	}
}

// Request is the canonical request IR.
type Request struct {
	Model         string
	MaxTokens     int // 0 = provider default
	StopSequences []string
	Temperature   *float64
	TopP          *float64

	// System holds block-form system prompt parts (Anthropic system arrays
	// forward exactly; a plain string decodes to one TextPart).
	// OpenAI instructions decode into System[0].
	System []TextPart

	Messages   []Message
	Tools      []Tool
	ToolChoice *ToolChoice
	Thinking   *ThinkingConfig
	Stream     bool

	// ReasoningEffort is the explicit reasoning-effort hint (the compat
	// policy maps a thinking budget here; "" = unset). Provider codecs
	// prefer it over deriving effort from Thinking.BudgetTokens themselves —
	// the policy layer owns the decision so it is observable in route_trace,
	// never silent.
	ReasoningEffort string

	// ThinkingRequested records the compat layer's verdict on the CLIENT's
	// request: whether it enabled extended thinking (enabled or
	// adaptive) BEFORE the policy rewrote the parameter — a stripped or
	// mapped parameter must not erase the client's intent. No codec emits it
	// on the wire; the RESPONSE path reads it to decide whether the target's
	// own reasoning may surface as a thinking block (routing
	// applyResponseThinking). The reference returns thinking blocks only for
	// requests that enabled thinking, and a client that asked for none reads
	// the first content block as text — Claude Code's web_fetch helper
	// answers "No response from model" when it is a thinking block instead.
	ThinkingRequested bool

	// MarkerThinkingDisplayOmitted says the client's thinking parameter
	// asked display="omitted": the answer's thinking blocks must carry
	// empty text even when the thinking policies nil the parameter itself.
	MarkerThinkingDisplayOmitted bool `json:"-"`

	// MarkerEffortFromOutputConfig says the recorded output_config field
	// (not the chat wire's reasoning_effort) carried the request's effort:
	// the compatibility policies must not strip the gateway's own knob
	// together with the client's thinking parameter.
	MarkerEffortFromOutputConfig bool `json:"-"`

	// ContextManagement holds the recorded context_management edits. No
	// codec re-encodes the field: the same-protocol raw passthrough carries
	// the wire field verbatim, so this typed view exists for the policy's
	// disposition only.
	ContextManagement []ContextEdit `json:"-"`

	// ClientToolAliases maps claimed client tool names (e.g. WebFetch) to the
	// emulated web-tool family the compat layer renamed their definition to
	// (e.g. web_fetch). The emulation loop consults it so a model call still
	// using the ORIGINAL client name is claimed by the proxy, not surfaced to
	// the client as a tool_use it never declared. Set only by the compat
	// policy; no codec decodes or emits it.
	ClientToolAliases map[string]string `json:"-"`

	// Cross-protocol request controls. These are explicit (not Passthrough)
	// because at least two wire families understand them; each encoder maps
	// what its protocol supports and leaves the rest to the trace.
	Metadata           map[string]string `json:"-"`
	Store              *bool             `json:"-"`
	PreviousResponseID string            `json:"-"`
	ServiceTier        string            `json:"-"`
	Include            []string          `json:"-"`
	ResponseFormat     json.RawMessage   `json:"-"` // chat response_format / responses text.format
	TextVerbosity      string            `json:"-"`
	ReasoningSummary   json.RawMessage   `json:"-"`
	ParallelToolCalls  *bool             `json:"-"`
	ClientMetadata     map[string]string `json:"-"`
	PromptCacheKey     string            `json:"-"`
	StreamOptions      json.RawMessage   `json:"-"`
	KeepAlive          json.RawMessage   `json:"-"`
	TopK               *int              `json:"-"`
	Seed               *int              `json:"-"`
	N                  *int              `json:"-"`
	User               string            `json:"-"`

	// OllamaOptions carries the raw /api/chat options object. Known keys are
	// decoded into the typed fields above; unknown keys are merged back on a
	// same-protocol re-encode so Ollama-specific knobs (num_ctx,
	// repeat_penalty, mirostat, ...) survive.
	OllamaOptions map[string]json.RawMessage `json:"-"`

	// SourceProtocol names the codec family that decoded this request
	// ("openai", "openai-responses", "anthropic", "ollama"). A same-protocol
	// encoder re-emits Passthrough; a crossing encoder drops it.
	SourceProtocol string

	// Passthrough carries wire fields with no IR equivalent, keyed by
	// top-level field name (nested unknowns live in the codec wire
	// structs' extras). Same-protocol encoders re-emit them; crossing
	// protocols drops them with a debug log naming the field path.
	Passthrough map[string]json.RawMessage
}

// Response is the canonical non-streaming response IR.
type Response struct {
	ID           string
	Model        string
	StopReason   StopReason
	StopSequence string
	Content      []Part
	Usage        Usage

	Passthrough map[string]json.RawMessage
}

// Usage is the normalized token accounting across protocols. Cache fields
// map the Anthropic cache_creation_input_tokens / cache_read_input_tokens
// counters and Ollama prompt_eval_cached_count; absent elsewhere →
// explicit zeros.
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	ReasoningTokens          int `json:"reasoning_tokens,omitempty"`

	// Server-tool request counters (server_tool_use.web_search_requests
	// / web_fetch_requests in the Anthropic usage object). Explicit zeros
	// like the cache fields; emulated
	// invocations count against these too so clients see honest accounting.
	WebSearchRequests int `json:"web_search_requests,omitempty"`
	WebFetchRequests  int `json:"web_fetch_requests,omitempty"`

	// The Anthropic cache_creation TTL split (schema v1.84 shapes:
	// cache_creation.ephemeral_5m_input_tokens / _1h). Older upstream wire
	// shapes report the same counters flat (ephemeral_5m_input_tokens); a
	// decoder fills both from whichever key it sees. json:"-": these ride
	// codec-to-surface emission and must not leak into route_trace's
	// marshaled usage (additive-codec-only change).
	Ephemeral5mInputTokens int `json:"-"`
	Ephemeral1hInputTokens int `json:"-"`

	// Serving metadata echoed verbatim from an Anthropic upstream usage
	// object (service_tier / inference_geo / speed; JSON "-" for the same
	// route_trace reason). Unset when the upstream wire carries none —
	// the Anthropic emission then renders the reference's neutral values
	// (standard/standard/global), never a fabricated count or tier.
	ServiceTier  string `json:"-"`
	InferenceGeo string `json:"-"`
	Speed        string `json:"-"`

	// Estimated marks heuristic counts (count_tokens fallback).
	Estimated bool `json:"-"`

	// Reported presence for the optional counters: true when the upstream
	// wire explicitly carried the counter (including an explicit zero),
	// false when the wire omitted it. json:"-" keeps them out of serialized
	// usage while request tracking stores an explicit zero as 0 and an
	// omitted counter as NULL.
	CacheCreationReported     bool `json:"-"`
	ReasoningTokensReported   bool `json:"-"`
	WebSearchRequestsReported bool `json:"-"`
	WebFetchRequestsReported  bool `json:"-"`
}

// UpstreamError is a normalized upstream/API error.
type UpstreamError struct {
	HTTPStatus int    `json:"-"` // 0 when the error came from a stream event
	Type       string `json:"type,omitempty"`
	Code       string `json:"code,omitempty"`
	Message    string `json:"message,omitempty"`
}
