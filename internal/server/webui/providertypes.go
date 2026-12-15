package webui

// Provider type catalog (ADR-009): the static metadata the Providers page
// renders its type cards and per-type settings forms from, and the account
// editor builds its inputs from. Adding a provider type = one entry here +
// one parseProviderConfig case + one buildProvider case — the WebUI needs
// no code change (it renders whatever the catalog describes).

// fieldKind is the input kind the settings form renders for a field.
type fieldKind string

const (
	fieldKindText fieldKind = "text"
	fieldKindURL  fieldKind = "url"
)

// fieldDesc describes one form field of a provider type's settings or
// account config.
type fieldDesc struct {
	// Key is the config-blob key the input writes.
	Key string `json:"key"`
	// Label is the human-facing input label.
	Label string `json:"label"`
	// Kind selects the input type (text/url).
	Kind fieldKind `json:"kind"`
	// Required marks inputs the save refuses when empty.
	Required bool `json:"required"`
	// Hint is the per-field explanation under the input.
	Hint string `json:"hint"`
}

// providerTypeDesc is one catalog entry.
type providerTypeDesc struct {
	// Type is the canonical type string (providers.type column value,
	// parseProviderConfig's case).
	Type string `json:"type"`
	// Label is the display name on the card.
	Label string `json:"label"`
	// Description is the card's one-liner.
	Description string `json:"description"`
	// Kind is what the account serves (ADR-010): "llm" (routable chat
	// models — chain entries) or "web_tool" (an emulator backend — the
	// web_search/web_fetch fallback lists). web_tool accounts are never
	// LLM-chain-routable and vice versa.
	Kind string `json:"kind"`
	// Auth is how accounts authenticate: "api_key" (form input) or "oauth"
	// (sign-in button).
	Auth string `json:"auth"`
	// OAuthFlow names the sign-in flow for Auth == "oauth": "device" (codex)
	// or "paste" (Anthropic browser + pasted callback, ADR-022). Empty for
	// api_key types.
	OAuthFlow string `json:"oauth_flow,omitempty"`
	// RiskNotice is a warning the console shows before the first sign-in;
	// RiskNoticeVersion changes when the text changes, so an acknowledgement
	// of an older text does not suppress the warning.
	RiskNotice        string `json:"risk_notice,omitempty"`
	RiskNoticeVersion int    `json:"risk_notice_version,omitempty"`
	// RiskAcknowledged is computed per request from the config KV; it is
	// never part of the static catalog.
	RiskAcknowledged bool `json:"risk_acknowledged,omitempty"`
	// SettingsFields are the per-type shared settings inputs (rendered from
	// provider_type_settings).
	SettingsFields []fieldDesc `json:"settings_fields"`
	// AccountFields are the per-account config inputs (rendered from each
	// account's own config blob; type settings fill the same keys first).
	AccountFields []fieldDesc `json:"account_fields"`
	// UsageCookie marks the types whose accounts can hold an ollama.com
	// session cookie (ADR-012): the scrape credential behind the Quota
	// page's live windows. The console renders the field for exactly these
	// types, and the write boundary refuses the cookie everywhere else —
	// one vocabulary, no second list.
	UsageCookie bool `json:"usage_cookie"`
	// DefaultCapabilities are the type's baseline pins (server/providers.go
	// defaultCaps) so the settings form can pre-check the boxes. nil for
	// non-LLM kinds.
	DefaultCapabilities map[string]bool `json:"default_capabilities"`
	// Hidden keeps an internal type out of the catalog the console renders.
	// custom-openai is hidden: a custom provider is created through its own
	// form per endpoint, not by picking the shared type. The entry stays so
	// construction, validation and legacy accounts keep one vocabulary.
	Hidden bool `json:"-"`
}

// Provider kinds (ADR-010).
const (
	// KindLLM marks routable chat-model providers (chain entries).
	KindLLM = "llm"
	// KindWebTool marks web-tool emulator providers (web fallback lists).
	KindWebTool = "web_tool"
)

