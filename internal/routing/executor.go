package routing

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/tubeof/proxyllm/internal/cache"
	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// Executor is the request-level failover loop. It walks the resolved chain
// and, per failed attempt, applies the two-tier error classification:
//
//	retry_same    → re-attempt the SAME provider, up to the retry budget,
//	                honoring Retry-After, capped by the backoff ceiling
//	failover      → move to the next chain entry
//	terminal      → end the request: content_filter (compliance), client
//	                errors (invalid at any provider), mid-stream failures
//	                (the client already holds partial output)
//
// Streaming requests follow the same pre-first-event rule: a dispatch
// failure (nothing delivered) retries the same provider within the budget
// and then fails over; once an event has been delivered the stream is
// terminal. Every transition is recorded in the Trace and every
// attempt outcome is reported to the HealthTracker.
type Executor struct {
	cfg ExecutorConfig

	// defaultRetrySleeper is true when the caller did not inject a sleeper.
	// The production path then waits on a context-aware timer; injected test
	// sleepers keep their deterministic no-op behaviour.
	defaultRetrySleeper bool

	// captions holds descriptions of images the proxy has already seen, keyed
	// by image content. It is what keeps the image-to-text rescue from
	// describing the same image again on every turn of a conversation, and it
	// keeps the substituted text stable across turns — see captioncache.go.
	captions *captionCache

	// emuMu guards cfg.Emulator for the live-swap (SetEmulator): the
	// provider reload rebuilds the emulator pool without restart while
	// in-flight emulation rounds read the field. Callers already hold no
	// executor mutex — the swap is a single pointer write under a lock.
	emuMu sync.RWMutex
}

// ExecutorConfig configures the failover loop.
type ExecutorConfig struct {
	// Registry resolves chain entries to providers.
	Registry provider.Registry

	// Health receives per-attempt outcomes (circuit-breaker input).
	Health *HealthTracker

	// MaxRetriesPerProvider bounds same-provider retries (1–2).
	// Zero means the default (2).
	MaxRetriesPerProvider int

	// MaxProviders bounds how many chain entries are attempted (2–3).
	// Zero means the default (3).
	MaxProviders int

	// BackoffCeiling caps the same-provider retry delay (2–4 s).
	// Zero means the default (3 s). Retry-After is honored but capped
	// here.
	BackoffCeiling time.Duration

	// RetryBackoff is the base delay between same-provider retries;
	// each retry doubles it up to the ceiling. Zero means the default
	// (250 ms).
	RetryBackoff time.Duration

	// RetrySleeper suspends the retry backoff (defaults to time.Sleep).
	// Injectable so tests exercise the retry discipline without real
	// waiting (deterministic tests).
	RetrySleeper func(time.Duration)

	// Emulator executes emulated web tools (the web-tool accounts) for
	// the tool-call round-trip loop in Execute. Nil disables actual
	// emulation but keeps the loop: model tool calls against emulated
	// tools are answered with a protocol-conform "unavailable" error
	// result (the ADR-015 degrade contract: no Firecrawl key →
	// documented unavailable errors), then re-dispatched.
	Emulator Emulator

	// EmulationCallBudget bounds ONE emulated tool invocation across the whole
	// account walk. The pool is a single Emulator that walks its list
	// internally, so this is a per-invocation budget no matter how many
	// accounts are configured — without it, N accounts meant N × the client
	// timeout inline on the request path. Zero means the default (30 s).
	EmulationCallBudget time.Duration

	// EmulationTotalBudget bounds the entire emulation loop for one request:
	// every round trip and every web-tool call together. A safety net for a
	// model that keeps issuing tool calls (the round cap bounds the count, this
	// bounds the time); operators bound invocations per tool with max_uses.
	// Zero means the default (5 min).
	EmulationTotalBudget time.Duration

	// KeepaliveInterval is the cadence of the liveness events the emulated
	// streaming path sends while the proxy works with no upstream connection
	// open: an emulated tool call, and an announced wait between rounds. Zero
	// means the default (10 s). Only that path has these silent stretches;
	// ordinary streams relay the provider's own events.
	KeepaliveInterval time.Duration

	// CapabilityFallbacks are the model-level fallback chain entries
	// (ADR-014): the vision models used
	// to DESCRIBE an image when the rule chain exhausted with capability_gap
	// failures only. Each entry is a fully resolved (provider, wire-model)
	// pair — the httpapi layer resolves the stored model IDs before Execute.
	// Nil/empty disables image captioning (the request terminates with the
	// last gap error). Swappable at runtime via SetCapabilityFallbacks.
	//
	// Since ADR-014 these models never receive the conversation, only the
	// image and the caption instruction, so their own context window is
	// irrelevant to whether they can serve.
	CapabilityFallbacks []ChainEntry

	// Caption tunes the image-captioning step (ADR-014). The zero value is
	// valid and yields the documented defaults.
	Caption CaptionConfig

	// OnCapabilityGap is invoked once per chain entry whose attempt failed
	// with the capability_gap class: the wiring layer
	// persists the gap into the model row's capabilities (vision=false
	// learning). It receives the full chain entry — provider ID plus the
	// upstream wire model, the pair the storage layer needs to find the
	// model row — and the number of images the REQUEST carried: the
	// learning layer needs it to tell a vision rejection from any other
	// content the upstream could have been complaining about. Optional;
	// nil disables learning. The callback must not block — it is called
	// inline on the failover path.
	OnCapabilityGap func(entry ChainEntry, imageCount int)

	// ModelVisionLookup reports whether a model row knows that it cannot see
	// images. The executor uses it for one thing: when every candidate of a
	// chain is known blind and the request's images are already described, the
	// rejection is certain, so the images are replaced before dispatch and the
	// round trip that would end in it is not paid. Nil keeps the reactive path
	// only, which is what a caller without a model table gets.
	ModelVisionLookup func(ctx context.Context, providerID, model string) (canSeeImages, known bool)

	// QuotaWindow returns the reset time of one usage window from the
	// account's usage snapshot; the window key is the snapshot's own
	// ("session", "weekly"). A quota rejection with a provider-named window
	// cools the account until it, instead of the hourly re-probe. Nil keeps
	// the Retry-After/hourly behavior.
	QuotaWindow func(providerID, window string) (time.Time, bool)

	// ModelFallbackSource resolves the model a request names to the model ID
	// the router routed it as (the context marker stripped, an additional
	// provider name rewritten, an alias resolved). The per-model lists are
	// stored on that row, so an aliased request finds its list. Nil reads the
	// request's own model. The client keeps the name it typed.
	ModelFallbackSource func(model string) string

	// ModelFallbackTargets returns the model IDs linked as fallbacks to the
	// source model, in the operator's stored order. The executor consults it
	// only after the chain is exhausted — the links are not extra chain
	// entries. The wiring binds the router's live per-model lists, so a saved
	// edit applies without restart. Nil disables model fallbacks.
	ModelFallbackTargets func(source string) []string

	// ModelFallbackEntry resolves one linked target model ID to the chain
	// entry that dispatches it: the target row's provider and the wire name
	// the upstream expects. A target whose row no longer resolves is skipped
	// and traced. Nil disables model fallbacks.
	ModelFallbackEntry func(ctx context.Context, modelID string) (ChainEntry, bool)

	// now stamps attempt latencies; injectable for tests.
	now func() time.Time

	// Cache holds web-tool results across turns, keyed by the client key
	// and the tool call's ID. Nil serves without cached content: a later
	// turn's history carries only the address, title and date the client
	// sends back.
	Cache *cache.Cache
}

