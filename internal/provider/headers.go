package provider

import (
	"context"
	"net/http"
	"strings"
)

type forwardedHeadersCtxKey struct{}

// HeaderFamily is the upstream protocol family a forwarded client header may
// reach. Headers from one family are never copied to another: an
// anthropic-beta header is meaningful only to an Anthropic endpoint, and an
// openai-beta header only to an OpenAI-family endpoint.
type HeaderFamily int

const (
	// HeaderFamilyAnthropic covers the Messages wire: anthropic-*.
	HeaderFamilyAnthropic HeaderFamily = iota
	// HeaderFamilyOpenAI covers OpenAI-compatible, Codex and Ollama wires:
	// openai-beta and the Stainless SDK metadata headers.
	HeaderFamilyOpenAI
)

// forwardable is the allow-list of client headers one upstream protocol
// family may see. Credentials (Authorization, x-api-key, Cookie), Host and
// hop-by-hop headers are never forwarded.
func forwardable(name string, family HeaderFamily) bool {
	lower := strings.ToLower(name)
	switch family {
	case HeaderFamilyAnthropic:
		return strings.HasPrefix(lower, "anthropic-")
	case HeaderFamilyOpenAI:
		return lower == "openai-beta" || strings.HasPrefix(lower, "x-stainless-")
	}
	return false
}

func forwardableAny(name string) bool {
	return forwardable(name, HeaderFamilyAnthropic) || forwardable(name, HeaderFamilyOpenAI)
}

// WithForwardedHeaders captures the allow-listed client headers in ctx. The
// API handlers call it once per request; each provider HeaderHook selects the
// family it serves when it merges them into its own header set.
func WithForwardedHeaders(ctx context.Context, h http.Header) context.Context {
	var out http.Header
	for name, vals := range h {
		if !forwardableAny(name) {
			continue
		}
		if out == nil {
			out = make(http.Header)
		}
		out[http.CanonicalHeaderKey(name)] = append([]string(nil), vals...)
	}
	if out == nil {
		return ctx
	}
	return context.WithValue(ctx, forwardedHeadersCtxKey{}, out)
}

// ForwardedHeaders returns a copy of the captured headers for one protocol
// family (nil when none).
func ForwardedHeaders(ctx context.Context, family HeaderFamily) http.Header {
	h, _ := ctx.Value(forwardedHeadersCtxKey{}).(http.Header)
	if h == nil {
		return nil
	}
	var out http.Header
	for name, vals := range h {
		if !forwardable(name, family) {
			continue
		}
		if out == nil {
			out = make(http.Header)
		}
		out[name] = append([]string(nil), vals...)
	}
	return out
}

// MergeForwarded copies the captured headers of one protocol family into dst
// without overwriting a header the provider already set.
func MergeForwarded(ctx context.Context, family HeaderFamily, dst http.Header) http.Header {
	if dst == nil {
		dst = make(http.Header)
	}
	for name, vals := range ForwardedHeaders(ctx, family) {
		if dst.Get(name) == "" {
			dst[name] = vals
		}
	}
	return dst
}
