package main

// Tile request pipeline: configuration of the tile cache service, cache keys,
// HTTP response handling (ETag / 304 / compression / Cache-Control), cache
// administration (invalidate, warm, stats) and connection-pool metrics.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"dbtile_serve/db"
	"dbtile_serve/tilecache"

	"github.com/gorilla/handlers"
	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus"
	log "github.com/sirupsen/logrus"
)

var tileService *tilecache.Service

// tileRedisMode is "embedded" (dbtileserve_redis: the private Redis inside
// the container), "external" (REDIS_URL from .env) or "" (no L2 cache).
var tileRedisMode string

var (
	stageSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "dbtile_tile_stage_seconds",
		Help:    "Tile generation time by stage: query (database; includes ST_AsMVT for PostGIS), process (rows, clipping, simplification), encode (MVT).",
		Buckets: []float64{.0001, .00025, .0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
	}, []string{"db_type", "stage"})
	featuresPerTile = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "dbtile_tile_features",
		Help:    "Features encoded per tile (application-encoded adapters).",
		Buckets: prometheus.ExponentialBuckets(1, 4, 10),
	}, []string{"db_type"})
)

// ------------------------------------------------------------- settings --

// envSet reports whether an environment variable is set (non-empty).
func envSet(name string) bool { return strings.TrimSpace(os.Getenv(name)) != "" }

// cacheSwitchFromEnv reports whether the cache on/off state is fixed by the
// environment (CACHE_ENABLE or TILE_CACHE_ENABLED). Then the settings page's
// runtime cache switch does not apply.
func cacheSwitchFromEnv() bool { return envSet("CACHE_ENABLE") || envSet("TILE_CACHE_ENABLED") }

func envBool(name string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	if v == "" {
		return def
	}
	return v == "true" || v == "1" || v == "yes" || v == "on"
}

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name))); err == nil {
		return n
	}
	return def
}

func envDuration(name string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	if n, err := strconv.Atoi(v); err == nil { // plain number = seconds
		return time.Duration(n) * time.Second
	}
	if d, err := time.ParseDuration(v); err == nil {
		return d
	}
	return def
}