// Failover defaults: the documented bounds are 1–2 retries per provider,
// 2–3 providers total, 2–4 s backoff ceiling. We encode the upper bounds so
// operators tighten via config, rather than shipping behavior that is
// silently narrower than the documented bounds.
const (
	defaultMaxRetriesPerProvider = 2
	defaultMaxProviders          = 3
	defaultBackoffCeiling        = 3 * time.Second
	defaultRetryBackoff          = 250 * time.Millisecond

	// defaultEmulationCallBudget bounds one emulated tool invocation across the
	// account walk (see ExecutorConfig.EmulationCallBudget).
	defaultEmulationCallBudget = 30 * time.Second

	// defaultEmulationTotalBudget bounds the whole emulation loop for a request
	// (see ExecutorConfig.EmulationTotalBudget).
	defaultEmulationTotalBudget = 5 * time.Minute

	// defaultKeepaliveInterval is the liveness cadence on the emulated
	// streaming path (see ExecutorConfig.KeepaliveInterval): well inside the
	// idle timeouts that sit in front of a proxied stream.
	defaultKeepaliveInterval = 10 * time.Second

	// maxAnnouncedWait caps the one announced window the executor waits out
	// after the chain is exhausted: a longer window is a quota refill, not a
	// pause, and the request ends instead of parking for it.
	maxAnnouncedWait = 30 * time.Second
)

// ErrChainExhausted is the terminal error when every attempt in the chain
// failed within its budget. It wraps the last attempt's error.
var ErrChainExhausted = errors.New("routing: chain exhausted")

// exhaustedError carries the last attempt's error for callers that need
// the upstream cause.
//
// last can be nil: a walk where no attempt ever ran (every chain entry skipped
// as unregistered, or the chain arrived already cancelled) reaches the same exit
// as a walk whose attempts all failed. That case must not panic in Error(): an
// error value that crashes when formatted crashes in the log path, which is
// exactly where the least is recoverable.
type exhaustedError struct {
	last error

	// classes records how each attempt in the chain failed, in order. The
	// client-visible status is derived from them rather than from the last
	// attempt alone: when every target failed the same way, that way is the
	// answer, but a chain that failed for several different reasons has no
	// single target to blame — the gateway is what could not deliver.
	classes []Class

	// timedOut records whether any attempt ran out of time.
	timedOut bool
}

func (e *exhaustedError) Error() string {
	if e.last == nil {
		return ErrChainExhausted.Error() + ": no attempt was made"
	}
	return ErrChainExhausted.Error() + ": " + e.last.Error()
}

func (e *exhaustedError) Unwrap() error { return e.last }

// ChainFailure reports how an exhausted chain failed, so the surface can choose
// the status the client sees.
//
// ok is false for any error that is not an exhausted chain. mixed is true when
// the attempts did not all fail the same way — the case where reporting the last
// target's status would point the client at a target that is not the problem.
// timedOut is true when any attempt ran out of time.
func ChainFailure(err error) (mixed, timedOut, ok bool) {
	var ex *exhaustedError
	if !errors.As(err, &ex) {
		return false, false, false
	}
	first := Class("")
	for _, c := range ex.classes {
		if first == "" {
			first = c
			continue
		}
		if c != first {
			mixed = true
			break
		}
	}
	return mixed, ex.timedOut, true
}

// ChainTransportFailure reports whether an exhausted chain failed entirely
// before any HTTP response existed: every attempt classified transport (the
// request went out and the connection or deadline failed) or network (dial,
// DNS, TLS — the request never reached the provider). ok is false for a mixed
// chain, for any typed upstream answer (429/5xx keep their own status), and
// for a walk that made no attempt. timedOut is true when any attempt ran out
// of time, so the surface can answer the documented 504 instead of 502.
func ChainTransportFailure(err error) (timedOut, ok bool) {
	var ex *exhaustedError
	if !errors.As(err, &ex) || len(ex.classes) == 0 {
		return false, false
	}
	for _, c := range ex.classes {
		if c != ClassTransport && c != ClassNetwork {
			return false, false
		}
	}
	return ex.timedOut, true
}

// record keeps the classification of one failed attempt; the walk calls it for
// every attempt it makes.
func (e *exhaustedError) record(c Classification, err error) {
	e.classes = append(e.classes, c.Class)
	if errors.Is(err, context.DeadlineExceeded) {
		e.timedOut = true
		return
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		e.timedOut = true
	}
}

