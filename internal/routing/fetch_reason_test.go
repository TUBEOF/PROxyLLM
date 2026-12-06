// The image-fetch failure reason reaches route_trace (persisted, shown on
// the Logs page). A client-supplied image URL — a signed one carries a
// credential in its query string — must not ride it: only the failure class
// (guard reason / "fetch failed") does.
package routing_test

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/httpguard"
	"github.com/tubeof/proxyllm/internal/routing"
)

func TestFetchReason_NeverCarriesTheURL(t *testing.T) {
	const signed = "https://bucket.example/img.png?X-Amz-Signature=abcdef"
	guardErr := &httpguard.GuardError{Location: signed, Reason: "link-local"}
	if got := routing.FetchReason(guardErr); got != "link-local" {
		t.Errorf("guard reason = %q, want the class only", got)
	}
	uerr := &url.Error{Op: "Get", URL: signed, Err: errors.New("connection refused")}
	if got := routing.FetchReason(uerr); strings.Contains(got, signed) || strings.Contains(got, "Sign") {
		t.Errorf("url error reason carries the URL: %q", got)
	}
	if got := routing.FetchReason(uerr); got == "" {
		t.Error("url error reason empty")
	}
	plain := fmt.Errorf("image exceeds 10485760 bytes")
	if got := routing.FetchReason(plain); got == "" || len(got) > 200 {
		t.Errorf("plain reason = %q, want the bounded text", got)
	}
}
