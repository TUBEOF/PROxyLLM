package routing_test

// Per-model fallbacks: when the resolved chain is exhausted, the request moves
// to the source model's linked fallback models in the operator's stored order.
// A target is a model ID; its row names the provider and the wire name the
// upstream expects. The targets pass the chain's capability and health gates,
// the fallback triggers on exactly the classes that move to the next chain
// entry, it never runs on a terminal class, it never follows a target's own
// links, and the announced wait is honoured only after the targets are spent.
//
// Streaming: a dispatch failure before the first event moves to the target; a
// mid-stream failure terminates, because the client already holds output.

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// modelFallbackExecutor wires an executor whose linked fallback lists are the
// given source → target model IDs, resolving each target ID to its chain entry
// (provider + wire name) through lookups.
func modelFallbackExecutor(t *testing.T, targets map[string][]string, entries map[string]routing.ChainEntry, provs ...provider.Provider) *routing.Executor {
	t.Helper()
	return routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(provs...),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(time.Duration) {},
		ModelFallbackTargets: func(source string) []string {
			return targets[source]
		},
		ModelFallbackEntry: func(_ context.Context, modelID string) (routing.ChainEntry, bool) {
			entry, ok := entries[modelID]
			return entry, ok
		},
	})
}

// hasModelFallback reports whether the trace records the source → target
// model switch.
func hasModelFallback(trace *routing.Trace, from, to string) bool {
	for _, ev := range trace.Events() {
		if ev.Type == routing.EventModelFallback && ev.From == from && ev.To == to {
			return true
		}
	}
	return false
}

// TestExecute_ModelFallbackAfterExhaustedChain: every class that fails a chain
// entry over to the next entry also consults the source model's linked
// fallback models — and the target's answer reaches the client.
func TestExecute_ModelFallbackAfterExhaustedChain(t *testing.T) {
	cases := []struct {
		name string
		errs []error
	}{
		// Retry-same classes spend the same-provider budget (1 + 2 retries).
		{"rate_limit", []error{upErr(429, "rate_limit_exceeded"), upErr(429, "rate_limit_exceeded"), upErr(429, "rate_limit_exceeded")}},
		{"server_error", []error{upErr(500, "server_error"), upErr(500, "server_error"), upErr(500, "server_error")}},
		{"transport", []error{errors.New("connection reset by peer"), errors.New("connection reset by peer"), errors.New("connection reset by peer")}},
		{"network", []error{refusedErr(), refusedErr(), refusedErr()}},
		// Failover classes spend the entry at once.
		{"insufficient_quota", []error{upErr(429, "insufficient_quota")}},
		{"capability_gap", []error{gapErr()}},
		{"context_window_exceeded", []error{upErr(400, "context_length_exceeded")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			main := &scriptedProvider{id: "main", completeErrs: tc.errs}
			target := &scriptedProvider{id: "target"}
			e := modelFallbackExecutor(t,
				map[string][]string{"src": {"target-model"}},
				map[string]routing.ChainEntry{"target-model": {ProviderID: "target", Model: "wire-target"}},
				main, target)

			resp, trace, err := e.Execute(context.Background(),
				[]routing.ChainEntry{{ProviderID: "main", Model: "m"}}, ir.Request{Model: "src"})
			if err != nil {
				t.Fatalf("Execute: %v (a linked model answered, the request must succeed)", err)
			}
			if resp.ID != "ok" {
				t.Errorf("response id = %q, want the target's answer", resp.ID)
			}
			if target.calls != 1 {
				t.Errorf("target calls = %d, want 1", target.calls)
			}
			if !hasModelFallback(trace, "src", "target-model") {
				t.Errorf("trace has no model_fallback %q → %q: %v", "src", "target-model", trace.Events())
			}
		})
	}
}

// TestExecute_ModelFallbackNotOnClientError: a terminal class — the request or
// its credentials are invalid at any provider — must not consult the linked
// models.
func TestExecute_ModelFallbackNotOnClientError(t *testing.T) {
	for _, status := range []int{400, 401} {
		t.Run(httpStatusName(status), func(t *testing.T) {
			main := &scriptedProvider{id: "main", completeErrs: []error{upErr(status, "")}}
			target := &scriptedProvider{id: "target"}
			e := modelFallbackExecutor(t,
				map[string][]string{"src": {"target-model"}},
				map[string]routing.ChainEntry{"target-model": {ProviderID: "target", Model: "wire-target"}},
				main, target)

			_, trace, err := e.Execute(context.Background(),
				[]routing.ChainEntry{{ProviderID: "main", Model: "m"}}, ir.Request{Model: "src"})
			if err == nil {
				t.Fatal("a client error must fail the request")
			}
			if target.calls != 0 {
				t.Errorf("target calls = %d, want 0: a client error must not fail over", target.calls)
			}
			if hasModelFallback(trace, "src", "target-model") {
				t.Error("trace records a model_fallback after a client error")
			}
		})
	}
}