// NewExecutor returns an Executor for cfg, filling the failover defaults.
func NewExecutor(cfg ExecutorConfig) *Executor {
	if cfg.MaxRetriesPerProvider == 0 {
		cfg.MaxRetriesPerProvider = defaultMaxRetriesPerProvider
	}
	if cfg.MaxProviders == 0 {
		cfg.MaxProviders = defaultMaxProviders
	}
	if cfg.BackoffCeiling == 0 {
		cfg.BackoffCeiling = defaultBackoffCeiling
	}
	if cfg.RetryBackoff == 0 {
		cfg.RetryBackoff = defaultRetryBackoff
	}
	if cfg.EmulationCallBudget <= 0 {
		cfg.EmulationCallBudget = defaultEmulationCallBudget
	}
	if cfg.EmulationTotalBudget <= 0 {
		cfg.EmulationTotalBudget = defaultEmulationTotalBudget
	}
	if cfg.KeepaliveInterval <= 0 {
		cfg.KeepaliveInterval = defaultKeepaliveInterval
	}
	defaultSleeper := cfg.RetrySleeper == nil
	if cfg.RetrySleeper == nil {
		cfg.RetrySleeper = time.Sleep
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	return &Executor{cfg: cfg, defaultRetrySleeper: defaultSleeper, captions: newCaptionCache(captionCacheEntries)}
}

// Execute performs a non-streaming request against the chain with the
// full retry/failover discipline, plus the emulated-tool
// round-trip loop: when the request carries emulated web tools (the
// applyEmulation emulate-firecrawl policy) and the model answers with
// tool calls against them, the executor answers the calls via the
// configured Emulator and re-dispatches until the model answers without
// them, budgets refuse with protocol-conform error results, or the round
// cap surfaces the last response. The returned Trace records every
// transition.
func (e *Executor) Execute(ctx context.Context, chain []ChainEntry, req ir.Request) (ir.Response, *Trace, error) {
	trace := &Trace{}
	req = e.restoreToolResults(ctx, req)
	var captionUsage ir.Usage
	var state *visionToolState
	req, captionUsage, state = e.substituteForKnownBlind(ctx, chain, req, trace)
	resp, err := e.executeWithEmulation(ctx, chain, req, state, trace, nil)
	if err != nil {
		return resp, trace, err
	}
	// The substitution's caption spend is real money the request paid
	// (ADR-018): fold it in here — the cache-only path spent nothing, the
	// network path must not bill invisibly.
	resp.Usage = addUsage(resp.Usage, captionUsage)
	// The response is the client's: thinking blocks it never asked for are
	// dropped here — the reference returns thinking blocks only for
	// requests that enabled thinking.
	resp = applyResponseThinking(req, resp, trace)
	return resp, trace, nil
}

// restoreToolResults re-attaches cached web-tool content to the history
// before dispatch. The client wire carries no search excerpt, and a fetched
// page only as address, title and date — so a later turn would hand the model
// that much and no more. Every call the proxy answered is cached in full
// under the client key and the call's ID, so a hit puts the content back.
// Without a cache (REDIS_URL unset, or Redis down) the history rides exactly
// as the client sent it.
//
// A hit replaces the cached fields wholesale: the cached result is the one
// the proxy answered, and the client's copy is the same block minus the
// content. The caller's request is never written to.
func (e *Executor) restoreToolResults(ctx context.Context, req ir.Request) ir.Request {
	if e.cfg.Cache == nil {
		return req
	}
	clientKeyID := clientKeyIDFromContext(ctx)
	if clientKeyID == "" {
		// No client identity, no shared scope: an anonymous request never
		// reads cached content.
		return req
	}
	msgs := req.Messages
	copied := false
	for i := range msgs {
		for j, part := range msgs[i].Parts {
			res, ok := part.(ir.ServerToolResultPart)
			if !ok || res.ToolUseID == "" || res.IsError {
				continue
			}
			payload, found, err := e.cfg.Cache.Get(ctx, clientKeyID, res.ToolUseID)
			if err != nil || !found {
				continue
			}
			var cached ir.ServerToolResultPart
			if json.Unmarshal(payload, &cached) != nil || cached.ToolName != res.ToolName {
				continue
			}
			if !copied {
				messages := make([]ir.Message, len(msgs))
				copy(messages, msgs)
				msgs = messages
				copied = true
			}
			res.Search = cached.Search
			if cached.Fetch != nil {
				res.Fetch = cached.Fetch
			}
			parts := append([]ir.Part(nil), msgs[i].Parts...)
			parts[j] = res
			msgs[i].Parts = parts
		}
	}
	if !copied {
		return req
	}
	req.Messages = msgs
	return req
}

// executeOnce walks the chain once with the full retry/failover
// discipline — one upstream answer (or the terminal error). When the walk
// ends with ONLY capability_gap failures, the configured capability fallback
// models get one walk of their own, appended after the regular chain — the
// request itself is valid, another model can serve it.
func (e *Executor) executeOnce(ctx context.Context, chain []ChainEntry, req ir.Request, trace *Trace) (ir.Response, error) {
	return e.walkChain(ctx, chain, req, trace, true)
}

// walkChain is executeOnce's core with the fallback gate: allowFallback
// is false on the fallback models' own walk (no recursive fallback).
func (e *Executor) walkChain(ctx context.Context, chain []ChainEntry, req ir.Request, trace *Trace, allowFallback bool) (ir.Response, error) {
	st := &walkProgress{ex: &exhaustedError{}, gapOnly: true, announcedOnly: true}

	for ci, entry := range chain {
		if ci >= e.cfg.MaxProviders {
			break
		}
		attempted := st.attempted
		resp, err, stop := e.attemptEntry(ctx, entry, req, trace, st)
		if stop {
			if err != nil {
				return ir.Response{}, err
			}
			return resp, nil
		}
		if st.attempted == attempted {
			// The entry was skipped before dispatch (no provider): there is
			// no failover transition to record.
			continue
		}
		if ci+1 < len(chain) && ci+1 < e.cfg.MaxProviders {
			trace.Failover(entry.ProviderID, chain[ci+1].ProviderID, "chain failover after "+string(st.lastClass))
		}
	}

	// The image rescue's gate reads the CHAIN's own history: a linked
	// target's failure says nothing about the routed model's ability to
	// take images.
	chainGapOnly, chainAttempted := st.gapOnly, st.attempted

	// Linked model fallbacks: the chain is exhausted, so the source model's
	// stored targets get their own walk, in the operator's order (below).
	if resp, err, answered := e.walkModelFallbacks(ctx, req, trace, st, allowFallback); answered {
		return resp, err
	}

	// Announced-wait pass: every account was set aside by a rate-limit reset
	// beyond the retry budget, so the chain and its linked models ran out with
	// nothing else to blame. The upstreams did name when they will serve again:
	// wait out the shortest window and ask that account once. The bypass is
	// this request's only remaining answer; a window past the cap is not paid
	// at all. The account stays set aside for the window it announced — the
	// bypass does not reopen it for future requests.
	if st.announcedOnly && len(st.announcedWaits) > 0 {
		if w := shortestAnnouncedWait(st.announcedWaits); w.wait <= maxAnnouncedWait {
			if err := e.sleepAnnouncedWait(ctx, w.wait); err != nil {
				return ir.Response{}, err
			}
			trace.Retry(w.entry.ProviderID, "announced wait honoured after the chain was exhausted")
			trace.Attempt(w.entry.ProviderID, w.entry.Model)
			started := e.cfg.now()
			resp, err := w.provider.Complete(ctx, withModel(req, w.entry.Model))
			latency := e.cfg.now().Sub(started).Milliseconds()
			if err == nil {
				// No success report: the bypass answered THIS request; it does
				// not prove the account serves again before the window ends.
				return resp, nil
			}
			st.last = err
			c := ClassifyErrorFor(w.provider, err, PreStream)
			st.ex.record(c, err)
			status, code, _ := AsUpstreamError(err)
			trace.Failed(w.entry.ProviderID, c, status, code, latency)
			e.reportFailureFor(w.entry.ProviderID, c, status)
			e.reportQuota(w.provider, w.entry.ProviderID, err, c)
		}
	}

	// Image-to-text rescue (ADR-014): only a gap-exhausted chain (every
	// attempt a capability_gap, at least one attempt made) is rescued — a 401
	// or a content_filter must not be "rescued" by another model. The vision
	// model describes each image, the descriptions take the images' place, and
	// the SAME chain runs again: the model that answers is the one the operator
	// routed to, and whether the rescue works never depends on a fallback
	// model's context window — the vision model only ever sees one image.
	//
	// One pass only: the re-dispatch runs with the fallback disabled, so a
	// model that rejects the transcript too ends the request rather than
	// starting a second caption round.
	if chainGapOnly && chainAttempted > 0 && allowFallback {
		if described, captionUsage, ok := e.captionImages(ctx, req, trace, false); ok {
			resp, err := e.walkChain(ctx, chain, described, trace, false)
			resp.Usage = addUsage(resp.Usage, captionUsage)
			return resp, err
		}
	}
	st.ex.last = st.last
	return ir.Response{}, st.ex
}

// walkProgress is the bookkeeping shared by the chain walk and the linked
// fallback walk that follows an exhausted chain: how each attempt failed and
// the state the announced-wait pass and the image rescue decide on.
type walkProgress struct {
	ex             *exhaustedError
	last           error
	lastClass      Class
	gapOnly        bool
	attempted      int
	announcedWaits []announcedWait
	announcedOnly  bool
}

// attemptEntry walks ONE resolved entry with the same-provider retry budget.
// It reports stop=true with a nil error when the entry answered, stop=true
// with an error when the failure is terminal at any provider, and stop=false
// when the entry is spent and the walk continues with the next entry.
func (e *Executor) attemptEntry(ctx context.Context, entry ChainEntry, req ir.Request, trace *Trace, st *walkProgress) (ir.Response, error, bool) {
	p, ok := e.cfg.Registry.Get(entry.ProviderID)
	if !ok {
		trace.Skip(entry.ProviderID, "provider not registered")
		return ir.Response{}, nil, false
	}

	// pendingBackoff is the delay before the next same-provider retry,
	// computed from the failed attempt's Retry-After when present.
	var pendingBackoff time.Duration

	attempts := 1 + e.cfg.MaxRetriesPerProvider
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if e.defaultRetrySleeper {
				// A client disconnect or SIGTERM must stop the backoff:
				// time.Sleep leaves the handler goroutine parked.
				timer := time.NewTimer(pendingBackoff)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return ir.Response{}, ctx.Err(), true
				}
			} else {
				e.cfg.RetrySleeper(pendingBackoff)
			}
		}
		trace.Attempt(entry.ProviderID, entry.Model)
		st.attempted++

		started := e.cfg.now()
		resp, err := p.Complete(ctx, withModel(req, entry.Model))
		latency := e.cfg.now().Sub(started).Milliseconds()
		if err == nil {
			e.reportSuccess(entry.ProviderID)
			return resp, nil, true
		}
		st.last = err
		c := ClassifyErrorFor(p, err, PreStream)
		st.ex.record(c, err)
		status, code, _ := AsUpstreamError(err)
		trace.Failed(entry.ProviderID, c, status, code, latency)
		e.reportFailureFor(entry.ProviderID, c, status)
		e.reportQuota(p, entry.ProviderID, err, c)
		if c.Class != ClassCapabilityGap {
			st.gapOnly = false
		}
		if c.Class == ClassCapabilityGap && e.cfg.OnCapabilityGap != nil {
			e.cfg.OnCapabilityGap(entry, len(req.ImageRefs()))
		}
		reset := announcedReset(err)
		if c.Class != ClassRateLimit || reset <= e.cfg.BackoffCeiling {
			st.announcedOnly = false
		}
		st.lastClass = c.Class

		switch c.Action {
		case ActionTerminal:
			return ir.Response{}, err, true
		case ActionRetrySame:
			// An account set aside for an announced wait is a RATE-LIMIT
			// fact only: a quota the upstream named a window for. A server
			// error's Retry-After or a connection error carries no such
			// commitment — those wait the backoff and retry the same
			// provider within the per-provider limit, below.
			//
			// A retry is only worth making inside the time we are willing
			// to wait. When the provider announces a window longer than
			// that — a daily quota that replenishes tonight, not in a
			// minute — retrying after our own ceiling would be a wasted
			// round trip against an account we already know is out. Cool it
			// for as long as it asked and move on.
			if e.cfg.Health != nil && c.Class == ClassRateLimit && reset > e.cfg.BackoffCeiling {
				e.cfg.Health.ReportQuotaExhausted(entry.ProviderID, e.cfg.now().Add(reset))
				trace.Retry(entry.ProviderID,
					"announced reset "+reset.String()+" exceeds the retry budget: cooling the account")
				st.announcedWaits = append(st.announcedWaits, announcedWait{entry: entry, provider: p, wait: reset})
				return ir.Response{}, nil, false
			}
			if attempt+1 < attempts {
				pendingBackoff = e.retryDelay(err, attempt+1)
				trace.Retry(entry.ProviderID, string(c.Class)+": retry same provider within budget")
				continue
			}
			// Budget spent: fail over.
		case ActionFailOver:
			// Budget is irrelevant: move on immediately.
		}
		return ir.Response{}, nil, false
	}
	return ir.Response{}, nil, false
}

