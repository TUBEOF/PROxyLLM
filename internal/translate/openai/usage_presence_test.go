package openai_test

import (
	"strings"
	"testing"

	oa "github.com/tubeof/proxyllm/internal/translate/openai"
	"github.com/tubeof/proxyllm/internal/translate/testutil"
)

// Presence flags: explicit-zero optional counters from Chat/Responses wire
// objects are recorded zeros; omitted counters remain unreported.
func TestUsagePresence_ChatAndResponses(t *testing.T) {
	t.Run("chat explicit zero reasoning", func(t *testing.T) {
		raw := `{"id":"c","object":"chat.completion","created":1,"model":"gpt-5",
			"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2,
				"completion_tokens_details":{"reasoning_tokens":0}}}`
		resp, err := oa.Codec{}.DecodeResponse([]byte(raw))
		if err != nil {
			t.Fatalf("DecodeResponse: %v", err)
		}
		if !resp.Usage.ReasoningTokensReported || resp.Usage.ReasoningTokens != 0 {
			t.Errorf("reasoning reported=%v value=%d, want true/0", resp.Usage.ReasoningTokensReported, resp.Usage.ReasoningTokens)
		}
		if resp.Usage.CacheCreationReported || resp.Usage.WebSearchRequestsReported || resp.Usage.WebFetchRequestsReported {
			t.Errorf("chat wire reports no cache creation/web tools: %+v", resp.Usage)
		}
	})
	t.Run("chat omitted reasoning", func(t *testing.T) {
		raw := `{"id":"c","object":"chat.completion","created":1,"model":"gpt-5",
			"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
		resp, err := oa.Codec{}.DecodeResponse([]byte(raw))
		if err != nil {
			t.Fatalf("DecodeResponse: %v", err)
		}
		if resp.Usage.ReasoningTokensReported {
			t.Error("omitted reasoning_tokens must not be reported")
		}
	})
	base := string(testutil.LoadGolden(t, "openai/responses-response.json"))
	const detailsLine = `"output_tokens_details": { "reasoning_tokens": 0 },`
	if !strings.Contains(base, detailsLine) {
		t.Fatalf("responses fixture anchor missing: %s", detailsLine)
	}
	t.Run("responses explicit zero details", func(t *testing.T) {
		raw := strings.Replace(base, detailsLine,
			`"input_tokens_details": { "cached_tokens": 0, "cache_write_tokens": 0 },`+"\n    "+detailsLine, 1)
		resp, err := oa.ResponsesCodec{}.DecodeResponse([]byte(raw))
		if err != nil {
			t.Fatalf("DecodeResponse: %v", err)
		}
		if !resp.Usage.CacheCreationReported || resp.Usage.CacheCreationInputTokens != 0 {
			t.Errorf("cache write reported=%v value=%d, want true/0", resp.Usage.CacheCreationReported, resp.Usage.CacheCreationInputTokens)
		}
		if !resp.Usage.ReasoningTokensReported || resp.Usage.ReasoningTokens != 0 {
			t.Errorf("reasoning reported=%v value=%d, want true/0", resp.Usage.ReasoningTokensReported, resp.Usage.ReasoningTokens)
		}
	})
	t.Run("responses omitted details", func(t *testing.T) {
		raw := strings.Replace(base, detailsLine, "", 1)
		resp, err := oa.ResponsesCodec{}.DecodeResponse([]byte(raw))
		if err != nil {
			t.Fatalf("DecodeResponse: %v", err)
		}
		if resp.Usage.CacheCreationReported || resp.Usage.ReasoningTokensReported {
			t.Errorf("omitted detail objects must not be reported: %+v", resp.Usage)
		}
	})
}
