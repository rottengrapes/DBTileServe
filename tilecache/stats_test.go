package tilecache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These tests pin down the cache behaviour the benchmark relies on: what is a
// hit, what is a miss, which request attributes produce independent cache
// keys, and that the counters exposed by /api/cache/stats match what the
// service actually did.

func newCachingService() *Service {
	return New(Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Hour, SingleFlight: true, Compression: true})
}

func mustSource(t *testing.T, s *Service, k Key, body string, calls *atomic.Int32, want Source) {
	t.Helper()
	_, src, err := s.Get(context.Background(), k, gen(body, calls))
	if err != nil {
		t.Fatalf("%+v: unexpected error %v", k, err)
	}
	if src != want {
		t.Fatalf("%+v: source %q, want %q", k, src, want)
	}
}

func TestCacheFirstRequestMissSecondRequestHit(t *testing.T) {
	s := newCachingService()
	var calls atomic.Int32
	k := key("bench_pg", "public.bench_points", 10, 723, 458)

	mustSource(t, s, k, "tile", &calls, SourceGenerated) // MISS
	c := s.Stats().Global
	if c.Misses != 1 || c.Hits != 0 || c.Generated != 1 {
		t.Fatalf("after first request: %+v", c)
	}

	mustSource(t, s, k, "tile", &calls, SourceL1) // HIT
	c = s.Stats().Global
	if c.Hits != 1 || c.L1Hits != 1 || c.Misses != 1 || c.Requests != 2 {
		t.Fatalf("after second request: %+v", c)
	}
	if calls.Load() != 1 {
		t.Fatalf("a hit must not query the database, generations=%d", calls.Load())
	}
	if c.HitRatioPct == nil || *c.HitRatioPct != 50 {
		t.Fatalf("hit ratio = %v, want 50", c.HitRatioPct)
	}
}

func TestCacheDifferentTileCoordinatesMiss(t *testing.T) {
	s := newCachingService()
	var calls atomic.Int32
	mustSource(t, s, key("c", "l", 10, 1, 1), "a", &calls, SourceGenerated)
	mustSource(t, s, key("c", "l", 10, 1, 2), "b", &calls, SourceGenerated) // other y
	mustSource(t, s, key("c", "l", 10, 2, 1), "c", &calls, SourceGenerated) // other x
	mustSource(t, s, key("c", "l", 11, 1, 1), "d", &calls, SourceGenerated) // other z
	if calls.Load() != 4 {
		t.Fatalf("each coordinate needs its own tile, generations=%d", calls.Load())
	}
}

func TestCacheDifferentFiltersLayersConnectionsMiss(t *testing.T) {
	s := newCachingService()
	var calls atomic.Int32
	base := key("c", "public.parcels", 12, 5, 5)

	filtered := base
	filtered.Params = "hash-of-?status=active"
	otherFilter := base
	otherFilter.Params = "hash-of-?status=retired"
	otherLayer := key("c", "public.roads", 12, 5, 5)
	otherConn := key("c2", "public.parcels", 12, 5, 5)

	for _, k := range []Key{base, filtered, otherFilter, otherLayer, otherConn} {
		mustSource(t, s, k, fmt.Sprintf("%s|%s|%s", k.Conn, k.Layer, k.Params), &calls, SourceGenerated)
	}
	// Every variant is now cached independently and returns its own bytes.
	for _, k := range []Key{base, filtered, otherFilter, otherLayer, otherConn} {
		e, src, err := s.Get(context.Background(), k, gen("WRONG", &calls))
		if err != nil || src != SourceL1 {
			t.Fatalf("%+v: src=%s err=%v", k, src, err)
		}
		raw, _ := e.Raw()
		if want := fmt.Sprintf("%s|%s|%s", k.Conn, k.Layer, k.Params); string(raw) != want {
			t.Fatalf("%+v returned %q, want %q (cache keys collided)", k, raw, want)
		}
	}
	if calls.Load() != 5 {
		t.Fatalf("generations=%d, want 5", calls.Load())
	}
}

func TestCacheExpiredEntryMiss(t *testing.T) {
	s := New(Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Minute, SingleFlight: true})
	now := time.Now()
	s.mem.now = func() time.Time { return now }
	var calls atomic.Int32
	k := key("c", "l", 3, 3, 3)

	mustSource(t, s, k, "v1", &calls, SourceGenerated)
	mustSource(t, s, k, "v1", &calls, SourceL1)
	now = now.Add(61 * time.Second) // past the TTL
	mustSource(t, s, k, "v2", &calls, SourceGenerated)

	if got := s.mem.Counters().Expired; got != 1 {
		t.Fatalf("expired counter = %d, want 1", got)
	}
	c := s.Stats().Global
	if c.Hits != 1 || c.Misses != 2 {
		t.Fatalf("hits=%d misses=%d, want 1/2", c.Hits, c.Misses)
	}
}

