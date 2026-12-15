package server

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/config"
	"github.com/tubeof/proxyllm/internal/pgtest"
	"github.com/tubeof/proxyllm/internal/storage"
)

func openServerStore(t *testing.T) *storage.Store {
	t.Helper()
	st, err := storage.Open(config.StorageConfig{URL: pgtest.URL(t), DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// runRetentionOnce runs the sweep once (the body runRetention calls at startup
// and hourly) with a live context.
func runRetentionOnce(ctx context.Context, t *testing.T, st *storage.Store) {
	t.Helper()
	retentionSweep(ctx, st, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func putPayload(t *testing.T, ctx context.Context, st *storage.Store, ownerID, ts int64) {
	t.Helper()
	if err := st.PutRequestPayload(ctx, storage.RequestPayload{
		OwnerKind:     storage.PayloadOwnerRequest,
		OwnerID:       ownerID,
		TS:            ts,
		ClientRequest: `{"messages":[]}`,
	}); err != nil {
		t.Fatalf("put payload: %v", err)
	}
}

func logIDs(t *testing.T, ctx context.Context, st *storage.Store) map[int64]bool {
	t.Helper()
	rows, err := st.ListRequestLogs(ctx, 100)
	if err != nil {
		t.Fatalf("list request logs: %v", err)
	}
	ids := make(map[int64]bool, len(rows))
	for _, r := range rows {
		ids[r.ID] = true
	}
	return ids
}

func TestRunRetention_PrunesOnlyRowsPastTheWindow(t *testing.T) {
	ctx := t.Context()
	st := openServerStore(t)
	now := time.Now().Unix()
	day := int64(24 * time.Hour / time.Second)

	// Default windows: payload 7 days, request log 30 days.
	oldLog, err := st.InsertRequestLog(ctx, storage.RequestLog{Timestamp: now - 31*day, Status: 200})
	if err != nil {
		t.Fatalf("insert old log: %v", err)
	}
	newLog, err := st.InsertRequestLog(ctx, storage.RequestLog{Timestamp: now - 1*day, Status: 200})
	if err != nil {
		t.Fatalf("insert new log: %v", err)
	}
	putPayload(t, ctx, st, oldLog, now-8*day) // past the 7-day payload window
	putPayload(t, ctx, st, newLog, now-1*day)

	runRetentionOnce(ctx, t, st)

	if _, found, _ := st.GetRequestPayload(ctx, storage.PayloadOwnerRequest, oldLog); found {
		t.Error("an 8-day-old payload survived the 7-day window")
	}
	if _, found, _ := st.GetRequestPayload(ctx, storage.PayloadOwnerRequest, newLog); !found {
		t.Error("a 1-day-old payload was pruned inside the 7-day window")
	}
	ids := logIDs(t, ctx, st)
	if ids[oldLog] {
		t.Error("a 31-day-old request log survived the 30-day window")
	}
	if !ids[newLog] {
		t.Error("a 1-day-old request log was pruned inside the 30-day window")
	}
}

// An over-long window makes the duration multiplication wrap, which lands the
// cutoff in the future and deletes every row. The clamp must keep them.
func TestRunRetention_OverflowedWindowIsClamped(t *testing.T) {
	ctx := t.Context()
	st := openServerStore(t)
	if err := st.SetConfigValue(ctx, payloadRetentionKey, "200000"); err != nil {
		t.Fatalf("set payload window: %v", err)
	}
	if err := st.SetConfigValue(ctx, requestLogRetentionKey, "200000"); err != nil {
		t.Fatalf("set log window: %v", err)
	}
	now := time.Now().Unix()
	day := int64(24 * time.Hour / time.Second)
	id, err := st.InsertRequestLog(ctx, storage.RequestLog{Timestamp: now - 8*day, Status: 200})
	if err != nil {
		t.Fatalf("insert log: %v", err)
	}
	putPayload(t, ctx, st, id, now-8*day)

	runRetentionOnce(ctx, t, st)

	if _, found, _ := st.GetRequestPayload(ctx, storage.PayloadOwnerRequest, id); !found {
		t.Error("an overflowed window deleted a row instead of clamping")
	}
	if !logIDs(t, ctx, st)[id] {
		t.Error("an overflowed request-log window deleted a row instead of clamping")
	}
}

func TestRunRetention_InvalidWindowKeepsTheDefault(t *testing.T) {
	for _, value := range []string{"not-a-number", "-5", "0"} {
		t.Run(value, func(t *testing.T) {
			ctx := t.Context()
			st := openServerStore(t)
			if err := st.SetConfigValue(ctx, payloadRetentionKey, value); err != nil {
				t.Fatalf("set payload window: %v", err)
			}
			now := time.Now().Unix()
			day := int64(24 * time.Hour / time.Second)
			id, err := st.InsertRequestLog(ctx, storage.RequestLog{Timestamp: now - 1*day, Status: 200})
			if err != nil {
				t.Fatalf("insert log: %v", err)
			}
			putPayload(t, ctx, st, id, now-1*day)

			runRetentionOnce(ctx, t, st)

			// The 7-day default keeps a 1-day-old row; a negative window would
			// wrap the cutoff into the future and delete it.
			if _, found, _ := st.GetRequestPayload(ctx, storage.PayloadOwnerRequest, id); !found {
				t.Errorf("window %q changed the default and deleted a fresh row", value)
			}
		})
	}
}
