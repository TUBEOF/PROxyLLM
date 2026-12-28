package storage

import (
	"context"
	"errors"
	"math"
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
	if sn.Source == "" {
		t.Error("seed row carries no source URL/date")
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

func TestEstimateCostUSD_FormulaAndUnknownRates(t *testing.T) {
	price := ModelPrice{
		InputUSDPerMillion: f64(2), OutputUSDPerMillion: f64(10),
		CacheReadUSDPerMillion: f64(0.2), CacheCreationUSDPerMillion: f64(2.5),
	}
	// 1M input ($2) + 100k output ($1) + 500k cache read ($0.10) +
	// 200k cache write ($0.50) = $3.60.
	cost, ok := EstimateCostUSD(UsageTokens{
		Input: 1_000_000, Output: 100_000, CacheRead: 500_000, CacheCreation: 200_000,
	}, price)
	if !ok || math.Abs(cost-3.60) > 1e-9 {
		t.Errorf("cost = %v ok=%v, want 3.60", cost, ok)
	}
	// A non-zero bucket with no published rate is incomplete, not free.
	noCacheWrite := price
	noCacheWrite.CacheCreationUSDPerMillion = nil
	if _, ok := EstimateCostUSD(UsageTokens{Input: 1, CacheCreation: 10}, noCacheWrite); ok {
		t.Error("missing cache-creation rate must make the estimate incomplete")
	}
	// A zero bucket needs no rate.
	if cost, ok := EstimateCostUSD(UsageTokens{Input: 1_000_000, CacheCreation: 0}, noCacheWrite); !ok || cost != 2 {
		t.Errorf("zero cache creation should still price: %v %v", cost, ok)
	}
}
