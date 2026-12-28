package storage

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Statistics aggregate over request_logs. Aggregation, percentiles, time
// buckets and breakdowns run in PostgreSQL over indexed range scans; the
// handler never materializes the range in process memory. The response is
// deliberately explicit about missing data: a metric that was never
// recorded (pre-v11 rows, or a request that produced no value) has a null
// total/percentile and a non-zero missing counter, never a fabricated zero.
// Empty time buckets are omitted (a gap means no requests). Cost is an
// estimate computed from each row's recorded usage against the current
// model_pricing table; price edits apply retroactively and no historical
// price is stored.

// StatsBucketHour and StatsBucketDay are the accepted bucket sizes.
const (
	StatsBucketHour = "hour"
	StatsBucketDay  = "day"
)

// MaxStatsBuckets bounds one statistics query: a wider range (for example
// an hourly query spanning months) is refused instead of scanning/bucketing
// an unbounded result. 1000 hour buckets cover ~41 days and 1000 day
// buckets cover ~2.7 years.
const MaxStatsBuckets = 1000

// StatsBucketWidth returns the bucket size in seconds for hour/day.
func StatsBucketWidth(bucket string) (int64, bool) {
	switch bucket {
	case StatsBucketHour:
		return 3600, true
	case StatsBucketDay:
		return 86400, true
	default:
		return 0, false
	}
}

// StatsResult is the aggregate statistics response for one filter/bucket.
type StatsResult struct {
	Since      int64           `json:"since"`
	Until      int64           `json:"until"`
	Bucket     string          `json:"bucket"`
	Limit      int             `json:"limit"`
	Offset     int             `json:"offset"`
	Totals     StatsAggregate  `json:"totals"`
	Buckets    []StatsBucket   `json:"buckets"`
	Breakdowns StatsBreakdowns `json:"breakdowns"`
}

type StatsAggregate struct {
	Requests     int64           `json:"requests"`
	Failures     int64           `json:"failures"`
	ErrorRate    *float64        `json:"error_rate"`
	Tokens       StatsTokens     `json:"tokens"`
	Cost         StatsCost       `json:"cost"`
	TTFTMS       StatsDuration   `json:"ttft_ms"`
	LatencyMS    StatsDuration   `json:"latency_ms"`
	GenerationMS StatsDuration   `json:"generation_ms"`
	Throughput   StatsThroughput `json:"throughput"`
	Tools        StatsTools      `json:"tools"`
}

type StatsTokens struct {
	InputTokens           *int64 `json:"input_tokens"`
	OutputTokens          *int64 `json:"output_tokens"`
	CacheReadTokens       *int64 `json:"cache_read_tokens"`
	CacheCreationTokens   *int64 `json:"cache_creation_tokens"`
	ReasoningTokens       *int64 `json:"reasoning_tokens"`
	WebSearchRequests     *int64 `json:"web_search_requests"`
	WebFetchRequests      *int64 `json:"web_fetch_requests"`
	UsageRecorded         int64  `json:"usage_recorded"`
	UsageMissing          int64  `json:"usage_missing"`
	CacheCreationRecorded int64  `json:"cache_creation_recorded"`
	CacheCreationMissing  int64  `json:"cache_creation_missing"`
	ReasoningRecorded     int64  `json:"reasoning_recorded"`
	ReasoningMissing      int64  `json:"reasoning_missing"`
	WebSearchRecorded     int64  `json:"web_search_recorded"`
	WebSearchMissing      int64  `json:"web_search_missing"`
	WebFetchRecorded      int64  `json:"web_fetch_recorded"`
	WebFetchMissing       int64  `json:"web_fetch_missing"`
}

type StatsCost struct {
	Currency                        string   `json:"currency"`
	IsEstimate                      bool     `json:"is_estimate"`
	Basis                           string   `json:"basis"`
	EstimatedUSD                    *float64 `json:"estimated_usd"`
	PricedRequests                  int64    `json:"priced_requests"`
	UnknownPriceRequests            int64    `json:"unknown_price_requests"`
	IncompletePriceRequests         int64    `json:"incomplete_price_requests"`
	MissingUsageRequests            int64    `json:"missing_usage_requests"`
	InclusiveReadInputRequests      int64    `json:"inclusive_read_input_requests"`
	InclusiveReadWriteInputRequests int64    `json:"inclusive_read_write_input_requests"`
	ExclusiveInputRequests          int64    `json:"exclusive_input_requests"`
	UnknownNormalizationRequests    int64    `json:"unknown_input_normalization_requests"`
}

