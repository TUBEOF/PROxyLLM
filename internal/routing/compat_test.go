package routing_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// Per-model compatibility-policy tests, RED-GREEN. Derived from the
// documented policy semantics:
//
//	thinking_handling: strip (default for non-Claude) / map-to-reasoning-effort
//	  / block — strip removes thinking blocks + the thinking param upstream
//	  (never sends fabricated signatures back); map converts budget →
//	  reasoning_effort where the target supports it; block refuses with a
//	  protocol-conform error.
//	server_tool_emulation: native / emulate-firecrawl / off.
//	max_tokens_clamp: int / off — clamp for targets with lower output limits
//	  (32000 default for unknown model IDs).
//	cache_control: forward / drop — forward on Anthropic→Anthropic only;
//	  drop logs the degradation.
//
// Every compat-policy application is recorded in the Trace as a
// compat_policy event — never silent.

func compatWith(setting string) routing.Compat {
	return routing.Compat{ThinkingHandling: setting}
}

func thinkingReq(budget int) ir.Request {
	return ir.Request{
		Model: "m",
		Thinking: &ir.ThinkingConfig{
			Enabled:      true,
			BudgetTokens: budget,
		},
	}
}

// TestCompat_ThinkingStrip: strip removes the thinking param and thinking
// blocks from history; application is traced.
func TestCompat_ThinkingStrip(t *testing.T) {
	req := thinkingReq(2048)
	// A prior assistant turn with a thinking block rides the history —
	// signatures must never be sent to a non-thinking target.
	req.Messages = []ir.Message{{
		Role: "assistant",
		Parts: []ir.Part{
			ir.ThinkingPart{Thinking: "chain of thought", Signature: "sig-abc"},
			ir.TextPart{Text: "answer"},
		},
	}}

	out, trace, err := routing.ApplyCompat(compatWith(routing.ThinkingStrip), req)
	if err != nil {
		t.Fatalf("ApplyCompat: %v", err)
	}
	if out.Thinking != nil {
		t.Errorf("thinking param = %+v, want stripped", out.Thinking)
	}
	for i, msg := range out.Messages {
		for _, part := range msg.Parts {
			if _, ok := part.(ir.ThinkingPart); ok {
				t.Errorf("messages[%d] still carries a thinking block; strip must remove them", i)
			}
		}
	}
	if !compatTraced(trace, "thinking_handling", "strip") {
		t.Errorf("trace = %+v, want a compat_policy event naming thinking_handling=strip", trace.Events())
	}
}

// TestCompat_ThinkingMap: map-to-reasoning-effort converts the thinking
// budget to a reasoning-effort hint the target understands.
func TestCompat_ThinkingMap(t *testing.T) {
	out, trace, err := routing.ApplyCompat(compatWith(routing.ThinkingMapToEffort), thinkingReq(20000))
	if err != nil {
		t.Fatalf("ApplyCompat: %v", err)
	}
	if out.Thinking != nil {
		t.Errorf("thinking param = %+v, want mapped away", out.Thinking)
	}
	if out.ReasoningEffort == "" {
		t.Error("ReasoningEffort must be set when mapping thinking → effort")
	}
	// A large budget maps to high effort, a small one to low.
	small, _, err := routing.ApplyCompat(compatWith(routing.ThinkingMapToEffort), thinkingReq(2048))
	if err != nil {
		t.Fatalf("ApplyCompat: %v", err)
	}
	if small.ReasoningEffort != "low" || out.ReasoningEffort != "high" {
		t.Errorf("effort mapping: small=%q large=%q, want low/high", small.ReasoningEffort, out.ReasoningEffort)
	}
	if !compatTraced(trace, "thinking_handling", "map-to-reasoning-effort") {
		t.Errorf("trace = %+v, want a compat_policy event naming the mapping", trace.Events())
	}
}

