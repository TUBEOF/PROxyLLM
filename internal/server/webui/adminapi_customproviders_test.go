package webui

// Tests for the custom-provider surface: an OpenAI-compatible endpoint is a
// provider of its own (its address in its own row config, never in the shared
// type settings every custom-openai account used to read), its key rides the
// encrypted token store, and the type disappears from the console catalog.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/tubeof/proxyllm/internal/storage"
)

func TestPostCustomProvider_CreatesProviderWithOwnEndpoint(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()

	const (
		endpoint = "https://api.openai.com/v1"
		apiKey   = "sk-custom-secret-value"
	)
	body := fmt.Sprintf(`{"name":"My Provider","endpoint":%q,"api_key":%q,`+
		`"logo":"MP","tag":"my-provider",`+
		`"capabilities":{"streaming":true,"tools":true,"vision":false,"thinking":true}}`,
		endpoint, apiKey)
	w := e.authedCall(t, http.MethodPost, "/api/admin/custom-providers", body, s)
	assertStatus(t, w, http.StatusOK, "create custom provider")

	var resp struct {
		Provider struct {
			ID      string          `json:"id"`
			Type    string          `json:"type"`
			Name    string          `json:"name"`
			Config  json.RawMessage `json:"config"`
			Enabled bool            `json:"enabled"`
		} `json:"provider"`
	}
	decodeJSON(t, w, &resp)
	if resp.Provider.ID == "" {
		t.Fatal("server must mint the provider id")
	}
	if resp.Provider.Type != ProviderTypeCustomOpenAI {
		t.Errorf("provider type = %q, want %q", resp.Provider.Type, ProviderTypeCustomOpenAI)
	}
	if resp.Provider.Name != "My Provider" {
		t.Errorf("provider name = %q, want My Provider", resp.Provider.Name)
	}
	if strings.Contains(w.Body.String(), apiKey) {
		t.Error("the response must not carry the API key")
	}

	row, err := e.st.GetProvider(ctx, resp.Provider.ID)
	if err != nil {
		t.Fatalf("stored provider: %v", err)
	}
	cfg, err := ParseProviderConfigStatic(ProviderTypeCustomOpenAI, row.Config)
	if err != nil {
		t.Fatalf("stored config does not parse: %v", err)
	}
	if cfg.BaseURL != endpoint {
		t.Errorf("stored base_url = %q, want %q (the endpoint belongs to the provider row)", cfg.BaseURL, endpoint)
	}
	if cfg.Tag != "my-provider" {
		t.Errorf("stored tag = %q, want my-provider", cfg.Tag)
	}
	if cfg.Logo != "MP" {
		t.Errorf("stored logo = %q, want MP", cfg.Logo)
	}
	if !cfg.Capabilities["streaming"] || !cfg.Capabilities["tools"] || !cfg.Capabilities["thinking"] || cfg.Capabilities["vision"] {
		t.Errorf("stored capabilities = %v, want streaming/tools/thinking on and vision off", cfg.Capabilities)
	}
	if strings.Contains(string(row.Config), apiKey) {
		t.Error("the config blob must not carry the API key")
	}

	// The key lands in the encrypted token store (the same kind every other
	// provider account uses), not in the config or the type settings.
	tok, err := e.st.GetProviderToken(ctx, resp.Provider.ID, "access_token")
	if err != nil {
		t.Fatalf("stored access token: %v", err)
	}
	if string(tok.Secret) != apiKey {
		t.Error("stored token does not match the submitted key")
	}
	settings, err := e.st.GetProviderTypeSettings(ctx)
	if err != nil {
		t.Fatalf("type settings: %v", err)
	}
	if blob, ok := settings[ProviderTypeCustomOpenAI]; ok && strings.Contains(string(blob), endpoint) {
		t.Error("the endpoint must not land in the shared type settings")
	}
}

