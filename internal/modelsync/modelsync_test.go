package modelsync

// Contract tests for the ADR-010 model sync, derived from the ADR policy
// (not implementation behavior): upstream-added models land as synced rows,
// operator edits (capabilities/compat) of existing rows survive, upstream-
// dropped synced rows are deleted, and ID collisions with another
// provider's row are skipped — one dead upstream never fails the run.
//
// Identity spec: row IDs are prefixed with the provider type
// ("custom-openai/model-x"); the Name column carries the bare wire name.
// The tests below assert the prefixed IDs accordingly.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/config"
	"github.com/tubeof/proxyllm/internal/pgtest"
	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/provider/custom"
	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// stubProvider is a registry member with an optional model list.
type stubProvider struct {
	id     string
	typ    string
	list   []provider.ModelInfo
	lstErr error
}

func (s *stubProvider) ID() string { return s.id }
func (s *stubProvider) Type() string {
	if s.typ != "" {
		return s.typ
	}
	return "custom-openai"
}
func (s *stubProvider) Capabilities() provider.Capabilities { return provider.Capabilities{} }
func (s *stubProvider) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	return ir.Response{}, nil
}
func (s *stubProvider) Stream(_ context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return nil, func() {}, nil
}
func (s *stubProvider) RefreshCredentials(_ context.Context) error { return nil }

// listerModelLister attaches the ModelLister surface.
type listerStub struct {
	*stubProvider
}

func (l *listerStub) ListModels(_ context.Context) ([]provider.ModelInfo, error) {
	return l.list, l.lstErr
}

func (s *stubProvider) asLister() provider.Provider { return &listerStub{stubProvider: s} }

// fakeRegistry is the provider.Registry over stubs.
type fakeRegistry struct{ items []provider.Provider }

func (r *fakeRegistry) Get(id string) (provider.Provider, bool) {
	for _, p := range r.items {
		if p.ID() == id {
			return p, true
		}
	}
	return nil, false
}
func (r *fakeRegistry) List() []provider.Provider { return r.items }
func (r *fakeRegistry) Register(p provider.Provider) {
	for _, existing := range r.items {
		if existing.ID() == p.ID() {
			panic("duplicate: " + p.ID())
		}
	}
	r.items = append(r.items, p)
}

// openStore opens a temp store with seeded provider rows.
func openStore(t *testing.T, providerIDs ...string) *storage.Store {
	t.Helper()
	s, err := storage.Open(config.StorageConfig{URL: pgtest.URL(t), DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	key := make([]byte, 32)
	e, err := storage.NewEnvelope(key)
	if err != nil {
		t.Fatalf("NewEnvelope: %v", err)
	}
	s.SetEnvelope(e)
	for _, id := range providerIDs {
		// Every row carries its model-identity tag; these generic sync
		// fixtures import under the type's fixed tag.
		if err := s.PutProvider(context.Background(), storage.Provider{ID: id, Type: "custom-openai", Name: id,
			Config: json.RawMessage(`{"tag":"custom-openai"}`)}); err != nil {
			t.Fatalf("seed provider %s: %v", id, err)
		}
	}
	return s
}

// testLogger returns a quiet logger for assertions.
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// jsonCaps marshals a minimal capabilities blob (operator edit stand-in).
func mustGet(t *testing.T, s *storage.Store, id string) storage.Model {
	t.Helper()
	m, err := s.GetModel(context.Background(), id)
	if err != nil {
		t.Fatalf("GetModel %s: %v", id, err)
	}
	return m
}

func TestSync_ImportsNewModelsAsSynced(t *testing.T) {
	s := openStore(t, "acc-a")
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{
		{Name: "model-x"}, {Name: "model-y"},
	}}).asLister())

	syncer := New(s, reg, testLogger())
	state, err := syncer.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	m := mustGet(t, s, "custom-openai/model-x")
	if m.ProviderID != "acc-a" || m.Origin != storage.ModelSyncedOrigin || m.Name != "model-x" {
		t.Errorf("imported model mismatch: %+v", m)
	}
	if state.Providers[0].Added != 2 {
		t.Errorf("added = %d, want 2", state.Providers[0].Added)
	}
}