// TestCompat_ThinkingBlock: block refuses the request outright with a
// protocol-conform error (the operator opted into strictness).
func TestCompat_ThinkingBlock(t *testing.T) {
	_, _, err := routing.ApplyCompat(compatWith(routing.ThinkingBlock), thinkingReq(2048))
	if err == nil {
		t.Fatal("block must refuse thinking requests")
	}
	if !strings.Contains(err.Error(), "thinking") {
		t.Errorf("error = %q, want it to name thinking", err)
	}
}

// TestCompat_ThinkingDefaultStrip: an unset policy defaults to strip for
// non-Claude targets — never pass thinking through silently.
func TestCompat_ThinkingDefaultStrip(t *testing.T) {
	out, trace, err := routing.ApplyCompat(routing.Compat{}, thinkingReq(2048))
	if err != nil {
		t.Fatalf("ApplyCompat: %v", err)
	}
	if out.Thinking != nil {
		t.Errorf("default policy must strip thinking, got %+v", out.Thinking)
	}
	if !compatTraced(trace, "thinking_handling", "strip") {
		t.Errorf("trace = %+v, want the default strip traced", trace.Events())
	}
}

// TestCompat_NoThinkingNoOp: requests without thinking pass through every
// policy unchanged and untraced (no degradation to record).
func TestCompat_NoThinkingNoOp(t *testing.T) {
	for _, setting := range []string{routing.ThinkingStrip, routing.ThinkingMapToEffort, routing.ThinkingBlock} {
		out, trace, err := routing.ApplyCompat(compatWith(setting), ir.Request{Model: "m"})
		if err != nil {
			t.Fatalf("ApplyCompat(%s): %v", setting, err)
		}
		if out.Thinking != nil || out.ReasoningEffort != "" {
			t.Errorf("ApplyCompat(%s) touched a thinking-free request: %+v", setting, out)
		}
		if compatTraced(trace, "thinking_handling", "") && setting != routing.ThinkingStrip {
			t.Errorf("ApplyCompat(%s) traced a no-op", setting)
		}
	}
}

// TestCompat_MaxTokensClamp: the clamp caps MaxTokens for targets with
// lower output limits; no clamp → unchanged; application traced.
func TestCompat_MaxTokensClamp(t *testing.T) {
	cases := []struct {
		name  string
		clamp int
		in    int
		want  int
	}{
		{name: "clamp caps", clamp: 8192, in: 32000, want: 8192},
		{name: "below clamp untouched", clamp: 8192, in: 1000, want: 1000},
		{name: "zero = off", clamp: 0, in: 32000, want: 32000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, trace, err := routing.ApplyCompat(routing.Compat{MaxTokensClamp: tc.clamp}, ir.Request{Model: "m", MaxTokens: tc.in})
			if err != nil {
				t.Fatalf("ApplyCompat: %v", err)
			}
			if out.MaxTokens != tc.want {
				t.Errorf("MaxTokens = %d, want %d", out.MaxTokens, tc.want)
			}
			if tc.want != tc.in && !compatTraced(trace, "max_tokens_clamp", "") {
				t.Errorf("trace = %+v, want the clamp traced", trace.Events())
			}
		})
	}
}

