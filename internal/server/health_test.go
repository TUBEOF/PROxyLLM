package server

import (
	"io"
	"net/http/httptest"
	"testing"
)

// /healthz answers the store's liveness: 200 with {"status":"ok"} when the
// database answers a ping, 503 with {"status":"unavailable"} when it does
// not — a probe the process supervisor can key on, never an invented 200.
func TestServer_HandleHealth(t *testing.T) {
	cfg := newConfig(t)
	srv, err := New(&cfg, openServerStore(t), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	resp, err := ts.Client().Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(got) != `{"status":"ok"}` {
		t.Errorf("healthy store: %d %q, want 200 {\"status\":\"ok\"}", resp.StatusCode, got)
	}
}

// A store that no longer answers (here: closed under the server) must read
// as unavailable, not as healthy.
func TestServer_HandleHealthUnavailable(t *testing.T) {
	cfg := newConfig(t)
	st := openServerStore(t)
	srv, err := New(&cfg, st, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	resp, err := ts.Client().Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 503 || string(got) != `{"status":"unavailable"}` {
		t.Errorf("dead store: %d %q, want 503 {\"status\":\"unavailable\"}", resp.StatusCode, got)
	}
}
