// The ENV-wired web-tool emulator (PROXYLLM_FIRECRAWL_API_KEY) must survive
// provider reloads: every ReloadProviders/ReloadSettings/ReloadFallbacks
// run rebuilds the emulator pool, and dropping the ENV emulator there turns
// every web_search/web_fetch into "unavailable" until the next restart
// whenever no account-backed emulator exists.
package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
	"github.com/tubeof/proxyllm/internal/tools/firecrawl"
)

func TestServer_EnvEmulatorSurvivesProviderReload(t *testing.T) {
	ctx := context.Background()
	cfg := newConfig(t)
	st, err := storage.Open(cfg.Storage)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	// The account-create path seals the api key into the token store.
	ekey := make([]byte, 32)
	for i := range ekey {
		ekey[i] = byte(i + 1)
	}
	if e, err := storage.NewEnvelope(ekey); err != nil {
		t.Fatal(err)
	} else {
		st.SetEnvelope(e)
	}
	if err := st.PutRoutingRule(ctx, storage.RoutingRule{
		ID: "r1", MatchModel: "gpt-5", Chain: []string{"custom-openai"},
		Priority: 100, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	mock := mockprovider.New(t)
	// The emulate-firecrawl policy is a MODEL-row compat fact (the executor
	// reads it from the row, not the request): without it the tool def
	// routes natively and exercises nothing.
	if err := st.EnsureProvider(ctx, "prov-a", "custom-openai", "Mock account"); err != nil {
		t.Fatalf("seed provider row for the model FK: %v", err)
	}
	// The row carries its own base_url so EVERY reload constructs it, and
	// an upstream reload keeps routing to the mock.
	if err := st.PutProvider(ctx, storage.Provider{ID: "prov-a", Type: "custom-openai",
		Name: "Mock account", Config: json.RawMessage(`{"base_url":"` + mock.URL() + `","tag":"prov-a"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutModel(ctx, storage.Model{
		ID: "gpt-5", ProviderID: "prov-a", Name: "gpt-5",
		Compat: json.RawMessage(`{"server_tool_emulation":"emulate-firecrawl"}`),
	}); err != nil {
		t.Fatal(err)
	}

	var fcHits int64
	fc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(&fcHits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":{"web":[{"title":"Go","url":"https://go.dev/"}]}}`))
	}))
	defer fc.Close()

	srv, err := New(&cfg, st, nil,
		WithProvider(mock.Provider("mock-main", providerAllCaps())),
		WithEmulator(firecrawl.NewEmulator(fc.URL, "fc-key", nil)),
		WithMasterKey([]byte("0123456789abcdef0123456789abcdef")),
	)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Bootstrap the admin, aim custom-openai at the mock, then save an
	// account through the console API — that write triggers a provider
	// reload, which rebuilds the emulator pool.
	t.Setenv("PROXYLLM_ALLOW_PRIVATE_PROVIDER_URLS", "1")
	admin := bootstrapAdmin(t, ts)
	checkBody := func(resp *http.Response, what string) *http.Response {
		t.Helper()
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", what, resp.StatusCode, cut200(b))
		}
		return resp
	}
	_ = checkBody(adminCall(t, ts, http.MethodPut, "/api/admin/provider-types/custom-openai/settings",
		`{"settings":{"base_url":"`+mock.URL()+`","tag":"prov-a"}}`, admin), "type settings")
	_ = checkBody(adminCall(t, ts, http.MethodPut, "/api/admin/providers/prov-a",
		`{"type":"custom-openai","name":"Mock account","config":{"base_url":"`+mock.URL()+`"}}`, admin), "provider save")

	// A client key for the API surface (created directly in storage — the
	// keyed-MAC path production wires).
	_, key, kerr := authCreateKey(ctx, st)
	if kerr != nil {
		t.Fatal(kerr)
	}

	// After the reload, an emulated web_search still reaches the ENV emulator.
	mock.Enqueue(mockprovider.NewScript().JSONResponse(http.StatusOK,
		`{"id":"c1","object":"chat.completion","model":"gpt-5","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, nil))
	mock.Enqueue(mockprovider.NewScript().JSONResponse(http.StatusOK,
		`{"id":"c2","object":"chat.completion","model":"gpt-5","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, nil))

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/messages",
		strings.NewReader(`{"model":"gpt-5","max_tokens":128,"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"search go"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("web_search after reload: status = %d — the ENV emulator fell out of the pool", resp.StatusCode)
	}
	if atomic.LoadInt64(&fcHits) == 0 {
		t.Fatalf("web_search after reload did not reach the emulator — the ENV emulator fell out of the pool")
	}
	body, _ := io.ReadAll(resp.Body)
	var msg struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt64(&fcHits) == 0 {
		t.Fatalf("emulation never reached the Firecrawl backend: %+v (%s)", msg.Content, cut200(body))
	}
}

func cut200(b []byte) string {
	if len(b) > 200 {
		return string(b[:200])
	}
	return string(b)
}