func TestPostCustomProvider_RefusesPrivateURLWithoutSwitch(t *testing.T) {
	t.Setenv(OptOutEnv, "")
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	body := `{"name":"Private","endpoint":"http://127.0.0.1:8080/v1","tag":"private"}`
	w := e.authedCall(t, http.MethodPost, "/api/admin/custom-providers", body, s)
	assertStatus(t, w, http.StatusBadRequest, "private endpoint without opt-out")

	rows, err := e.st.ListProvidersByProviderType(context.Background(), ProviderTypeCustomOpenAI)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("rejected create left %d provider row(s) behind", len(rows))
	}
}

// A tag is a model-identity namespace: two custom providers cannot share one,
// and a custom provider cannot claim a fixed provider type's tag.
func TestCustomProvider_TagIsUnique(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	w := e.authedCall(t, http.MethodPost, "/api/admin/custom-providers",
		`{"name":"First","endpoint":"https://api.openai.com/v1","tag":"shared-tag"}`, s)
	assertStatus(t, w, http.StatusOK, "create the first provider with a tag")

	w = e.authedCall(t, http.MethodPost, "/api/admin/custom-providers",
		`{"name":"Second","endpoint":"https://api.openai.com/v1","tag":"shared-tag"}`, s)
	assertStatus(t, w, http.StatusBadRequest, "duplicate custom tag")
	if !strings.Contains(w.Body.String(), "tag") {
		t.Errorf("duplicate-tag error = %q, want a message naming the tag", w.Body.String())
	}

	w = e.authedCall(t, http.MethodPost, "/api/admin/custom-providers",
		`{"name":"Fixed collision","endpoint":"https://api.openai.com/v1","tag":"anthropic"}`, s)
	assertStatus(t, w, http.StatusBadRequest, "fixed provider type tag")
	if !strings.Contains(w.Body.String(), "anthropic") {
		t.Errorf("fixed-tag error = %q, want the reserved tag named", w.Body.String())
	}

	rows, err := e.st.ListProvidersByProviderType(context.Background(), ProviderTypeCustomOpenAI)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	if len(rows) != 1 {
		t.Errorf("rejected creates left %d custom provider row(s) behind, want 1", len(rows))
	}
}

// A provider's tag is its model identity: set when it is created, fixed
// afterwards. A PUT asking for a different tag is refused and the stored tag
// survives.
func TestCustomProvider_TagCannotChange(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()

	w := e.authedCall(t, http.MethodPost, "/api/admin/custom-providers",
		`{"name":"Fixed","endpoint":"https://api.openai.com/v1","tag":"original-tag"}`, s)
	assertStatus(t, w, http.StatusOK, "create custom provider")
	var created struct {
		Provider struct {
			ID string `json:"id"`
		} `json:"provider"`
	}
	decodeJSON(t, w, &created)

	w = e.authedCall(t, http.MethodPut, "/api/admin/custom-providers/"+created.Provider.ID,
		`{"name":"Renamed","endpoint":"https://api.openai.com/v1","tag":"changed-tag"}`, s)
	assertStatus(t, w, http.StatusBadRequest, "tag change")
	if !strings.Contains(w.Body.String(), "tag") {
		t.Errorf("tag-change error = %q, want a message naming the tag", w.Body.String())
	}
	row, err := e.st.GetProvider(ctx, created.Provider.ID)
	if err != nil {
		t.Fatalf("stored provider: %v", err)
	}
	cfg, err := ParseProviderConfigStatic(ProviderTypeCustomOpenAI, row.Config)
	if err != nil {
		t.Fatalf("stored config: %v", err)
	}
	if cfg.Tag != "original-tag" {
		t.Errorf("stored tag = %q, want original-tag (the refused PUT must not write)", cfg.Tag)
	}
	if row.Name != "Fixed" {
		t.Errorf("stored name = %q, want Fixed (the refused PUT must not write)", row.Name)
	}

	// Re-sending the current tag — or omitting it — still edits the rest.
	for _, body := range []string{
		`{"name":"Renamed","endpoint":"https://api.openai.com/v1","tag":"original-tag","logo":"RN"}`,
		`{"name":"Renamed","endpoint":"https://api.openai.com/v1","logo":"RN"}`,
	} {
		w = e.authedCall(t, http.MethodPut, "/api/admin/custom-providers/"+created.Provider.ID, body, s)
		assertStatus(t, w, http.StatusOK, "update with the unchanged tag")
		row, err = e.st.GetProvider(ctx, created.Provider.ID)
		if err != nil {
			t.Fatalf("stored provider after update: %v", err)
		}
		cfg, err = ParseProviderConfigStatic(ProviderTypeCustomOpenAI, row.Config)
		if err != nil {
			t.Fatalf("stored config after update: %v", err)
		}
		if cfg.Tag != "original-tag" || cfg.Logo != "RN" || row.Name != "Renamed" {
			t.Errorf("stored after update = tag %q logo %q name %q, want original-tag/RN/Renamed",
				cfg.Tag, cfg.Logo, row.Name)
		}
	}
}