// parseByteSize accepts "268435456", "256MB", "512KiB", "1g".
func parseByteSize(s string) (int64, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	if s == "" {
		return 0, errors.New("empty size")
	}
	mult := int64(1)
	for _, u := range []struct {
		suffix string
		m      int64
	}{{"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}, {"B", 1}} {
		if strings.HasSuffix(s, u.suffix) {
			mult, s = u.m, strings.TrimSpace(strings.TrimSuffix(s, u.suffix))
			break
		}
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return int64(n * float64(mult)), nil
}

// initTilePipeline configures database pools, simplification and the tile
// cache service from the environment. Must run before adapters connect.
//
// New variables take precedence; the older ones keep working:
//
//	CACHE_ENABLE        <- TILE_CACHE_ENABLED <- ENABLE_CACHE / EnableCache
//	TILE_CACHE_TTL      <- CACHE_TTL / CacheTTL
//	TILE_COMPRESSION_ENABLED <- ENABLE_GZIP / EnableGzip
//	DB_POOL_MAX_SIZE    <- DB_MAX_OPEN_CONNS
//	TILE_SIMPLIFICATION_ENABLED <- Simplification != "none"
func initTilePipeline() {
	// Database pools
	if n := envInt("DB_POOL_MAX_SIZE", 0); n > 0 {
		db.MaxOpenConns, db.MaxIdleConns = n, n
	} else if n := getIntConfig("DbMaxOpenConns"); n > 0 {
		db.MaxOpenConns, db.MaxIdleConns = n, n
	}
	if n := envInt("DB_POOL_MIN_SIZE", -1); n >= 0 {
		db.MinConns = n
	}
	if n := getIntConfig("DbMaxIdleConns"); n > 0 {
		db.MaxIdleConns = n
	}
	db.ConnectTimeout = envDuration("DB_CONNECT_TIMEOUT", db.ConnectTimeout)

	// Zoom-based simplification (Go-encoded adapters)
	db.SimplificationEnabled = envBool("TILE_SIMPLIFICATION_ENABLED",
		!strings.EqualFold(getStringConfig("Simplification"), "none"))
	db.PointThinningEnabled = envBool("TILE_POINT_THINNING_ENABLED", true)
	if f, err := strconv.ParseFloat(os.Getenv("TILE_SIMPLIFICATION_FACTOR"), 64); err == nil && f >= 0 {
		db.SimplificationFactor = f
	}

	// CACHE_ENABLE (bool, default true) is the main switch. TILE_CACHE_ENABLED
	// and ENABLE_CACHE / EnableCache are older names for the same setting and
	// apply only when CACHE_ENABLE is not set.
	enabled := getBoolConfig("EnableCache")
	if envSet("TILE_CACHE_ENABLED") {
		enabled = envBool("TILE_CACHE_ENABLED", true)
	}
	if envSet("CACHE_ENABLE") {
		enabled = envBool("CACHE_ENABLE", true)
	}
	ttl := time.Duration(getIntConfig("CacheTTL")) * time.Second
	ttl = envDuration("TILE_CACHE_TTL", ttl)
	if ttl <= 0 {
		ttl = time.Hour
	}
	memMax := int64(256 << 20)
	if v := os.Getenv("TILE_MEMORY_CACHE_MAX_SIZE"); v != "" {
		if n, err := parseByteSize(v); err == nil {
			memMax = n
		} else {
			log.Warnf("TILE_MEMORY_CACHE_MAX_SIZE: %v (using 256MB)", err)
		}
	}
	compress := getBoolConfig("EnableGzip")
	if envSet("TILE_COMPRESSION_ENABLED") {
		compress = envBool("TILE_COMPRESSION_ENABLED", true)
	}
	maxConc := envInt("TILE_MAX_CONCURRENCY", 0)
	if maxConc <= 0 {
		// Enough to keep every pooled connection busy, without unbounded queueing.
		maxConc = max(db.MaxOpenConns*2, runtime.GOMAXPROCS(0)*4)
	}

	cfg := tilecache.Config{
		Enabled:         enabled,
		MemoryMaxBytes:  memMax,
		TTL:             ttl,
		SingleFlight:    envBool("TILE_SINGLEFLIGHT_ENABLED", true),
		MaxConcurrency:  maxConc,
		Compression:     compress,
		GenerateTimeout: envDuration("TILE_QUERY_TIMEOUT", 30*time.Second),
		VersionRefresh:  envDuration("TILE_CACHE_VERSION_REFRESH", time.Second),
	}
	// L2 Redis: an explicit REDIS_URL (external Redis) wins; otherwise the
	// private Redis that docker-entrypoint.sh starts inside the container
	// (unix socket, no TCP port) is used via EMBEDDED_REDIS_URL. That variable
	// is separate on purpose: an empty "REDIS_URL=" line in .env (re-read by
	// initAuth) must not switch the embedded cache off.
	redisURL, redisMode := strings.TrimSpace(os.Getenv("REDIS_URL")), "external"
	if redisURL == "" {
		redisURL, redisMode = strings.TrimSpace(os.Getenv("EMBEDDED_REDIS_URL")), "embedded"
	}
	if redisURL != "" && enabled {
		r, err := tilecache.NewRedis(tilecache.RedisOptions{
			URL: redisURL, TTL: ttl, PoolSize: envInt("REDIS_POOL_SIZE", 0),
			OpTimeout: envDuration("REDIS_TIMEOUT", 100*time.Millisecond),
			Prefix:    os.Getenv("REDIS_KEY_PREFIX"),
		})
		if err != nil {
			log.Errorf("%s Redis URL invalid, L2 tile cache disabled: %v", redisMode, err)
		} else {
			cfg.Redis = r
			tileRedisMode = redisMode
		}
	}
	tileService = tilecache.New(cfg)
	tilecache.RegisterMemoryGauges(tileService.Memory())
	prometheus.MustRegister(poolCollector{}, stageSeconds, featuresPerTile)
	db.StageObserver = func(dbType, stage string, d time.Duration) {
		stageSeconds.WithLabelValues(dbType, stage).Observe(d.Seconds())
	}
	db.FeatureObserver = func(dbType string, n int) {
		featuresPerTile.WithLabelValues(dbType).Observe(float64(n))
	}

	log.Infof("Tile pipeline: cache=%t memory=%dMB ttl=%s redis=%q singleflight=%t max_concurrency=%d gzip=%t "+
		"query_timeout=%s simplification=%t point_thinning=%t db_pool=%d/%d mvt_aliases=%t",
		cfg.Enabled, cfg.MemoryMaxBytes>>20, cfg.TTL, tileRedisMode, cfg.SingleFlight, cfg.MaxConcurrency,
		cfg.Compression, cfg.GenerateTimeout, db.SimplificationEnabled, db.PointThinningEnabled, db.MinConns, db.MaxOpenConns, db.MVTLayerAliases)
}

// --------------------------------------------------------------- keys --

// tileParamsHash covers everything besides connection/layer/zxy that changes
// the tile bytes: every query parameter (sorted, so order doesn't matter)
// plus the server-side encoding settings.
func tileParamsHash(r *http.Request) string {
	q := r.URL.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		fmt.Fprintf(h, "%s=%s&", k, strings.Join(vals, "\x00"))
	}
	fmt.Fprintf(h, "|res=%d|buf=%d|maxf=%d|alias=%t|simp=%t:%g|thin=%t",
		getIntConfig("DefaultResolution"), getIntConfig("DefaultBuffer"), getIntConfig("MaxFeaturesPerTile"),
		db.MVTLayerAliases, db.SimplificationEnabled, db.SimplificationFactor, db.PointThinningEnabled)
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// ------------------------------------------------------------ response --

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		fields := strings.Split(part, ";")
		enc := strings.TrimSpace(fields[0])
		if !strings.EqualFold(enc, "gzip") && enc != "*" {
			continue
		}
		for _, p := range fields[1:] {
			if k, v, ok := strings.Cut(strings.TrimSpace(p), "="); ok && strings.EqualFold(k, "q") {
				if q, err := strconv.ParseFloat(v, 64); err == nil && q == 0 {
					return false // explicitly refused
				}
			}
		}
		return true
	}
	return false
}

