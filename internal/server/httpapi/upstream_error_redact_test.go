// Upstream error text is echoed to the client and persisted in
// request_logs.error_redacted (storage/requestlogs.go names it the only
// error text reaching the table). It must pass the redactor — the streaming
// path already does — because an upstream 400/500 body is arbitrary data
// that may echo the proxy's own bearer key or hold key-shaped strings.
package httpapi

import (
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/provider"
)

func TestUpstreamErrorFields_RedactedMessage(t *testing.T) {
	const secret = "Bearer sk-abcdefghijklmnopqrstuvwx"
	err := &provider.UpstreamError{Type: "invalid_request_error", Message: "upstream said: " + secret}
	typ, msg := upstreamErrorFields(err)
	if typ != "invalid_request_error" {
		t.Errorf("type = %q, want upstream type", typ)
	}
	if strings.Contains(msg, "sk-abcdefghijklmnopqrstuvwx") {
		t.Errorf("message leaks the secret: %q", msg)
	}
	if !strings.Contains(msg, "REDACTED") {
		t.Errorf("message = %q, want a redaction marker", msg)
	}
}
