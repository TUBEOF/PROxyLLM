// `Get` is model discovery: a keyless account (API key empty — the console
// allows the save) must not send `Authorization: Bearer ` with an empty
// bearer; a self-hosted endpoint that rejects the empty scheme answers 401
// and the sync fails for every keyless account. The chat path already
// skips the header (see Client.postHeader).
package httpx

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/tubeof/proxyllm/internal/httpguard"
)

func TestGet_EmptyAPIKeySendsNoAuthorization(t *testing.T) {
	var mu sync.Mutex
	var auth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer upstream.Close()

	c := &Client{BaseURL: upstream.URL, APIKey: "", ErrorShape: ErrorOpenAI,
		HTTP: httpguard.NewClient(0)}
	if _, err := c.Get(t.Context(), "/models"); err != nil {
		t.Fatalf("Get: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if auth != "" {
		t.Errorf("empty-key discovery sent Authorization %q, want no header", auth)
	}
}