func TestSync_PreservesOperatorEdits(t *testing.T) {
	s := openStore(t, "acc-a")
	// Operator-curated row: custom priority + compat.
	if err := s.PutModel(context.Background(), storage.Model{
		ID: "custom-openai/model-x", ProviderID: "acc-a", Name: "model-x",
		Capabilities: []byte(`{"vision":true}`), Compat: []byte(`{"thinking_handling":"block"}`),
		Priority: 9, Origin: storage.ModelSyncedOrigin,
	}); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{{Name: "model-x"}}}).asLister())

	if _, err := New(s, reg, testLogger()).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	m := mustGet(t, s, "custom-openai/model-x")
	if m.Priority != 9 {
		t.Errorf("operator priority was clobbered: %+v", m)
	}
	assertBlob(t, "capabilities", string(m.Capabilities), map[string]any{"vision": true})
	assertBlob(t, "compat", string(m.Compat), map[string]any{"thinking_handling": "block"})
	if state, err := s.GetModelSyncState(context.Background()); err != nil || state.Providers[0].Updated != 0 {
		t.Errorf("no-op refresh counted as update: state=%+v err=%v", state, err)
	}
}

func TestSync_DeletesUpstreamDroppedSynced(t *testing.T) {
	s := openStore(t, "acc-a")
	if err := s.PutModel(context.Background(), storage.Model{
		ID: "gone", ProviderID: "acc-a", Name: "gone", Origin: storage.ModelSyncedOrigin,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutModel(context.Background(), storage.Model{
		ID: "manual-keeps", ProviderID: "acc-a", Name: "manual-keeps",
	}); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{}}).asLister())

	if _, err := New(s, reg, testLogger()).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if _, err := s.GetModel(context.Background(), "gone"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("dropped synced model should be deleted, got %v", err)
	}
	if _, err := s.GetModel(context.Background(), "manual-keeps"); err != nil {
		t.Errorf("manual model must survive: %v", err)
	}
}

func TestSync_SkipsIDCollisionWithOtherProvider(t *testing.T) {
	s := openStore(t, "acc-a", "acc-b")
	// acc-b owns "shared-name" (operator row); acc-a's upstream also lists it.
	if err := s.PutModel(context.Background(), storage.Model{
		ID: "custom-openai/shared-name", ProviderID: "acc-b", Name: "shared-name",
	}); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{{Name: "shared-name"}, {Name: "own-model"}}}).asLister())
	reg.Register((&stubProvider{id: "acc-b", list: nil}).asLister()) // no lister behavior needed

	state, err := New(s, reg, testLogger()).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	m := mustGet(t, s, "custom-openai/shared-name")
	if m.ProviderID != "acc-b" {
		t.Errorf("collision row was overwritten: provider=%s, want acc-b", m.ProviderID)
	}
	if state.Providers[0].Added != 1 {
		t.Errorf("added = %d, want 1 (the colliding import is skipped)", state.Providers[0].Added)
	}
}

func TestSync_UpstreamErrorSkipsProvider(t *testing.T) {
	s := openStore(t, "acc-a", "acc-b")
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", lstErr: errors.New("upstream 500")}).asLister())
	reg.Register((&stubProvider{id: "acc-b", list: []provider.ModelInfo{{Name: "model-z"}}}).asLister())

	state, err := New(s, reg, testLogger()).Run(context.Background())
	if err != nil {
		t.Fatalf("one dead provider must not fail the run: %v", err)
	}
	if len(state.Providers) != 2 {
		t.Fatalf("providers in state = %d, want 2", len(state.Providers))
	}
	if state.Providers[0].Skipped != 1 || state.Providers[0].SkippedReason == "" {
		t.Errorf("dead provider not recorded as skipped: %+v", state.Providers[0])
	}
	if _, err := s.GetModel(context.Background(), "custom-openai/model-z"); err != nil {
		t.Errorf("the healthy provider's sync must still run: %v", err)
	}
}

func TestSync_NonListerProvidersIgnored(t *testing.T) {
	s := openStore(t, "acc-a")
	reg := &fakeRegistry{}
	reg.Register(&stubProvider{id: "acc-a"}) // no ModelLister

	state, err := New(s, reg, testLogger()).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(state.Providers) != 0 {
		t.Errorf("non-lister providers must not appear in the state: %+v", state.Providers)
	}
}

// ---- context/capability auto-detection persistence ----
// Detected facts (provider.ModelInfo from ollamacloud
// /api/show, verified live 2026-10-06: glm-5.3-flash → context_length
// 1048576, capabilities thinking/tools/vision) persist into model rows.
// Operator pins win; manual rows are never touched.