// SetCapabilityFallbacks atomically replaces the live capability fallback
// entries: the admin API's fallback write pushes the freshly stored model
// list into the executor without restart — same last-known-good live-swap
// contract as SetEmulator).
func (e *Executor) SetCapabilityFallbacks(entries []ChainEntry) {
	e.emuMu.Lock()
	defer e.emuMu.Unlock()
	e.cfg.CapabilityFallbacks = entries
}

// currentCapabilityFallbacks reads the live fallback entries under the
// swap lock.
func (e *Executor) currentCapabilityFallbacks() []ChainEntry {
	e.emuMu.RLock()
	defer e.emuMu.RUnlock()
	return e.cfg.CapabilityFallbacks
}

// SetCaptionConfig atomically replaces the live image-caption settings
// (ADR-014). Same last-known-good live-swap contract as the other setters:
// a settings write reaches the running executor without a restart.
func (e *Executor) SetCaptionConfig(cfg CaptionConfig) {
	e.emuMu.Lock()
	defer e.emuMu.Unlock()
	e.cfg.Caption = cfg
}

// currentCaptionConfig reads the live caption settings under the swap lock.
func (e *Executor) currentCaptionConfig() CaptionConfig {
	e.emuMu.RLock()
	defer e.emuMu.RUnlock()
	return e.cfg.Caption
}

// SetEmulator atomically replaces the live web-tool emulator (ADR-010:
// the provider reload rebuilds the emulator pool from the stored
// firecrawl accounts without restart). Same last-known-good live-swap
// contract as the router's Set* hooks.
func (e *Executor) SetEmulator(emu Emulator) {
	e.emuMu.Lock()
	defer e.emuMu.Unlock()
	e.cfg.Emulator = emu
}

// currentEmulator reads the live emulator under the swap lock.
func (e *Executor) currentEmulator() Emulator {
	e.emuMu.RLock()
	defer e.emuMu.RUnlock()
	return e.cfg.Emulator
}

// ReportStreamOutcome records the final outcome of a stream that was
// dispatched successfully: a nil streamErr reports success (idempotent
// with the dispatch-time success report — no double counting), a
// non-nil streamErr corrects the premature dispatch success into a
// breaker failure, because a mid-stream upstream failure is a real
// signal about provider health even though the client-facing stream is
// never retried. A nil streamErr from an account still inside an
// announced quota window does not close that window: the stream is the
// announced-wait bypass, not evidence that the account is back. httpapi calls this after relaying the stream,
// with the provider resolved from the trace and the streamErr surfaced
// by the relay (streamErr is *ir.UpstreamError, not a plain error,
// because mid-stream failures surface as typed upstream errors).
func (e *Executor) ReportStreamOutcome(providerID string, streamErr *ir.UpstreamError) {
	if providerID == "" {
		return
	}
	if streamErr == nil {
		// An account still inside an announced quota window keeps that aside:
		// a clean stream from it is the announced-wait bypass (whose dispatch
		// success is deliberately not reported), and a concurrent request may
		// have set the account aside after this one dispatched.
		if e.cfg.Health != nil && !e.cfg.Health.State(providerID).QuotaUntil.IsZero() {
			return
		}
		e.reportSuccess(providerID)
		return
	}
	e.reportFailure(providerID)
}

// ExecuteStream performs a streaming request against the chain: dispatch
// failures (before the first event) retry the same provider within the
// retry budget, then fail over; anything after the first event is terminal
// and surfaces as an Error event on the returned channel.
//
// The capability fallback applies here as on the complete path: a chain whose
// every DISPATCH failed with a capability_gap (a 400 modality rejection happens
// before the first byte, so the swap is safe) gets one walk over the fallback
// models via p.Stream — no recursion, fallback dispatch gaps terminate.
//
// The returned cancel must be called when the caller is done with the
// channel to release upstream resources. Dispatch-time success is
// reported to the HealthTracker immediately; once the caller has fully
// relayed the stream it must call ReportStreamOutcome so a mid-stream
// failure still counts (ReportStreamOutcome).
func (e *Executor) ExecuteStream(ctx context.Context, chain []ChainEntry, req ir.Request) (<-chan ir.StreamEvent, func(), *Trace, error) {
	// Streaming with emulated web tools: the stream opens immediately and the
	// emulation round-trip loop runs as a stream. Each round is dispatched
	// through the provider's stream path, so its text and thinking reach the
	// client while the model produces them; a finished round's synthesized
	// blocks (server_tool_use + result) are sent before the next dispatch, and
	// a tool call is held back until its round is final because only then is
	// it known whether the proxy answers it or the client does.
	//
	// The vision substitution (ADR-018) runs FIRST: it may inject the
	// analyze_image tool, so the emulated-def check below decides on the
	// SUBSTITUTED request.
	trace := &Trace{}
	req = e.restoreToolResults(ctx, req)
	var captionUsage ir.Usage
	var state *visionToolState
	req, captionUsage, state = e.substituteForKnownBlind(ctx, chain, req, trace)
	if len(emulatedToolDefs(req.Tools)) > 0 {
		return e.executeEmulatedAsStream(ctx, chain, req, trace, state, captionUsage)
	}
	ch, cancel, err := e.walkChainStream(ctx, chain, req, trace, true)
	if ch == nil && err != nil {
		return nil, cancel, trace, err
	}
	// The relayed events are the client's answer: an unsolicited thinking
	// block rides them all the way into the client's message and breaks the
	// client's web_fetch helper, so the filter sits on the stream.
	out := applyResponseThinkingStream(ctx, req, ch, trace)
	if captionUsage != (ir.Usage{}) {
		// Pre-dispatch captions spent tokens on this request's behalf —
		// fold them into the terminal usage (addUsageToStream).
		out = addUsageToStream(ctx, out, captionUsage)
	}
	return out, cancel, trace, err
}

