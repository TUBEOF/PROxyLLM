package routing

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// Compat is the per-model compatibility policy (storage: models.compat JSON;
// a stored blob overrides the derived policy per field). It governs how
// requests for a target model are adapted before dispatch — every application
// is recorded in the Trace, never silent.
type Compat struct {
	// ThinkingHandling governs the thinking parameter and thinking blocks
	// in history: strip / map-to-reasoning-effort / block ("" = strip,
	// the default for non-Claude targets).
	ThinkingHandling string

	// ServerToolEmulation governs the web-tool emulation layer:
	// native / emulate-firecrawl / off ("" = native).
	ServerToolEmulation string

	// MaxTokensClamp caps MaxTokens for targets with lower output limits.
	// It is operator-set only — the proxy never guesses a target's limit.
	// 0 = off.
	MaxTokensClamp int

	// ContextWindow is the model context window (tokens) for capability
	// filtering and the count_tokens heuristic. 0 = unknown.
	ContextWindow int

	// CacheControl governs cache_control markers: forward / drop (""
	// = forward). Forward applies on Anthropic→Anthropic only; drop
	// removes the markers and logs the degradation.
	CacheControl string

	// ClientWebTools maps a CLIENT tool name to the emulated family the proxy
	// serves in its place (e.g. Claude Code's WebFetch → web_fetch). Set by the
	// surface — never stored on a model row — because it is the answer to "can
	// this wire express the family's result blocks": the Anthropic surface can
	// (server_tool_use / web_fetch_tool_result), which is where clients whose
	// web tools run in the CLIENT send them. A CLI that fetches for itself
	// never asks the proxy, so without this the proxy sees no web-tool request
	// at all — no web-tool account walk and no log row. Nil (the default) keeps
	// client tools untouched, which is what the OpenAI-shaped surfaces need:
	// they cannot encode server-tool blocks.
	ClientWebTools map[string]string

	// WebToolFamilies names the web-tool families an enabled web-tool account
	// serves (the server derives it from the emulator pool). The emulation
	// policy appends a family's definition to a request that declares none —
	// the plain-CLI case: codex started without --search never sends a web
	// tool, so the emulation loop never engages and the model answers "I can't
	// fetch forecasts". A family no account serves stays absent, so the model
	// never calls a tool that could only answer "unavailable".
	WebToolFamilies map[string]bool
}

// ThinkingHandling values.
const (
	// ThinkingStrip removes the thinking parameter and thinking blocks
	// from history — never sends fabricated signatures upstream.
	// Default for non-Claude targets.
	ThinkingStrip = "strip"

	// ThinkingMapToEffort converts the thinking budget to a
	// reasoning-effort hint on the request (ir.ReasoningEffort) where the
	// target supports it (Ollama and OpenAI reasoning-effort endpoints).
	ThinkingMapToEffort = "map-to-reasoning-effort"

	// ThinkingBlock refuses thinking requests with a protocol-conform
	// error (operators opting into strictness).
	ThinkingBlock = "block"

	// ThinkingDisplayOmitted: the recorded thinking.display value — the
	// client wants the answer's thinking blocks with EMPTY text (a
	// signature when the target carries one); the trace text stays with
	// the proxy. Verified against the shipped CLI 2.1.34x: an empty-text
	// thinking block with a signature is accepted, answered and never
	// retried.
	ThinkingDisplayOmitted = "omitted"
)

// ServerToolEmulation values.
const (
	EmulationNative           = "native"
	EmulationEmulateFirecrawl = "emulate-firecrawl"
	EmulationOff              = "off"
)

// injectableWebFamilies names the emulated families the policy may add to a
// request that declares none, in wire order: search first (a fetch rides a URL
// a search produced).
var injectableWebFamilies = []string{"web_search", "web_fetch"}

// clientWebToolFamilies maps a program's own web-tool name, lowercased, to the
// family it runs itself. The name alone already declares the family, so the
// injection step must not add the family's definition beside it — only the
// client_web_tools mapping turns the tool into a proxy-served one.
var clientWebToolFamilies = map[string]string{
	"websearch":  "web_search",
	"web_search": "web_search",
	"webfetch":   "web_fetch",
	"web_fetch":  "web_fetch",
}

