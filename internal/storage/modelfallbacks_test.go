package storage

import (
	"context"
	"testing"
)

// Spec: operator-defined per-model fallbacks. One source model names an
// ordered list of target models served by OTHER providers; the relation is
// one-way, a put replaces the source's whole list atomically, and an empty
// put clears it.

// seedModelFallbackFixture stores one source model on the seeded codex-1
// account and three candidate targets on a second account.
func seedModelFallbackFixture(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO providers (id, type, name) VALUES ('p2', 'codex', 'p2')`); err != nil {
		t.Fatalf("seed p2: %v", err)
	}
	for _, m := range []Model{
		{ID: "src", ProviderID: "codex-1", Name: "src"},
		{ID: "b-one", ProviderID: "p2", Name: "b-one"},
		{ID: "b-two", ProviderID: "p2", Name: "b-two"},
		{ID: "b-three", ProviderID: "p2", Name: "b-three"},
	} {
		if err := s.PutModel(context.Background(), m); err != nil {
			t.Fatalf("seed model %s: %v", m.ID, err)
		}
	}
}

func TestModelFallbacks_RoundTripPreservesOrder(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	seedModelFallbackFixture(t, s)

	if err := s.PutModelFallbacks(ctx, "src", []string{"b-two", "b-one", "b-three"}); err != nil {
		t.Fatalf("PutModelFallbacks: %v", err)
	}
	got, err := s.GetModelFallbacks(ctx, "src")
	if err != nil {
		t.Fatalf("GetModelFallbacks: %v", err)
	}
	want := []string{"b-two", "b-one", "b-three"}
	if len(got) != len(want) {
		t.Fatalf("targets = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("targets[%d] = %q, want %q (order must survive the round trip)", i, got[i], want[i])
		}
	}
}

func TestModelFallbacks_PutReplacesTheWholeList(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	seedModelFallbackFixture(t, s)

	if err := s.PutModelFallbacks(ctx, "src", []string{"b-one", "b-two"}); err != nil {
		t.Fatalf("PutModelFallbacks (first): %v", err)
	}
	if err := s.PutModelFallbacks(ctx, "src", []string{"b-three"}); err != nil {
		t.Fatalf("PutModelFallbacks (replace): %v", err)
	}
	got, err := s.GetModelFallbacks(ctx, "src")
	if err != nil {
		t.Fatalf("GetModelFallbacks: %v", err)
	}
	if len(got) != 1 || got[0] != "b-three" {
		t.Errorf("targets = %v, want [b-three] (a put replaces, never appends)", got)
	}
}

func TestModelFallbacks_DirectionIsOneWay(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	seedModelFallbackFixture(t, s)

	if err := s.PutModelFallbacks(ctx, "src", []string{"b-one"}); err != nil {
		t.Fatalf("PutModelFallbacks: %v", err)
	}
	got, err := s.GetModelFallbacks(ctx, "b-one")
	if err != nil {
		t.Fatalf("GetModelFallbacks(b-one): %v", err)
	}
	if len(got) != 0 {
		t.Errorf("b-one targets = %v, want empty (A→B does not imply B→A)", got)
	}
}

func TestModelFallbacks_EmptyPutClearsTheList(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	seedModelFallbackFixture(t, s)

	if err := s.PutModelFallbacks(ctx, "src", []string{"b-one", "b-two"}); err != nil {
		t.Fatalf("PutModelFallbacks: %v", err)
	}
	if err := s.PutModelFallbacks(ctx, "src", nil); err != nil {
		t.Fatalf("PutModelFallbacks(nil): %v", err)
	}
	got, err := s.GetModelFallbacks(ctx, "src")
	if err != nil {
		t.Fatalf("GetModelFallbacks: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("targets = %v, want empty after an empty put", got)
	}
}

func TestListModelFallbacks_GroupsBySourceInOrder(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()
	seedModelFallbackFixture(t, s)

	if err := s.PutModelFallbacks(ctx, "src", []string{"b-two", "b-one"}); err != nil {
		t.Fatalf("PutModelFallbacks(src): %v", err)
	}
	if err := s.PutModelFallbacks(ctx, "b-one", []string{"b-three"}); err != nil {
		t.Fatalf("PutModelFallbacks(b-one): %v", err)
	}
	groups, err := s.ListModelFallbacks(ctx)
	if err != nil {
		t.Fatalf("ListModelFallbacks: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("groups = %+v, want 2", groups)
	}
	if groups[0].Source != "b-one" || len(groups[0].Targets) != 1 || groups[0].Targets[0] != "b-three" {
		t.Errorf("groups[0] = %+v, want b-one → [b-three]", groups[0])
	}
	if groups[1].Source != "src" || len(groups[1].Targets) != 2 ||
		groups[1].Targets[0] != "b-two" || groups[1].Targets[1] != "b-one" {
		t.Errorf("groups[1] = %+v, want src → [b-two b-one]", groups[1])
	}
}
