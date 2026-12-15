// Package cache stores web-tool results in Redis, keyed by the client key
// that made the request and the tool call's ID. It is optional by design: a
// Redis outage degrades the proxy to serving without cached results, never to
// a failed request.
package cache

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/tubeof/proxyllm/internal/observability"
)

const (
	// DefaultTTL is how long a stored result stays available: one day after
	// the tool call that produced it.
	DefaultTTL = 24 * time.Hour

	// MaxEntrySize caps one stored result at 256 KiB. A larger result is
	// answered but not cached.
	MaxEntrySize = 256 << 10

	// keyPrefix versions the key space; a change to the stored shape bumps
	// it so old entries can never be decoded as the new one.
	keyPrefix = "proxyllm:tool:v1:"
)

// ErrEntryTooLarge is returned by Put when a payload exceeds MaxEntrySize;
// the entry is not stored and nothing else fails.
var ErrEntryTooLarge = errors.New("cache: entry exceeds 256 KiB")

// redactor masks secrets in the error text an outage reports.
var redactor = observability.NewRedactor()

// Cache is the Redis-backed tool-result store.
type Cache struct {
	rdb *redis.Client
	ttl time.Duration
	log *slog.Logger

	// down marks an outage already logged: the first failure reports, the
	// rest stay quiet, and a later success reports the recovery. Without it
	// a dead Redis would write one line per history part.
	down atomic.Bool
}

// New parses redisURL and returns a client. It does not connect: a Redis
// outage surfaces on the first Get or Put, so startup never depends on the
// cache being reachable.
func New(redisURL string, logger *slog.Logger) (*Cache, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		// The parse error quotes the raw URL, which may embed a password;
		// never wrap it into a message that can reach a log line.
		return nil, errors.New("cache: REDIS_URL is not a valid redis:// URL")
	}
	// A cache fails fast: a down or stalled Redis may cost a request a short
	// bounded wait, never a client timeout, and retrying a cache operation
	// buys nothing.
	opts.DialTimeout = time.Second
	opts.DialerRetries = 1
	opts.ReadTimeout = time.Second
	opts.WriteTimeout = time.Second
	opts.MaxRetries = -1
	return &Cache{rdb: redis.NewClient(opts), ttl: DefaultTTL, log: logger}, nil
}

// Key is the Redis key for one tool call: the client key identity and the
// tool call's ID. Tool call IDs are unique per conversation, so an entry is
// only ever read back inside the conversation that produced it.
func Key(clientKeyID, toolUseID string) string {
	return keyPrefix + clientKeyID + ":" + toolUseID
}

// Get returns the stored payload for one tool call. found is false when
// nothing is stored (never cached, expired, or evicted).
func (c *Cache) Get(ctx context.Context, clientKeyID, toolUseID string) (payload []byte, found bool, err error) {
	if c == nil || c.rdb == nil || clientKeyID == "" || toolUseID == "" {
		return nil, false, nil
	}
	payload, err = c.rdb.Get(ctx, Key(clientKeyID, toolUseID)).Bytes()
	if errors.Is(err, redis.Nil) {
		c.reportOK()
		return nil, false, nil
	}
	if err != nil {
		c.report(err)
		return nil, false, err
	}
	c.reportOK()
	return payload, true, nil
}

// Put stores one payload under the default TTL. A payload above
// MaxEntrySize is refused with ErrEntryTooLarge and not stored.
func (c *Cache) Put(ctx context.Context, clientKeyID, toolUseID string, payload []byte) error {
	if c == nil || c.rdb == nil || clientKeyID == "" || toolUseID == "" {
		return nil
	}
	if len(payload) > MaxEntrySize {
		return ErrEntryTooLarge
	}
	if err := c.rdb.Set(ctx, Key(clientKeyID, toolUseID), payload, c.ttl).Err(); err != nil {
		c.report(err)
		return err
	}
	c.reportOK()
	return nil
}

// Close releases the client's connections.
func (c *Cache) Close() error {
	if c == nil || c.rdb == nil {
		return nil
	}
	return c.rdb.Close()
}

// report logs the transition into an outage once, through the redactor like
// every other log site.
func (c *Cache) report(err error) {
	if c.log == nil || !c.down.CompareAndSwap(false, true) {
		return
	}
	c.log.Warn("redis tool-result cache unavailable — serving without cached results",
		"error", redactor.Redact(err.Error()))
}

// reportOK logs the recovery after an outage, once.
func (c *Cache) reportOK() {
	if c.log == nil || !c.down.CompareAndSwap(true, false) {
		return
	}
	c.log.Info("redis tool-result cache reachable again")
}
