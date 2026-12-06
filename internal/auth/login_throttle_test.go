// Admin login throttling: one Argon2id verify per request with no counter
// lets an attacker reach /api/admin/login indefinitely (the compose file
// publishes 8080 on all interfaces). Failed attempts are counted per
// source; past the cap the endpoint rejects uniformly for the window —
// slowing the guessing down, not locking out a specific account.
package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/storage"
)

func throttledSM(t *testing.T) *SessionManager {
	t.Helper()
	st := newTestStore(t)
	t.Cleanup(func() { _ = st.Close() })
	hash, herr := storage.NewArgon2Hasher().Hash("correct horse battery staple")
	if herr != nil {
		t.Fatal(herr)
	}
	if err := st.CreateAdmin(t.Context(), "a1", "operator", hash); err != nil {
		t.Fatal(err)
	}
	return NewSessionManager(st, []byte("test-master-key-0123456789abcdef"), nil)
}

func loginPost(sm *SessionManager, username, password string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/admin/login",
		strings.NewReader(`{"username":"`+username+`","password":"`+password+`"}`))
	req.RemoteAddr = "203.0.113.9:4444"
	w := httptest.NewRecorder()
	sm.HandleLogin(w, req)
	return w
}

func TestHandleLogin_ThrottlesRepeatedFailures(t *testing.T) {
	sm := throttledSM(t)
	for i := 0; i < loginAttemptCap; i++ {
		if w := loginPost(sm, "operator", "wrong-pass"); w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, want 401", i, w.Code)
		}
	}
	w := loginPost(sm, "operator", "wrong-pass")
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status after the cap = %d, want 429", w.Code)
	}
	// A CORRECT pair is throttled too — the throttle keys on the failure
	// counter, and a uniform response never reveals state.
	w = loginPost(sm, "operator", "correct horse battery staple")
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status after the cap (correct password) = %d, want 429", w.Code)
	}
}

func TestHandleLogin_ThrottleExpires(t *testing.T) {
	sm := throttledSM(t)
	now := time.Now()
	sm.throttle.nowFn = func() time.Time { return now }
	for i := 0; i < loginAttemptCap; i++ {
		if w := loginPost(sm, "nobody", "x"); w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, want 401", i, w.Code)
		}
	}
	now = now.Add(loginThrottleWindow + time.Minute)
	if w := loginPost(sm, "nobody", "x"); w.Code != http.StatusUnauthorized {
		t.Fatalf("after the window: status = %d, want 401 (never 429)", w.Code)
	}
	_ = storage.ErrNotFound
}
