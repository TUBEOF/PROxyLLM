package storage

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"unicode"
)

// ModelPrice is one editable row of the USD price table. Rates are per
// million tokens. A nil rate means the provider publishes no rate for that
// bucket (the cost estimate is then incomplete, never invented); nil on
// input/output is rejected by UpsertModelPricing. Provider "*" is a wildcard
// matched when no provider-specific row exists.
type ModelPrice struct {
	Provider                   string
	Model                      string
	InputUSDPerMillion         *float64
	OutputUSDPerMillion        *float64
	CacheReadUSDPerMillion     *float64
	CacheCreationUSDPerMillion *float64
	Source                     string
	UpdatedAt                  int64
}

// PricingWildcardProvider matches every provider when no more specific price
// row (provider tag, then provider type) exists.
const PricingWildcardProvider = "*"

// UsageTokens is the billed token split the cost estimate multiplies by the
// price table. Reasoning tokens are a detail of output tokens and are not
// billed twice (Anthropic thinking pricing, platform.claude.com/docs/en/build-with-claude/thinking/pricing;
// OpenAI reasoning guide, developers.openai.com/api/docs/guides/reasoning;
// accessed 2026-12-28).
type UsageTokens struct {
	Input         int64
	Output        int64
	CacheRead     int64
	CacheCreation int64
}

func validRate(p *float64) bool {
	if p == nil {
		return true
	}
	return !math.IsNaN(*p) && !math.IsInf(*p, 0) && *p >= 0
}

func validPricingText(s string, max int) bool {
	if len(s) > max || strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return false
	}
	return true
}

func validateModelPrice(p ModelPrice) error {
	if strings.TrimSpace(p.Provider) == "" || strings.TrimSpace(p.Model) == "" ||
		!validPricingText(p.Provider, 256) || !validPricingText(p.Model, 256) {
		return fmt.Errorf("storage: pricing row needs provider and model: %w", ErrInvalid)
	}
	if !validPricingText(p.Source, 512) {
		return fmt.Errorf("storage: pricing source is not valid text: %w", ErrInvalid)
	}
	if p.InputUSDPerMillion == nil || p.OutputUSDPerMillion == nil {
		return fmt.Errorf("storage: pricing row needs input and output rates: %w", ErrInvalid)
	}
	if !validRate(p.InputUSDPerMillion) || !validRate(p.OutputUSDPerMillion) ||
		!validRate(p.CacheReadUSDPerMillion) || !validRate(p.CacheCreationUSDPerMillion) {
		return fmt.Errorf("storage: pricing rates must be finite and non-negative: %w", ErrInvalid)
	}
	return nil
}

