// A body over the size cap is a terminal 413 on every surface — and it
// must still log. Every terminal path writes a request-log row ("every
// terminal path logs"), and the error envelope must match the surface the
// client called (the Anthropic surface speaks Anthropic error shapes; a
// stock OpenAI body would mislead an Anthropic client's error handling).
package httpapi

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/storage"
)

func TestBodyLimit_AnthropicSurfaceErrorsAnthropicShapedAndLogs(t *testing.T) {
	e := newEnv(t)
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/v1/messages", bytes.NewReader(bytes.Repeat([]byte("a"), 33<<20)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.key)
	status, body := e.do(t, req)
	if status != 413 {
		t.Fatalf("status = %d, want 413 (body %s)", status, cut(body))
	}
	// Anthropic error envelope, not the OpenAI one.
	if !strings.Contains(body, `{"type":"error"`) {
		t.Errorf("body is not Anthropic-shaped: %s", cut(body))
	}
	rows, err := e.store.ListRequestLogsAfter(t.Context(), storage.RequestLogFilter{}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("413 wrote no request-log row (terminal path unlogged)")
	}
	if rows[0].Status != 413 {
		t.Errorf("log row status = %d, want 413", rows[0].Status)
	}
}

func cut(s string) string {
	if len(s) > 200 {
		return s[:200]
	}
	return s
}
