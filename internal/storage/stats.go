package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"
)

// Statistics aggregate over request_logs. The response is deliberately
// explicit about missing data: a metric that was never recorded (pre-v11
// rows, or a request that produced no value) has a null total/percentile and
// a non-zero missing counter, never a fabricated zero. Empty time buckets
// are omitted (a gap means no requests). Cost is an estimate computed from
// each row's recorded usage against the current model_pricing table; it is
// not a historical invoice and price edits apply retroactively.

// StatsBucketHour and StatsBucketDay are the accepted bucket sizes.
const (
	StatsBucketHour = "hour"
	StatsBucketDay  = "day"
)

type usageJSON struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
}

type statsRow struct {
	ts           int64
	clientKeyID  string
	providerID   string
	providerType string
	providerTag  string
	model        string
	servedModel  string
	protocol     string
	status       int
	latencyMS    int64
	hasError     bool
	ttftMS       *int64
	generationMS *int64
	stopReason   *string
	errorClass   *string
	usageRaw     string
	cacheCreated *int64
	reasoning    *int64
	webSearch    *int64
	webFetch     *int64
	toolCalls    *int64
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
	Currency                string   `json:"currency"`
	IsEstimate              bool     `json:"is_estimate"`
	Basis                   string   `json:"basis"`
	EstimatedUSD            *float64 `json:"estimated_usd"`
	PricedRequests          int64    `json:"priced_requests"`
	UnknownPriceRequests    int64    `json:"unknown_price_requests"`
	IncompletePriceRequests int64    `json:"incomplete_price_requests"`
	MissingUsageRequests    int64    `json:"missing_usage_requests"`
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

type aggState struct {
	requests int64
	failures int64

	usageRecorded int64
	usageMissing  int64
	inputSum      int64
	outputSum     int64
	cacheReadSum  int64

	cacheCreationSum      int64
	cacheCreationRecorded int64
	cacheCreationMissing  int64
	reasoningSum          int64
	reasoningRecorded     int64
	reasoningMissing      int64
	webSearchSum          int64
	webSearchRecorded     int64
	webSearchMissing      int64
	webFetchSum           int64
	webFetchRecorded      int64
	webFetchMissing       int64
	toolCallsSum          int64
	toolCallsRecorded     int64
	toolCallsMissing      int64
	reqWithClientTools    int64
	reqWithWebTools       int64

	costSum         float64
	priced          int64
	unknownPrice    int64
	incompletePrice int64
	missingUsage    int64

	latencies   []int64
	ttfts       []int64
	genMS       []int64
	ttftMissing int64
	genMissing  int64

	genOutputSum int64
	genMSSum     int64
	genBased     int64
}

func newAggState() *aggState { return &aggState{} }

func (a *aggState) add(r statsRow, prices priceIndex) {
	a.requests++
	if r.status >= 400 || r.hasError {
		a.failures++
	}
	a.latencies = append(a.latencies, r.latencyMS)

	var u usageJSON
	usageOK := false
	if r.usageRaw != "" {
		if err := json.Unmarshal([]byte(r.usageRaw), &u); err == nil &&
			u.InputTokens != nil && u.OutputTokens != nil {
			usageOK = true
		}
	}
	if usageOK {
		a.usageRecorded++
		a.inputSum += *u.InputTokens
		a.outputSum += *u.OutputTokens
		var cacheRead, cacheCreation int64
		if u.CacheReadInputTokens != nil {
			cacheRead = *u.CacheReadInputTokens
		}
		if u.CacheCreationInputTokens != nil {
			cacheCreation = *u.CacheCreationInputTokens
		}
		a.cacheReadSum += cacheRead
		if price, ok := prices.lookup(r.providerTag, r.providerType, r.model, r.servedModel); ok {
			cost, ok := EstimateCostUSD(UsageTokens{
				Input: *u.InputTokens, Output: *u.OutputTokens,
				CacheRead: cacheRead, CacheCreation: cacheCreation,
			}, price)
			if ok {
				a.priced++
				a.costSum += cost
			} else {
				a.incompletePrice++
			}
		} else {
			a.unknownPrice++
		}
	} else {
		a.usageMissing++
		a.missingUsage++
	}

	if r.cacheCreated != nil {
		a.cacheCreationRecorded++
		a.cacheCreationSum += *r.cacheCreated
	} else {
		a.cacheCreationMissing++
	}
	if r.reasoning != nil {
		a.reasoningRecorded++
		a.reasoningSum += *r.reasoning
	} else {
		a.reasoningMissing++
	}
	if r.webSearch != nil {
		a.webSearchRecorded++
		a.webSearchSum += *r.webSearch
	} else {
		a.webSearchMissing++
	}
	if r.webFetch != nil {
		a.webFetchRecorded++
		a.webFetchSum += *r.webFetch
	} else {
		a.webFetchMissing++
	}
	if r.toolCalls != nil {
		a.toolCallsRecorded++
		a.toolCallsSum += *r.toolCalls
		if *r.toolCalls > 0 {
			a.reqWithClientTools++
		}
	} else {
		a.toolCallsMissing++
	}
	if (r.webSearch != nil && *r.webSearch > 0) || (r.webFetch != nil && *r.webFetch > 0) {
		a.reqWithWebTools++
	}

	if r.ttftMS != nil {
		a.ttfts = append(a.ttfts, *r.ttftMS)
	} else {
		a.ttftMissing++
	}
	if r.generationMS != nil {
		a.genMS = append(a.genMS, *r.generationMS)
		if *r.generationMS > 0 && usageOK {
			a.genOutputSum += *u.OutputTokens
			a.genMSSum += *r.generationMS
			a.genBased++
		}
	} else {
		a.genMissing++
	}
}

func int64SumPtr(sum, recorded int64) *int64 {
	if recorded == 0 {
		return nil
	}
	v := sum
	return &v
}

// nearestRank computes the p-th percentile with the nearest-rank method
// (rank = ceil(p/100 * n)), returning nil when there are no samples.
func nearestRank(sorted []int64, p float64) *int64 {
	n := len(sorted)
	if n == 0 {
		return nil
	}
	rank := int(math.Ceil(p / 100 * float64(n)))
	if rank < 1 {
		rank = 1
	}
	if rank > n {
		rank = n
	}
	v := sorted[rank-1]
	return &v
}

func durationStats(samples []int64, missing int64) StatsDuration {
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	return StatsDuration{
		P50:      nearestRank(samples, 50),
		P95:      nearestRank(samples, 95),
		Recorded: int64(len(samples)),
		Missing:  missing,
	}
}

func (a *aggState) result() StatsAggregate {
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
			InputTokens:           int64SumPtr(a.inputSum, a.usageRecorded),
			OutputTokens:          int64SumPtr(a.outputSum, a.usageRecorded),
			CacheReadTokens:       int64SumPtr(a.cacheReadSum, a.usageRecorded),
			CacheCreationTokens:   int64SumPtr(a.cacheCreationSum, a.cacheCreationRecorded),
			ReasoningTokens:       int64SumPtr(a.reasoningSum, a.reasoningRecorded),
			WebSearchRequests:     int64SumPtr(a.webSearchSum, a.webSearchRecorded),
			WebFetchRequests:      int64SumPtr(a.webFetchSum, a.webFetchRecorded),
			UsageRecorded:         a.usageRecorded,
			UsageMissing:          a.usageMissing,
			CacheCreationRecorded: a.cacheCreationRecorded,
			CacheCreationMissing:  a.cacheCreationMissing,
			ReasoningRecorded:     a.reasoningRecorded,
			ReasoningMissing:      a.reasoningMissing,
			WebSearchRecorded:     a.webSearchRecorded,
			WebSearchMissing:      a.webSearchMissing,
			WebFetchRecorded:      a.webFetchRecorded,
			WebFetchMissing:       a.webFetchMissing,
		},
		Cost: StatsCost{
			Currency:                "USD",
			IsEstimate:              true,
			Basis:                   "current_price_table",
			PricedRequests:          a.priced,
			UnknownPriceRequests:    a.unknownPrice,
			IncompletePriceRequests: a.incompletePrice,
			MissingUsageRequests:    a.missingUsage,
		},
		TTFTMS:       durationStats(a.ttfts, a.ttftMissing),
		LatencyMS:    durationStats(a.latencies, 0),
		GenerationMS: durationStats(a.genMS, a.genMissing),
		Throughput: StatsThroughput{
			BasedOnRequests:  a.genBased,
			ExcludedRequests: a.requests - a.genBased,
			Basis:            "output_tokens_divided_by_generation_ms",
		},
		Tools: StatsTools{
			ClientToolCalls:         int64SumPtr(a.toolCallsSum, a.toolCallsRecorded),
			ClientToolCallsRecorded: a.toolCallsRecorded,
			ClientToolCallsMissing:  a.toolCallsMissing,
			RequestsWithClientTools: a.reqWithClientTools,
			RequestsWithWebTools:    a.reqWithWebTools,
		},
	}
	if a.priced > 0 {
		v := a.costSum
		out.Cost.EstimatedUSD = &v
	}
	if a.genBased > 0 && a.genMSSum > 0 {
		v := float64(a.genOutputSum) / (float64(a.genMSSum) / 1000)
		out.Throughput.OutputTokensPerSecond = &v
	}
	return out
}

