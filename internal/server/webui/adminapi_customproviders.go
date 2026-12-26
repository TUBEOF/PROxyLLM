package webui

// Custom providers: an OpenAI-compatible endpoint is a provider of its own.
// One providers row carries the endpoint, tag, logo and capability pins in
// its own config; further keys are further rows sharing the tag, each with
// its credential in the encrypted token store. Nothing here reads or writes
// the shared provider_type_settings blob — the endpoint belongs to the
// provider, not to the shared `custom-openai` type.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/storage"
)

// customProviderSettings is the editable shape the console form renders.
type customProviderSettings struct {
	Endpoint     string          `json:"endpoint"`
	Tag          string          `json:"tag"`
	TagNames     []string        `json:"tag_names"`
	Logo         string          `json:"logo"`
	LogoImage    string          `json:"logo_image"`
	Capabilities map[string]bool `json:"capabilities"`
}

// customProviderRequest is the create/edit body. APIKey is optional: a
// keyless endpoint is a legal routing state (local auth-free servers).
type customProviderRequest struct {
	Name         string          `json:"name"`
	Endpoint     string          `json:"endpoint"`
	APIKey       string          `json:"api_key"`
	Tag          string          `json:"tag"`
	Logo         string          `json:"logo"`
	Capabilities map[string]bool `json:"capabilities"`
}

// buildConfig turns the form body into the row's own config blob and its
// validated shape. An empty tag is derived from the name; the write-path
// validator applies the same URL shape and private-address guard every
// provider write uses.
func (req customProviderRequest) buildConfig(name string) (json.RawMessage, ProviderConfig, error) {
	tag := strings.TrimSpace(req.Tag)
	if tag == "" {
		tag = slugTag(name)
	}
	blob := map[string]any{
		"base_url": strings.TrimSpace(req.Endpoint),
		"tag":      tag,
	}
	if logo := strings.TrimSpace(req.Logo); logo != "" {
		blob["logo"] = logo
	}
	if len(req.Capabilities) > 0 {
		blob["capabilities"] = req.Capabilities
	}
	raw, err := json.Marshal(blob)
	if err != nil {
		return nil, ProviderConfig{}, err
	}
	cfg, err := ParseProviderConfig(ProviderTypeCustomOpenAI, raw)
	if err != nil {
		return nil, ProviderConfig{}, err
	}
	return raw, cfg, nil
}

// slugTag derives the provider tag from its name: lowercase letters, digits
// and hyphens, the shape model-identity tags are built from.
func slugTag(name string) string {
	var b strings.Builder
	dash := true
	for _, r := range strings.ToLower(name) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			dash = false
		case !dash:
			b.WriteByte('-')
			dash = true
		}
	}
	tag := strings.Trim(b.String(), "-")
	if len(tag) > 64 {
		tag = strings.Trim(tag[:64], "-")
	}
	if tag == "" {
		return "custom"
	}
	return tag
}

// providerConfigOf parses a stored row's own config without the DNS-touching
// guard. A row that does not parse contributes an empty shape; it was
// validated when it was written.
func providerConfigOf(row storage.Provider) ProviderConfig {
	cfg, err := ParseProviderConfigStatic(row.Type, row.Config)
	if err != nil {
		return ProviderConfig{}
	}
	return cfg
}

// customProviderRow loads one custom provider row. A non-custom row is a
// 404: this surface manages custom endpoints only.
func (a *AdminAPI) customProviderRow(ctx context.Context, id string) (storage.Provider, error) {
	row, err := a.store.GetProvider(ctx, id)
	if err != nil {
		return storage.Provider{}, err
	}
	if row.Type != ProviderTypeCustomOpenAI {
		return storage.Provider{}, storage.ErrNotFound
	}
	return *row, nil
}

// customProviderGroup returns the rows that belong to the same provider:
// custom-openai rows sharing the row's tag, id-ascending (the first row is
// the group's display row). A row without a tag is its own group.
func (a *AdminAPI) customProviderGroup(ctx context.Context, row storage.Provider) ([]storage.Provider, error) {
	rows, err := a.store.ListProvidersByProviderType(ctx, ProviderTypeCustomOpenAI)
	if err != nil {
		return nil, err
	}
	tag := providerConfigOf(row).Tag
	out := make([]storage.Provider, 0, len(rows))
	for _, candidate := range rows {
		if tag != "" {
			if providerConfigOf(candidate).Tag == tag {
				out = append(out, candidate)
			}
		} else if candidate.ID == row.ID {
			out = append(out, candidate)
		}
	}
	if len(out) == 0 {
		out = append(out, row)
	}
	return out, nil
}