// detectGLM is the detected-info fixture pinning the live /api/show facts.
func detectGLM() provider.ModelInfo {
	return provider.ModelInfo{
		Name:          "glm-5.3-flash",
		ContextLength: 1048576,
		Thinking:      true,
		Tools:         true,
		Vision:        true,
	}
}

// detectClef is the decision-model counterpart, pinning the live /api/show
// facts of clef:cloud (testdata/golden/ollama/show-response-clef.json,
// accessed 2026-10-16): capabilities ["decision","vision"] and a 65k
// window — no completion, no tools, no thinking.
// assertBlob compares a JSON blob against a map via deep equality; the
// want map round-trips through JSON so numbers compare as the decoder
// sees them (float64), not as literal int values.
func assertBlob(t *testing.T, label, raw string, want map[string]any) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("%s blob is not JSON: %v (%s)", label, err, raw)
	}
	wantJSON, _ := json.Marshal(want)
	var wantNorm map[string]any
	if err := json.Unmarshal(wantJSON, &wantNorm); err != nil { // cannot fail: marshaled JSON
		t.Fatalf("normalize want: %v", err)
	}
	if !reflect.DeepEqual(got, wantNorm) {
		t.Errorf("%s blob = %s, want %v", label, raw, want)
	}
}

// New models import with the detected capabilities and context window
// (capabilities {"streaming":true,"tools":det,"vision":det,"thinking":det}
// + server tools false; compat carries ONLY the detected context_window —
// the thinking policy derives from the capability blob server-side, never
// a hardcoded "strip" that would pin every synced row).
func TestSync_NewRowCarriesDetectedFacts(t *testing.T) {
	s := openStore(t, "acc-a")
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{detectGLM()}}).asLister())

	if _, err := New(s, reg, testLogger()).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	m := mustGet(t, s, "custom-openai/glm-5.3-flash")
	assertBlob(t, "capabilities", string(m.Capabilities), map[string]any{
		"streaming": true, "tools": true, "vision": true, "thinking": true,
		"web_search": false, "web_fetch": false, "code_execution": false,
	})
	assertBlob(t, "compat", string(m.Compat), map[string]any{
		"context_window": 1048576,
	})
}

// Review Focus 2: a model synced BEFORE the feature (empty capabilities
// blob) must receive detected caps + context on the next sync.
func TestSync_PreFeatureSyncedRowReceivesDetection(t *testing.T) {
	s := openStore(t, "acc-a")
	if err := s.PutModel(context.Background(), storage.Model{
		ID: "custom-openai/glm-5.3-flash", ProviderID: "acc-a", Name: "glm-5.3-flash",
		Origin: storage.ModelSyncedOrigin, // pre-feature sync: empty blobs
	}); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{detectGLM()}}).asLister())

	if _, err := New(s, reg, testLogger()).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	m := mustGet(t, s, "custom-openai/glm-5.3-flash")
	assertBlob(t, "capabilities", string(m.Capabilities), map[string]any{
		"streaming": true, "tools": true, "vision": true, "thinking": true,
		"web_search": false, "web_fetch": false, "code_execution": false,
	})
	assertBlob(t, "compat", string(m.Compat), map[string]any{
		"context_window": 1048576,
	})
}

