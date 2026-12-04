package tilecache

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var latencyBuckets = []float64{.0001, .00025, .0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30}

var (
	cacheRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "dbtile_tile_cache_requests_total",
		Help: "Tile cache lookups by level (l1 memory, l2 redis) and result (hit, miss).",
	}, []string{"level", "result"})

	cacheLookupSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "dbtile_tile_cache_lookup_seconds",
		Help:    "Time spent looking a tile up in each cache level.",
		Buckets: latencyBuckets,
	}, []string{"level"})

	tileSource = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "dbtile_tile_responses_total",
		Help: "Tiles served by source: l1, l2, generated, shared (joined an in-flight generation), uncached.",
	}, []string{"source"})

	generationSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "dbtile_tile_generation_seconds",
		Help:    "Time to generate a tile from the database (query + MVT encoding), excluding queueing.",
		Buckets: latencyBuckets,
	}, []string{"db_type"})

	queueSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "dbtile_tile_generation_queue_seconds",
		Help:    "Time a tile generation waited for a free slot (TILE_MAX_CONCURRENCY).",
		Buckets: latencyBuckets,
	})

	generationErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "dbtile_tile_generation_errors_total",
		Help: "Tile generations that failed, by reason (error, timeout, canceled).",
	}, []string{"reason"})

	inflight = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "dbtile_tile_generations_inflight",
		Help: "Tile generations currently running.",
	})

	tileBytes = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "dbtile_tile_size_bytes",
		Help:    "Size of generated tiles (uncompressed MVT).",
		Buckets: prometheus.ExponentialBuckets(256, 4, 10),
	})

	redisErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "dbtile_tile_cache_redis_errors_total",
		Help: "Redis operations that failed (the cache then bypasses Redis for a cool-down).",
	}, []string{"op"})
)

// RegisterMemoryGauges exposes L1 occupancy. Call once per process.
func RegisterMemoryGauges(m *Memory) {
	if m == nil {
		return
	}
	promauto.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "dbtile_tile_cache_memory_bytes", Help: "Bytes held by the L1 memory tile cache.",
	}, func() float64 { _, b := m.Stats(); return float64(b) })
	promauto.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "dbtile_tile_cache_memory_entries", Help: "Tiles held by the L1 memory tile cache.",
	}, func() float64 { n, _ := m.Stats(); return float64(n) })
	promauto.NewCounterFunc(prometheus.CounterOpts{
		Name: "dbtile_tile_cache_evictions_total", Help: "L1 memory cache entries evicted to stay within TILE_MEMORY_CACHE_MAX_SIZE.",
	}, func() float64 { return float64(m.evictions.Load()) })
	promauto.NewCounterFunc(prometheus.CounterOpts{
		Name: "dbtile_tile_cache_expired_total", Help: "L1 memory cache entries found expired (TTL) on lookup.",
	}, func() float64 { return float64(m.expired.Load()) })
	promauto.NewCounterFunc(prometheus.CounterOpts{
		Name: "dbtile_tile_cache_rejected_total", Help: "Tiles too large for an L1 shard, never cached in memory.",
	}, func() float64 { return float64(m.rejected.Load()) })
}
