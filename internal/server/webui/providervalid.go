package webui

// Provider-type validation:
// every provider PUT is validated against the canonical provider types
// before it reaches the storage layer. Invalid shapes are rejected with 400
// — the storage layer only checks JSON validity and secret-shaped keys, so
// a WebUI typo (wrong type string, missing base_url, wrong field name)
// would otherwise persist silently and only fail at first traffic.

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tubeof/proxyllm/internal/httpguard"
)

// Canonical provider types (mirrors the SPA's PROVIDER_TYPES). The storage
// layer's seed strings are the same hyphenated forms (review fix `f9d6429`),
// so WebUI saves never rewrite a seeded provider's type.
const (
	ProviderTypeCustomOpenAI = "custom-openai"
	ProviderTypeAnthropic    = "anthropic"
	// ProviderTypeAnthropicOAuth is the OAuth account type (ADR-022): fixed
	// Anthropic endpoints, a server-side token store, no config URLs.
	ProviderTypeAnthropicOAuth = "anthropic-oauth"
	ProviderTypeOllamaCloud    = "ollama-cloud"
	ProviderTypeOllamaNative   = "ollama-native"
	ProviderTypeCodexOAuth     = "codex-oauth"
	ProviderTypeFirecrawl      = "firecrawl"
	// ProviderTypeOllamaCloudWeb is Ollama's hosted web-tool API as a
	// web-tool backend (web_search/web_fetch), NOT a chat provider. It is a
	// separate account type from ollama-cloud on purpose: a provider row is
	// either an LLM endpoint or a web-tool backend, and the same key entered
	// once each way keeps the two roles independently orderable and
	// independently revocable.
	ProviderTypeOllamaCloudWeb = "ollama-cloud-web"
)

// OptOutEnv is the documented operator opt-out for the private-address
// SSRF guard (base-URL validation with documented
// opt-out). Operators behind a proxy mesh that legitimately targets
// private backends set it to "1". Aliased from the shared guard package
// so the write path and the runtime redirect guard share one vocabulary.
const OptOutEnv = httpguard.OptOutEnv

// ProviderConfig is the validated shape of a provider config blob. Unknown
// keys are rejected (strict): a typo'd "baseurl" must fail the save, not
// silently route with the default URL. Exported so the server's
// construction path shares the exact same parse (one vocabulary).
type ProviderConfig struct {
	// custom-openai: upstream root including the version prefix (the
	// provider appends "/chat/completions"). Required.
	// ollama-cloud: overrides DefaultBaseURL ("https://ollama.com") when
	// set. Optional — an empty config is a valid save.
	// codex-oauth: unused (codex pins its backend URL).
	BaseURL string `json:"base_url"`
	// codex-oauth only: the OAuth issuer (e.g. https://auth.openai.com).
	// Required for codex-oauth (an issuer-less codex provider cannot ever
	// sign in).
	Issuer string `json:"issuer"`
	// codex-oauth only: the codex CLI version the ChatGPT backend's model
	// discovery announces (client_version). Optional — empty selects the
	// provider's built-in pin. The backend gates the catalog on it, so a
	// malformed value is refused here rather than answered with an empty
	// list at sync time.
	ClientVersion string `json:"client_version"`
	// Per-provider capability pins. Optional; only the seven known keys
	// are accepted.
	Capabilities map[string]bool `json:"capabilities"`
	// Tag is a custom provider's model-identity prefix and the group key of
	// its keys: rows of type custom-openai sharing a tag are one provider.
	// Required — the tag is the row's model identity, and the alias, sync
	// and group machinery cannot address a row without one. The
	// create/edit boundary derives it from the name when the operator
	// leaves it empty.
	Tag string `json:"tag"`
	// TagNames are the provider's additional model-ID prefixes: a request
	// for "<name>/<model>" routes exactly like "<tag>/<model>". Optional;
	// at most maxTagNames entries, each shaped like a tag. A fixed type
	// keeps them in its shared type settings, a custom provider in its own
	// row config.
	TagNames []string `json:"tag_names"`
	// Logo is the short mark the Providers card renders for a custom
	// provider. Optional; plain text, never markup.
	Logo string `json:"logo"`
	// LogoImage is the stored file name of the custom provider's uploaded
	// card image, relative to the data directory's logos/ folder. Optional;
	// server-written, never a client-chosen path.
	LogoImage string `json:"logo_image"`
	// Aliases are the type's client-facing model aliases:
	// alias → registered model ID. The server merges every type's map into
	// the router's live alias map (KV model_aliases still wins on
	// collision — it stays the operator's escape hatch). Optional.
	Aliases map[string]string `json:"aliases"`
}