// customSettings reads the editable settings of a provider row. A row whose
// own config has no endpoint displays the shared type settings endpoint; the
// next save writes it into the row's own config.
func (a *AdminAPI) customSettings(ctx context.Context, row storage.Provider) customProviderSettings {
	cfg := providerConfigOf(row)
	settings := customProviderSettings{
		Endpoint:  cfg.BaseURL,
		Tag:       cfg.Tag,
		TagNames:  cfg.TagNames,
		Logo:      cfg.Logo,
		LogoImage: cfg.LogoImage,
	}
	if settings.Endpoint == "" {
		if typeSettings, err := a.store.GetProviderTypeSettings(ctx); err == nil {
			if shared, err := ParseProviderConfigStatic(ProviderTypeCustomOpenAI, typeSettings[ProviderTypeCustomOpenAI]); err == nil {
				settings.Endpoint = shared.BaseURL
			}
		}
	}
	if settings.Tag == "" {
		settings.Tag = slugTag(row.Name)
	}
	// The effective pins: the custom-openai baseline (streaming, tools)
	// overridden by the stored explicit values — the same resolution the
	// provider construction applies.
	effective := map[string]bool{"streaming": true, "tools": true}
	for name, on := range cfg.Capabilities {
		effective[name] = on
	}
	settings.Capabilities = effective
	return settings
}

// ensureCustomTagFree reserves a tag for one provider group. A tag is a
// model-identity namespace: the fixed provider types own theirs for good, two
// custom groups sharing a tag would merge into one card and collide their
// model IDs, and a tag equal to another provider's additional name would
// shadow that spelling.
func (a *AdminAPI) ensureCustomTagFree(ctx context.Context, tag string, exempt map[string]bool) error {
	if tag == "" {
		return nil
	}
	if _, fixed := provider.FixedTag(tag); fixed {
		return fmt.Errorf("tag %q is reserved by the %s provider type", tag, tag)
	}
	if err := a.ensureTagNameFree(ctx, tag, exempt); err != nil {
		return err
	}
	rows, err := a.store.ListProvidersByProviderType(ctx, ProviderTypeCustomOpenAI)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if exempt[row.ID] {
			continue
		}
		if providerConfigOf(row).Tag == tag {
			return fmt.Errorf("tag %q is already used by another custom provider", tag)
		}
	}
	return nil
}

// ensureTagNameFree refuses a tag that another provider already answers to as
// an additional name: prefix and name would spell different model identities.
// The addressed provider's own names (its exempt rows) stay allowed; its main
// tag is the caller's concern.
func (a *AdminAPI) ensureTagNameFree(ctx context.Context, tag string, exempt map[string]bool) error {
	settings, err := a.store.GetProviderTypeSettings(ctx)
	if err != nil {
		return err
	}
	for typ, blob := range settings {
		var cfg struct {
			TagNames []string `json:"tag_names"`
		}
		if len(blob) == 0 || json.Unmarshal(blob, &cfg) != nil {
			continue
		}
		for _, name := range cfg.TagNames {
			if name == tag {
				return fmt.Errorf("tag %q is already used as an additional name by the %s provider type", tag, typ)
			}
		}
	}
	rows, err := a.store.ListProvidersByProviderType(ctx, ProviderTypeCustomOpenAI)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if exempt[row.ID] {
			continue
		}
		for _, name := range providerConfigOf(row).TagNames {
			if name == tag {
				return fmt.Errorf("tag %q is already used as an additional name by another custom provider", tag)
			}
		}
	}
	return nil
}

