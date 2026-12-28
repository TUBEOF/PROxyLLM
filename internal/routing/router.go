package routing

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// Rule is one routing rule (storage:
// routing_rules table, extended by ADR-009). The deterministic resolution
// order is: key scope → model match → chain expansion → strategy →
// capability filter → health gate.
type Rule struct {
	// ID is the rule's storage identity. It keys the round-robin rotation
	// counters (per-rule, ADR-009) — empty ID rules share one counter.
	ID string

	// MatchModel is the model pattern to match: an exact name, or a
	// wildcard pattern in which `*` matches any run of characters
	// (e.g. `claude-*`, `*sonnet`, `claude-*-4-6`).
	MatchModel string

	// Chain is the ordered fallback chain of provider IDs OR provider
	// types. A type entry expands to all credentialed accounts of that
	// type at resolve time (ADR-009); an exact provider ID always wins
	// over a type of the same name.
	Chain []string

	// Priority orders rules with overlapping matches; higher wins.
	// Rules of equal priority resolve in registration order.
	Priority int

	// Enabled gates the rule; disabled rules are skipped.
	Enabled bool

	// Strategy is the per-rule candidate-ordering strategy (ADR-009):
	// empty inherits GlobalStrategy, otherwise round_robin or fill_first.
	Strategy Strategy
}

// ChainEntry is one resolved fallback step: the provider and the model to
// request on it.
type ChainEntry struct {
	ProviderID string
	Model      string
}

// Router resolves requests to deterministic fallback chains: the resolution
// is reproducible and testable, which is exactly why score/weight fuzzy
// routing was rejected as the primary mechanism — it is neither.
// ADR-009 restates determinism per request sequence: the round-robin
// counters are the only sequence-dependent state, per-rule and observable.
type Router struct {
	cfg    Config
	reg    provider.Registry
	health *HealthTracker

	// modelLookup is the implicit-route source (ADR-011): maps a model ID
	// to the provider ID of its models-table row, honoring the request
	// context (client disconnects cancel the read). Immutable after
	// construction (option-injected, never swapped) — no lock needed.
	// Nil disables the implicit route entirely.
	modelLookup func(ctx context.Context, modelID string) (providerID string, ok bool)

	// visionLookup reports whether the MODEL ROW for (provider, model) has
	// LEARNED whether it can see images (ADR-014). Same injection contract as
	// modelLookup: option-set at construction, never swapped, nil disables the
	// vision gate entirely —
	// which is what the no-pre-stream-gate decision above rests on wherever
	// capabilities were never learned.
	visionLookup func(ctx context.Context, providerID, model string) (canSeeImages, known bool)

	// mu guards the rule set, the alias map, the global strategy and the
	// round-robin counters — all of them replaceable at runtime (WebUI
	// routing/settings writes reload them). Readers take RLock; the reload
	// path takes Lock for one whole-set swap. KeyScopes stay startup-fixed:
	// they are the only routing input no WebUI page writes.
	mu    sync.RWMutex
	rules []Rule
	// claudeModelIDs are the models-table row IDs the generated
	// Claude-compatible aliases are derived from (ADR-023). Updated with the
	// alias map: SetAliases and SetClaudeModels both recompute the map.
	claudeModelIDs   []string
	generatedAliases map[string]string
	// rrCounters holds one atomic counter per rule, keyed by rule id. A
	// sync.Map rather than a map+mutex: rotation is per request, and the
	// counter is the only mutable state the resolve path touches.
	rrCounters sync.Map
}

// Config carries the routing inputs.
type Config struct {
	// Rules are the routing rules, priority-ordered at resolution time.
	Rules []Rule

	// Aliases map requested model names to configured primary models
	// (Claude Code alias resolution). A key is an exact name or a `*`
	// wildcard pattern; an exact entry wins, otherwise the matching
	// pattern with the most literal characters (ties: lexicographic)
	// resolves.
	Aliases map[string]string

	// TagAliases map a provider's additional names to its main tag: a
	// request for "<name>/<model>" routes exactly like "<tag>/<model>".
	// The map is one hop by construction (a target is a main tag, never
	// another name — the admin write boundary refuses such a save).
	TagAliases map[string]string

	// KeyScopes maps client key ID → allowed model patterns; a key with
	// no entry is unrestricted.
	KeyScopes map[string][]string

	// GlobalStrategy is the strategy for rules whose own Strategy is
	// StrategyInherit (ADR-009; config-KV routing_strategy, storage
	// default round_robin). Swappable at runtime via SetStrategy.
	GlobalStrategy Strategy

	// ModelFallbacks maps a source model ID to its ordered target model
	// IDs (models on other providers). Swappable at runtime via
	// SetModelFallbacks — the admin API's write hook keeps the live copy
	// current without restart. One-way: only the source's entry exists.
	ModelFallbacks map[string][]string
}