// CacheControl values.
const (
	CacheControlForward = "forward"
	CacheControlDrop    = "drop"
)

// ErrThinkingBlocked is the terminal error for the block policy.
var ErrThinkingBlocked = errors.New("routing: thinking requests are blocked by the model's thinking_handling policy")

// ErrEmptyRequest is the terminal error for a request with nothing to dispatch
// (see RequireMessages).
var ErrEmptyRequest = errors.New("routing: request contains no messages")

// RequireMessages enforces the one request invariant every upstream chat wire
// shares: `messages` is a required array with at least one entry (a lone
// system prompt arrives as one system message and is valid). With neither,
// there is nothing to translate or send — Ollama Cloud answers such a body
// `[] is too short - 'messages' (ref: …)` — so the client boundary must refuse
// it instead of letting it become an opaque upstream 400 that costs the
// provider a circuit-breaker failure. Codex's startup prewarm can send such a
// request before its prompt is built.
func RequireMessages(req ir.Request) error {
	if len(req.System) == 0 && len(req.Messages) == 0 {
		return ErrEmptyRequest
	}
	return nil
}

// ApplyCompat adapts req per the per-model compatibility policy, recording
// every application in a fresh Trace (never silent — each event names the
// setting and its applied value).
func ApplyCompat(c Compat, req ir.Request) (ir.Request, *Trace, error) {
	trace := &Trace{}
	capturedEffort := req.ReasoningEffort

	// The gateway request controls a Claude Code aliased-model request
	// carries are never silent: an explicit effort rides the IR for the
	// target's own reasoning knob, and a context edit traces its
	// disposition (keep=all is the accepted no-op: the proxy never
	// re-carries past turns' thinking, so there is nothing for the edit to
	// remove; any other keep is served with a note that the edit did not
	// happen).
	if req.MarkerEffortFromOutputConfig && capturedEffort != "" {
		trace.CompatPolicy("reasoning_effort", capturedEffort,
			"served from the recorded output_config effort")
	}
	for _, edit := range req.ContextManagement {
		if edit.Type == "clear_thinking_20251015" && edit.Keep == "all" {
			trace.CompatPolicy("context_management", edit.Type,
				"keep=all: nothing to clear (the proxy does not re-carry past turns' thinking)")
			continue
		}
		trace.CompatPolicy("context_management", edit.Type,
			"edit not supported: the request is served unchanged")
	}

	req, err := applyThinking(c, req, trace)
	if err != nil {
		return req, trace, err
	}
	req = applyClamp(c, req, trace)
	req = applyCacheControl(c, req, trace)
	req = applyEmulation(c, req, trace)
	// The recorded output_config effort is the gateway's own knob, not the
	// client's thinking parameter: the thinking policies must not sweep it
	// away with the parameter. A target encoder without an effort knob
	// ignores the field on its own.
	if req.MarkerEffortFromOutputConfig && capturedEffort != "" && req.ReasoningEffort != capturedEffort {
		trace.CompatPolicy("reasoning_effort", capturedEffort,
			"preserved: the recorded output_config effort is the gateway's own knob")
		req.ReasoningEffort = capturedEffort
	}
	// The output clamp ran above, so the fit sees the target's own limit.
	req = fitReasoningBudget(req, trace)
	return req, trace, nil
}

// effortTiers orders the effort levels the proxy derives budgets for, lowest
// to highest.
var effortTiers = []string{"minimal", "low", "medium", "high", "max"}