// The decision capability is a per-model registry fact (Ollama's /api/show
// lists "decision" for clef:cloud, live 2026-10-16) and lands on the
// imported row: true for the decision model, false for its chat siblings.
// A row an earlier sync run imported (the seven-key vocabulary, no
// decision slot) receives the detected fact on the next run, and only
// once: the key's presence ends the backfill.
// A sync-authored row that predates a provider's capability detection (the
// Codex case: tools/vision/thinking stored as false) is repaired on the next
// run. The backfill upgrades only existing false facts, never invents a
// missing key, and is idempotent.
func TestSync_BackfillsDetectedCapabilitiesIntoStaleRow(t *testing.T) {
	s := openStore(t, "acc-a")
	old := `{"code_execution":false,"decision":false,"streaming":true,"thinking":false,` +
		`"tools":false,"vision":false,"web_fetch":false,"web_search":false}`
	if err := s.PutModel(context.Background(), storage.Model{
		ID: "custom-openai/model-x", ProviderID: "acc-a", Name: "model-x",
		Capabilities: []byte(old),
		Compat:       []byte(`{}`),
		Origin:       storage.ModelSyncedOrigin,
	}); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{{
		Name: "model-x", ContextLength: 272000, Tools: true, Vision: true, Thinking: true,
	}}}).asLister())
	syncer := New(s, reg, testLogger())

	state, err := syncer.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if state.Providers[0].Updated != 1 {
		t.Errorf("capability backfill did not count as an update: %+v", state.Providers[0])
	}
	m := mustGet(t, s, "custom-openai/model-x")
	assertBlob(t, "capabilities", string(m.Capabilities), map[string]any{
		"streaming": true, "tools": true, "vision": true, "thinking": true,
		// The stale row carries a decision key this build does not know; the
		// backfill preserves it rather than rewriting it.
		"decision": false, "web_search": false, "web_fetch": false, "code_execution": false,
	})
	assertBlob(t, "compat", string(m.Compat), map[string]any{"context_window": 272000})

	state, err = syncer.Run(context.Background())
	if err != nil {
		t.Fatalf("Run 2: %v", err)
	}
	if state.Providers[0].Updated != 0 {
		t.Errorf("capability backfill is not idempotent: Updated=%d", state.Providers[0].Updated)
	}
}

// A pin reserves a capability for the operator; the backfill skips it while
// still repairing the unpinned siblings.
func TestSync_BackfillRespectsCapabilityPins(t *testing.T) {
	s := openStore(t, "acc-a")
	if err := s.PutModel(context.Background(), storage.Model{
		ID: "custom-openai/model-x", ProviderID: "acc-a", Name: "model-x",
		Capabilities: []byte(`{"streaming":true,"tools":false,"vision":false,` +
			`"thinking":false,"pinned":{"tools":true}}`),
		Origin: storage.ModelSyncedOrigin,
	}); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{{
		Name: "model-x", Tools: true, Vision: true, Thinking: true,
	}}}).asLister())

	if _, err := New(s, reg, testLogger()).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	m := mustGet(t, s, "custom-openai/model-x")
	assertBlob(t, "capabilities", string(m.Capabilities), map[string]any{
		"streaming": true, "tools": false, "vision": true, "thinking": true,
		"pinned": map[string]any{"tools": true},
	})
}

// Operator statements about the decision flag survive: a WebUI save (all
// eight keys plus the pin map) and a hand-written partial blob (no
// "streaming" — not the sync's authorship) are both left alone.
// Review Focus 3: an operator-edited context_window (non-zero in the
// compat blob) must survive every sync run.
func TestSync_OperatorContextWindowPinSurvives(t *testing.T) {
	s := openStore(t, "acc-a")
	if err := s.PutModel(context.Background(), storage.Model{
		ID: "custom-openai/glm-5.3-flash", ProviderID: "acc-a", Name: "glm-5.3-flash",
		Capabilities: []byte(`{"vision":true}`),
		Compat:       []byte(`{"thinking_handling":"block","context_window":131072}`),
		Origin:       storage.ModelSyncedOrigin,
	}); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{detectGLM()}}).asLister())

	if _, err := New(s, reg, testLogger()).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	m := mustGet(t, s, "custom-openai/glm-5.3-flash")
	assertBlob(t, "compat", string(m.Compat), map[string]any{
		"thinking_handling": "block", "context_window": 131072,
	})
	assertBlob(t, "capabilities", string(m.Capabilities), map[string]any{"vision": true})
}

// Review Focus 4: a manual-origin row with the same ID must never be
// touched by detection.
func TestSync_ManualRowNeverMerged(t *testing.T) {
	s := openStore(t, "acc-a")
	if err := s.PutModel(context.Background(), storage.Model{
		ID: "custom-openai/glm-5.3-flash", ProviderID: "acc-a", Name: "glm-5.3-flash",
		Capabilities: []byte(`{"tools":false}`), // manual operator choice
		Compat:       []byte(`{"thinking_handling":"block"}`),
		Origin:       storage.ModelManualOrigin,
	}); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{detectGLM()}}).asLister())

	if _, err := New(s, reg, testLogger()).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	m := mustGet(t, s, "custom-openai/glm-5.3-flash")
	assertBlob(t, "capabilities", string(m.Capabilities), map[string]any{"tools": false})
	assertBlob(t, "compat", string(m.Compat), map[string]any{"thinking_handling": "block"})
}

