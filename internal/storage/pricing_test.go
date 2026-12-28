package storage

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
)

// Spec: pricing is an editable USD table per provider/model; seed values come
// from the providers' official pricing pages (read 2026-12-28) with no
// invented price for unknown models, and a null cache rate means the provider
// published none.

func f64(v float64) *float64 { return &v }

func TestModelPricing_SeededAndEditable(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()

	rows, err := s.ListModelPricing(ctx)
	if err != nil {
		t.Fatalf("ListModelPricing: %v", err)
	}
	byKey := map[string]ModelPrice{}
	for _, r := range rows {
		byKey[r.Provider+"/"+r.Model] = r
	}
	sn, ok := byKey["anthropic/claude-sonnet-5"]
	if !ok {
		t.Fatalf("seed anthropic/claude-sonnet-5 missing")
	}
	// Official Anthropic pricing page / Claude Sonnet 5 model page
	// (accessed 2026-12-28): $2 input, $10 output, $0.20 cache read,
	// $2.50 5m cache write.
	if sn.InputUSDPerMillion == nil || *sn.InputUSDPerMillion != 2 ||
		sn.OutputUSDPerMillion == nil || *sn.OutputUSDPerMillion != 10 ||
		sn.CacheReadUSDPerMillion == nil || *sn.CacheReadUSDPerMillion != 0.20 ||
		sn.CacheCreationUSDPerMillion == nil || *sn.CacheCreationUSDPerMillion != 2.5 {
		t.Errorf("seed claude-sonnet-5 = %+v, want 2/10/0.20/2.50", sn)
	}
	if !strings.Contains(sn.Source, "https://platform.claude.com/docs/en/about-claude/pricing") ||
		!strings.Contains(sn.Source, "accessed 2026-12-28") || !strings.Contains(sn.Source, "verified") {
		t.Errorf("seed source lacks full URL/date/verification marker: %q", sn.Source)
	}
	if oa, ok := byKey["anthropic-oauth/claude-sonnet-5"]; !ok || !strings.Contains(oa.Source, "unverified") {
		t.Errorf("OAuth seed must mark the estimate unverified: %+v", oa)
	}
	if cu, ok := byKey["custom-openai/gpt-5"]; !ok || !strings.Contains(cu.Source, "https://developers.openai.com/api/docs/models/gpt-5") ||
		!strings.Contains(cu.Source, "unverified") {
		t.Errorf("custom-openai seed provenance = %+v", cu)
	}
	oll, ok := byKey["ollama-cloud/glm-5.3"]
	if !ok {
		t.Fatalf("seed ollama-cloud/glm-5.3 missing")
	}
	// Ollama pricing page publishes input/cached input/output; cache
	// creation is not published and stays NULL instead of an invented rate.
	if oll.InputUSDPerMillion == nil || *oll.InputUSDPerMillion != 1.40 ||
		oll.OutputUSDPerMillion == nil || *oll.OutputUSDPerMillion != 4.40 ||
		oll.CacheReadUSDPerMillion == nil || *oll.CacheReadUSDPerMillion != 0.26 ||
		oll.CacheCreationUSDPerMillion != nil {
		t.Errorf("seed glm-5.3 = %+v, want 1.40/4.40/0.26/null", oll)
	}

	// Manual override replaces the row.
	if err := s.UpsertModelPricing(ctx, ModelPrice{
		Provider: "anthropic", Model: "claude-sonnet-5",
		InputUSDPerMillion: f64(9), OutputUSDPerMillion: f64(18),
		CacheReadUSDPerMillion: f64(0.9),
		Source:                 "manual",
	}); err != nil {
		t.Fatalf("UpsertModelPricing: %v", err)
	}
	rows, err = s.ListModelPricing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Provider == "anthropic" && r.Model == "claude-sonnet-5" {
			if r.InputUSDPerMillion == nil || *r.InputUSDPerMillion != 9 ||
				r.CacheCreationUSDPerMillion != nil {
				t.Errorf("override not applied: %+v", r)
			}
			if r.Source != "manual" || r.UpdatedAt <= 0 {
				t.Errorf("override metadata: %+v", r)
			}
		}
	}

	if err := s.DeleteModelPricing(ctx, "anthropic", "claude-sonnet-5"); err != nil {
		t.Fatalf("DeleteModelPricing: %v", err)
	}
	if err := s.DeleteModelPricing(ctx, "anthropic", "claude-sonnet-5"); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleting a missing row = %v, want ErrNotFound", err)
	}
}

