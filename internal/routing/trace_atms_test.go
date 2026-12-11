package routing

import (
	"testing"
	"time"
)

// The trace stamps every event with its offset from the trace's own start:
// the first event sits at 0 and later events never move backwards. The
// offset is the stored at_ms a sub-operation row derives its own timestamp
// from (route_trace v10).
func TestTrace_AtMSOffsetsFromTraceStart(t *testing.T) {
	tr := &Trace{}
	tr.Alias("a", "b")
	if evs := tr.Events(); len(evs) != 1 || evs[0].AtMS != 0 {
		t.Fatalf("first event at_ms = %+v, want a single event at 0", evs)
	}
	time.Sleep(2 * time.Millisecond)
	tr.Alias("c", "d")
	evs := tr.Events()
	if len(evs) != 2 {
		t.Fatalf("events = %d, want 2", len(evs))
	}
	if evs[1].AtMS < evs[0].AtMS {
		t.Errorf("at_ms moved backwards: %d < %d", evs[1].AtMS, evs[0].AtMS)
	}
}
