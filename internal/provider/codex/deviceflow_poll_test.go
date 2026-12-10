package codex

// Poll's hard deadline is a deny path no test exercised: a device login left
// past its cap must fail, never fall through to another issuer round trip.

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestDeviceSessionPoll_TimesOutAtDeadline(t *testing.T) {
	s := &DeviceSession{deadline: time.Now().Add(-time.Second)}
	approved, _, err := s.Poll(context.Background())
	if approved {
		t.Error("Poll past the deadline must not report approval")
	}
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Poll past the deadline = %v, want a timeout error", err)
	}
}
