package cache

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// The suite runs against a real Redis: the cache's whole contract is how
// Redis stores, expires and evicts, which a fake would only restate. CI
// provides the service; a developer machine uses REDIS_URL or the local
// default. Each test uses its own client-key prefix and removes only the
// keys under it, so parallel tests and other tenants of the instance are
// never touched.

var testSeq atomic.Int64

// newTestCache returns a cache pointed at the shared test Redis and a
// client-key scope unique to the calling test. The scope's keys are removed
// when the test ends.
func newTestCache(t *testing.T) (*Cache, string) {
	t.Helper()
	url := os.Getenv("REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:6379/0"
	}
	c, err := New(url, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	clientKeyID := "cache-test-" + strconv.FormatInt(testSeq.Add(1), 10)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// A miss on a fresh scope proves the service answers; without it every
	// later assertion would blame the cache for a missing Redis.
	if _, _, err := c.Get(ctx, clientKeyID, "probe"); err != nil {
		t.Fatalf("Redis (REDIS_URL or the local default) is not reachable: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c.deleteScope(ctx, clientKeyID)
		_ = c.Close()
	})
	return c, clientKeyID
}

// deleteScope removes every key a client-key scope owns, scanning by the
// scope's own prefix — never FLUSHDB, which would wipe every other tenant.
func (c *Cache) deleteScope(ctx context.Context, clientKeyID string) {
	for key := range c.rdb.Scan(ctx, 0, Key(clientKeyID, "*"), 100).Iterator().Vals(ctx) {
		_ = c.rdb.Del(ctx, key).Err()
	}
}

func TestCache_RoundTrip(t *testing.T) {
	c, key := newTestCache(t)
	ctx := context.Background()
	payload := []byte(`{"URL":"https://example.com/","Data":"body"}`)

	if err := c.Put(ctx, key, "call-1", payload); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, found, err := c.Get(ctx, key, "call-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !found {
		t.Fatal("Get after Put did not find the entry")
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("Get = %q, want %q", got, payload)
	}

	// A tool call the cache never saw is a miss, not an error.
	if _, found, err := c.Get(ctx, key, "never-stored"); err != nil || found {
		t.Errorf("unknown call: found=%v err=%v, want miss without error", found, err)
	}
}

func TestCache_TTL(t *testing.T) {
	c, key := newTestCache(t)
	ctx := context.Background()

	if err := c.Put(ctx, key, "call-1", []byte("payload")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	ttl, err := c.rdb.TTL(ctx, Key(key, "call-1")).Result()
	if err != nil {
		t.Fatalf("TTL: %v", err)
	}
	// A stored result expires one day after the tool call that produced it.
	if ttl < DefaultTTL-time.Minute || ttl > DefaultTTL {
		t.Errorf("TTL = %v, want about %v", ttl, DefaultTTL)
	}

	// Expiry is observable within a test-sized window when the TTL is short.
	c.ttl = 100 * time.Millisecond
	if err := c.Put(ctx, key, "call-2", []byte("short-lived")); err != nil {
		t.Fatalf("Put short TTL: %v", err)
	}
	if _, found, err := c.Get(ctx, key, "call-2"); err != nil || !found {
		t.Fatalf("entry missing before its TTL: found=%v err=%v", found, err)
	}
	time.Sleep(250 * time.Millisecond)
	if _, found, err := c.Get(ctx, key, "call-2"); err != nil || found {
		t.Errorf("entry outlived its TTL: found=%v err=%v", found, err)
	}
}

func TestCache_SizeLimit(t *testing.T) {
	c, key := newTestCache(t)
	ctx := context.Background()

	exact := bytes.Repeat([]byte("x"), MaxEntrySize)
	if err := c.Put(ctx, key, "exact", exact); err != nil {
		t.Fatalf("a %d-byte entry must be stored: %v", MaxEntrySize, err)
	}
	if _, found, err := c.Get(ctx, key, "exact"); err != nil || !found {
		t.Errorf("boundary entry missing: found=%v err=%v", found, err)
	}

	oversized := bytes.Repeat([]byte("x"), MaxEntrySize+1)
	err := c.Put(ctx, key, "oversized", oversized)
	if !errors.Is(err, ErrEntryTooLarge) {
		t.Fatalf("oversized Put = %v, want ErrEntryTooLarge", err)
	}
	if _, found, err := c.Get(ctx, key, "oversized"); err != nil || found {
		t.Errorf("an entry above the limit was stored: found=%v err=%v", found, err)
	}
}

func TestCache_KeyIsolation(t *testing.T) {
	c, key := newTestCache(t)
	ctx := context.Background()

	if err := c.Put(ctx, key, "shared-call", []byte("one client's page")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	// The same tool-call ID under another client key is a different entry:
	// one client's page content never leaks into another's conversation.
	if _, found, err := c.Get(ctx, key+"-other", "shared-call"); err != nil || found {
		t.Errorf("other client key read the entry: found=%v err=%v", found, err)
	}
	if _, found, err := c.Get(ctx, key, "shared-call-2"); err != nil || found {
		t.Errorf("other tool call read the entry: found=%v err=%v", found, err)
	}
}

// Cleanup must be scoped to the test's own keys: a FLUSHDB would wipe a
// shared instance's other tenants.
func TestCache_CleanupIsScopedToTheTestKeys(t *testing.T) {
	c, key := newTestCache(t)
	ctx := context.Background()

	const foreign = "cache-test-foreign-key"
	if err := c.rdb.Set(ctx, foreign, "keep", time.Minute).Err(); err != nil {
		t.Fatalf("seed foreign key: %v", err)
	}
	t.Cleanup(func() {
		_ = c.rdb.Del(context.Background(), foreign).Err()
	})
	if err := c.Put(ctx, key, "call-1", []byte("test data")); err != nil {
		t.Fatalf("Put: %v", err)
	}

	c.deleteScope(ctx, key)

	if _, found, _ := c.Get(ctx, key, "call-1"); found {
		t.Error("cleanup left a test key behind")
	}
	if v, err := c.rdb.Get(ctx, foreign).Result(); err != nil || v != "keep" {
		t.Errorf("cleanup removed a foreign key: %q err=%v", v, err)
	}
}

func TestCache_RedisUnavailable(t *testing.T) {
	// A dead service is an error, never a panic: the caller degrades to
	// serving without cached results.
	c, err := New("redis://127.0.0.1:1/0", nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, _, err := c.Get(ctx, "client", "call"); err == nil {
		t.Error("Get against an unreachable Redis must return an error")
	}
	if err := c.Put(ctx, "client", "call", []byte("payload")); err == nil {
		t.Error("Put against an unreachable Redis must return an error")
	}

	// A URL that is not a Redis URL is refused at construction.
	if _, err := New("http://127.0.0.1:6379/0", nil); err == nil {
		t.Error("New must reject a non-Redis URL scheme")
	}
}