// fitReasoningBudget keeps visible output when a request pins max_tokens:
// reasoning tokens count toward the output limit on every supported target
// (Anthropic thinking tokens count toward max_tokens; OpenAI
// max_output_tokens/max_completion_tokens includes reasoning tokens). An
// effort whose documented budget tier leaves less than the visible-output
// reserve is lowered to the highest tier that fits; when no tier leaves the
// full reserve but the minimal tier still leaves at least one visible token,
// minimal is chosen; only when no positive budget leaves any visible token
// (max_tokens <= the 1024-token minimum) is the effort cleared to the target's
// default. Clearing leaves the target's own default reasoning in effect — a
// model may still reason by default — because the effort vocabulary has no
// portable disabled value. MaxTokens 0 means "provider default" and leaves the
// effort alone. Every adjustment is traced.
func fitReasoningBudget(req ir.Request, trace *Trace) ir.Request {
	if req.MaxTokens <= 0 || req.ReasoningEffort == "" {
		return req
	}
	budget := ir.BudgetFromEffort(req.ReasoningEffort)
	limit := req.MaxTokens - ir.VisibleOutputReserveTokens
	if budget == 0 || budget <= limit {
		return req
	}
	fit := ""
	for _, tier := range effortTiers {
		tierBudget := ir.BudgetFromEffort(tier)
		if tierBudget <= limit || (tier == "minimal" && tierBudget < req.MaxTokens) {
			fit = tier
		}
	}
	label := fit
	if label == "" {
		label = "target default"
	}
	trace.CompatPolicy("reasoning_effort", fit,
		"effort "+req.ReasoningEffort+" (budget "+strconv.Itoa(budget)+") leaves no visible output within max_tokens "+
			strconv.Itoa(req.MaxTokens)+"; lowered to "+label)
	req.ReasoningEffort = fit
	return req
}

// applyThinking enforces the thinking_handling policy. Requests without a
// thinking parameter pass through every setting unchanged and untraced
// (nothing to degrade) — except history thinking blocks under strip/map,
// which are still removed: signatures must never reach a non-thinking
// target.
func applyThinking(c Compat, req ir.Request, trace *Trace) (ir.Request, error) {
	setting := c.ThinkingHandling
	if setting == "" {
		setting = ThinkingStrip // default for unset policies
	}

	hasThinking := req.Thinking != nil && (req.Thinking.Enabled || req.Thinking.Adaptive)

	// Record the CLIENT's intent before the policy rewrites the parameter:
	// every branch below may nil or remap req.Thinking, and the response
	// path needs to know whether thinking blocks were asked for — see
	// applyResponseThinking. The recorded display wish rides the same way:
	// the marker survives the nil above, so a display=omitted client keeps
	// getting blank thinking blocks whatever the policy did.
	req.ThinkingRequested = hasThinking
	if req.Thinking != nil && req.Thinking.Display == ThinkingDisplayOmitted {
		req.MarkerThinkingDisplayOmitted = true
	}

	switch setting {
	case ThinkingBlock:
		if hasThinking {
			trace.CompatPolicy("thinking_handling", ThinkingBlock, "operator policy blocks thinking requests")
			return req, ErrThinkingBlocked
		}
		return req, nil

	case ThinkingMapToEffort:
		if hasThinking {
			budget := 0
			adaptive := false
			if req.Thinking != nil {
				budget = req.Thinking.BudgetTokens
				adaptive = req.Thinking.Adaptive
			}
			effort := ir.EffortFromBudget(budget)
			// Adaptive thinking maps to the target's own default effort
			// ("" — the provider decides), an explicit budget to its tier.
			req.Thinking = nil
			if effort != "" {
				req.ReasoningEffort = effort
				trace.CompatPolicy("thinking_handling", ThinkingMapToEffort,
					"budget "+strconv.Itoa(budget)+" → reasoning_effort "+effort)
			} else if adaptive {
				trace.CompatPolicy("thinking_handling", ThinkingMapToEffort,
					"adaptive thinking → target-default effort")
			}
		}
		// History thinking blocks cannot ride a non-thinking target:
		// mapped requests drop them too.
		req = stripThinkingBlocks(req)
		return req, nil

	default: // strip
		if hasThinking {
			req.Thinking = nil
			trace.CompatPolicy("thinking_handling", ThinkingStrip, "thinking param removed for non-thinking target")
		}
		// A client-sent reasoning_effort is a thinking request on the chat
		// wire; the strip policy must remove it with the parameter, or the
		// non-thinking target still receives a reasoning hint.
		req.ReasoningEffort = ""
		req = stripThinkingBlocks(req)
		return req, nil
	}
}