// TestCompat_ReasoningBudgetFitsMaxTokens: reasoning tokens count toward the
// output limit on every target the proxy speaks (Anthropic thinking tokens
// count toward max_tokens; OpenAI max_completion_tokens/max_output_tokens
// includes reasoning tokens). When the requested effort's documented budget
// cannot fit beside the visible-output reserve, the effort drops to the
// highest tier that fits; when no tier fits, the effort is cleared so the
// target's own default applies. An effort that already fits is untouched and
// untraced.
func TestCompat_ReasoningBudgetFitsMaxTokens(t *testing.T) {
	cases := []struct {
		name       string
		maxTokens  int
		effort     string
		wantEffort string
		wantTrace  bool
	}{
		{name: "high fits 32000", maxTokens: 32000, effort: "high", wantEffort: "high"},
		{name: "high kept at 10000", maxTokens: 10000, effort: "high", wantEffort: "high"},
		{name: "high lowered at 8192", maxTokens: 8192, effort: "high", wantEffort: "medium", wantTrace: true},
		{name: "high lowered to low at 4096", maxTokens: 4096, effort: "high", wantEffort: "low", wantTrace: true},
		{name: "medium lowered at 5000", maxTokens: 5000, effort: "medium", wantEffort: "low", wantTrace: true},
		{name: "minimal kept at 2048", maxTokens: 2048, effort: "minimal", wantEffort: "minimal"},
		{name: "high lowered to minimal when minimal still leaves visible output", maxTokens: 1500, effort: "high", wantEffort: "minimal", wantTrace: true},
		{name: "cleared when minimal leaves no visible token", maxTokens: 1024, effort: "high", wantEffort: "", wantTrace: true},
		{name: "no max tokens leaves effort", maxTokens: 0, effort: "high", wantEffort: "high"},
		{name: "none effort untouched", maxTokens: 1000, effort: "none", wantEffort: "none"},
		{name: "xhigh fits 32000", maxTokens: 32000, effort: "xhigh", wantEffort: "xhigh"},
		{name: "xhigh lowered at 8192", maxTokens: 8192, effort: "xhigh", wantEffort: "medium", wantTrace: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := ir.Request{Model: "m", MaxTokens: tc.maxTokens, ReasoningEffort: tc.effort}
			out, trace, err := routing.ApplyCompat(compatWith(routing.ThinkingMapToEffort), req)
			if err != nil {
				t.Fatalf("ApplyCompat: %v", err)
			}
			if out.ReasoningEffort != tc.wantEffort {
				t.Errorf("ReasoningEffort = %q, want %q", out.ReasoningEffort, tc.wantEffort)
			}
			if !tc.wantTrace {
				if compatTraced(trace, "reasoning_effort", "") {
					t.Errorf("fitting an already-fitting effort traced: %+v", trace.Events())
				}
				return
			}
			traced := false
			for _, ev := range trace.Events() {
				if ev.Type == routing.EventCompatPolicy && ev.From == "reasoning_effort" && ev.To == tc.wantEffort {
					traced = true
				}
			}
			if !traced {
				t.Errorf("trace = %+v, want compat_policy reasoning_effort=%q", trace.Events(), tc.wantEffort)
			}
		})
	}
}

// A configured target output clamp applies before the reasoning budget fit:
// the clamped limit is what the effort has to fit into.
func TestCompat_ClampThenFitReasoning(t *testing.T) {
	out, trace, err := routing.ApplyCompat(routing.Compat{
		ThinkingHandling: routing.ThinkingMapToEffort,
		MaxTokensClamp:   8192,
	}, ir.Request{Model: "m", MaxTokens: 32000, ReasoningEffort: "high"})
	if err != nil {
		t.Fatalf("ApplyCompat: %v", err)
	}
	if out.MaxTokens != 8192 {
		t.Errorf("MaxTokens = %d, want 8192", out.MaxTokens)
	}
	if out.ReasoningEffort != "medium" {
		t.Errorf("ReasoningEffort = %q, want medium (high's 8192 budget leaves no visible reserve under the 8192 clamp)", out.ReasoningEffort)
	}
	if !compatTraced(trace, "max_tokens_clamp", "8192") {
		t.Errorf("trace = %+v, want max_tokens_clamp", trace.Events())
	}
	if !compatTraced(trace, "reasoning_effort", "medium") {
		t.Errorf("trace = %+v, want reasoning_effort=medium", trace.Events())
	}
}

// compatTraced reports whether trace carries a compat_policy event for
// setting (value checked when non-empty).
func compatTraced(trace *routing.Trace, setting, value string) bool {
	for _, ev := range trace.Events() {
		if ev.Type == routing.EventCompatPolicy && ev.From == setting &&
			(value == "" || ev.To == value) {
			return true
		}
	}
	return false
}