// executeEmulatedAsStream runs the complete-path emulation loop and delivers
// the wire stream as the loop progresses: Start right away, then each
// finished round as soon as the loop synthesizes it, then the final answer,
// MessageDelta and Done. Cancellation: the caller's ctx aborts between
// rounds (executeWithEmulation honors it on the dispatches; a ctx.Done while
// emitting stops the goroutine) and cancel() stops nothing extra —
// everything the loop ran has released itself on return.
func (e *Executor) executeEmulatedAsStream(ctx context.Context, chain []ChainEntry, req ir.Request, trace *Trace, state *visionToolState, extraUsage ir.Usage) (<-chan ir.StreamEvent, func(), *Trace, error) {
	// Each round is dispatched as an upstream stream (streamRound): its text
	// and thinking go out while the model produces them, and its tool calls
	// are answered before the loop re-dispatches.
	ch := make(chan ir.StreamEvent) // unbuffered: backpressure to the caller
	cancel := func() {}
	// The loop appends to req.Messages and may read req.Tools after re-dispatch
	// while the caller still owns its request: the goroutine works on its own
	// slice headers so it can never write into the caller's backing arrays.
	req.Messages = append([]ir.Message(nil), req.Messages...)
	req.Tools = append([]ir.Tool(nil), req.Tools...)
	go func() {
		defer close(ch)
		// Every send selects on ctx: relayStream stops reading when the
		// client disconnects, and a plain send would park this goroutine
		// forever while holding the whole loop.
		emit := func(ev ir.StreamEvent) bool {
			select {
			case ch <- ev:
				return true
			case <-ctx.Done():
				return false
			}
		}
		// The stream opens before the model is asked anything: an emulated
		// request spends a whole loop's latency on tool calls, and clients
		// otherwise wait without a byte. The snapshot carries the request's
		// model; the id is left to each wire's writer, which mints its own
		// prefix (chatcmpl-, resp_, msg_), and the usage arrives with the
		// model's answers.
		if !emit(ir.StreamEvent{Type: ir.Start, Response: &ir.Response{Model: req.Model}}) {
			return
		}
		// The loop blocks on work that holds no upstream connection: an
		// emulated tool call runs locally, and a walk between rounds may wait
		// out an announced window. Attach the stream's keepalive writer so
		// those stretches are not silence. The plain path carries the same
		// keepalive duty through the caller's wire write while its walk waits
		// inside ExecuteStream.
		ctx = withKeepalive(ctx, func() bool {
			return emit(ir.StreamEvent{Type: ir.Ping})
		})
		// rounds.next is the next wire block index; consumed is the position
		// the next round (or the final answer) takes in the finished response.
		rounds := &roundStream{forward: emit}
		consumed := 0
		// Text and thinking already went out while the round was streaming;
		// what remains are the blocks the round synthesized (the answered
		// tool calls, or a client tool call the loop passes through).
		sink := func(index int, parts []ir.Part) bool {
			consumed = index + len(parts)
			for _, part := range parts {
				if streamedWithTheRound(part) {
					continue
				}
				if !emitPartBlock(emit, rounds.next, part) {
					return false
				}
				rounds.next++
			}
			return true
		}
		rounds.sink = sink
		resp, err := e.executeWithEmulation(ctx, chain, req, state, trace, rounds)
		if err != nil {
			_ = emit(ir.StreamEvent{Type: ir.Error, Error: streamErrorEvent(err)})
			return
		}
		if ctx.Err() != nil {
			return
		}
		// The final answer follows the rounds already delivered; its text and
		// thinking were streamed live, so only the remaining blocks go out.
		tail := resp.Content
		if consumed < len(tail) {
			tail = tail[consumed:]
		} else {
			tail = nil
		}
		for _, part := range tail {
			if streamedWithTheRound(part) {
				continue
			}
			if !emitPartBlock(emit, rounds.next, part) {
				return
			}
			rounds.next++
		}
		md := ir.MessageDeltaPayload{StopReason: resp.StopReason, Usage: addUsage(resp.Usage, extraUsage)}
		if !emit(ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &md}) {
			return
		}
		_ = emit(ir.StreamEvent{Type: ir.Done})
	}()
	return ch, cancel, trace, nil
}

// streamedWithTheRound reports whether the part reached the client while its
// round was still streaming: the round pump forwards text and thinking live,
// so a later emission must not repeat them.
func streamedWithTheRound(part ir.Part) bool {
	switch part.(type) {
	case ir.TextPart, ir.ThinkingPart:
		return true
	default:
		return false
	}
}

// keepaliveCtxKey carries the stream's keepalive writer. The emulated
// streaming path attaches one: it is the path that spends time working with
// no upstream connection open, and its events flow through the channel the
// writer sends on.
type keepaliveCtxKey struct{}

// keepaliveWriterCtxKey carries the client-facing keepalive write a streaming
// caller attaches before ExecuteStream: the plain path's walk runs inside the
// call, its event channel does not exist yet, and the caller's write is the
// only way a keepalive reaches the client while the walk waits out an
// announced window before the first byte.
type keepaliveWriterCtxKey struct{}

// withKeepalive attaches emit to ctx for keepaliveWhile.
func withKeepalive(ctx context.Context, emit func() bool) context.Context {
	return context.WithValue(ctx, keepaliveCtxKey{}, emit)
}

// WithKeepaliveWriter attaches a wire keepalive write to a streaming
// ExecuteStream call. Called from the request handlers while the response
// stream is open but the executor has not handed back its event channel; the
// executor's walk then calls it while it waits out an announced window.
func WithKeepaliveWriter(ctx context.Context, keepalive func() error) context.Context {
	return context.WithValue(ctx, keepaliveWriterCtxKey{}, keepalive)
}

// keepaliveWhile runs fn to completion and, when a keepalive writer rides
// ctx, emits one every KeepaliveInterval until fn returns: the emulated
// stream's own event emit (keepaliveCtxKey), or the attached wire write
// (keepaliveWriterCtxKey) while the walk runs inside ExecuteStream. The
// caller's result variables are written before the work signal closes, and
// the ticker is stopped before the return, so no liveness event follows the
// work it covered.
func (e *Executor) keepaliveWhile(ctx context.Context, fn func()) {
	emit, ok := ctx.Value(keepaliveCtxKey{}).(func() bool)
	if !ok {
		if write, hasWire := ctx.Value(keepaliveWriterCtxKey{}).(func() error); hasWire {
			// The wire write reports a lost client on its own error; a
			// failed keepalive never fails the walk over it.
			emit, ok = func() bool { return write() == nil }, true
		}
	}
	if !ok || e.cfg.KeepaliveInterval <= 0 {
		fn()
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	ticker := time.NewTicker(e.cfg.KeepaliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if emit != nil && !emit() {
				// The client is gone; the work must still finish (its own
				// context carries the cancellation) before this returns.
				emit = nil
			}
		}
	}
}

// streamRound dispatches one emulation round through the provider's stream
// path (the stream retry/failover discipline, dispatch failures included) and
// assembles the complete response the loop needs for its next decision.
func (e *Executor) streamRound(ctx context.Context, chain []ChainEntry, req ir.Request, trace *Trace, rounds *roundStream, sources *[]ir.Source) (ir.Response, error) {
	ch, cancel, err := e.walkChainStream(ctx, chain, req, trace, true)
	if err != nil {
		return ir.Response{}, err
	}
	defer cancel()
	return e.pumpRound(ctx, ch, req, trace, rounds, sources)
}

