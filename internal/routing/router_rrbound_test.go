package routing

import (
	"math"
	"sync/atomic"
	"testing"
)

// The per-rule round-robin counter is a uint64: a rule served MaxUint64+1
// times keeps a valid offset only because the counter wraps through the mod
// bound. A mutant that drops the mod panics the resolve (a uint64→int of a
// near-MaxUint64 value goes negative and the slice rotation indexes out of
// range). This test pins the bound: a dropped mod is exactly the defect the
// huge-counter scenario covers.
func TestRoundRobin_HugeCounterStaysInBounds(t *testing.T) {
	r := NewRouter(Config{}) // rotate() only needs the counter map
	entries := []string{"a", "b", "c"}
	// Seed the rule's counter at a value whose uint64→int conversion is
	// negative on every platform: any use without the mod bound panics.
	r.rrCounters.Store("rr-bound", func() any {
		c := new(atomic.Uint64)
		c.Store(math.MaxUint64 - 1)
		return c
	}())

	permutation := map[string]bool{"a": true, "b": true, "c": true}
	for range 9 {
		got := r.rotate(Rule{ID: "rr-bound"}, entries, &Trace{})
		if len(got) != 3 || !permutation[got[0]] || !permutation[got[1]] || !permutation[got[2]] {
			t.Fatalf("rotation across the uint64 wrap = %v, want a permutation of %v", got, entries)
		}
	}
}
