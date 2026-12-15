package webui

// A provider's additional names: alternative model-ID prefixes that route
// exactly like the provider's main tag. A fixed type keeps them in its
// shared type settings, a custom provider in its own row config; both write
// paths share one validator so the two surfaces refuse alike. Saving a list
// reloads the settings hook, which rebuilds the router's live tag-alias map
// (server.loadTagAliases) — no restart.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/storage"
)

// withTagNames returns raw with its "tag_names" field set to names, or the
// field removed when names is empty. Used to preserve the list across a
// settings save that does not carry it.
func withTagNames(raw json.RawMessage, names []string) (json.RawMessage, error) {
	blob := map[string]json.RawMessage{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &blob); err != nil {
			return nil, err
		}
		if blob == nil {
			blob = map[string]json.RawMessage{}
		}
	}
	if len(names) == 0 {
		delete(blob, "tag_names")
	} else {
		enc, err := json.Marshal(names)
		if err != nil {
			return nil, err
		}
		blob["tag_names"] = enc
	}
	return json.Marshal(blob)
}

// customRowTag is a custom provider row's effective model-identity prefix:
// the tag in its config, or the type's fixed tag for a legacy row without
// one (the same fallback the model sync applies).
func customRowTag(row storage.Provider, cfg ProviderConfig) string {
	if cfg.Tag != "" {
		return cfg.Tag
	}
	tag, _ := provider.FixedTag(row.Type)
	return tag
}

// takenTagNames collects every prefix and additional name already in use,
// except the addressed provider's own additional names (a re-save of its own
// list is not a collision). Its main prefix stays in the set: a further name
// may equal no provider's prefix, its own included.
func (a *AdminAPI) takenTagNames(ctx context.Context, ownMainTag string) (map[string]string, error) {
	taken := map[string]string{}
	for _, tag := range provider.FixedTags() {
		taken[tag] = "the " + tag + " provider prefix"
	}
	settings, err := a.store.GetProviderTypeSettings(ctx)
	if err != nil {
		return nil, err
	}
	for typ, blob := range settings {
		main, ok := provider.FixedTag(typ)
		if !ok || main == ownMainTag || len(blob) == 0 {
			continue
		}
		var cfg struct {
			TagNames []string `json:"tag_names"`
		}
		if json.Unmarshal(blob, &cfg) != nil {
			continue
		}
		for _, name := range cfg.TagNames {
			taken[name] = "another provider's additional name"
		}
	}
	rows, err := a.store.ListProvidersByProviderType(ctx, ProviderTypeCustomOpenAI)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		cfg := providerConfigOf(row)
		main := customRowTag(row, cfg)
		taken[main] = "another provider's prefix"
		if main == ownMainTag {
			continue
		}
		for _, name := range cfg.TagNames {
			taken[name] = "another provider's additional name"
		}
	}
	return taken, nil
}

// putProviderTagNames is the shared write path behind both tag-names routes:
// it validates the list (shape, cap, uniqueness) and the collisions, then
// hands it to persist. mainTag is the provider's own prefix.
func (a *AdminAPI) putProviderTagNames(w http.ResponseWriter, r *http.Request, mainTag string, persist func(context.Context, []string) error) {
	var req struct {
		TagNames []string `json:"tag_names"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if err := checkTagNames(req.TagNames); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	taken, err := a.takenTagNames(r.Context(), mainTag)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	for _, name := range req.TagNames {
		if where, ok := taken[name]; ok {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("additional name %q is already used by %s", name, where))
			return
		}
	}
	if err := persist(r.Context(), req.TagNames); err != nil {
		writeStoreError(w, err)
		return
	}
	// The router's live tag-alias map is rebuilt by the settings hook — the
	// next request already resolves the new names.
	if a.reloadSettings != nil {
		a.reloadSettings()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tag_names": req.TagNames})
}

// putProviderTypeTagNames persists a fixed type's additional names in its
// shared type settings.
func (a *AdminAPI) putProviderTypeTagNames(w http.ResponseWriter, r *http.Request) {
	typ := r.PathValue("type")
	mainTag, ok := provider.FixedTag(typ)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown provider type")
		return
	}
	a.putProviderTagNames(w, r, mainTag, func(ctx context.Context, names []string) error {
		settings, err := a.store.GetProviderTypeSettings(ctx)
		if err != nil {
			return err
		}
		updated, err := withTagNames(settings[typ], names)
		if err != nil {
			return fmt.Errorf("provider type settings: %w", err)
		}
		settings[typ] = updated
		return a.store.PutProviderTypeSettings(ctx, settings)
	})
}

// putCustomProviderTagNames persists a custom provider's additional names in
// every row of its group, so all keys agree on the model identity.
func (a *AdminAPI) putCustomProviderTagNames(w http.ResponseWriter, r *http.Request) {
	row, err := a.customProviderRow(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	group, err := a.customProviderGroup(r.Context(), row)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	a.putProviderTagNames(w, r, customRowTag(row, providerConfigOf(row)), func(ctx context.Context, names []string) error {
		for _, member := range group {
			raw, err := withTagNames(member.Config, names)
			if err != nil {
				return fmt.Errorf("provider %s config: %w", member.ID, err)
			}
			if err := a.store.PutProvider(ctx, storage.Provider{
				ID: member.ID, Type: member.Type, Name: member.Name, Config: raw,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}
