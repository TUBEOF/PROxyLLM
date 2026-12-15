package e2e

// End-to-end acceptance harness: the OFFICIAL
// client SDKs — openai-go v3 and anthropic-sdk-go — drive a fully
// assembled proxy (auth middleware, httpapi, router, executor) over real
// HTTP against a mock upstream. This is the acceptance layer above the
// httpapi tests: it proves the SDK client → proxy → mock-upstream round
// trip works with zero hand-rolled HTTP, the way real clients run against
// PROxyLLM in production.
//
// SDK facts (live-verified against the pinned module sources,
// 2026-09-12):
//   - openai-go base URL carries "/v1" (option.WithBaseURL(srv+"/v1"));
//     retries default to 2 — pinned to 0 for deterministic mock errors.
//   - anthropic-sdk-go base URL is the bare server root; the method path
//     carries /v1/messages. Retries default to 2 — pinned to 0.
//
// Derived from the surface contracts, the compat-policy/route_trace shape, and the
// golden fixtures under testdata/golden/ — never from implementation
// behavior.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	openaiclient "github.com/openai/openai-go/v3"
	openaioption "github.com/openai/openai-go/v3/option"

	"github.com/tubeof/proxyllm/internal/auth"
	"github.com/tubeof/proxyllm/internal/config"
	"github.com/tubeof/proxyllm/internal/pgtest"
	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/server/httpapi"
	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
	ttestutil "github.com/tubeof/proxyllm/internal/translate/testutil"
)

// testMasterKey is a fixed master key for the keyed-MAC client-key hasher in
// tests: production generates or reads one, and these tests only need the
// production WIRING, not production key material.
const testMasterKey = "master-key-material-for-tests"

// env is one assembled proxy-under-test plus the two official SDK clients
// aimed at it. mock-main (OpenAI chat wire, all capabilities) is the sole
// upstream unless a test assembles extra scripted upstreams.
type env struct {
	store  *storage.Store
	mock   *mockprovider.Server
	router *routing.Router
	srv    *httptest.Server
	// h is the underlying httpapi handler (auth middleware already wrapped
	// into srv); it lets benchmark variants re-wrap the same stack with a
	// different middleware configuration without reassembling everything.
	h       http.Handler
	openai  openaiclient.Client
	anthrop anthropic.Client
}

// mockUpstream pairs one scripted upstream with the provider ID it answers
// as.
type mockUpstream struct {
	id   string
	mock *mockprovider.Server
}

// newEnv assembles the default E2E environment: rules "gpt-5" and
// "claude-sonnet-5" → mock-main, one client key, both SDK clients pointed
// at the proxy with retries pinned to 0.
func newEnv(t *testing.T, rules ...routing.Rule) *env {
	t.Helper()
	if len(rules) == 0 {
		rules = []routing.Rule{
			{MatchModel: "gpt-5", Chain: []string{"mock-main"}, Priority: 100, Enabled: true},
			{MatchModel: "claude-sonnet-5", Chain: []string{"mock-main"}, Priority: 100, Enabled: true},
		}
	}
	return newEnvWithUpstreams(t, rules, mockUpstream{id: "mock-main", mock: mockprovider.New(t)})
}

