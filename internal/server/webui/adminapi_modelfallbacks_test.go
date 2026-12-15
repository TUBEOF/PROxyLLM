package webui

// Spec: per-model fallbacks are operator-defined, ordered target lists for a
// source model, served by models on other providers. The admin write
// boundary refuses an unknown source, an unknown target, a target on the
// source's own provider, a self-reference and an oversized list; a saved
// list reads back in order, and the relation is one-way.

import (
	"context"
	"fmt"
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

// seedFallbackMatchProvider stores one custom provider account under its own
// tag; withCredential seeds the encrypted access token the eligibility rule
// probes for. Accounts start enabled (the column default).
func seedFallbackMatchProvider(t *testing.T, e *adminEnv, id, tag string, withCredential bool) {
	t.Helper()
	cfg := fmt.Sprintf(`{"base_url":"https://%s.example/v1","tag":%q}`, tag, tag)
	if err := e.st.PutProvider(context.Background(), storage.Provider{
		ID: id, Type: ProviderTypeCustomOpenAI, Name: id, Config: []byte(cfg),
	}); err != nil {
		t.Fatalf("seed provider %s: %v", id, err)
	}
	if withCredential {
		if err := e.st.PutProviderTokens(context.Background(), storage.ProviderToken{
			ProviderID: id, Kind: "access_token", Secret: []byte("test-key"),
		}); err != nil {
			t.Fatalf("seed credential %s: %v", id, err)
		}
	}
}

// seedFallbackMatchModel stores one model row: id is the routing identity,
// name the wire name the matches compare.
func seedFallbackMatchModel(t *testing.T, e *adminEnv, id, providerID, name string) {
	t.Helper()
	if err := e.st.PutModel(context.Background(), storage.Model{
		ID: id, ProviderID: providerID, Name: name,
	}); err != nil {
		t.Fatalf("seed model %s: %v", id, err)
	}
}

// fallbackMatches reads the computed suggestions as source model → targets.
func fallbackMatches(t *testing.T, e *adminEnv, s loginState) map[string][]string {
	t.Helper()
	w := e.authedCall(t, http.MethodGet, "/api/admin/model-fallbacks/matches", "", s)
	assertStatus(t, w, http.StatusOK, "load fallback matches")
	var payload struct {
		Matches []struct {
			Model   string   `json:"model"`
			Targets []string `json:"targets"`
		} `json:"matches"`
	}
	decodeJSON(t, w, &payload)
	out := make(map[string][]string, len(payload.Matches))
	for _, m := range payload.Matches {
		out[m.Model] = m.Targets
	}
	return out
}

// Spec: the Matches list suggests fallback targets by wire name. Only an
// exact name match across two providers is a suggestion — a longer or
// shorter spelling of the same family is not.
func TestModelFallbackMatches_ExactNameOnly(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	seedFallbackMatchProvider(t, e, "acc-a", "alpha", true)
	seedFallbackMatchProvider(t, e, "acc-b", "beta", true)
	seedFallbackMatchModel(t, e, "alpha/gpt-4", "acc-a", "gpt-4")
	seedFallbackMatchModel(t, e, "beta/gpt-4", "acc-b", "gpt-4")
	seedFallbackMatchModel(t, e, "beta/gpt-4o", "acc-b", "gpt-4o")

	got := fallbackMatches(t, e, s)
	if want := []string{"beta/gpt-4"}; !slices.Equal(got["alpha/gpt-4"], want) {
		t.Errorf("alpha/gpt-4 targets = %v, want %v", got["alpha/gpt-4"], want)
	}
	if want := []string{"alpha/gpt-4"}; !slices.Equal(got["beta/gpt-4"], want) {
		t.Errorf("beta/gpt-4 targets = %v, want %v", got["beta/gpt-4"], want)
	}
	if targets, ok := got["beta/gpt-4o"]; ok {
		t.Errorf("beta/gpt-4o matched %v; gpt-4 and gpt-4o are different names", targets)
	}
	for source, targets := range got {
		if slices.Contains(targets, "beta/gpt-4o") {
			t.Errorf("%s lists gpt-4o as a target; gpt-4 and gpt-4o are different names", source)
		}
	}
}

// readModelFallbacks reads one source's stored list.
func readModelFallbacks(t *testing.T, e *adminEnv, s loginState, model string) []string {
	t.Helper()
	w := e.authedCall(t, http.MethodGet, "/api/admin/model-fallbacks?model="+model, "", s)
	assertStatus(t, w, http.StatusOK, "load fallbacks for "+model)
	var got struct {
		Model   string   `json:"model"`
		Targets []string `json:"targets"`
	}
	decodeJSON(t, w, &got)
	return got.Targets
}

// Spec: directions are separate writes. PUT A→[B] stores only the source's
// list — B reads empty — and a later PUT B→[A] adds the reverse direction
// without touching A's list. A write replaces the source's ordered list, so
// a read-append-put keeps the operator's order. The one-way relation is the
// storage keying: every row hangs off source_model_id (model_fallbacks in
// internal/storage), so the API never derives the reverse.
func TestPutModelFallbacks_StoresDirection(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	seedModelFallbackProvider(t, e, "acc-a", "a-one")
	seedModelFallbackProvider(t, e, "acc-b", "b-one", "b-two")

	// A → B only: the reverse direction stays empty.
	w := e.authedCall(t, http.MethodPut, "/api/admin/model-fallbacks",
		`{"model":"a-one","targets":["b-one"]}`, s)
	assertStatus(t, w, http.StatusOK, "save A→B")
	if got := readModelFallbacks(t, e, s, "a-one"); !slices.Equal(got, []string{"b-one"}) {
		t.Fatalf("a-one targets = %v, want [b-one]", got)
	}
	if got := readModelFallbacks(t, e, s, "b-one"); len(got) != 0 {
		t.Fatalf("b-one targets = %v, want empty (A→B does not create B→A)", got)
	}

	// The reverse direction is its own write and leaves A's list untouched.
	w = e.authedCall(t, http.MethodPut, "/api/admin/model-fallbacks",
		`{"model":"b-one","targets":["a-one"]}`, s)
	assertStatus(t, w, http.StatusOK, "save B→A")
	if got := readModelFallbacks(t, e, s, "b-one"); !slices.Equal(got, []string{"a-one"}) {
		t.Errorf("b-one targets = %v, want [a-one]", got)
	}
	if got := readModelFallbacks(t, e, s, "a-one"); !slices.Equal(got, []string{"b-one"}) {
		t.Errorf("a-one targets = %v after the reverse write, want [b-one]", got)
	}

	// The console's append (read, add the target, write) keeps the stored order.
	w = e.authedCall(t, http.MethodPut, "/api/admin/model-fallbacks",
		`{"model":"a-one","targets":["b-one","b-two"]}`, s)
	assertStatus(t, w, http.StatusOK, "append b-two")
	if got := readModelFallbacks(t, e, s, "a-one"); !slices.Equal(got, []string{"b-one", "b-two"}) {
		t.Errorf("a-one targets = %v, want [b-one b-two] in that order", got)
	}
}

// Spec: "another provider" is the provider group the console renders — one
// fixed type, or custom rows sharing a tag. Two accounts of one provider are
// the same upstream, so a link between them is refused like a self-link.
func TestPutModelFallbacks_RefusesSameProviderGroup(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	seedFallbackMatchProvider(t, e, "acc-tag-1", "shared", true)
	seedFallbackMatchProvider(t, e, "acc-tag-2", "shared", true)
	seedFallbackMatchModel(t, e, "tag-1/model", "acc-tag-1", "wire-one")
	seedFallbackMatchModel(t, e, "tag-2/model", "acc-tag-2", "wire-two")

	w := e.authedCall(t, http.MethodPut, "/api/admin/model-fallbacks",
		`{"model":"tag-1/model","targets":["tag-2/model"]}`, s)
	assertStatus(t, w, http.StatusBadRequest, "two accounts of one provider")
}

// Spec: a suggestion exists only for models on an enabled provider account
// that holds a credential. A disabled account, a provider with no enabled
// account, a keyless account, and a web-tool account are all excluded.
func TestModelFallbackMatches_OnlyEnabledProvidersWithCredential(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	// The eligible pair.
	seedFallbackMatchProvider(t, e, "acc-alpha", "alpha", true)
	seedFallbackMatchProvider(t, e, "acc-beta", "beta", true)
	seedFallbackMatchModel(t, e, "alpha/gpt-4", "acc-alpha", "gpt-4")
	seedFallbackMatchModel(t, e, "beta/gpt-4", "acc-beta", "gpt-4")

	// A disabled provider account with a key.
	seedFallbackMatchProvider(t, e, "acc-off", "off", true)
	if err := e.st.SetProviderEnabled(context.Background(), "acc-off", false); err != nil {
		t.Fatalf("disable acc-off: %v", err)
	}
	seedFallbackMatchModel(t, e, "off/gpt-4", "acc-off", "gpt-4")

	// A provider whose accounts are all disabled: no enabled account at all.
	seedFallbackMatchProvider(t, e, "acc-sleep-1", "sleeping", true)
	seedFallbackMatchProvider(t, e, "acc-sleep-2", "sleeping", true)
	for _, id := range []string{"acc-sleep-1", "acc-sleep-2"} {
		if err := e.st.SetProviderEnabled(context.Background(), id, false); err != nil {
			t.Fatalf("disable %s: %v", id, err)
		}
	}
	seedFallbackMatchModel(t, e, "sleeping/gpt-4", "acc-sleep-1", "gpt-4")

	// An enabled account without a credential.
	seedFallbackMatchProvider(t, e, "acc-keyless", "keyless", false)
	seedFallbackMatchModel(t, e, "keyless/gpt-4", "acc-keyless", "gpt-4")

	// A web-tool backend can own no chat models; a hand-seeded row must not
	// turn into a suggestion.
	if err := e.st.PutProvider(context.Background(), storage.Provider{
		ID: "acc-web", Type: ProviderTypeFirecrawl, Name: "web", Config: []byte(`{}`),
	}); err != nil {
		t.Fatalf("seed web-tool provider: %v", err)
	}
	if err := e.st.PutProviderTokens(context.Background(), storage.ProviderToken{
		ProviderID: "acc-web", Kind: "access_token", Secret: []byte("test-key"),
	}); err != nil {
		t.Fatalf("seed web-tool credential: %v", err)
	}
	seedFallbackMatchModel(t, e, "web/gpt-4", "acc-web", "gpt-4")

	got := fallbackMatches(t, e, s)
	want := map[string][]string{
		"alpha/gpt-4": {"beta/gpt-4"},
		"beta/gpt-4":  {"alpha/gpt-4"},
	}
	if len(got) != len(want) {
		t.Errorf("matches = %v, want exactly %v", got, want)
	}
	for source, targets := range want {
		if !slices.Equal(got[source], targets) {
			t.Errorf("%s targets = %v, want %v", source, got[source], targets)
		}
	}
	excluded := []string{"off/gpt-4", "sleeping/gpt-4", "keyless/gpt-4", "web/gpt-4"}
	for source, targets := range got {
		if slices.Contains(excluded, source) {
			t.Errorf("%s is suggested as a source but its provider is not eligible", source)
		}
		for _, target := range targets {
			if slices.Contains(excluded, target) {
				t.Errorf("%s suggests ineligible target %s", source, target)
			}
		}
	}
}