// The generic provider upsert must not be a back door around tag
// immutability: an existing custom-openai row keeps its stored tag.
func TestPutProvider_CannotChangeCustomTag(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()

	w := e.authedCall(t, http.MethodPost, "/api/admin/custom-providers",
		`{"name":"Fixed","endpoint":"https://api.openai.com/v1","tag":"original-tag"}`, s)
	assertStatus(t, w, http.StatusOK, "create custom provider")
	var created struct {
		Provider struct {
			ID string `json:"id"`
		} `json:"provider"`
	}
	decodeJSON(t, w, &created)
	path := "/api/admin/providers/" + created.Provider.ID

	w = e.authedCall(t, http.MethodPut, path,
		`{"type":"custom-openai","name":"Renamed",`+
			`"config":{"base_url":"https://api.openai.com/v1","tag":"changed-tag"}}`, s)
	assertStatus(t, w, http.StatusBadRequest, "generic upsert with a changed tag")
	if !strings.Contains(w.Body.String(), "tag") {
		t.Errorf("tag-change error = %q, want a message naming the tag", w.Body.String())
	}
	row, err := e.st.GetProvider(ctx, created.Provider.ID)
	if err != nil {
		t.Fatalf("stored provider: %v", err)
	}
	cfg, err := ParseProviderConfigStatic(ProviderTypeCustomOpenAI, row.Config)
	if err != nil {
		t.Fatalf("stored config: %v", err)
	}
	if cfg.Tag != "original-tag" || row.Name != "Fixed" {
		t.Errorf("stored after refused upsert = tag %q name %q, want original-tag/Fixed", cfg.Tag, row.Name)
	}

	// The same tag, a config without one and the empty blob still save.
	for _, body := range []string{
		`{"type":"custom-openai","name":"Renamed","config":{"base_url":"https://api.openai.com/v1","tag":"original-tag"}}`,
		`{"type":"custom-openai","name":"Renamed","config":{"base_url":"https://api.openai.com/v1"}}`,
		`{"type":"custom-openai","name":"Renamed","config":{}}`,
	} {
		w = e.authedCall(t, http.MethodPut, path, body, s)
		assertStatus(t, w, http.StatusOK, "generic upsert keeping the tag")
	}
	row, err = e.st.GetProvider(ctx, created.Provider.ID)
	if err != nil {
		t.Fatalf("stored provider after saves: %v", err)
	}
	cfg, err = ParseProviderConfigStatic(ProviderTypeCustomOpenAI, row.Config)
	if err != nil {
		t.Fatalf("stored config after saves: %v", err)
	}
	if row.Name != "Renamed" {
		t.Errorf("stored name after saves = %q, want Renamed", row.Name)
	}
	if cfg.Tag != "original-tag" {
		t.Errorf("stored tag after same-tag and empty-blob saves = %q, want original-tag", cfg.Tag)
	}
}