// newEnvWithUpstreams assembles the same stack over the given scripted
// upstreams; the first one is env.mock.
func newEnvWithUpstreams(t *testing.T, rules []routing.Rule, ups ...mockUpstream) *env {
	t.Helper()
	st, err := storage.Open(config.StorageConfig{URL: pgtest.URL(t), DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	reg := provider.NewRegistry()
	for _, u := range ups {
		if err := st.EnsureProvider(ctx, u.id, "custom", u.id); err != nil {
			t.Fatalf("seed provider row %s: %v", u.id, err)
		}
		reg.Register(u.mock.Provider(u.id, provider.Capabilities{
			Streaming: true, Tools: true, Vision: true,
			WebSearch: true, WebFetch: true, CodeExecution: true, Thinking: true,
		}))
	}

	// Linked per-model fallbacks, wired as the shipped server wires them: the
	// source is the model the router routed the request as, and each stored
	// target ID resolves through its model row to provider + wire name.
	fallbacks := map[string][]string{}
	groups, err := st.ListModelFallbacks(ctx)
	if err != nil {
		t.Fatalf("load model fallbacks: %v", err)
	}
	for _, g := range groups {
		fallbacks[g.Source] = g.Targets
	}

	// One shared HealthTracker gates the router and receives executor
	// reports, so both see the same health state.
	health := routing.NewHealthTracker()
	router := routing.NewRouter(routing.Config{Rules: rules, ModelFallbacks: fallbacks},
		routing.WithRegistry(reg), routing.WithHealth(health))
	exec := routing.NewExecutor(routing.ExecutorConfig{
		Registry:             reg,
		Health:               health,
		RetrySleeper:         func(time.Duration) {},
		ModelFallbackSource:  router.RoutedModel,
		ModelFallbackTargets: router.ModelFallbacks,
		ModelFallbackEntry: func(ctx context.Context, modelID string) (routing.ChainEntry, bool) {
			row, err := st.GetModel(ctx, modelID)
			if err != nil || row.ProviderID == "" {
				return routing.ChainEntry{}, false
			}
			return routing.ChainEntry{ProviderID: row.ProviderID, Model: row.Name}, true
		},
	})

	h := httpapi.New(httpapi.Params{Store: st, Router: router, Executor: exec})

	// Production parity: main derives the client-key hasher from
	// the master key, so a store without one would write legacy Argon2id rows and
	// every authenticated request in this suite would pay the KDF — a cost no
	// production request pays, and one that made the latency budgets measure the
	// wrong thing entirely.
	st.SetKeyHasher(storage.NewKeyHasher([]byte(testMasterKey)))
	_, key, err := auth.CreateClientKey(ctx, st, "e2e-test")
	if err != nil {
		t.Fatalf("create client key: %v", err)
	}

	// Neutralize ambient Claude Code credentials: this process runs inside a
	// Claude Code environment, so ANTHROPIC_AUTH_TOKEN/ANTHROPIC_BASE_URL are
	// typically set. The SDK folds the env token into a default
	// `Authorization: Bearer ...` header that survives our WithAPIKey option
	// (which only adds X-Api-Key), and the proxy's documented header
	// precedence (Bearer wins) would then authenticate the AMBIENT
	// token instead of the test key. Empty string suppresses the env default
	// (LookupEnv + `v != ""` guard in the SDK's DefaultClientOptions).
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")

	// OpenAI SDK env note: OPENAI_API_KEY/OPENAI_BASE_URL are deliberately NOT
	// neutralized. Unlike the anthropic SDK (see above), openai-go's
	// option.WithAPIKey/WithBaseURL use last-wins FIELD semantics — they
	// overwrite the APIKey/BaseURL fields themselves, so caller options always
	// supersede any ambient env default. Verified against the pinned module
	// source (client.go applyOptions / DefaultClientOptions).

	srv := httptest.NewServer(auth.NewMiddleware(st).Wrap(h))
	t.Cleanup(srv.Close)

	// Payload capture runs OFF the request path, so it can outlive the request
	// that triggered it — and cleanups are LIFO, so registering this last makes it
	// run FIRST, before the store closes and before TempDir removes the directory
	// the database lives in. Without it a slow runner can fail the cleanup with
	// "directory not empty" (observed on CI).
	t.Cleanup(func() { httpapi.WaitForPendingCaptures(5 * time.Second) })

	e := &env{
		store: st, mock: ups[0].mock, router: router, srv: srv, h: h,
		// OpenAI SDK: base URL carries /v1; retries pinned 0 (default 2
		// would re-drive mock scripts and break deterministic error tests).
		openai: openaiclient.NewClient(
			openaioption.WithBaseURL(srv.URL+"/v1"),
			openaioption.WithAPIKey(key),
			openaioption.WithMaxRetries(0),
		),
		// Anthropic SDK: bare server root — the method path carries
		// /v1/messages; retries pinned 0.
		anthrop: anthropic.NewClient(
			option.WithBaseURL(srv.URL),
			option.WithAPIKey(key),
			option.WithMaxRetries(0),
		),
	}
	return e
}

// seedModel stores one model row (compat config) for the FK provider.
func (e *env) seedModel(t *testing.T, id string, compat json.RawMessage) {
	t.Helper()
	if err := e.store.PutModel(context.Background(), storage.Model{
		ID:         id,
		ProviderID: "mock-main",
		Name:       id,
		Compat:     compat,
	}); err != nil {
		t.Fatalf("seed model %s: %v", id, err)
	}
}

// putModelFallbacks stores source's linked target models and swaps the
// router's live map, as the admin write's reload hook does.
func (e *env) putModelFallbacks(t *testing.T, source string, targets []string) {
	t.Helper()
	ctx := context.Background()
	if err := e.store.PutModelFallbacks(ctx, source, targets); err != nil {
		t.Fatalf("PutModelFallbacks %s: %v", source, err)
	}
	groups, err := e.store.ListModelFallbacks(ctx)
	if err != nil {
		t.Fatalf("ListModelFallbacks: %v", err)
	}
	lists := make(map[string][]string, len(groups))
	for _, g := range groups {
		lists[g.Source] = g.Targets
	}
	e.router.SetModelFallbacks(lists)
}

// requestLogs reads every stored request_logs row (newest first).
func (e *env) requestLogs(t *testing.T) []storage.RequestLog {
	t.Helper()
	logs, err := e.store.ListRequestLogs(context.Background(), 50)
	if err != nil {
		t.Fatalf("ListRequestLogs: %v", err)
	}
	return logs
}

// golden loads one golden fixture (relative to testdata/golden/).
func golden(t *testing.T, rel string) []byte {
	t.Helper()
	return ttestutil.LoadGolden(t, rel)
}

// chatResponseBody is the golden non-streaming upstream chat answer
// (testdata/golden/openai/chat-response.json verbatim): chatcmpl-abc123,
// assistant text + one tool_call (get_weather), finish_reason tool_calls,
// usage 1250/77. Every round-trip test asserts against these canonical
// values — the harness never invents its own wire shapes.
func chatResponseBody(t *testing.T) string {
	t.Helper()
	return string(golden(t, "openai/chat-response.json"))
}

// chatStreamScript is the golden chat stream (relayed deltas + terminal
// usage frame), scripted as one SSE script.
func (e *env) chatStreamScript(t *testing.T) *mockprovider.Script {
	t.Helper()
	return mockSSE(t, string(golden(t, "openai/chat-stream.sse")))
}

// mockJSON builds one scripted JSON upstream response.
func mockJSON(t *testing.T, status int, body string) *mockprovider.Script {
	t.Helper()
	s := mockprovider.NewScript()
	return s.JSONResponse(status, body, nil)
}

// mockSSE builds one scripted SSE upstream response from raw frames.
func mockSSE(t *testing.T, raw string) *mockprovider.Script {
	t.Helper()
	s := mockprovider.NewScript()
	return s.SSEFrames(raw)
}

// traceCompatEvent scans a request_logs route_trace for one compat_policy
// event with the given setting/value pair (the trace shape is
// {"events":[{"type":"compat_policy","from":<setting>,"to":<value>}]}).
func traceCompatEvent(t *testing.T, raw json.RawMessage, setting, value string) bool {
	t.Helper()
	var trace struct {
		Events []struct {
			Type string `json:"type"`
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"events"`
	}
	if err := json.Unmarshal(raw, &trace); err != nil {
		t.Fatalf("route_trace not JSON: %v (%s)", err, raw)
	}
	for _, ev := range trace.Events {
		if ev.Type == "compat_policy" && ev.From == setting && ev.To == value {
			return true
		}
	}
	return false
}

// httpNoRouteStatus proves the 4xx discipline with the SDK's own error
// type (a helper used by the no-route tests).
func httpNoRouteStatus(t *testing.T, err error) int {
	t.Helper()
	var apiErr *openaiclient.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("SDK returned %v, want an API error", err)
	}
	return apiErr.StatusCode
}

// httpStatusOfAnthropic extracts the HTTP status from an Anthropic SDK
// error.
func httpStatusOfAnthropic(t *testing.T, err error) int {
	t.Helper()
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("SDK returned %v, want an API error", err)
	}
	return apiErr.StatusCode
}