// Option configures a Router.
type Option func(*Router)

// WithRegistry sets the provider registry the capability filter and
// health gate consult.
func WithRegistry(reg provider.Registry) Option {
	return func(r *Router) { r.reg = reg }
}

// WithHealth sets the health tracker the health gate consults.
func WithHealth(h *HealthTracker) Option {
	return func(r *Router) { r.health = h }
}

// WithModelLookup sets the implicit-route source (ADR-011): a lookup of
// model ID → owning provider ID from the models table, honoring the
// request context (WithRequestContext — a client disconnect cancels the
// read). When no rule matches, a row routes the request to its provider as
// a one-entry chain (traced implicit_route — never silent). A nil lookup,
// a missing row, or a lookup failure keeps the no-route rejection:
// no rule → no route.
func WithModelLookup(lookup func(ctx context.Context, modelID string) (providerID string, ok bool)) Option {
	return func(r *Router) { r.modelLookup = lookup }
}

// WithModelVisionLookup sets the model-row vision source for the vision gate:
// whether the row for (providerID, model) has learned whether that model can
// see images. Returning known=false means "no opinion" and is PERMISSIVE — the
// entry stays. Nil (the default) disables the gate, which keeps the
// no-pre-stream-gate behavior for callers that never wire a store.
//
// This is the half of ADR-014's learning that was missing: the executor wrote
// vision:false on every capability_gap and NOTHING ever read it back, so the
// describe-the-image rescue re-ran on every turn of an image-bearing
// conversation. The gate consumes what the learning produces.
func WithModelVisionLookup(lookup func(ctx context.Context, providerID, model string) (canSeeImages, known bool)) Option {
	return func(r *Router) { r.visionLookup = lookup }
}

// NewRouter returns a Router for cfg.
func NewRouter(cfg Config, opts ...Option) *Router {
	r := &Router{cfg: cfg, rules: cfg.Rules}
	for _, opt := range opts {
		opt(r)
	}
	r.generatedAliases = GeneratedClaudeAliases(nil, cfg.Aliases)
	return r
}

// SetRules atomically replaces the live rule set (the admin API's reload
// hook: WebUI routing writes push the freshly stored rules into the router
// without restart). The caller keeps ownership of its input slice; the
// swap stores it as one whole set.
func (r *Router) SetRules(rules []Rule) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rules = rules
}

// SetAliases atomically replaces the live alias map (the admin API's
// reload hook: WebUI settings writes push the freshly stored alias map
// into the router without restart — same contract as SetRules).
func (r *Router) SetAliases(aliases map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg.Aliases = aliases
	r.generatedAliases = GeneratedClaudeAliases(r.claudeModelIDs, aliases)
}

// SetClaudeModels replaces the models-table row IDs the generated
// Claude-compatible aliases are derived from and recomputes that map
// (ADR-023). The caller keeps ownership of its input slice.
func (r *Router) SetClaudeModels(modelIDs []string) {
	ids := append([]string(nil), modelIDs...)
	sort.Strings(ids)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.claudeModelIDs = ids
	r.generatedAliases = GeneratedClaudeAliases(ids, r.cfg.Aliases)
}

// Aliases returns a snapshot of the explicit alias table (exact and wildcard
// keys). The catalog reads it to advertise the operator's Claude-compatible
// aliases (ADR-023).
func (r *Router) Aliases() map[string]string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]string, len(r.cfg.Aliases))
	for k, v := range r.cfg.Aliases {
		out[k] = v
	}
	return out
}

// GeneratedClaudeAliases returns a snapshot of the generated alias → model
// ID map.
func (r *Router) GeneratedClaudeAliases() map[string]string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]string, len(r.generatedAliases))
	for k, v := range r.generatedAliases {
		out[k] = v
	}
	return out
}

// ModelRoutable reports whether a model row is statically routable under the
// same gates the resolver applies: an enabled matching rule wins over the
// implicit row provider; a rule's chain expands exactly like expandChain
// (credentialed exact account or credentialed accounts of a chain type); and
// without a matching rule the row routes implicitly through its own provider
// account. Credentialless accounts (abandoned OAuth drafts) are skipped, just
// as the resolver skips them. The catalog uses it to skip advertising aliases
// whose target can never route (ADR-023).
func (r *Router) ModelRoutable(modelID, providerID string) bool {
	if r == nil {
		return false
	}
	rules, err := r.matchingRules(modelID)
	if err == nil && len(rules) > 0 {
		r.mu.RLock()
		chain := append([]string(nil), rules[0].Chain...)
		r.mu.RUnlock()
		return r.chainRoutable(chain)
	}
	if providerID == "" {
		return false
	}
	return r.chainRoutable([]string{providerID})
}

