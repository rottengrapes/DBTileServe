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

	"github.com/alicebob/miniredis/v2"
)

func key(conn, layer string, z, x, y int) Key {
	return Key{Conn: conn, Layer: layer, Z: z, X: x, Y: y, Params: "p", DBType: "test"}
}

func gen(body string, calls *atomic.Int32) GenerateFunc {
	return func(ctx context.Context) ([]byte, error) {
		if calls != nil {
			calls.Add(1)
		}
		return []byte(body), nil
	}
}

func newRedis(t *testing.T, mr *miniredis.Miniredis) *Redis {
	t.Helper()
	r, err := NewRedis(RedisOptions{URL: "redis://" + mr.Addr(), TTL: time.Hour, CoolDown: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// ---------------------------------------------------------------- L1 --

func TestMemoryLRUEvictsByBytes(t *testing.T) {
	m := NewMemory(memoryShards*1000, 0) // ~1000 bytes per shard
	// Keys that land in the same shard
	var keys []string
	for i := 0; len(keys) < 6; i++ {
		k := fmt.Sprintf("k%d", i)
		if m.shard(k) == m.shard("k0") {
			keys = append(keys, k)
		}
	}
	body := bytes.Repeat([]byte("x"), 250) // ~250+160 bytes each -> 2 fit per shard
	for _, k := range keys[:3] {
		m.Set(k, &Entry{Body: body})
	}
	if _, ok := m.Get(keys[0]); ok {
		t.Fatal("oldest entry should have been evicted")
	}
	m.Get(keys[1]) // make keys[1] most recently used
	m.Set(keys[3], &Entry{Body: body})
	if _, ok := m.Get(keys[1]); !ok {
		t.Fatal("recently used entry must survive eviction")
	}
	if _, ok := m.Get(keys[2]); ok {
		t.Fatal("least recently used entry should have been evicted")
	}
	if _, b := m.Stats(); b > memoryShards*1000 {
		t.Fatalf("memory budget exceeded: %d bytes", b)
	}
}

func TestMemoryTTLAndOversize(t *testing.T) {
	m := NewMemory(memoryShards*1000, time.Minute)
	now := time.Now()
	m.now = func() time.Time { return now }
	m.Set("a", &Entry{Body: []byte("tile")})
	if _, ok := m.Get("a"); !ok {
		t.Fatal("fresh entry missing")
	}
	now = now.Add(2 * time.Minute)
	if _, ok := m.Get("a"); ok {
		t.Fatal("expired entry returned")
	}
	m.Set("big", &Entry{Body: make([]byte, 5000)})
	if _, ok := m.Get("big"); ok {
		t.Fatal("entry larger than a shard must not be cached")
	}
}

func TestEntryGzipRoundTripAndWireFormat(t *testing.T) {
	raw := bytes.Repeat([]byte("mvt-bytes "), 200)
	e, err := NewEntry(raw, true)
	if err != nil || !e.Gzip || len(e.Body) >= len(raw) {
		t.Fatalf("expected compressed entry, got gzip=%v len=%d err=%v", e.Gzip, len(e.Body), err)
	}
	got, err := e.Raw()
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatal("gzip round trip changed the tile")
	}
	plain, _ := NewEntry(raw, false)
	if plain.ETag != e.ETag {
		t.Fatal("ETag must not depend on transfer compression")
	}
	back, err := unmarshalEntry(e.marshal())
	if err != nil || back.ETag != e.ETag || !back.Gzip || !bytes.Equal(back.Body, e.Body) {
		t.Fatalf("redis wire format round trip failed: %+v", back)
	}
	empty, _ := NewEntry(nil, true)
	if !empty.Empty() || empty.Gzip {
		t.Fatal("empty tiles are stored uncompressed")
	}
}

// ------------------------------------------------------------ service --

func TestHitAfterMissAndCacheDisabled(t *testing.T) {
	var calls atomic.Int32
	s := New(Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Hour, SingleFlight: true, Compression: true})
	ctx := context.Background()
	if _, src, _ := s.Get(ctx, key("c", "l", 1, 0, 0), gen("tile", &calls)); src != SourceGenerated {
		t.Fatalf("first request: %s", src)
	}
	e, src, _ := s.Get(ctx, key("c", "l", 1, 0, 0), gen("tile", &calls))
	if src != SourceL1 || calls.Load() != 1 {
		t.Fatalf("second request: source %s, generations %d", src, calls.Load())
	}
	if raw, _ := e.Raw(); string(raw) != "tile" {
		t.Fatalf("cached body = %q", raw)
	}

	off := New(Config{Enabled: false, SingleFlight: true})
	calls.Store(0)
	for i := 0; i < 3; i++ {
		if _, src, _ := off.Get(ctx, key("c", "l", 1, 0, 0), gen("tile", &calls)); src != SourceUncached {
			t.Fatalf("disabled cache returned source %s", src)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("disabled cache must generate every time, got %d", calls.Load())
	}
}

func TestRedisSharedAcrossWorkers(t *testing.T) {
	mr := miniredis.RunT(t)
	var calls atomic.Int32
	w1 := New(Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Hour, Redis: newRedis(t, mr), SingleFlight: true, Compression: true})
	w2 := New(Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Hour, Redis: newRedis(t, mr), SingleFlight: true, Compression: true})
	ctx := context.Background()
	w1.Get(ctx, key("c", "l", 5, 1, 1), gen("from-w1", &calls))
	e, src, err := w2.Get(ctx, key("c", "l", 5, 1, 1), gen("from-w2", &calls))
	if err != nil || src != SourceL2 || calls.Load() != 1 {
		t.Fatalf("worker 2 should hit Redis: src=%s calls=%d err=%v", src, calls.Load(), err)
	}
	if raw, _ := e.Raw(); string(raw) != "from-w1" {
		t.Fatalf("worker 2 got %q", raw)
	}
	// Second read on worker 2 now comes from its own memory.
	if _, src, _ := w2.Get(ctx, key("c", "l", 5, 1, 1), gen("x", &calls)); src != SourceL1 {
		t.Fatalf("L2 hit should populate L1, got %s", src)
	}
}