type StatsDuration struct {
	P50      *int64 `json:"p50"`
	P95      *int64 `json:"p95"`
	Recorded int64  `json:"recorded"`
	Missing  int64  `json:"missing"`
}

type StatsThroughput struct {
	OutputTokensPerSecond *float64 `json:"output_tokens_per_second"`
	BasedOnRequests       int64    `json:"based_on_requests"`
	ExcludedRequests      int64    `json:"excluded_requests"`
	Basis                 string   `json:"basis"`
}

type StatsTools struct {
	ClientToolCalls         *int64 `json:"client_tool_calls"`
	ClientToolCallsRecorded int64  `json:"client_tool_calls_recorded"`
	ClientToolCallsMissing  int64  `json:"client_tool_calls_missing"`
	RequestsWithClientTools int64  `json:"requests_with_client_tools"`
	RequestsWithWebTools    int64  `json:"requests_with_web_tools"`
}

type StatsBucket struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
	StatsAggregate
}

type StatsBreakdowns struct {
	Models       StatsBreakdownSection `json:"models"`
	Providers    StatsBreakdownSection `json:"providers"`
	Keys         StatsBreakdownSection `json:"keys"`
	Protocols    StatsBreakdownSection `json:"protocols"`
	ErrorClasses StatsBreakdownSection `json:"error_classes"`
}

type StatsBreakdownSection struct {
	Entries []StatsBreakdownEntry `json:"entries"`
	Total   int                   `json:"total"`
}

type StatsBreakdownEntry struct {
	Key *string `json:"key"`
	StatsAggregate
}