// An existing synced row whose compat blob carries other keys but no
// context_window receives the detected value only — the other keys and a
// non-empty capabilities blob stay untouched.
func TestSync_MergesContextWindowIntoPopulatedCompat(t *testing.T) {
	s := openStore(t, "acc-a")
	if err := s.PutModel(context.Background(), storage.Model{
		ID: "custom-openai/glm-5.3-flash", ProviderID: "acc-a", Name: "glm-5.3-flash",
		Capabilities: []byte(`{"vision":true}`),               // operator blob: untouched
		Compat:       []byte(`{"thinking_handling":"block"}`), // no pin
		Origin:       storage.ModelSyncedOrigin,
	}); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{detectGLM()}}).asLister())

	if _, err := New(s, reg, testLogger()).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	m := mustGet(t, s, "custom-openai/glm-5.3-flash")
	assertBlob(t, "compat", string(m.Compat), map[string]any{
		"thinking_handling": "block", "context_window": 1048576,
	})
	assertBlob(t, "capabilities", string(m.Capabilities), map[string]any{"vision": true})
}

// Repeated runs are idempotent: after detection has been persisted, the
// next run makes no further writes (Updated stays 0).
func TestSync_DetectionMergeIsIdempotent(t *testing.T) {
	s := openStore(t, "acc-a")
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{detectGLM()}}).asLister())
	syncer := New(s, reg, testLogger())

	if _, err := syncer.Run(context.Background()); err != nil {
		t.Fatalf("Run 1: %v", err)
	}
	state, err := syncer.Run(context.Background())
	if err != nil {
		t.Fatalf("Run 2: %v", err)
	}
	if state.Providers[0].Updated != 0 {
		t.Errorf("second run re-wrote rows: Updated=%d", state.Providers[0].Updated)
	}
}

// TestModelSync_CustomProviderWithoutListKeepsManualRows pins the failure
// path per provider row: a custom provider whose own endpoint has no
// /models is skipped with the upstream's reason in the run result, and its
// manual model rows stay untouched (the delete step never runs) — while a
// sibling custom provider with a working list imports under its OWN tag.
func TestModelSync_CustomProviderWithoutListKeepsManualRows(t *testing.T) {
	listless := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %s, want /v1/models", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"message":"model listing is not supported","type":"not_found"}}`)
	}))
	t.Cleanup(listless.Close)
	listing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %s, want /v1/models", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"listed","object":"model"}]}`)
	}))
	t.Cleanup(listing.Close)

	ctx := context.Background()
	s := openStore(t, "custom-a", "custom-b")
	for id, tagInfo := range map[string][3]string{
		// The endpoint lives in the provider row's own config.
		"custom-a": {"custom-a", listless.URL, "custom-a"},
		"custom-b": {"custom-b", listing.URL, "custom-b"},
	} {
		tag, url, name := tagInfo[0], tagInfo[1], tagInfo[2]
		if err := s.PutProvider(ctx, storage.Provider{
			ID: id, Type: "custom-openai", Name: name,
			Config: json.RawMessage(`{"base_url":"` + url + `/v1","tag":"` + tag + `"}`),
		}); err != nil {
			t.Fatalf("PutProvider %s: %v", id, err)
		}
		// Operator-written rows tagged with the provider's own model
		// identity — no sync run may delete them.
		if err := s.PutModel(ctx, storage.Model{
			ID: tag + "/manual-model", ProviderID: id, Name: "manual-model",
		}); err != nil {
			t.Fatalf("PutModel %s: %v", id, err)
		}
	}

	reg := provider.NewRegistry()
	reg.Register(custom.New("custom-a", listless.URL+"/v1", "", provider.Capabilities{}))
	reg.Register(custom.New("custom-b", listing.URL+"/v1", "", provider.Capabilities{}))

	state, err := New(s, reg, testLogger()).Run(ctx)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(state.Providers) != 2 {
		t.Fatalf("providers in state = %+v, want one entry per custom provider", state.Providers)
	}
	byID := map[string]storage.ModelSyncProviderState{}
	for _, ps := range state.Providers {
		byID[ps.ProviderID] = ps
	}
	if ps := byID["custom-a"]; ps.Skipped != 1 {
		t.Errorf("custom-a skipped = %d, want 1", ps.Skipped)
	} else if !strings.Contains(ps.SkippedReason, "model listing is not supported") {
		t.Errorf("custom-a skipped reason = %q, want the upstream's failure reason", ps.SkippedReason)
	}
	if ps := byID["custom-b"]; ps.Skipped != 0 {
		t.Errorf("custom-b skipped = %d (reason %q), want a completed sync", ps.Skipped, ps.SkippedReason)
	}
	for _, id := range []string{"custom-a"} {
		if _, err := s.GetModel(ctx, id+"/manual-model"); err != nil {
			t.Errorf("%s's manual row must survive the failed sync: %v", id, err)
		}
	}
	if _, err := s.GetModel(ctx, "custom-b/manual-model"); err != nil {
		t.Errorf("custom-b's manual row must survive the sync: %v", err)
	}
	// The import carries the provider's OWN tag as its model identity: the
	// row lands at "<custom tag>/<wire name>" — never a type-wide ID.
	imported, err := s.GetModel(ctx, "custom-b/listed")
	if err != nil {
		t.Fatalf("the listed model did not import under the custom tag: %v", err)
	}
	if imported.Origin != storage.ModelSyncedOrigin || imported.Name != "listed" {
		t.Errorf("imported row = %+v, want a synced row carrying the bare wire name", imported)
	}
	if other, err := s.GetModel(ctx, "custom-a/listed"); err == nil {
		t.Errorf("custom-a's skip must not leak the listed row: %+v", other)
	}
}