// pumpRound consumes one round's canonical events. Text and thinking blocks
// go to the client as they arrive, the thinking rule applied per event;
// tool calls stay back — only a finished round tells whether the proxy
// answers a call or the client does.
func (e *Executor) pumpRound(ctx context.Context, ch <-chan ir.StreamEvent, req ir.Request, trace *Trace, rounds *roundStream, sources *[]ir.Source) (ir.Response, error) {
	var resp ir.Response
	type blockState struct {
		part    ir.Part
		text    strings.Builder
		sig     strings.Builder
		blank   bool // display=omitted: one empty thinking delta rides
		blanked bool
	}
	open := map[int]*blockState{}
	wire := map[int]int{} // upstream block index → client block index
	var content []ir.Part
	dropped := false
	sawDone := false

	for {
		select {
		case <-ctx.Done():
			return ir.Response{}, ctx.Err()
		case ev, ok := <-ch:
			if !ok {
				// A cancelled round is not a clean end, whatever order the
				// select observed the two readinesses in.
				if err := ctx.Err(); err != nil {
					return ir.Response{}, err
				}
				if !sawDone {
					// Same rule as the base stream reader: a closed upstream
					// channel without a terminal event is a broken stream,
					// never a finished round.
					return ir.Response{}, errors.New("upstream closed the stream without a terminal event")
				}
				resp.Content = content
				if resp.StopReason == "" {
					resp.StopReason = ir.StopEndTurn
				}
				return resp, nil
			}
			switch ev.Type {
			case ir.Start:
				if ev.Response != nil {
					resp.ID = ev.Response.ID
					resp.Model = ev.Response.Model
					resp.Usage = ev.Response.Usage
				}
			case ir.BlockStart:
				b := &blockState{part: ev.Part}
				forward := false
				switch p := ev.Part.(type) {
				case ir.TextPart:
					b.text.WriteString(p.Text)
					// A text block opens on the client with its first content:
					// an empty one is discarded, as the complete decoders do.
					forward = p.Text != ""
				case ir.ThinkingPart:
					b.text.WriteString(p.Thinking)
					b.sig.WriteString(p.Signature)
					// The reference returns thinking blocks only for requests
					// that enabled thinking (applyResponseThinking); a
					// display=omitted request gets one empty delta.
					if thinkingAllowed(req) {
						b.blank = req.MarkerThinkingDisplayOmitted
						forward = true
					} else if !dropped {
						dropped = true
						trace.CompatPolicy("thinking_handling", ThinkingOutputStrip,
							"unsolicited thinking block dropped: the request did not enable thinking")
					}
				}
				open[ev.Index] = b
				if forward {
					idx := rounds.next
					rounds.next++
					wire[ev.Index] = idx
					var init ir.Part = ir.ThinkingPart{}
					if _, isText := b.part.(ir.TextPart); isText {
						init = ir.TextPart{}
					}
					if !rounds.forward(ir.StreamEvent{Type: ir.BlockStart, Index: idx, Part: init}) {
						return ir.Response{}, ctx.Err()
					}
				}
			case ir.Delta:
				b := open[ev.Index]
				if b == nil {
					continue
				}
				switch ev.Delta.Kind {
				case ir.DeltaText:
					b.text.WriteString(ev.Delta.Text)
				case ir.DeltaThinking:
					b.text.WriteString(ev.Delta.Text)
				case ir.DeltaSignature:
					b.sig.WriteString(ev.Delta.Text)
				case ir.DeltaToolInput:
					b.text.WriteString(ev.Delta.PartialJSON)
				}
				idx, forwarded := wire[ev.Index]
				if !forwarded {
					// A deferred text block takes its wire index with the first
					// non-empty delta — the empty BlockStart never goes out.
					if _, isText := b.part.(ir.TextPart); !isText || ev.Delta.Kind != ir.DeltaText || ev.Delta.Text == "" {
						continue
					}
					idx = rounds.next
					rounds.next++
					wire[ev.Index] = idx
					if !rounds.forward(ir.StreamEvent{Type: ir.BlockStart, Index: idx, Part: ir.TextPart{}}) {
						return ir.Response{}, ctx.Err()
					}
				}
				switch ev.Delta.Kind {
				case ir.DeltaText:
					// as produced
				case ir.DeltaThinking:
					if b.blank && ev.Delta.Text != "" {
						if b.blanked {
							continue
						}
						b.blanked = true
						ev.Delta.Text = ""
					}
				default:
					// Signatures and unknown kinds have no client channel in
					// a synthesized block.
					continue
				}
				ev.Index = idx
				if !rounds.forward(ev) {
					return ir.Response{}, ctx.Err()
				}
			case ir.BlockStop:
				b := open[ev.Index]
				if b == nil {
					continue
				}
				delete(open, ev.Index)
				switch p := b.part.(type) {
				case ir.TextPart:
					if b.text.Len() > 0 {
						content = append(content, ir.TextPart{Text: b.text.String()})
					}
				case ir.ThinkingPart:
					content = append(content, ir.ThinkingPart{Thinking: b.text.String(), Signature: b.sig.String()})
				case ir.ToolCallPart:
					input := p.Input
					if b.text.Len() > 0 {
						input = []byte(b.text.String())
					}
					content = append(content, ir.ToolCallPart{ID: p.ID, Name: p.Name, Input: input})
				default:
					content = append(content, b.part)
				}
				if idx, forwarded := wire[ev.Index]; forwarded {
					stop := ir.StreamEvent{Type: ir.BlockStop, Index: idx}
					if _, isText := b.part.(ir.TextPart); isText {
						// The block's text is final here: resolve its
						// citations against what the proxy answered so far.
						stop.Annotations = ir.SourceAnnotations(b.text.String(), *sources)
					}
					if !rounds.forward(stop) {
						return ir.Response{}, ctx.Err()
					}
				}
			case ir.MessageDelta:
				if ev.MessageDelta != nil {
					resp.StopReason = ev.MessageDelta.StopReason
					resp.Usage = mergeUsage(resp.Usage, ev.MessageDelta.Usage)
				}
			case ir.Ping, ir.Comment:
				// Upstream keepalives relay in the client's own line form;
				// the round must not swallow them.
				if !rounds.forward(ev) {
					return ir.Response{}, ctx.Err()
				}
			case ir.Error:
				ue := &provider.UpstreamError{}
				if ev.Error != nil {
					ue.Type, ue.Code, ue.Message = ev.Error.Type, ev.Error.Code, ev.Error.Message
				}
				return ir.Response{}, ue
			case ir.Done:
				sawDone = true
			}
		}
	}
}

// mergeUsage folds a round's terminal usage into the usage its Start event
// reported: a set terminal field wins, an unset one keeps the Start value.
// The reference's message_delta.usage may repeat the cumulative input
// counters or carry only the output counter, so summing would double-count
// and replacing would drop the Start's input and cache counters.
func mergeUsage(base, terminal ir.Usage) ir.Usage {
	if terminal.InputTokens != 0 {
		base.InputTokens = terminal.InputTokens
	}
	if terminal.OutputTokens != 0 {
		base.OutputTokens = terminal.OutputTokens
	}
	if terminal.CacheCreationInputTokens != 0 {
		base.CacheCreationInputTokens = terminal.CacheCreationInputTokens
	}
	if terminal.CacheReadInputTokens != 0 {
		base.CacheReadInputTokens = terminal.CacheReadInputTokens
	}
	if terminal.ReasoningTokens != 0 {
		base.ReasoningTokens = terminal.ReasoningTokens
	}
	if terminal.WebSearchRequests != 0 {
		base.WebSearchRequests = terminal.WebSearchRequests
	}
	if terminal.WebFetchRequests != 0 {
		base.WebFetchRequests = terminal.WebFetchRequests
	}
	if terminal.Ephemeral5mInputTokens != 0 {
		base.Ephemeral5mInputTokens = terminal.Ephemeral5mInputTokens
	}
	if terminal.Ephemeral1hInputTokens != 0 {
		base.Ephemeral1hInputTokens = terminal.Ephemeral1hInputTokens
	}
	if terminal.ServiceTier != "" {
		base.ServiceTier = terminal.ServiceTier
	}
	if terminal.InferenceGeo != "" {
		base.InferenceGeo = terminal.InferenceGeo
	}
	if terminal.Speed != "" {
		base.Speed = terminal.Speed
	}
	return base
}

// streamErrorEvent renders an executor failure as the stream's terminal Error
// event: the typed upstream fields ride when the failure carries them (a 429
// stays a rate-limit error), and the relay normalizes an empty type.
func streamErrorEvent(err error) *ir.UpstreamError {
	ue := &ir.UpstreamError{Message: err.Error()}
	var up *provider.UpstreamError
	if errors.As(err, &up) {
		ue.Type, ue.Code = up.Type, up.Code
		if up.Message != "" {
			ue.Message = up.Message
		}
	}
	return ue
}

