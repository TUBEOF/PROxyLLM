package provider

import (
	"context"
	"net/http"
	"testing"
)

func TestForwardedHeadersAreScopedToTheUpstreamFamily(t *testing.T) {
	ctx := WithForwardedHeaders(context.Background(), http.Header{
		"Anthropic-Beta":   {"beta-1"},
		"Anthropic-Custom": {"feature-x"},
		"Openai-Beta":      {"assistants=v2"},
		"X-Stainless-Os":   {"Linux"},
		"Authorization":    {"Bearer client-secret"},
		"X-Api-Key":        {"client-secret"},
		"Cookie":           {"session=secret"},
	})

	anthropic := MergeForwarded(ctx, HeaderFamilyAnthropic, nil)
	if got := anthropic.Get("anthropic-beta"); got != "beta-1" {
		t.Errorf("anthropic-beta = %q, want beta-1", got)
	}
	if got := anthropic.Get("anthropic-custom"); got != "feature-x" {
		t.Errorf("anthropic-custom = %q, want feature-x (anthropic-* is the family prefix)", got)
	}
	for _, name := range []string{"openai-beta", "x-stainless-os", "Authorization", "X-Api-Key", "Cookie"} {
		if got := anthropic.Get(name); got != "" {
			t.Errorf("Anthropic family received %s = %q", name, got)
		}
	}

	openai := MergeForwarded(ctx, HeaderFamilyOpenAI, nil)
	if got := openai.Get("openai-beta"); got != "assistants=v2" {
		t.Errorf("openai-beta = %q, want assistants=v2", got)
	}
	if got := openai.Get("x-stainless-os"); got != "Linux" {
		t.Errorf("x-stainless-os = %q, want Linux", got)
	}
	for _, name := range []string{"anthropic-beta", "anthropic-custom", "Authorization", "X-Api-Key", "Cookie"} {
		if got := openai.Get(name); got != "" {
			t.Errorf("OpenAI family received %s = %q", name, got)
		}
	}
}

func TestMergeForwardedKeepsProviderHeaders(t *testing.T) {
	ctx := WithForwardedHeaders(context.Background(), http.Header{"Anthropic-Version": {"2024-06-01"}})
	dst := http.Header{"Anthropic-Version": {"provider-version"}}
	got := MergeForwarded(ctx, HeaderFamilyAnthropic, dst)
	if got.Get("Anthropic-Version") != "provider-version" {
		t.Errorf("provider header was overwritten: %q", got.Get("Anthropic-Version"))
	}
}