// knownCapabilities are the provider-level capability pins (snake_case,
// matching the IR capability vocabulary). Unknown keys are rejected.
var knownCapabilities = map[string]bool{
	"streaming":      true,
	"tools":          true,
	"vision":         true,
	"web_search":     true,
	"web_fetch":      true,
	"code_execution": true,
	"thinking":       true,
}

// MergeProviderConfig overlays own onto shared (ADR-009 decision 1: type
// settings first, the account's own fields win per key, shallow merge of
// the two JSON objects). A nil side contributes nothing. Exported because
// the server's construction path (server/providers.go) must merge with
// exactly the same rules the write path validated with — one vocabulary.
func MergeProviderConfig(shared, own json.RawMessage) (json.RawMessage, error) {
	var s, o map[string]json.RawMessage
	if len(shared) > 0 {
		if err := json.Unmarshal(shared, &s); err != nil {
			return nil, fmt.Errorf("stored type settings are not valid JSON")
		}
	}
	if len(own) > 0 {
		if err := json.Unmarshal(own, &o); err != nil {
			return nil, fmt.Errorf("account config is not valid JSON")
		}
	}
	if s == nil {
		s = map[string]json.RawMessage{}
	}
	for k, v := range o {
		s[k] = v
	}
	return json.Marshal(s)
}

// ParseProviderConfig validates (type, config) and returns the parsed
// shape. The error is operator-facing: it names the offending field, never
// the internals. An empty raw config (len 0) parses as an empty shape.
//
// This is the WRITE-path parse: base_url/issuer go through the private-
// address SSRF guard, which resolves DNS. Construction-time callers (the
// server building providers from stored rows) must use
// ParseProviderConfigStatic instead — a transient DNS failure at reload or
// startup must never drop a provider that passed the write-path guard.
func ParseProviderConfig(typ string, raw []byte) (ProviderConfig, error) {
	return parseProviderConfig(typ, raw, true)
}

// ParseProviderConfigStatic parses a stored provider config without the
// network-touching part of the guard (shape checks still apply: scheme,
// host, type fields, unknown keys). Rows reaching this path were already
// guarded when they were written.
func ParseProviderConfigStatic(typ string, raw []byte) (ProviderConfig, error) {
	return parseProviderConfig(typ, raw, false)
}

