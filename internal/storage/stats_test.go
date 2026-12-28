package storage

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"
)

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func seedStatsRows(t *testing.T, s *Store) int64 {
	t.Helper()
	ctx := context.Background()
	if err := s.EnsureProvider(ctx, "acc-anth", "anthropic", "Anthropic"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureProvider(ctx, "acc-oll", "ollama-cloud", "Ollama Cloud"); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC).Unix()
	rows := []RequestLog{
		{ // 1: priced Anthropic request with full tracking
			Timestamp: base, ClientKeyID: "key-a", ProviderID: "acc-anth",
			Model: "claude-sonnet-5", ServedModel: str("claude-sonnet-5"),
			Protocol: "anthropic", Status: 200, LatencyMS: 1000,
			TTFTMS: i64(200), GenerationMS: i64(800), StopReason: str("end_turn"),
			ToolCalls:           i64(2),
			Usage:               json.RawMessage(`{"input_tokens":1000000,"output_tokens":100000,"cache_read_input_tokens":500000,"cache_creation_input_tokens":200000,"reasoning_tokens":1000,"web_search_requests":0,"web_fetch_requests":0}`),
			CacheCreationTokens: i64(200000), ReasoningTokens: i64(1000),
			WebSearchRequests: i64(0), WebFetchRequests: i64(0),
		},
		{ // 2: failed request with no usage
			Timestamp: base + 10, ClientKeyID: "key-b", ProviderID: "acc-anth",
			Model: "claude-sonnet-5", Protocol: "anthropic", Status: 500,
			LatencyMS: 200, ErrorRedacted: "upstream 500", ErrorClass: str("server_error"),
		},
		{ // 3: priced Ollama request with web tool call
			Timestamp: base + 20, ClientKeyID: "key-a", ProviderID: "acc-oll",
			Model: "glm-5.3", ServedModel: str("glm-5.3"),
			Protocol: "openai", Status: 200, LatencyMS: 300,
			TTFTMS: i64(100), GenerationMS: i64(200), ToolCalls: i64(0),
			Usage:               json.RawMessage(`{"input_tokens":1000000,"output_tokens":250000,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"reasoning_tokens":0,"web_search_requests":1,"web_fetch_requests":0}`),
			CacheCreationTokens: i64(0), ReasoningTokens: i64(0),
			WebSearchRequests: i64(1), WebFetchRequests: i64(0),
		},
		{ // 4: unknown model price
			Timestamp: base + 30, ClientKeyID: "key-b", ProviderID: "acc-oll",
			Model: "unknown-model", Protocol: "openai", Status: 200,
			LatencyMS: 400, ToolCalls: i64(1),
			Usage:               json.RawMessage(`{"input_tokens":1000,"output_tokens":100,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"reasoning_tokens":0,"web_search_requests":0,"web_fetch_requests":0}`),
			CacheCreationTokens: i64(0), ReasoningTokens: i64(0),
			WebSearchRequests: i64(0), WebFetchRequests: i64(0),
		},
	}
	for _, r := range rows {
		if _, err := s.InsertRequestLog(ctx, r); err != nil {
			t.Fatalf("insert row: %v", err)
		}
	}
	// 5: a legacy row (only old columns populated, so the tracking columns
	// are NULL) with usage JSON that still contributes input/output/cache-read
	// tokens and cost.
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO request_logs (ts, client_key_id, provider_id, model, status, latency_ms, usage, route_trace, error_redacted)
		VALUES (to_timestamp($1::bigint), 'key-a', 'acc-anth', 'claude-sonnet-5', 200, 500,
		        '{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}', '{}', '')`,
		base+40); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	return base
}

func TestQueryStats_TotalsBucketsAndBreakdowns(t *testing.T) {
	s := openTokenStore(t)
	base := seedStatsRows(t, s)
	ctx := context.Background()

	res, err := s.QueryStats(ctx, RequestLogFilter{Since: base - 3600, Until: base + 3600}, StatsBucketHour, 100, 0)
	if err != nil {
		t.Fatalf("QueryStats: %v", err)
	}
	tot := res.Totals
	if tot.Requests != 5 || tot.Failures != 1 || tot.ErrorRate == nil || !approx(*tot.ErrorRate, 0.2) {
		t.Errorf("requests/failures/error_rate = %d/%d/%v, want 5/1/0.2", tot.Requests, tot.Failures, tot.ErrorRate)
	}
	tok := tot.Tokens
	if tok.UsageRecorded != 4 || tok.UsageMissing != 1 {
		t.Errorf("usage recorded/missing = %d/%d, want 4/1", tok.UsageRecorded, tok.UsageMissing)
	}
	if tok.InputTokens == nil || *tok.InputTokens != 2001010 ||
		tok.OutputTokens == nil || *tok.OutputTokens != 350105 ||
		tok.CacheReadTokens == nil || *tok.CacheReadTokens != 500000 {
		t.Errorf("usage-JSON tokens = in %v out %v cache %v", tok.InputTokens, tok.OutputTokens, tok.CacheReadTokens)
	}
	if tok.CacheCreationTokens == nil || *tok.CacheCreationTokens != 200000 ||
		tok.CacheCreationRecorded != 4 || tok.CacheCreationMissing != 1 {
		t.Errorf("cache creation = %v rec %d miss %d", tok.CacheCreationTokens, tok.CacheCreationRecorded, tok.CacheCreationMissing)
	}
	if tok.ReasoningTokens == nil || *tok.ReasoningTokens != 1000 ||
		tok.ReasoningRecorded != 3 || tok.ReasoningMissing != 2 {
		t.Errorf("reasoning = %v rec %d miss %d", tok.ReasoningTokens, tok.ReasoningRecorded, tok.ReasoningMissing)
	}
	if tok.WebSearchRequests == nil || *tok.WebSearchRequests != 1 ||
		tok.WebSearchRecorded != 3 || tok.WebSearchMissing != 2 {
		t.Errorf("web search = %v rec %d miss %d", tok.WebSearchRequests, tok.WebSearchRecorded, tok.WebSearchMissing)
	}
	if tok.WebFetchRequests == nil || *tok.WebFetchRequests != 0 ||
		tok.WebFetchRecorded != 3 || tok.WebFetchMissing != 2 {
		t.Errorf("web fetch = %v rec %d miss %d", tok.WebFetchRequests, tok.WebFetchRecorded, tok.WebFetchMissing)
	}

	cost := tot.Cost
	if !cost.IsEstimate || cost.Currency != "USD" || cost.Basis != "current_price_table" {
		t.Errorf("cost label = %+v", cost)
	}
	if cost.EstimatedUSD == nil || !approx(*cost.EstimatedUSD, 6.10007) {
		t.Errorf("estimated cost = %v, want 6.10007", cost.EstimatedUSD)
	}
	if cost.PricedRequests != 3 || cost.UnknownPriceRequests != 1 ||
		cost.IncompletePriceRequests != 0 || cost.MissingUsageRequests != 1 {
		t.Errorf("cost counts = %+v", cost)
	}
	if cost.ExclusiveInputRequests != 2 || cost.InclusiveReadInputRequests != 2 ||
		cost.InclusiveReadWriteInputRequests != 0 || cost.UnknownNormalizationRequests != 0 {
		t.Errorf("normalization counts = %+v", cost)
	}

	if tot.TTFTMS.Recorded != 2 || tot.TTFTMS.Missing != 3 ||
		tot.TTFTMS.P50 == nil || *tot.TTFTMS.P50 != 100 ||
		tot.TTFTMS.P95 == nil || *tot.TTFTMS.P95 != 200 {
		t.Errorf("ttft = %+v, want p50 100 p95 200 rec 2 miss 3", tot.TTFTMS)
	}
	if tot.LatencyMS.Recorded != 5 || tot.LatencyMS.P50 == nil || *tot.LatencyMS.P50 != 400 ||
		tot.LatencyMS.P95 == nil || *tot.LatencyMS.P95 != 1000 {
		t.Errorf("latency = %+v, want p50 400 p95 1000", tot.LatencyMS)
	}
	if tot.GenerationMS.Recorded != 2 || tot.GenerationMS.Missing != 3 ||
		tot.GenerationMS.P50 == nil || *tot.GenerationMS.P50 != 200 ||
		tot.GenerationMS.P95 == nil || *tot.GenerationMS.P95 != 800 {
		t.Errorf("generation = %+v, want p50 200 p95 800", tot.GenerationMS)
	}
	if tot.Throughput.OutputTokensPerSecond == nil || !approx(*tot.Throughput.OutputTokensPerSecond, 350000) ||
		tot.Throughput.BasedOnRequests != 2 || tot.Throughput.ExcludedRequests != 3 ||
		tot.Throughput.Basis != "output_tokens_per_second_over_generation_time" {
		t.Errorf("throughput = %+v, want 350000 tok/s over 2 rows", tot.Throughput)
	}
	if tot.Tools.ClientToolCalls == nil || *tot.Tools.ClientToolCalls != 3 ||
		tot.Tools.ClientToolCallsRecorded != 3 || tot.Tools.ClientToolCallsMissing != 2 ||
		tot.Tools.RequestsWithClientTools != 2 || tot.Tools.RequestsWithWebTools != 1 {
		t.Errorf("tools = %+v", tot.Tools)
	}
	if *tot.Tokens.InputTokens != 2001010 {
		t.Errorf("input tokens = %d", *tot.Tokens.InputTokens)
	}

	// All five rows fall in one hour bucket (base is 10:00 UTC, offsets < 60s),
	// aligned to the hour boundary.
	if len(res.Buckets) != 1 {
		t.Fatalf("buckets = %d, want 1", len(res.Buckets))
	}
	wantStart := (base / 3600) * 3600
	if res.Buckets[0].Start != wantStart || res.Buckets[0].End != wantStart+3600 {
		t.Errorf("bucket = [%d,%d), want [%d,%d)", res.Buckets[0].Start, res.Buckets[0].End, wantStart, wantStart+3600)
	}
	if res.Buckets[0].Requests != 5 {
		t.Errorf("bucket requests = %d, want 5", res.Buckets[0].Requests)
	}

	// Breakdown ordering: requests desc, key asc; keys are the raw values.
	models := res.Breakdowns.Models
	if models.Total != 3 || len(models.Entries) != 3 {
		t.Fatalf("models breakdown = %+v", models)
	}
	if models.Entries[0].Key == nil || *models.Entries[0].Key != "claude-sonnet-5" || models.Entries[0].Requests != 3 ||
		models.Entries[1].Key == nil || *models.Entries[1].Key != "glm-5.3" ||
		models.Entries[2].Key == nil || *models.Entries[2].Key != "unknown-model" {
		t.Errorf("models order = %+v", models.Entries)
	}
	providers := res.Breakdowns.Providers
	if providers.Total != 2 || *providers.Entries[0].Key != "acc-anth" || providers.Entries[0].Requests != 3 ||
		*providers.Entries[1].Key != "acc-oll" || providers.Entries[1].Requests != 2 {
		t.Errorf("providers breakdown = %+v", providers)
	}
	keys := res.Breakdowns.Keys
	if keys.Total != 2 || *keys.Entries[0].Key != "key-a" || keys.Entries[0].Requests != 3 ||
		*keys.Entries[1].Key != "key-b" || keys.Entries[1].Requests != 2 {
		t.Errorf("keys breakdown = %+v", keys)
	}
	// Error classes cover failed requests only: row 2 (server_error).
	ec := res.Breakdowns.ErrorClasses
	if ec.Total != 1 || len(ec.Entries) != 1 || ec.Entries[0].Key == nil || *ec.Entries[0].Key != "server_error" {
		t.Errorf("error_classes breakdown = %+v", ec)
	}
}

func TestQueryStats_FiltersAndPagination(t *testing.T) {
	s := openTokenStore(t)
	base := seedStatsRows(t, s)
	ctx := context.Background()
	span := RequestLogFilter{Since: base - 3600, Until: base + 3600}

	req := func(f RequestLogFilter) int64 {
		res, err := s.QueryStats(ctx, f, StatsBucketHour, 100, 0)
		if err != nil {
			t.Fatalf("QueryStats(%+v): %v", f, err)
		}
		return res.Totals.Requests
	}
	cases := []struct {
		name string
		f    RequestLogFilter
		want int64
	}{
		{"provider", RequestLogFilter{Since: span.Since, Until: span.Until, ProviderID: "acc-oll"}, 2},
		{"requested model", RequestLogFilter{Since: span.Since, Until: span.Until, Model: "claude-sonnet-5"}, 3},
		{"served model", RequestLogFilter{Since: span.Since, Until: span.Until, ServedModel: "glm-5.3"}, 1},
		{"client key", RequestLogFilter{Since: span.Since, Until: span.Until, ClientKeyID: "key-b"}, 2},
		{"protocol", RequestLogFilter{Since: span.Since, Until: span.Until, Protocol: "openai"}, 2},
		{"status", RequestLogFilter{Since: span.Since, Until: span.Until, Status: 500}, 1},
		{"status class", RequestLogFilter{Since: span.Since, Until: span.Until, StatusClass: 2}, 4},
		{"tool client", RequestLogFilter{Since: span.Since, Until: span.Until, Tool: "client"}, 2},
		{"tool web search", RequestLogFilter{Since: span.Since, Until: span.Until, Tool: "web_search"}, 1},
		{"tool any", RequestLogFilter{Since: span.Since, Until: span.Until, Tool: "any"}, 3},
	}
	for _, tc := range cases {
		if got := req(tc.f); got != tc.want {
			t.Errorf("%s: requests = %d, want %d", tc.name, got, tc.want)
		}
	}

	// Pagination applies to each breakdown list deterministically.
	res, err := s.QueryStats(ctx, span, StatsBucketHour, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Limit != 1 || res.Offset != 1 {
		t.Errorf("limit/offset echo = %d/%d", res.Limit, res.Offset)
	}
	m := res.Breakdowns.Models
	if m.Total != 3 || len(m.Entries) != 1 || *m.Entries[0].Key != "glm-5.3" {
		t.Errorf("paged models = %+v, want page 2 = glm-5.3", m)
	}
	res2, err := s.QueryStats(ctx, span, StatsBucketHour, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if *res2.Breakdowns.Models.Entries[0].Key != *m.Entries[0].Key {
		t.Error("breakdown pagination is not deterministic")
	}

	if _, err := s.QueryStats(ctx, RequestLogFilter{Since: span.Until, Until: span.Since}, StatsBucketHour, 10, 0); !errors.Is(err, ErrInvalid) {
		t.Errorf("inverted range err = %v, want ErrInvalid", err)
	}
	if _, err := s.QueryStats(ctx, span, "minute", 10, 0); !errors.Is(err, ErrInvalid) {
		t.Errorf("unknown bucket err = %v, want ErrInvalid", err)
	}
}

func TestQueryStats_BucketsAndEmptyGaps(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	day := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC).Unix()
	// Two rows two hours apart: the empty middle hour must be absent.
	for _, ts := range []int64{day + 10, day + 2*3600 + 10} {
		if _, err := s.InsertRequestLog(ctx, RequestLog{
			Timestamp: ts, Model: "m", Status: 200, LatencyMS: 1,
			ToolCalls: i64(0),
		}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := s.QueryStats(ctx, RequestLogFilter{Since: day, Until: day + 4*3600}, StatsBucketHour, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Buckets) != 2 {
		t.Fatalf("buckets = %d, want 2 (empty hour omitted, not zero-filled): %+v", len(res.Buckets), res.Buckets)
	}
	if res.Buckets[0].Start != day || res.Buckets[1].Start != day+2*3600 {
		t.Errorf("bucket starts = %d, %d", res.Buckets[0].Start, res.Buckets[1].Start)
	}
	if res.Buckets[1].Start-res.Buckets[0].Start != 2*3600 {
		t.Error("empty bucket was not omitted")
	}
	// Day bucket aligns to UTC midnight and groups both rows.
	res, err = s.QueryStats(ctx, RequestLogFilter{Since: day, Until: day + 86400 - 1}, StatsBucketDay, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Buckets) != 1 || res.Buckets[0].Start != day || res.Buckets[0].End != day+86400 || res.Buckets[0].Requests != 2 {
		t.Errorf("day bucket = %+v", res.Buckets)
	}
}

func TestQueryStats_OldRowsAndEmptyExplicitNulls(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).Unix()

	// Old failed row: status + error text exist, new columns are NULL.
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO request_logs (ts, client_key_id, provider_id, model, status, latency_ms, usage, route_trace, error_redacted)
		VALUES (to_timestamp($1::bigint), 'key-old', '', 'old-model', 502, 900, '{}', '{}', 'boom')`, base); err != nil {
		t.Fatal(err)
	}
	res, err := s.QueryStats(ctx, RequestLogFilter{Since: base - 10, Until: base + 10}, StatsBucketHour, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	tot := res.Totals
	if tot.Requests != 1 || tot.Failures != 1 || tot.ErrorRate == nil || *tot.ErrorRate != 1 {
		t.Errorf("old failure totals = %+v", tot)
	}
	if tot.Tokens.InputTokens != nil || tot.Tokens.OutputTokens != nil || tot.Tokens.CacheReadTokens != nil ||
		tot.Tokens.CacheCreationTokens != nil || tot.Tokens.ReasoningTokens != nil ||
		tot.Tokens.WebSearchRequests != nil || tot.Tokens.WebFetchRequests != nil {
		t.Errorf("old row tokens must be null, not zero: %+v", tot.Tokens)
	}
	if tot.Tokens.UsageMissing != 1 || tot.Tokens.CacheCreationMissing != 1 ||
		tot.Tokens.ReasoningMissing != 1 || tot.Tokens.WebSearchMissing != 1 || tot.Tokens.WebFetchMissing != 1 {
		t.Errorf("old row missing counters = %+v", tot.Tokens)
	}
	if tot.TTFTMS.P50 != nil || tot.TTFTMS.P95 != nil || tot.TTFTMS.Recorded != 0 || tot.TTFTMS.Missing != 1 {
		t.Errorf("old row ttft = %+v", tot.TTFTMS)
	}
	if tot.GenerationMS.P50 != nil || tot.GenerationMS.Recorded != 0 || tot.GenerationMS.Missing != 1 {
		t.Errorf("old row generation = %+v", tot.GenerationMS)
	}
	if tot.Tools.ClientToolCalls != nil || tot.Tools.ClientToolCallsRecorded != 0 || tot.Tools.ClientToolCallsMissing != 1 {
		t.Errorf("old row tools = %+v", tot.Tools)
	}
	if tot.Cost.EstimatedUSD != nil || tot.Cost.MissingUsageRequests != 1 || tot.Cost.PricedRequests != 0 {
		t.Errorf("old row cost = %+v", tot.Cost)
	}
	// The unrecorded error class is its own explicit null-key entry.
	ec := res.Breakdowns.ErrorClasses
	if ec.Total != 1 || len(ec.Entries) != 1 || ec.Entries[0].Key != nil || ec.Entries[0].Requests != 1 {
		t.Errorf("old error class breakdown = %+v, want one null-key entry", ec)
	}

	// Empty range: every aggregate is explicit null/empty, never zero-filled.
	empty, err := s.QueryStats(ctx, RequestLogFilter{Since: base + 100, Until: base + 200}, StatsBucketHour, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Totals.Requests != 0 || empty.Totals.ErrorRate != nil ||
		empty.Totals.Tokens.InputTokens != nil || empty.Totals.Cost.EstimatedUSD != nil ||
		empty.Totals.TTFTMS.P50 != nil || empty.Totals.LatencyMS.P50 != nil ||
		empty.Totals.Throughput.OutputTokensPerSecond != nil {
		t.Errorf("empty range totals = %+v", empty.Totals)
	}
	if len(empty.Buckets) != 0 || len(empty.Breakdowns.Models.Entries) != 0 {
		t.Errorf("empty range buckets/breakdowns not empty: %+v / %+v", empty.Buckets, empty.Breakdowns.Models)
	}
}

func TestQueryStats_CostEdgeCasesAndRetroactivePricing(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	if err := s.EnsureProvider(ctx, "acc-oll", "ollama-cloud", "Ollama"); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC).Unix()
	// glm-5.3 has a NULL cache-creation rate and the row spent cache-creation
	// tokens -> incomplete, not silently zero.
	if _, err := s.InsertRequestLog(ctx, RequestLog{
		Timestamp: base, ProviderID: "acc-oll", Model: "glm-5.3", Status: 200, LatencyMS: 1,
		ToolCalls:           i64(0),
		Usage:               json.RawMessage(`{"input_tokens":1000000,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":1000}`),
		CacheCreationTokens: i64(1000), ReasoningTokens: i64(0),
		WebSearchRequests: i64(0), WebFetchRequests: i64(0),
	}); err != nil {
		t.Fatal(err)
	}
	res, err := s.QueryStats(ctx, RequestLogFilter{Since: base - 10, Until: base + 10}, StatsBucketHour, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Totals.Cost.EstimatedUSD != nil || res.Totals.Cost.IncompletePriceRequests != 1 {
		t.Errorf("incomplete price = %+v, want null estimate + 1 incomplete", res.Totals.Cost)
	}

	// Add the missing rate: the same row is now priced, and a later price
	// edit re-prices it retroactively (current price table at query time).
	if err := s.UpsertModelPricing(ctx, ModelPrice{
		Provider: "ollama-cloud", Model: "glm-5.3",
		InputUSDPerMillion: f64(1), OutputUSDPerMillion: f64(2),
		CacheReadUSDPerMillion: f64(0.1), CacheCreationUSDPerMillion: f64(3),
		Source: "manual",
	}); err != nil {
		t.Fatal(err)
	}
	res, _ = s.QueryStats(ctx, RequestLogFilter{Since: base - 10, Until: base + 10}, StatsBucketHour, 10, 0)
	// 1M input * $1 + 1000 cache creation * $3 = $1.003.
	if res.Totals.Cost.EstimatedUSD == nil || !approx(*res.Totals.Cost.EstimatedUSD, 1.003) ||
		res.Totals.Cost.PricedRequests != 1 {
		t.Errorf("repriced = %+v, want 1.003", res.Totals.Cost)
	}
	if err := s.UpsertModelPricing(ctx, ModelPrice{
		Provider: "ollama-cloud", Model: "glm-5.3",
		InputUSDPerMillion: f64(2), OutputUSDPerMillion: f64(2),
		CacheReadUSDPerMillion: f64(0.1), CacheCreationUSDPerMillion: f64(3),
		Source: "manual",
	}); err != nil {
		t.Fatal(err)
	}
	res, _ = s.QueryStats(ctx, RequestLogFilter{Since: base - 10, Until: base + 10}, StatsBucketHour, 10, 0)
	if res.Totals.Cost.EstimatedUSD == nil || !approx(*res.Totals.Cost.EstimatedUSD, 2.003) {
		t.Errorf("retroactive price edit = %v, want 2.003", res.Totals.Cost.EstimatedUSD)
	}
}

func TestQueryStats_RetentionRemovesRows(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC).Unix()
	oldTS := base - 48*3600
	for _, ts := range []int64{oldTS, base} {
		if _, err := s.InsertRequestLog(ctx, RequestLog{
			Timestamp: ts, Model: "m", Status: 200, LatencyMS: 1, ToolCalls: i64(0),
		}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.PruneRequestLogs(ctx, base-24*3600)
	if err != nil {
		t.Fatalf("PruneRequestLogs: %v", err)
	}
	if n != 1 {
		t.Fatalf("pruned = %d, want 1", n)
	}
	oldRes, err := s.QueryStats(ctx, RequestLogFilter{Since: oldTS - 10, Until: oldTS + 10}, StatsBucketHour, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if oldRes.Totals.Requests != 0 || len(oldRes.Buckets) != 0 {
		t.Errorf("pruned rows still in stats: %+v", oldRes.Totals)
	}
	newRes, err := s.QueryStats(ctx, RequestLogFilter{Since: base - 10, Until: base + 10}, StatsBucketHour, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if newRes.Totals.Requests != 1 {
		t.Errorf("current row missing after prune: %+v", newRes.Totals)
	}
}

func TestQueryStats_LegacyJSONFallbackAndColumnWins(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	if err := s.EnsureProvider(ctx, "acc-anth", "anthropic", "Anthropic"); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC).Unix()
	// Legacy row: only old columns; counters live in the usage JSON.
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO request_logs (ts, client_key_id, provider_id, model, status, latency_ms, usage, route_trace, error_redacted)
		VALUES (to_timestamp($1::bigint), 'key-old', 'acc-anth', 'claude-sonnet-5', 200, 100,
		        '{"input_tokens":50,"output_tokens":10,"cache_read_input_tokens":200,"cache_creation_input_tokens":1234,"reasoning_tokens":77,"web_search_requests":2,"web_fetch_requests":1}',
		        '{}', '')`, base); err != nil {
		t.Fatal(err)
	}
	// New row: columns win over conflicting usage JSON values.
	if _, err := s.InsertRequestLog(ctx, RequestLog{
		Timestamp: base + 1, ClientKeyID: "key-new", ProviderID: "acc-anth",
		Model: "claude-sonnet-5", Status: 200, LatencyMS: 100,
		Usage:               json.RawMessage(`{"input_tokens":50,"output_tokens":10,"cache_read_input_tokens":200,"cache_creation_input_tokens":999,"reasoning_tokens":888,"web_search_requests":7,"web_fetch_requests":8}`),
		CacheCreationTokens: i64(5), ReasoningTokens: i64(3),
		WebSearchRequests: i64(4), WebFetchRequests: i64(6),
		ToolCalls: i64(0),
	}); err != nil {
		t.Fatal(err)
	}
	res, err := s.QueryStats(ctx, RequestLogFilter{Since: base - 10, Until: base + 10}, StatsBucketHour, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	tok := res.Totals.Tokens
	if tok.CacheCreationTokens == nil || *tok.CacheCreationTokens != 1234+5 ||
		tok.CacheCreationRecorded != 2 {
		t.Errorf("cache creation = %v rec %d, want 1239 rec 2", tok.CacheCreationTokens, tok.CacheCreationRecorded)
	}
	if tok.ReasoningTokens == nil || *tok.ReasoningTokens != 77+3 ||
		tok.ReasoningRecorded != 2 {
		t.Errorf("reasoning = %v rec %d, want 80 rec 2", tok.ReasoningTokens, tok.ReasoningRecorded)
	}
	if tok.WebSearchRequests == nil || *tok.WebSearchRequests != 2+4 ||
		tok.WebFetchRequests == nil || *tok.WebFetchRequests != 1+6 {
		t.Errorf("web tools = %v/%v, want 6/7", tok.WebSearchRequests, tok.WebFetchRequests)
	}
}

func TestQueryStats_HeavyCachePerProviderFamily(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	providers := []struct{ id, typ string }{
		{"acc-anth", "anthropic"},
		{"acc-oll", "ollama-cloud"},
		{"acc-native", "ollama-native"},
		{"acc-custom", "custom-openai"},
		{"acc-codex", "codex-oauth"},
	}
	for _, p := range providers {
		if err := s.EnsureProvider(ctx, p.id, p.typ, p.id); err != nil {
			t.Fatal(err)
		}
	}
	// Wildcard price lets ollama-native resolve the same glm-5.3 rates.
	if err := s.UpsertModelPricing(ctx, ModelPrice{
		Provider: "*", Model: "glm-5.3", InputUSDPerMillion: f64(1.40),
		OutputUSDPerMillion: f64(4.40), CacheReadUSDPerMillion: f64(0.26),
		Source: "test",
	}); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC).Unix()
	type row struct {
		providerID, model, scope string
		usage                    string
		cacheCreation, webSearch int64
	}
	rows := []row{
		// Anthropic: input excludes cache read + write -> 0.2902.
		{"acc-anth", "claude-sonnet-5", InputCacheExclusive,
			`{"input_tokens":50,"output_tokens":10,"cache_read_input_tokens":200000,"cache_creation_input_tokens":100000}`, 100000, 0},
		// Ollama Cloud: input includes cached read -> 0.928.
		{"acc-oll", "glm-5.3", InputCacheInclusiveRead,
			`{"input_tokens":1000000,"output_tokens":100000,"cache_read_input_tokens":800000,"cache_creation_input_tokens":0}`, 0, 0},
		// Ollama native: same inclusive-read wire, wildcard price -> 0.928.
		{"acc-native", "glm-5.3", InputCacheInclusiveRead,
			`{"input_tokens":1000000,"output_tokens":100000,"cache_read_input_tokens":800000,"cache_creation_input_tokens":0}`, 0, 0},
		// OpenAI Chat (custom): 1,000,000 cached of 1,001,250 input -> 0.1275625.
		{"acc-custom", "gpt-5", InputCacheInclusiveRead,
			`{"input_tokens":1001250,"output_tokens":100,"cache_read_input_tokens":1000000,"cache_creation_input_tokens":0}`, 0, 0},
		// OpenAI Responses (Codex): input includes cached read + write -> 0.2702.
		{"acc-codex", "gpt-6.2-sol", InputCacheInclusiveReadWrite,
			`{"input_tokens":300050,"output_tokens":10,"cache_read_input_tokens":200000,"cache_creation_input_tokens":100000}`, 100000, 0},
	}
	for i, r := range rows {
		scope := r.scope
		if _, err := s.InsertRequestLog(ctx, RequestLog{
			Timestamp: base + int64(i), ClientKeyID: "key", ProviderID: r.providerID,
			Model: r.model, Status: 200, LatencyMS: 10, ToolCalls: i64(0),
			Usage:                json.RawMessage(r.usage),
			CacheCreationTokens:  i64(r.cacheCreation),
			ReasoningTokens:      i64(0),
			WebSearchRequests:    i64(r.webSearch),
			WebFetchRequests:     i64(0),
			UsageInputCacheScope: &scope,
		}); err != nil {
			t.Fatal(err)
		}
	}
	wantCost := map[string]float64{
		"acc-anth":   0.2902,
		"acc-oll":    0.928,
		"acc-native": 0.928,
		"acc-custom": 0.1275625,
		"acc-codex":  0.2702,
	}
	for id, want := range wantCost {
		res, err := s.QueryStats(ctx, RequestLogFilter{
			Since: base - 10, Until: base + 100, ProviderID: id,
		}, StatsBucketHour, 10, 0)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if res.Totals.Cost.EstimatedUSD == nil || !approx(*res.Totals.Cost.EstimatedUSD, want) {
			t.Errorf("%s cost = %v, want %v", id, res.Totals.Cost.EstimatedUSD, want)
		}
		if res.Totals.Cost.IncompletePriceRequests != 0 || res.Totals.Cost.UnknownPriceRequests != 0 {
			t.Errorf("%s cost counts = %+v", id, res.Totals.Cost)
		}
	}
	all, err := s.QueryStats(ctx, RequestLogFilter{Since: base - 10, Until: base + 100}, StatsBucketHour, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if all.Totals.Cost.ExclusiveInputRequests != 1 ||
		all.Totals.Cost.InclusiveReadInputRequests != 3 ||
		all.Totals.Cost.InclusiveReadWriteInputRequests != 1 ||
		all.Totals.Cost.UnknownNormalizationRequests != 0 {
		t.Errorf("normalization counts = %+v", all.Totals.Cost)
	}
}

func TestQueryStats_StoredScopeWinsAndUnknownScopeIsIncomplete(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	if err := s.EnsureProvider(ctx, "acc-anth", "anthropic", "Anthropic"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureProvider(ctx, "acc-unknown", "custom", "Unknown wire"); err != nil {
		t.Fatal(err)
	}
	// Wildcard price makes lookup succeed but cannot supply the wire scope.
	if err := s.UpsertModelPricing(ctx, ModelPrice{
		Provider: "*", Model: "gpt-5", InputUSDPerMillion: f64(2),
		OutputUSDPerMillion: f64(10), CacheReadUSDPerMillion: f64(0.2),
		Source: "test",
	}); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC).Unix()
	// Stored scope wins over the provider-type fallback: anthropic looks
	// exclusive, but this row says inclusive_read -> cached read subtracted.
	inclusive := InputCacheInclusiveRead
	if _, err := s.InsertRequestLog(ctx, RequestLog{
		Timestamp: base, ProviderID: "acc-anth", Model: "gpt-5", Status: 200, LatencyMS: 10,
		ToolCalls:           i64(0),
		Usage:               json.RawMessage(`{"input_tokens":1000,"output_tokens":0,"cache_read_input_tokens":1000,"cache_creation_input_tokens":0}`),
		CacheCreationTokens: i64(0), ReasoningTokens: i64(0),
		WebSearchRequests: i64(0), WebFetchRequests: i64(0),
		UsageInputCacheScope: &inclusive,
	}); err != nil {
		t.Fatal(err)
	}
	// Unknown provider wire with cache tokens and no stored scope: cost is
	// incomplete even though a wildcard price exists.
	if _, err := s.InsertRequestLog(ctx, RequestLog{
		Timestamp: base + 1, ProviderID: "acc-unknown", Model: "gpt-5", Status: 200, LatencyMS: 10,
		ToolCalls:           i64(0),
		Usage:               json.RawMessage(`{"input_tokens":1000,"output_tokens":0,"cache_read_input_tokens":1000,"cache_creation_input_tokens":0}`),
		CacheCreationTokens: i64(0), ReasoningTokens: i64(0),
		WebSearchRequests: i64(0), WebFetchRequests: i64(0),
	}); err != nil {
		t.Fatal(err)
	}
	res, err := s.QueryStats(ctx, RequestLogFilter{Since: base - 10, Until: base + 10}, StatsBucketHour, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Totals.Cost.PricedRequests != 1 || res.Totals.Cost.IncompletePriceRequests != 1 ||
		res.Totals.Cost.UnknownNormalizationRequests != 1 {
		t.Errorf("cost counts = %+v, want 1 priced, 1 incomplete, 1 unknown normalization", res.Totals.Cost)
	}
	if res.Totals.Cost.EstimatedUSD == nil || !approx(*res.Totals.Cost.EstimatedUSD, 0.0002) {
		t.Errorf("cost = %v, want 0.0002 (inclusive_read subtracts cached read)", res.Totals.Cost.EstimatedUSD)
	}
}

func TestQueryStats_RangeBoundAndPerformance(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	if err := s.EnsureProvider(ctx, "acc-anth", "anthropic", "Anthropic"); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC).Unix()
	// 20k rows over one day: aggregation must run in SQL without loading the
	// range into Go. Generous ceiling for slow CI; local runs are far faster.
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO request_logs
			(ts, client_key_id, provider_id, model, status, latency_ms, usage, route_trace, error_redacted,
			 protocol, ttft_ms, generation_ms, tool_calls, usage_input_cache_scope,
			 cache_creation_tokens, reasoning_tokens, web_search_requests, web_fetch_requests, error_class,
			 tracking_metrics_version)
		SELECT to_timestamp($1::bigint + (g::bigint * 86400 / 20000)),
		       'key-' || (g % 10), 'acc-anth', 'claude-sonnet-5',
		       CASE WHEN g % 10 = 0 THEN 500 ELSE 200 END,
		       100 + (g % 500),
		       '{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":100,"cache_creation_input_tokens":0}'::jsonb,
		       '{}'::jsonb, CASE WHEN g % 10 = 0 THEN 'err' ELSE '' END,
		       'anthropic', 50, 400, 0, 'exclusive', 0, 0, 0, 0,
		       CASE WHEN g % 20 = 0 THEN 'server_error' WHEN g % 10 = 0 THEN 'rate_limit' ELSE NULL END,
		       1
		FROM generate_series(0, 19999) g`, day); err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	start := time.Now()
	res, err := s.QueryStats(ctx, RequestLogFilter{Since: day, Until: day + 86400 - 1}, StatsBucketHour, 10, 0)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("QueryStats: %v", err)
	}
	if res.Totals.Requests != 20000 || res.Totals.Failures != 2000 ||
		len(res.Buckets) != 24 || res.Breakdowns.Providers.Total != 1 ||
		res.Breakdowns.ErrorClasses.Total != 2 {
		t.Errorf("aggregate = requests %d failures %d buckets %d providers %d errors %d",
			res.Totals.Requests, res.Totals.Failures, len(res.Buckets),
			res.Breakdowns.Providers.Total, res.Breakdowns.ErrorClasses.Total)
	}
	t.Logf("stats query over 20k rows took %v", elapsed)
	if elapsed > 3*time.Second {
		t.Errorf("stats query over 20k rows took %v, want <= 3s", elapsed)
	}
	// Hourly range wider than MaxStatsBuckets is refused.
	if _, err := s.QueryStats(ctx, RequestLogFilter{
		Since: day, Until: day + int64(MaxStatsBuckets+1)*3600,
	}, StatsBucketHour, 10, 0); !errors.Is(err, ErrInvalid) {
		t.Errorf("oversized hourly range err = %v, want ErrInvalid", err)
	}
	// The same span is accepted with day buckets (still under 1000 days).
	if _, err := s.QueryStats(ctx, RequestLogFilter{
		Since: day, Until: day + 30*86400,
	}, StatsBucketDay, 10, 0); err != nil {
		t.Errorf("30-day daily range rejected: %v", err)
	}
}

func TestQueryStats_NewRowsDoNotResurrectOmittedCounters(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	if err := s.EnsureProvider(ctx, "acc-anth", "anthropic", "Anthropic"); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC).Unix()
	// New row (version 1) whose upstream omitted reasoning/web and whose
	// cache-creation counter was not reported: the usage JSON still carries
	// cache_creation_input_tokens: 0 (the canonical IR serializes it), but the
	// tracking columns are NULL and must NOT fall back to that JSON.
	if _, err := s.InsertRequestLog(ctx, RequestLog{
		Timestamp: base, ProviderID: "acc-anth", Model: "claude-sonnet-5",
		Status: 200, LatencyMS: 10, ToolCalls: i64(0),
		Usage: json.RawMessage(`{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`),
	}); err != nil {
		t.Fatal(err)
	}
	// New row with explicit zero optional counters: recorded zeros.
	if _, err := s.InsertRequestLog(ctx, RequestLog{
		Timestamp: base + 1, ProviderID: "acc-anth", Model: "claude-sonnet-5",
		Status: 200, LatencyMS: 10, ToolCalls: i64(0),
		Usage:               json.RawMessage(`{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`),
		CacheCreationTokens: i64(0), ReasoningTokens: i64(0),
		WebSearchRequests: i64(0), WebFetchRequests: i64(0),
	}); err != nil {
		t.Fatal(err)
	}
	// Legacy row (version 0, raw pre-tracking insert): usage JSON fallback.
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO request_logs (ts, client_key_id, provider_id, model, status, latency_ms, usage, route_trace, error_redacted)
		VALUES (to_timestamp($1::bigint), 'key-old', 'acc-anth', 'claude-sonnet-5', 200, 10,
		        '{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"reasoning_tokens":7,"web_search_requests":2,"web_fetch_requests":1}',
		        '{}', '')`, base+2); err != nil {
		t.Fatal(err)
	}
	res, err := s.QueryStats(ctx, RequestLogFilter{Since: base - 10, Until: base + 10}, StatsBucketHour, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	tok := res.Totals.Tokens
	if tok.CacheCreationTokens == nil || *tok.CacheCreationTokens != 0 ||
		tok.CacheCreationRecorded != 2 || tok.CacheCreationMissing != 1 {
		t.Errorf("cache creation = %v rec %d miss %d, want 0 recorded 2 missing 1 (legacy fallback + explicit zero, omitted row NULL)",
			tok.CacheCreationTokens, tok.CacheCreationRecorded, tok.CacheCreationMissing)
	}
	if tok.ReasoningTokens == nil || *tok.ReasoningTokens != 7 ||
		tok.ReasoningRecorded != 2 || tok.ReasoningMissing != 1 {
		t.Errorf("reasoning = %v rec %d miss %d, want 7 recorded 2 missing 1", tok.ReasoningTokens, tok.ReasoningRecorded, tok.ReasoningMissing)
	}
	if tok.WebSearchRequests == nil || *tok.WebSearchRequests != 2 ||
		tok.WebSearchRecorded != 2 || tok.WebSearchMissing != 1 {
		t.Errorf("web search = %v rec %d miss %d, want 2 recorded 2 missing 1", tok.WebSearchRequests, tok.WebSearchRecorded, tok.WebSearchMissing)
	}
}
