package provider

// Fixed model-identity tags: a fixed provider type's synced models import as
// "<tag>/<upstream-name>". The tag is part of the model ID, so it is fixed for
// the type's lifetime. A custom provider carries its own tag in its row
// config instead.
var fixedTags = []string{
	"custom-openai",
	"anthropic",
	"anthropic-oauth",
	"ollama-cloud",
	"ollama-native",
	"codex-oauth",
	"firecrawl",
	"ollama-cloud-web",
}

// FixedTag reports the fixed model-identity tag of a provider type.
func FixedTag(typ string) (string, bool) {
	for _, tag := range fixedTags {
		if tag == typ {
			return tag, true
		}
	}
	return "", false
}

// FixedTags returns every fixed model-identity tag (a copy: callers treat
// the catalog as read-only).
func FixedTags() []string {
	out := make([]string, len(fixedTags))
	copy(out, fixedTags)
	return out
}
