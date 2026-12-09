package server

// Usage prober (ADR-012): fetches one account's usage/limit state from
// ollama.com. The target is a FIXED host — operator or requester input
// can never point it elsewhere (no SSRF surface; the SSRF guard rule,
// docs/security.md). The account's session cookie authenticates the scrape;
// the cookie and the page body are never logged (redactor + no log call
// here at all).
//
// Parser shape pinned from the served page (accessed
// 2026-10-06): the settings page carries `data-usage-track` blocks —
// percent from the aria-label ("X% used" / "$X of $Y used") or the
// width style; reset timestamps from a `.local-time` element's
// data-time. First track = session, second = weekly.
//
// The refresh pipeline (account validation → cookie read → scrape →
// persist) lives HERE so webui only injects the func — the admin params
// carry a plain closure, production is wired in server.New.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tubeof/proxyllm/internal/httpguard"
	"github.com/tubeof/proxyllm/internal/server/webui"
	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/tools/firecrawl"
)

// ollamaSettingsUsageURL is the fixed scrape target origin. The path is
// appended per request — never operator-supplied (SSRF guard).
const ollamaSettingsUsageURL = "https://ollama.com"

// ollamaSettingsUsagePath is the fixed scraping path on the origin.
const ollamaSettingsUsagePath = "/settings"

// ollamaBalancePath is the documented account-balance API (Bearer key).
// Used before the cookie scrape; the key is the same credential the chat
// provider uses.
const ollamaBalancePath = "/api/balance"

// errNoUsageCredential distinguishes "nothing to probe with" from a probe
// that reached the upstream and failed.
var errNoUsageCredential = errors.New("account has no usage credential")

// probeTimeout bounds one scrape.
const probeTimeout = 15 * time.Second

// maxUsageHTMLBytes bounds the body read (the settings page is small).
const maxUsageHTMLBytes = 1 << 22 // 4 MiB

// usageProber fetches and parses one account's usage. baseURL is
// injectable (tests point it at an httptest server); production pins
// the constant. The client is the guarded one (httpguard).
type usageProber struct {
	baseURL string
	http    *http.Client
}

// newUsageProber builds the prober; the test server URL (origin only,
// no trailing path) is appended with the fixed /settings path.
func newUsageProber(baseURL string, client *http.Client) *usageProber {
	if baseURL == "" {
		baseURL = ollamaSettingsUsageURL
	}
	return &usageProber{baseURL: baseURL, http: client}
}