// postCustomProvider creates a custom provider: one row with its own
// endpoint and, optionally, its first key.
func (a *AdminAPI) postCustomProvider(w http.ResponseWriter, r *http.Request) {
	var req customProviderRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	raw, cfg, err := req.buildConfig(name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.ensureCustomTagFree(r.Context(), cfg.Tag, nil); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	id := newAccountID()
	// The tag-vs-other-custom-providers check and the insert are one
	// transactional step (PutProviderTagExclusive): two parallel creates
	// with the same tag land exactly one row, the loser gets ErrConflict.
	if err := a.store.PutProviderTagExclusive(r.Context(), storage.Provider{
		ID: id, Type: ProviderTypeCustomOpenAI, Name: name, Config: raw,
	}, nil); err != nil {
		if errors.Is(err, storage.ErrConflict) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeStoreError(w, err)
		return
	}
	if req.APIKey != "" {
		if err := a.store.PutProviderTokens(r.Context(), storage.ProviderToken{
			ProviderID: id, Kind: "access_token", Secret: []byte(req.APIKey),
		}); err != nil {
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	if a.reloadProviders != nil {
		a.reloadProviders()
	}
	writeJSON(w, http.StatusOK, map[string]any{"provider": providerDTO{
		ID: id, Type: ProviderTypeCustomOpenAI, Name: name, Config: raw, Enabled: true,
	}})
}

// getCustomProvider serves the provider page: the group's display row, its
// editable settings, and every key in the group.
func (a *AdminAPI) getCustomProvider(w http.ResponseWriter, r *http.Request) {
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
	head := group[0]
	accounts := make([]accountDTO, 0, len(group))
	for _, member := range group {
		accounts = append(accounts, accountDTO{
			ID:            member.ID,
			Type:          member.Type,
			Name:          member.Name,
			HasCredential: a.hasCredential(r, member.ID),
			Enabled:       member.Enabled,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"provider": providerDTO{
			ID: head.ID, Type: head.Type, Name: head.Name, Config: head.Config, Enabled: head.Enabled,
		},
		"settings": a.customSettings(r.Context(), head),
		"accounts": accounts,
	})
}

// putCustomProvider updates the group's settings. The config change applies
// to every key in the group, so all of them keep speaking the same endpoint
// and capability set; the addressed row's name is the provider's display
// name. The tag is fixed at creation — a request that changes it is refused.
func (a *AdminAPI) putCustomProvider(w http.ResponseWriter, r *http.Request) {
	row, err := a.customProviderRow(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var req customProviderRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	// The tag is the model identity the provider's rows already import
	// under: renaming it would orphan them, so an edit keeps the stored tag.
	currentTag := providerConfigOf(row).Tag
	if currentTag == "" {
		currentTag = slugTag(row.Name)
	}
	if requested := strings.TrimSpace(req.Tag); requested != "" && requested != currentTag {
		writeError(w, http.StatusBadRequest, "tag cannot be changed after the provider is created")
		return
	}
	req.Tag = currentTag
	raw, cfg, err := req.buildConfig(name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Additional names have their own route: keep the stored list across a
	// settings save, which rebuilds the blob without it.
	if names := providerConfigOf(row).TagNames; len(names) > 0 {
		if raw, err = withTagNames(raw, names); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	// The uploaded logo is managed by its own route too: a settings save
	// keeps the stored image.
	if image := providerConfigOf(row).LogoImage; image != "" {
		if raw, err = withLogoImage(raw, image); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	group, err := a.customProviderGroup(r.Context(), row)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	exempt := make(map[string]bool, len(group))
	for _, member := range group {
		exempt[member.ID] = true
	}
	if err := a.ensureCustomTagFree(r.Context(), cfg.Tag, exempt); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, member := range group {
		memberName := member.Name
		if member.ID == row.ID {
			memberName = name
		}
		if err := a.store.PutProvider(r.Context(), storage.Provider{
			ID: member.ID, Type: ProviderTypeCustomOpenAI, Name: memberName, Config: raw,
		}); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	if req.APIKey != "" {
		if err := a.store.PutProviderTokens(r.Context(), storage.ProviderToken{
			ProviderID: row.ID, Kind: "access_token", Secret: []byte(req.APIKey),
		}); err != nil {
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	if a.reloadProviders != nil {
		a.reloadProviders()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// postCustomProviderAccount adds one key to an existing custom provider: a
// new provider row carrying the group's config and its own encrypted
// credential.
func (a *AdminAPI) postCustomProviderAccount(w http.ResponseWriter, r *http.Request) {
	row, err := a.customProviderRow(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var req struct {
		Name   string `json:"name"`
		APIKey string `json:"api_key"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	group, err := a.customProviderGroup(r.Context(), row)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	head := group[0]
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = head.Name
	}
	id := newAccountID()
	if err := a.store.PutProvider(r.Context(), storage.Provider{
		ID: id, Type: ProviderTypeCustomOpenAI, Name: name, Config: head.Config,
	}); err != nil {
		writeStoreError(w, err)
		return
	}
	if req.APIKey != "" {
		if err := a.store.PutProviderTokens(r.Context(), storage.ProviderToken{
			ProviderID: id, Kind: "access_token", Secret: []byte(req.APIKey),
		}); err != nil {
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	if a.reloadProviders != nil {
		a.reloadProviders()
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": accountDTO{
		ID: id, Type: ProviderTypeCustomOpenAI, Name: name, HasCredential: req.APIKey != "", Enabled: true,
	}})
}