// aggColumnDefs is the single aggregate projection shared by totals,
// buckets and breakdowns. The order MUST match aggScan.dest().
var aggColumnDefs = []struct{ name, expr string }{
	{"requests", "COUNT(*)"},
	{"failures", "COUNT(*) FILTER (WHERE status >= 400 OR has_error)"},
	{"usage_recorded", "COUNT(*) FILTER (WHERE usage_recorded)"},
	{"usage_missing", "COUNT(*) FILTER (WHERE NOT usage_recorded)"},
	{"input_tokens_sum", "(SUM(COALESCE(input_tokens, 0)) FILTER (WHERE usage_recorded))::bigint"},
	{"output_tokens_sum", "(SUM(COALESCE(output_tokens, 0)) FILTER (WHERE usage_recorded))::bigint"},
	{"cache_read_tokens_sum", "(SUM(COALESCE(cache_read_tokens, 0)) FILTER (WHERE usage_recorded))::bigint"},
	{"cache_creation_recorded", "COUNT(*) FILTER (WHERE cache_creation_tokens IS NOT NULL)"},
	{"cache_creation_sum", "(SUM(cache_creation_tokens) FILTER (WHERE cache_creation_tokens IS NOT NULL))::bigint"},
	{"reasoning_recorded", "COUNT(*) FILTER (WHERE reasoning_tokens IS NOT NULL)"},
	{"reasoning_sum", "(SUM(reasoning_tokens) FILTER (WHERE reasoning_tokens IS NOT NULL))::bigint"},
	{"web_search_recorded", "COUNT(*) FILTER (WHERE web_search_requests IS NOT NULL)"},
	{"web_search_sum", "(SUM(web_search_requests) FILTER (WHERE web_search_requests IS NOT NULL))::bigint"},
	{"web_fetch_recorded", "COUNT(*) FILTER (WHERE web_fetch_requests IS NOT NULL)"},
	{"web_fetch_sum", "(SUM(web_fetch_requests) FILTER (WHERE web_fetch_requests IS NOT NULL))::bigint"},
	{"tool_calls_recorded", "COUNT(*) FILTER (WHERE tool_calls IS NOT NULL)"},
	{"tool_calls_sum", "(SUM(tool_calls) FILTER (WHERE tool_calls IS NOT NULL))::bigint"},
	{"req_with_client_tools", "COUNT(*) FILTER (WHERE tool_calls > 0)"},
	{"req_with_web_tools", "COUNT(*) FILTER (WHERE COALESCE(web_search_requests, 0) > 0 OR COALESCE(web_fetch_requests, 0) > 0)"},
	{"ttft_recorded", "COUNT(*) FILTER (WHERE ttft_ms IS NOT NULL)"},
	{"ttft_p50", "(percentile_disc(0.5) WITHIN GROUP (ORDER BY ttft_ms) FILTER (WHERE ttft_ms IS NOT NULL))::bigint"},
	{"ttft_p95", "(percentile_disc(0.95) WITHIN GROUP (ORDER BY ttft_ms) FILTER (WHERE ttft_ms IS NOT NULL))::bigint"},
	{"latency_p50", "(percentile_disc(0.5) WITHIN GROUP (ORDER BY latency_ms))::bigint"},
	{"latency_p95", "(percentile_disc(0.95) WITHIN GROUP (ORDER BY latency_ms))::bigint"},
	{"generation_recorded", "COUNT(*) FILTER (WHERE generation_ms IS NOT NULL)"},
	{"generation_p50", "(percentile_disc(0.5) WITHIN GROUP (ORDER BY generation_ms) FILTER (WHERE generation_ms IS NOT NULL))::bigint"},
	{"generation_p95", "(percentile_disc(0.95) WITHIN GROUP (ORDER BY generation_ms) FILTER (WHERE generation_ms IS NOT NULL))::bigint"},
	{"gen_output_sum", "(SUM(COALESCE(output_tokens, 0)) FILTER (WHERE usage_recorded AND generation_ms IS NOT NULL AND generation_ms > 0))::bigint"},
	{"gen_ms_sum", "(SUM(generation_ms) FILTER (WHERE usage_recorded AND generation_ms IS NOT NULL AND generation_ms > 0))::bigint"},
	{"gen_based", "COUNT(*) FILTER (WHERE usage_recorded AND generation_ms IS NOT NULL AND generation_ms > 0)"},
	{"inclusive_read_input_requests", "COUNT(*) FILTER (WHERE usage_recorded AND input_cache_scope = 'inclusive_read')"},
	{"inclusive_read_write_input_requests", "COUNT(*) FILTER (WHERE usage_recorded AND input_cache_scope = 'inclusive_read_write')"},
	{"exclusive_input_requests", "COUNT(*) FILTER (WHERE usage_recorded AND input_cache_scope = 'exclusive')"},
	{"unknown_normalization_requests", "COUNT(*) FILTER (WHERE usage_recorded AND input_cache_scope IS NULL)"},
	{"cost_sum", "SUM(CASE WHEN price_complete THEN (billed_input_tokens * COALESCE(price_input, 0) + COALESCE(output_tokens, 0) * COALESCE(price_output, 0) + COALESCE(cache_read_tokens, 0) * COALESCE(price_cache_read, 0) + COALESCE(cache_creation_tokens, 0) * COALESCE(price_cache_creation, 0)) / 1000000.0 END)"},
	{"priced_requests", "COUNT(*) FILTER (WHERE price_complete)"},
	{"unknown_price_requests", "COUNT(*) FILTER (WHERE usage_recorded AND price_provider IS NULL)"},
	{"incomplete_price_requests", "COUNT(*) FILTER (WHERE usage_recorded AND price_provider IS NOT NULL AND NOT price_complete)"},
	{"missing_usage_requests", "COUNT(*) FILTER (WHERE NOT usage_recorded)"},
}

func aggColsSQL() string {
	parts := make([]string, len(aggColumnDefs))
	for i, d := range aggColumnDefs {
		parts[i] = d.expr + " AS " + d.name
	}
	return strings.Join(parts, ",\n\t")
}

func aggColsPrefixed(prefix string) string {
	parts := make([]string, len(aggColumnDefs))
	for i, d := range aggColumnDefs {
		parts[i] = prefix + "." + d.name
	}
	return strings.Join(parts, ", ")
}