func TestCacheDisabledServesWithoutCaching(t *testing.T) {
	s := New(Config{Enabled: false, SingleFlight: true})
	var calls atomic.Int32
	k := key("c", "l", 1, 0, 0)
	for i := 0; i < 3; i++ {
		e, src, err := s.Get(context.Background(), k, gen("tile", &calls))
		if err != nil || src != SourceUncached || e == nil {
			t.Fatalf("request %d: src=%s err=%v", i, src, err)
		}
	}
	c := s.Stats().Global
	if c.Uncached != 3 || c.Hits != 0 || c.Misses != 0 || c.HitRatioPct != nil {
		t.Fatalf("disabled cache must report uncached only (ratio N/A): %+v", c)
	}
	if calls.Load() != 3 {
		t.Fatalf("generations=%d, want 3", calls.Load())
	}
}

func TestCacheBypassIsNotAMiss(t *testing.T) {
	s := newCachingService()
	k := key("c", "fn", 4, 4, 4)
	k.NoCache = true // function layers / runtime switch
	mustSource(t, s, k, "t", nil, SourceUncached)
	c := s.Stats().Global
	if c.Uncached != 1 || c.Misses != 0 || c.Hits != 0 {
		t.Fatalf("bypass accounting: %+v", c)
	}
}

func TestCacheCountersPerConnection(t *testing.T) {
	s := newCachingService()
	mustSource(t, s, key("bench", "l", 1, 1, 1), "a", nil, SourceGenerated)
	mustSource(t, s, key("bench", "l", 1, 1, 1), "a", nil, SourceL1)
	mustSource(t, s, key("bench_pg", "l", 1, 1, 1), "b", nil, SourceGenerated)

	snap := s.Stats()
	mysql, pg := snap.Connections["bench"], snap.Connections["bench_pg"]
	if mysql.Hits != 1 || mysql.Misses != 1 || pg.Hits != 0 || pg.Misses != 1 {
		t.Fatalf("per-connection counters mixed up: bench=%+v bench_pg=%+v", mysql, pg)
	}
	if snap.Global.Requests != 3 || snap.Global.Hits != 1 || snap.Global.Misses != 2 {
		t.Fatalf("global counters: %+v", snap.Global)
	}
	if snap.InstanceID == "" {
		t.Fatal("instance id is needed to detect restarts between snapshots")
	}
}

func TestCacheGenerationErrorIsAMissAndNotCached(t *testing.T) {
	s := newCachingService()
	k := key("c", "l", 2, 2, 2)
	_, _, err := s.Get(context.Background(), k, func(ctx context.Context) ([]byte, error) {
		return nil, errors.New("db down")
	})
	if err == nil {
		t.Fatal("expected error")
	}
	mustSource(t, s, k, "ok", nil, SourceGenerated)
	c := s.Stats().Global
	if c.MissErrors != 1 || c.Misses != 2 || c.Hits != 0 {
		t.Fatalf("error accounting: %+v", c)
	}
}

func TestCacheSharedGenerationCountsAsMiss(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	slow := func(ctx context.Context) ([]byte, error) {
		calls.Add(1)
		<-release
		return []byte("tile"), nil
	}
	s := newCachingService()
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); s.Get(context.Background(), key("c", "l", 8, 8, 8), slow) }()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	c := s.Stats().Global
	if calls.Load() != 1 || c.Generated != 1 || c.Shared != 9 || c.Misses != 10 || c.Hits != 0 {
		t.Fatalf("10 concurrent first requests = 10 misses (1 generated + 9 shared): %+v, db calls %d", c, calls.Load())
	}
}

func TestCacheEvictionsCounted(t *testing.T) {
	s := New(Config{Enabled: true, MemoryMaxBytes: memoryShards * 1000, TTL: time.Hour, SingleFlight: true})
	body := string(bytes.Repeat([]byte("x"), 400)) // ~560 bytes with overhead: 1 per shard
	for i := 0; i < 200; i++ {
		s.Get(context.Background(), key("c", "l", 14, i, 0), gen(body, nil))
	}
	mc := s.mem.Counters()
	if mc.Evictions == 0 {
		t.Fatalf("expected LRU evictions with a tiny budget, got %+v", mc)
	}
	if n, b := s.mem.Stats(); b > memoryShards*1000 || n > memoryShards {
		t.Fatalf("budget exceeded: %d entries, %d bytes", n, b)
	}
}

func TestCacheInvalidateThenMiss(t *testing.T) {
	s := newCachingService()
	k := key("c", "l", 6, 6, 6)
	mustSource(t, s, k, "a", nil, SourceGenerated)
	mustSource(t, s, k, "a", nil, SourceL1)
	if err := s.Invalidate(context.Background(), "", ""); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.mem.Stats(); n != 0 {
		t.Fatalf("global purge must empty L1, %d entries left", n)
	}
	mustSource(t, s, k, "b", nil, SourceGenerated) // cold again
}

func TestCacheLookupTimingRecorded(t *testing.T) {
	s := newCachingService()
	k := key("c", "l", 7, 7, 7)
	mustSource(t, s, k, "a", nil, SourceGenerated)
	mustSource(t, s, k, "a", nil, SourceL1)
	c := s.Stats().Global
	if c.L1Lookups != 2 || c.L1Misses != 1 || c.Generations != 1 {
		t.Fatalf("lookup accounting: %+v", c)
	}
}