func TestProviderCatalog_HasNoCustomOpenAIEntry(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	w := e.authedCall(t, http.MethodGet, "/api/admin/provider-types", "", s)
	assertStatus(t, w, http.StatusOK, "catalog")
	var resp struct {
		Types []struct {
			Type string `json:"type"`
		} `json:"types"`
	}
	decodeJSON(t, w, &resp)
	if len(resp.Types) == 0 {
		t.Fatal("catalog is empty")
	}
	for _, pt := range resp.Types {
		if pt.Type == ProviderTypeCustomOpenAI {
			t.Errorf("catalog still offers %q; a custom provider is created through its own form", ProviderTypeCustomOpenAI)
		}
	}
}

// Editing the provider's settings applies them to every key in the group:
// the endpoint belongs to the provider, not to one account row.
func TestCustomProvider_SettingsApplyToEveryKey(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()

	w := e.authedCall(t, http.MethodPost, "/api/admin/custom-providers",
		`{"name":"Editable","endpoint":"https://api.openai.com/v1","tag":"editable"}`, s)
	assertStatus(t, w, http.StatusOK, "create custom provider")
	var created struct {
		Provider struct {
			ID string `json:"id"`
		} `json:"provider"`
	}
	decodeJSON(t, w, &created)

	w = e.authedCall(t, http.MethodPost, "/api/admin/custom-providers/"+created.Provider.ID+"/accounts",
		`{"name":"Second key","api_key":"sk-second"}`, s)
	assertStatus(t, w, http.StatusOK, "add key")
	var added struct {
		Account struct {
			ID string `json:"id"`
		} `json:"account"`
	}
	decodeJSON(t, w, &added)

	w = e.authedCall(t, http.MethodPut, "/api/admin/custom-providers/"+created.Provider.ID,
		`{"name":"Renamed","endpoint":"https://api.anthropic.com/v1","tag":"editable",`+
			`"logo":"RN","capabilities":{"streaming":true,"tools":false,"vision":true,"thinking":false}}`, s)
	assertStatus(t, w, http.StatusOK, "update settings")

	for _, id := range []string{created.Provider.ID, added.Account.ID} {
		row, err := e.st.GetProvider(ctx, id)
		if err != nil {
			t.Fatalf("stored key %s: %v", id, err)
		}
		cfg, err := ParseProviderConfigStatic(ProviderTypeCustomOpenAI, row.Config)
		if err != nil {
			t.Fatalf("key %s config: %v", id, err)
		}
		if cfg.BaseURL != "https://api.anthropic.com/v1" || cfg.Logo != "RN" {
			t.Errorf("key %s config = %+v, want the edited endpoint and logo", id, cfg)
		}
		if !cfg.Capabilities["vision"] || cfg.Capabilities["tools"] {
			t.Errorf("key %s capabilities = %v, want vision on and tools off", id, cfg.Capabilities)
		}
	}

	row, err := e.st.GetProvider(ctx, created.Provider.ID)
	if err != nil {
		t.Fatalf("display row: %v", err)
	}
	if row.Name != "Renamed" {
		t.Errorf("display row name = %q, want Renamed", row.Name)
	}
}