// TestExecute_ModelFallbackUsesTargetName: the target is dispatched with the
// wire name its model row names, not the routing ID the list stores.
func TestExecute_ModelFallbackUsesTargetName(t *testing.T) {
	main := &scriptedProvider{id: "main", completeErrs: []error{upErr(429, "insufficient_quota")}}
	target := &scriptedProvider{id: "target"}
	e := modelFallbackExecutor(t,
		map[string][]string{"src": {"other/target-model"}},
		map[string]routing.ChainEntry{"other/target-model": {ProviderID: "target", Model: "wire-target"}},
		main, target)

	if _, _, err := e.Execute(context.Background(),
		[]routing.ChainEntry{{ProviderID: "main", Model: "wire-source"}}, ir.Request{Model: "src"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(target.requests) != 1 {
		t.Fatalf("target requests = %d, want 1", len(target.requests))
	}
	if got := target.requests[0].Model; got != "wire-target" {
		t.Errorf("target upstream model = %q, want its wire name wire-target", got)
	}
}

// TestExecute_ModelFallbackFindsListThroughAlias: the list is stored on the
// canonical model row while the request names an alias (or a provider's
// additional name, or a [1m]-suffixed name). The source lookup resolves the
// request the way the router routed it, so the stored list is found and the
// trace names the canonical model ID; the client keeps the name it typed.
func TestExecute_ModelFallbackFindsListThroughAlias(t *testing.T) {
	cases := []struct {
		name      string
		requested string
		canonical string
	}{
		{"model alias", "sonnet", "canonical"},
		{"tag alias", "ax/canonical", "main/canonical"},
		{"context marker", "canonical[1M]", "canonical"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			main := &scriptedProvider{id: "main", completeErrs: []error{upErr(429, "insufficient_quota")}}
			target := &scriptedProvider{id: "target"}
			router := routing.NewRouter(routing.Config{
				Aliases:    map[string]string{"sonnet": "canonical"},
				TagAliases: map[string]string{"ax": "main"},
			})
			router.SetModelFallbacks(map[string][]string{tc.canonical: {"target-model"}})
			e := routing.NewExecutor(routing.ExecutorConfig{
				Registry:             regOf(main, target),
				Health:               routing.NewHealthTracker(),
				RetrySleeper:         func(time.Duration) {},
				ModelFallbackSource:  router.RoutedModel,
				ModelFallbackTargets: router.ModelFallbacks,
				ModelFallbackEntry: func(_ context.Context, modelID string) (routing.ChainEntry, bool) {
					if modelID == "target-model" {
						return routing.ChainEntry{ProviderID: "target", Model: "wire-target"}, true
					}
					return routing.ChainEntry{}, false
				},
			})

			resp, trace, err := e.Execute(context.Background(),
				[]routing.ChainEntry{{ProviderID: "main", Model: "m"}}, ir.Request{Model: tc.requested})
			if err != nil {
				t.Fatalf("Execute: %v (the list is stored under %q)", err, tc.canonical)
			}
			if resp.ID != "ok" || target.calls != 1 {
				t.Errorf("answer = %q with %d target calls, want the linked target's answer", resp.ID, target.calls)
			}
			if !hasModelFallback(trace, tc.canonical, "target-model") {
				t.Errorf("trace has no model_fallback %q → %q: %v", tc.canonical, "target-model", trace.Events())
			}
			if tc.requested != tc.canonical && hasModelFallback(trace, tc.requested, "target-model") {
				t.Errorf("trace names the typed name %q instead of the routed model", tc.requested)
			}
		})
	}
}

// TestExecute_ModelFallbackDoesNotFollowTargetsLinks: the linked relation is
// one hop. A target that has links of its own is not a stepping stone.
func TestExecute_ModelFallbackDoesNotFollowTargetsLinks(t *testing.T) {
	main := &scriptedProvider{id: "main", completeErrs: []error{upErr(429, "insufficient_quota")}}
	first := &scriptedProvider{id: "first", completeErrs: []error{upErr(429, "insufficient_quota")}}
	second := &scriptedProvider{id: "second"}
	e := modelFallbackExecutor(t,
		map[string][]string{
			"src":         {"first-model"},
			"first-model": {"second-model"},
		},
		map[string]routing.ChainEntry{
			"first-model":  {ProviderID: "first", Model: "wire-first"},
			"second-model": {ProviderID: "second", Model: "wire-second"},
		},
		main, first, second)

	if _, _, err := e.Execute(context.Background(),
		[]routing.ChainEntry{{ProviderID: "main", Model: "m"}}, ir.Request{Model: "src"}); err == nil {
		t.Fatal("every linked model failed; the request must end with the error")
	}
	if second.calls != 0 {
		t.Errorf("second target calls = %d, want 0: a target's own links are not followed", second.calls)
	}
	if first.calls != 1 {
		t.Errorf("first target calls = %d, want 1", first.calls)
	}
}

// TestExecute_ModelFallbackSkipsIneligibleTargets: a linked target passes the
// same pre-dispatch gates as a chain entry — a cooling account and a provider
// without a required capability are skipped (traced), and the next target
// serves the request.
func TestExecute_ModelFallbackSkipsIneligibleTargets(t *testing.T) {
	main := &scriptedProvider{id: "main", completeErrs: []error{upErr(429, "insufficient_quota")}}
	cooling := &scriptedProvider{id: "cooling", caps: provider.Capabilities{Tools: true}}
	blind := &scriptedProvider{id: "blind"}
	target := &scriptedProvider{id: "target", caps: provider.Capabilities{Tools: true}}

	health := routing.NewHealthTracker()
	health.Threshold = 1
	health.ReportFailure("cooling")

	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(main, cooling, blind, target),
		Health:       health,
		RetrySleeper: func(time.Duration) {},
		ModelFallbackTargets: func(string) []string {
			return []string{"cooling-model", "blind-model", "good-model"}
		},
		ModelFallbackEntry: func(_ context.Context, modelID string) (routing.ChainEntry, bool) {
			ids := map[string]string{"cooling-model": "cooling", "blind-model": "blind", "good-model": "target"}
			id, ok := ids[modelID]
			return routing.ChainEntry{ProviderID: id, Model: "wire-" + modelID}, ok
		},
	})

	req := ir.Request{Model: "src", Tools: []ir.Tool{{Name: "f"}}}
	resp, trace, err := e.Execute(context.Background(),
		[]routing.ChainEntry{{ProviderID: "main", Model: "m"}}, req)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.ID != "ok" || target.calls != 1 {
		t.Errorf("answer = %q with %d target calls, want the eligible target's answer", resp.ID, target.calls)
	}
	if cooling.calls != 0 || blind.calls != 0 {
		t.Errorf("ineligible targets were dispatched: cooling=%d blind=%d", cooling.calls, blind.calls)
	}

	skipped := map[string]string{}
	for _, ev := range trace.Events() {
		if ev.Type == routing.EventSkipped {
			skipped[ev.ProviderID] = ev.Reason
		}
	}
	if skipped["cooling"] != "health cooldown" {
		t.Errorf("cooling skip = %q, want the health cooldown exclusion", skipped["cooling"])
	}
	if skipped["blind"] != "capability gap: tools" {
		t.Errorf("blind skip = %q, want the capability gap exclusion", skipped["blind"])
	}
}