func (r *Router) chainRoutable(chain []string) bool {
	for _, entry := range chain {
		if p, ok := r.lookup(entry); ok {
			if cp, credentialed := p.(provider.CredentialedProvider); credentialed && !cp.HasCredential() {
				continue
			}
			return true
		}
		if accounts, _ := r.accountsOfType(entry); len(accounts) > 0 {
			return true
		}
	}
	return false
}

// SetTagAliases atomically replaces the live additional-name map (the admin
// API's reload hook after a provider's names are saved — same live-swap
// contract as SetAliases).
func (r *Router) SetTagAliases(aliases map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg.TagAliases = aliases
}

// SetStrategy atomically replaces the live global strategy (the admin
// API's reload hook for the routing_strategy KV write — same live-swap
// contract as SetRules/SetAliases). Per-rule strategies ride SetRules.
func (r *Router) SetStrategy(s Strategy) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg.GlobalStrategy = s
}

// SetModelFallbacks atomically replaces the live per-model fallback lists
// (the admin API's reload hook for a model-fallback write — same live-swap
// contract as SetAliases). The caller keeps ownership of its input map.
func (r *Router) SetModelFallbacks(lists map[string][]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg.ModelFallbacks = lists
}

// ModelFallbacks returns source's ordered fallback targets (nil when it has
// none). The request path consults this at resolution time; the returned
// slice is shared and must be read, never mutated.
func (r *Router) ModelFallbacks(source string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.ModelFallbacks[source]
}

// ResolveOptions carries per-request resolution modifiers.
type ResolveOptions struct {
	// KeyID is the client key; its scope gates the request (step 1).
	KeyID string

	// Ctx is the request context, handed to the implicit-route lookup
	// (ADR-011) so a client disconnect cancels the models-table read
	// instead of leaving it running after the client is gone.
	// Nil resolves to context.Background().
	Ctx context.Context
}

// WithKeyID resolves for a specific client key.
func WithKeyID(keyID string) ResolveOptions {
	return ResolveOptions{KeyID: keyID}
}

// WithRequestContext carries the request context into the resolver (the
// implicit-route lookup honors it — cancellation propagates end-to-end).
func WithRequestContext(ctx context.Context) ResolveOptions {
	return ResolveOptions{Ctx: ctx}
}

// ResolveChainFor resolves model to its fallback chain filtered by the
// required capabilities and health state. Skipped providers are recorded
// in the returned Trace (fallbacks are never silent).
//
// The Trace is returned by pointer: it embeds a mutex (concurrent-safe —
// the failover loop and the observability writer run on different
// goroutines once a stream is live), and copying a locked value is a bug.
func (r *Router) ResolveChainFor(model string, required provider.Capabilities, opts ...ResolveOptions) ([]ChainEntry, *Trace, error) {
	// Compose, don't overwrite: every HTTP surface passes WithKeyID +
	// WithRequestContext, and an assignment-style merge would lose the
	// key id (and with it the key-scope gate).
	var o ResolveOptions
	for _, opt := range opts {
		if opt.KeyID != "" {
			o.KeyID = opt.KeyID
		}
		if opt.Ctx != nil {
			o.Ctx = opt.Ctx
		}
	}
	if o.Ctx == nil {
		o.Ctx = context.Background()
	}
	return r.resolveWithTrace(model, required, o.KeyID, o.Ctx)
}

// StripContextMarker strips a trailing Claude Code context-window marker
// ("[1m]" / "[1M]", case-insensitive) from a model name. The marker is a
// client-side hint, never part of the model identity: hadMarker is true
// exactly when the returned base differs from the typed name.
func StripContextMarker(model string) (base string, hadMarker bool) {
	if len(model) >= 4 && strings.EqualFold(model[len(model)-4:], "[1m]") {
		return model[:len(model)-4], true
	}
	return model, false
}

// aliasTarget resolves model through the live alias table: the exact entry
// first, then the wildcard entries (the pattern with the most literal
// characters wins, ties lexicographic — one deterministic answer). One hop
// only: an alias target is never resolved again. The boolean reports whether
// any entry matched.
//
// Callers outside routing use AliasTarget to name the model a request will
// LAND on — the landed model's row is where the compatibility policy lives.
func (r *Router) aliasTarget(model string) (string, bool) {
	if r == nil {
		return "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if target, ok := r.cfg.Aliases[model]; ok {
		return target, true
	}
	// Generated exact aliases outrank wildcard patterns: an operator's
	// claude-* pattern must never redirect a generated alias away from its
	// model, while an explicit exact alias still wins above (ADR-023).
	if target, ok := r.generatedAliases[model]; ok {
		return target, true
	}
	return wildcardAlias(model, r.cfg.Aliases)
}