// A second key joins the provider the first key created: same endpoint, same
// tag, its own encrypted credential. The page resolves the group from any of
// its member rows.
func TestCustomProvider_AdditionalKeySharesTheEndpoint(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()

	const endpoint = "https://api.openai.com/v1"
	w := e.authedCall(t, http.MethodPost, "/api/admin/custom-providers",
		fmt.Sprintf(`{"name":"Grouped","endpoint":%q,"api_key":"sk-first","tag":"grouped"}`, endpoint), s)
	assertStatus(t, w, http.StatusOK, "create custom provider")
	var created struct {
		Provider struct {
			ID string `json:"id"`
		} `json:"provider"`
	}
	decodeJSON(t, w, &created)

	w = e.authedCall(t, http.MethodPost, "/api/admin/custom-providers/"+created.Provider.ID+"/accounts",
		`{"name":"Second key","api_key":"sk-second"}`, s)
	assertStatus(t, w, http.StatusOK, "add key")
	var added struct {
		Account struct {
			ID            string `json:"id"`
			Type          string `json:"type"`
			Name          string `json:"name"`
			HasCredential bool   `json:"has_credential"`
		} `json:"account"`
	}
	decodeJSON(t, w, &added)
	if added.Account.ID == "" || added.Account.Type != ProviderTypeCustomOpenAI || !added.Account.HasCredential {
		t.Fatalf("added account = %+v, want a credential-bearing custom-openai row", added.Account)
	}
	if added.Account.ID == created.Provider.ID {
		t.Fatal("the additional key must be its own provider row")
	}

	second, err := e.st.GetProvider(ctx, added.Account.ID)
	if err != nil {
		t.Fatalf("stored second key: %v", err)
	}
	cfg, err := ParseProviderConfigStatic(ProviderTypeCustomOpenAI, second.Config)
	if err != nil {
		t.Fatalf("second key config: %v", err)
	}
	if cfg.BaseURL != endpoint || cfg.Tag != "grouped" {
		t.Errorf("second key config = %+v, want endpoint %q and tag grouped", cfg, endpoint)
	}
	tok, err := e.st.GetProviderToken(ctx, added.Account.ID, "access_token")
	if err != nil || string(tok.Secret) != "sk-second" {
		t.Errorf("second key credential not stored encrypted: %v", err)
	}

	// The detail endpoint resolves the whole group from either member.
	for _, id := range []string{created.Provider.ID, added.Account.ID} {
		w = e.authedCall(t, http.MethodGet, "/api/admin/custom-providers/"+id, "", s)
		assertStatus(t, w, http.StatusOK, "detail "+id)
		var detail struct {
			Settings struct {
				Endpoint string `json:"endpoint"`
				Tag      string `json:"tag"`
			} `json:"settings"`
			Accounts []struct {
				ID string `json:"id"`
			} `json:"accounts"`
		}
		decodeJSON(t, w, &detail)
		if detail.Settings.Endpoint != endpoint || detail.Settings.Tag != "grouped" {
			t.Errorf("detail %s settings = %+v, want endpoint %q tag grouped", id, detail.Settings, endpoint)
		}
		if len(detail.Accounts) != 2 {
			t.Errorf("detail %s accounts = %d, want 2", id, len(detail.Accounts))
		}
	}
}

// A tag is a model-identity namespace in both directions: a new provider's
// tag may not equal another provider's additional name (a fixed type's or
// another custom provider's), or it would shadow that spelling.
func TestCustomProvider_TagCollidesWithAdditionalName(t *testing.T) {
	t.Setenv(OptOutEnv, "1") // the fixture endpoint must not resolve DNS
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	// A fixed type's additional name blocks a custom tag of the same spelling.
	w := e.authedCall(t, http.MethodPut, "/api/admin/provider-types/ollama-cloud/tag-names",
		`{"tag_names":["ax"]}`, s)
	assertStatus(t, w, http.StatusOK, "save a fixed type's additional name")
	w = e.authedCall(t, http.MethodPost, "/api/admin/custom-providers",
		`{"name":"Ax","endpoint":"https://api.example.com/v1","tag":"ax"}`, s)
	assertStatus(t, w, http.StatusBadRequest, "custom tag equal to a fixed type's additional name")
	if !strings.Contains(w.Body.String(), "ax") {
		t.Errorf("collision error = %q, want the offending tag", w.Body.String())
	}

	// A custom provider's additional name blocks it too.
	w = e.authedCall(t, http.MethodPost, "/api/admin/custom-providers",
		`{"name":"Bee","endpoint":"https://api.example.com/v1","tag":"bx"}`, s)
	assertStatus(t, w, http.StatusOK, "create the provider that owns an additional name")
	var created struct {
		Provider struct {
			ID string `json:"id"`
		} `json:"provider"`
	}
	decodeJSON(t, w, &created)
	w = e.authedCall(t, http.MethodPut, "/api/admin/custom-providers/"+created.Provider.ID+"/tag-names",
		`{"tag_names":["cx"]}`, s)
	assertStatus(t, w, http.StatusOK, "save a custom provider's additional name")
	w = e.authedCall(t, http.MethodPost, "/api/admin/custom-providers",
		`{"name":"Cee","endpoint":"https://api.example.com/v1","tag":"cx"}`, s)
	assertStatus(t, w, http.StatusBadRequest, "custom tag equal to another custom provider's additional name")

	// The provider's own names do not block an edit of its settings.
	w = e.authedCall(t, http.MethodPut, "/api/admin/custom-providers/"+created.Provider.ID,
		`{"name":"Bee","endpoint":"https://api.example.com/v1"}`, s)
	assertStatus(t, w, http.StatusOK, "edit keeps the provider's own tag despite its additional names")
}

