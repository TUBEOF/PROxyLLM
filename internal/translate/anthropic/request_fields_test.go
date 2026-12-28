package anthropic

// Request-field coverage for the cross-protocol controls: Anthropic top_k,
// metadata and service_tier round-trip, unknown fields pass through
// same-protocol, and a mapped reasoning effort becomes a thinking block.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func TestRequestFieldsRoundTrip(t *testing.T) {
	raw := `{
		"model":"claude-sonnet-5",
		"max_tokens":100,
		"messages":[{"role":"user","content":"hi"}],
		"top_k":5,
		"metadata":{"user_id":"u1","other":"x"},
		"service_tier":"standard_only",
		"custom_field":{"a":1}
	}`
	req, err := Codec{}.DecodeRequest([]byte(raw))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.TopK == nil || *req.TopK != 5 {
		t.Errorf("TopK = %v, want 5", req.TopK)
	}
	if req.Metadata["user_id"] != "u1" {
		t.Errorf("Metadata = %v", req.Metadata)
	}
	out, err := Codec{}.EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("encoded body not an object: %v", err)
	}
	for name, want := range map[string]string{
		"top_k":        `5`,
		"metadata":     `{"user_id":"u1"}`,
		"service_tier": `"standard_only"`,
		"custom_field": `{"a":1}`,
	} {
		rawField, ok := got[name]
		if !ok {
			t.Errorf("field %q missing after round trip", name)
			continue
		}
		var g, w any
		_ = json.Unmarshal(rawField, &g)
		_ = json.Unmarshal([]byte(want), &w)
		if string(rawField) != want && !jsonEqual(g, w) {
			t.Errorf("field %q = %s, want %s", name, rawField, want)
		}
	}
}

func TestReasoningEffortBecomesThinking(t *testing.T) {
	req := ir.Request{Model: "claude-sonnet-5", MaxTokens: 10000, ReasoningEffort: "high"}
	out, err := Codec{}.EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var got struct {
		Thinking *struct {
			Type         string `json:"type"`
			BudgetTokens int    `json:"budget_tokens"`
		} `json:"thinking"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode encoded body: %v", err)
	}
	if got.Thinking == nil || got.Thinking.Type != "enabled" || got.Thinking.BudgetTokens != 8192 {
		t.Fatalf("thinking = %+v, want enabled/8192", got.Thinking)
	}
}

func TestCrossProtocolSanitizesMetadataAndTier(t *testing.T) {
	req := ir.Request{
		Model:       "claude-sonnet-5",
		MaxTokens:   100,
		Metadata:    map[string]string{"user_id": "u", "other": "x"},
		ServiceTier: "flex",
	}
	out, err := Codec{}.EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var got struct {
		Metadata    map[string]string `json:"metadata"`
		ServiceTier string            `json:"service_tier"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode encoded body: %v", err)
	}
	if len(got.Metadata) != 1 || got.Metadata["user_id"] != "u" {
		t.Errorf("metadata = %v, want only user_id", got.Metadata)
	}
	if got.ServiceTier != "" {
		t.Errorf("service_tier = %q, want dropped (Anthropic enum)", got.ServiceTier)
	}
}

