// The session/CSRF cookies' Secure flag and the __Host- prefix follow the
// TLS ARRIVAL — which is the PROXY's transport state, not the browser's:
// behind a TLS-terminating proxy (the documented deployment), every login
// otherwise issues a plain, non-Secure id cookie and the admin session is
// replayable over plain HTTP. When the immediate peer is a configured
// trusted proxy announcing https via X-Forwarded-Proto, the login must set
// Secure (and the __Host- prefix).
package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHandleLogin_SecureCookieBehindTrustedProxy(t *testing.T) {
	sm := throttledSM(t)
	nets, err := ParseTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	sm2 := NewSessionManager(sm.st, []byte("test-master-key-0123456789abcdef"), nil, WithTrustedProxies(nets))

	req := httptest.NewRequest(http.MethodPost, "/api/admin/login",
		strings.NewReader(`{"username":"operator","password":"correct horse battery staple"}`))
	req.RemoteAddr = "10.9.9.9:5555"
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "proxy.example.com")
	w := httptest.NewRecorder()
	sm2.HandleLogin(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	cookies := w.Result().Cookies()
	var sawSecureID, sawSecureCSRF bool
	for _, c := range cookies {
		switch c.Name {
		case "__Host-id":
			sawSecureID = c.Secure
		case "csrf":
			// The CSRF cookie keeps its generic name (the random half is
			// JS-readable by design); only its Secure flag follows TLS.
			sawSecureCSRF = c.Secure
		case "id":
			t.Errorf("plain session cookie issued behind a TLS-announcing trusted proxy")
		}
	}
	if !sawSecureID || !sawSecureCSRF {
		t.Fatalf("no Secure cookies behind the trusted proxy: %v", cookies)
	}
	// An UNTRUSTED peer's forwarded headers change nothing.
	req = httptest.NewRequest(http.MethodPost, "/api/admin/login",
		strings.NewReader(`{"username":"operator","password":"correct horse battery staple"}`))
	req.RemoteAddr = "198.51.100.7:5555"
	req.Header.Set("X-Forwarded-Proto", "https")
	w = httptest.NewRecorder()
	sm2.HandleLogin(w, req)
	for _, c := range w.Result().Cookies() {
		if c.Name == "id" || c.Name == "csrf" {
			if c.Secure {
				t.Errorf("cookie %q marked Secure for an untrusted peer's forwarded header", c.Name)
			}
		} else if strings.HasPrefix(c.Name, "__Host-") {
			t.Errorf("__Host- cookie %q for an untrusted peer's forwarded header", c.Name)
		}
	}
	_ = time.Now
}
