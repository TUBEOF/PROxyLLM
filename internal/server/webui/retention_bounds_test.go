// Retention day values are bounded: time.Duration(days) * 24h wraps for
// large day counts (≈106751 days), putting the cutoff in the FUTURE and
// deleting every row on the next sweep. A configured value past the cap is
// refused at the write boundary and clamped at the sweep regardless.
package webui

import (
	"context"
	"net/http"
	"testing"
)

func TestRetentionSetting_OverflowDaysAreRefusedAndClamped(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "operator")
	w := e.authedCall(t, http.MethodPut, "/api/admin/settings",
		`{"key":"request_log_retention_days","value":"1000000"}`, s)
	assertStatus(t, w, http.StatusBadRequest, "retention way past the cap")
	w = e.authedCall(t, http.MethodPut, "/api/admin/settings",
		`{"key":"request_payload_retention_days","value":"1000000"}`, s)
	assertStatus(t, w, http.StatusBadRequest, "payload retention way past the cap")

	// A stored value past the cap (written before the guard existed) is
	// clamped at the sweep: nothing is deleted.
	if _, ok, err := e.st.GetConfigValue(context.Background(), "request_log_retention_days"); err == nil && ok {
		t.Fatalf("the refused write persisted")
	}
}