func TestModelPricing_Validation(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()

	cases := []struct {
		name string
		p    ModelPrice
	}{
		{"missing provider", ModelPrice{Model: "m", InputUSDPerMillion: f64(1), OutputUSDPerMillion: f64(1)}},
		{"missing model", ModelPrice{Provider: "p", InputUSDPerMillion: f64(1), OutputUSDPerMillion: f64(1)}},
		{"missing input", ModelPrice{Provider: "p", Model: "m", OutputUSDPerMillion: f64(1)}},
		{"missing output", ModelPrice{Provider: "p", Model: "m", InputUSDPerMillion: f64(1)}},
		{"negative", ModelPrice{Provider: "p", Model: "m", InputUSDPerMillion: f64(-1), OutputUSDPerMillion: f64(1)}},
		{"nan", ModelPrice{Provider: "p", Model: "m", InputUSDPerMillion: f64(math.NaN()), OutputUSDPerMillion: f64(1)}},
		{"inf", ModelPrice{Provider: "p", Model: "m", InputUSDPerMillion: f64(math.Inf(1)), OutputUSDPerMillion: f64(1)}},
		{"negative cache", ModelPrice{Provider: "p", Model: "m", InputUSDPerMillion: f64(1), OutputUSDPerMillion: f64(1), CacheReadUSDPerMillion: f64(-0.1)}},
	}
	for _, tc := range cases {
		if err := s.UpsertModelPricing(ctx, tc.p); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", tc.name, err)
		}
	}
}

func TestLookupPrice_Specificity(t *testing.T) {
	prices := []ModelPrice{
		{Provider: "*", Model: "m", InputUSDPerMillion: f64(1), OutputUSDPerMillion: f64(1)},
		{Provider: "anthropic", Model: "m", InputUSDPerMillion: f64(2), OutputUSDPerMillion: f64(2)},
		{Provider: "tag", Model: "m", InputUSDPerMillion: f64(3), OutputUSDPerMillion: f64(3)},
		{Provider: "anthropic", Model: "served", InputUSDPerMillion: f64(4), OutputUSDPerMillion: f64(4)},
	}
	// Tag beats type, which beats wildcard.
	if p, ok := LookupPrice(prices, "tag", "anthropic", "m", ""); !ok || *p.InputUSDPerMillion != 3 {
		t.Errorf("tag preference failed: %+v %v", p, ok)
	}
	if p, ok := LookupPrice(prices, "", "anthropic", "m", ""); !ok || *p.InputUSDPerMillion != 2 {
		t.Errorf("type preference failed: %+v %v", p, ok)
	}
	if p, ok := LookupPrice(prices, "", "other", "m", ""); !ok || *p.InputUSDPerMillion != 1 {
		t.Errorf("wildcard preference failed: %+v %v", p, ok)
	}
	// Within one provider, the served model wins over the requested one.
	if p, ok := LookupPrice(prices, "", "anthropic", "m", "served"); !ok || *p.InputUSDPerMillion != 4 {
		t.Errorf("served model preference failed: %+v %v", p, ok)
	}
	if _, ok := LookupPrice(prices, "", "other", "unknown", ""); ok {
		t.Error("unknown model must not resolve to a price")
	}
}

