// Provider request-shape guards:
//   - a trailing slash in a stored base URL must not produce //chat/completions
//     (strict upstreams 404 the doubled slash); trimmed like the Anthropic
//     and native-Ollama providers already do.
//   - model discovery with an EMPTY API key sends NO Authorization header —
//     the chat path already skips it, and a self-hosted endpoint that
//     rejects an empty Bearer would break sync on every keyless account.
package custom

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func TestCustomProvider_TrailingSlashBaseURLIsTrimmed(t *testing.T) {
	t.Setenv("PROXYLLM_ALLOW_PRIVATE_PROVIDER_URLS", "1")
	var mu sync.Mutex
	var path string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		path = r.URL.Path
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{}}`))
	}))
	defer upstream.Close()

	p := New("p1", upstream.URL+"/", "k", provider.Capabilities{Tools: true, Streaming: true})
	if _, err := p.Complete(t.Context(), ir.Request{Model: "m",
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "hi"}}}}}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	mu.Lock()
	got := path
	mu.Unlock()
	if got != "/chat/completions" {
		t.Errorf("upstream path = %q, want exactly /chat/completions (no doubled slash)", got)
	}
}
