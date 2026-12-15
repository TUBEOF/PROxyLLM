package modelsync

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/config"
	"github.com/tubeof/proxyllm/internal/pgtest"
	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/storage"
)

func schedulerStore(t *testing.T) *storage.Store {
	t.Helper()
	st, err := storage.Open(config.StorageConfig{URL: pgtest.URL(t), DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// NewScheduler wires the parts; Run performs the startup sync, records its
// state and returns promptly once the context is canceled — the ticker
// interval is hours, the startup run is what the test observes.
func TestScheduler_StartupSyncThenCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	st := schedulerStore(t)
	syncer := New(st, provider.NewRegistry(), slog.New(slog.DiscardHandler))
	s := NewScheduler(syncer, st, slog.New(slog.DiscardHandler))

	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()

	// The startup tick is default-ENABLED (the sync is on unless the
	// operator opted out): the run persists its state KV.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok, _ := st.GetConfigValue(ctx, "model_sync_state"); ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, ok, _ := st.GetConfigValue(ctx, "model_sync_state"); !ok {
		t.Fatal("the startup sync never recorded its state")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}

// The operator's opt-out is honored at the tick: with the switch explicitly
// "0", the startup run never touches the syncer's state.
func TestScheduler_DisabledSyncRunsNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	st := schedulerStore(t)
	if err := st.SetModelSyncEnabled(ctx, false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	syncer := New(st, provider.NewRegistry(), slog.New(slog.DiscardHandler))
	s := NewScheduler(syncer, st, slog.New(slog.DiscardHandler))

	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done

	if _, ok, _ := st.GetConfigValue(ctx, "model_sync_state"); ok {
		t.Error("a disabled sync wrote state — the switch was ignored")
	}
}