func parseProviderConfig(typ string, raw []byte, guardURLs bool) (ProviderConfig, error) {
	var cfg ProviderConfig
	if len(raw) > 0 {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&cfg); err != nil {
			return cfg, fmt.Errorf("config: %w", err)
		}
		// Strict input means the whole blob, not just its first value.
		if _, err := dec.Token(); err != io.EOF {
			return cfg, fmt.Errorf("config: unexpected trailing data")
		}
	}

	switch typ {
	case ProviderTypeCustomOpenAI:
		if cfg.BaseURL == "" {
			return cfg, fmt.Errorf("custom-openai requires base_url (the upstream OpenAI-compatible root, e.g. https://api.example.com/v1)")
		}
		if err := checkURL(cfg.BaseURL, "base_url", guardURLs); err != nil {
			return cfg, err
		}
		if cfg.Issuer != "" {
			return cfg, fmt.Errorf("base_url is the only URL field for custom-openai (issuer belongs to codex-oauth)")
		}
		if err := checkTag(cfg.Tag); err != nil {
			return cfg, err
		}
		if err := checkLogo(cfg.Logo); err != nil {
			return cfg, err
		}
		if err := checkLogoImage(cfg.LogoImage); err != nil {
			return cfg, err
		}
	case ProviderTypeAnthropic:
		if cfg.BaseURL == "" {
			return cfg, fmt.Errorf("anthropic requires base_url (the Messages API root, e.g. https://api.anthropic.com)")
		}
		if err := checkURL(cfg.BaseURL, "base_url", guardURLs); err != nil {
			return cfg, err
		}
		if cfg.Issuer != "" {
			return cfg, fmt.Errorf("base_url is the only URL field for anthropic (issuer belongs to codex-oauth)")
		}
	case ProviderTypeAnthropicOAuth:
		// The Anthropic endpoints are fixed; the account's credential is an
		// OAuth token from the sign-in flow, never config.
		if cfg.BaseURL != "" || cfg.Issuer != "" {
			return cfg, fmt.Errorf("anthropic-oauth uses the fixed Anthropic endpoints; no base_url or issuer is configurable")
		}
	case ProviderTypeOllamaCloud:
		if cfg.BaseURL != "" {
			if err := checkURL(cfg.BaseURL, "base_url", guardURLs); err != nil {
				return cfg, err
			}
		}
		if cfg.Issuer != "" {
			return cfg, fmt.Errorf("base_url is the only URL field for ollama-cloud (issuer belongs to codex-oauth)")
		}
	case ProviderTypeOllamaNative:
		if cfg.BaseURL != "" {
			if err := checkURL(cfg.BaseURL, "base_url", guardURLs); err != nil {
				return cfg, err
			}
		}
		if cfg.Issuer != "" {
			return cfg, fmt.Errorf("base_url is the only URL field for ollama-native (issuer belongs to codex-oauth)")
		}
	case ProviderTypeCodexOAuth:
		if cfg.Issuer == "" {
			return cfg, fmt.Errorf("codex-oauth requires issuer (the OAuth issuer, e.g. https://auth.openai.com)")
		}
		if err := checkURL(cfg.Issuer, "issuer", guardURLs); err != nil {
			return cfg, err
		}
		if cfg.BaseURL != "" {
			return cfg, fmt.Errorf("issuer is the only URL field for codex-oauth (the backend URL is pinned by the provider)")
		}
		if err := checkClientVersion(cfg.ClientVersion); err != nil {
			return cfg, err
		}
	case ProviderTypeFirecrawl, ProviderTypeOllamaCloudWeb:
		// base_url is optional: empty selects the client's documented
		// default (https://api.firecrawl.dev / https://ollama.com) —
		// self-hosted instances and proxies override it.
		if cfg.BaseURL != "" {
			if err := checkURL(cfg.BaseURL, "base_url", guardURLs); err != nil {
				return cfg, err
			}
		}
		if cfg.Issuer != "" {
			return cfg, fmt.Errorf("base_url is the only URL field for web-tool providers (issuer belongs to codex-oauth)")
		}
	case "":
		return cfg, fmt.Errorf("type is required (custom-openai, anthropic, anthropic-oauth, ollama-cloud, ollama-native, codex-oauth, firecrawl, ollama-cloud-web)")
	default:
		return cfg, fmt.Errorf("unknown provider type %q (custom-openai, anthropic, anthropic-oauth, ollama-cloud, ollama-native, codex-oauth, firecrawl, ollama-cloud-web)", typ)
	}

	// tag/logo describe a custom provider (one endpoint per provider); other
	// types would store fields nothing reads.
	if typ != ProviderTypeCustomOpenAI {
		if cfg.Tag != "" {
			return cfg, fmt.Errorf("tag belongs to custom-openai (the provider's model identity and key group)")
		}
		if cfg.Logo != "" {
			return cfg, fmt.Errorf("logo belongs to custom-openai (the mark its card renders)")
		}
		if cfg.LogoImage != "" {
			return cfg, fmt.Errorf("logo_image belongs to custom-openai (the uploaded mark its card renders)")
		}
	}

	for name := range cfg.Capabilities {
		if !knownCapabilities[name] {
			return cfg, fmt.Errorf("unknown capability %q (streaming, tools, vision, web_search, web_fetch, code_execution, thinking)", name)
		}
	}

	// client_version is a codex-oauth field: it names the codex CLI version
	// that backend's model catalog is gated on. Anywhere else it would be a
	// setting nothing reads — refused rather than silently stored.
	if cfg.ClientVersion != "" && typ != ProviderTypeCodexOAuth {
		return cfg, fmt.Errorf("client_version belongs to codex-oauth (the model catalog of the ChatGPT backend is gated on it)")
	}

	// Aliases: non-empty keys and targets — an alias pointing at nothing can
	// never route and must fail the save, not the request.
	for alias, target := range cfg.Aliases {
		if alias == "" || target == "" {
			return cfg, fmt.Errorf("aliases must map a non-empty alias to a non-empty model id (got %q → %q)", alias, target)
		}
	}
	// Additional names are model-ID prefixes; a malformed one would build an
	// ID no request can type.
	if err := checkTagNames(cfg.TagNames); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// validPrefixRune reports whether r is allowed in a model-identity tag.
func validPrefixRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-'
}

// maxTagNames caps a provider's additional names.
const maxTagNames = 8

// checkTag validates a custom provider's tag: the same shape model-identity
// tags use, because it becomes one. Required — the tag is the row's model
// identity; a configuration without one is not a saveable custom provider
// (the create/edit boundary derives it from the name).
func checkTag(tag string) error {
	if tag == "" {
		return fmt.Errorf("custom-openai requires a tag (the provider's model-identity prefix)")
	}
	return checkTagShape(tag, "tag")
}

