package server

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/storage"
)

// The retention clamp: a window at the maximum (3650 days) passes through
// unclamped, a value past it clamps to the same bound — the cutoff never
// overflows into the future, which would delete every row.
func TestRunRetention_WindowAtTheBound(t *testing.T) {
	ctx := context.Background()
	day := int64(24 * time.Hour / time.Second)
	for _, tc := range []struct {
		name  string
		value string
	}{
		{"exactly at the bound passes through", "3650"},
		{"just past the bound clamps", "3651"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openServerStore(t)
			if err := st.SetConfigValue(ctx, payloadRetentionKey, tc.value); err != nil {
				t.Fatalf("set payload window: %v", err)
			}
			if err := st.SetConfigValue(ctx, requestLogRetentionKey, tc.value); err != nil {
				t.Fatalf("set log window: %v", err)
			}
			now := time.Now().Unix()
			idNew, err := st.InsertRequestLog(ctx, storage.RequestLog{Timestamp: now - day, Status: 200})
			if err != nil {
				t.Fatalf("insert: %v", err)
			}
			idOld, err := st.InsertRequestLog(ctx, storage.RequestLog{Timestamp: now - 3651*day, Status: 200})
			if err != nil {
				t.Fatalf("insert: %v", err)
			}

			retentionSweep(ctx, st, slog.New(slog.DiscardHandler))

			ids := logIDs(t, ctx, st)
			if !ids[idNew] {
				t.Errorf("a 1-day-old row was pruned by a %s-day window", tc.value)
			}
			if ids[idOld] {
				t.Errorf("a 3651-day-old row survived the bound")
			}
		})
	}
}