// statsCTE renders the filtered, normalized per-row CTE shared by every
// statistics query. placeholders in where start at $1.
func statsCTE(where string) string {
	usageNumber := func(key string) string {
		return "CASE WHEN jsonb_typeof(usage->'" + key + "') = 'number' THEN (usage->>'" + key + "')::bigint END"
	}
	return `WITH base AS (
	SELECT
		l.ts, l.id,
		COALESCE(l.client_key_id, '') AS client_key_id,
		COALESCE(l.provider_id, '') AS provider_id,
		COALESCE(p.type, '') AS provider_type,
		COALESCE(p.config->>'tag', '') AS provider_tag,
		COALESCE(l.model, '') AS model,
		COALESCE(l.served_model, '') AS served_model,
		COALESCE(l.protocol, '') AS protocol,
		l.status, l.latency_ms,
		(l.error_redacted IS NOT NULL AND l.error_redacted <> '') AS has_error,
		l.ttft_ms, l.generation_ms, l.error_class, l.tool_calls,
		l.usage,
		(l.usage ? 'input_tokens' AND l.usage ? 'output_tokens') AS usage_recorded,
		l.cache_creation_tokens AS col_cache_creation,
		l.reasoning_tokens AS col_reasoning,
		l.web_search_requests AS col_web_search,
		l.web_fetch_requests AS col_web_fetch,
		l.usage_input_cache_scope AS col_input_cache_scope,
		l.tracking_metrics_version AS tracking_version
	FROM request_logs l
	LEFT JOIN providers p ON p.id = l.provider_id` + where + `
),
prices AS (
	SELECT k.provider_type, k.provider_tag, k.model, k.served_model,
		price.provider AS price_provider,
		price.input_usd_per_million AS price_input,
		price.output_usd_per_million AS price_output,
		price.cache_read_usd_per_million AS price_cache_read,
		price.cache_creation_usd_per_million AS price_cache_creation
	FROM (
		SELECT DISTINCT provider_type, provider_tag, model, served_model FROM base
	) k
	LEFT JOIN LATERAL (
		SELECT mp.provider, mp.input_usd_per_million, mp.output_usd_per_million,
		       mp.cache_read_usd_per_million, mp.cache_creation_usd_per_million
		FROM model_pricing mp
		WHERE mp.model IN (NULLIF(k.served_model, ''), k.model)
		  AND mp.provider IN (NULLIF(k.provider_tag, ''), NULLIF(k.provider_type, ''), '*')
		ORDER BY
			CASE
				WHEN mp.provider = NULLIF(k.provider_tag, '') THEN 0
				WHEN mp.provider = NULLIF(k.provider_type, '') THEN 1
				ELSE 2
			END,
			CASE WHEN mp.model = NULLIF(k.served_model, '') THEN 0 ELSE 1 END,
			mp.provider, mp.model
		LIMIT 1
	) price ON TRUE
),
norm AS (
	SELECT base.*,
		prices.price_provider, prices.price_input, prices.price_output,
		prices.price_cache_read, prices.price_cache_creation,
		CASE WHEN usage_recorded THEN COALESCE(` + usageNumber("input_tokens") + `, 0) END AS input_tokens,
		CASE WHEN usage_recorded THEN COALESCE(` + usageNumber("output_tokens") + `, 0) END AS output_tokens,
		CASE WHEN usage_recorded THEN COALESCE(` + usageNumber("cache_read_input_tokens") + `, 0) END AS cache_read_tokens,
		CASE WHEN tracking_version = 0 THEN COALESCE(col_cache_creation, ` + usageNumber("cache_creation_input_tokens") + `) ELSE col_cache_creation END AS cache_creation_tokens,
		CASE WHEN tracking_version = 0 THEN COALESCE(col_reasoning, ` + usageNumber("reasoning_tokens") + `) ELSE col_reasoning END AS reasoning_tokens,
		CASE WHEN tracking_version = 0 THEN COALESCE(col_web_search, ` + usageNumber("web_search_requests") + `) ELSE col_web_search END AS web_search_requests,
		CASE WHEN tracking_version = 0 THEN COALESCE(col_web_fetch, ` + usageNumber("web_fetch_requests") + `) ELSE col_web_fetch END AS web_fetch_requests,
		COALESCE(col_input_cache_scope, ` + inputCacheScopeSQL("base.provider_type") + `) AS input_cache_scope
	FROM base
	LEFT JOIN prices ON prices.provider_type = base.provider_type
		AND prices.provider_tag = base.provider_tag
		AND prices.model = base.model
		AND prices.served_model = base.served_model
),
calc AS (
	SELECT norm.*,
		CASE WHEN usage_recorded AND input_cache_scope IN ('inclusive_read', 'inclusive_read_write')
		     THEN GREATEST(input_tokens - cache_read_tokens
		         - CASE WHEN input_cache_scope = 'inclusive_read_write' THEN COALESCE(cache_creation_tokens, 0) ELSE 0 END, 0)
		     ELSE COALESCE(input_tokens, 0) END AS billed_input_tokens,
		(usage_recorded
		 AND price_provider IS NOT NULL
		 AND (COALESCE(input_tokens, 0) = 0 OR price_input IS NOT NULL)
		 AND (COALESCE(output_tokens, 0) = 0 OR price_output IS NOT NULL)
		 AND (COALESCE(cache_read_tokens, 0) = 0 OR price_cache_read IS NOT NULL)
		 AND (COALESCE(cache_creation_tokens, 0) = 0 OR price_cache_creation IS NOT NULL)
		 AND (input_cache_scope IS NOT NULL OR (COALESCE(cache_read_tokens, 0) = 0 AND COALESCE(cache_creation_tokens, 0) = 0))
		) AS price_complete
	FROM norm
)`
}

