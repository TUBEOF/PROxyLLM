package webui

// Statistics and pricing admin API tests: auth/CSRF gates, aggregate response
// contract, additive log filters/fields, validation and data-minimisation
// (no error text, route_trace, usage blob or payloads in the stats body).

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/storage"
)

func i64p(v int64) *int64   { return &v }
func strp(v string) *string { return &v }

func TestStatsAndPricing_RequireSessionAndCSRF(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	for _, path := range []string{
		"/api/admin/stats?since=1&until=2",
		"/api/admin/pricing",
	} {
		w := e.call(t, http.MethodGet, path, "", "")
		assertStatus(t, w, http.StatusUnauthorized, "unauthenticated GET "+path)
	}
	// Mutation with a valid session but no CSRF token is refused.
	w := e.call(t, http.MethodPut, "/api/admin/pricing",
		`{"provider":"p","model":"m","input_usd_per_million":1,"output_usd_per_million":1}`,
		s.cookieHeader())
	assertStatus(t, w, http.StatusForbidden, "pricing PUT without CSRF")
	w = e.call(t, http.MethodDelete, "/api/admin/pricing?provider=p&model=m", "", s.cookieHeader())
	assertStatus(t, w, http.StatusForbidden, "pricing DELETE without CSRF")
}

func TestPricing_CRUDAndValidation(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	// Seeded rows are listed with their source URL/date.
	w := e.authedCall(t, http.MethodGet, "/api/admin/pricing", "", s)
	assertStatus(t, w, http.StatusOK, "list pricing")
	var list struct {
		Pricing []pricingDTO `json:"pricing"`
	}
	decodeJSON(t, w, &list)
	found := false
	for _, p := range list.Pricing {
		if p.Provider == "anthropic" && p.Model == "claude-sonnet-5" {
			found = true
			if p.InputUSDPerMillion == nil || *p.InputUSDPerMillion != 2 ||
				p.OutputUSDPerMillion == nil || *p.OutputUSDPerMillion != 10 ||
				p.CacheCreationUSDPerMillion == nil || *p.CacheCreationUSDPerMillion != 2.5 ||
				!strings.Contains(p.Source, "platform.claude.com") {
				t.Errorf("seed row = %+v", p)
			}
		}
	}
	if !found {
		t.Fatal("seeded anthropic/claude-sonnet-5 row missing")
	}

	// Upsert an override; omitted source becomes manual.
	w = e.authedCall(t, http.MethodPut, "/api/admin/pricing",
		`{"provider":"anthropic","model":"claude-sonnet-5","input_usd_per_million":9,"output_usd_per_million":18,"cache_read_usd_per_million":0.9,"cache_creation_usd_per_million":null}`, s)
	assertStatus(t, w, http.StatusOK, "put pricing")
	w = e.authedCall(t, http.MethodGet, "/api/admin/pricing", "", s)
	assertStatus(t, w, http.StatusOK, "list pricing after put")
	list.Pricing = nil
	decodeJSON(t, w, &list)
	for _, p := range list.Pricing {
		if p.Provider == "anthropic" && p.Model == "claude-sonnet-5" {
			if p.InputUSDPerMillion == nil || *p.InputUSDPerMillion != 9 ||
				p.OutputUSDPerMillion == nil || *p.OutputUSDPerMillion != 18 ||
				p.CacheReadUSDPerMillion == nil || *p.CacheReadUSDPerMillion != 0.9 ||
				p.CacheCreationUSDPerMillion != nil ||
				p.Source != "manual" || p.UpdatedAt <= 0 {
				t.Errorf("override row = %+v", p)
			}
		}
	}

	// Wildcard provider is accepted for a manual model price.
	w = e.authedCall(t, http.MethodPut, "/api/admin/pricing",
		`{"provider":"*","model":"custom-model","input_usd_per_million":1,"output_usd_per_million":2,"source":"my sheet"}`, s)
	assertStatus(t, w, http.StatusOK, "put wildcard pricing")

	for _, body := range []string{
		`{"provider":"p","input_usd_per_million":1,"output_usd_per_million":1}`,
		`{"provider":"p","model":"m","input_usd_per_million":-1,"output_usd_per_million":1}`,
		`{"provider":"p","model":"m","input_usd_per_million":1}`,
		`{"provider":"p","model":"m","input_usd_per_million":null,"output_usd_per_million":1}`,
		`{"provider":"p","model":"m","input_usd_per_million":1,"output_usd_per_million":1,"bogus":true}`,
	} {
		w = e.authedCall(t, http.MethodPut, "/api/admin/pricing", body, s)
		assertStatus(t, w, http.StatusBadRequest, "invalid pricing PUT "+body)
	}

	w = e.authedCall(t, http.MethodDelete, "/api/admin/pricing?provider=anthropic&model=claude-sonnet-5", "", s)
	assertStatus(t, w, http.StatusOK, "delete pricing")
	w = e.authedCall(t, http.MethodDelete, "/api/admin/pricing?provider=anthropic&model=claude-sonnet-5", "", s)
	assertStatus(t, w, http.StatusNotFound, "delete missing pricing")
	w = e.authedCall(t, http.MethodDelete, "/api/admin/pricing?provider=anthropic", "", s)
	assertStatus(t, w, http.StatusBadRequest, "delete missing model")
}

