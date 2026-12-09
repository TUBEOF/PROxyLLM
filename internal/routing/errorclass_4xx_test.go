// Unknown 4xx statuses are the request's fault or the operator's
// misconfiguration (413 body too large, 405 wrong method, 431 headers too
// large) — an account-level server ERROR they are not, and they must not
// count toward the breaker: three oversized images would cool down the
// account for every model on it.
package routing_test

import (
	"testing"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
)

func TestClassifyError_Unknown4xxIsClientErrorNotServerFailure(t *testing.T) {
	for _, status := range []int{405, 406, 409, 411, 413, 414, 415, 431} {
		c := routing.ClassifyError(&provider.UpstreamError{
			HTTPStatus: status, Message: "odd but the request's fault"},
			routing.PreStream)
		if c.Class != routing.ClassClientError || c.Action != routing.ActionTerminal {
			t.Errorf("status %d = %q/%q, want client_error/terminal", status, c.Class, c.Action)
		}
		if routing.HealthCountsTowardHealth(c, status) {
			t.Errorf("status %d counts toward the breaker", status)
		}
	}
}
