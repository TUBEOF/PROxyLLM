package webui

// GET /api/admin/logs/stream (Logs-page redesign): the admin
// log SSE. Wire: `event: hello` (ack) → `event: running` (the in-flight
// snapshot; every snapshot REPLACES the previous list) → `event: log` rows
// (new ones via the store cursor, resumable client-side) → 15 s `: ping`
// heartbeats. GET is immune to the CSRF layer (session cookie suffices —
// native EventSource works without headers); the connect keeps the admin
// session warm (TouchSession on the middleware path) — documented side
// effect in docs/api/errors.md.
//
// Backpressure mirrors internal/translate/sse doctrine: a slow/dead client
// is dropped on the first failed flush — it never becomes the proxy's
// backpressure; EventSource auto-reconnect restores state.

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/tubeof/proxyllm/internal/auth"
	"github.com/tubeof/proxyllm/internal/reqlog"
	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/translate/sse"
)

const (
	logStreamHeartbeatDefault = 15 * time.Second
	logStreamBackfill         = 200 // rows per cursor drain batch
)

// sessionAlive re-checks the admin session on a heartbeat. A missing row
// (logout, password-change revocation) or an expired window closes the
// stream; a store error fails closed.
func (a *AdminAPI) sessionAlive(r *http.Request) bool {
	idHash := auth.SessionIDHashFromContext(r.Context())
	if idHash == "" {
		// No session in context: auth-disabled wiring or a direct handler
		// test. The middleware has already gated the route in production.
		return true
	}
	sess, err := a.store.GetSession(r.Context(), idHash)
	if err != nil {
		return false
	}
	// Use the API's clock: tests pin it, and production's default is the
	// same Unix-seconds source the middleware uses.
	return !auth.SessionExpired(sess, a.now())
}