// TestSync_CustomProvidersKeepTheirOwnModelIdentity pins per-provider model
// identity: a custom provider's tag is its model identity (rows sharing a tag
// are one provider), so two endpoints serving the same wire model name
// import two distinct rows instead of colliding on one type-wide ID.
func TestSync_CustomProvidersKeepTheirOwnModelIdentity(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, "custom-a", "custom-b")
	for id, tag := range map[string]string{"custom-a": "alpha", "custom-b": "beta"} {
		if err := s.PutProvider(ctx, storage.Provider{
			ID: id, Type: "custom-openai", Name: id,
			Config: json.RawMessage(`{"base_url":"https://` + tag + `.example/v1","tag":"` + tag + `"}`),
		}); err != nil {
			t.Fatalf("PutProvider %s: %v", id, err)
		}
	}
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "custom-a", list: []provider.ModelInfo{{Name: "shared-model"}}}).asLister())
	reg.Register((&stubProvider{id: "custom-b", list: []provider.ModelInfo{{Name: "shared-model"}}}).asLister())

	state, err := New(s, reg, testLogger()).Run(ctx)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	for tag, providerID := range map[string]string{"alpha": "custom-a", "beta": "custom-b"} {
		m := mustGet(t, s, tag+"/shared-model")
		if m.ProviderID != providerID || m.Name != "shared-model" {
			t.Errorf("%s row = %+v, want provider %s and wire name shared-model", tag, m, providerID)
		}
	}
	for _, ps := range state.Providers {
		if ps.Added != 1 || ps.Skipped != 0 {
			t.Errorf("provider %s state = %+v, want one added model", ps.ProviderID, ps)
		}
	}
}

func TestSync_TaglessCustomProviderRefused(t *testing.T) {
	// A custom provider row without its model-identity tag has no identity
	// to import under: the run refuses the provider (skip + reason) and
	// imports no row — a model row carries its tag by construction.
	s := openStore(t)
	if err := s.PutProvider(context.Background(), storage.Provider{
		ID: "tagless", Type: "custom-openai", Name: "tagless",
		Config: json.RawMessage(`{"base_url":"https://tagless.example/v1"}`)}); err != nil {
		t.Fatalf("seed tagless provider: %v", err)
	}
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "tagless", list: []provider.ModelInfo{{Name: "unguarded-name"}}}).asLister())

	state, err := New(s, reg, testLogger()).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(state.Providers) != 1 || state.Providers[0].Skipped != 1 {
		t.Fatalf("providers = %+v, want the tagless provider skipped", state.Providers)
	}
	if !strings.Contains(state.Providers[0].SkippedReason, "model-identity tag") {
		t.Errorf("skip reason = %q, want the missing model-identity tag named", state.Providers[0].SkippedReason)
	}
	if _, err := s.GetModel(context.Background(), "tagless/unguarded-name"); !isNotFound(err) {
		t.Errorf("the refused import must leave no row, err = %v", err)
	}
}