// A tag is a model-identity namespace, and the generic provider save route
// (PUT /api/admin/providers/{id}) writes custom provider rows too: every
// collision kind the custom-provider form refuses, it refuses alike.
func TestPutProvider_CustomTagCollisionsRefused(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	// Another custom provider's row and additional names.
	w := e.authedCall(t, http.MethodPost, "/api/admin/custom-providers",
		`{"name":"Alpha","endpoint":"https://api.openai.com/v1","tag":"alpha"}`, s)
	assertStatus(t, w, http.StatusOK, "create the colliding provider")
	var created struct {
		Provider struct {
			ID string `json:"id"`
		} `json:"provider"`
	}
	decodeJSON(t, w, &created)
	w = e.authedCall(t, http.MethodPut, "/api/admin/custom-providers/"+created.Provider.ID+"/tag-names",
		`{"tag_names":["alpha-extra"]}`, s)
	assertStatus(t, w, http.StatusOK, "save an additional name")

	// A fixed provider type's tag is reserved.
	w = e.authedCall(t, http.MethodPut, "/api/admin/providers/prv-x",
		`{"type":"custom-openai","name":"X","config":{"base_url":"https://api.openai.com/v1","tag":"anthropic"}}`, s)
	assertStatus(t, w, http.StatusBadRequest, "fixed type's tag")
	if !strings.Contains(w.Body.String(), "anthropic") {
		t.Errorf("error = %q, want the offending tag", w.Body.String())
	}

	// Another custom provider's tag.
	w = e.authedCall(t, http.MethodPut, "/api/admin/providers/prv-x",
		`{"type":"custom-openai","name":"X","config":{"base_url":"https://api.openai.com/v1","tag":"alpha"}}`, s)
	assertStatus(t, w, http.StatusBadRequest, "another custom provider's tag")

	// An additional name of another provider.
	w = e.authedCall(t, http.MethodPut, "/api/admin/providers/prv-x",
		`{"type":"custom-openai","name":"X","config":{"base_url":"https://api.openai.com/v1","tag":"alpha-extra"}}`, s)
	assertStatus(t, w, http.StatusBadRequest, "another provider's additional name")

	// None of the refused saves left a row behind.
	rows, err := e.st.ListProvidersByProviderType(context.Background(), ProviderTypeCustomOpenAI)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	if len(rows) != 1 {
		t.Errorf("refused saves left %d custom rows, want only the provider created above", len(rows))
	}
}