// Probe scrapes the settings page with the given RAW session cookie
// value and returns the parsed windows. A signed-out page (no
// data-usage-track) is an error — the caller stores it into the blob's
// Error field and the card renders that error.
func (p *usageProber) Probe(ctx context.Context, sessionCookie string) (*storage.AccountUsageBlob, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+ollamaSettingsUsagePath, nil)
	if err != nil {
		return nil, fmt.Errorf("usage prober: build request: %w", err)
	}
	req.Header.Set("Cookie", "__Secure-session="+sessionCookie)
	// A browser-shaped UA: the settings page serves signed-in HTML only
	// to browsers (the page serves signed-in HTML only to browser-shaped clients).
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) proxyllm-usage-probe")

	resp, err := p.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("usage prober: fetch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUsageHTMLBytes))
	if err != nil {
		return nil, fmt.Errorf("usage prober: read body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("usage prober: ollama.com answered HTTP %d", resp.StatusCode)
	}
	usage, err := parseOllamaSettingsHTML(body)
	if err != nil {
		return nil, err
	}
	if usage == nil {
		return nil, errors.New("usage prober: settings page carries no usage data (signed out?)")
	}
	usage.FetchedAt = time.Now().Unix()
	return usage, nil
}

// probeOllamaUsage tries the official balance API with the account's API key
// first, then the settings-page cookie fallback. Balance is preferred: it
// needs no browser session and carries reset times; the cookie scrape stays
// for accounts configured before the key was available.
func (s *Server) probeOllamaUsage(ctx context.Context, store *storage.Store, accountID string, prober *usageProber, client *http.Client) (*storage.AccountUsageBlob, error) {
	var balanceErr error
	if tok, err := store.GetProviderToken(ctx, accountID, "access_token"); err == nil {
		blob, err := fetchOllamaBalance(ctx, prober.baseURL, string(tok.Secret), client)
		if err == nil {
			return blob, nil
		}
		balanceErr = err
	} else if !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	if tok, err := store.GetProviderToken(ctx, accountID, webui.UsageCookieTokenKind); err == nil {
		blob, err := prober.Probe(ctx, string(tok.Secret))
		if err == nil {
			return blob, nil
		}
		if balanceErr != nil {
			return nil, fmt.Errorf("balance: %v; settings: %w", balanceErr, err)
		}
		return nil, err
	} else if !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	if balanceErr != nil {
		return nil, balanceErr
	}
	return nil, errNoUsageCredential
}

// ollamaBalanceResponse is the documented GET /api/balance shape. Legacy
// plans carry session/weekly remaining_percent + resets_at; monthly plans
// carry balance_usd/allowance_usd/period. Both may coexist; purchased credit
// is a separate balance.
type ollamaBalanceResponse struct {
	Included struct {
		Session      *ollamaBalanceWindow `json:"session"`
		Weekly       *ollamaBalanceWindow `json:"weekly"`
		BalanceUSD   *float64             `json:"balance_usd"`
		AllowanceUSD *float64             `json:"allowance_usd"`
		Period       *struct {
			From  string `json:"from"`
			Until string `json:"until"`
		} `json:"period"`
	} `json:"included"`
	Purchased *struct {
		BalanceUSD *float64 `json:"balance_usd"`
	} `json:"purchased"`
}

type ollamaBalanceWindow struct {
	RemainingPercent *float64 `json:"remaining_percent"`
	ResetsAt         string   `json:"resets_at"`
}

func fetchOllamaBalance(ctx context.Context, baseURL, apiKey string, client *http.Client) (*storage.AccountUsageBlob, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	if baseURL == "" {
		baseURL = ollamaSettingsUsageURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(baseURL, "/")+ollamaBalancePath, nil)
	if err != nil {
		return nil, fmt.Errorf("ollama balance: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ollama balance: fetch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("ollama balance: read body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("ollama balance: HTTP %d", resp.StatusCode)
	}
	var payload ollamaBalanceResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("ollama balance: decode: %w", err)
	}
	usage := &storage.AccountUsageBlob{FetchedAt: time.Now().Unix()}
	addPercent := func(key, label string, w *ollamaBalanceWindow) {
		if w == nil {
			return
		}
		window := storage.UsageWindow{
			Key: key, Label: label, Kind: "percent",
			ResetAt: parseRFC3339Unix(w.ResetsAt), Source: "ollama_balance",
		}
		if w.RemainingPercent != nil {
			remaining := clampPctPtr(*w.RemainingPercent)
			if remaining != nil {
				window.RemainingPct = remaining
				used := 100 - *remaining
				window.UsedPct = &used
			}
		}
		usage.Windows = append(usage.Windows, window)
	}
	addPercent("session", "Session", payload.Included.Session)
	addPercent("weekly", "Weekly", payload.Included.Weekly)

	if payload.Included.BalanceUSD != nil || payload.Included.AllowanceUSD != nil || payload.Included.Period != nil {
		window := storage.UsageWindow{
			Key: "monthly", Label: "Monthly", Kind: "usd", Unit: "usd",
			Remaining: payload.Included.BalanceUSD, Limit: payload.Included.AllowanceUSD,
			Source: "ollama_balance",
		}
		if payload.Included.Period != nil {
			window.ResetAt = parseRFC3339Unix(payload.Included.Period.Until)
			from := parseRFC3339Unix(payload.Included.Period.From)
			if from > 0 && window.ResetAt > from {
				window.WindowSeconds = window.ResetAt - from
			}
		}
		usage.Windows = append(usage.Windows, window)
	}
	if payload.Purchased != nil && payload.Purchased.BalanceUSD != nil && *payload.Purchased.BalanceUSD > 0 {
		usage.Windows = append(usage.Windows, storage.UsageWindow{
			Key: "purchased", Label: "Purchased credits", Kind: "usd", Unit: "usd",
			Remaining: payload.Purchased.BalanceUSD, Source: "ollama_balance",
		})
	}
	if len(usage.Windows) == 0 {
		return nil, errors.New("ollama balance carries no usage data")
	}
	return usage, nil
}

// percentFromAria extracts X from "X% used" (the page's own phrasing).
var percentFromAria = regexp.MustCompile(`(\d+(?:\.\d+)?)%\s*used`)

// dollarsFromAria extracts "$X of $Y used" (pro accounts with dollar
// quotas); the percent is X/Y.
var dollarsFromAria = regexp.MustCompile(`\$\s*([0-9.]+)\s*of\s*\$\s*([0-9.]+)\s*used`)

// widthStyle matches `width: X%` behind a quote or semicolon (inline
// style attribute value — the HTML shape of the track's fill bar).
var widthStyle = regexp.MustCompile(`[";]\s*width\s*:\s*([0-9.]+)%`)

// dataTimeAttr extracts the unix timestamp of a `.local-time` element.
var dataTimeAttr = regexp.MustCompile(`class="[^"]*local-time[^"]*"[^>]*data-time="([^"]*)"`)

// parseOllamaSettingsHTML extracts the usage windows from the settings
// HTML. nil (no error) when the page carries no usage tracks (signed
// out) — the caller degrades. Never logs the body or cookie.
func parseOllamaSettingsHTML(html []byte) (*storage.AccountUsageBlob, error) {
	parts := strings.Split(string(html), "data-usage-track")
	if len(parts) < 2 {
		return nil, nil
	}
	usage := &storage.AccountUsageBlob{}
	usage.SessionPct = extractUsagePercent(parts[1])
	usage.SessionReset = firstTimeAttr(parts[1])
	if len(parts) > 2 {
		usage.WeeklyPct = extractUsagePercent(parts[2])
		usage.WeeklyReset = firstTimeAttr(parts[2])
	}
	usage.Windows = legacyPercentWindows(usage, "ollama_settings")
	return usage, nil
}

// legacyPercentWindows mirrors the settings-page percent fields into the
// uniform window list, keeping the source tag so the UI can explain where
// the reading came from.
func legacyPercentWindows(b *storage.AccountUsageBlob, source string) []storage.UsageWindow {
	var out []storage.UsageWindow
	add := func(key, label string, used *float64, reset int64) {
		if used == nil && reset == 0 {
			return
		}
		w := storage.UsageWindow{Key: key, Label: label, Kind: "percent",
			ResetAt: reset, Source: source}
		if used != nil {
			u := *used
			w.UsedPct = &u
			remaining := 100 - u
			w.RemainingPct = &remaining
		}
		out = append(out, w)
	}
	add("session", "Session", b.SessionPct, b.SessionReset)
	add("weekly", "Weekly", b.WeeklyPct, b.WeeklyReset)
	return out
}

// extractUsagePercent pulls the percent out of one usage-track block:
// aria-label first ("X% used", "$X of $Y used"), then the width style.
func extractUsagePercent(block string) *float64 {
	tagHeader := block
	if i := strings.IndexByte(block, '>'); i >= 0 {
		tagHeader = block[:i]
	}
	if m := percentFromAria.FindStringSubmatch(tagHeader); m != nil {
		return clampPctPtr(parsePct(m[1]))
	}
	if m := dollarsFromAria.FindStringSubmatch(tagHeader); m != nil {
		used, err1 := strconv.ParseFloat(m[1], 64)
		total, err2 := strconv.ParseFloat(m[2], 64)
		if err1 == nil && err2 == nil && total > 0 {
			return clampPctPtr(used / total * 100)
		}
	}
	// The width style can sit in ANY tag of the block.
	for _, m := range widthStyle.FindAllStringSubmatch(block, -1) {
		if p := clampPctPtr(parsePct(m[1])); p != nil {
			return p
		}
	}
	return nil
}

// firstTimeAttr extracts the first data-time of a `.local-time` element
// in the block (unix seconds as decimal string).
func firstTimeAttr(block string) int64 {
	if m := dataTimeAttr.FindStringSubmatch(block); m != nil {
		if t, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			return t
		}
	}
	return 0
}

