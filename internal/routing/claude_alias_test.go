package routing

// Claude-compatible generated aliases (ADR-023): deterministic, readable,
// collision-free, explicitly outranked by operator aliases and routable
// through the normal alias path.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

type claudeStubProvider struct{ id string }

func (s *claudeStubProvider) ID() string                          { return s.id }
func (s *claudeStubProvider) Capabilities() provider.Capabilities { return provider.Capabilities{} }
func (s *claudeStubProvider) RefreshCredentials(context.Context) error {
	return nil
}
func (s *claudeStubProvider) Complete(context.Context, ir.Request) (ir.Response, error) {
	return ir.Response{}, errors.New("stub")
}
func (s *claudeStubProvider) Stream(context.Context, ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return nil, func() {}, errors.New("stub")
}

type claudeTypedCredStub struct {
	claudeStubProvider
	typ          string
	credentialed bool
}

func (s *claudeTypedCredStub) Type() string        { return s.typ }
func (s *claudeTypedCredStub) HasCredential() bool { return s.credentialed }

func TestGeneratedClaudeAliases_SchemeAndDeterminism(t *testing.T) {
	models := []string{"ollamacloud/glm-5.3", "sim/short", "vision model"}
	got := GeneratedClaudeAliases(models, nil)
	want := map[string]string{
		"claude-ollamacloud-glm-5-3": "ollamacloud/glm-5.3",
		"claude-sim-short":           "sim/short",
		"claude-vision-model":        "vision model",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("generated = %v, want %v", got, want)
	}
	// Row order must not change the answer.
	reversed := []string{"vision model", "sim/short", "ollamacloud/glm-5.3"}
	if again := GeneratedClaudeAliases(reversed, nil); !reflect.DeepEqual(again, want) {
		t.Fatalf("order changed the generated map: %v", again)
	}
	for alias := range got {
		if !ClaudeCompatibleID(alias) {
			t.Errorf("generated alias %q is not Claude-compatible", alias)
		}
	}
}

func TestGeneratedClaudeAliases_ExplicitAliasWins(t *testing.T) {
	// A Claude-compatible exact alias already names the model: no generated
	// duplicate. A non-Claude alias and a wildcard pattern do not suppress
	// generation.
	aliases := map[string]string{
		"claude-fast":  "sim/short",
		"fast":         "sim/other",
		"claude-*":     "sim/wild",
		"claude-named": "sim/third",
	}
	got := GeneratedClaudeAliases([]string{"sim/short", "sim/other", "sim/wild", "sim/third"}, aliases)
	if _, ok := got["claude-sim-short"]; ok {
		t.Errorf("sim/short has a Claude-compatible explicit alias but still got a generated alias: %v", got)
	}
	if _, ok := got["claude-sim-third"]; ok {
		t.Errorf("sim/third has a Claude-compatible explicit alias but still got a generated alias: %v", got)
	}
	if got["claude-sim-other"] != "sim/other" {
		t.Errorf("non-Claude explicit alias suppressed generation for sim/other: %v", got)
	}
	if got["claude-sim-wild"] != "sim/wild" {
		t.Errorf("wildcard alias suppressed generation for sim/wild: %v", got)
	}
}

