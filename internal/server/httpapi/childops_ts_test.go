package httpapi

import (
	"testing"
)

// A sub-operation row carries the moment its event happened (at_ms offset
// from the request's start), not the moment the parent row was written.
func TestChildOps_TSFromAtMS(t *testing.T) {
	trace := []byte(`{"version":10,"events":[
		{"type":"attempt","provider_id":"p1","model":"m","at_ms":0},
		{"type":"emulated_tool","to":"web_fetch","provider_id":"acct1","reason":"fetched it","at_ms":300}
	]}`)
	// A 2s request whose row was written at 3000 started at 2998; the web
	// tool ran 300ms in — 0.7s from its event, 2.7s from the write time.
	ops := ChildOpsFromTrace(trace, 3000, 2000)
	if len(ops) != 1 {
		t.Fatalf("ops = %d, want 1", len(ops))
	}
	if ops[0].TS != 2998 {
		t.Errorf("child TS = %d, want 2998 (request start + event offset), not the write time", ops[0].TS)
	}
}

// A mid-request sub-operation sits on the row between the request's start
// and its write time — never pushed to the end.
func TestChildOps_TSMidRequest(t *testing.T) {
	trace := []byte(`{"version":10,"events":[
		{"type":"failed","provider_id":"p1","class":"transport","reason":"boom"},
		{"type":"failover","from":"p1","to":"p2","reason":"chain failover","at_ms":2500}
	]}`)
	// A 4s request written at 3000 started at 2996; the failover 2.5s in.
	ops := ChildOpsFromTrace(trace, 3000, 4000)
	if len(ops) != 1 {
		t.Fatalf("ops = %d, want 1", len(ops))
	}
	if ops[0].TS != 2998 {
		t.Errorf("child TS = %d, want 2998 (start 2996 + 2.5s)", ops[0].TS)
	}
}

// A v9 row (no at_ms on its events) keeps the old behavior: the child row's
// time is the parent's write time.
func TestChildOps_OldRowKeepsWriteTime(t *testing.T) {
	trace := []byte(`{"version":9,"events":[
		{"type":"failed","provider_id":"p1","class":"transport","reason":"boom"},
		{"type":"failover","from":"p1","to":"p2","reason":"chain failover"}
	]}`)
	ops := ChildOpsFromTrace(trace, 2000, 1000)
	if len(ops) != 1 {
		t.Fatalf("ops = %d, want 1", len(ops))
	}
	if ops[0].TS != 2000 {
		t.Errorf("child TS = %d, want the write time 2000 (event carries no offset)", ops[0].TS)
	}
}
