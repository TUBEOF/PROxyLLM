package webui

// Tests for a provider's additional names: a fixed type keeps them in its
// shared type settings, a custom provider in its own row config, and the
// shared write path refuses a name that another provider already answers to
// (its main prefix or one of its additional names). The list is capped at
// eight and every entry must be shaped like a tag.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/storage"
)

func TestPutProviderTagNames_RefusesCollision(t *testing.T) {
	t.Setenv(OptOutEnv, "1") // the row configs below are test fixtures, not reachable endpoints
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()
	if err := e.st.PutProvider(ctx, storage.Provider{
		ID: "prv-ax", Type: ProviderTypeCustomOpenAI, Name: "Ax",
		Config: json.RawMessage(`{"base_url":"https://api.example.com/v1","tag":"ax"}`),
	}); err != nil {
		t.Fatalf("seed custom provider: %v", err)
	}

	// A further name may not equal a main prefix — fixed, another custom
	// provider's, or the provider's own.
	for _, body := range []string{
		`{"tag_names":["anthropic"]}`,
		`{"tag_names":["ax"]}`,
		`{"tag_names":["ollama-cloud"]}`,
	} {
		w := e.authedCall(t, http.MethodPut, "/api/admin/provider-types/ollama-cloud/tag-names", body, s)
		assertStatus(t, w, http.StatusBadRequest, "main-prefix collision "+body)
	}
	w := e.authedCall(t, http.MethodPut, "/api/admin/custom-providers/prv-ax/tag-names",
		`{"tag_names":["ollama-cloud"]}`, s)
	assertStatus(t, w, http.StatusBadRequest, "custom provider claiming a fixed prefix")

	// A name saved on one provider is taken for every other provider.
	w = e.authedCall(t, http.MethodPut, "/api/admin/custom-providers/prv-ax/tag-names",
		`{"tag_names":["ax-extra"]}`, s)
	assertStatus(t, w, http.StatusOK, "save a custom provider's additional name")
	w = e.authedCall(t, http.MethodPut, "/api/admin/provider-types/ollama-cloud/tag-names",
		`{"tag_names":["ax-extra"]}`, s)
	assertStatus(t, w, http.StatusBadRequest, "another provider's additional name")
	if !strings.Contains(w.Body.String(), "ax-extra") {
		t.Errorf("collision error = %q, want the offending name", w.Body.String())
	}

	// The refused saves wrote nothing: the custom provider keeps its list,
	// the type has none, and the live reload hook ran on the accepted save.
	row, err := e.st.GetProvider(ctx, "prv-ax")
	if err != nil {
		t.Fatalf("stored custom provider: %v", err)
	}
	cfg, err := ParseProviderConfigStatic(ProviderTypeCustomOpenAI, row.Config)
	if err != nil {
		t.Fatalf("stored custom config: %v", err)
	}
	if len(cfg.TagNames) != 1 || cfg.TagNames[0] != "ax-extra" {
		t.Errorf("stored tag names = %v, want [ax-extra]", cfg.TagNames)
	}
	settings, err := e.st.GetProviderTypeSettings(ctx)
	if err != nil {
		t.Fatalf("type settings: %v", err)
	}
	if blob := settings["ollama-cloud"]; strings.Contains(string(blob), "tag_names") {
		t.Errorf("refused save reached the type settings: %s", blob)
	}
	if e.settingsReloads.calls == 0 {
		t.Error("an accepted save must reload the live tag alias map")
	}

	// The custom provider page reads the list back.
	w = e.authedCall(t, http.MethodGet, "/api/admin/custom-providers/prv-ax", "", s)
	assertStatus(t, w, http.StatusOK, "custom provider detail")
	var detail struct {
		Settings struct {
			TagNames []string `json:"tag_names"`
		} `json:"settings"`
	}
	decodeJSON(t, w, &detail)
	if len(detail.Settings.TagNames) != 1 || detail.Settings.TagNames[0] != "ax-extra" {
		t.Errorf("detail tag_names = %v, want [ax-extra]", detail.Settings.TagNames)
	}

	// A settings save must not wipe the list: the form does not carry it.
	w = e.authedCall(t, http.MethodPut, "/api/admin/custom-providers/prv-ax",
		`{"name":"Ax renamed","endpoint":"https://api.example.com/v1"}`, s)
	assertStatus(t, w, http.StatusOK, "custom provider settings save")
	row, err = e.st.GetProvider(ctx, "prv-ax")
	if err != nil {
		t.Fatalf("stored custom provider after settings save: %v", err)
	}
	if cfg, err = ParseProviderConfigStatic(ProviderTypeCustomOpenAI, row.Config); err != nil {
		t.Fatalf("stored custom config after settings save: %v", err)
	}
	if len(cfg.TagNames) != 1 || cfg.TagNames[0] != "ax-extra" {
		t.Errorf("tag names after settings save = %v, want [ax-extra]", cfg.TagNames)
	}
	// The generic provider upsert keeps them too.
	w = e.authedCall(t, http.MethodPut, "/api/admin/providers/prv-ax",
		`{"type":"custom-openai","name":"Ax renamed","config":{"base_url":"https://api.example.com/v1"}}`, s)
	assertStatus(t, w, http.StatusOK, "generic provider upsert")
	row, err = e.st.GetProvider(ctx, "prv-ax")
	if err != nil {
		t.Fatalf("stored custom provider after provider upsert: %v", err)
	}
	if cfg, err = ParseProviderConfigStatic(ProviderTypeCustomOpenAI, row.Config); err != nil {
		t.Fatalf("stored custom config after provider upsert: %v", err)
	}
	if len(cfg.TagNames) != 1 || cfg.TagNames[0] != "ax-extra" {
		t.Errorf("tag names after provider upsert = %v, want [ax-extra]", cfg.TagNames)
	}
}

