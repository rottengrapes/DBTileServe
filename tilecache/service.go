package tilecache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Config controls the tile pipeline. Zero values mean "disabled" for the
// optional parts (Redis, memory cache) and sensible defaults elsewhere.
type Config struct {
	Enabled         bool          // TILE_CACHE_ENABLED
	MemoryMaxBytes  int64         // TILE_MEMORY_CACHE_MAX_SIZE (0 disables L1)
	TTL             time.Duration // TILE_CACHE_TTL
	Redis           *Redis        // nil disables L2
	SingleFlight    bool          // TILE_SINGLEFLIGHT_ENABLED
	MaxConcurrency  int           // TILE_MAX_CONCURRENCY (0 = unlimited)
	Compression     bool          // TILE_COMPRESSION_ENABLED: store/serve gzip
	GenerateTimeout time.Duration // TILE_QUERY_TIMEOUT
	VersionRefresh  time.Duration // how often shared versions are re-read from Redis
}

// Source says where a tile came from.
type Source string

const (
	SourceL1        Source = "l1"
	SourceL2        Source = "l2"
	SourceGenerated Source = "generated"
	SourceShared    Source = "shared"   // joined another request's in-flight generation
	SourceUncached  Source = "uncached" // caching disabled or bypassed
)

// Key identifies a tile: connection + layer + z/x/y + a hash of everything
// else that changes the tile bytes (query parameters, encoding settings).
type Key struct {
	Conn, Layer string
	Z, X, Y     int
	Params      string // pre-hashed request/encoding parameters
	DBType      string // metrics label only
	NoCache     bool   // bypass L1/L2 for this request (still single-flighted and bounded)
}

// GenerateFunc produces raw MVT bytes for a tile.
type GenerateFunc func(ctx context.Context) ([]byte, error)

// ErrBusy is returned when a generation couldn't get a slot before its deadline.
var ErrBusy = errors.New("tile generation queue full")

// Service is the tile cache + generation pipeline.
type Service struct {
	cfg      Config
	mem      *Memory
	redis    *Redis
	versions *versions
	sem      chan struct{}

	mu      sync.Mutex
	flights map[string]*flight

	stats *cacheStats // hit/miss accounting (stats.go)
}

type flight struct {
	done    chan struct{}
	entry   *Entry
	src     Source
	err     error
	waiters int
	cancel  context.CancelFunc
}

// New builds a Service.
func New(cfg Config) *Service {
	if cfg.GenerateTimeout <= 0 {
		cfg.GenerateTimeout = 30 * time.Second
	}
	s := &Service{cfg: cfg, redis: cfg.Redis, flights: map[string]*flight{}, stats: newCacheStats()}
	if cfg.Enabled && cfg.MemoryMaxBytes > 0 {
		s.mem = NewMemory(cfg.MemoryMaxBytes, cfg.TTL)
	}
	if !cfg.Enabled {
		s.redis = nil
	}
	s.versions = newVersions(s.redis, cfg.VersionRefresh)
	if cfg.MaxConcurrency > 0 {
		s.sem = make(chan struct{}, cfg.MaxConcurrency)
	}
	return s
}

// Memory exposes the L1 cache (may be nil) for metrics.
func (s *Service) Memory() *Memory { return s.mem }

// Config returns the active configuration.
func (s *Service) Config() Config { return s.cfg }

func (s *Service) keyString(ctx context.Context, k Key) string {
	return fmt.Sprintf("t:%s:%s:%s:%d:%d:%d:%s", k.Conn, k.Layer, s.versions.current(ctx, k.Conn, k.Layer), k.Z, k.X, k.Y, k.Params)
}

// Get returns the tile for k: from L1, then L2, then by calling gen (once per
// key across concurrent callers when single-flight is on). Generated tiles
// are stored in L2 and L1 when caching is enabled. ctx cancellation releases
// this caller only; the shared generation is cancelled when no caller is
// waiting for it any more.
func (s *Service) Get(ctx context.Context, k Key, gen GenerateFunc) (*Entry, Source, error) {
	e, src, err := s.get(ctx, k, gen)
	s.record(k, src, err)
	return e, src, err
}