type aggScan struct {
	requests                        int64
	failures                        int64
	usageRecorded                   int64
	usageMissing                    int64
	inputTokensSum                  sql.NullInt64
	outputTokensSum                 sql.NullInt64
	cacheReadTokensSum              sql.NullInt64
	cacheCreationRecorded           int64
	cacheCreationSum                sql.NullInt64
	reasoningRecorded               int64
	reasoningSum                    sql.NullInt64
	webSearchRecorded               int64
	webSearchSum                    sql.NullInt64
	webFetchRecorded                int64
	webFetchSum                     sql.NullInt64
	toolCallsRecorded               int64
	toolCallsSum                    sql.NullInt64
	reqWithClientTools              int64
	reqWithWebTools                 int64
	ttftRecorded                    int64
	ttftP50                         sql.NullInt64
	ttftP95                         sql.NullInt64
	latencyP50                      sql.NullInt64
	latencyP95                      sql.NullInt64
	generationRecorded              int64
	generationP50                   sql.NullInt64
	generationP95                   sql.NullInt64
	genOutputSum                    sql.NullInt64
	genMSSum                        sql.NullInt64
	genBased                        int64
	inclusiveReadInputRequests      int64
	inclusiveReadWriteInputRequests int64
	exclusiveInputRequests          int64
	unknownNormalizationRequests    int64
	costSum                         sql.NullFloat64
	pricedRequests                  int64
	unknownPriceRequests            int64
	incompletePriceRequests         int64
	missingUsageRequests            int64
}

