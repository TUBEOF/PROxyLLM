package webui

// Logs cursor feed tests.

import (
	"context"
	"net/http"
	"testing"

	"github.com/tubeof/proxyllm/internal/storage"
)

// TestLogs_AfterCursorFeed: the live-update cursor — after=<id>
// returns only NEWER rows (newest-first), total omitted; a bad cursor is
// a 400.
func TestLogs_AfterCursorFeed(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	for i := 0; i < 3; i++ {
		if _, err := e.st.InsertRequestLog(context.Background(), testLogRow(i)); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	var res struct {
		Logs []logDTO `json:"logs"`
	}
	w := e.authedCall(t, http.MethodGet, "/api/admin/logs?after=1", "", s)
	assertStatus(t, w, http.StatusOK, "after cursor")
	decodeJSON(t, w, &res)
	if len(res.Logs) != 2 || res.Logs[0].ID != 3 || res.Logs[1].ID != 2 {
		t.Fatalf("after=1 logs = %+v, want ids 3,2", res.Logs)
	}

	w = e.authedCall(t, http.MethodGet, "/api/admin/logs?after=abc", "", s)
	assertStatus(t, w, http.StatusBadRequest, "bad cursor")
}

// testLogRow builds one insertable log row (id auto-increments in order).
func testLogRow(i int) storage.RequestLog {
	return storage.RequestLog{
		Timestamp: int64(1000 + i), Status: 200, Model: "m", ProviderID: "p1",
	}
}