// AliasTarget resolves a client-typed model name the way resolveWithTrace
// does and reports whether any shift matched: the additional-name hop first
// (a request spelled "<name>/<model>" routes as the main prefix), then the
// alias table. It exists so a caller that must resolve something PER LANDED
// MODEL — the per-model compatibility policy, which the client-typed name
// usually has no row for — reaches the same answer the router routes on,
// instead of a second, drifting implementation of alias resolution. One hop
// each, in resolve order.
func (r *Router) AliasTarget(model string) (string, bool) {
	if r == nil {
		return "", false
	}
	if target, ok := r.tagAliasTarget(model); ok {
		// The pipeline routes the main-prefix spelling through the alias
		// table too — the same one-hop-per-stage order.
		if resolved, ok := r.aliasTarget(target); ok {
			return resolved, true
		}
		return target, true
	}
	return r.aliasTarget(model)
}

// RoutedModel returns the model ID a request is routed as: the context-window
// marker stripped, an additional provider name rewritten to the provider's
// main prefix, and an alias resolved to its target. It is the identity rules
// and stored per-model data are keyed by; the client keeps the name it typed.
func (r *Router) RoutedModel(model string) string {
	model, _ = StripContextMarker(model)
	if tagModel, ok := r.tagAliasTarget(model); ok {
		model = tagModel
	}
	if target, ok := r.aliasTarget(model); ok {
		model = target
	}
	return model
}

