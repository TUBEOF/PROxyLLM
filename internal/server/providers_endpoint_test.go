package server

// The construction path is per provider row: a custom provider's endpoint
// lives in its own config, so two rows over two endpoints build two
// providers whose model lists do not mix.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/storage"
)

// modelListServer serves one fixed OpenAI model list on /v1/models.
func modelListServer(t *testing.T, ids ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			t.Errorf("request = %s %s, want GET /v1/models", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		data := make([]map[string]string, 0, len(ids))
		for _, id := range ids {
			data = append(data, map[string]string{"id": id})
		}
		body, err := json.Marshal(map[string]any{"object": "list", "data": data})
		if err != nil {
			t.Fatalf("marshal model list: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLoadProviders_CustomRowsUseTheirOwnEndpoints(t *testing.T) {
	ctx := context.Background()
	cfg := newConfig(t)
	st, err := storage.Open(cfg.Storage)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	alpha := modelListServer(t, "alpha-1", "alpha-2")
	beta := modelListServer(t, "beta-1")
	for id, endpoint := range map[string]string{"custom-a": alpha.URL, "custom-b": beta.URL} {
		// The row's own config carries endpoint, tag AND capability pins:
		// construction reads all three from the row, so the two providers
		// differ in more than their address.
		pins := ""
		if id == "custom-a" {
			pins = `,"capabilities":{"thinking":true}`
		}
		raw := json.RawMessage(`{"base_url":"` + endpoint + `/v1","tag":"` + id + `"` + pins + `}`)
		if err := st.PutProvider(ctx, storage.Provider{
			ID: id, Type: "custom-openai", Name: id, Config: raw,
		}); err != nil {
			t.Fatalf("PutProvider %s: %v", id, err)
		}
	}

	provs, _, err := loadProviders(ctx, st, testLogger(t))
	if err != nil {
		t.Fatalf("loadProviders: %v", err)
	}
	byID := make(map[string]provider.Provider, len(provs))
	for _, p := range provs {
		byID[p.ID()] = p
	}

	for providerID, want := range map[string][]string{
		"custom-a": {"alpha-1", "alpha-2"},
		"custom-b": {"beta-1"},
	} {
		p, ok := byID[providerID]
		if !ok {
			t.Fatalf("provider %s not constructed", providerID)
		}
		lister, ok := p.(provider.ModelLister)
		if !ok {
			t.Fatalf("provider %s does not list models", providerID)
		}
		models, err := lister.ListModels(ctx)
		if err != nil {
			t.Fatalf("ListModels(%s): %v", providerID, err)
		}
		got := make([]string, 0, len(models))
		for _, m := range models {
			got = append(got, m.Name)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s models = %v, want %v", providerID, got, want)
		}
	}

	// The row's own capability pins reached the constructed provider: the
	// model identity namespace is per row, and so are the pins.
	if caps := byID["custom-a"].Capabilities(); caps.Thinking != true {
		t.Errorf("custom-a capabilities thinking = %v, want the row's pin", caps.Thinking)
	}
	if caps := byID["custom-b"].Capabilities(); caps.Thinking != false {
		t.Errorf("custom-b capabilities thinking = %v, want the type default", caps.Thinking)
	}
}
