package anthropic_test

import (
	"testing"

	anth "github.com/tubeof/proxyllm/internal/translate/anthropic"
)

// Presence flags: an explicit zero in Anthropic's required detail objects is
// a recorded zero; a counter absent from the usage object is unreported.
func TestUsagePresence_AnthropicDetails(t *testing.T) {
	t.Run("explicit zero detail objects", func(t *testing.T) {
		raw := `{"id":"m","type":"message","role":"assistant","model":"claude-sonnet-5","content":[],
			"stop_reason":"end_turn","usage":{
				"input_tokens":1,"output_tokens":1,
				"cache_creation_input_tokens":0,"cache_read_input_tokens":0,
				"output_tokens_details":{"thinking_tokens":0},
				"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0}}}`
		resp, err := anth.Codec{}.DecodeResponse([]byte(raw))
		if err != nil {
			t.Fatalf("DecodeResponse: %v", err)
		}
		u := resp.Usage
		if !u.CacheCreationReported || u.CacheCreationInputTokens != 0 {
			t.Errorf("cache creation reported=%v value=%d, want true/0", u.CacheCreationReported, u.CacheCreationInputTokens)
		}
		if !u.ReasoningTokensReported || u.ReasoningTokens != 0 {
			t.Errorf("reasoning reported=%v value=%d, want true/0", u.ReasoningTokensReported, u.ReasoningTokens)
		}
		if !u.WebSearchRequestsReported || !u.WebFetchRequestsReported ||
			u.WebSearchRequests != 0 || u.WebFetchRequests != 0 {
			t.Errorf("web reported=%v/%v values=%d/%d, want true/true 0/0",
				u.WebSearchRequestsReported, u.WebFetchRequestsReported, u.WebSearchRequests, u.WebFetchRequests)
		}
	})
	t.Run("omitted optional counters", func(t *testing.T) {
		raw := `{"id":"m","type":"message","role":"assistant","model":"claude-sonnet-5","content":[],
			"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
		resp, err := anth.Codec{}.DecodeResponse([]byte(raw))
		if err != nil {
			t.Fatalf("DecodeResponse: %v", err)
		}
		u := resp.Usage
		if u.CacheCreationReported || u.ReasoningTokensReported ||
			u.WebSearchRequestsReported || u.WebFetchRequestsReported {
			t.Errorf("omitted counters must not be reported: %+v", u)
		}
	})
}