// The additional-names list of the generic save route is checked too: a
// submitted list colliding with another provider's prefix or additional
// name fails the save.
func TestPutProvider_CustomTagNamesCollisionsRefused(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	w := e.authedCall(t, http.MethodPost, "/api/admin/custom-providers",
		`{"name":"Alpha","endpoint":"https://api.openai.com/v1","tag":"alpha"}`, s)
	assertStatus(t, w, http.StatusOK, "create the colliding provider")

	// A list entry equal to another custom provider's main tag.
	w = e.authedCall(t, http.MethodPut, "/api/admin/providers/prv-x",
		`{"type":"custom-openai","name":"X","config":{"base_url":"https://api.openai.com/v1","tag":"fresh","tag_names":["alpha"]}}`, s)
	assertStatus(t, w, http.StatusBadRequest, "list entry equal to another provider's prefix")
	if !strings.Contains(w.Body.String(), "alpha") {
		t.Errorf("error = %q, want the offending name", w.Body.String())
	}

	// A list entry equal to a fixed type's additional name.
	ctx := context.Background()
	settings, err := e.st.GetProviderTypeSettings(ctx)
	if err != nil {
		t.Fatalf("type settings: %v", err)
	}
	blob, err := withTagNames(settings[ProviderTypeAnthropic], []string{"type-extra"})
	if err != nil {
		t.Fatalf("merge type settings: %v", err)
	}
	settings[ProviderTypeAnthropic] = blob
	if err := e.st.PutProviderTypeSettings(ctx, settings); err != nil {
		t.Fatalf("store type settings: %v", err)
	}
	w = e.authedCall(t, http.MethodPut, "/api/admin/providers/prv-x",
		`{"type":"custom-openai","name":"X","config":{"base_url":"https://api.openai.com/v1","tag":"fresh","tag_names":["type-extra"]}}`, s)
	assertStatus(t, w, http.StatusBadRequest, "list entry equal to another type's additional name")

	// A free list still saves.
	w = e.authedCall(t, http.MethodPut, "/api/admin/providers/prv-x",
		`{"type":"custom-openai","name":"X","config":{"base_url":"https://api.openai.com/v1","tag":"fresh","tag_names":["fresh-alternate"]}}`, s)
	assertStatus(t, w, http.StatusOK, "a collision-free save")
}

// The check and the write behind a custom provider's tag are one step: two
// parallel creates with the same tag land exactly one row, the rest fail
// cleanly (never a half-written second row, never a 500 from the store).
func TestPostCustomProvider_ParallelSameTagStoresOneRow(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	const n = 16
	results := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Sprintf(`{"name":"Same %d","endpoint":"https://api.openai.com/v1","tag":"same"}`, i)
			w := e.authedCall(t, http.MethodPost, "/api/admin/custom-providers", body, s)
			results[i] = w.Code
		}(i)
	}
	wg.Wait()

	ok, refused := 0, 0
	for _, code := range results {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusBadRequest, http.StatusConflict:
			refused++
		default:
			t.Errorf("parallel create answered %d, want 200 or a clean 4xx refusal", code)
		}
	}
	if ok != 1 || refused != n-1 {
		t.Fatalf("parallel same-tag creates: ok=%d refused=%d, want 1 and %d", ok, refused, n-1)
	}
	rows, err := e.st.ListProvidersByProviderType(context.Background(), ProviderTypeCustomOpenAI)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("stored %d rows with the same tag, want exactly 1", len(rows))
	}
}

// The check and the write behind a saved tag must be one step on the generic
// provider route too: sixteen parallel PUT /api/admin/providers/{id} saves
// that each create a provider with the same tag land exactly one row, the
// rest refuse cleanly. A read-side check before a separate write stored all
// sixteen.
func TestPutProvider_ParallelSameTagStoresOneRow(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	const n = 16
	results := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Sprintf(`{"type":"custom-openai","name":"Same %d",`+
				`"config":{"base_url":"https://api.openai.com/v1","tag":"same"}}`, i)
			w := e.authedCall(t, http.MethodPut, fmt.Sprintf("/api/admin/providers/prv-%d", i), body, s)
			results[i] = w.Code
		}(i)
	}
	wg.Wait()

	for _, code := range results {
		if code != http.StatusOK && code != http.StatusBadRequest {
			t.Errorf("parallel save answered %d, want 200 or a clean 4xx refusal", code)
		}
	}
	rows, err := e.st.ListProvidersByProviderType(context.Background(), ProviderTypeCustomOpenAI)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	stored := 0
	for _, row := range rows {
		if providerConfigOf(row).Tag == "same" {
			stored++
		}
	}
	if stored != 1 {
		t.Fatalf("parallel same-tag saves stored %d rows with the tag, want exactly 1", stored)
	}
}

