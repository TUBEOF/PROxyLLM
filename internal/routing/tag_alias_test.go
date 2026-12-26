package routing_test

// Spec-derived tests for a provider's additional names: a model ID whose
// prefix is one of them routes exactly like the provider's main prefix —
// same rules, aliases, capabilities and accounts — while the response keeps
// the name the client typed (the surfaces echo the requested ID). The
// rewrite is traced as its own transition, is one hop only (a name never
// points at another name), and a client key's model scope covers both
// spellings of the model it allows.

import (
	"errors"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
)

func TestResolve_TagAliasRoutesToMainPrefix(t *testing.T) {
	reg := provider.NewLiveRegistry()
	reg.Register(&stubProvider{id: "p1", caps: provider.Capabilities{Streaming: true}})
	r := routing.NewRouter(routing.Config{
		Rules: []routing.Rule{{
			MatchModel: "ollama-cloud/glm-5.3", Chain: []string{"p1"}, Priority: 100, Enabled: true,
		}},
		TagAliases: map[string]string{"ax": "ollama-cloud"},
	}, routing.WithRegistry(reg))

	entries, _, err := r.ResolveChainFor("ax/glm-5.3", provider.Capabilities{})
	if err != nil {
		t.Fatalf("ResolveChainFor: %v", err)
	}
	if len(entries) != 1 || entries[0].ProviderID != "p1" || entries[0].Model != "ollama-cloud/glm-5.3" {
		t.Fatalf("entries = %+v, want p1/ollama-cloud/glm-5.3 (same route as the main prefix)", entries)
	}
}

func TestResolve_TagAliasIsTraced(t *testing.T) {
	reg := provider.NewLiveRegistry()
	reg.Register(&stubProvider{id: "p1"})
	r := routing.NewRouter(routing.Config{
		Rules:      []routing.Rule{rule("ollama-cloud/*", []string{"p1"}, true)},
		TagAliases: map[string]string{"ax": "ollama-cloud"},
	}, routing.WithRegistry(reg))

	_, trace, err := r.ResolveChainFor("ax/glm-5.3", provider.Capabilities{})
	if err != nil {
		t.Fatalf("ResolveChainFor: %v", err)
	}
	found := false
	for _, ev := range trace.Events() {
		if ev.Type == routing.EventTagAlias && ev.From == "ax/glm-5.3" && ev.To == "ollama-cloud/glm-5.3" {
			found = true
		}
	}
	if !found {
		t.Errorf("tag name resolution not traced as tag_alias: %+v", trace.Events())
	}
}

// A key scoped to the main prefix allows the model whichever spelling the
// client sends, and a scope naming the additional name works too. The scope
// check still runs first: an out-of-scope request is rejected before the
// name is resolved (no tag_alias transition is recorded).
func TestResolve_KeyScopeAcceptsBothSpellings(t *testing.T) {
	reg := provider.NewLiveRegistry()
	reg.Register(&stubProvider{id: "p1"})
	r := routing.NewRouter(routing.Config{
		Rules:      []routing.Rule{rule("ollama-cloud/*", []string{"p1"}, true)},
		TagAliases: map[string]string{"ax": "ollama-cloud"},
		KeyScopes: map[string][]string{
			"k1": {"ollama-cloud/*"},
			"k2": {"anthropic/*"},
			"k3": {"ax/*"},
		},
	}, routing.WithRegistry(reg))

	for _, model := range []string{"ollama-cloud/glm-5.3", "ax/glm-5.3"} {
		if _, _, err := r.ResolveChainFor(model, provider.Capabilities{}, routing.WithKeyID("k1")); err != nil {
			t.Errorf("ResolveChainFor(%q) with key k1: %v, want the main prefix's scope to allow it", model, err)
		}
	}
	if _, _, err := r.ResolveChainFor("ax/glm-5.3", provider.Capabilities{}, routing.WithKeyID("k3")); err != nil {
		t.Errorf("ResolveChainFor(ax/…) with a scope naming the additional name: %v, want it allowed", err)
	}

	_, trace, err := r.ResolveChainFor("ax/glm-5.3", provider.Capabilities{}, routing.WithKeyID("k2"))
	if !errors.Is(err, routing.ErrNoRoute) {
		t.Fatalf("key k2 may not reach the model, err = %v, want the key-scope rejection", err)
	}
	rejected, translated := false, false
	for _, ev := range trace.Events() {
		switch {
		case ev.Type == routing.EventRejected && strings.Contains(ev.Reason, "key scope"):
			rejected = true
		case ev.Type == routing.EventTagAlias:
			translated = true
		}
	}
	if !rejected {
		t.Errorf("out-of-scope request not rejected by the key scope: %+v", trace.Events())
	}
	if translated {
		t.Errorf("the additional name was resolved despite the scope rejection: %+v", trace.Events())
	}
}

// One hop only: a name that happens to point at another name is not
// resolved again (the admin boundary refuses such saves, so this can only
// come from a hand-edited store — the resolver stays deterministic).
func TestResolve_TagAliasIsNotResolvedAgain(t *testing.T) {
	reg := provider.NewLiveRegistry()
	reg.Register(&stubProvider{id: "p1"})
	r := routing.NewRouter(routing.Config{
		Rules:      []routing.Rule{rule("b/glm-5.3", []string{"p1"}, true)},
		TagAliases: map[string]string{"a": "b", "b": "ollama-cloud"},
	}, routing.WithRegistry(reg))

	entries, trace, err := r.ResolveChainFor("a/glm-5.3", provider.Capabilities{})
	if err != nil {
		t.Fatalf("ResolveChainFor: %v", err)
	}
	if len(entries) != 1 || entries[0].Model != "b/glm-5.3" {
		t.Fatalf("entries = %+v, want the one-hop target b/glm-5.3", entries)
	}
	transitions := 0
	for _, ev := range trace.Events() {
		if ev.Type == routing.EventTagAlias {
			transitions++
			if ev.To != "b/glm-5.3" {
				t.Errorf("tag_alias to = %q, want one hop to b/glm-5.3", ev.To)
			}
		}
	}
	if transitions != 1 {
		t.Errorf("tag_alias transitions = %d, want exactly 1 (no chaining)", transitions)
	}
}

// The policy lookup follows the same two shifts resolveWithTrace applies
// (marker strip, then alias family): a caller that MUST resolve per landed
// model — the compatibility policy — reaches the answer the router routes
// on. An additional provider name therefore resolves before the alias hop,
// so the request's policy comes from the main-prefix row.
func TestRouter_AliasTargetResolvesAdditionalName(t *testing.T) {
	reg := provider.NewLiveRegistry()
	reg.Register(&stubProvider{id: "p1"})
	r := routing.NewRouter(routing.Config{
		Aliases:    map[string]string{"claude-*": "ollama-cloud/glm-5.3"},
		TagAliases: map[string]string{"ax": "ollama-cloud"},
	}, routing.WithRegistry(reg))

	got, ok := r.AliasTarget("ax/glm-5.3")
	if !ok || got != "ollama-cloud/glm-5.3" {
		t.Fatalf("AliasTarget(ax/glm-5.3) = (%q, %v), want (ollama-cloud/glm-5.3, true)", got, ok)
	}
	// The main spelling has no row-resolving shift: the no-match answer
	// (the caller keeps the name it typed).
	if got, ok := r.AliasTarget("ollama-cloud/glm-5.3"); ok || got != "" {
		t.Errorf("AliasTarget(main) = (%q, %v), want (\"\", false)", got, ok)
	}
}