// QueryStats returns totals, UTC-aligned time buckets and breakdowns for the
// filter. since/until are inclusive unix seconds and must be set; bucket is
// "hour" or "day"; limit/offset paginate each breakdown list.
func (s *Store) QueryStats(ctx context.Context, f RequestLogFilter, bucket string, limit, offset int) (StatsResult, error) {
	if f.Since <= 0 || f.Until <= 0 || f.Since > f.Until {
		return StatsResult{}, fmt.Errorf("storage: stats needs since <= until (unix seconds): %w", ErrInvalid)
	}
	var bucketSeconds int64
	switch bucket {
	case "", StatsBucketHour:
		bucket = StatsBucketHour
		bucketSeconds = 3600
	case StatsBucketDay:
		bucketSeconds = 86400
	default:
		return StatsResult{}, fmt.Errorf("storage: unknown stats bucket %q: %w", bucket, ErrInvalid)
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

	where, args := f.whereClause()
	const statsSelect = `SELECT EXTRACT(EPOCH FROM l.ts)::bigint,
		COALESCE(l.client_key_id, ''), COALESCE(l.provider_id, ''),
		COALESCE(p.type, ''), COALESCE(p.config->>'tag', ''),
		COALESCE(l.model, ''), COALESCE(l.served_model, ''), COALESCE(l.protocol, ''),
		l.status, l.latency_ms,
		(l.error_redacted IS NOT NULL AND l.error_redacted <> ''),
		l.ttft_ms, l.generation_ms, l.stop_reason, l.error_class, l.usage,
		l.cache_creation_tokens, l.reasoning_tokens,
		l.web_search_requests, l.web_fetch_requests, l.tool_calls
		FROM request_logs l LEFT JOIN providers p ON p.id = l.provider_id`
	const statsOrder = ` ORDER BY l.ts ASC, l.id ASC`
	q := statsSelect + where + statsOrder //nolint:gosec // where is built from fixed literals only
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return StatsResult{}, err
	}
	defer func() { _ = rows.Close() }()

	var scanned []statsRow
	for rows.Next() {
		var r statsRow
		var ttft, gen, cacheCreation, reasoning, webSearch, webFetch, toolCalls sql.NullInt64
		var stopReason, errorClass sql.NullString
		var usage string
		if err := rows.Scan(&r.ts, &r.clientKeyID, &r.providerID,
			&r.providerType, &r.providerTag, &r.model, &r.servedModel, &r.protocol,
			&r.status, &r.latencyMS, &r.hasError,
			&ttft, &gen, &stopReason, &errorClass, &usage,
			&cacheCreation, &reasoning, &webSearch, &webFetch, &toolCalls); err != nil {
			return StatsResult{}, err
		}
		r.ttftMS = nullInt64Ptr(ttft)
		r.generationMS = nullInt64Ptr(gen)
		r.stopReason = nullStringPtr(stopReason)
		r.errorClass = nullStringPtr(errorClass)
		r.usageRaw = usage
		r.cacheCreated = nullInt64Ptr(cacheCreation)
		r.reasoning = nullInt64Ptr(reasoning)
		r.webSearch = nullInt64Ptr(webSearch)
		r.webFetch = nullInt64Ptr(webFetch)
		r.toolCalls = nullInt64Ptr(toolCalls)
		scanned = append(scanned, r)
	}
	if err := rows.Err(); err != nil {
		return StatsResult{}, err
	}

	prices, err := s.ListModelPricing(ctx)
	if err != nil {
		return StatsResult{}, err
	}
	out := aggregateStats(scanned, newPriceIndex(prices), bucket, bucketSeconds, limit, offset)
	out.Since = f.Since
	out.Until = f.Until
	out.Limit = limit
	out.Offset = offset
	return out, nil
}