func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	weak := strings.TrimPrefix(etag, "W/")
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimSpace(t)
		if t == "*" || t == etag || strings.TrimPrefix(t, "W/") == weak {
			return true
		}
	}
	return false
}

// tileCacheControl is the Cache-Control value for tile responses.
// TILE_HTTP_CACHE_CONTROL overrides it entirely (e.g. "private, max-age=60"
// for deployments where tiles must not be stored by shared caches).
func tileCacheControl() string {
	if v := strings.TrimSpace(os.Getenv("TILE_HTTP_CACHE_CONTROL")); v != "" {
		return v
	}
	maxAge := envInt("TILE_HTTP_MAX_AGE", getIntConfig("CacheTTL"))
	if maxAge <= 0 {
		return "no-cache" // revalidate every time (ETag makes that cheap)
	}
	return fmt.Sprintf("public, max-age=%d", maxAge)
}

// writeTileResponse sends a tile with validators: 304 when the client's
// copy is current, otherwise the cached (pre-compressed) body.
func writeTileResponse(w http.ResponseWriter, r *http.Request, e *tilecache.Entry) error {
	h := w.Header()
	h.Set("Content-Type", "application/vnd.mapbox-vector-tile")
	h.Set("Cache-Control", tileCacheControl())
	h.Del("Pragma")
	h.Del("Expires")
	h.Set("ETag", e.ETag)
	h.Add("Vary", "Accept-Encoding")
	if etagMatches(r.Header.Get("If-None-Match"), e.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	body := e.Body
	if e.Gzip {
		if acceptsGzip(r) {
			h.Set("Content-Encoding", "gzip")
		} else {
			raw, err := e.Raw()
			if err != nil {
				return err
			}
			body = raw
		}
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodHead {
		return nil
	}
	_, err := w.Write(body)
	return err
}

// tileError maps generation failures to HTTP statuses.
func tileError(err error) error {
	var appErr tileAppError
	if errors.As(err, &appErr) {
		return appErr
	}
	switch {
	case errors.Is(err, tilecache.ErrBusy):
		return tileAppError{HTTPCode: http.StatusServiceUnavailable, SrcErr: err}
	case errors.Is(err, context.DeadlineExceeded):
		return tileAppError{HTTPCode: http.StatusGatewayTimeout, SrcErr: err}
	case errors.Is(err, context.Canceled):
		return tileAppError{HTTPCode: 499, SrcErr: err} // client closed request
	}
	return tileAppError{HTTPCode: http.StatusInternalServerError, SrcErr: err}
}

// ------------------------------------------------------ administration --

// purgeAllTileCaches drops every cached tile (legacy cache + tile service).
func purgeAllTileCaches() {
	if globalTileCache != nil {
		globalTileCache.Purge()
	}
	if tileService != nil {
		if err := tileService.Invalidate(context.Background(), "", ""); err != nil {
			log.Warnf("tile cache: shared invalidation failed (this worker is purged): %v", err)
		}
	}
}

type invalidateRequest struct {
	Connection string `json:"connection"`
	Layer      string `json:"layer"`
}

// POST /api/cache/invalidate {"connection": "...", "layer": "..."}
// Both empty: everything. Connection only: all its layers. Both: one layer.
func handleInvalidateCache(w http.ResponseWriter, r *http.Request) error {
	if r.Method == http.MethodOptions {
		return nil
	}
	var req invalidateRequest
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return tileAppError{HTTPCode: http.StatusBadRequest, SrcErr: fmt.Errorf("invalid JSON: %w", err)}
		}
	}
	if req.Connection == "" {
		req.Connection = r.URL.Query().Get("connection")
		req.Layer = r.URL.Query().Get("layer")
	}
	if req.Layer != "" && req.Connection == "" {
		return tileAppError{HTTPCode: http.StatusBadRequest, SrcErr: errors.New("layer requires connection")}
	}
	scope := "all"
	var err error
	if req.Connection == "" {
		purgeAllTileCaches()
	} else {
		layer := req.Layer
		if layer != "" {
			if lyr, e := resolveLayerForCache(req.Connection, layer); e == nil {
				layer = lyr
			}
			scope = "layer"
		} else {
			scope = "connection"
		}
		err = tileService.Invalidate(r.Context(), req.Connection, layer)
	}
	resp := map[string]interface{}{"status": "success", "scope": scope, "connection": req.Connection, "layer": req.Layer}
	if err != nil {
		resp["status"] = "partial"
		resp["warning"] = "invalidated on this worker; shared cache unreachable: " + err.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(resp)
}

// resolveLayerForCache maps a user-supplied layer name to the layer ID used
// in cache keys, so "roads", "public.roads" and "<conn>.public.roads" all
// invalidate the same tiles.
func resolveLayerForCache(conn, layer string) (string, error) {
	for _, name := range []string{conn + "." + layer, layer} {
		globalLayersMutex.Lock()
		entry := globalLayerEntries[name]
		globalLayersMutex.Unlock()
		if entry != nil && entry.Adapter != nil && entry.Adapter.ID() == conn {
			return entry.Layer.GetID(), nil
		}
	}
	registryMu.RLock()
	adapter := registry[conn]
	registryMu.RUnlock()
	if adapter == nil {
		return "", fmt.Errorf("unknown connection %q", conn)
	}
	lyr, err := adapter.GetLayer(layer)
	if err != nil {
		return "", err
	}
	return lyr.GetID(), nil
}

// GET /api/cache/stats[?connection=<id>]
//
// Counters are cumulative since process start (instance_id changes on
// restart). To measure one run, take a snapshot before and after it and
// subtract; never use the lifetime hit_ratio_pct for a benchmark.
func handleCacheStats(w http.ResponseWriter, r *http.Request) error {
	cfg := tileService.Config()
	snap := tileService.Stats()
	out := map[string]interface{}{
		"enabled":         cfg.Enabled,
		// false when the settings page switched caching off at runtime: tiles are
		// then bypassed (counted as "uncached"), see fetchTile.
		"runtime_enabled": cfg.Enabled && (cacheSwitchFromEnv() || getBoolConfig("EnableCache")),
		"backend":         cacheBackendName(cfg),
		"ttl_seconds":     cfg.TTL.Seconds(),
		"single_flight":   cfg.SingleFlight,
		"max_concurrency": cfg.MaxConcurrency,
		"compression":     cfg.Compression,
		"redis":           cfg.Redis != nil,
		"redis_mode":      tileRedisMode, // embedded | external | ""
		"instance_id":     snap.InstanceID,
		"started_at":      snap.StartedAt,
		"collected_at":    snap.CollectedAt,
		"counters":        snap.Global,
		"connections":     snap.Connections,
	}
	if conn := strings.TrimSpace(r.URL.Query().Get("connection")); conn != "" {
		c, ok := snap.Connections[conn]
		out["connection"] = conn
		if ok {
			out["connection_counters"] = c
		} else {
			out["connection_counters"] = nil // no request for this connection yet
		}
	}
	if cfg.Redis != nil {
		out["redis_available"] = cfg.Redis.Available()
		out["redis_errors"] = cfg.Redis.Errors()
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		if info, err := cfg.Redis.ServerInfo(ctx); err == nil {
			out["redis_server"] = map[string]interface{}{"server_wide": true, "info": info}
		} else {
			out["redis_server"] = map[string]interface{}{"server_wide": true, "error": err.Error()}
		}
		cancel()
	}
	if m := tileService.Memory(); m != nil {
		n, b := m.Stats()
		mc := m.Counters()
		out["memory"] = map[string]interface{}{
			"entries": n, "bytes": b, "max_bytes": cfg.MemoryMaxBytes,
			"evictions": mc.Evictions, "expired": mc.Expired, "rejected_oversize": mc.Rejected,
			"stores": mc.Stores, "clears": mc.Clears,
		}
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(out)
}

// cacheBackendName describes the active cache levels, e.g. "memory+redis".
func cacheBackendName(cfg tilecache.Config) string {
	if !cfg.Enabled {
		return "disabled"
	}
	var parts []string
	if cfg.MemoryMaxBytes > 0 {
		parts = append(parts, "memory-lru")
	}
	if cfg.Redis != nil {
		if tileRedisMode == "embedded" {
			parts = append(parts, "dbtileserve_redis") // private Redis inside the container
		} else {
			parts = append(parts, "redis")
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, "+")
}

// ---------------------------------------------------------- pool metrics --

// poolCollector exports connection-pool statistics for every registered
// database that exposes them (db.PoolStatser).
type poolCollector struct{}

var (
	poolOpenDesc  = prometheus.NewDesc("dbtile_db_pool_open_connections", "Open connections in the pool.", []string{"connection", "db_type"}, nil)
	poolInUseDesc = prometheus.NewDesc("dbtile_db_pool_in_use_connections", "Connections currently checked out.", []string{"connection", "db_type"}, nil)
	poolIdleDesc  = prometheus.NewDesc("dbtile_db_pool_idle_connections", "Idle connections.", []string{"connection", "db_type"}, nil)
	poolMaxDesc   = prometheus.NewDesc("dbtile_db_pool_max_connections", "Pool size limit.", []string{"connection", "db_type"}, nil)
	poolWaitsDesc = prometheus.NewDesc("dbtile_db_pool_wait_total", "Times a query had to wait for a free connection.", []string{"connection", "db_type"}, nil)
	poolWaitDesc  = prometheus.NewDesc("dbtile_db_pool_wait_seconds_total", "Total time spent waiting for a connection.", []string{"connection", "db_type"}, nil)
)

func (poolCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{poolOpenDesc, poolInUseDesc, poolIdleDesc, poolMaxDesc, poolWaitsDesc, poolWaitDesc} {
		ch <- d
	}
}

func (poolCollector) Collect(ch chan<- prometheus.Metric) {
	registryMu.RLock()
	adapters := make([]db.SpatialDatabase, 0, len(registry))
	for _, a := range registry {
		adapters = append(adapters, a)
	}
	registryMu.RUnlock()
	for _, a := range adapters {
		ps, ok := a.(db.PoolStatser)
		if !ok {
			continue
		}
		s := ps.PoolStats()
		l := []string{a.ID(), a.Type()}
		ch <- prometheus.MustNewConstMetric(poolOpenDesc, prometheus.GaugeValue, float64(s.Open), l...)
		ch <- prometheus.MustNewConstMetric(poolInUseDesc, prometheus.GaugeValue, float64(s.InUse), l...)
		ch <- prometheus.MustNewConstMetric(poolIdleDesc, prometheus.GaugeValue, float64(s.Idle), l...)
		ch <- prometheus.MustNewConstMetric(poolMaxDesc, prometheus.GaugeValue, float64(s.Max), l...)
		ch <- prometheus.MustNewConstMetric(poolWaitsDesc, prometheus.CounterValue, float64(s.WaitCount), l...)
		ch <- prometheus.MustNewConstMetric(poolWaitDesc, prometheus.CounterValue, s.WaitDuration.Seconds(), l...)
	}
}

// --------------------------------------------------------------- routes --

func registerTilePipelineRoutes(sub *mux.Router) {
	// Versioned XYZ endpoint: /api/v1/tiles/{connection_id}/{layer_id}/{z}/{x}/{y}.pbf
	// layer_id may be "table" or "schema.table".
	sub.Handle("/api/v1/tiles/{db}/{table}/{z:[0-9]+}/{x:[0-9]+}/{y:[0-9]+}.{ext}", tileMetrics(tileAppHandler(requestTiles))).Methods("GET", "HEAD")
	sub.Handle("/api/cache/invalidate", tileAppHandler(handleInvalidateCache)).Methods("POST", "OPTIONS")
	sub.Handle("/api/cache/stats", tileAppHandler(handleCacheStats)).Methods("GET")
	sub.Handle("/api/cache/warm", tileAppHandler(handleStartWarm)).Methods("POST", "OPTIONS")
	sub.Handle("/api/cache/warm", tileAppHandler(handleListWarm)).Methods("GET")
	sub.Handle("/api/cache/warm/{id}", tileAppHandler(handleGetWarm)).Methods("GET")
	sub.Handle("/api/cache/warm/{id}", tileAppHandler(handleCancelWarm)).Methods("DELETE")
}

// isTilePath reports whether a request path is a vector-tile endpoint.
func isTilePath(p string) bool {
	return strings.Contains(p, "/tiles/") || strings.HasSuffix(p, ".pbf") || strings.HasSuffix(p, ".mvt")
}

// compressExceptTiles applies gorilla's CompressHandler to every response
// except tiles. Tiles are gzip-compressed once when generated and cached
// that way; CompressHandler would instead strip the request's
// Accept-Encoding (so the tile handler decompresses the cached tile) and
// then re-compress the response at the default level on every request.
func compressExceptTiles(h http.Handler) http.Handler {
	compressed := handlers.CompressHandler(h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isTilePath(r.URL.Path) {
			h.ServeHTTP(w, r)
			return
		}
		compressed.ServeHTTP(w, r)
	})
}
