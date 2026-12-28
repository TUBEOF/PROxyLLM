package storage

import "strings"

// Input token cache scopes describe which cache buckets a provider wire's
// input token counter already includes. Verified against the official
// documentation (accessed 2026-12-28):
//   - Anthropic: total_input_tokens = cache_read_input_tokens +
//     cache_creation_input_tokens + input_tokens, so input_tokens excludes
//     both cache buckets
//     (https://platform.claude.com/docs/en/build-with-claude/prompt-caching).
//   - OpenAI Chat/Responses: ordinaryInputTokens = inputTokens -
//     cachedTokens - cacheWriteTokens, so input_tokens includes cached input
//     and cache writes (https://developers.openai.com/api/docs/guides/prompt-caching).
//     Only the Responses wire reports cache-write tokens; the Chat wire
//     reports cached reads only.
//   - Ollama: prompt_eval_count is the input tokens in the prompt and
//     prompt_eval_cached_count is the subset read from the cache;
//     prompt_eval_duration evaluates the uncached prompt tokens
//     (https://docs.ollama.com/api/usage), so prompt_eval_count includes
//     cached inputs and Ollama reports no cache-creation bucket.
const (
	InputCacheExclusive          = "exclusive"
	InputCacheInclusiveRead      = "inclusive_read"
	InputCacheInclusiveReadWrite = "inclusive_read_write"
)

// providerInputCacheScopes maps each chat provider type to its upstream
// wire's input-cache scope. A type outside this map cannot be normalized
// safely; the stored request scope stays NULL and the cost estimate is
// incomplete when cache tokens are present.
var providerInputCacheScopes = map[string]string{
	"anthropic":       InputCacheExclusive,
	"anthropic-oauth": InputCacheExclusive,
	"custom-openai":   InputCacheInclusiveRead,
	"ollama-cloud":    InputCacheInclusiveRead,
	"ollama-native":   InputCacheInclusiveRead,
	"codex-oauth":     InputCacheInclusiveReadWrite,
}

// InputCacheScopeForProvider returns the per-request cache scope for a
// provider type, or ok=false for an unknown wire family.
func InputCacheScopeForProvider(providerType string) (scope string, ok bool) {
	scope, ok = providerInputCacheScopes[providerType]
	return scope, ok
}

func sqlStringList(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = "'" + strings.ReplaceAll(v, "'", "''") + "'"
	}
	return strings.Join(quoted, ", ")
}

// inputCacheScopeSQL renders a SQL CASE expression mapping a provider type
// column onto the scope strings. It is generated from the same map
// InputCacheScopeForProvider uses so the write path and the legacy-row
// fallback cannot drift.
func inputCacheScopeSQL(providerTypeCol string) string {
	keys := make([]string, 0, len(providerInputCacheScopes))
	for k := range providerInputCacheScopes {
		keys = append(keys, k)
	}
	// Deterministic SQL text for stable query plans/tests.
	sortStrings(keys)
	var b strings.Builder
	b.WriteString("CASE")
	for _, k := range keys {
		b.WriteString(" WHEN ")
		b.WriteString(providerTypeCol)
		b.WriteString(" = ")
		b.WriteString(sqlStringList([]string{k}))
		b.WriteString(" THEN ")
		b.WriteString(sqlStringList([]string{providerInputCacheScopes[k]}))
	}
	b.WriteString(" ELSE NULL END")
	return b.String()
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
