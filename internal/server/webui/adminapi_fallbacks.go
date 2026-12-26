package webui

// ADR-010 admin surface: capability fallback lists + model sync config and
// manual run. Validation lives at this write boundary; the storage reads
// degrade to safe defaults (never de-route on store noise).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/tubeof/proxyllm/internal/storage"
)

// capabilityFallbacksDTO is the wire shape of the three fallback lists
// (Routing page): vision = MODEL IDs (routing identities, automatic
// capabilities) tried by the executor after a real upstream
// capability gap; web_search / web_fetch = web_tool account IDs in pool
// order.
type capabilityFallbacksDTO struct {
	Vision    []string `json:"vision"`
	WebSearch []string `json:"web_search"`
	WebFetch  []string `json:"web_fetch"`
}

// getCapabilityFallbacks serves the stored lists (nil reads → empty
// arrays — the wire shape never carries nulls).
func (a *AdminAPI) getCapabilityFallbacks(w http.ResponseWriter, r *http.Request) {
	vision, err := a.store.GetVisionFallback(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	fallbacks, err := a.store.GetWebToolFallbacks(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, capabilityFallbacksDTO{
		Vision:    nonNil(vision),
		WebSearch: nonNil(fallbacks.Search),
		WebFetch:  nonNil(fallbacks.Fetch),
	})
}

// putCapabilityFallbacks validates and persists all three lists in one
// write. The web-tool lists are validated at the write boundary against
// web_tool-kind accounts (the storage layer is deliberately schema-blind);
// vision entries must be existing MODEL rows (automatic capabilities —
// the executor resolves each ID to provider + wire name at
// reload) — a typo must fail the save, never silently skip at route time.
func (a *AdminAPI) putCapabilityFallbacks(w http.ResponseWriter, r *http.Request) {
	var req capabilityFallbacksDTO
	if err := decodeBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}

	if err := a.validateVisionFallback(r.Context(), req.Vision); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.validateWebToolList(r.Context(), req.WebSearch); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.validateWebToolList(r.Context(), req.WebFetch); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := a.store.PutVisionFallback(r.Context(), req.Vision); err != nil {
		writeStoreError(w, err)
		return
	}
	if err := a.store.PutWebToolFallbacks(r.Context(), storage.WebToolFallbacks{
		Search: req.WebSearch,
		Fetch:  req.WebFetch,
	}); err != nil {
		writeStoreError(w, err)
		return
	}
	if a.reloadFallbacks != nil {
		a.reloadFallbacks()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// validateVisionFallback checks every entry against the models table
// (automatic capabilities): a vision fallback entry is a MODEL
// ID (routing identity), not a provider account or type — the fallback
// names which MODEL serves images when the chain's model rejected them.
// Web-tool accounts cannot own model rows, which refuses the kind by
// construction; a defensive type check keeps a hand-seeded odd row out.
func (a *AdminAPI) validateVisionFallback(ctx context.Context, list []string) error {
	if len(list) == 0 {
		return nil
	}
	for _, entry := range list {
		row, err := a.store.GetModel(ctx, entry)
		if err != nil {
			return errors.New("vision fallback entry " + entry + " is not a known model")
		}
		// Defensive: a model row on a web-tool account would route an
		// emulator backend into a chat fallback — refuse loudly.
		if p, err := a.store.GetProvider(ctx, row.ProviderID); err == nil {
			if desc, isType := providerTypeByID(p.Type); isType && desc.Kind == KindWebTool {
				return errors.New("vision fallback entry " + entry + " belongs to a web-tool provider, not a chat model")
			}
		}
	}
	return nil
}

// validateWebToolList checks that every entry is an existing account whose
// type is a web_tool kind (firecrawl accounts today) — the pool must only
// contain emulator backends.
func (a *AdminAPI) validateWebToolList(ctx context.Context, list []string) error {
	if len(list) == 0 {
		return nil
	}
	providers, err := a.store.ListProviders(ctx)
	if err != nil {
		return err
	}
	types := make(map[string]string, len(providers)) // id → type
	for _, p := range providers {
		types[p.ID] = p.Type
	}
	for _, entry := range list {
		typ, ok := types[entry]
		if !ok {
			return errors.New("web-tool fallback entry " + entry + " is not a known provider account")
		}
		desc, isType := providerTypeByID(typ)
		if !isType || desc.Kind != KindWebTool {
			return errors.New("web-tool fallback entry " + entry + " is not a web-tool account")
		}
	}
	return nil
}

// nonNil maps a nil slice to an empty one (wire shape: [] not null).
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ---------------------------------------------------------------------------
// Per-model fallbacks
// ---------------------------------------------------------------------------

// maxModelFallbackTargets caps one source model's list. A longer chain is
// an operator mistake, not a routing plan: each target is a full upstream
// round trip on the same request.
const maxModelFallbackTargets = 8

// modelFallbackDTO is the wire shape of one source model's ordered fallback
// list. GET without ?model answers {"fallbacks":[…]} of these.
type modelFallbackDTO struct {
	Model   string   `json:"model"`
	Targets []string `json:"targets"`
}

// getModelFallbacks serves one source's list when ?model= names it, or every
// saved list for the console.
func (a *AdminAPI) getModelFallbacks(w http.ResponseWriter, r *http.Request) {
	if source := r.URL.Query().Get("model"); source != "" {
		targets, err := a.store.GetModelFallbacks(r.Context(), source)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, modelFallbackDTO{Model: source, Targets: nonNil(targets)})
		return
	}
	groups, err := a.store.ListModelFallbacks(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	out := make([]modelFallbackDTO, 0, len(groups))
	for _, g := range groups {
		out = append(out, modelFallbackDTO{Model: g.Source, Targets: nonNil(g.Targets)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"fallbacks": out})
}

// putModelFallbacks validates and replaces one source model's list. The
// validation lives here, at the write boundary: a typo must fail the save,
// never silently skip at request time.
func (a *AdminAPI) putModelFallbacks(w http.ResponseWriter, r *http.Request) {
	var req modelFallbackDTO
	if err := decodeBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if err := a.validateModelFallbacks(r.Context(), req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.store.PutModelFallbacks(r.Context(), req.Model, req.Targets); err != nil {
		writeStoreError(w, err)
		return
	}
	if a.reloadModelFallbacks != nil {
		a.reloadModelFallbacks()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// modelFallbackMatchDTO is one source model and the same-name models on
// other providers that can serve as its fallbacks.
type modelFallbackMatchDTO struct {
	Model   string   `json:"model"`
	Targets []string `json:"targets"`
}

// getModelFallbackMatches serves the computed Matches list: for every model,
// the models carrying exactly the same wire name on another provider. The
// list is derived from the model rows on every read and never stored; only
// the operator's chosen directions live in model_fallbacks, so a saved link
// whose target disappears stays stored — it simply stops appearing here.
//
// A model is eligible when its account row is enabled, holds a credential
// and is no web-tool backend: an account that cannot dispatch is no
// fallback. Two accounts of one provider (one fixed type, or custom rows
// sharing a tag) are the same upstream, so they never suggest each other.
func (a *AdminAPI) getModelFallbackMatches(w http.ResponseWriter, r *http.Request) {
	models, err := a.store.ListModels(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	providers, err := a.store.ListProviders(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	accounts := make(map[string]storage.Provider, len(providers))
	for _, p := range providers {
		accounts[p.ID] = p
	}

	type candidate struct {
		model    storage.Model
		name     string
		provider string
	}
	eligible := make([]candidate, 0, len(models))
	for _, m := range models {
		p, ok := accounts[m.ProviderID]
		if !ok || !p.Enabled || !a.hasCredential(r, p.ID) {
			continue
		}
		if desc, known := providerTypeByID(p.Type); known && desc.Kind == KindWebTool {
			continue
		}
		name := m.Name
		if name == "" {
			// A pre-tag row keeps its wire name in the ID.
			if _, tail, found := strings.Cut(m.ID, "/"); found {
				name = tail
			} else {
				name = m.ID
			}
		}
		if name == "" {
			continue
		}
		eligible = append(eligible, candidate{model: m, name: name, provider: providerGroupKey(p)})
	}

	out := make([]modelFallbackMatchDTO, 0, len(eligible))
	for _, source := range eligible {
		targets := make([]string, 0, len(eligible))
		for _, target := range eligible {
			if target.model.ID != source.model.ID && target.name == source.name && target.provider != source.provider {
				targets = append(targets, target.model.ID)
			}
		}
		if len(targets) > 0 {
			out = append(out, modelFallbackMatchDTO{Model: source.model.ID, Targets: targets})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"matches": out})
}

// providerGroupKey names the provider an account row belongs to: the fixed
// type (one provider per type), or the tag custom-openai rows share. A
// custom row without a tag is its own provider — the console's own grouping.
func providerGroupKey(p storage.Provider) string {
	if p.Type == ProviderTypeCustomOpenAI {
		if tag := providerConfigOf(p).Tag; tag != "" {
			return "custom:" + tag
		}
		return "account:" + p.ID
	}
	return "type:" + p.Type
}

// validateModelFallbacks enforces the list's invariants: a known source,
// at most maxModelFallbackTargets known targets, no self-reference, and
// every target on a different provider than the source. "Provider" is the
// console's grouping — one fixed type, or custom rows sharing a tag — since
// two accounts of one provider are the same upstream failing again.
func (a *AdminAPI) validateModelFallbacks(ctx context.Context, req modelFallbackDTO) error {
	if req.Model == "" {
		return errors.New("model is required")
	}
	source, err := a.store.GetModel(ctx, req.Model)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return errors.New("model " + req.Model + " is not a known model")
		}
		return err
	}
	sourceProvider, err := a.store.GetProvider(ctx, source.ProviderID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return errors.New("model " + req.Model + " has no provider account")
		}
		return err
	}
	sourceGroup := providerGroupKey(*sourceProvider)
	if len(req.Targets) > maxModelFallbackTargets {
		return fmt.Errorf("at most %d fallback targets are allowed", maxModelFallbackTargets)
	}
	for _, target := range req.Targets {
		if target == req.Model {
			return errors.New("target model " + target + " is the source model")
		}
		row, err := a.store.GetModel(ctx, target)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return errors.New("target model " + target + " is not a known model")
			}
			return err
		}
		provider, err := a.store.GetProvider(ctx, row.ProviderID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return errors.New("target model " + target + " has no provider account")
			}
			return err
		}
		if providerGroupKey(*provider) == sourceGroup {
			return errors.New("target model " + target + " belongs to the same provider as " + req.Model)
		}
	}
	return nil
}

// modelSyncDTO is the wire shape of the sync config + last-run state.
type modelSyncDTO struct {
	Enabled       bool                   `json:"enabled"`
	IntervalHours int                    `json:"interval_hours"`
	LastRun       storage.ModelSyncState `json:"last_run"`
}

func (a *AdminAPI) getModelSync(w http.ResponseWriter, r *http.Request) {
	enabled, err := a.store.GetModelSyncEnabled(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	hours, err := a.store.GetModelSyncIntervalHours(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	state, err := a.store.GetModelSyncState(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, modelSyncDTO{
		Enabled:       enabled,
		IntervalHours: hours,
		LastRun:       state,
	})
}

// putModelSync persists the toggle + cadence and relies on the scheduler's
// per-tick re-read for the changes to take effect without restart.
func (a *AdminAPI) putModelSync(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled       *bool `json:"enabled"`
		IntervalHours *int  `json:"interval_hours"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if req.Enabled != nil {
		if err := a.store.SetModelSyncEnabled(r.Context(), *req.Enabled); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	if req.IntervalHours != nil {
		if err := a.store.SetModelSyncIntervalHours(r.Context(), *req.IntervalHours); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// runModelSync triggers one synchronous sync pass (the WebUI "Sync now"
// button). Unwired sync (no master key / test harness) → uniform 404, the
// admin-gate's degrade contract.
func (a *AdminAPI) runModelSync(w http.ResponseWriter, r *http.Request) {
	if a.syncNow == nil {
		writeError(w, http.StatusNotFound, "model sync is not wired")
		return
	}
	state, err := a.syncNow(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"last_run": state})
}