// TestCompat_WebToolsFollowFixedCriteria: the emulation policy adds a web-tool
// family a request declares none of only when three conditions hold together —
// the model emulates (emulate-firecrawl), an enabled web-tool account serves
// the family, and the request carries no tool of that family. The addition
// lands on the FINAL tool set, so a family already present (native, converted,
// or claimed from a client tool) is never carried twice, and the client's own
// tools ride untouched.
func TestCompat_WebToolsFollowFixedCriteria(t *testing.T) {
	bothFamilies := map[string]bool{"web_search": true, "web_fetch": true}
	// The documented input each family's definition declares; an added family
	// that lost it would present an unusable tool to the model.
	familyInput := map[string]string{"web_search": "query", "web_fetch": "url"}

	cases := []struct {
		name        string
		compat      routing.Compat
		tools       []ir.Tool
		wantTools   []string          // exact final tool names, in order
		wantAdded   []string          // families the policy must add
		wantAbsent  []string          // families that must not appear
		wantGone    []string          // client tool names that must not survive
		wantKept    []string          // client tools that must ride untouched
		wantAliases map[string]string // client tool name → claimed family
		wantTrace   bool
	}{
		{
			name:      "both families served, request declares none",
			compat:    routing.Compat{ServerToolEmulation: routing.EmulationEmulateFirecrawl, WebToolFamilies: bothFamilies},
			wantTools: []string{"web_search", "web_fetch"},
			wantAdded: []string{"web_search", "web_fetch"},
			wantTrace: true,
		},
		{
			name:       "only web_search served",
			compat:     routing.Compat{ServerToolEmulation: routing.EmulationEmulateFirecrawl, WebToolFamilies: map[string]bool{"web_search": true}},
			wantTools:  []string{"web_search"},
			wantAdded:  []string{"web_search"},
			wantAbsent: []string{"web_fetch"},
			wantTrace:  true,
		},
		{
			name:       "no account serves a family",
			compat:     routing.Compat{ServerToolEmulation: routing.EmulationEmulateFirecrawl},
			wantAbsent: []string{"web_search", "web_fetch"},
		},
		{
			name:       "emulation off",
			compat:     routing.Compat{ServerToolEmulation: routing.EmulationOff, WebToolFamilies: bothFamilies},
			wantAbsent: []string{"web_search", "web_fetch"},
		},
		{
			name:       "emulation native",
			compat:     routing.Compat{ServerToolEmulation: routing.EmulationNative, WebToolFamilies: bothFamilies},
			wantAbsent: []string{"web_search", "web_fetch"},
		},
		{
			name:      "family already declared as server tool",
			compat:    routing.Compat{ServerToolEmulation: routing.EmulationEmulateFirecrawl, WebToolFamilies: bothFamilies},
			tools:     []ir.Tool{{Name: "web_search", Type: "web_search_20250305"}},
			wantTools: []string{"web_search", "web_fetch"},
			wantAdded: []string{"web_fetch"},
			wantTrace: true,
		},
		{
			name: "family already claimed from a client tool",
			compat: routing.Compat{
				ServerToolEmulation: routing.EmulationEmulateFirecrawl,
				WebToolFamilies:     bothFamilies,
				ClientWebTools:      map[string]string{"WebSearch": "web_search"},
			},
			tools:       []ir.Tool{{Name: "WebSearch", InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`)}},
			wantTools:   []string{"web_search", "web_fetch"},
			wantAdded:   []string{"web_fetch"},
			wantGone:    []string{"WebSearch"},
			wantAliases: map[string]string{"WebSearch": "web_search"},
			wantTrace:   true,
		},
		{
			name:      "unrelated client tool rides untouched",
			compat:    routing.Compat{ServerToolEmulation: routing.EmulationEmulateFirecrawl, WebToolFamilies: bothFamilies},
			tools:     []ir.Tool{{Name: "get_weather", InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`)}},
			wantTools: []string{"get_weather", "web_search", "web_fetch"},
			wantAdded: []string{"web_search", "web_fetch"},
			wantKept:  []string{"get_weather"},
			wantTrace: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, trace, err := routing.ApplyCompat(tc.compat, ir.Request{Model: "m", Tools: tc.tools})
			if err != nil {
				t.Fatalf("ApplyCompat: %v", err)
			}

			names := make([]string, 0, len(out.Tools))
			count := map[string]int{}
			for _, tool := range out.Tools {
				names = append(names, tool.Name)
				count[tool.Name]++
				if count[tool.Name] > 1 {
					t.Errorf("tool %q appears %d times, want once: %v", tool.Name, count[tool.Name], names)
				}
			}
			if len(names) != len(tc.wantTools) {
				t.Errorf("final tool count = %d, want %d: %v", len(names), len(tc.wantTools), names)
			}
			for i := range tc.wantTools {
				if i >= len(names) || names[i] != tc.wantTools[i] {
					t.Errorf("tool[%d] = %q, want %q: %v", i, toolAt(names, i), tc.wantTools[i], names)
				}
			}
			for _, family := range tc.wantAdded {
				tool, ok := toolNamed(out.Tools, family)
				if !ok {
					t.Errorf("served family %q missing from the final tools: %v", family, names)
					continue
				}
				if !tool.Emulated {
					t.Errorf("added family %q is not marked emulated: %+v", family, tool)
				}
				if len(tool.InputSchema) == 0 {
					t.Errorf("added family %q carries no input schema: %+v", family, tool)
				}
				if !strings.Contains(string(tool.InputSchema), `"`+familyInput[family]+`"`) {
					t.Errorf("added family %q schema does not carry its %q input: %s", family, familyInput[family], tool.InputSchema)
				}
			}
			for _, family := range tc.wantAbsent {
				if count[family] != 0 {
					t.Errorf("family %q must not appear: %v", family, names)
				}
			}
			for _, name := range tc.wantGone {
				if count[name] != 0 {
					t.Errorf("client tool %q must not survive as itself: %v", name, names)
				}
			}
			for _, name := range tc.wantKept {
				tool, ok := toolNamed(out.Tools, name)
				if !ok {
					t.Errorf("client tool %q must ride untouched: %v", name, names)
					continue
				}
				if tool.Emulated {
					t.Errorf("client tool %q must not be marked emulated: %+v", name, tool)
				}
				if len(tool.InputSchema) == 0 {
					t.Errorf("client tool %q lost its input schema: %+v", name, tool)
				}
			}
			if len(out.ClientToolAliases) != len(tc.wantAliases) {
				t.Errorf("client tool aliases = %v, want %v", out.ClientToolAliases, tc.wantAliases)
			}
			for from, family := range tc.wantAliases {
				if out.ClientToolAliases[from] != family {
					t.Errorf("client tool alias %q = %q, want %q", from, out.ClientToolAliases[from], family)
				}
			}
			if tc.wantAliases == nil && out.ClientToolAliases != nil {
				t.Errorf("unclaimed request carries aliases: %v", out.ClientToolAliases)
			}
			if tc.wantTrace {
				if !compatTraced(trace, "server_tool_emulation", routing.EmulationEmulateFirecrawl) {
					t.Errorf("want a compat_policy event naming server_tool_emulation=emulate-firecrawl: %+v", trace.Events())
				}
			} else {
				if compatTraced(trace, "server_tool_emulation", "") {
					t.Errorf("unexpected server_tool_emulation compat_policy event: %+v", trace.Events())
				}
				if len(trace.Events()) != 0 {
					t.Errorf("request traced %d event(s), want none: %+v", len(trace.Events()), trace.Events())
				}
			}
		})
	}
}

