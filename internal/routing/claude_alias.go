package routing

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// ClaudeCompatibleID reports whether id contains "claude" or "anthropic",
// matched case-insensitively — the filter Claude Code applies to discovered
// gateway model IDs (code.claude.com/docs/en/llm-gateway-protocol, checked
// 2026-12-28, Claude Code 2.1.358).
func ClaudeCompatibleID(id string) bool {
	lower := strings.ToLower(id)
	return strings.Contains(lower, "claude") || strings.Contains(lower, "anthropic")
}

// claudeAliasSlug lowercases id and collapses every run of non-alphanumeric
// characters into a single hyphen, trimming the ends.
func claudeAliasSlug(id string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(id) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			dash = false
			continue
		}
		if b.Len() > 0 && !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// GeneratedClaudeAliases returns the generated alias → model ID map (ADR-023).
// Each model row without a Claude-compatible exact explicit alias gets
// "claude-" + the slug of its ID. Model rows are processed in ascending ID
// order; an ID that collides with a model row, an exact alias key or an
// earlier generated alias gets "-" plus the first 8 hex characters of
// SHA-256(model ID), extended through 12/16/32/64 characters if that still
// collides. The result is independent of input order and stable across
// restarts.
func GeneratedClaudeAliases(modelIDs []string, aliases map[string]string) map[string]string {
	ids := append([]string(nil), modelIDs...)
	sort.Strings(ids)

	used := make(map[string]bool, len(ids)+len(aliases))
	for _, id := range ids {
		if id != "" {
			used[id] = true
		}
	}
	for key := range aliases {
		if key != "" {
			used[key] = true
		}
	}
	hasClaudeAlias := make(map[string]bool)
	for key, target := range aliases {
		if !strings.Contains(key, "*") && ClaudeCompatibleID(key) && target != "" {
			hasClaudeAlias[target] = true
		}
	}

	out := make(map[string]string)
	for i, id := range ids {
		if id == "" || (i > 0 && id == ids[i-1]) {
			continue
		}
		if hasClaudeAlias[id] {
			continue
		}
		base := "claude-" + claudeAliasSlug(id)
		name := base
		if used[name] {
			sum := sha256.Sum256([]byte(id))
			hexSum := hex.EncodeToString(sum[:])
			for _, n := range []int{8, 12, 16, 32, 64} {
				cand := base + "-" + hexSum[:n]
				if !used[cand] {
					name = cand
					break
				}
				name = cand
			}
			if used[name] {
				for n := 2; ; n++ {
					cand := base + "-" + hexSum + "-" + strconv.Itoa(n)
					if !used[cand] {
						name = cand
						break
					}
				}
			}
		}
		out[name] = id
		used[name] = true
	}
	return out
}