func TestInvalidationScopesAcrossWorkers(t *testing.T) {
	mr := miniredis.RunT(t)
	cfg := func() Config {
		return Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Hour, Redis: newRedis(t, mr),
			SingleFlight: true, VersionRefresh: time.Millisecond}
	}
	w1, w2 := New(cfg()), New(cfg())
	ctx := context.Background()
	var calls atomic.Int32
	for _, k := range []Key{key("c", "roads", 1, 0, 0), key("c", "rivers", 1, 0, 0), key("other", "roads", 1, 0, 0)} {
		w1.Get(ctx, k, gen("v1", &calls))
		w2.Get(ctx, k, gen("v1", &calls))
	}
	if calls.Load() != 3 {
		t.Fatalf("setup: expected 3 generations, got %d", calls.Load())
	}

	if err := w1.Invalidate(ctx, "c", "roads"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond) // > VersionRefresh
	_, src, _ := w2.Get(ctx, key("c", "roads", 1, 0, 0), gen("v2", &calls))
	if src != SourceGenerated {
		t.Fatalf("invalidated layer must regenerate on the other worker, got %s", src)
	}
	if _, src, _ := w2.Get(ctx, key("c", "rivers", 1, 0, 0), gen("v2", &calls)); src != SourceL1 {
		t.Fatalf("other layers must stay cached, got %s", src)
	}
	if _, src, _ := w2.Get(ctx, key("other", "roads", 1, 0, 0), gen("v2", &calls)); src != SourceL1 {
		t.Fatalf("same layer name on another connection must stay cached, got %s", src)
	}

	w1.Invalidate(ctx, "", "") // everything
	time.Sleep(5 * time.Millisecond)
	if _, src, _ := w2.Get(ctx, key("other", "roads", 1, 0, 0), gen("v3", &calls)); src != SourceGenerated {
		t.Fatalf("global invalidation must reach every layer, got %s", src)
	}
}

func TestTenantIsolationByConnection(t *testing.T) {
	s := New(Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Hour, SingleFlight: true})
	ctx := context.Background()
	s.Get(ctx, key("tenantA", "public.parcels", 10, 1, 1), gen("A-data", nil))
	e, _, _ := s.Get(ctx, key("tenantB", "public.parcels", 10, 1, 1), gen("B-data", nil))
	if raw, _ := e.Raw(); string(raw) != "B-data" {
		t.Fatalf("connection B received %q: cache leaked across connections", raw)
	}
}

func TestRedisFailureFallsBackToGeneration(t *testing.T) {
	mr := miniredis.RunT(t)
	r := newRedis(t, mr)
	mr.Close() // Redis goes away
	var calls atomic.Int32
	s := New(Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Hour, Redis: r, SingleFlight: true})
	start := time.Now()
	e, src, err := s.Get(context.Background(), key("c", "l", 3, 1, 1), gen("tile", &calls))
	if err != nil || src != SourceGenerated || e == nil {
		t.Fatalf("Redis outage must not fail tiles: src=%s err=%v", src, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("Redis outage stalled the request for %s", time.Since(start))
	}
	if r.Available() {
		t.Fatal("circuit breaker should be open after a Redis error")
	}
	if _, src, _ := s.Get(context.Background(), key("c", "l", 3, 1, 1), gen("tile", &calls)); src != SourceL1 {
		t.Fatalf("memory cache must keep working during the outage, got %s", src)
	}
}

