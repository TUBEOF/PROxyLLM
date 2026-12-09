// The redacting log handler must not let `error`-typed attributes through
// unredacted: slog renders them with their full Error() text, and roughly
// every "error", err call site in the codebase passes kind-Any values. The
// rule is "every log call goes through redact" — an error value from an
// upstream may embed bearer keys, request URLs or large bodies.
package observability

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestRedactingHandler_ErrorAttrIsMasked(t *testing.T) {
	var buf bytes.Buffer
	inner := slog.NewJSONHandler(&buf, nil)
	log := slog.New(NewRedactingHandler(inner, NewRedactor()))
	log.Warn("model sync: upstream list unavailable", "provider_id", "acc-sim",
		"error", errors.New("upstream said: Bearer sk-abcdefghijklmnopqrstuvwx"))
	out := buf.String()
	if strings.Contains(out, "sk-abcdefghijklmnopqrstuvwx") {
		t.Errorf("error attribute leaks: %s", out)
	}
	if !strings.Contains(out, "REDACTED") {
		t.Errorf("output carries no redaction marker: %s", out)
	}
}