func parsePct(s string) float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return -1
	}
	return v
}

func clampPctPtr(v float64) *float64 {
	if v < 0 || v > 100 || v != v {
		return nil
	}
	return &v
}

// probeStatuses maps refresh failures to the admin refresh endpoint's
// response shape.
const (
	statusMissingCookie   = http.StatusBadRequest
	statusUnknownAccount  = http.StatusNotFound
	statusProbeFailed     = http.StatusBadGateway
	statusUnsupportedType = http.StatusBadRequest
)

// refreshThrottle keeps a manual "Refresh now" from turning into a scrape
// storm. Ollama allows 10 requests/minute per user, shared across keys and
// devices; the prober is per-account 60 s and global 6/minute.
type refreshThrottle struct {
	mu     sync.Mutex
	last   map[string]time.Time
	recent []time.Time
}

func newRefreshThrottle() *refreshThrottle {
	return &refreshThrottle{last: map[string]time.Time{}}
}

// allow reports whether the probe may run now; when it may not, retryAfter
// is the number of seconds to wait. A granted probe is recorded immediately
// (a failed probe still consumed upstream capacity).
func (t *refreshThrottle) allow(accountID string, now time.Time) (bool, int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	cutoff := now.Add(-time.Minute)
	kept := t.recent[:0]
	for _, at := range t.recent {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	t.recent = kept

	var wait int64
	if last, ok := t.last[accountID]; ok {
		if remaining := 60 - int64(now.Sub(last).Seconds()); remaining > 0 {
			wait = max(wait, remaining+1)
		}
	}
	if len(t.recent) >= 6 {
		if remaining := 60 - int64(now.Sub(t.recent[0]).Seconds()); remaining > 0 {
			wait = max(wait, remaining+1)
		}
	}
	if wait > 0 {
		return false, wait
	}
	t.last[accountID] = now
	t.recent = append(t.recent, now)
	return true, 0
}

// prodUsageProber is the production probe closure: account validation →
// cookie read (encrypted token store kind usage_cookie) → fixed-host
// scrape → KV persist. Injected into webui.AdminParams.Prober by New —
// the admin endpoint stays thin and stubbable.
func (s *Server) prodUsageProber() func(ctx context.Context, accountID string, store *storage.Store) webui.RefreshOutcome {
	prober := newUsageProber("", httpguard.NewClient(probeTimeout))
	client := httpguard.NewClient(probeTimeout)
	throttle := newRefreshThrottle()
	return func(ctx context.Context, accountID string, store *storage.Store) webui.RefreshOutcome {
		if ok, retry := throttle.allow(accountID, time.Now()); !ok {
			return webui.RefreshOutcome{OK: true, Skipped: true, RetryAfter: retry}
		}
		acct, err := store.GetProvider(ctx, accountID)
		if err != nil {
			return webui.RefreshOutcome{Status: statusUnknownAccount, Text: "unknown account"}
		}
		if !webui.UsageProbeType(acct.Type) {
			return webui.RefreshOutcome{Status: statusUnsupportedType,
				Text: "usage scraping is implemented for ollama-cloud, ollama-cloud-web and firecrawl accounts"}
		}
		var blob *storage.AccountUsageBlob
		switch acct.Type {
		case "ollama-cloud", "ollama-cloud-web":
			blob, err = s.probeOllamaUsage(ctx, store, accountID, prober, client)
			if errors.Is(err, errNoUsageCredential) {
				return webui.RefreshOutcome{Status: statusMissingCookie,
					Text: "account has no usage credential — add an API key or a usage cookie"}
			}
			if err != nil {
				// Honest error state in the blob (the card shows it); the
				// message carries no cookie/page/body material by construction.
				_ = store.PutAccountUsage(ctx, accountID, storage.AccountUsageBlob{
					Error: truncateProbeError(err.Error()),
				})
				return webui.RefreshOutcome{Status: statusProbeFailed, Text: "usage probe failed: " + truncateProbeError(err.Error())}
			}
		case "firecrawl":
			tok, err := store.GetProviderToken(ctx, accountID, "access_token")
			if errors.Is(err, storage.ErrNotFound) {
				return webui.RefreshOutcome{Status: statusMissingCookie,
					Text: "account has no API key — add one to enable credit usage"}
			}
			if err != nil {
				return webui.RefreshOutcome{Status: http.StatusInternalServerError, Text: "token store failure"}
			}
			var cfg struct {
				BaseURL string `json:"base_url"`
			}
			// The account's own config WINS over the type settings — the
			// same merge construction does (MergeProviderConfig), or a
			// self-hosted root set in the type settings sends the key to
			// the hosted default instead.
			if typeSettings, terr := store.GetProviderTypeSettings(ctx); terr == nil {
				if merged, merr := webui.MergeProviderConfig(typeSettings[acct.Type], acct.Config); merr == nil {
					_ = json.Unmarshal(merged, &cfg)
				}
			}
			blob, err = fetchFirecrawlUsage(ctx, cfg.BaseURL, string(tok.Secret), client)
			if err != nil {
				_ = store.PutAccountUsage(ctx, accountID, storage.AccountUsageBlob{
					Error: truncateProbeError(err.Error()),
				})
				return webui.RefreshOutcome{Status: statusProbeFailed, Text: "credit usage failed: " + truncateProbeError(err.Error())}
			}
		default:
			return webui.RefreshOutcome{Status: statusUnsupportedType,
				Text: "usage scraping is implemented for ollama-cloud, ollama-cloud-web and firecrawl accounts"}
		}
		if err := store.PutAccountUsage(ctx, accountID, *blob); err != nil {
			return webui.RefreshOutcome{Status: http.StatusInternalServerError, Text: "usage blob persist failed"}
		}
		return webui.RefreshOutcome{OK: true}
	}
}

// fetchFirecrawlUsage calls the documented GET /v2/team/credit-usage
// endpoint and maps it onto the Quota card's blob. The client is the
// guarded one; baseURL is the account's optional self-hosted override
// (empty selects the Firecrawl default) and apiKey is the same credential
// the emulator uses.
func fetchFirecrawlUsage(ctx context.Context, baseURL, apiKey string, client *http.Client) (*storage.AccountUsageBlob, error) {
	fc := firecrawl.New(baseURL, apiKey, client)
	resp, err := fc.CreditUsage(ctx)
	if err != nil {
		return nil, err
	}
	if resp.Data.RemainingCredits == nil && resp.Data.PlanCredits == nil {
		return nil, errors.New("firecrawl credit usage carries no credit counts")
	}
	reset := parseRFC3339Unix(resp.Data.BillingPeriodEnd)
	return &storage.AccountUsageBlob{
		FetchedAt:        time.Now().Unix(),
		RemainingCredits: resp.Data.RemainingCredits,
		PlanCredits:      resp.Data.PlanCredits,
		CreditsReset:     reset,
		Windows: []storage.UsageWindow{{
			Key: "credits", Label: "Credits", Kind: "credits", Unit: "credits",
			Remaining: resp.Data.RemainingCredits, Limit: resp.Data.PlanCredits,
			ResetAt: reset, Source: "firecrawl_credit_usage",
		}},
	}, nil
}

// parseRFC3339Unix parses the documented billing-period instant; an empty
// or malformed value is 0 (unknown), never a guessed time.
func parseRFC3339Unix(s string) int64 {
	if s == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return 0
	}
	return t.Unix()
}

// truncateProbeError bounds error text (defense in depth; the prober
// builds its own messages and never embeds cookie or body material).
func truncateProbeError(msg string) string {
	const cap = 200
	if len(msg) > cap {
		return msg[:cap]
	}
	return msg
}
