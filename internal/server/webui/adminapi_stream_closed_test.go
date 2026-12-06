// The log-stream hub closes a slow subscriber's channel when its buffer
// overflows (reqlog's documented drop policy — close, don't stall the
// proxy). The SSE drain then reads that channel: a read without the `ok`
// flag delivers zero-value events forever, spinning a goroutine at the
// write rate of the (possibly slow) client. The drain must treat a closed
// channel as end-of-subscription.
package webui

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/reqlog"
	"github.com/tubeof/proxyllm/internal/translate/sse"
)

func TestDrainHub_ReturnsOnClosedSubscriberChannel(t *testing.T) {
	env := newAdminEnv(t)
	env.api.stream = reqlog.New()

	events, cancel := env.api.stream.Subscribe(context.Background())
	cancel() // the hub closes the channel: the subscriber is gone

	rec := httptest.NewRecorder()
	names := env.api.logNameProjection(context.Background())
	swr := sse.NewWriter(rec)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = env.api.drainHub(swr, names, events)
	}()
	select {
	case <-done:
		return
	case <-time.After(2 * time.Second):
		t.Fatalf("drainHub still running 2s after the channel closed (zero-value event spin)")
	}
}

func TestSendRunning_ReturnsOnClosedSubscriberChannel(t *testing.T) {
	env := newAdminEnv(t)
	env.api.stream = reqlog.New()

	events, cancel := env.api.stream.Subscribe(context.Background())
	cancel()

	rec := httptest.NewRecorder()
	swr := sse.NewWriter(rec)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = env.api.sendRunning(swr, events)
	}()
	select {
	case <-done:
		return
	case <-time.After(2 * time.Second):
		t.Fatalf("sendRunning still running 2s after the channel closed")
	}
}
