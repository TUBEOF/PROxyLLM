package routing

import (
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// Presence flags survive cross-round usage aggregation and terminal-usage
// merging: explicit zeros stay reported, omitted counters stay absent, and a
// reported terminal zero overrides the Start value.
func TestUsageMergePreservesPresence(t *testing.T) {
	t.Run("addUsage ors flags and keeps explicit zeros", func(t *testing.T) {
		a := ir.Usage{
			ReasoningTokensReported:   true,
			WebSearchRequestsReported: true,
		}
		b := ir.Usage{
			CacheCreationReported:    true,
			WebFetchRequestsReported: true,
		}
		got := addUsage(a, b)
		if !got.ReasoningTokensReported || !got.WebSearchRequestsReported ||
			!got.CacheCreationReported || !got.WebFetchRequestsReported {
			t.Errorf("presence flags lost across addUsage: %+v", got)
		}
		if got.ReasoningTokens+got.CacheCreationInputTokens+got.WebSearchRequests+got.WebFetchRequests != 0 {
			t.Errorf("explicit-zero values changed: %+v", got)
		}
	})

	t.Run("mergeUsage terminal reported zero wins", func(t *testing.T) {
		base := ir.Usage{
			CacheCreationInputTokens: 9, CacheCreationReported: true,
			ReasoningTokens: 7, ReasoningTokensReported: true,
		}
		terminal := ir.Usage{
			CacheCreationInputTokens: 0, CacheCreationReported: true,
			ReasoningTokens: 0, ReasoningTokensReported: true,
			WebSearchRequests: 0, WebSearchRequestsReported: true,
			WebFetchRequests: 0, WebFetchRequestsReported: true,
		}
		got := mergeUsage(base, terminal)
		if got.CacheCreationInputTokens != 0 || !got.CacheCreationReported {
			t.Errorf("cache creation = %d reported=%v, want reported terminal 0", got.CacheCreationInputTokens, got.CacheCreationReported)
		}
		if got.ReasoningTokens != 0 || !got.ReasoningTokensReported {
			t.Errorf("reasoning = %d reported=%v, want reported terminal 0", got.ReasoningTokens, got.ReasoningTokensReported)
		}
		if !got.WebSearchRequestsReported || !got.WebFetchRequestsReported {
			t.Errorf("terminal web-tool zeros lost presence: %+v", got)
		}
	})

	t.Run("mergeUsage keeps start presence when terminal omits", func(t *testing.T) {
		base := ir.Usage{
			CacheCreationInputTokens: 0, CacheCreationReported: true,
			ReasoningTokens: 0, ReasoningTokensReported: true,
		}
		got := mergeUsage(base, ir.Usage{})
		if !got.CacheCreationReported || !got.ReasoningTokensReported {
			t.Errorf("start presence lost when terminal omits: %+v", got)
		}
	})

	t.Run("addUsage marks non-zero counters reported", func(t *testing.T) {
		got := addUsage(ir.Usage{}, ir.Usage{WebSearchRequests: 2})
		if !got.WebSearchRequestsReported || got.WebSearchRequests != 2 {
			t.Errorf("non-zero added counter not reported: %+v", got)
		}
	})
}