// stripThinkingBlocks removes ThinkingPart blocks from message history
// (never upstream: fabricated or replayed signatures must not be sent).
// System blocks carry no thinking parts, so only Messages are walked.
func stripThinkingBlocks(req ir.Request) ir.Request {
	// New slices, NOT Parts[:0]: a shallow copy of this request (the log
	// capture taken before compat runs) shares both backing arrays — an
	// in-place filter would rewrite the STORED conversation (thinking
	// dropped, last part duplicated).
	out := make([]ir.Message, len(req.Messages))
	copy(out, req.Messages)
	for mi, msg := range out {
		kept := make([]ir.Part, 0, len(msg.Parts))
		for _, part := range msg.Parts {
			if _, ok := part.(ir.ThinkingPart); ok {
				continue
			}
			kept = append(kept, part)
		}
		out[mi].Parts = kept
	}
	req.Messages = out
	return req
}

// ThinkingOutputStrip is the compat_policy value recorded when a target's
// answer carried thinking blocks the client never asked for.
const ThinkingOutputStrip = "strip-output"

// thinkingAllowed reports whether the target's reasoning may surface to the
// client as a thinking block. The reference returns thinking blocks only for
// requests that ENABLED thinking, and a client that asked for none reads the
// first content block as text — Claude Code's web_fetch helper answers "No
// response from model" when that first block is a thinking block, which made
// every WebFetch fail.
//
// The recorded verdict is authoritative because the policy may have consumed
// the parameter (strip/map nil it out); a request that never went through
// ApplyCompat — a direct executor caller, a test — still decides by its own
// parameter.
func thinkingAllowed(req ir.Request) bool {
	if req.ThinkingRequested {
		return true
	}
	return req.Thinking != nil && (req.Thinking.Enabled || req.Thinking.Adaptive)
}

// applyResponseThinking removes thinking blocks from a target's answer when
// the client never enabled thinking, and records the drop (never silent). The
// blocks are the target's own reasoning, leaked into a response shape the
// reference does not produce for that request.
func applyResponseThinking(req ir.Request, resp ir.Response, trace *Trace) ir.Response {
	if thinkingAllowed(req) {
		if req.MarkerThinkingDisplayOmitted {
			return omitThinkingText(resp)
		}
		return resp
	}
	kept := make([]ir.Part, 0, len(resp.Content))
	dropped := 0
	for _, part := range resp.Content {
		if _, isThinking := part.(ir.ThinkingPart); isThinking {
			dropped++
			continue
		}
		kept = append(kept, part)
	}
	if dropped == 0 {
		return resp
	}
	resp.Content = kept
	trace.CompatPolicy("thinking_handling", ThinkingOutputStrip,
		strconv.Itoa(dropped)+" unsolicited thinking block(s) dropped: the request did not enable thinking")
	return resp
}

// omitThinkingText blanks the answer's thinking text: the recorded
// display=omitted contract — the thinking block stays (empty text; the
// signature rides when the target produced one), the trace text does not
// reach the client.
func omitThinkingText(resp ir.Response) ir.Response {
	for i, part := range resp.Content {
		if tp, ok := part.(ir.ThinkingPart); ok && tp.Thinking != "" {
			resp.Content[i] = ir.ThinkingPart{Thinking: "", Signature: tp.Signature}
		}
	}
	return resp
}