// credentiallessProvider is a provider whose account cannot authenticate: it
// answers nothing, it is only ever reported credential-less.
type credentiallessProvider struct {
	scriptedProvider
}

func (p *credentiallessProvider) HasCredential() bool { return false }

// TestExecute_ModelFallbackSkipsNamelessTarget: a model row stored without a
// name would send the empty string as the wire name (a guaranteed 400), so a
// linked target resolved to one is skipped (traced) and the next target serves
// the request.
func TestExecute_ModelFallbackSkipsNamelessTarget(t *testing.T) {
	main := &scriptedProvider{id: "main", completeErrs: []error{upErr(429, "insufficient_quota")}}
	unnamed := &scriptedProvider{id: "unnamed"}
	target := &scriptedProvider{id: "target"}
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(main, unnamed, target),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(time.Duration) {},
		ModelFallbackTargets: func(string) []string {
			return []string{"nameless-model", "good-model"}
		},
		ModelFallbackEntry: func(_ context.Context, modelID string) (routing.ChainEntry, bool) {
			switch modelID {
			case "nameless-model":
				return routing.ChainEntry{ProviderID: "unnamed", Model: ""}, true
			case "good-model":
				return routing.ChainEntry{ProviderID: "target", Model: "wire-good"}, true
			}
			return routing.ChainEntry{}, false
		},
	})

	resp, trace, err := e.Execute(context.Background(),
		[]routing.ChainEntry{{ProviderID: "main", Model: "m"}}, ir.Request{Model: "src"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.ID != "ok" || target.calls != 1 {
		t.Errorf("answer = %q with %d calls, want the named target's answer", resp.ID, target.calls)
	}
	if unnamed.calls != 0 {
		t.Errorf("nameless target calls = %d, want 0", unnamed.calls)
	}
	skipped := map[string]string{}
	for _, ev := range trace.Events() {
		if ev.Type == routing.EventSkipped {
			skipped[ev.ProviderID] = ev.Reason
		}
	}
	if skipped["unnamed"] != "linked model has no name" {
		t.Errorf("nameless skip = %q, want the missing-name exclusion", skipped["unnamed"])
	}
	if hasModelFallback(trace, "src", "nameless-model") {
		t.Error("trace records a dispatch to the nameless target")
	}
}

// TestExecute_ModelFallbackSkipsCredentiallessAccount: a linked target whose
// account has no credential is skipped (traced) like a credentialless chain
// entry — it cannot authenticate, so dispatching it is a guaranteed failure.
func TestExecute_ModelFallbackSkipsCredentiallessAccount(t *testing.T) {
	main := &scriptedProvider{id: "main", completeErrs: []error{upErr(429, "insufficient_quota")}}
	credless := &credentiallessProvider{scriptedProvider{id: "credless"}}
	target := &scriptedProvider{id: "target"}
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(main, credless, target),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(time.Duration) {},
		ModelFallbackTargets: func(string) []string {
			return []string{"credless-model", "good-model"}
		},
		ModelFallbackEntry: func(_ context.Context, modelID string) (routing.ChainEntry, bool) {
			switch modelID {
			case "credless-model":
				return routing.ChainEntry{ProviderID: "credless", Model: "wire-credless"}, true
			case "good-model":
				return routing.ChainEntry{ProviderID: "target", Model: "wire-good"}, true
			}
			return routing.ChainEntry{}, false
		},
	})

	resp, trace, err := e.Execute(context.Background(),
		[]routing.ChainEntry{{ProviderID: "main", Model: "m"}}, ir.Request{Model: "src"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.ID != "ok" || target.calls != 1 {
		t.Errorf("answer = %q with %d calls, want the credentialed target's answer", resp.ID, target.calls)
	}
	if credless.calls != 0 {
		t.Errorf("credentialless target calls = %d, want 0", credless.calls)
	}
	skipped := map[string]string{}
	for _, ev := range trace.Events() {
		if ev.Type == routing.EventSkipped {
			skipped[ev.ProviderID] = ev.Reason
		}
	}
	if skipped["credless"] != "account has no credential" {
		t.Errorf("credentialless skip = %q, want the missing-credential exclusion", skipped["credless"])
	}
	if hasModelFallback(trace, "src", "credless-model") {
		t.Error("trace records a dispatch to the credentialless target")
	}
}

// TestExecute_ModelFallbackWaitsLast: the announced wait (W03) is the last
// resort. A chain entry and its linked target both announce a reset beyond the
// retry budget; only after the target is spent does the wait re-dispatch the
// account that will serve soonest.
func TestExecute_ModelFallbackWaitsLast(t *testing.T) {
	chainWait := &provider.UpstreamError{HTTPStatus: 429, Code: "rate_limit_exceeded", Message: "slow down", RetryAfter: 5 * time.Second}
	targetWait := &provider.UpstreamError{HTTPStatus: 429, Code: "rate_limit_exceeded", Message: "slow down", RetryAfter: 4 * time.Second}
	main := &scriptedProvider{id: "main", completeErrs: []error{chainWait}}
	target := &scriptedProvider{id: "target", completeErrs: []error{targetWait}}

	var slept []time.Duration
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(main, target),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(d time.Duration) { slept = append(slept, d) },
		ModelFallbackTargets: func(source string) []string {
			if source == "src" {
				return []string{"target-model"}
			}
			return nil
		},
		ModelFallbackEntry: func(_ context.Context, modelID string) (routing.ChainEntry, bool) {
			if modelID == "target-model" {
				return routing.ChainEntry{ProviderID: "target", Model: "wire-target"}, true
			}
			return routing.ChainEntry{}, false
		},
	})

	resp, trace, err := e.Execute(context.Background(),
		[]routing.ChainEntry{{ProviderID: "main", Model: "m"}}, ir.Request{Model: "src"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.ID != "ok" {
		t.Errorf("response id = %q, want the bypass answer", resp.ID)
	}
	if target.calls != 2 {
		t.Errorf("target calls = %d, want 2 (announced attempt + honoured wait)", target.calls)
	}
	if len(slept) != 1 || slept[0] != 4*time.Second {
		t.Errorf("sleeps = %v, want one 4s announced wait", slept)
	}

	// The wait is the chain's last resort: the model fallback transition is
	// recorded before the honoured wait.
	fallbackAt, waitAt := -1, -1
	for i, ev := range trace.Events() {
		switch {
		case ev.Type == routing.EventModelFallback:
			fallbackAt = i
		case ev.Type == routing.EventRetry && ev.Reason == "announced wait honoured after the chain was exhausted":
			waitAt = i
		}
	}
	if fallbackAt < 0 || waitAt < 0 || fallbackAt > waitAt {
		t.Errorf("trace order: model_fallback at %d, honoured wait at %d — the wait must come last: %v",
			fallbackAt, waitAt, trace.Events())
	}
}

// TestExecuteStream_ModelFallbackOnlyBeforeFirstByte: a dispatch failure
// before any event moves to the linked model; once an event was delivered, the
// failure is terminal and no target is asked.
func TestExecuteStream_ModelFallbackOnlyBeforeFirstByte(t *testing.T) {
	t.Run("dispatch failure before the first event falls back", func(t *testing.T) {
		main := &scriptedProvider{id: "main", streamErr: []error{upErr(429, "insufficient_quota")}}
		target := &scriptedProvider{id: "target"}
		e := modelFallbackExecutor(t,
			map[string][]string{"src": {"target-model"}},
			map[string]routing.ChainEntry{"target-model": {ProviderID: "target", Model: "wire-target"}},
			main, target)

		ch, cancel, trace, err := e.ExecuteStream(context.Background(),
			[]routing.ChainEntry{{ProviderID: "main", Model: "m"}}, ir.Request{Model: "src"})
		if err != nil {
			t.Fatalf("ExecuteStream: %v", err)
		}
		defer cancel()
		events := drainStream(t, ch)
		if len(events) == 0 || events[len(events)-1].Type != ir.Done {
			t.Fatalf("stream events = %v, want the target's terminal Done", events)
		}
		if target.calls != 1 {
			t.Errorf("target calls = %d, want 1", target.calls)
		}
		if !hasModelFallback(trace, "src", "target-model") {
			t.Errorf("trace has no model_fallback: %v", trace.Events())
		}
	})

	t.Run("a mid-stream failure does not fall back", func(t *testing.T) {
		main := &scriptedProvider{id: "main", streamScript: [][]ir.StreamEvent{{
			{Type: ir.Start, Response: &ir.Response{ID: "ok"}},
			{Type: ir.Error, Error: &ir.UpstreamError{Message: "cut"}},
		}}}
		target := &scriptedProvider{id: "target"}
		e := modelFallbackExecutor(t,
			map[string][]string{"src": {"target-model"}},
			map[string]routing.ChainEntry{"target-model": {ProviderID: "target", Model: "wire-target"}},
			main, target)

		ch, cancel, trace, err := e.ExecuteStream(context.Background(),
			[]routing.ChainEntry{{ProviderID: "main", Model: "m"}}, ir.Request{Model: "src"})
		if err != nil {
			t.Fatalf("ExecuteStream: %v (the dispatch succeeded)", err)
		}
		defer cancel()
		events := drainStream(t, ch)
		if len(events) == 0 || events[len(events)-1].Type != ir.Error {
			t.Fatalf("stream events = %v, want the terminal Error event", events)
		}
		if target.calls != 0 {
			t.Errorf("target calls = %d, want 0: a mid-stream failure is terminal", target.calls)
		}
		if hasModelFallback(trace, "src", "target-model") {
			t.Error("trace records a model_fallback after a mid-stream failure")
		}
	})
}

// httpStatusName names a status for a subtest.
func httpStatusName(status int) string {
	switch status {
	case 400:
		return "bad_request"
	case 401:
		return "unauthorized"
	default:
		return "status_" + strconv.Itoa(status)
	}
}
