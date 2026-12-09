// A failed request-log insert must not spend the downstream writes: the
// insert error is swallowed (the response is already streamed), and child
// rows and payloads keyed by parent id 0 would be rows nothing can display
// (the FK guards the database, but the child insert still runs and fails)
// — the dependent writes are skipped and the skip is observable.
package httpapi

import (
	"net/http/httptest"
	"testing"

	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func TestWriteRequestLog_FailedInsertWritesNoOrphans(t *testing.T) {
	e := newEnv(t)
	tr := &routing.Trace{}
	tr.Failover("prov-a", "prov-b", "test reason")
	tf := routeTrace(tr)

	a := e.handler.a
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r2 := a.beginRequest(r, "openai", []byte{}, ir.Request{})
	ctx := r2.Context()

	// A store whose write path is gone (a busy/locked/full-disk insert at
	// request time behaves the same: the insert fails, the response is
	// already out) — the dependent writes must be skipped.
	_ = e.store.Close()

	before := logInsertFailures.Load()
	a.writeRequestLog(ctx, "k", "m", "", 413, 0, nil, tf, "err")
	WaitForPendingCaptures(1e9)
	if logInsertFailures.Load() <= before {
		t.Fatalf("failed insert not observable (%d)", logInsertFailures.Load())
	}
}