// applyResponseThinkingStream is the streaming half of applyResponseThinking:
// the failure rides the stream too, so the filter must sit on the events
// (a client assembles its message from them). Dropped blocks are renumbered
// out — the Anthropic encoder relays ev.Index verbatim, so leaving a hole
// would emit a block index the reference never produces.
//
// The passthrough runs on its own goroutine and honors ctx on both sides,
// like addUsageToStream: a caller that stops reading releases it.
func applyResponseThinkingStream(ctx context.Context, req ir.Request, in <-chan ir.StreamEvent, trace *Trace) <-chan ir.StreamEvent {
	if thinkingAllowed(req) {
		if req.MarkerThinkingDisplayOmitted {
			return omitThinkingTextStream(ctx, in)
		}
		return in
	}
	out := make(chan ir.StreamEvent) // unbuffered: backpressure to the caller
	go func() {
		defer close(out)
		dropped := map[int]bool{}
		remap := map[int]int{}
		kept := 0
		reported := false
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-in:
				if !ok {
					return
				}
				switch ev.Type {
				case ir.BlockStart:
					if _, isThinking := ev.Part.(ir.ThinkingPart); isThinking {
						dropped[ev.Index] = true
						if !reported {
							reported = true
							trace.CompatPolicy("thinking_handling", ThinkingOutputStrip,
								"unsolicited thinking block dropped: the request did not enable thinking")
						}
						continue
					}
					if len(dropped) > 0 {
						// A new block may reuse an index a previous block had —
						// the drop verdict belonged to THAT block, so clear it
						// before renumbering, or the new block's deltas and stop
						// would be swallowed by the dropped-index check below.
						delete(dropped, ev.Index)
						remap[ev.Index] = kept
						ev.Index = kept
					}
					kept++
				case ir.Delta, ir.BlockStop:
					if dropped[ev.Index] {
						continue
					}
					if n, ok := remap[ev.Index]; ok {
						ev.Index = n
					}
				}
				select {
				case out <- ev:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

// applyClamp caps MaxTokens when the policy sets a lower output limit.
func applyClamp(c Compat, req ir.Request, trace *Trace) ir.Request {
	if c.MaxTokensClamp > 0 && req.MaxTokens > c.MaxTokensClamp {
		trace.CompatPolicy("max_tokens_clamp", strconv.Itoa(c.MaxTokensClamp),
			"max_tokens "+strconv.Itoa(req.MaxTokens)+" clamped to target limit")
		req.MaxTokens = c.MaxTokensClamp
	}
	return req
}

// applyCacheControl drops cache_control markers per the drop policy; the
// degradation is logged via the trace event (forward is the default and
// applies Anthropic→Anthropic only — enforced by the caller choosing
// the policy, not re-derived here).
func applyCacheControl(c Compat, req ir.Request, trace *Trace) ir.Request {
	if c.CacheControl != CacheControlDrop {
		return req
	}
	dropped := false
	for si := range req.System {
		if req.System[si].CacheControl != nil {
			req.System[si].CacheControl = nil
			dropped = true
		}
	}
	for mi, msg := range req.Messages {
		for pi, part := range msg.Parts {
			switch p := part.(type) {
			case ir.TextPart:
				if p.CacheControl != nil {
					p.CacheControl = nil
					msg.Parts[pi] = p
					dropped = true
				}
			case ir.ToolResultPart:
				if p.CacheControl != nil {
					p.CacheControl = nil
					msg.Parts[pi] = p
					dropped = true
				}
			}
		}
		req.Messages[mi] = msg
	}
	if dropped {
		trace.CompatPolicy("cache_control", CacheControlDrop, "cache_control markers dropped for non-Anthropic target")
	}
	return req
}

// emulatedToolSchema returns the client-tool input schema an emulated
// server tool presents to the model: the documented input object of the
// tool family (query for web_search, url for web_fetch), derived
// from the spec, never from a live capture of provider behavior.
var emulatedToolSchema = map[string]string{
	"web_search": `{"type":"object","properties":{"query":{"type":"string","description":"Search query"}},"required":["query"]}`,
	"web_fetch":  `{"type":"object","properties":{"url":{"type":"string","description":"URL to fetch (must appear in prior conversation context)"}},"required":["url"]}`,
}

// applyEmulation enforces the server_tool_emulation policy.
//
//   - native: server-tool defs ride untouched — only correct for an
//     upstream that speaks the dated server-tool wire itself. No policy
//     resolution produces it (the derived default is emulate-firecrawl), so
//     it is reachable by a direct ApplyCompat caller only.
//   - emulate-firecrawl: each server-tool def becomes an emulated CLIENT
//     tool (Emulated marker, family name, family input schema, knobs
//     preserved for executor enforcement); the dated type string and any
//     missing ServerTool config are filled so the executor can enforce
//     max_uses / domain filters / citations / max_content_tokens.
//   - off: server-tool defs are removed — a provider that cannot serve
//     them must not receive them.
//
// History server-tool result blocks are never touched: they are past
// output being replayed, not requests for new capability.
func applyEmulation(c Compat, req ir.Request, trace *Trace) ir.Request {
	if c.ServerToolEmulation == "" || c.ServerToolEmulation == EmulationNative {
		return req
	}

	kept := make([]ir.Tool, 0, len(req.Tools))
	removed, converted, claimed := 0, 0, 0
	// claimedAliases carries the rename the claim performed (original client
	// name → family): a model may still call the tool under the client's
	// original name, and the emulation loop claims those too — never silent.
	var claimedAliases map[string]string
	// A forced tool_choice must follow the rename: a request that forces a
	// tool the proxy does not send (or sends under a family name) gets a
	// dangling name, and a strict upstream answers a tool-not-found 400.
	choiceRewritten := false
	// Families the request already speaks natively or emulated: a client tool
	// is never claimed for a family that is already present, so one request
	// can never carry the same family twice (the loop would see duplicates).
	present := presentFamilies(req.Tools)
	for _, tool := range req.Tools {
		family := tool.ServerToolName()
		if family == "" {
			// A CLIENT tool the mapping claims for a family — the shape
			// Claude Code ships (WebFetch/WebSearch as ordinary functions,
			// fetched by the CLI itself, so the proxy would never see a web
			// tool at all). Claiming it routes the model's call into the same
			// emulation loop the server-tool path uses; the client stops
			// doing the work and the proxy serves it through the web-tool
			// accounts. Only under emulate-firecrawl: `off` and `native` leave
			// the client's own tool alone — it is the client's to run.
			f := c.ClientWebTools[tool.Name]
			if f != "" && !tool.Emulated && !present[f] && c.ServerToolEmulation == EmulationEmulateFirecrawl {
				if req.ToolChoice != nil && req.ToolChoice.Type == ir.ToolChoiceTool && req.ToolChoice.Name == tool.Name {
					req.ToolChoice.Name = f
					choiceRewritten = true
				}
				kept = append(kept, emulatedToolDef(f, tool.Description, &ir.ServerToolConfig{}))
				if claimedAliases == nil {
					claimedAliases = map[string]string{}
				}
				claimedAliases[tool.Name] = f
				claimed++
				continue
			}
			kept = append(kept, tool)
			continue
		}
		if c.ServerToolEmulation == EmulationOff {
			if req.ToolChoice != nil && req.ToolChoice.Type == ir.ToolChoiceTool &&
				(req.ToolChoice.Name == tool.Name || req.ToolChoice.Name == family) {
				req.ToolChoice.Type = ir.ToolChoiceAuto
				req.ToolChoice.Name = ""
				choiceRewritten = true
			}
			removed++
			continue
		}
		// emulate-firecrawl: convert in place.
		if req.ToolChoice != nil && req.ToolChoice.Type == ir.ToolChoiceTool &&
			req.ToolChoice.Name == tool.Name && tool.Name != family {
			req.ToolChoice.Name = family
			choiceRewritten = true
		}
		st := tool.ServerTool
		if st == nil {
			st = &ir.ServerToolConfig{}
		}
		kept = append(kept, emulatedToolDef(family, tool.Description, st))
		converted++
	}

	// Fill the absent families on the FINAL tool set: a request the client
	// sent tool-free (a plain CLI) still engages the emulation loop, and a
	// family already present — natively, converted, or claimed above — is
	// never carried twice. Only a family an enabled web-tool account serves is
	// added; under emulation off nothing is (off removes definitions, it must
	// never add them).
	injected := 0
	if c.ServerToolEmulation == EmulationEmulateFirecrawl {
		for _, family := range injectableWebFamilies {
			if !c.WebToolFamilies[family] || familyDeclared(kept, family, c.ClientWebTools) {
				continue
			}
			kept = append(kept, emulatedToolDef(family, "", &ir.ServerToolConfig{}))
			injected++
		}
	}

	if removed == 0 && converted == 0 && claimed == 0 && injected == 0 {
		return req
	}

	req.Tools = kept
	req.ClientToolAliases = claimedAliases
	choiceNote := ""
	if choiceRewritten {
		choiceNote = "; tool_choice followed the served tool name"
	}
	switch {
	case c.ServerToolEmulation == EmulationOff:
		// Reachable only with removed > 0: off never injects, so a pure
		// no-op under off returns above.
		trace.CompatPolicy("server_tool_emulation", EmulationOff,
			strconv.Itoa(removed)+" server-tool def(s) removed (emulation off)"+choiceNote)
	case claimed > 0:
		trace.CompatPolicy("server_tool_emulation", EmulationEmulateFirecrawl,
			"client web-tool def(s) served by the proxy (emulation): "+
				strconv.Itoa(claimed)+" claimed, "+strconv.Itoa(converted)+" server-tool def(s) converted"+choiceNote)
	case converted > 0:
		trace.CompatPolicy("server_tool_emulation", EmulationEmulateFirecrawl,
			"server-tool def(s) converted to emulated client tool(s) (web-tool accounts)"+choiceNote)
	}
	if injected > 0 {
		trace.CompatPolicy("server_tool_emulation", EmulationEmulateFirecrawl,
			strconv.Itoa(injected)+" emulated web tool(s) added: an account serves the family and the request declares none")
	}
	return req
}

// familyDeclared reports whether the tool set already carries the family: a
// server-tool definition, an emulated definition an earlier compat step
// produced, a client tool the mapping claims for it, or a client program's own
// web tool named after the family (WebSearch/WebFetch and their spellings). A
// declared family is never added a second time.
func familyDeclared(tools []ir.Tool, family string, clientWebTools map[string]string) bool {
	if presentFamilies(tools)[family] {
		return true
	}
	for _, tool := range tools {
		if tool.ServerToolName() != "" || tool.Emulated {
			continue
		}
		if clientWebTools[tool.Name] == family || clientWebToolFamilies[strings.ToLower(tool.Name)] == family {
			return true
		}
	}
	return false
}

// presentFamilies names the web-tool families the request already declares,
// natively (a dated server-tool definition) or emulated (a definition an
// earlier compat step converted).
func presentFamilies(tools []ir.Tool) map[string]bool {
	out := map[string]bool{}
	for _, tool := range tools {
		if family := tool.ServerToolName(); family != "" {
			out[family] = true
			continue
		}
		if tool.Emulated && tool.Name != "" {
			out[tool.Name] = true
		}
	}
	return out
}

// emulatedToolDef builds the definition the model sees for an emulated family:
// the family name (what the executor's loop matches and what the client-facing
// result blocks are named after), the family's documented input schema, and the
// client's own description when it supplied one.
func emulatedToolDef(family, clientDesc string, st *ir.ServerToolConfig) ir.Tool {
	return ir.Tool{
		Name:        family,
		Description: emulatedToolDescription(family, clientDesc),
		InputSchema: json.RawMessage(emulatedToolSchema[family]),
		ServerTool:  st,
		Emulated:    true,
	}
}

// emulatedToolDescription builds the tool description the model sees: the
// family's documented purpose, preferring an explicit description the
// client supplied.
func emulatedToolDescription(family, clientDesc string) string {
	if clientDesc != "" {
		return clientDesc
	}
	switch family {
	case "web_search":
		return "Search the web with a search engine and return results."
	case "web_fetch":
		return "Fetch the content of a web page that appeared in the conversation."
	default:
		return "Server tool emulated by the proxy (" + family + ")."
	}
}

// omitThinkingTextStream is the streaming half of omitThinkingText: the
// thinking block's text deltas are swallowed (a signature delta rides), and
// a text-bearing trace is announced once.
func omitThinkingTextStream(ctx context.Context, in <-chan ir.StreamEvent) <-chan ir.StreamEvent {
	out := make(chan ir.StreamEvent) // unbuffered: backpressure to the caller
	go func() {
		defer close(out)
		blanked := false
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-in:
				if !ok {
					return
				}
				if ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaThinking && ev.Delta.Text != "" {
					// The trace text stays with the proxy: the block rides
					// and the client sees one empty delta (the recorded
					// omitted contract — the shipped CLI accepts it and
					// answers without a retry).
					if !blanked {
						blanked = true
						ev.Delta.Text = ""
					} else {
						continue
					}
				}
				select {
				case <-ctx.Done():
					return
				case out <- ev:
				}
			}
		}
	}()
	return out
}
