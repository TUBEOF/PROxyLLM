package httpapi

// Shared model-catalog entry assembly for GET /v1/models and the Codex
// catalog (ADR-023): native model rows plus, when requested, configured
// Claude-compatible aliases and the generated aliases from the router.

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/storage"
)

// settingKeyClaudeAliasesAllClients turns the extra Claude-compatible alias
// entries on for every client. "1" enables; missing or any other value keeps
// the default off.
const settingKeyClaudeAliasesAllClients = "claude_aliases_all_clients"

func (a *api) claudeAliasesAllClients(ctx context.Context) bool {
	if a.store == nil {
		return false
	}
	v, ok, err := a.store.GetConfigValue(ctx, settingKeyClaudeAliasesAllClients)
	if err != nil || !ok {
		return false
	}
	return strings.TrimSpace(v) == "1"
}

// isClaudeCodeRequest detects the Claude Code view from the captured
// discovery client signal: User-Agent claude-code/<version>. When a client
// sends no User-Agent, the anthropic-version header is the documented header
// fallback.
func isClaudeCodeRequest(r *http.Request) bool {
	ua := strings.TrimSpace(r.Header.Get("User-Agent"))
	if ua != "" {
		return strings.HasPrefix(strings.ToLower(ua), "claude-code/")
	}
	return r.Header.Get(anthropicVersionHeader) != ""
}

type catalogEntry struct {
	ID          string
	DisplayName string
	Description string
	// Model is the row the entry names or aliases: its provider owns the
	// entry and its capabilities/window describe it.
	Model storage.Model
}

func nativeCatalogEntry(m storage.Model) catalogEntry {
	display := m.Name
	if display == "" {
		display = m.ID
	}
	return catalogEntry{
		ID:          m.ID,
		DisplayName: display,
		Description: "Model " + m.ID + " on provider " + m.ProviderID,
		Model:       m,
	}
}

func aliasCatalogEntry(alias string, target storage.Model, generated bool) catalogEntry {
	display := target.Name
	if display == "" {
		display = target.ID
	}
	kind := "alias"
	if generated {
		kind = "generated Claude alias"
	}
	return catalogEntry{
		ID:          alias,
		DisplayName: display + " (" + alias + ")",
		Description: "Model " + target.ID + " on provider " + target.ProviderID + " (" + kind + " " + alias + ")",
		Model:       target,
	}
}

// catalogEntries returns the entries ordered by ID ascending. includeAliases
// adds the configured Claude-compatible exact aliases and the router's
// generated aliases when their target row is routable.
func (a *api) catalogEntries(models []storage.Model, includeAliases bool) []catalogEntry {
	byID := make(map[string]storage.Model, len(models))
	entries := make(map[string]catalogEntry, len(models))
	for _, m := range models {
		byID[m.ID] = m
		entries[m.ID] = nativeCatalogEntry(m)
	}
	if includeAliases && a.router != nil {
		for alias, target := range a.router.Aliases() {
			if strings.Contains(alias, "*") || !routing.ClaudeCompatibleID(alias) {
				continue
			}
			m, ok := byID[target]
			if !ok || !a.router.ModelRoutable(m.ID, m.ProviderID) {
				continue
			}
			entries[alias] = aliasCatalogEntry(alias, m, false)
		}
		for alias, target := range a.router.GeneratedClaudeAliases() {
			m, ok := byID[target]
			if !ok || !a.router.ModelRoutable(m.ID, m.ProviderID) {
				continue
			}
			if _, exists := entries[alias]; exists {
				continue
			}
			entries[alias] = aliasCatalogEntry(alias, m, true)
		}
	}

	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]catalogEntry, 0, len(ids))
	for _, id := range ids {
		out = append(out, entries[id])
	}
	return out
}
