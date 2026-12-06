// ResolveChainFor composes its options: WithKeyID then WithRequestContext
// is the calling convention on every HTTP surface — an overwrite instead of
// a merge would drop the KeyID and, with it, the key-scope gate (currently
// masked only because no production wiring feeds KeyScopes).
package routing_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
)

func TestResolveChain_BothOptionsCarried(t *testing.T) {
	reg := provider.NewLiveRegistry()
	reg.Register(&stubProvider{id: "p1", caps: provider.Capabilities{Streaming: true}})
	r := routing.NewRouter(routing.Config{
		Rules:     []routing.Rule{{MatchModel: "gpt-5", Chain: []string{"p1"}, Priority: 100, Enabled: true}},
		KeyScopes: map[string][]string{"k1": {"claude-*"}},
	}, routing.WithRegistry(reg),
		routing.WithModelLookup(func(_ context.Context, _ string) (string, bool) { return "", false }),
	)
	_, trace, err := r.ResolveChainFor("gpt-5", provider.Capabilities{},
		routing.WithKeyID("k1"), routing.WithRequestContext(t.Context()))
	if err != nil && !errors.Is(err, routing.ErrNoRoute) {
		t.Fatalf("ResolveChainFor: %v", err)
	}
	for _, ev := range trace.Events() {
		if ev.Type == routing.EventRejected && strings.Contains(ev.Reason, "key scope") {
			return // the key's own scope decided — the options merged
		}
	}
	t.Fatalf("key-scope gate never saw the key id: events = %+v", trace.Events())
}
