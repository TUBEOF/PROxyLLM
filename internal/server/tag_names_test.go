package server

// A provider's additional names (specs: a request for "<name>/<model>"
// routes exactly like "<tag>/<model>") must be live whenever the router is:
// at assembly the map is built with the stored rows, and every write that
// changes a row's names reaches the LIVE router through its reload hook —
// the provider reload, not only the settings one.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
)

// seedTagAliasServer assembles a server over a store holding one custom
// provider row (own endpoint, own tag) plus a rule for its main-prefix
// model. names seeds the row's tag_names field.
func seedTagAliasServer(t *testing.T, names string) (*httptest.Server, *mockprovider.Server, *storage.Store) {
	t.Helper()
	ctx := context.Background()
	cfg := newConfig(t)
	t.Setenv("PROXYLLM_ALLOW_PRIVATE_PROVIDER_URLS", "1")

	st, err := storage.Open(cfg.Storage)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mock := mockprovider.New(t)
	cfgBlob := fmt.Sprintf(`{"base_url":%q,"tag":"custom-a"%s,"capabilities":{"streaming":true,"tools":true}}`,
		mock.URL(), names)
	if err := st.PutProvider(ctx, storage.Provider{
		ID: "custom-a", Type: "custom-openai", Name: "Custom A",
		Config: json.RawMessage(cfgBlob),
	}); err != nil {
		t.Fatalf("put provider: %v", err)
	}
	if err := st.PutRoutingRule(ctx, storage.RoutingRule{
		ID: "r1", MatchModel: "custom-a/gpt-5", Chain: []string{"custom-a"}, Priority: 100, Enabled: true,
	}); err != nil {
		t.Fatalf("put rule: %v", err)
	}

	srv, err := New(&cfg, st, nil, WithMasterKey(wiringMasterKey(t)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, mock, st
}

// chatThrough sends one chat completion and returns the response status and
// body.
func chatThrough(t *testing.T, ts *httptest.Server, key, model string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions",
		strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, model)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, ensureBodyClosed(t, resp)
}

// Assembly: an additional name stored in the row's config is loaded into
// the router at startup — a request spelled "<name>/<model>" routes exactly
// like the main-prefix model.
func TestServer_AdditionalNameLoadsAtAssembly(t *testing.T) {
	ts, mock, st := seedTagAliasServer(t, `,"tag_names":["axname"]`)
	ctx := context.Background()
	_, key, err := authCreateKey(ctx, st)
	if err != nil {
		t.Fatalf("create key: %v", err)
	}

	mock.Enqueue(mockprovider.NewScript().JSONResponse(http.StatusOK,
		`{"id":"c","object":"chat.completion","model":"gpt-5","choices":[{"index":0,"message":{"role":"assistant","content":"via-name"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, nil))
	status, body := chatThrough(t, ts, key, "axname/gpt-5")
	if status != http.StatusOK {
		t.Fatalf("chat via additional name: status %d, body %s", status, body)
	}
	sent := false
	for _, r := range mock.Requests() {
		if strings.Contains(r.Body, `"model":"gpt-5"`) {
			sent = true
		}
	}
	if !sent {
		t.Errorf("the additional name did not route to the provider's model: %v", mock.Requests())
	}
}

// A provider write that changes a row's additional names reaches the live
// router through the PROVIDER reload — the same request routes under the
// new name after the write, without a settings reload and without restart.
func TestServer_ProviderWriteReloadsAdditionalNames(t *testing.T) {
	ts, mock, st := seedTagAliasServer(t, "")
	ctx := context.Background()
	_, key, err := authCreateKey(ctx, st)
	if err != nil {
		t.Fatalf("create key: %v", err)
	}

	login := bootstrapAdmin(t, ts)

	// Before: the name is unknown — no route.
	if status, body := chatThrough(t, ts, key, "axname/gpt-5"); status == http.StatusOK {
		t.Fatalf("a request under the not-yet-saved additional name routed (status body %s)", body)
	}

	row, err := st.GetProvider(ctx, "custom-a")
	if err != nil {
		t.Fatalf("read the stored row: %v", err)
	}
	// The write carries an additional name with the row's own config —
	// exactly the console edit that reloads providers but not settings.
	var blob map[string]json.RawMessage
	if err := json.Unmarshal(row.Config, &blob); err != nil {
		t.Fatalf("row config: %v", err)
	}
	blob["tag_names"] = json.RawMessage(`["axname"]`)
	names, err := json.Marshal(blob)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	resp := adminCall(t, ts, http.MethodPut, "/api/admin/providers/custom-a",
		fmt.Sprintf(`{"type":"custom-openai","name":"Custom A","config":%s}`, names), login)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("provider write: status %d, body %s", resp.StatusCode, ensureBodyClosed(t, resp))
	}
	_ = ensureBodyClosed(t, resp)

	mock.Enqueue(mockprovider.NewScript().JSONResponse(http.StatusOK,
		`{"id":"c","object":"chat.completion","model":"gpt-5","choices":[{"index":0,"message":{"role":"assistant","content":"via-name"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, nil))
	status, body := chatThrough(t, ts, key, "axname/gpt-5")
	if status != http.StatusOK {
		t.Fatalf("chat via the additional name after the provider write: status %d, body %s", status, body)
	}
	sent := false
	for _, r := range mock.Requests() {
		if strings.Contains(r.Body, `"model":"gpt-5"`) {
			sent = true
		}
	}
	if !sent {
		t.Errorf("the reloaded name did not route to the provider's model: %v", mock.Requests())
	}
}
