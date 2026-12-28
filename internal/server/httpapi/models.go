package httpapi

// GET /v1/models: one path, two shapes.
// Without the anthropic-version header (and outside the Claude Code view) the
// OpenAI list shape answers ({"object":"list","data":[...]}); with the header
// or the Claude Code User-Agent, the Anthropic discovery shape
// ({"data":[...],"first_id":..,"has_more":false,"last_id":..}) — the
// gateway model discovery Claude Code opts into. Entries are ordered by id
// ASC, which fixes first_id/last_id.
//
// The Claude Code view also lists configured Claude-compatible aliases and
// the generated aliases (ADR-023); other clients see the native catalog
// unless the operator turns claude_aliases_all_clients on.

import (
	"encoding/json"
	"net/http"
)

// anthropicVersionHeader switches the model-list shape.
const anthropicVersionHeader = "anthropic-version"

// handleModels serves GET /v1/models in the surface-appropriate shape.
func (a *api) handleModels(w http.ResponseWriter, r *http.Request) {
	models, err := a.store.ListModels(r.Context())
	if err != nil {
		// Honest empty beat a broken list: the store owns the truth.
		models = nil
	}

	claudeCode := isClaudeCodeRequest(r)
	anthropicShape := r.Header.Get(anthropicVersionHeader) != "" || claudeCode
	includeAliases := claudeCode || a.claudeAliasesAllClients(r.Context())
	entries := a.catalogEntries(models, includeAliases)

	if anthropicShape {
		a.writeAnthropicModels(w, entries)
		return
	}
	a.writeOpenAIModels(w, entries)
}

// writeOpenAIModels emits the OpenAI list shape: {"object":"list","data":[...]}.
// data is never null (the empty store answers an honest empty array).
func (a *api) writeOpenAIModels(w http.ResponseWriter, entries []catalogEntry) {
	type modelEntry struct {
		ID     string `json:"id"`
		Object string `json:"object"`
		Owned  string `json:"owned_by"`
	}
	out := make([]modelEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, modelEntry{ID: e.ID, Object: "model", Owned: e.Model.ProviderID})
	}
	writeJSON(w, openAIErrorWriter(), http.StatusOK, struct {
		Object string       `json:"object"`
		Data   []modelEntry `json:"data"`
	}{Object: "list", Data: out})
}

// writeAnthropicModels emits the Anthropic discovery shape: data entries with
// id/type/display_name/description plus the first_id/has_more/last_id
// envelope.
func (a *api) writeAnthropicModels(w http.ResponseWriter, entries []catalogEntry) {
	type modelEntry struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		// DisplayName/Description are the Claude Code gateway discovery
		// fields (ADR-023).
		DisplayName string `json:"display_name"`
		Description string `json:"description"`
	}
	out := make([]modelEntry, 0, len(entries))
	firstID, lastID := "", ""
	for _, e := range entries {
		out = append(out, modelEntry{
			ID: e.ID, Type: "model", DisplayName: e.DisplayName, Description: e.Description,
		})
		if firstID == "" {
			firstID = e.ID
		}
		lastID = e.ID
	}
	writeJSON(w, anthropicErrorWriter(), http.StatusOK, struct {
		Data    []modelEntry `json:"data"`
		FirstID string       `json:"first_id"`
		HasMore bool         `json:"has_more"`
		LastID  string       `json:"last_id"`
	}{Data: out, FirstID: firstID, HasMore: false, LastID: lastID})
}

// writeJSON renders one JSON response body. ew is the surface-appropriate
// error emitter: a marshal failure must answer in the shape the requested
// surface speaks, not a hardcoded OpenAI body (review m4).
func writeJSON(w http.ResponseWriter, ew errorWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		ew.write(w, http.StatusInternalServerError, errTypeUpstream, "encoding failed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