func TestSingleFlightDeduplicatesConcurrentMisses(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	slow := func(ctx context.Context) ([]byte, error) {
		calls.Add(1)
		<-release
		return []byte("tile"), nil
	}
	s := New(Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Hour, SingleFlight: true})
	var wg sync.WaitGroup
	var shared atomic.Int32
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, src, err := s.Get(context.Background(), key("c", "l", 9, 9, 9), slow)
			if err != nil {
				t.Error(err)
			}
			if src == SourceShared {
				shared.Add(1)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if calls.Load() != 1 || shared.Load() != 49 {
		t.Fatalf("expected 1 generation shared by 49 callers, got %d generations, %d shared", calls.Load(), shared.Load())
	}
}

func TestCancelledLeaderDoesNotFailFollowers(t *testing.T) {
	release := make(chan struct{})
	var genCtxErr atomic.Value
	slow := func(ctx context.Context) ([]byte, error) {
		select {
		case <-release:
			return []byte("tile"), nil
		case <-ctx.Done():
			genCtxErr.Store(ctx.Err())
			return nil, ctx.Err()
		}
	}
	s := New(Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Hour, SingleFlight: true})
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() { _, _, err := s.Get(leaderCtx, key("c", "l", 1, 1, 1), slow); leaderErr <- err }()
	time.Sleep(10 * time.Millisecond)
	followerDone := make(chan error, 1)
	go func() { _, _, err := s.Get(context.Background(), key("c", "l", 1, 1, 1), slow); followerDone <- err }()
	time.Sleep(10 * time.Millisecond)

	cancelLeader()
	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader should see its own cancellation, got %v", err)
	}
	close(release)
	if err := <-followerDone; err != nil {
		t.Fatalf("follower must still get the tile, got %v", err)
	}
	if genCtxErr.Load() != nil {
		t.Fatal("generation was cancelled while a follower was still waiting")
	}
}

func TestGenerationCancelledWhenAllCallersLeave(t *testing.T) {
	cancelled := make(chan struct{})
	slow := func(ctx context.Context) ([]byte, error) {
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	}
	s := New(Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Hour, SingleFlight: true})
	ctx, cancel := context.WithCancel(context.Background())
	go s.Get(ctx, key("c", "l", 2, 2, 2), slow)
	time.Sleep(10 * time.Millisecond)
	cancel()
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("abandoned generation kept running (database query not cancelled)")
	}
}

func TestMaxConcurrencyBoundsGenerations(t *testing.T) {
	var running, peak atomic.Int32
	work := func(ctx context.Context) ([]byte, error) {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
		return []byte("t"), nil
	}
	s := New(Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Hour, SingleFlight: true, MaxConcurrency: 3})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s.Get(context.Background(), key("c", "l", 12, i, 0), work)
		}(i)
	}
	wg.Wait()
	if peak.Load() > 3 {
		t.Fatalf("TILE_MAX_CONCURRENCY=3 but %d generations ran at once", peak.Load())
	}
}

func TestGenerationTimeout(t *testing.T) {
	s := New(Config{Enabled: true, MemoryMaxBytes: 1 << 20, SingleFlight: true, GenerateTimeout: 20 * time.Millisecond})
	_, _, err := s.Get(context.Background(), key("c", "l", 1, 1, 1), func(ctx context.Context) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	// Failed generations are not cached.
	_, src, err := s.Get(context.Background(), key("c", "l", 1, 1, 1), gen("ok", nil))
	if err != nil || src != SourceGenerated {
		t.Fatalf("after a failure the tile must be generated again: %s %v", src, err)
	}
}

func TestNoCacheBypassesButStillDeduplicates(t *testing.T) {
	var calls atomic.Int32
	s := New(Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Hour, SingleFlight: true})
	k := key("c", "fn", 4, 4, 4)
	k.NoCache = true
	for i := 0; i < 2; i++ {
		if _, src, _ := s.Get(context.Background(), k, gen("t", &calls)); src != SourceUncached {
			t.Fatalf("NoCache request served from %s", src)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("NoCache must not store tiles, generations=%d", calls.Load())
	}
}
