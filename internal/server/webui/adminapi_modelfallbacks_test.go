package webui

// Spec: per-model fallbacks are operator-defined, ordered target lists for a
// source model, served by models on other providers. The admin write
// boundary refuses an unknown source, an unknown target, a target on the
// source's own provider, a self-reference and an oversized list; a saved
// list reads back in order, and the relation is one-way.

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/tubeof/proxyllm/internal/storage"
)

// seedModelFallbackProvider stores one account with its model rows.
func seedModelFallbackProvider(t *testing.T, e *adminEnv, providerID string, modelIDs ...string) {
	t.Helper()
	if err := e.st.PutProvider(context.Background(), storage.Provider{
		ID: providerID, Type: "custom-openai", Name: providerID, Config: []byte(`{}`),
	}); err != nil {
		t.Fatalf("seed provider %s: %v", providerID, err)
	}
	for _, id := range modelIDs {
		if err := e.st.PutModel(context.Background(), storage.Model{
			ID: id, ProviderID: providerID, Name: "wire-" + id,
		}); err != nil {
			t.Fatalf("seed model %s: %v", id, err)
		}
	}
}

func TestPutModelFallbacks_RefusesSameProviderAndUnknownModels(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	seedModelFallbackProvider(t, e, "acc-a", "src-model", "same-provider-target")
	seedModelFallbackProvider(t, e, "acc-b", "b-one", "b-two")

	// A valid cross-provider list saves and reads back in order.
	w := e.authedCall(t, http.MethodPut, "/api/admin/model-fallbacks",
		`{"model":"src-model","targets":["b-two","b-one"]}`, s)
	assertStatus(t, w, http.StatusOK, "save fallbacks")

	w = e.authedCall(t, http.MethodGet, "/api/admin/model-fallbacks?model=src-model", "", s)
	assertStatus(t, w, http.StatusOK, "load fallbacks")
	var got struct {
		Model   string   `json:"model"`
		Targets []string `json:"targets"`
	}
	decodeJSON(t, w, &got)
	if got.Model != "src-model" || !slices.Equal(got.Targets, []string{"b-two", "b-one"}) {
		t.Errorf("saved fallback = %+v, want src-model → [b-two b-one]", got)
	}

	// The relation is one-way: b-one has no fallbacks of its own.
	w = e.authedCall(t, http.MethodGet, "/api/admin/model-fallbacks?model=b-one", "", s)
	assertStatus(t, w, http.StatusOK, "load reverse direction")
	decodeJSON(t, w, &got)
	if len(got.Targets) != 0 {
		t.Errorf("b-one targets = %v, want empty (A→B does not imply B→A)", got.Targets)
	}

	cases := []struct {
		name string
		body string
	}{
		{"target on the source's provider", `{"model":"src-model","targets":["same-provider-target"]}`},
		{"unknown target", `{"model":"src-model","targets":["no-such-model"]}`},
		{"unknown source", `{"model":"no-such-source","targets":["b-one"]}`},
		{"target equals source", `{"model":"src-model","targets":["src-model"]}`},
		{"too many targets", `{"model":"src-model","targets":["b-one","b-two","b-one","b-two","b-one","b-two","b-one","b-two","b-one"]}`},
	}
	for _, tc := range cases {
		w := e.authedCall(t, http.MethodPut, "/api/admin/model-fallbacks", tc.body, s)
		assertStatus(t, w, http.StatusBadRequest, tc.name)
	}
}
