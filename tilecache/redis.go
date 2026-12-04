package tilecache

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	log "github.com/sirupsen/logrus"
)

// Redis is the shared L2 cache. Every call uses a short timeout, and after a
// failure Redis is bypassed for a cool-down period, so a slow or unavailable
// Redis degrades the service to L1 + database instead of stalling requests.
type Redis struct {
	client    *redis.Client
	ttl       time.Duration
	opTimeout time.Duration
	coolDown  time.Duration
	prefix    string
	downUntil atomic.Int64 // unix nanos; 0 = healthy
	errCount  atomic.Uint64
	logMu     sync.Mutex
	lastLog   time.Time
}

// RedisOptions configures the L2 cache.
type RedisOptions struct {
	URL       string
	TTL       time.Duration
	PoolSize  int
	OpTimeout time.Duration // per command (default 100ms)
	CoolDown  time.Duration // bypass period after an error (default 5s)
	Prefix    string        // key namespace (default "dbt:")
}

// NewRedis connects to Redis. A failed initial ping is not fatal: the cache
// starts in the bypassed state and retries after the cool-down.
func NewRedis(o RedisOptions) (*Redis, error) {
	opt, err := redis.ParseURL(o.URL)
	if err != nil {
		return nil, err
	}
	if o.OpTimeout <= 0 {
		o.OpTimeout = 100 * time.Millisecond
	}
	if o.CoolDown <= 0 {
		o.CoolDown = 5 * time.Second
	}
	if o.Prefix == "" {
		o.Prefix = "dbt:"
	}
	if o.PoolSize > 0 {
		opt.PoolSize = o.PoolSize
	}
	opt.DialTimeout = 2 * o.OpTimeout
	opt.ReadTimeout = o.OpTimeout
	opt.WriteTimeout = o.OpTimeout
	opt.PoolTimeout = o.OpTimeout
	opt.MaxRetries = 0 // the circuit breaker handles failures; retries would multiply latency
	r := &Redis{client: redis.NewClient(opt), ttl: o.TTL, opTimeout: o.OpTimeout, coolDown: o.CoolDown, prefix: o.Prefix}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := r.client.Ping(ctx).Err(); err != nil {
		r.fail("ping", err)
	}
	return r, nil
}

// Available reports whether Redis is currently being used.
func (r *Redis) Available() bool {
	until := r.downUntil.Load()
	return until == 0 || time.Now().UnixNano() >= until
}

// Errors returns the cumulative number of failed Redis operations.
func (r *Redis) Errors() uint64 { return r.errCount.Load() }

func (r *Redis) fail(op string, err error) {
	redisErrors.WithLabelValues(op).Inc()
	r.errCount.Add(1)
	r.downUntil.Store(time.Now().Add(r.coolDown).UnixNano())
	r.logMu.Lock()
	defer r.logMu.Unlock()
	if time.Since(r.lastLog) > 30*time.Second { // don't flood logs during an outage
		r.lastLog = time.Now()
		log.Warnf("[tilecache] redis %s failed, using memory cache only for %s: %v", op, r.coolDown, err)
	}
}

func (r *Redis) ok() { r.downUntil.Store(0) }

func (r *Redis) opCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, r.opTimeout)
}

// Get returns the cached entry, (nil, false) on a miss or when Redis is down.
func (r *Redis) Get(ctx context.Context, key string) (*Entry, bool) {
	if !r.Available() {
		return nil, false
	}
	c, cancel := r.opCtx(ctx)
	defer cancel()
	b, err := r.client.Get(c, r.prefix+key).Bytes()
	if errors.Is(err, redis.Nil) {
		r.ok()
		return nil, false
	}
	if err != nil {
		if ctx.Err() == nil { // client went away: not Redis' fault
			r.fail("get", err)
		}
		return nil, false
	}
	r.ok()
	e, err := unmarshalEntry(b)
	if err != nil {
		return nil, false
	}
	return e, true
}

// Set stores the entry with the configured TTL (best effort).
func (r *Redis) Set(ctx context.Context, key string, e *Entry) {
	if !r.Available() {
		return
	}
	c, cancel := r.opCtx(ctx)
	defer cancel()
	if err := r.client.Set(c, r.prefix+key, e.marshal(), r.ttl).Err(); err != nil {
		r.fail("set", err)
		return
	}
	r.ok()
}

// GetVersion reads a data-version counter (0 if absent).
func (r *Redis) GetVersion(ctx context.Context, scope string) (uint64, error) {
	if !r.Available() {
		return 0, errors.New("redis unavailable")
	}
	c, cancel := r.opCtx(ctx)
	defer cancel()
	s, err := r.client.Get(c, r.prefix+"ver:"+scope).Result()
	if errors.Is(err, redis.Nil) {
		r.ok()
		return 0, nil
	}
	if err != nil {
		r.fail("version", err)
		return 0, err
	}
	r.ok()
	return strconv.ParseUint(s, 10, 64)
}

// GetVersions reads several data-version counters in one round trip.
func (r *Redis) GetVersions(ctx context.Context, scopes ...string) ([]uint64, error) {
	if !r.Available() {
		return nil, errors.New("redis unavailable")
	}
	keys := make([]string, len(scopes))
	for i, s := range scopes {
		keys[i] = r.prefix + "ver:" + s
	}
	c, cancel := r.opCtx(ctx)
	defer cancel()
	vals, err := r.client.MGet(c, keys...).Result()
	if err != nil {
		r.fail("version", err)
		return nil, err
	}
	r.ok()
	out := make([]uint64, len(vals))
	for i, v := range vals {
		if s, ok := v.(string); ok {
			out[i], _ = strconv.ParseUint(s, 10, 64)
		}
	}
	return out, nil
}

// IncrVersion atomically bumps a data-version counter shared by all workers.
func (r *Redis) IncrVersion(ctx context.Context, scope string) (uint64, error) {
	c, cancel := context.WithTimeout(ctx, 5*r.opTimeout)
	defer cancel()
	v, err := r.client.Incr(c, r.prefix+"ver:"+scope).Uint64()
	if err != nil {
		r.fail("invalidate", err)
		return 0, err
	}
	r.ok()
	return v, nil
}

// ServerInfo returns selected fields of Redis INFO (memory, stats, keyspace).
// These are SERVER-WIDE values: they include every client and key of that
// Redis instance, not only this service's tiles, so they must never be used
// as benchmark cache hit/miss counts (use Service.Stats deltas for that).
func (r *Redis) ServerInfo(ctx context.Context) (map[string]string, error) {
	c, cancel := context.WithTimeout(ctx, 5*r.opTimeout)
	defer cancel()
	raw, err := r.client.Info(c, "memory", "stats", "keyspace").Result()
	if err != nil {
		return nil, err
	}
	want := map[string]bool{
		"used_memory": true, "maxmemory": true, "maxmemory_policy": true,
		"evicted_keys": true, "expired_keys": true, "keyspace_hits": true, "keyspace_misses": true,
	}
	out := map[string]string{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if want[k] || strings.HasPrefix(k, "db") {
			out[k] = v
		}
	}
	return out, nil
}

// Close releases the connection pool.
func (r *Redis) Close() error { return r.client.Close() }