// toolNamed returns the tool with the given name.
func toolNamed(tools []ir.Tool, name string) (ir.Tool, bool) {
	for _, tool := range tools {
		if tool.Name == name {
			return tool, true
		}
	}
	return ir.Tool{}, false
}

// toolAt returns names[i], or "" when the set is shorter than the expectation
// (the count assertion already named the shortfall).
func toolAt(names []string, i int) string {
	if i >= len(names) {
		return ""
	}
	return names[i]
}

// TestCompat_RecognisesClientWebToolNames: a client program's own web-tool
// name declares its family — websearch/web_search/WebSearch for web_search,
// webfetch/web_fetch/WebFetch for web_fetch, compared without regard to case.
// Such a tool rides untouched (only client_web_tools claims it for the proxy)
// and the emulation policy must not add a second definition of the family
// beside it; the other family is still added when the request lacks it.
func TestCompat_RecognisesClientWebToolNames(t *testing.T) {
	bothFamilies := map[string]bool{"web_search": true, "web_fetch": true}
	schema := json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`)

	cases := []struct {
		name   string
		tool   string // the client program's tool name
		family string // the family the name denotes
		absent string // the family the request does not declare, still added
	}{
		{"websearch", "websearch", "web_search", "web_fetch"},
		{"web_search", "web_search", "web_search", "web_fetch"},
		{"WebSearch", "WebSearch", "web_search", "web_fetch"},
		{"mixed-case search", "wEbSeArCh", "web_search", "web_fetch"},
		{"webfetch", "webfetch", "web_fetch", "web_search"},
		{"web_fetch", "web_fetch", "web_fetch", "web_search"},
		{"WebFetch", "WebFetch", "web_fetch", "web_search"},
		{"mixed-case fetch", "WEB_FETCH", "web_fetch", "web_search"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clientTool := ir.Tool{Name: tc.tool, Description: "the client runs this itself", InputSchema: schema}
			out, trace, err := routing.ApplyCompat(
				routing.Compat{ServerToolEmulation: routing.EmulationEmulateFirecrawl, WebToolFamilies: bothFamilies},
				ir.Request{Model: "m", Tools: []ir.Tool{clientTool}},
			)
			if err != nil {
				t.Fatalf("ApplyCompat: %v", err)
			}

			var kept *ir.Tool
			emulated := map[string]int{}
			for i, tool := range out.Tools {
				if tool.Emulated {
					emulated[tool.Name]++
					continue
				}
				if tool.Name == tc.tool {
					kept = &out.Tools[i]
				}
			}
			if kept == nil {
				t.Fatalf("client tool %q missing from the final tools: %+v", tc.tool, out.Tools)
			}
			if kept.Description != clientTool.Description || string(kept.InputSchema) != string(schema) {
				t.Errorf("client tool %q rewritten: %+v, want it untouched", tc.tool, *kept)
			}
			if got := emulated[tc.family]; got != 0 {
				t.Errorf("emulated %q definitions = %d, want 0: the client tool already declares the family (final tools: %+v)",
					tc.family, got, out.Tools)
			}
			if got := emulated[tc.absent]; got != 1 {
				t.Errorf("emulated %q definitions = %d, want 1 (final tools: %+v)", tc.absent, got, out.Tools)
			}
			if !compatTraced(trace, "server_tool_emulation", "") {
				t.Errorf("server_tool_emulation trace = false, want the added family traced (events: %+v)", trace.Events())
			}
		})
	}
}

// Emulation off removes a server tool; a forced tool_choice naming either the
// tool or its family must be reset to auto, or the upstream sees a dangling
// name and answers a tool-not-found 400.
func TestCompat_OffRewritesForcedToolChoice(t *testing.T) {
	for _, name := range []string{"search_tool", "web_search"} {
		t.Run(name, func(t *testing.T) {
			out, _, err := routing.ApplyCompat(
				routing.Compat{ServerToolEmulation: routing.EmulationOff},
				ir.Request{
					Model:      "m",
					Tools:      []ir.Tool{{Name: "search_tool", Type: "web_search_20250305"}},
					ToolChoice: &ir.ToolChoice{Type: ir.ToolChoiceTool, Name: name},
				})
			if err != nil {
				t.Fatalf("ApplyCompat: %v", err)
			}
			if len(out.Tools) != 0 {
				t.Errorf("tools = %+v, want the server tool removed", out.Tools)
			}
			if out.ToolChoice == nil || out.ToolChoice.Type != ir.ToolChoiceAuto || out.ToolChoice.Name != "" {
				t.Errorf("tool_choice naming %q = %+v, want auto/empty after the tool was removed", name, out.ToolChoice)
			}
		})
	}
}