// A custom provider is a group of rows sharing a tag; a hand-entered model
// row belongs to the provider, not to the key row it was entered on.
// Deleting one key of a group keeps the group's model rows — they move to a
// remaining row in the same transaction as the delete.
func TestDeleteProvider_MovesGroupModelsToTheRemainingRow(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()

	for _, id := range []string{"key-a", "key-b"} {
		if err := e.st.PutProvider(ctx, storage.Provider{
			ID: id, Type: ProviderTypeCustomOpenAI, Name: id,
			Config: json.RawMessage(`{"base_url":"https://api.openai.com/v1","tag":"grp"}`),
		}); err != nil {
			t.Fatalf("put provider %s: %v", id, err)
		}
	}
	if err := e.st.PutModel(ctx, storage.Model{
		ID: "grp/hand", ProviderID: "key-a", Name: "hand", Origin: storage.ModelManualOrigin,
	}); err != nil {
		t.Fatalf("put model: %v", err)
	}

	w := e.authedCall(t, http.MethodDelete, "/api/admin/providers/key-a", "", s)
	assertStatus(t, w, http.StatusOK, "delete one key of the group")

	if _, err := e.st.GetProvider(ctx, "key-a"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("deleted provider row still readable: %v", err)
	}
	if _, err := e.st.GetModel(ctx, "grp/hand"); err != nil {
		t.Fatalf("the hand-entered model was deleted with its key: %v", err)
	}
	moved, err := e.st.ListModelsByProvider(ctx, "key-b")
	if err != nil {
		t.Fatalf("list remaining key's models: %v", err)
	}
	found := false
	for _, m := range moved {
		if m.ID == "grp/hand" {
			found = true
		}
	}
	if !found {
		t.Errorf("the model did not land on the remaining row: %+v", moved)
	}

	// Deleting the LAST row of a group still cascades its model rows.
	if err := e.st.PutModel(ctx, storage.Model{
		ID: "grp/last", ProviderID: "key-b", Name: "last", Origin: storage.ModelManualOrigin,
	}); err != nil {
		t.Fatalf("put last model: %v", err)
	}
	w = e.authedCall(t, http.MethodDelete, "/api/admin/providers/key-b", "", s)
	assertStatus(t, w, http.StatusOK, "delete the last key of the group")
	if _, err := e.st.GetModel(ctx, "grp/last"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("the last row's models must not outlive the provider: %v", err)
	}
}

// The custom-openai type entry is hidden from the console catalog (a custom
// provider is created through its own form), so the console could not repair
// an account created or viewed through the type surfaces; both routes refuse
// the type, like an unknown one.
func TestHiddenType_TypeRouteRefused(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	w := e.authedCall(t, http.MethodGet, "/api/admin/provider-types/custom-openai", "", s)
	assertStatus(t, w, http.StatusNotFound, "read the hidden type")
	w = e.authedCall(t, http.MethodPost, "/api/admin/provider-types/custom-openai/accounts",
		`{"name":"Acc","api_key":"k"}`, s)
	assertStatus(t, w, http.StatusNotFound, "create an account under the hidden type")
	rows, err := e.st.ListProvidersByProviderType(context.Background(), ProviderTypeCustomOpenAI)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("the refused create left %d provider row(s) behind", len(rows))
	}
}

// A custom provider's tag is mandatory: a provider row without one has no
// model identity, and the sync/group/alias machinery cannot address it. A
// configuration without the tag is refused by the shared validator —
// including a save through the generic provider route.
func TestPutProvider_CustomRowWithoutTagRefused(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	w := e.authedCall(t, http.MethodPut, "/api/admin/providers/prv-untagged",
		`{"type":"custom-openai","name":"X","config":{"base_url":"https://api.openai.com/v1"}}`, s)
	assertStatus(t, w, http.StatusBadRequest, "custom row without a tag")
	if !strings.Contains(w.Body.String(), "tag") {
		t.Errorf("error = %q, want the missing tag named", w.Body.String())
	}
	rows, err := e.st.ListProvidersByProviderType(context.Background(), ProviderTypeCustomOpenAI)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("the refused save left %d provider row(s) behind", len(rows))
	}
}