func TestGeneratedClaudeAliases_Collisions(t *testing.T) {
	// Distinct model IDs whose slugs collide, an existing model row ID and
	// an exact alias key all force the deterministic hash suffix.
	aliases := map[string]string{"claude-real": "not/a/model"}
	models := []string{"real", "claude-real", "a-b", "a/b", "a_b", "other/model"}
	got := GeneratedClaudeAliases(models, aliases)

	// Every eligible model has exactly one alias and no alias equals a
	// reserved name (model row or exact alias key).
	seen := map[string]string{}
	for alias, target := range got {
		if prev, ok := seen[alias]; ok {
			t.Fatalf("alias %q mapped to both %q and %q", alias, prev, target)
		}
		seen[alias] = target
		for _, id := range models {
			if alias == id {
				t.Errorf("generated alias %q shadows model row %q", alias, id)
			}
		}
		if _, ok := aliases[alias]; ok {
			t.Errorf("generated alias %q shadows exact alias key", alias)
		}
	}
	for _, id := range models {
		found := false
		for _, target := range got {
			if target == id {
				found = true
			}
		}
		if !found {
			t.Errorf("model %q has no generated alias: %v", id, got)
		}
	}
	if got["claude-a-b"] == "" {
		// One of the three slug peers keeps the unsuffixed base.
		t.Fatalf("none of the colliding slugs kept the base name: %v", got)
	}
	// Every colliding alias carries a deterministic hex suffix derived from
	// the model ID, and the same input yields the same map.
	if again := GeneratedClaudeAliases([]string{"a_b", "a/b", "real", "claude-real", "a-b", "other/model"}, aliases); !reflect.DeepEqual(got, again) {
		t.Fatalf("collision assignment is not deterministic: %v vs %v", got, again)
	}
	for alias, target := range got {
		base := "claude-" + claudeAliasSlug(target)
		if alias != base && !strings.HasPrefix(alias, base+"-") {
			t.Errorf("alias %q for %q is neither the base %q nor suffixed", alias, target, base)
		}
	}
	if got["claude-real-"+shortHash("real")] != "real" {
		t.Errorf("real alias = %q, want suffixed form for the model-row collision", got["claude-real"])
	}
}

func shortHash(s string) string {
	// Mirrors the documented first 8 hex characters of SHA-256(id).
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:8]
}

func TestRouter_GeneratedAliasPrecedence(t *testing.T) {
	r := NewRouter(Config{
		Aliases: map[string]string{
			"claude-pinned": "target-a",
			"claude-*":      "wild-target",
		},
	})
	r.SetClaudeModels([]string{"pinned", "sim/short", "other/model"})

	cases := []struct {
		model, want string
	}{
		{"claude-pinned", "target-a"},     // explicit exact alias wins
		{"claude-sim-short", "sim/short"}, // generated exact beats wildcard
		{"claude-sonnet-4-6", "wild-target"},
	}
	for _, tc := range cases {
		got, ok := r.AliasTarget(tc.model)
		if !ok || got != tc.want {
			t.Errorf("AliasTarget(%q) = %q, %v; want %q, true", tc.model, got, ok, tc.want)
		}
		if routed := r.RoutedModel(tc.model); routed != tc.want {
			t.Errorf("RoutedModel(%q) = %q, want %q", tc.model, routed, tc.want)
		}
	}
	// The generated alias for the model whose base collided with the
	// explicit exact alias is suffixed, not the explicit key itself.
	generated := r.GeneratedClaudeAliases()
	if _, ok := generated["claude-pinned"]; ok {
		t.Errorf("generated map shadowed the exact alias key: %v", generated)
	}
	if target, ok := generated["claude-pinned-"+shortHash("pinned")]; !ok || target != "pinned" {
		t.Errorf("generated alias for pinned = %v, want suffixed form", generated)
	}
}

func TestRouter_SetAliasesAndModelsLive(t *testing.T) {
	r := NewRouter(Config{})
	r.SetClaudeModels([]string{"sim/short"})
	if got, ok := r.AliasTarget("claude-sim-short"); !ok || got != "sim/short" {
		t.Fatalf("generated alias missing after SetClaudeModels: %q %v", got, ok)
	}
	// An explicit Claude-compatible alias wins and replaces the generated one.
	r.SetAliases(map[string]string{"claude-custom": "sim/short"})
	if got, ok := r.AliasTarget("claude-custom"); !ok || got != "sim/short" {
		t.Fatalf("explicit alias not resolved: %q %v", got, ok)
	}
	if _, ok := r.AliasTarget("claude-sim-short"); ok {
		t.Error("generated alias survived after an explicit Claude alias claimed the model")
	}
	// Removing the explicit alias restores generation.
	r.SetAliases(nil)
	if got, ok := r.AliasTarget("claude-sim-short"); !ok || got != "sim/short" {
		t.Fatalf("generated alias not restored: %q %v", got, ok)
	}
	// Model removal removes the generated alias; addition creates one.
	r.SetClaudeModels([]string{"sim/other"})
	if _, ok := r.AliasTarget("claude-sim-short"); ok {
		t.Error("generated alias survived model removal")
	}
	if got, ok := r.AliasTarget("claude-sim-other"); !ok || got != "sim/other" {
		t.Errorf("generated alias for added model missing: %q %v", got, ok)
	}
}