// providerTypes is the catalog — order is the card order on the Providers
// page. The Type values match ProviderTypeCustomOpenAI/OllamaCloud/
// CodexOAuth exactly (parseProviderConfig rejects everything else).
var providerTypes = []providerTypeDesc{
	{
		// Hidden from the catalog: the Providers page creates one custom
		// provider per endpoint through its own form. Kept as the type's
		// validation and default-capability vocabulary.
		Type:        ProviderTypeCustomOpenAI,
		Label:       "Custom OpenAI-compatible",
		Description: "Any OpenAI-compatible chat-completions endpoint: base URL plus API key.",
		Kind:        KindLLM,
		Auth:        "api_key",
		Hidden:      true,
		SettingsFields: []fieldDesc{
			{Key: "base_url", Label: "Base URL", Kind: fieldKindURL, Required: true,
				Hint: "The API root including the version prefix, e.g. https://api.example.com/v1"},
			{Key: "model_prefix", Label: "Model prefix", Kind: fieldKindText, Required: false,
				Hint: "Model identity prefix for this type, e.g. \"myhost\" → \"myhost/glm-5.3\". Empty = the type string (\"custom-openai\")."},
		},
		AccountFields:       nil, // the account is its key; settings carry the URL
		DefaultCapabilities: map[string]bool{"streaming": true, "tools": true},
	},
	{
		Type:        ProviderTypeAnthropic,
		Label:       "Anthropic",
		Description: "The native Anthropic Messages API at /v1/messages with x-api-key authentication. Multiple API keys = multiple accounts.",
		Kind:        KindLLM,
		Auth:        "api_key",
		SettingsFields: []fieldDesc{
			{Key: "base_url", Label: "Base URL", Kind: fieldKindURL, Required: true,
				Hint: "The Messages API root, e.g. https://api.anthropic.com (the /v1/messages path rides the endpoint)"},
			{Key: "model_prefix", Label: "Model prefix", Kind: fieldKindText, Required: false,
				Hint: "Model identity prefix for this type. Empty = the type string (\"anthropic\")."},
		},
		AccountFields:       nil,
		DefaultCapabilities: map[string]bool{"streaming": true, "tools": true, "vision": true, "thinking": true},
	},
	{
		Type:        ProviderTypeAnthropicOAuth,
		Label:       "Anthropic OAuth (Teams/Enterprise)",
		Description: "An Anthropic Messages account signed in with an OAuth browser flow. Teams or Enterprise account required — consumer (Pro/Max) OAuth tokens are blocked by Anthropic for third-party use since January 2026.",
		Kind:        KindLLM,
		Auth:        "oauth",
		OAuthFlow:   "paste",
		RiskNotice: "This provider signs in with an Anthropic account. Only Claude Teams or Enterprise\n" +
			"workspaces are supported. Consumer subscriptions (Free/Pro/Max) are blocked by\n" +
			"Anthropic for third-party gateways since January 2026 and using them here violates\n" +
			"Anthropic's terms — the account can be restricted or banned. Use a Teams/Enterprise\n" +
			"account you are authorized to connect, and do not use this provider for unattended\n" +
			"high-volume traffic. Use at your own risk.",
		RiskNoticeVersion:   1,
		SettingsFields:      []fieldDesc{},
		AccountFields:       []fieldDesc{},
		DefaultCapabilities: map[string]bool{"streaming": true, "tools": true, "vision": true, "thinking": true},
	},
	{
		Type:        ProviderTypeOllamaCloud,
		Label:       "Ollama Cloud",
		Description: "The hosted Ollama API at ollama.com via its OpenAI-compatible /v1 endpoint. Multiple API keys = multiple accounts.",
		Kind:        KindLLM,
		Auth:        "api_key",
		UsageCookie: true,
		SettingsFields: []fieldDesc{
			{Key: "base_url", Label: "Base URL", Kind: fieldKindURL, Required: false,
				Hint: "Optional override; defaults to https://ollama.com (the /v1 version prefix rides the endpoint paths)"},
			{Key: "model_prefix", Label: "Model prefix", Kind: fieldKindText, Required: false,
				Hint: "Model identity prefix for this type, e.g. \"ollamacloud\" → \"ollamacloud/glm-5.3\". Empty = the type string (\"ollama-cloud\")."},
		},
		AccountFields:       nil,
		DefaultCapabilities: map[string]bool{"streaming": true, "tools": true},
	},
	{
		Type:        ProviderTypeOllamaNative,
		Label:       "Ollama (native)",
		Description: "A native Ollama server at /api/chat with NDJSON streaming and /api/tags discovery.",
		Kind:        KindLLM,
		Auth:        "api_key",
		SettingsFields: []fieldDesc{
			{Key: "base_url", Label: "Base URL", Kind: fieldKindURL, Required: false,
				Hint: "Optional; defaults to http://localhost:11434 (the /api/chat path rides the root)"},
			{Key: "model_prefix", Label: "Model prefix", Kind: fieldKindText, Required: false,
				Hint: "Model identity prefix for this type. Empty = the type string (\"ollama-native\")."},
		},
		AccountFields:       nil,
		DefaultCapabilities: map[string]bool{"streaming": true, "tools": true},
	},
	{
		Type:        ProviderTypeCodexOAuth,
		Label:       "ChatGPT / Codex",
		Description: "ChatGPT backend via device-flow sign-in (RFC 8628). Multiple sign-ins = multiple accounts.",
		Kind:        KindLLM,
		Auth:        "oauth",
		OAuthFlow:   "device",
		SettingsFields: []fieldDesc{
			{Key: "issuer", Label: "OAuth issuer", Kind: fieldKindURL, Required: true,
				Hint: "e.g. https://auth.openai.com — the issuer all accounts of this type sign in against"},
			{Key: "client_version", Label: "Codex CLI client version", Kind: fieldKindText, Required: false,
				Hint: "The version model discovery announces (e.g. 0.163.0). The backend gates the model catalog on it — a stale value is answered with an empty list. Empty = the built-in pin."},
			{Key: "model_prefix", Label: "Model prefix", Kind: fieldKindText, Required: false,
				Hint: "Model identity prefix for this type. Empty = the type string (\"codex-oauth\")."},
		},
		AccountFields:       nil, // tokens arrive via the device flow, not a form
		DefaultCapabilities: map[string]bool{"streaming": true, "tools": true},
	},
	{
		Type:        ProviderTypeFirecrawl,
		Label:       "Firecrawl",
		Description: "Web-tool backend powering emulated web_search / web_fetch (server-tool fallback). Not a chat model provider.",
		Kind:        KindWebTool,
		Auth:        "api_key",
		SettingsFields: []fieldDesc{
			{Key: "base_url", Label: "Base URL", Kind: fieldKindURL, Required: false,
				Hint: "Optional override; defaults to https://api.firecrawl.dev (self-hosted instances set their root here)"},
		},
		AccountFields:       nil,
		DefaultCapabilities: nil, // web-tool accounts carry no chat capabilities
	},
	{
		Type:        ProviderTypeOllamaCloudWeb,
		Label:       "Ollama Cloud (Web Tools)",
		Description: "Ollama's hosted web-tool API at ollama.com/api powering emulated web_search / web_fetch. Not a chat model provider — a separate account type from Ollama Cloud's chat endpoint.",
		Kind:        KindWebTool,
		Auth:        "api_key",
		UsageCookie: true,
		SettingsFields: []fieldDesc{
			{Key: "base_url", Label: "Base URL", Kind: fieldKindURL, Required: false,
				Hint: "Optional override; defaults to https://ollama.com (the endpoint paths /api/web_search and /api/web_fetch ride the root)"},
		},
		AccountFields:       nil,
		DefaultCapabilities: nil, // web-tool accounts carry no chat capabilities
	},
}

// ProviderTypeDescription returns the catalog entry for a canonical type
// (exported for the server package's emulation-presence check; the admin
// API's internal uses keep the unexported alias).
func ProviderTypeDescription(typ string) (providerTypeDesc, bool) {
	return providerTypeByID(typ)
}

// providerTypeByID returns the catalog entry for a canonical type.
func providerTypeByID(typ string) (providerTypeDesc, bool) {
	for _, pt := range providerTypes {
		if pt.Type == typ {
			return pt, true
		}
	}
	return providerTypeDesc{}, false
}

// providerTypeOrder returns the catalog position (the Providers card order)
// used to group the Quota page. Unknown types sort last.
func providerTypeOrder(typ string) int {
	for i, pt := range providerTypes {
		if pt.Type == typ {
			return i
		}
	}
	return len(providerTypes)
}
