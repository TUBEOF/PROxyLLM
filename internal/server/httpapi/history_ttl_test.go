// History entries expire: an id older than the TTL is gone (the documented
// "not available" 404), regardless of the entry bound.
package httpapi

import (
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func TestResponseHistory_TTLSweepsExpiredEntries(t *testing.T) {
	h := newResponseHistory(4)
	h.owner = true
	h.ttl = 60
	now := int64(1_000_000)
	h.nowFn = func() int64 { return now }

	h.putConv("k\x00resp_a", []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "hi"}}}}, "conv:1")
	if _, ok := h.get("k\x00resp_a"); !ok {
		t.Fatal("fresh entry missing")
	}
	now += 61
	if _, ok := h.get("k\x00resp_a"); ok {
		t.Fatal("expired entry still returned")
	}
	if k := h.convKeyOf("k\x00resp_a"); k != "" {
		t.Fatalf("expired entry still serves a conversation key: %q", k)
	}
}
