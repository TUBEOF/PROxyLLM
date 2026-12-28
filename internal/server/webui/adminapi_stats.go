// Admin statistics and pricing endpoints: the aggregate over request_logs
// (totals, UTC time buckets, breakdowns, estimated cost) and the editable
// USD price table the estimate is computed against. Both are additive to the
// existing /logs and /usage contracts.
package webui

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/tubeof/proxyllm/internal/storage"
)

// parseStatusClass validates "Nxx" (N in 1..5); "" means no constraint.
func parseStatusClass(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	if len(s) != 3 || s[1] != 'x' || s[2] != 'x' || s[0] < '1' || s[0] > '5' {
		return 0, storage.ErrInvalid
	}
	return int(s[0] - '0'), nil
}

func validToolFilter(s string) bool {
	switch s {
	case "client", "web_search", "web_fetch", "web", "any":
		return true
	}
	return false
}

func (a *AdminAPI) getStats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since, err := strconv.ParseInt(q.Get("since"), 10, 64)
	if err != nil || since <= 0 {
		writeError(w, http.StatusBadRequest, "since is required (unix seconds)")
		return
	}
	until, err := strconv.ParseInt(q.Get("until"), 10, 64)
	if err != nil || until <= 0 {
		writeError(w, http.StatusBadRequest, "until is required (unix seconds)")
		return
	}
	if since > until {
		writeError(w, http.StatusBadRequest, "since must not be after until")
		return
	}
	bucket := q.Get("bucket")
	if bucket == "" {
		bucket = storage.StatsBucketHour
	}
	if bucket != storage.StatsBucketHour && bucket != storage.StatsBucketDay {
		writeError(w, http.StatusBadRequest, "invalid bucket (hour|day)")
		return
	}
	width, ok := storage.StatsBucketWidth(bucket)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid bucket (hour|day)")
		return
	}
	if (until-since)/width+1 > storage.MaxStatsBuckets {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("range exceeds %d %s buckets; narrow the range or use day buckets", storage.MaxStatsBuckets, bucket))
		return
	}
	limit, err := atoiDefault(q.Get("limit"), 100)
	if err != nil || limit < 1 {
		writeError(w, http.StatusBadRequest, "invalid limit")
		return
	}
	if limit > 500 {
		limit = 500
	}
	offset, err := atoiDefault(q.Get("offset"), 0)
	if err != nil || offset < 0 {
		writeError(w, http.StatusBadRequest, "invalid offset")
		return
	}
	status, err := atoiDefault(q.Get("status"), 0)
	if err != nil || status < 0 {
		writeError(w, http.StatusBadRequest, "invalid status")
		return
	}
	statusClass, err := parseStatusClass(q.Get("status_class"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid status_class (e.g. 2xx, 4xx, 5xx)")
		return
	}
	tool := q.Get("tool")
	if tool != "" && !validToolFilter(tool) {
		writeError(w, http.StatusBadRequest, "invalid tool (client|web_search|web_fetch|web|any)")
		return
	}
	filter := storage.RequestLogFilter{
		Since:       since,
		Until:       until,
		ProviderID:  q.Get("provider_id"),
		Model:       q.Get("model"),
		ServedModel: q.Get("served_model"),
		ClientKeyID: q.Get("client_key_id"),
		Protocol:    q.Get("protocol"),
		Status:      status,
		StatusClass: statusClass,
		Tool:        tool,
	}
	res, err := a.store.QueryStats(r.Context(), filter, bucket, limit, offset)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type pricingDTO struct {
	Provider                   string   `json:"provider"`
	Model                      string   `json:"model"`
	InputUSDPerMillion         *float64 `json:"input_usd_per_million"`
	OutputUSDPerMillion        *float64 `json:"output_usd_per_million"`
	CacheReadUSDPerMillion     *float64 `json:"cache_read_usd_per_million"`
	CacheCreationUSDPerMillion *float64 `json:"cache_creation_usd_per_million"`
	Source                     string   `json:"source"`
	UpdatedAt                  int64    `json:"updated_at"`
}

func pricingToDTO(p storage.ModelPrice) pricingDTO {
	return pricingDTO{
		Provider:                   p.Provider,
		Model:                      p.Model,
		InputUSDPerMillion:         p.InputUSDPerMillion,
		OutputUSDPerMillion:        p.OutputUSDPerMillion,
		CacheReadUSDPerMillion:     p.CacheReadUSDPerMillion,
		CacheCreationUSDPerMillion: p.CacheCreationUSDPerMillion,
		Source:                     p.Source,
		UpdatedAt:                  p.UpdatedAt,
	}
}

func (a *AdminAPI) listPricing(w http.ResponseWriter, r *http.Request) {
	rows, err := a.store.ListModelPricing(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	out := make([]pricingDTO, 0, len(rows))
	for _, p := range rows {
		out = append(out, pricingToDTO(p))
	}
	writeJSON(w, http.StatusOK, map[string]any{"pricing": out})
}

func (a *AdminAPI) putPricing(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider                   string   `json:"provider"`
		Model                      string   `json:"model"`
		InputUSDPerMillion         *float64 `json:"input_usd_per_million"`
		OutputUSDPerMillion        *float64 `json:"output_usd_per_million"`
		CacheReadUSDPerMillion     *float64 `json:"cache_read_usd_per_million"`
		CacheCreationUSDPerMillion *float64 `json:"cache_creation_usd_per_million"`
		Source                     string   `json:"source"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = "manual"
	}
	err := a.store.UpsertModelPricing(r.Context(), storage.ModelPrice{
		Provider:                   req.Provider,
		Model:                      req.Model,
		InputUSDPerMillion:         req.InputUSDPerMillion,
		OutputUSDPerMillion:        req.OutputUSDPerMillion,
		CacheReadUSDPerMillion:     req.CacheReadUSDPerMillion,
		CacheCreationUSDPerMillion: req.CacheCreationUSDPerMillion,
		Source:                     source,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *AdminAPI) deletePricing(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	provider := strings.TrimSpace(q.Get("provider"))
	model := strings.TrimSpace(q.Get("model"))
	if provider == "" || model == "" {
		writeError(w, http.StatusBadRequest, "provider and model are required")
		return
	}
	if err := a.store.DeleteModelPricing(r.Context(), provider, model); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