func float64Arg(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func float64Ptr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

// ListModelPricing returns the whole price table in deterministic provider,
// model order.
func (s *Store) ListModelPricing(ctx context.Context) ([]ModelPrice, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT provider, model, input_usd_per_million, output_usd_per_million,
		       cache_read_usd_per_million, cache_creation_usd_per_million,
		       source, EXTRACT(EPOCH FROM updated_at)::bigint
		FROM model_pricing
		ORDER BY provider ASC, model ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ModelPrice
	for rows.Next() {
		var p ModelPrice
		var in, outRate, cr, cc sql.NullFloat64
		if err := rows.Scan(&p.Provider, &p.Model, &in, &outRate, &cr, &cc,
			&p.Source, &p.UpdatedAt); err != nil {
			return nil, err
		}
		p.InputUSDPerMillion = float64Ptr(in)
		p.OutputUSDPerMillion = float64Ptr(outRate)
		p.CacheReadUSDPerMillion = float64Ptr(cr)
		p.CacheCreationUSDPerMillion = float64Ptr(cc)
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpsertModelPricing writes one price row (last write wins) and refreshes its
// updated_at timestamp.
func (s *Store) UpsertModelPricing(ctx context.Context, p ModelPrice) error {
	p.Provider = strings.TrimSpace(p.Provider)
	p.Model = strings.TrimSpace(p.Model)
	if err := validateModelPrice(p); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO model_pricing
			(provider, model, input_usd_per_million, output_usd_per_million,
			 cache_read_usd_per_million, cache_creation_usd_per_million, source)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (provider, model) DO UPDATE SET
			input_usd_per_million = excluded.input_usd_per_million,
			output_usd_per_million = excluded.output_usd_per_million,
			cache_read_usd_per_million = excluded.cache_read_usd_per_million,
			cache_creation_usd_per_million = excluded.cache_creation_usd_per_million,
			source = excluded.source,
			updated_at = now()`,
		p.Provider, p.Model,
		float64Arg(p.InputUSDPerMillion), float64Arg(p.OutputUSDPerMillion),
		float64Arg(p.CacheReadUSDPerMillion), float64Arg(p.CacheCreationUSDPerMillion),
		p.Source)
	return err
}

// DeleteModelPricing removes one price row; a missing row is ErrNotFound.
func (s *Store) DeleteModelPricing(ctx context.Context, provider, model string) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM model_pricing WHERE provider = $1 AND model = $2`, provider, model)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("storage: pricing row %s/%s: %w", provider, model, ErrNotFound)
	}
	return nil
}

// priceIndex is the lookup form of the price table (built once per stats
// query rather than once per row).
type priceIndex map[string]ModelPrice

func newPriceIndex(prices []ModelPrice) priceIndex {
	idx := make(priceIndex, len(prices))
	for _, p := range prices {
		idx[p.Provider+"\x00"+p.Model] = p
	}
	return idx
}

// LookupPrice resolves the price row for one request. Providers are tried by
// specificity (custom provider tag, provider type, then "*"); within a
// provider the served model is tried before the requested model. A row that
// does not exist returns ok=false - an unknown model has no invented price.
func LookupPrice(prices []ModelPrice, providerTag, providerType, requestedModel, servedModel string) (ModelPrice, bool) {
	return newPriceIndex(prices).lookup(providerTag, providerType, requestedModel, servedModel)
}

func (byKey priceIndex) lookup(providerTag, providerType, requestedModel, servedModel string) (ModelPrice, bool) {
	providers := make([]string, 0, 3)
	add := func(s string) {
		if s == "" {
			return
		}
		for _, v := range providers {
			if v == s {
				return
			}
		}
		providers = append(providers, s)
	}
	add(providerTag)
	add(providerType)
	add(PricingWildcardProvider)

	models := make([]string, 0, 2)
	addModel := func(s string) {
		if s == "" {
			return
		}
		for _, v := range models {
			if v == s {
				return
			}
		}
		models = append(models, s)
	}
	addModel(servedModel)
	addModel(requestedModel)

	for _, provider := range providers {
		for _, model := range models {
			if p, ok := byKey[provider+"\x00"+model]; ok {
				return p, true
			}
		}
	}
	return ModelPrice{}, false
}

// billableInputTokens returns the uncached input tokens for a wire cache
// scope: inclusive_read wires (OpenAI Chat, Ollama) include cached reads in
// input_tokens; inclusive_read_write wires (OpenAI Responses) also include
// cache writes; exclusive wires (Anthropic) exclude both. The subtraction is
// clamped at zero against inconsistent upstream counters.
func billableInputTokens(u UsageTokens, scope string) (int64, bool) {
	switch scope {
	case InputCacheExclusive:
		return u.Input, true
	case InputCacheInclusiveRead:
		if ordinary := u.Input - u.CacheRead; ordinary > 0 {
			return ordinary, true
		}
		return 0, true
	case InputCacheInclusiveReadWrite:
		if ordinary := u.Input - u.CacheRead - u.CacheCreation; ordinary > 0 {
			return ordinary, true
		}
		return 0, true
	default:
		if u.CacheRead == 0 && u.CacheCreation == 0 {
			return u.Input, true
		}
		return 0, false
	}
}

// EstimateCostUSD prices one request's recorded usage against one price row
// and its wire cache scope (see InputCacheScopeForProvider). It returns
// ok=false when the scope is unknown with cache tokens present, or when a
// non-zero token bucket has no published rate — the estimate is incomplete
// rather than silently treating the bucket as free. Reasoning tokens are
// already part of Output and are not billed again.
func EstimateCostUSD(u UsageTokens, p ModelPrice, scope string) (float64, bool) {
	ordinaryInput, ok := billableInputTokens(u, scope)
	if !ok {
		return 0, false
	}
	var total float64
	if ordinaryInput > 0 {
		if p.InputUSDPerMillion == nil {
			return 0, false
		}
		total += float64(ordinaryInput) * *p.InputUSDPerMillion
	}
	if u.Output > 0 {
		if p.OutputUSDPerMillion == nil {
			return 0, false
		}
		total += float64(u.Output) * *p.OutputUSDPerMillion
	}
	if u.CacheRead > 0 {
		if p.CacheReadUSDPerMillion == nil {
			return 0, false
		}
		total += float64(u.CacheRead) * *p.CacheReadUSDPerMillion
	}
	if u.CacheCreation > 0 {
		if p.CacheCreationUSDPerMillion == nil {
			return 0, false
		}
		total += float64(u.CacheCreation) * *p.CacheCreationUSDPerMillion
	}
	return total / 1_000_000, true
}