func TestRouter_ModelRoutable(t *testing.T) {
	reg := provider.NewRegistry()
	reg.Register(&claudeStubProvider{id: "mock-main"})
	reg.Register(&claudeTypedCredStub{claudeStubProvider: claudeStubProvider{id: "draft"}, typ: "oauth", credentialed: false})
	reg.Register(&claudeTypedCredStub{claudeStubProvider: claudeStubProvider{id: "live"}, typ: "ollama-cloud", credentialed: true})
	reg.Register(&claudeTypedCredStub{claudeStubProvider: claudeStubProvider{id: "draft2"}, typ: "drafttype", credentialed: false})
	r := NewRouter(Config{
		Rules: []Rule{
			{MatchModel: "ruled", Chain: []string{"mock-main"}, Priority: 1, Enabled: true},
			{MatchModel: "overridden", Chain: []string{"missing"}, Priority: 1, Enabled: true},
			{MatchModel: "draft-rule", Chain: []string{"draft"}, Priority: 1, Enabled: true},
			{MatchModel: "type-rule", Chain: []string{"ollama-cloud"}, Priority: 1, Enabled: true},
			{MatchModel: "draft-type-rule", Chain: []string{"drafttype"}, Priority: 1, Enabled: true},
		},
	}, WithRegistry(reg))
	if !r.ModelRoutable("any", "mock-main") {
		t.Error("row on a registered provider should be routable")
	}
	if !r.ModelRoutable("ruled", "unregistered") {
		t.Error("model with an enabled matching rule should be routable")
	}
	// A matching rule wins over the row's own provider: the rule's broken
	// chain is what the resolver would attempt, even though the row provider
	// is registered.
	if r.ModelRoutable("overridden", "mock-main") {
		t.Error("row provider leaked through a matching rule with an unregistered chain")
	}
	// Credentialless exact accounts and credentialless type expansions fail,
	// while a type with a credentialed account succeeds.
	if r.ModelRoutable("draft-rule", "mock-main") {
		t.Error("rule naming a credentialless account must not be routable")
	}
	if r.ModelRoutable("draft2-row", "draft") {
		t.Error("implicit row provider without a credential must not be routable")
	}
	if !r.ModelRoutable("type-rule", "") {
		t.Error("rule naming a type with a credentialed account should be routable")
	}
	if r.ModelRoutable("draft-type-rule", "mock-main") {
		t.Error("rule naming a type with only credentialless accounts must not be routable")
	}
	if r.ModelRoutable("ghost", "unregistered") {
		t.Error("model without a registered provider or matching rule must not be routable")
	}
}

func TestRouter_GeneratedAliasKeyScope(t *testing.T) {
	reg := provider.NewRegistry()
	reg.Register(&claudeStubProvider{id: "p1"})
	r := NewRouter(Config{
		Rules: []Rule{{MatchModel: "sim/short", Chain: []string{"p1"}, Priority: 1, Enabled: true}},
		KeyScopes: map[string][]string{
			"claude-key": {"claude-*"},
			"other-key":  {"other-*"},
		},
	}, WithRegistry(reg))
	r.SetClaudeModels([]string{"sim/short"})

	entries, _, err := r.ResolveChainFor("claude-sim-short", provider.Capabilities{}, WithKeyID("claude-key"))
	if err != nil || len(entries) != 1 || entries[0].Model != "sim/short" {
		t.Fatalf("key scoped to claude-* should route the generated alias: entries=%+v err=%v", entries, err)
	}
	if _, _, err := r.ResolveChainFor("claude-sim-short", provider.Capabilities{}, WithKeyID("other-key")); err == nil {
		t.Fatal("key scoped to other-* must not match a generated claude-* alias")
	}
}