// dest returns scan targets in aggColumnDefs order.
func (a *aggScan) dest() []any {
	return []any{
		&a.requests, &a.failures, &a.usageRecorded, &a.usageMissing,
		&a.inputTokensSum, &a.outputTokensSum, &a.cacheReadTokensSum,
		&a.cacheCreationRecorded, &a.cacheCreationSum,
		&a.reasoningRecorded, &a.reasoningSum,
		&a.webSearchRecorded, &a.webSearchSum,
		&a.webFetchRecorded, &a.webFetchSum,
		&a.toolCallsRecorded, &a.toolCallsSum,
		&a.reqWithClientTools, &a.reqWithWebTools,
		&a.ttftRecorded, &a.ttftP50, &a.ttftP95,
		&a.latencyP50, &a.latencyP95,
		&a.generationRecorded, &a.generationP50, &a.generationP95,
		&a.genOutputSum, &a.genMSSum, &a.genBased,
		&a.inclusiveReadInputRequests, &a.inclusiveReadWriteInputRequests,
		&a.exclusiveInputRequests, &a.unknownNormalizationRequests,
		&a.costSum, &a.pricedRequests, &a.unknownPriceRequests,
		&a.incompletePriceRequests, &a.missingUsageRequests,
	}
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAgg(rs rowScanner, prefix, suffix []any) (aggScan, error) {
	var a aggScan
	dest := make([]any, 0, len(prefix)+len(aggColumnDefs)+len(suffix))
	dest = append(dest, prefix...)
	dest = append(dest, a.dest()...)
	dest = append(dest, suffix...)
	if err := rs.Scan(dest...); err != nil {
		return aggScan{}, err
	}
	return a, nil
}

func sumPtr(v sql.NullInt64, recorded int64) *int64 {
	if recorded == 0 {
		return nil
	}
	out := int64(0)
	if v.Valid {
		out = v.Int64
	}
	return &out
}

func nullIntPtr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	out := v.Int64
	return &out
}

func (a *aggScan) aggregate() StatsAggregate {
	out := StatsAggregate{
		Requests: a.requests,
		Failures: a.failures,
		ErrorRate: func() *float64 {
			if a.requests == 0 {
				return nil
			}
			v := float64(a.failures) / float64(a.requests)
			return &v
		}(),
		Tokens: StatsTokens{
			InputTokens:           sumPtr(a.inputTokensSum, a.usageRecorded),
			OutputTokens:          sumPtr(a.outputTokensSum, a.usageRecorded),
			CacheReadTokens:       sumPtr(a.cacheReadTokensSum, a.usageRecorded),
			CacheCreationTokens:   sumPtr(a.cacheCreationSum, a.cacheCreationRecorded),
			ReasoningTokens:       sumPtr(a.reasoningSum, a.reasoningRecorded),
			WebSearchRequests:     sumPtr(a.webSearchSum, a.webSearchRecorded),
			WebFetchRequests:      sumPtr(a.webFetchSum, a.webFetchRecorded),
			UsageRecorded:         a.usageRecorded,
			UsageMissing:          a.usageMissing,
			CacheCreationRecorded: a.cacheCreationRecorded,
			CacheCreationMissing:  a.requests - a.cacheCreationRecorded,
			ReasoningRecorded:     a.reasoningRecorded,
			ReasoningMissing:      a.requests - a.reasoningRecorded,
			WebSearchRecorded:     a.webSearchRecorded,
			WebSearchMissing:      a.requests - a.webSearchRecorded,
			WebFetchRecorded:      a.webFetchRecorded,
			WebFetchMissing:       a.requests - a.webFetchRecorded,
		},
		Cost: StatsCost{
			Currency:                        "USD",
			IsEstimate:                      true,
			Basis:                           "current_price_table",
			PricedRequests:                  a.pricedRequests,
			UnknownPriceRequests:            a.unknownPriceRequests,
			IncompletePriceRequests:         a.incompletePriceRequests,
			MissingUsageRequests:            a.missingUsageRequests,
			InclusiveReadInputRequests:      a.inclusiveReadInputRequests,
			InclusiveReadWriteInputRequests: a.inclusiveReadWriteInputRequests,
			ExclusiveInputRequests:          a.exclusiveInputRequests,
			UnknownNormalizationRequests:    a.unknownNormalizationRequests,
		},
		TTFTMS: StatsDuration{
			P50: nullIntPtr(a.ttftP50), P95: nullIntPtr(a.ttftP95),
			Recorded: a.ttftRecorded, Missing: a.requests - a.ttftRecorded,
		},
		LatencyMS: StatsDuration{
			P50: nullIntPtr(a.latencyP50), P95: nullIntPtr(a.latencyP95),
			Recorded: a.requests, Missing: 0,
		},
		GenerationMS: StatsDuration{
			P50: nullIntPtr(a.generationP50), P95: nullIntPtr(a.generationP95),
			Recorded: a.generationRecorded, Missing: a.requests - a.generationRecorded,
		},
		Throughput: StatsThroughput{
			BasedOnRequests:  a.genBased,
			ExcludedRequests: a.requests - a.genBased,
			Basis:            "output_tokens_per_second_over_generation_time",
		},
		Tools: StatsTools{
			ClientToolCalls:         sumPtr(a.toolCallsSum, a.toolCallsRecorded),
			ClientToolCallsRecorded: a.toolCallsRecorded,
			ClientToolCallsMissing:  a.requests - a.toolCallsRecorded,
			RequestsWithClientTools: a.reqWithClientTools,
			RequestsWithWebTools:    a.reqWithWebTools,
		},
	}
	if a.pricedRequests > 0 && a.costSum.Valid {
		v := a.costSum.Float64
		out.Cost.EstimatedUSD = &v
	}
	if a.genBased > 0 && a.genMSSum.Valid && a.genMSSum.Int64 > 0 && a.genOutputSum.Valid {
		v := float64(a.genOutputSum.Int64) / (float64(a.genMSSum.Int64) / 1000)
		out.Throughput.OutputTokensPerSecond = &v
	}
	return out
}