func aggregateStats(rows []statsRow, prices priceIndex, bucket string, bucketSeconds int64, limit, offset int) StatsResult {
	totals := newAggState()
	byBucket := map[int64]*aggState{}
	byModel := map[string]*aggState{}
	byProvider := map[string]*aggState{}
	byKey := map[string]*aggState{}
	byProtocol := map[string]*aggState{}
	byErrorClass := map[string]*aggState{}

	state := func(m map[string]*aggState, key string) *aggState {
		a := m[key]
		if a == nil {
			a = newAggState()
			m[key] = a
		}
		return a
	}

	for _, r := range rows {
		totals.add(r, prices)
		bStart := r.ts / bucketSeconds
		if r.ts < 0 && r.ts%bucketSeconds != 0 {
			bStart--
		}
		bStart *= bucketSeconds
		if _, ok := byBucket[bStart]; !ok {
			byBucket[bStart] = newAggState()
		}
		byBucket[bStart].add(r, prices)
		state(byModel, r.model).add(r, prices)
		state(byProvider, r.providerID).add(r, prices)
		state(byKey, r.clientKeyID).add(r, prices)
		state(byProtocol, r.protocol).add(r, prices)
		if r.status >= 400 || r.hasError || r.errorClass != nil {
			key := ""
			if r.errorClass != nil {
				key = *r.errorClass
			}
			state(byErrorClass, key).add(r, prices)
		}
	}

	out := StatsResult{
		Bucket:  bucket,
		Totals:  totals.result(),
		Buckets: make([]StatsBucket, 0, len(byBucket)),
		Breakdowns: StatsBreakdowns{
			Models:       breakdownSection(byModel, limit, offset),
			Providers:    breakdownSection(byProvider, limit, offset),
			Keys:         breakdownSection(byKey, limit, offset),
			Protocols:    breakdownSection(byProtocol, limit, offset),
			ErrorClasses: breakdownSection(byErrorClass, limit, offset),
		},
	}
	starts := make([]int64, 0, len(byBucket))
	for start := range byBucket {
		starts = append(starts, start)
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i] < starts[j] })
	for _, start := range starts {
		out.Buckets = append(out.Buckets, StatsBucket{
			Start:          start,
			End:            start + bucketSeconds,
			StatsAggregate: byBucket[start].result(),
		})
	}
	return out
}

func breakdownSection(m map[string]*aggState, limit, offset int) StatsBreakdownSection {
	type entry struct {
		key   string
		state *aggState
	}
	list := make([]entry, 0, len(m))
	for k, v := range m {
		list = append(list, entry{key: k, state: v})
	}
	sort.Slice(list, func(i, j int) bool {
		ri, rj := list[i].state.requests, list[j].state.requests
		if ri != rj {
			return ri > rj
		}
		return list[i].key < list[j].key
	})
	total := len(list)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	page := list[offset:end]
	entries := make([]StatsBreakdownEntry, 0, len(page))
	for _, e := range page {
		var keyPtr *string
		if e.key != "" {
			k := e.key
			keyPtr = &k
		}
		entries = append(entries, StatsBreakdownEntry{
			Key:            keyPtr,
			StatsAggregate: e.state.result(),
		})
	}
	return StatsBreakdownSection{Entries: entries, Total: total}
}