func TestInputCacheScope_FamiliesAndHeavyCacheCost(t *testing.T) {
	cases := []struct {
		providerType string
		wantScope    string
		known        bool
	}{
		{"anthropic", InputCacheExclusive, true},
		{"anthropic-oauth", InputCacheExclusive, true},
		{"custom-openai", InputCacheInclusiveRead, true},
		{"ollama-cloud", InputCacheInclusiveRead, true},
		{"ollama-native", InputCacheInclusiveRead, true},
		{"codex-oauth", InputCacheInclusiveReadWrite, true},
		{"unknown", "", false},
	}
	for _, tc := range cases {
		got, ok := InputCacheScopeForProvider(tc.providerType)
		if got != tc.wantScope || ok != tc.known {
			t.Errorf("scope(%q) = %q/%v, want %q/%v", tc.providerType, got, ok, tc.wantScope, tc.known)
		}
	}

	// Anthropic: input_tokens EXCLUDES cache read and cache creation
	// (total_input = cache_read + cache_creation + input_tokens). 50 input,
	// 10 output, 200k cache read, 100k cache creation at 2/10/0.20/2.50:
	// 0.0001 + 0.0001 + 0.04 + 0.25 = 0.2902.
	anth := ModelPrice{
		InputUSDPerMillion: f64(2), OutputUSDPerMillion: f64(10),
		CacheReadUSDPerMillion: f64(0.2), CacheCreationUSDPerMillion: f64(2.5),
	}
	cost, ok := EstimateCostUSD(UsageTokens{
		Input: 50, Output: 10, CacheRead: 200_000, CacheCreation: 100_000,
	}, anth, InputCacheExclusive)
	if !ok || math.Abs(cost-0.2902) > 1e-9 {
		t.Errorf("anthropic heavy cache cost = %v ok=%v, want 0.2902", cost, ok)
	}

	// Ollama (inclusive_read): prompt_eval_count INCLUDES cached tokens, no
	// cache-creation bucket. 1M prompt with 800k cached + 100k output at
	// 1.40/4.40/0.26: ordinary 200k*1.40=0.28 + cached 800k*0.26=0.208 +
	// output 100k*4.40=0.44 => 0.928 (raw input alone would be 1.40).
	oll := ModelPrice{
		InputUSDPerMillion: f64(1.40), OutputUSDPerMillion: f64(4.40),
		CacheReadUSDPerMillion: f64(0.26),
	}
	cost, ok = EstimateCostUSD(UsageTokens{
		Input: 1_000_000, Output: 100_000, CacheRead: 800_000,
	}, oll, InputCacheInclusiveRead)
	if !ok || math.Abs(cost-0.928) > 1e-9 {
		t.Errorf("ollama heavy cache cost = %v ok=%v, want 0.928", cost, ok)
	}

	// OpenAI Chat/Responses (inclusive_read_write): input INCLUDES cached
	// and cache-write tokens. 300050 input = 200000 cached + 100000 write +
	// 50 ordinary; 10 output at gpt-6.2-sol 2/10/0.10/2.50:
	// 50*2=100 + 10*10=100 + 200000*0.10=20000 + 100000*2.5=250000 => 0.2702.
	oai := ModelPrice{
		InputUSDPerMillion: f64(2), OutputUSDPerMillion: f64(10),
		CacheReadUSDPerMillion: f64(0.10), CacheCreationUSDPerMillion: f64(2.5),
	}
	cost, ok = EstimateCostUSD(UsageTokens{
		Input: 300_050, Output: 10, CacheRead: 200_000, CacheCreation: 100_000,
	}, oai, InputCacheInclusiveReadWrite)
	if !ok || math.Abs(cost-0.2702) > 1e-9 {
		t.Errorf("openai heavy cache cost = %v ok=%v, want 0.2702", cost, ok)
	}
	// A Chat-wire response reports only cached reads; the same cached
	// counter on an inclusive_read wire leaves cache creation billed
	// separately (not subtracted from input).
	cost, ok = EstimateCostUSD(UsageTokens{
		Input: 300_050, Output: 10, CacheRead: 200_000, CacheCreation: 100_000,
	}, oai, InputCacheInclusiveRead)
	// ordinary = 100050 * 2 = 200100; cached 20000; write 250000; output 100 => 0.4702.
	if !ok || math.Abs(cost-0.4702) > 1e-9 {
		t.Errorf("inclusive_read cost = %v ok=%v, want 0.4702", cost, ok)
	}

	// Unknown wire scope with cache tokens present is incomplete.
	if _, ok := EstimateCostUSD(UsageTokens{Input: 1000, CacheRead: 100}, anth, ""); ok {
		t.Error("unknown scope with cache tokens must be incomplete")
	}
}

func TestEstimateCostUSD_FormulaAndUnknownRates(t *testing.T) {
	price := ModelPrice{
		InputUSDPerMillion: f64(2), OutputUSDPerMillion: f64(10),
		CacheReadUSDPerMillion: f64(0.2), CacheCreationUSDPerMillion: f64(2.5),
	}
	// Exclusive Anthropic usage: 1M input ($2) + 100k output ($1) +
	// 500k cache read ($0.10) + 200k cache write ($0.50) = $3.60.
	cost, ok := EstimateCostUSD(UsageTokens{
		Input: 1_000_000, Output: 100_000, CacheRead: 500_000, CacheCreation: 200_000,
	}, price, InputCacheExclusive)
	if !ok || math.Abs(cost-3.60) > 1e-9 {
		t.Errorf("cost = %v ok=%v, want 3.60", cost, ok)
	}
	// A non-zero bucket with no published rate is incomplete, not free.
	noCacheWrite := price
	noCacheWrite.CacheCreationUSDPerMillion = nil
	if _, ok := EstimateCostUSD(UsageTokens{Input: 1, CacheCreation: 10}, noCacheWrite, InputCacheExclusive); ok {
		t.Error("missing cache-creation rate must make the estimate incomplete")
	}
	// A zero bucket needs no rate.
	if cost, ok := EstimateCostUSD(UsageTokens{Input: 1_000_000, CacheCreation: 0}, noCacheWrite, InputCacheExclusive); !ok || cost != 2 {
		t.Errorf("zero cache creation should still price: %v %v", cost, ok)
	}
}