// emitPartBlock writes one content part as a BlockStart, its Delta and a
// BlockStop at index — the same vocabulary the relay paths consume. Unknown
// parts are skipped (the round-trip loop never produces others). false means
// the caller stopped reading.
func emitPartBlock(emit func(ir.StreamEvent) bool, index int, part ir.Part) bool {
	switch p := part.(type) {
	case ir.TextPart:
		return emit(ir.StreamEvent{Type: ir.BlockStart, Index: index, Part: ir.TextPart{}}) &&
			emit(ir.StreamEvent{Type: ir.Delta, Index: index,
				Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: p.Text}}) &&
			emit(ir.StreamEvent{Type: ir.BlockStop, Index: index})
	case ir.ThinkingPart:
		return emit(ir.StreamEvent{Type: ir.BlockStart, Index: index, Part: ir.ThinkingPart{}}) &&
			emit(ir.StreamEvent{Type: ir.Delta, Index: index,
				Delta: ir.DeltaPayload{Kind: ir.DeltaThinking, Text: p.Thinking}}) &&
			emit(ir.StreamEvent{Type: ir.BlockStop, Index: index})
	case ir.ToolCallPart:
		return emit(ir.StreamEvent{Type: ir.BlockStart, Index: index, Part: ir.ToolCallPart{ID: p.ID, Name: p.Name}}) &&
			emit(ir.StreamEvent{Type: ir.Delta, Index: index,
				Delta: ir.DeltaPayload{Kind: ir.DeltaToolInput, PartialJSON: string(p.Input)}}) &&
			emit(ir.StreamEvent{Type: ir.BlockStop, Index: index})
	case ir.ServerToolUsePart:
		// BlockStart + the input_json_delta + BlockStop: every block is
		// closed (the golden stream fixture discipline) — a bare start
		// desynced strict parsers (Claude Code) on the next
		// content_block_start. The input rides the delta like tool_use,
		// not the content_block_start (the empty-init contract).
		return emit(ir.StreamEvent{Type: ir.BlockStart, Index: index, Part: ir.ServerToolUsePart{ID: p.ID, Name: p.Name}}) &&
			emit(ir.StreamEvent{Type: ir.Delta, Index: index,
				Delta: ir.DeltaPayload{Kind: ir.DeltaToolInput, PartialJSON: string(p.Input)}}) &&
			emit(ir.StreamEvent{Type: ir.BlockStop, Index: index})
	case ir.ServerToolResultPart:
		return emit(ir.StreamEvent{Type: ir.BlockStart, Index: index, Part: p}) &&
			emit(ir.StreamEvent{Type: ir.BlockStop, Index: index})
	default:
		return true
	}
}

// walkChainStream is ExecuteStream's core with the fallback gate:
// allowFallback is false on the fallback models' own walk (no recursion).
func (e *Executor) walkChainStream(ctx context.Context, chain []ChainEntry, req ir.Request, trace *Trace, allowFallback bool) (<-chan ir.StreamEvent, func(), error) {
	st := &walkProgress{ex: &exhaustedError{}, gapOnly: true, announcedOnly: true}

	for ci, entry := range chain {
		if ci >= e.cfg.MaxProviders {
			break
		}
		attempted := st.attempted
		ch, cancel, err, stop := e.attemptEntryStream(ctx, entry, req, trace, st)
		if stop {
			if err != nil {
				return nil, func() {}, err
			}
			return ch, cancel, nil
		}
		if st.attempted == attempted {
			// The entry was skipped before dispatch (no provider): there is
			// no failover transition to record.
			continue
		}
		if ci+1 < len(chain) && ci+1 < e.cfg.MaxProviders {
			trace.Failover(entry.ProviderID, chain[ci+1].ProviderID, "chain failover after "+string(st.lastClass))
		}
	}

	// The image rescue's gate reads the CHAIN's own dispatch history.
	chainGapOnly, chainAttempted := st.gapOnly, st.attempted

	// Linked model fallbacks: the same gate as the complete path. Every
	// target dispatch that fails did so before any event reached the client,
	// so the pre-first-byte rule is intact.
	if ch, cancel, err, answered := e.walkModelFallbacksStream(ctx, req, trace, st, allowFallback); answered {
		return ch, cancel, err
	}

	// Announced-wait pass (the complete path's rule, before the first byte):
	// when nothing but announced resets beyond the retry budget set the chain
	// and its linked models aside, wait out the shortest window once and
	// dispatch that account again. The failed dispatch delivered no event, so
	// the client has seen nothing; the account stays set aside for the window
	// it announced.
	if st.announcedOnly && len(st.announcedWaits) > 0 {
		if w := shortestAnnouncedWait(st.announcedWaits); w.wait <= maxAnnouncedWait {
			if err := e.sleepAnnouncedWait(ctx, w.wait); err != nil {
				return nil, func() {}, err
			}
			trace.Retry(w.entry.ProviderID, "announced wait honoured after the chain was exhausted")
			trace.Attempt(w.entry.ProviderID, w.entry.Model)
			started := e.cfg.now()
			ch, cancel, err := w.provider.Stream(ctx, withModel(req, w.entry.Model))
			latency := e.cfg.now().Sub(started).Milliseconds()
			if err == nil {
				// No dispatch success report: the bypass answered THIS request;
				// it does not prove the account serves again before the window
				// ends.
				return ch, cancel, nil
			}
			if cancel != nil {
				cancel()
			}
			st.last = err
			c := ClassifyErrorFor(w.provider, err, PreStream)
			st.ex.record(c, err)
			status, code, _ := AsUpstreamError(err)
			trace.Failed(w.entry.ProviderID, c, status, code, latency)
			e.reportFailureFor(w.entry.ProviderID, c, status)
			e.reportQuota(w.provider, w.entry.ProviderID, err, c)
		}
	}

	// Image-to-text rescue (ADR-014): identical gate to the complete path.
	// The caption calls happen before the first byte of the retry, so the
	// stream discipline is untouched: nothing has been sent to the
	// client yet, and the re-dispatch is a fresh dispatch that either streams
	// or fails.
	if chainGapOnly && chainAttempted > 0 && allowFallback {
		if described, captionUsage, ok := e.captionImages(ctx, req, trace, false); ok {
			ch, cancel, err := e.walkChainStream(ctx, chain, described, trace, false)
			if err != nil {
				return ch, cancel, err
			}
			return addUsageToStream(ctx, ch, captionUsage), cancel, nil
		}
	}
	st.ex.last = st.last
	return nil, func() {}, st.ex
}