// QueryStats returns totals, UTC-aligned time buckets and breakdowns for the
// filter. since/until are inclusive unix seconds and must be set; bucket is
// "hour" or "day"; limit/offset paginate each breakdown list. The range is
// bounded to MaxStatsBuckets buckets.
func (s *Store) QueryStats(ctx context.Context, f RequestLogFilter, bucket string, limit, offset int) (StatsResult, error) {
	if f.Since <= 0 || f.Until <= 0 || f.Since > f.Until {
		return StatsResult{}, fmt.Errorf("storage: stats needs since <= until (unix seconds): %w", ErrInvalid)
	}
	if bucket == "" {
		bucket = StatsBucketHour
	}
	bucketSeconds, ok := StatsBucketWidth(bucket)
	if !ok {
		return StatsResult{}, fmt.Errorf("storage: unknown stats bucket %q: %w", bucket, ErrInvalid)
	}
	if (f.Until-f.Since)/bucketSeconds+1 > MaxStatsBuckets {
		return StatsResult{}, fmt.Errorf("storage: stats range exceeds %d buckets: %w", MaxStatsBuckets, ErrInvalid)
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	if offset < 0 {
		offset = 0
	}

	where, filterArgs := f.whereClause()
	cte := statsCTE(where)
	out := StatsResult{
		Since:   f.Since,
		Until:   f.Until,
		Bucket:  bucket,
		Limit:   limit,
		Offset:  offset,
		Buckets: make([]StatsBucket, 0),
		Breakdowns: StatsBreakdowns{
			Models:       StatsBreakdownSection{Entries: []StatsBreakdownEntry{}},
			Providers:    StatsBreakdownSection{Entries: []StatsBreakdownEntry{}},
			Keys:         StatsBreakdownSection{Entries: []StatsBreakdownEntry{}},
			Protocols:    StatsBreakdownSection{Entries: []StatsBreakdownEntry{}},
			ErrorClasses: StatsBreakdownSection{Entries: []StatsBreakdownEntry{}},
		},
	}

	// Materialize the normalized range once in a session temp table inside a
	// transaction, so totals, buckets and the five breakdowns share one scan
	// of request_logs without pulling the range into process memory.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return StatsResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	createQ := "CREATE TEMP TABLE stats_calc ON COMMIT DROP AS " + cte + " SELECT * FROM calc" //nolint:gosec // cte is built from fixed literals and placeholders
	if _, err := tx.ExecContext(ctx, createQ, filterArgs...); err != nil {
		return StatsResult{}, err
	}

	// Totals.
	totalsQ := "SELECT " + aggColsSQL() + " FROM stats_calc"
	var totalsScan aggScan
	totalsDest := totalsScan.dest()
	if err := tx.QueryRowContext(ctx, totalsQ).Scan(totalsDest...); err != nil {
		return StatsResult{}, err
	}
	out.Totals = totalsScan.aggregate()

	// Buckets.
	bucketExpr := "(floor(EXTRACT(EPOCH FROM ts)::double precision / $1::bigint)::bigint * $1::bigint)"
	bucketsQ := "SELECT " + bucketExpr + " AS bucket_start, " + aggColsSQL() + " FROM stats_calc GROUP BY bucket_start ORDER BY bucket_start ASC" //nolint:gosec // fixed literals and placeholders
	brows, err := tx.QueryContext(ctx, bucketsQ, bucketSeconds)
	if err != nil {
		return StatsResult{}, err
	}
	for brows.Next() {
		var start int64
		a, err := scanAgg(brows, []any{&start}, nil)
		if err != nil {
			_ = brows.Close()
			return StatsResult{}, err
		}
		out.Buckets = append(out.Buckets, StatsBucket{
			Start: start, End: start + bucketSeconds, StatsAggregate: a.aggregate(),
		})
	}
	if err := brows.Err(); err != nil {
		_ = brows.Close()
		return StatsResult{}, err
	}
	_ = brows.Close()

	type dim struct {
		keyExpr string
		extra   string
		assign  func(*StatsBreakdownSection)
	}
	dims := []dim{
		{"model", "", func(sec *StatsBreakdownSection) { out.Breakdowns.Models = *sec }},
		{"provider_id", "", func(sec *StatsBreakdownSection) { out.Breakdowns.Providers = *sec }},
		{"client_key_id", "", func(sec *StatsBreakdownSection) { out.Breakdowns.Keys = *sec }},
		{"protocol", "", func(sec *StatsBreakdownSection) { out.Breakdowns.Protocols = *sec }},
		{"error_class", "WHERE status >= 400 OR has_error OR error_class IS NOT NULL", func(sec *StatsBreakdownSection) { out.Breakdowns.ErrorClasses = *sec }},
	}
	for _, d := range dims {
		sec, err := queryBreakdown(ctx, tx, d.keyExpr, d.extra, limit, offset)
		if err != nil {
			return StatsResult{}, err
		}
		d.assign(&sec)
	}
	if err := tx.Commit(); err != nil {
		return StatsResult{}, err
	}
	return out, nil
}

func queryBreakdown(ctx context.Context, tx *sql.Tx, keyExpr, extraWhere string, limit, offset int) (StatsBreakdownSection, error) {
	inner := "SELECT " + keyExpr + " AS key, " + aggColsSQL() + " FROM stats_calc " + extraWhere + " GROUP BY " + keyExpr
	q := "SELECT g.key, " + aggColsPrefixed("g") + ", COUNT(*) OVER () AS total_entries FROM (" + inner + ") g ORDER BY g.requests DESC, COALESCE(g.key, '') ASC, g.key ASC NULLS FIRST LIMIT $1 OFFSET $2" //nolint:gosec // fixed literals and placeholders
	rows, err := tx.QueryContext(ctx, q, limit, offset)
	if err != nil {
		return StatsBreakdownSection{}, err
	}
	sec := StatsBreakdownSection{Entries: make([]StatsBreakdownEntry, 0), Total: 0}
	gotTotal := false
	for rows.Next() {
		var key sql.NullString
		var totalEntries int64
		a, err := scanAgg(rows, []any{&key}, []any{&totalEntries})
		if err != nil {
			_ = rows.Close()
			return StatsBreakdownSection{}, err
		}
		var keyPtr *string
		if key.Valid && key.String != "" {
			k := key.String
			keyPtr = &k
		}
		sec.Entries = append(sec.Entries, StatsBreakdownEntry{Key: keyPtr, StatsAggregate: a.aggregate()})
		if !gotTotal {
			sec.Total = int(totalEntries)
			gotTotal = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return StatsBreakdownSection{}, err
	}
	_ = rows.Close()
	if !gotTotal && offset > 0 {
		countQ := "SELECT COUNT(*) FROM (SELECT 1 FROM stats_calc " + extraWhere + " GROUP BY " + keyExpr + ") g"
		var total int
		if err := tx.QueryRowContext(ctx, countQ).Scan(&total); err != nil {
			return StatsBreakdownSection{}, err
		}
		sec.Total = total
	}
	return sec, nil
}