// Thinking must leave the answer visible output and obey the documented
// enabled-thinking constraints (budget_tokens >= 1024 and < max_tokens;
// thinking tokens count toward max_tokens —
// platform.claude.com/docs/en/build-with-claude/extended-thinking, accessed
// 2026-12-28; anthropic-sdk-python ThinkingConfigEnabledParam). A budget that
// would leave less than the visible reserve is clamped; when no legal budget
// fits (max_tokens too small for 1024 thinking + 1024 visible), thinking is
// omitted instead of shrinking the answer to one token.
func TestMaxTokensDefaultAndBudgetClamp(t *testing.T) {
	out, err := Codec{}.EncodeRequest(ir.Request{Model: "claude-sonnet-5"})
	if err != nil {
		t.Fatalf("encode default: %v", err)
	}
	var got struct {
		MaxTokens int `json:"max_tokens"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode default: %v", err)
	}
	if got.MaxTokens != defaultMaxTokens {
		t.Errorf("max_tokens = %d, want %d", got.MaxTokens, defaultMaxTokens)
	}

	cases := []struct {
		name       string
		req        ir.Request
		wantBudget int
	}{
		{
			name:       "effort high on a 100-token budget omits thinking",
			req:        ir.Request{Model: "claude-sonnet-5", MaxTokens: 100, ReasoningEffort: "high"},
			wantBudget: 0,
		},
		{
			name:       "explicit budget clamped to leave visible output",
			req:        ir.Request{Model: "claude-sonnet-5", MaxTokens: 4096, Thinking: &ir.ThinkingConfig{Enabled: true, BudgetTokens: 10000}},
			wantBudget: 3072, // max_tokens - visible reserve
		},
		{
			name:       "effort low clamped at 2048 max_tokens",
			req:        ir.Request{Model: "claude-sonnet-5", MaxTokens: 2048, ReasoningEffort: "low"},
			wantBudget: 1024,
		},
		{
			name:       "budget that cannot hold the 1024 minimum omits thinking",
			req:        ir.Request{Model: "claude-sonnet-5", MaxTokens: 1500, Thinking: &ir.ThinkingConfig{Enabled: true, BudgetTokens: 1024}},
			wantBudget: 0,
		},
		{
			name:       "budget that already leaves visible output is untouched",
			req:        ir.Request{Model: "claude-sonnet-5", MaxTokens: 10000, ReasoningEffort: "high"},
			wantBudget: 8192,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := Codec{}.EncodeRequest(tc.req)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			var body struct {
				MaxTokens int `json:"max_tokens"`
				Thinking  *struct {
					Type         string `json:"type"`
					BudgetTokens int    `json:"budget_tokens"`
				} `json:"thinking"`
			}
			if err := json.Unmarshal(out, &body); err != nil {
				t.Fatalf("decode encoded body: %v", err)
			}
			gotBudget := 0
			if body.Thinking != nil {
				gotBudget = body.Thinking.BudgetTokens
			}
			if gotBudget != tc.wantBudget {
				t.Errorf("thinking budget = %d, want %d (body %s)", gotBudget, tc.wantBudget, out)
			}
			if gotBudget >= body.MaxTokens && gotBudget > 0 {
				t.Errorf("budget %d must be less than max_tokens %d", gotBudget, body.MaxTokens)
			}
		})
	}
}

// OpenAI's content_filter stop reason has no Anthropic wire value; the
// documented closest is refusal ("when streaming classifiers intervene to
// handle potential policy violations" — anthropic-sdk-python StopReason,
// accessed 2026-12-28), and non-streaming and streaming must agree.
func TestContentFilterStopReasonEncodesAsRefusal(t *testing.T) {
	out, err := Codec{}.EncodeResponse(ir.Response{
		ID: "msg_1", Model: "claude-sonnet-5", StopReason: ir.StopContentFilter,
	})
	if err != nil {
		t.Fatalf("encode response: %v", err)
	}
	var resp struct {
		StopReason string `json:"stop_reason"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.StopReason != "refusal" {
		t.Errorf("non-streaming stop_reason = %q, want refusal", resp.StopReason)
	}

	var buf strings.Builder
	enc := NewStreamEncoder(&buf)
	ctx := t.Context()
	if err := enc.Write(ctx, ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "msg_1", Model: "claude-sonnet-5"}}); err != nil {
		t.Fatalf("stream start: %v", err)
	}
	if err := enc.Write(ctx, ir.StreamEvent{Type: ir.MessageDelta,
		MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopContentFilter}}); err != nil {
		t.Fatalf("stream message_delta: %v", err)
	}
	if !strings.Contains(buf.String(), `"stop_reason":"refusal"`) {
		t.Errorf("stream wire missing refusal stop_reason: %s", buf.String())
	}
}

func jsonEqual(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}