// streamLogs serves the live log SSE stream.
func (a *AdminAPI) streamLogs(w http.ResponseWriter, r *http.Request) {
	if a.stream == nil {
		writeError(w, http.StatusServiceUnavailable, "live log stream not wired")
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	swr := sse.NewWriter(w)
	swr.WriteHeader(http.StatusOK)

	events, cancel := a.stream.Subscribe(r.Context())
	defer cancel()

	// hello + initial running snapshot; the page fetch backfills history,
	// the stream only carries the tail (new rows via the cursor below).
	if err := swr.Event("hello", `{"ok":true}`); err != nil {
		return
	}
	if err := a.sendRunning(swr, events); err != nil {
		return
	}

	// Client cursor: the newest row id seen; wakes drain the store tail.
	cursor := int64(0)
	if latest, err := a.store.ListRequestLogsAfter(r.Context(), storage.RequestLogFilter{}, 1, 0); err == nil && len(latest) > 0 {
		cursor = latest[0].ID // existing rows arrive via the page fetch
	}

	heartbeat := a.streamHeartbeat
	if heartbeat <= 0 {
		heartbeat = logStreamHeartbeatDefault
	}
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			// Revocation must reach an already-open stream: logout deletes
			// the session row, expiry and password changes invalidate it.
			// The middleware checked only at connect time.
			if !a.sessionAlive(r) {
				return
			}
			if err := swr.Comment("ping"); err != nil {
				return
			}
			fl.Flush()
		case <-a.stream.Wait():
			// Display projections for this wake. Built once per wake rather
			// than per row: an account renamed while the stream is open is
			// picked up on the next event, without paying two config-table
			// reads for every row a busy proxy emits.
			names := a.logNameProjection(r.Context())
			// Drain the store tail first (durable rows — loss-tolerant:
			// a missed wake only delays them).
			for {
				rows, err := a.store.ListRequestLogsAfter(r.Context(), storage.RequestLogFilter{}, logStreamBackfill, cursor)
				if err != nil || len(rows) == 0 {
					break
				}
				for _, row := range rows {
					if row.ID > cursor {
						cursor = row.ID
					}
					if err := sendLog(swr, enrichLogRow(names, reqlog.LogRow{
						ID: row.ID, Timestamp: row.Timestamp, ClientKeyID: row.ClientKeyID,
						ProviderID: row.ProviderID, Model: row.Model, Status: row.Status,
						LatencyMS: row.LatencyMS, Usage: row.Usage, RouteTrace: row.RouteTrace,
						ConversationID: row.ConversationID, Protocol: row.Protocol,
						Features: row.Features, ErrorRedacted: row.ErrorRedacted,
						TTFTMS: row.TTFTMS, GenerationMS: row.GenerationMS,
						StopReason: row.StopReason, ServedModel: row.ServedModel,
						CacheCreationTokens: row.CacheCreationTokens, ReasoningTokens: row.ReasoningTokens,
						WebSearchRequests: row.WebSearchRequests, WebFetchRequests: row.WebFetchRequests,
						ToolCalls: row.ToolCalls, ErrorClass: row.ErrorClass,
						UsageInputCacheScope: row.UsageInputCacheScope,
					})); err != nil {
						return
					}
				}
				if len(rows) < logStreamBackfill {
					break
				}
			}
			fl.Flush()
			// Hub events (running snapshots + finished rows published since
			// the last wake).
			if err := a.drainHub(swr, names, events); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

// enrichLogRow fills a row's display projections, so a row delivered live
// renders exactly like the same row after the next page fetch (a raw
// reqlog.LogRow carries none).
func enrichLogRow(names logNames, row reqlog.LogRow) reqlog.LogRow {
	row.KeyName, row.KeyPrefix = names.keyDisplay(row.ClientKeyID)
	row.ProviderName = names.providerDisplay(row.ProviderID)
	row.ProviderKind = names.providerKind(row.ProviderID)
	return row
}

// drainHub pipes buffered hub events onto the wire (non-blocking — the
// Subscribe channel keeps the buffer; a full buffer means the hub will
// drop this subscriber per its own policy). A finished row is enriched
// with its display projections first (raw LogRows carry none).
func (a *AdminAPI) drainHub(swr *sse.Writer, names logNames, events <-chan reqlog.Event) error {
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				// The hub closed the subscriber (buffer overflow or client
				// disconnect): end this subscription. Without the ok check a
				// closed channel serves zero-value events forever.
				return nil
			}
			if ev.Kind == reqlog.EventLog && ev.Row != nil {
				row := enrichLogRow(names, *ev.Row)
				ev.Row = &row
			}
			if err := sendEvent(swr, ev); err != nil {
				return err
			}
		default:
			return nil
		}
	}
}

// sendRunning sends the CURRENT tracker snapshot (from a buffered running
// event — every snapshot replaces the previous list, so replaying the
// latest is equivalent to reading state).
func (a *AdminAPI) sendRunning(swr *sse.Writer, events <-chan reqlog.Event) error {
	var latest *reqlog.Event
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				// Closed subscriber: nothing else will arrive on it.
				return nil
			}
			if ev.Kind == reqlog.EventRunning {
				e := ev
				latest = &e
			}
			continue
		default:
		}
		break
	}
	if latest == nil {
		return nil
	}
	return sendEvent(swr, *latest)
}

// sendEvent marshals one hub event onto the wire.
func sendEvent(swr *sse.Writer, ev reqlog.Event) error {
	var name string
	var payload any
	switch ev.Kind {
	case reqlog.EventRunning:
		name, payload = "running", ev.Running
	case reqlog.EventLog:
		name, payload = "log", ev.Row
	default:
		return nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil // one bad row never kills the stream
	}
	return swr.Event(name, string(raw))
}

// sendLog marshals and sends one `log` event.
func sendLog(swr *sse.Writer, row reqlog.LogRow) error {
	raw, err := json.Marshal(row)
	if err != nil {
		return nil
	}
	return swr.Event("log", string(raw))
}