func seedStatsAdminRows(t *testing.T, e *adminEnv) int64 {
	t.Helper()
	ctx := context.Background()
	if err := e.st.EnsureProvider(ctx, "acc-anth", "anthropic", "Anthropic"); err != nil {
		t.Fatal(err)
	}
	base := int64(1_798_416_000) // 2026-12-28 00:00:00 UTC
	if _, err := e.st.InsertRequestLog(ctx, storage.RequestLog{
		Timestamp: base, ClientKeyID: "key-a", ProviderID: "acc-anth",
		Model: "claude-sonnet-5", ServedModel: strp("claude-sonnet-5"),
		Protocol: "anthropic", Status: 200, LatencyMS: 1000,
		TTFTMS: i64p(200), GenerationMS: i64p(800), StopReason: strp("end_turn"),
		ToolCalls:           i64p(1),
		Usage:               json.RawMessage(`{"input_tokens":1000000,"output_tokens":100000,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"reasoning_tokens":0}`),
		CacheCreationTokens: i64p(0), ReasoningTokens: i64p(0),
		WebSearchRequests: i64p(0), WebFetchRequests: i64p(0),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.InsertRequestLog(ctx, storage.RequestLog{
		Timestamp: base + 3600, ClientKeyID: "key-b", ProviderID: "acc-anth",
		Model: "claude-sonnet-5", Protocol: "anthropic", Status: 500,
		LatencyMS: 300, ErrorRedacted: "SECRET_ERROR_TEXT upstream 500",
		ErrorClass: strp("server_error"),
	}); err != nil {
		t.Fatal(err)
	}
	return base
}

func TestStats_HandlerAggregateAndMinimisation(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	base := seedStatsAdminRows(t, e)

	w := e.authedCall(t, http.MethodGet,
		fmt.Sprintf("/api/admin/stats?since=%d&until=%d&bucket=hour", base-1, base+7200), "", s)
	assertStatus(t, w, http.StatusOK, "stats")
	raw := w.Body.String()
	// The aggregate must never leak captured error text, traces, usage blobs
	// or payload fields.
	for _, forbidden := range []string{"SECRET_ERROR_TEXT", "route_trace", "client_request", "client_response"} {
		if strings.Contains(raw, forbidden) {
			t.Errorf("stats response leaks %q: %s", forbidden, raw)
		}
	}

	var res storage.StatsResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("stats not JSON: %v (%s)", err, raw)
	}
	if res.Totals.Requests != 2 || res.Totals.Failures != 1 {
		t.Errorf("totals = %+v", res.Totals)
	}
	if res.Totals.Cost.EstimatedUSD == nil ||
		math.Abs(*res.Totals.Cost.EstimatedUSD-(2+1)) > 1e-9 { // $2 input + $1 output
		t.Errorf("estimated cost = %v, want 3", res.Totals.Cost.EstimatedUSD)
	}
	if res.Totals.Cost.UnknownPriceRequests != 0 || res.Totals.Cost.MissingUsageRequests != 1 {
		t.Errorf("cost counts = %+v", res.Totals.Cost)
	}
	if len(res.Buckets) != 2 {
		t.Errorf("buckets = %d, want 2 hours", len(res.Buckets))
	}
	if res.Breakdowns.Models.Total != 1 || res.Breakdowns.Providers.Total != 1 ||
		res.Breakdowns.Keys.Total != 2 || res.Breakdowns.ErrorClasses.Total != 1 {
		t.Errorf("breakdowns = %+v", res.Breakdowns)
	}

	// Additive filters: model + status class + tool.
	w = e.authedCall(t, http.MethodGet,
		fmt.Sprintf("/api/admin/stats?since=%d&until=%d&model=claude-sonnet-5&status_class=5xx", base-1, base+7200), "", s)
	assertStatus(t, w, http.StatusOK, "stats filtered status class")
	res = storage.StatsResult{}
	decodeJSON(t, w, &res)
	if res.Totals.Requests != 1 || res.Totals.Failures != 1 {
		t.Errorf("status_class filter = %+v", res.Totals)
	}
	w = e.authedCall(t, http.MethodGet,
		fmt.Sprintf("/api/admin/stats?since=%d&until=%d&tool=client", base-1, base+7200), "", s)
	assertStatus(t, w, http.StatusOK, "stats filtered tool")
	res = storage.StatsResult{}
	decodeJSON(t, w, &res)
	if res.Totals.Requests != 1 {
		t.Errorf("tool filter = %+v", res.Totals)
	}

	// Pagination echo and deterministic paging.
	w = e.authedCall(t, http.MethodGet,
		fmt.Sprintf("/api/admin/stats?since=%d&until=%d&limit=1&offset=1", base-1, base+7200), "", s)
	assertStatus(t, w, http.StatusOK, "stats paged")
	res = storage.StatsResult{}
	decodeJSON(t, w, &res)
	if res.Limit != 1 || res.Offset != 1 || res.Breakdowns.Keys.Total != 2 || len(res.Breakdowns.Keys.Entries) != 1 {
		t.Errorf("paged stats = limit %d offset %d keys %+v", res.Limit, res.Offset, res.Breakdowns.Keys)
	}
}

func TestStats_Validation(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	for _, query := range []string{
		"",
		"?since=100",
		"?until=100",
		"?since=200&until=100",
		"?since=1&until=100&bucket=minute",
		"?since=1&until=100&status_class=6xx",
		"?since=1&until=100&status_class=4x",
		"?since=1&until=100&tool=bogus",
		"?since=1&until=100&limit=abc",
		"?since=1&until=100&limit=-1",
		"?since=1&until=100&limit=0",
		"?since=1&until=100&offset=abc",
		"?since=1&until=100&offset=-1",
		"?since=1&until=100&status=abc",
		"?since=1&until=100&status=-1",
		"?since=1&until=100000000&bucket=hour",
	} {
		w := e.authedCall(t, http.MethodGet, "/api/admin/stats"+query, "", s)
		assertStatus(t, w, http.StatusBadRequest, "stats validation "+query)
	}
}

func TestLogs_AdditiveFieldsAndFilters(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()
	base := int64(1_798_416_000)

	if _, err := e.st.InsertRequestLog(ctx, storage.RequestLog{
		Timestamp: base, ClientKeyID: "key-new", ProviderID: "acc",
		Model: "claude-sonnet-5", ServedModel: strp("claude-sonnet-5-wire"),
		Protocol: "anthropic", Status: 500, LatencyMS: 900,
		TTFTMS: i64p(120), GenerationMS: i64p(780), StopReason: strp("end_turn"),
		ToolCalls: i64p(2), WebSearchRequests: i64p(1), WebFetchRequests: i64p(0),
		ReasoningTokens: i64p(3), CacheCreationTokens: i64p(4),
		ErrorClass: strp("server_error"),
		RouteTrace: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	// Old-style row: no tracking columns.
	if _, err := e.st.InsertRequestLog(ctx, storage.RequestLog{
		Timestamp: base + 1, ClientKeyID: "key-old", Model: "old-model",
		Status: 200, LatencyMS: 10, RouteTrace: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}

	fetch := func(query string) []logDTO {
		t.Helper()
		w := e.authedCall(t, http.MethodGet, "/api/admin/logs"+query, "", s)
		assertStatus(t, w, http.StatusOK, "logs "+query)
		var res struct {
			Logs  []logDTO `json:"logs"`
			Total int      `json:"total"`
		}
		decodeJSON(t, w, &res)
		return res.Logs
	}
	got := fetch("?served_model=claude-sonnet-5-wire")
	if len(got) != 1 || got[0].ServedModel == nil || *got[0].ServedModel != "claude-sonnet-5-wire" ||
		got[0].TTFTMS == nil || *got[0].TTFTMS != 120 || got[0].ToolCalls == nil || *got[0].ToolCalls != 2 ||
		got[0].ErrorClass == nil || *got[0].ErrorClass != "server_error" ||
		got[0].ReasoningTokens == nil || *got[0].ReasoningTokens != 3 {
		t.Errorf("served_model filter row = %+v", got)
	}
	got = fetch("?client_key_id=key-new&protocol=anthropic&status_class=5xx&tool=client")
	if len(got) != 1 || got[0].ClientKeyID != "key-new" {
		t.Errorf("combined additive filter = %+v", got)
	}
	got = fetch("?tool=web_search")
	if len(got) != 1 || got[0].Model != "claude-sonnet-5" {
		t.Errorf("tool=web_search filter = %+v", got)
	}

	// The pre-v11 row carries explicit nulls, not zeros.
	w := e.authedCall(t, http.MethodGet, "/api/admin/logs?model=old-model", "", s)
	assertStatus(t, w, http.StatusOK, "logs old row")
	var raw struct {
		Logs []map[string]json.RawMessage `json:"logs"`
	}
	decodeJSON(t, w, &raw)
	if len(raw.Logs) != 1 {
		t.Fatalf("old row logs = %d, want 1", len(raw.Logs))
	}
	for _, key := range []string{"ttft_ms", "generation_ms", "stop_reason", "served_model", "tool_calls", "error_class", "reasoning_tokens", "cache_creation_tokens", "web_search_requests", "web_fetch_requests", "usage_input_cache_scope"} {
		v, ok := raw.Logs[0][key]
		if !ok || string(v) != "null" {
			t.Errorf("old row %s = %s (present=%v), want null", key, v, ok)
		}
	}

	for _, query := range []string{"?status_class=4x", "?tool=bogus", "?limit=-1", "?offset=-1", "?status=-1"} {
		w := e.authedCall(t, http.MethodGet, "/api/admin/logs"+query, "", s)
		assertStatus(t, w, http.StatusBadRequest, "logs invalid "+query)
	}
}