// attemptEntryStream is the stream path's attemptEntry: one entry with the
// same-provider retry budget. It reports stop=true with a nil error when the
// dispatch succeeded (ch/cancel carry the stream), stop=true with an error
// when the failure is terminal at any provider, and stop=false when the entry
// is spent and the walk continues with the next entry.
func (e *Executor) attemptEntryStream(ctx context.Context, entry ChainEntry, req ir.Request, trace *Trace, st *walkProgress) (<-chan ir.StreamEvent, func(), error, bool) {
	p, ok := e.cfg.Registry.Get(entry.ProviderID)
	if !ok {
		trace.Skip(entry.ProviderID, "provider not registered")
		return nil, func() {}, nil, false
	}

	// pendingBackoff is the delay before the next same-provider retry,
	// computed from the failed attempt's Retry-After when present.
	var pendingBackoff time.Duration

	attempts := 1 + e.cfg.MaxRetriesPerProvider
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if e.defaultRetrySleeper {
				// A client disconnect or SIGTERM must stop the backoff:
				// time.Sleep leaves the handler goroutine parked.
				timer := time.NewTimer(pendingBackoff)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return nil, func() {}, ctx.Err(), true
				}
			} else {
				e.cfg.RetrySleeper(pendingBackoff)
			}
		}
		trace.Attempt(entry.ProviderID, entry.Model)
		st.attempted++
		started := e.cfg.now()
		ch, cancel, err := p.Stream(ctx, withModel(req, entry.Model))
		latency := e.cfg.now().Sub(started).Milliseconds()
		if err == nil {
			// Dispatch succeeded: no failover from here.
			// Health reports success once the stream terminates cleanly;
			// a dispatch success with a later mid-stream failure still
			// counts as one failure.
			e.reportSuccess(entry.ProviderID)
			return ch, cancel, nil, true
		}
		// Release the failed attempt's upstream resources before moving on: a
		// dispatch error may still have opened a connection, and httpx hands
		// out nil cancel only when it never started one.
		if cancel != nil {
			cancel()
		}
		st.last = err
		c := ClassifyErrorFor(p, err, PreStream)
		st.ex.record(c, err)
		status, code, _ := AsUpstreamError(err)
		trace.Failed(entry.ProviderID, c, status, code, latency)
		e.reportFailureFor(entry.ProviderID, c, status)
		e.reportQuota(p, entry.ProviderID, err, c)
		if c.Class != ClassCapabilityGap {
			st.gapOnly = false
		}
		if c.Class == ClassCapabilityGap && e.cfg.OnCapabilityGap != nil {
			e.cfg.OnCapabilityGap(entry, len(req.ImageRefs()))
		}
		reset := announcedReset(err)
		if c.Class != ClassRateLimit || reset <= e.cfg.BackoffCeiling {
			st.announcedOnly = false
		}
		st.lastClass = c.Class

		switch c.Action {
		case ActionTerminal:
			return nil, func() {}, err, true
		case ActionFailOver:
			// No same-provider retry for this class; on to the next entry (or
			// terminal exhaustion below).
		case ActionRetrySame:
			// The failed dispatch delivered no event, so nothing reached the
			// client: the complete path's rule — only a rate-limit rejection
			// with an announced wait beyond the retry budget cools the account
			// and moves on; a server error or a connection error waits the
			// backoff and retries the same provider within the per-provider
			// limit (below).
			if e.cfg.Health != nil && c.Class == ClassRateLimit && reset > e.cfg.BackoffCeiling {
				e.cfg.Health.ReportQuotaExhausted(entry.ProviderID, e.cfg.now().Add(reset))
				trace.Retry(entry.ProviderID,
					"announced reset "+reset.String()+" exceeds the retry budget: cooling the account")
				st.announcedWaits = append(st.announcedWaits, announcedWait{entry: entry, provider: p, wait: reset})
				return nil, func() {}, nil, false
			}
			if attempt+1 < attempts {
				pendingBackoff = e.retryDelay(err, attempt+1)
				trace.Retry(entry.ProviderID, string(c.Class)+": retry same provider within budget")
				continue
			}
			// Budget spent: fail over.
		}
		return nil, func() {}, nil, false
	}
	return nil, func() {}, nil, false
}

// announcedWait is one chain entry an announced reset set aside: the provider
// to ask again, and the window it asked for.
type announcedWait struct {
	entry    ChainEntry
	provider provider.Provider
	wait     time.Duration
}

// shortestAnnouncedWait picks the account that will serve soonest. The request
// pays exactly one announced window, so the shortest one adds the least
// latency; an account that asked for a later window would only extend the
// wait.
func shortestAnnouncedWait(waits []announcedWait) announcedWait {
	best := waits[0]
	for _, w := range waits[1:] {
		if w.wait < best.wait {
			best = w
		}
	}
	return best
}

// sleepAnnouncedWait waits out the one announced window honoured after the
// chain is exhausted, with the retry backoff's ctx discipline: a client
// disconnect or SIGTERM must stop it. An injected sleeper records the wait
// instead of paying it.
func (e *Executor) sleepAnnouncedWait(ctx context.Context, d time.Duration) error {
	if !e.defaultRetrySleeper {
		e.cfg.RetrySleeper(d)
		return nil
	}
	var err error
	e.keepaliveWhile(ctx, func() {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			err = ctx.Err()
		}
	})
	return err
}

// announcedReset returns the reset window the upstream named, or zero when it
// named none. This is the authoritative half of a rejection: a provider that
// says when it will serve again has told us something no keyword heuristic can,
// which is why a retry decision reads it first.
func announcedReset(err error) time.Duration {
	var ue *provider.UpstreamError
	if errors.As(err, &ue) && ue.RetryAfter > 0 {
		return ue.RetryAfter
	}
	return 0
}

// retryDelay computes the delay before the next same-provider retry: the
// upstream-advertised Retry-After when present, capped by the backoff
// ceiling; otherwise the exponential backoff for the attempt.
func (e *Executor) retryDelay(err error, attempt int) time.Duration {
	var ue *provider.UpstreamError
	if errors.As(err, &ue) && ue.RetryAfter > 0 {
		return min(ue.RetryAfter, e.cfg.BackoffCeiling)
	}
	return e.backoff(attempt)
}

// backoff computes the same-provider retry delay for attempt n (1-based),
// doubling from the base and capped by the ceiling.
func (e *Executor) backoff(attempt int) time.Duration {
	d := e.cfg.RetryBackoff
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= e.cfg.BackoffCeiling {
			return e.cfg.BackoffCeiling
		}
	}
	return min(d, e.cfg.BackoffCeiling)
}

// reportSuccess forwards to the health tracker when configured.
func (e *Executor) reportSuccess(pid string) {
	if e.cfg.Health != nil {
		e.cfg.Health.ReportSuccess(pid)
	}
}

// reportFailure forwards to the health tracker when configured.
func (e *Executor) reportFailure(pid string) {
	if e.cfg.Health != nil {
		e.cfg.Health.ReportFailure(pid)
	}
}

// reportFailureFor records a failed attempt only when the failure says
// something about the provider's health — see countsTowardHealth for why a
// capability gap, a context-window rejection, a client error or a cancellation
// must not open the breaker. Every classified failure goes through here; the
// unclassified reportFailure below is for callers that have no classification
// to offer.
func (e *Executor) reportFailureFor(pid string, c Classification, status int) {
	if e.cfg.Health == nil || pid == "" || !countsTowardHealth(c, status) {
		return
	}
	e.cfg.Health.ReportFailureKind(pid, c.Class)
}

// reportQuota marks a class-insufficient_quota rejection as a dedicated
// account cooldown: the next request must not re-pay the
// exhaustion. The cooldown ends at the latest known deadline — the
// upstream-announced reset window, or the account usage window the provider's
// own wording names — and re-probes hourly when none is known.
func (e *Executor) reportQuota(p provider.Provider, pid string, err error, c Classification) {
	if e.cfg.Health == nil || c.Class != ClassInsufficientQuota {
		return
	}
	var until time.Time
	var ue *provider.UpstreamError
	if errors.As(err, &ue) && ue.RetryAfter > 0 {
		until = e.cfg.now().Add(ue.RetryAfter)
	}
	if window, ok := quotaWindow(p, err); ok && e.cfg.QuotaWindow != nil {
		if reset, known := e.cfg.QuotaWindow(pid, window); known && reset.After(until) {
			until = reset
		}
	}
	e.cfg.Health.ReportQuotaExhausted(pid, until)
}

// quotaWindow returns the usage window a provider's own report names as
// exhausted, when the provider implements the optional surface.
func quotaWindow(p provider.Provider, err error) (string, bool) {
	q, ok := p.(provider.QuotaExhaustedReporter)
	if !ok {
		return "", false
	}
	var ue *provider.UpstreamError
	if !errors.As(err, &ue) {
		return "", false
	}
	return q.QuotaExhausted(ue)
}

// withModel stamps the chain entry's target model onto the request (the
// alias-resolved or rule-selected model for that provider).
func withModel(req ir.Request, model string) ir.Request {
	req.Model = model
	return req
}