func (s *Service) get(ctx context.Context, k Key, gen GenerateFunc) (*Entry, Source, error) {
	key := s.keyString(ctx, k)
	if s.mem != nil && !k.NoCache {
		t0 := time.Now()
		e, ok := s.mem.Get(key)
		d := time.Since(t0)
		cacheLookupSeconds.WithLabelValues("l1").Observe(d.Seconds())
		s.observeLookup(k.Conn, "l1", ok, d)
		if ok {
			cacheRequests.WithLabelValues("l1", "hit").Inc()
			tileSource.WithLabelValues(string(SourceL1)).Inc()
			return e, SourceL1, nil
		}
		cacheRequests.WithLabelValues("l1", "miss").Inc()
	}

	if !s.cfg.SingleFlight {
		genCtx, cancel := context.WithTimeout(ctx, s.cfg.GenerateTimeout)
		defer cancel()
		return s.lookupOrGenerate(genCtx, key, k, gen)
	}

	s.mu.Lock()
	if f, ok := s.flights[key]; ok {
		f.waiters++
		s.mu.Unlock()
		e, _, err := s.wait(ctx, f)
		if err == nil {
			tileSource.WithLabelValues(string(SourceShared)).Inc()
		}
		return e, SourceShared, err
	}
	genCtx, cancel := context.WithTimeout(context.Background(), s.cfg.GenerateTimeout)
	f := &flight{done: make(chan struct{}), waiters: 1, cancel: cancel}
	s.flights[key] = f
	s.mu.Unlock()

	go func() {
		defer cancel()
		f.entry, f.src, f.err = s.lookupOrGenerate(genCtx, key, k, gen)
		s.mu.Lock()
		delete(s.flights, key)
		s.mu.Unlock()
		close(f.done)
	}()
	return s.wait(ctx, f)
}

func (s *Service) wait(ctx context.Context, f *flight) (*Entry, Source, error) {
	select {
	case <-f.done:
		return f.entry, f.src, f.err
	case <-ctx.Done():
		s.mu.Lock()
		f.waiters--
		if f.waiters == 0 {
			f.cancel() // nobody wants this tile any more
		}
		s.mu.Unlock()
		return nil, "", ctx.Err()
	}
}

// lookupOrGenerate checks L2, then generates and stores.
func (s *Service) lookupOrGenerate(ctx context.Context, key string, k Key, gen GenerateFunc) (*Entry, Source, error) {
	if s.redis != nil && !k.NoCache {
		t0 := time.Now()
		e, ok := s.redis.Get(ctx, key)
		d := time.Since(t0)
		cacheLookupSeconds.WithLabelValues("l2").Observe(d.Seconds())
		s.observeLookup(k.Conn, "l2", ok, d)
		if ok {
			cacheRequests.WithLabelValues("l2", "hit").Inc()
			tileSource.WithLabelValues(string(SourceL2)).Inc()
			if s.mem != nil {
				s.mem.Set(key, e)
			}
			return e, SourceL2, nil
		}
		cacheRequests.WithLabelValues("l2", "miss").Inc()
	}
	e, err := s.run(ctx, k, gen)
	if err != nil {
		return nil, SourceGenerated, err
	}
	if !s.cfg.Enabled || k.NoCache {
		tileSource.WithLabelValues(string(SourceUncached)).Inc()
		return e, SourceUncached, nil
	}
	tileSource.WithLabelValues(string(SourceGenerated)).Inc()
	if s.redis != nil {
		// Detached from ctx: the tile is already generated, so keep it even if
		// the requester disconnected.
		sctx, cancel := context.WithTimeout(context.Background(), time.Second)
		s.redis.Set(sctx, key, e)
		cancel()
	}
	if s.mem != nil {
		s.mem.Set(key, e)
	}
	return e, SourceGenerated, nil
}

// run generates a tile under the concurrency limit; ctx carries the timeout.
func (s *Service) run(ctx context.Context, k Key, gen GenerateFunc) (*Entry, error) {
	if s.sem != nil {
		t0 := time.Now()
		select {
		case s.sem <- struct{}{}:
			defer func() { <-s.sem }()
		case <-ctx.Done():
			s.countErr(ctx.Err())
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, ErrBusy
			}
			return nil, ctx.Err()
		}
		queueSeconds.Observe(time.Since(t0).Seconds())
	}
	inflight.Inc()
	t0 := time.Now()
	raw, err := gen(ctx)
	inflight.Dec()
	if err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("%w: %v", ctx.Err(), err)
		}
		s.countErr(err)
		return nil, err
	}
	genTime := time.Since(t0)
	generationSeconds.WithLabelValues(k.DBType).Observe(genTime.Seconds())
	s.observeGeneration(k.Conn, genTime)
	tileBytes.Observe(float64(len(raw)))
	return NewEntry(raw, s.cfg.Compression)
}

func (s *Service) countErr(err error) {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		generationErrors.WithLabelValues("timeout").Inc()
	case errors.Is(err, context.Canceled):
		generationErrors.WithLabelValues("canceled").Inc()
	default:
		generationErrors.WithLabelValues("error").Inc()
	}
}

// Invalidate makes cached tiles unreachable: a whole connection (layer ""),
// one layer, or everything (conn ""). Takes effect immediately on this
// worker; with Redis, on every worker within VersionRefresh.
func (s *Service) Invalidate(ctx context.Context, conn, layer string) error {
	switch {
	case conn == "":
		if s.mem != nil {
			s.mem.Clear()
		}
		return s.versions.bump(ctx, scopeGlobal)
	case layer == "":
		return s.versions.bump(ctx, connScope(conn))
	default:
		return s.versions.bump(ctx, layerScope(conn, layer))
	}
}