// checkTagNames validates a provider's additional model-ID prefixes: at
// most maxTagNames, each non-empty and shaped like a tag, no duplicates.
func checkTagNames(names []string) error {
	if len(names) > maxTagNames {
		return fmt.Errorf("at most %d additional names are allowed", maxTagNames)
	}
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if name == "" {
			return fmt.Errorf("an additional name must not be empty")
		}
		if err := checkTagShape(name, "additional name"); err != nil {
			return err
		}
		if seen[name] {
			return fmt.Errorf("duplicate additional name %q", name)
		}
		seen[name] = true
	}
	return nil
}

// checkTagShape validates a lowercase letters/digits/hyphens name of at
// most 64 characters. what names the field in the operator-facing error.
func checkTagShape(name, what string) error {
	if name != strings.ToLower(name) {
		return fmt.Errorf("%s must be lowercase (got %q)", what, name)
	}
	for _, r := range name {
		if !validPrefixRune(r) {
			return fmt.Errorf("%s %q must contain only lowercase letters, digits, and hyphens", what, name)
		}
	}
	if len(name) > 64 {
		return fmt.Errorf("%s is too long (max 64 characters)", what)
	}
	return nil
}

// checkLogo bounds the custom provider's card mark: plain text, no control
// characters, short enough to fit the monogram tile.
func checkLogo(logo string) error {
	if logo == "" {
		return nil
	}
	if utf8.RuneCountInString(logo) > 32 {
		return fmt.Errorf("logo is too long (max 32 characters)")
	}
	for _, r := range logo {
		if unicode.IsControl(r) {
			return fmt.Errorf("logo must be plain text without control characters")
		}
	}
	return nil
}

// checkLogoImage bounds the uploaded-logo reference to a bare file name in
// the server-owned logos directory: never a path a client chose, and never
// one the serve route could resolve outside it.
func checkLogoImage(name string) error {
	if name == "" {
		return nil
	}
	if name != filepath.Base(name) || name == "." || name == ".." {
		return fmt.Errorf("logo_image must be a bare file name")
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '.' || r == '_' {
			continue
		}
		return fmt.Errorf("logo_image must contain only lowercase letters, digits, dots, hyphens and underscores")
	}
	if len(name) > 128 {
		return fmt.Errorf("logo_image is too long (max 128 characters)")
	}
	return nil
}

// checkClientVersion validates the codex-oauth client_version: empty selects
// the provider's built-in pin, otherwise it must be a three-component
// numeric semver — the shape codex-rs itself sends (client_version_to_whole
// renders CARGO_PKG_VERSION_MAJOR.MINOR.PATCH). Anything else is refused at
// the write boundary: the backend answers an unknown version with an EMPTY
// catalog, which would look like "the upstream dropped every model".
func checkClientVersion(v string) error {
	if v == "" {
		return nil
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return fmt.Errorf("client_version must be a version like 0.163.0 (got %q)", v)
	}
	for _, part := range parts {
		if part == "" {
			return fmt.Errorf("client_version must be a version like 0.163.0 (got %q)", v)
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return fmt.Errorf("client_version must be a version like 0.163.0 (got %q)", v)
			}
		}
	}
	return nil
}

// checkURL validates an operator-supplied URL field. Shape checks (absolute
// http(s) URL with a host) always apply; the private-address check — which
// resolves DNS — runs only on the write path (guardURLs).
func checkURL(raw, field string, guardURLs bool) error {
	if err := urlShape(raw, field); err != nil {
		return err
	}
	if !guardURLs {
		return nil
	}
	return guardPublicURL(raw, field)
}

// urlShape validates an absolute http(s) URL with a host (no DNS).
func urlShape(raw, field string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	switch u.Scheme {
	case "http", "https":
	case "":
		return fmt.Errorf("%s: missing scheme (http or https)", field)
	default:
		return fmt.Errorf("%s: scheme %q not allowed (http or https)", field, u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("%s: missing host", field)
	}
	return nil
}

// guardPublicURL resolves the host of an operator-supplied URL and rejects
// private-address targets (the SSRF guard for
// WebUI-supplied provider endpoints). Write path only. Delegates the
// address classification to the shared guard package so the write path
// and the runtime redirect guard cannot drift apart.
func guardPublicURL(raw, field string) error {
	if httpguard.OptOut() {
		return nil
	}

	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	host := u.Hostname() // strip brackets for IPv6 literals
	addrs, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("%s: resolving %q: %w", field, host, err)
	}
	for _, addr := range addrs {
		if httpguard.IsPrivateAddr(addr) {
			return fmt.Errorf("%s: %q resolves to a private address (%s) — set %s=1 to allow private provider endpoints", field, host, addr, OptOutEnv)
		}
	}
	return nil
}