func TestPutProviderTagNames_AcceptsAtMostEight(t *testing.T) {
	t.Setenv(OptOutEnv, "1")
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()

	eight := []string{"n1", "n2", "n3", "n4", "n5", "n6", "n7", "n8"}
	body, _ := json.Marshal(map[string]any{"tag_names": eight})
	w := e.authedCall(t, http.MethodPut, "/api/admin/provider-types/ollama-cloud/tag-names", string(body), s)
	assertStatus(t, w, http.StatusOK, "eight additional names")

	// The type detail carries the list back (the page renders it from there).
	w = e.authedCall(t, http.MethodGet, "/api/admin/provider-types/ollama-cloud", "", s)
	assertStatus(t, w, http.StatusOK, "type detail")
	var detail struct {
		Settings struct {
			TagNames []string `json:"tag_names"`
		} `json:"settings"`
	}
	decodeJSON(t, w, &detail)
	if len(detail.Settings.TagNames) != 8 {
		t.Errorf("detail tag_names = %v, want the eight stored names", detail.Settings.TagNames)
	}

	nine := append(append([]string{}, eight...), "n9")
	body, _ = json.Marshal(map[string]any{"tag_names": nine})
	w = e.authedCall(t, http.MethodPut, "/api/admin/provider-types/ollama-cloud/tag-names", string(body), s)
	assertStatus(t, w, http.StatusBadRequest, "nine additional names")

	for _, body := range []string{
		`{"tag_names":[""]}`,
		`{"tag_names":["Not_A_Tag"]}`,
		`{"tag_names":["two words"]}`,
		`{"tag_names":["n1","n1"]}`,
	} {
		w = e.authedCall(t, http.MethodPut, "/api/admin/provider-types/ollama-cloud/tag-names", body, s)
		assertStatus(t, w, http.StatusBadRequest, "invalid additional names "+body)
	}

	// A type-settings save without the field keeps the stored list.
	w = e.authedCall(t, http.MethodPut, "/api/admin/provider-types/ollama-cloud/settings", `{"settings":{}}`, s)
	assertStatus(t, w, http.StatusOK, "type settings save")
	settings, err := e.st.GetProviderTypeSettings(ctx)
	if err != nil {
		t.Fatalf("type settings: %v", err)
	}
	var stored struct {
		TagNames []string `json:"tag_names"`
	}
	if err := json.Unmarshal(settings["ollama-cloud"], &stored); err != nil {
		t.Fatalf("stored type settings: %v (blob %s)", err, settings["ollama-cloud"])
	}
	if len(stored.TagNames) != 8 {
		t.Errorf("tag names after settings save = %v, want the eight stored names", stored.TagNames)
	}
}