// tagAliasTarget resolves a model ID whose prefix is one of a provider's
// additional names to the provider's main prefix ("ax/glm-5.3" →
// "ollama-cloud/glm-5.3"). One hop only: the map's values are main tags,
// never other names. A name without a "/" is not a model ID and stays put.
func (r *Router) tagAliasTarget(model string) (string, bool) {
	if r == nil {
		return "", false
	}
	prefix, rest, ok := strings.Cut(model, "/")
	if !ok {
		return "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	tag, ok := r.cfg.TagAliases[prefix]
	if !ok {
		return "", false
	}
	return tag + "/" + rest, true
}

// resolveWithTrace runs the deterministic pipeline:
//
//  1. key scope  — the key's allowed patterns must match the model in the
//     spelling the client used or the provider's main-prefix spelling
//  2. tag name   — the model's prefix maps to the provider's main prefix
//  3. alias      — the requested name maps to the configured primary
//  4. rule match — exact before wildcard, priority before order
//  5. capability — skip chain entries lacking a required capability
//  6. health     — skip providers in cooldown
func (r *Router) resolveWithTrace(model string, required provider.Capabilities, keyID string, ctx context.Context) ([]ChainEntry, *Trace, error) {
	trace := &Trace{}

	// The Claude Code context-window marker ("[1m]"/"[1M]") is a
	// client-side hint, never part of the model identity: strip it and
	// route the base name, recording the override (never silent).
	typed := model
	base, hadMarker := StripContextMarker(model)
	if hadMarker {
		model = base
		trace.ContextOverride(typed, base)
	}

	// A provider's additional names are alternative spellings of its model
	// IDs: resolve the prefix up front so the key-scope check below covers
	// the main-prefix spelling too, then record the rewrite as its own
	// transition. One hop only.
	tagModel, tagAliased := r.tagAliasTarget(model)

	// Step 1: key scope. A key with patterns must match; a key with no
	// entry is unrestricted. Checked against the TYPED name first, then
	// also against the base name when a marker was stripped, and against
	// the main-prefix spelling when the prefix is an additional name — an
	// operator scope entry naming either form allows the request; a scope
	// without any still rejects.
	if pats := r.cfg.KeyScopes[keyID]; keyID != "" && len(pats) > 0 {
		allowed := matchAny(typed, pats)
		if !allowed && hadMarker {
			allowed = matchAny(base, pats)
		}
		if !allowed && tagAliased {
			allowed = matchAny(tagModel, pats)
		}
		if !allowed {
			trace.add(Event{Type: EventRejected, Reason: "key scope: model not allowed for key", Model: model})
			return nil, trace, noRoute(model)
		}
	}

	// Step 2: additional provider names. The request then routes exactly
	// like the main prefix — same alias resolution, rules, capabilities and
	// accounts — and the client keeps the name it typed (the surfaces echo
	// the requested ID).
	if tagAliased {
		trace.TagAlias(model, tagModel)
		model = tagModel
	}

	// Step 3: alias resolution. The exact entry first; then the wildcard
	// entries, the pattern with the most literal characters winning (ties:
	// lexicographic — one deterministic answer). Claude Code fires auxiliary
	// requests (the WebFetch apply call, the auto-mode classifier) with
	// versioned Claude IDs — claude-sonnet-4-6, claude-haiku-5-5, the dated
	// spellings alike — that no operator can enumerate, so a `claude-*`
	// or `claude-sonnet-*` pattern covers each family without an entry per
	// release. The resolution is traced like any alias, and an alias target
	// is never resolved again (no chains).
	requested := model
	target, aliased := r.aliasTarget(model)
	if aliased {
		model = target
		trace.add(Event{Type: EventAlias, From: requested, To: model})
	}

	// Step 4: rule matching. Exact matches beat wildcards; within a tier,
	// higher priority wins; registration order breaks remaining ties.
	var rule Rule
	rules, err := r.matchingRules(model)
	if err != nil {
		// No rule matched. ADR-011: a models-table row for the model
		// routes it to that row's provider as a one-entry chain — traced
		// (implicit_route, never silent) and subject to the unchanged
		// pipeline below (credential gate, capability filter, health
		// gate). Rules always win; this fires only when the rule tiers
		// were empty. A nil lookup, a missing row, or a lookup failure
		// keeps the no-route rejection.
		implicit := Rule{}
		if r.modelLookup != nil {
			if pid, ok := r.modelLookup(ctx, model); ok && pid != "" {
				implicit = Rule{Chain: []string{pid}}
				trace.ImplicitRoute(model, pid)
			}
		}
		if len(implicit.Chain) == 0 {
			trace.add(Event{Type: EventRejected, Reason: "no matching routing rule", Model: model})
			return nil, trace, noRoute(model)
		}
		rule = implicit
	} else {
		rule = rules[0]
	}

	// Step 5 (ADR-009): chain expansion. Each entry resolves as an exact
	// provider ID first (a provider whose id equals a type string stays
	// an exact account); otherwise a known provider type expands to all its
	// credentialed accounts in stable registry order. Every expansion and
	// every dead entry is traced — never silent.
	entries, expansionErr := r.expandChain(rule.Chain, trace, model)
	if expansionErr != nil {
		trace.add(Event{Type: EventRejected, Reason: "chain empty after expansion", Model: model})
		return nil, trace, noRoute(model)
	}

	// Step 6 (ADR-009): strategy. Round robin rotates the expanded
	// candidates by the per-rule counter BEFORE the capability/health
	// filter — rotation never overrides the gates, it only reorders.
	// The global strategy is written by SetStrategy under r.mu; read it
	// under the same lock (a torn string would select a garbage strategy).
	r.mu.RLock()
	globalStrategy := r.cfg.GlobalStrategy
	r.mu.RUnlock()
	strategy := rule.Strategy.Resolve(globalStrategy)
	if strategy == StrategyRoundRobin && len(entries) > 1 {
		entries = r.rotate(rule, entries, trace)
	}

	// Step 7: capability + health filter, recording every skip (never
	// silent). The filter loop is unchanged — it walks whatever order the
	// strategy produced. Vision is not gated here: a vision request goes out, and
	// a real upstream rejection (capability_gap) fails over to the executor's
	// capability fallback models.
	out := make([]ChainEntry, 0, len(entries))
	// healthSkipped tracks whether every filter rejection was a health
	// cooldown — a chain that is merely cooled down is temporarily
	// unavailable (retryable, ErrChainOverloaded), unlike a configurational
	// gap (ErrNoRoute → the surfaces answer the non-retryable 404).
	healthSkipped := false
	nonHealthSkipped := false
	// The earliest cooldown deadline is the actionable retry time: once one
	// provider recovers the chain can serve again. Its reason names the window
	// the surfaces report (breaker vs an upstream quota/rate-limit window).
	cooldownReason := ""
	var cooldownUntil time.Time
	for _, entry := range entries {
		p, ok := r.lookup(entry)
		if !ok {
			trace.add(Event{Type: EventSkipped, ProviderID: entry, Reason: "provider not registered"})
			nonHealthSkipped = true
			continue
		}
		if missing := missingCapabilities(p.Capabilities(), required); missing != "" {
			trace.add(Event{Type: EventSkipped, ProviderID: entry, Reason: "capability gap: " + missing})
			nonHealthSkipped = true
			continue
		}
		if r.health != nil && r.health.Cooldown(entry) {
			trace.add(Event{Type: EventSkipped, ProviderID: entry, Reason: "health cooldown"})
			healthSkipped = true
			st := r.health.State(entry)
			until := st.BreakerUntil
			if st.Reason == "quota_exhausted" {
				until = st.QuotaUntil
			}
			if !until.IsZero() && (cooldownUntil.IsZero() || until.Before(cooldownUntil)) {
				cooldownUntil = until
				cooldownReason = st.Reason
			}
			continue
		}
		out = append(out, ChainEntry{ProviderID: entry, Model: model})
	}

	// The vision gate runs LAST and only as a
	// preference among the survivors, because the two things that make it safe
	// are both about leaving the pipeline alone otherwise:
	//
	//   - It does nothing without a lookup, so an unlearned model row is
	//     UNKNOWN rather than blind and every candidate survives — the
	//     no-pre-stream-gate decision above still holds for it.
	//   - It never empties the chain. Every candidate being known-blind is
	//     exactly the case the image-caption rescue exists for: the request has
	//     to go out, be rejected with capability_gap, and be rescued. Emptying
	//     the chain there would turn a rescue into a hard no-route.
	//
	// What it buys: a model that has already been rejected for images once is
	// not asked again, so the conversation stops paying a rejection plus an
	// image caption on every single turn.
	if required.Vision && r.visionLookup != nil && len(out) > 1 {
		var kept, blind []ChainEntry
		for _, entry := range out {
			if canSee, known := r.visionLookup(ctx, entry.ProviderID, entry.Model); known && !canSee {
				blind = append(blind, entry)
				continue
			}
			kept = append(kept, entry)
		}
		if len(kept) > 0 {
			for _, entry := range blind {
				trace.add(Event{Type: EventSkipped, ProviderID: entry.ProviderID,
					Reason: "capability gap: vision (learned for " + entry.Model + ")"})
			}
			out = kept
		}
	}

	if len(out) == 0 {
		if healthSkipped && !nonHealthSkipped {
			// Every candidate was reachable-in-principle but cooled down:
			// the model exists and is routed, the providers are merely
			// pausing (circuit breaker or an upstream quota/rate-limit
			// window). Surfaces answer 529/503 so clients retry instead of
			// switching models; the typed error carries the reason and
			// deadline for the message and Retry-After.
			reason := cooldownReason
			if reason == "" {
				reason = "breaker"
			}
			trace.add(Event{Type: EventRejected,
				Reason: "all providers in health cooldown (" + reason + ")", Model: model})
			return nil, trace, &ChainOverloadedError{
				Reason: reason,
				Until:  cooldownUntil,
				Model:  model,
			}
		}
		trace.add(Event{Type: EventRejected, Reason: "chain empty after capability/health filtering", Model: model})
		return nil, trace, noRoute(model)
	}
	return out, trace, nil
}

// expandChain resolves each chain entry to concrete provider IDs (ADR-009).
// An exact registry hit wins (the entry is that provider); a miss against a
// known type expands to the type's credentialed accounts in registry order;
// anything else is a traced skip. The terminal error fires only when every
// entry resolved to nothing.
func (r *Router) expandChain(chain []string, trace *Trace, model string) ([]string, error) {
	candidates := make([]string, 0, len(chain))
	for _, entry := range chain {
		if p, ok := r.lookup(entry); ok {
			// Exact ID beat: never expand a registered provider, even if
			// its ID collides with a type string.
			if cp, credentialed := p.(provider.CredentialedProvider); credentialed && !cp.HasCredential() {
				trace.add(Event{Type: EventSkipped, ProviderID: entry, Reason: "account has no credential"})
				continue
			}
			candidates = append(candidates, entry)
			continue
		}
		accounts, excluded := r.accountsOfType(entry)
		if len(accounts) == 0 && len(excluded) == 0 {
			trace.add(Event{Type: EventSkipped, ProviderID: entry, Reason: "no accounts for type " + entry})
			continue
		}
		for _, skipped := range excluded {
			trace.add(Event{Type: EventSkipped, ProviderID: skipped, Reason: "account has no credential (excluded from type expansion)"})
		}
		if len(accounts) == 0 {
			trace.add(Event{Type: EventSkipped, ProviderID: entry, Reason: "no credentialed accounts for type " + entry})
			continue
		}
		trace.add(Event{Type: EventExpand, From: entry, To: strings.Join(accounts, ","), Model: model})
		candidates = append(candidates, accounts...)
	}
	if len(candidates) == 0 {
		return nil, ErrNoRoute
	}
	return candidates, nil
}

// accountsOfType returns the registered accounts of one provider type in
// stable registry order (insertion = store id ASC), split into credentialed
// accounts and credentialless ones. Providers that do not expose a type
// never match; credentialless accounts (abandoned OAuth drafts, ADR-009
// decision 4) are excluded from expansion — routing live traffic to a
// guaranteed auth failure serves nobody — and returned separately so the
// caller can trace the exclusion (never silent).
func (r *Router) accountsOfType(typ string) (accounts, excluded []string) {
	if r.reg == nil {
		return nil, nil
	}
	for _, p := range r.reg.List() {
		tp, ok := p.(provider.TypedProvider)
		if !ok || tp.Type() != typ {
			continue
		}
		if cp, credentialed := p.(provider.CredentialedProvider); credentialed && !cp.HasCredential() {
			excluded = append(excluded, p.ID())
			continue
		}
		accounts = append(accounts, p.ID())
	}
	return accounts, excluded
}

// rotate applies the round-robin strategy to the expanded candidates: the
// per-rule counter picks the rotation offset, the list rotates left by it,
// and the rotation is traced (never silent) — including the offset-0 turn,
// because "this request's rotation landed on the first account" is exactly
// the observable the operator needs. Counter and read run under one Lock —
// the increment and the rotation must not interleave with a concurrent
// SetRules swap.
func (r *Router) rotate(rule Rule, entries []string, trace *Trace) []string {
	// An atomic per-rule counter, not the rule mutex: rotation happens on every
	// round-robin request, and taking the router's write lock there serialized
	// every concurrent resolve behind one counter increment.
	counter, _ := r.rrCounters.LoadOrStore(rule.ID, new(atomic.Uint64))
	offset := counter.(*atomic.Uint64).Add(1) - 1

	// Work in uint64 space: mod bounds the offset by the chain length, so
	// the slice math below is always in range. The single uint64→int
	// conversion is safe for any counter value because offset < n ≤ MaxInt;
	// gosec cannot see the bound, hence the reasoned suppression (repo
	// rule: never a bare nolint).
	n := uint64(len(entries))
	off := int(offset % n) //nolint:gosec // offset < n ≤ MaxInt by the mod bound
	rotated := make([]string, len(entries))
	copy(rotated, entries[off:])
	copy(rotated[len(entries)-off:], entries[:off])
	trace.add(Event{Type: EventRotation, From: entries[0], To: rotated[0],
		Reason: "round_robin: rotate " + rule.ID})
	return rotated
}

// matchingRules returns the rules matching model, ordered best-first:
// exact matches before wildcards, then priority descending, then
// registration order.
func (r *Router) matchingRules(model string) ([]Rule, error) {
	// Snapshot the live rule set under RLock, then match outside the lock
	// — the slice swap is atomic, so this snapshot is one coherent set.
	r.mu.RLock()
	all := r.rules
	r.mu.RUnlock()

	var exact, wildcard []Rule
	for _, rule := range all {
		if !rule.Enabled {
			continue
		}
		if rule.MatchModel == model {
			exact = append(exact, rule)
		} else if matchWildcard(rule.MatchModel, model) {
			wildcard = append(wildcard, rule)
		}
	}
	pool := exact
	if len(pool) == 0 {
		pool = wildcard
	}
	if len(pool) == 0 {
		return nil, ErrNoRoute
	}
	sort.SliceStable(pool, func(i, j int) bool { return pool[i].Priority > pool[j].Priority })
	return pool, nil
}

// lookup resolves a provider ID via the registry (nil registry: IDs pass
// through unfiltered — chain preview without a registry).
func (r *Router) lookup(pid string) (provider.Provider, bool) {
	if r.reg == nil {
		return nil, false
	}
	return r.reg.Get(pid)
}

// matchWildcard reports whether pattern matches model. `*` matches any run
// of characters — empty included — and the literal segments around it must
// appear in order: `*` alone matches everything, `prefix*` and `*suffix`
// keep their classic meaning, and interior patterns (`claude-*-4-6`) work
// too. A pattern WITHOUT a `*` matches on exact equality only — a plain
// name can never match as a substring.
func matchWildcard(pattern, model string) bool {
	if !strings.Contains(pattern, "*") {
		return pattern == model
	}
	segs := strings.Split(pattern, "*")
	if head := segs[0]; head != "" {
		if !strings.HasPrefix(model, head) {
			return false
		}
		model = model[len(head):]
	}
	tail := segs[len(segs)-1]
	for _, seg := range segs[1 : len(segs)-1] {
		if seg == "" {
			continue
		}
		i := strings.Index(model, seg)
		if i < 0 {
			return false
		}
		model = model[i+len(seg):]
	}
	return tail == "" || strings.HasSuffix(model, tail)
}

// matchAny reports whether model matches any pattern.
func matchAny(model string, patterns []string) bool {
	for _, p := range patterns {
		if p == model || matchWildcard(p, model) {
			return true
		}
	}
	return false
}

// wildcardAlias resolves a requested name through the alias map's wildcard
// entries: the pattern matching with the most literal (non-`*`) characters
// wins, an exact tie goes to the lexicographically smaller key — one
// deterministic answer, independent of map iteration order. Keys without a
// `*` are ignored here: resolveWithTrace tries the exact entry first, so a
// plain name is an exact alias only. A missing match keeps the caller on its
// documented no-route path.
func wildcardAlias(model string, aliases map[string]string) (string, bool) {
	bestKey, bestTarget, bestLiteral := "", "", -1
	for key, target := range aliases {
		if !strings.Contains(key, "*") || !matchWildcard(key, model) {
			continue
		}
		literal := len(key) - strings.Count(key, "*")
		if literal > bestLiteral || (literal == bestLiteral && key < bestKey) {
			bestKey, bestTarget, bestLiteral = key, target, literal
		}
	}
	if bestLiteral < 0 {
		return "", false
	}
	return bestTarget, true
}

// RequiredCapabilities derives the capability set the request needs from its
// content: vision from image parts, tools from tool definitions, streaming,
// thinking, and web_search/web_fetch from server-tool defs (the capability
// filter). Chain resolution and the executor's linked fallback targets share
// it, so both apply the same gate.
func RequiredCapabilities(req ir.Request) provider.Capabilities {
	var caps provider.Capabilities
	if req.Stream {
		caps.Streaming = true
	}
	if len(req.Tools) > 0 {
		caps.Tools = true
	}
	if req.Thinking != nil && (req.Thinking.Enabled || req.Thinking.Adaptive) {
		caps.Thinking = true
	}
	for _, tool := range req.Tools {
		switch tool.ServerToolName() {
		case "web_search":
			caps.WebSearch = true
		case "web_fetch":
			caps.WebFetch = true
		}
	}
	for _, msg := range req.Messages {
		for _, part := range msg.Parts {
			if _, ok := part.(ir.ImagePart); ok {
				caps.Vision = true
			}
		}
	}
	// Nested images: ImageRefs() descends into tool-result content (the
	// same walk the substitution does), so a vision gap is required for an
	// image that rides a tool result too.
	if len(req.ImageRefs()) > 0 {
		caps.Vision = true
	}
	return caps
}

// missingCapabilities names the first required capability the provider
// lacks ("" when all are present). Vision is deliberately NOT here: static
// provider caps cannot know which MODEL accepts images — a vision request goes
// out, and a real upstream rejection (capability_gap class) fails over to the
// configured fallback models in the executor. The remaining capabilities are
// deterministic surface/emulation facts the gate can decide up front.
func missingCapabilities(have, want provider.Capabilities) string {
	type pair struct {
		want bool
		have bool
		name string
	}
	for _, p := range []pair{
		{want.Streaming, have.Streaming, "streaming"},
		{want.Tools, have.Tools, "tools"},
		{want.WebSearch, have.WebSearch, "web_search"},
		{want.WebFetch, have.WebFetch, "web_fetch"},
		{want.CodeExecution, have.CodeExecution, "code_execution"},
		{want.Thinking, have.Thinking, "thinking"},
	} {
		if p.want && !p.have {
			return p.name
		}
	}
	return ""
}

// ErrNoRoute is the terminal no-route error: no rule matched (or the chain
// filtered to empty). Never a silent default model. The pipeline returns it
// as *NoRouteError (errors.Is keeps matching this sentinel) so the surfaces
// can name the model on the wire.
var ErrNoRoute = errors.New("routing: no route for model")

// NoRouteError is the terminal no-route outcome, naming the model the
// pipeline could not route. The name is load-bearing on the wire: the
// client-facing message is built from it ("model: <id>"), the reference's
// spelling for an unknown model — and the only message shape Claude Code
// classifies as model-not-found (404 + not_found_error + "model:"), which
// is the precondition for its own model fallback to fire. A prose message
// would read as an opaque 404 and leave client-side recovery dead.
type NoRouteError struct {
	// Model is the name the pipeline failed to route: the rewritten
	// (post-alias) target when an alias resolved, else the requested name.
	Model string
}

func (e *NoRouteError) Error() string { return "routing: no route for model " + e.Model }

// Is keeps the sentinel identity: every errors.Is(err, ErrNoRoute) check
// (surfaces, executor wiring, tests) stays true.
func (e *NoRouteError) Is(target error) bool { return target == ErrNoRoute }

// noRoute builds the terminal rejection naming model.
func noRoute(model string) error { return &NoRouteError{Model: model} }

// ErrChainOverloaded is the terminal temporarily-unavailable error: the
// model routed, but every chain provider is in health cooldown (circuit
// breaker open). Unlike ErrNoRoute this is retryable — surfaces answer
// 529 (Anthropic) / 503 (OpenAI) so clients back off and retry instead
// of treating the model as nonexistent.
var ErrChainOverloaded = errors.New("routing: all chain providers in health cooldown")

// ChainOverloadedError carries the cooldown facts behind ErrChainOverloaded.
// The surface needs them to name the actual reason (circuit breaker vs an
// upstream quota/rate-limit window) and to set Retry-After. Is keeps every
// errors.Is(err, ErrChainOverloaded) check true.
type ChainOverloadedError struct {
	Reason string    // "breaker" | "quota_exhausted"
	Until  time.Time // zero when the tracker named no deadline
	Model  string
}

func (e *ChainOverloadedError) Error() string { return ErrChainOverloaded.Error() }

// Is keeps the sentinel identity for callers that branch on
// errors.Is(err, ErrChainOverloaded).
func (e *ChainOverloadedError) Is(target error) bool { return target == ErrChainOverloaded }
