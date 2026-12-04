package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dbtile_serve/db"
	"dbtile_serve/tilecache"

	"github.com/gorilla/mux"
)

// ------------------------------------------------------------ fakes --

type fakeLayer struct{ id, typ string }

func (l fakeLayer) GetID() string                                { return l.id }
func (l fakeLayer) GetName() string                              { return l.id }
func (l fakeLayer) GetTable() string                             { return l.id }
func (l fakeLayer) GetSchema() string                            { return "public" }
func (l fakeLayer) GetGeometryColumn() string                    { return "geom" }
func (l fakeLayer) GetGeometryType() string                      { return "POINT" }
func (l fakeLayer) GetSRID() int                                 { return 4326 }
func (l fakeLayer) GetProperties() map[string]db.Property        { return nil }
func (l fakeLayer) GetBounds() (db.Bounds, error)                { return db.Bounds{}, nil }
func (l fakeLayer) GetDescription() string                       { return "" }
func (l fakeLayer) GetType() string                              { return l.typ }
func (l fakeLayer) GetArguments() map[string]db.FunctionArgument { return nil }

type fakeAdapter struct {
	id    string
	calls atomic.Int32
	delay time.Duration
	body  func(t db.Tile, opt db.TileOptions) []byte
}

func (a *fakeAdapter) ID() string                     { return a.id }
func (a *fakeAdapter) Type() string                   { return "fake" }
func (a *fakeAdapter) Close() error                   { return nil }
func (a *fakeAdapter) GetLayers() ([]db.Layer, error) { return nil, nil }
func (a *fakeAdapter) GetLayer(id string) (db.Layer, error) {
	return fakeLayer{id: id, typ: "table"}, nil
}
func (a *fakeAdapter) RefreshLayers() error           { return nil }
func (a *fakeAdapter) Ping(ctx context.Context) error { return nil }
func (a *fakeAdapter) GetTile(ctx context.Context, layerID string, t db.Tile, opt db.TileOptions) ([]byte, error) {
	a.calls.Add(1)
	if a.delay > 0 {
		select {
		case <-time.After(a.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if a.body != nil {
		return a.body(t, opt), nil
	}
	return bytes.Repeat([]byte(fmt.Sprintf("%s:%s:%d/%d/%d;", a.id, layerID, t.Zoom, t.X, t.Y)), 40), nil
}

// setup registers adapters/layers and a fresh tile service.
func setup(t *testing.T, cfg tilecache.Config, layers map[string]*fakeAdapter, layerType string) *mux.Router {
	t.Helper()
	t.Setenv("TILE_CACHE_ENABLED", "true") // otherwise the runtime EnableCache setting (unset in tests) applies
	tileService = tilecache.New(cfg)
	globalLayersMutex.Lock()
	for name, a := range layers {
		globalLayerEntries[name] = &LayerEntry{Key: name, Layer: fakeLayer{id: "public.parcels", typ: layerType}, Adapter: a}
	}
	globalLayersMutex.Unlock()
	t.Cleanup(func() {
		globalLayersMutex.Lock()
		for name := range layers {
			delete(globalLayerEntries, name)
		}
		globalLayersMutex.Unlock()
	})
	r := mux.NewRouter()
	r.Handle("/tiles/{db}/{table}/{z:[0-9]+}/{x:[0-9]+}/{y:[0-9]+}.{ext}", tileAppHandler(requestTiles))
	r.Handle("/api/v1/tiles/{db}/{table}/{z:[0-9]+}/{x:[0-9]+}/{y:[0-9]+}.{ext}", tileAppHandler(requestTiles))
	return r
}

func cacheCfg() tilecache.Config {
	return tilecache.Config{Enabled: true, MemoryMaxBytes: 1 << 20, TTL: time.Hour, SingleFlight: true, Compression: true, MaxConcurrency: 8}
}

func get(h http.Handler, path string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(zr)
	return out
}

// ------------------------------------------------------------- tests --

func TestTileMissThenHitAndHeaders(t *testing.T) {
	a := &fakeAdapter{id: "connA"}
	h := setup(t, cacheCfg(), map[string]*fakeAdapter{"connA.parcels": a}, "table")

	r1 := get(h, "/tiles/connA/parcels/10/5/6.pbf", map[string]string{"Accept-Encoding": "gzip, br"})
	if r1.Code != 200 || r1.Header().Get("X-Tile-Cache") != "generated" {
		t.Fatalf("first: %d %s %s", r1.Code, r1.Header().Get("X-Tile-Cache"), r1.Body.String())
	}
	if r1.Header().Get("Content-Type") != "application/vnd.mapbox-vector-tile" ||
		r1.Header().Get("Content-Encoding") != "gzip" || r1.Header().Get("ETag") == "" ||
		r1.Header().Get("Cache-Control") == "" || r1.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("missing tile headers: %v", r1.Header())
	}
	want, _ := a.GetTile(context.Background(), "public.parcels", db.Tile{Zoom: 10, X: 5, Y: 6}, db.TileOptions{})
	if got := gunzip(t, r1.Body.Bytes()); !bytes.Equal(got, want) {
		t.Fatal("gzip body does not decode to the tile")
	}

	r2 := get(h, "/tiles/connA/parcels/10/5/6.pbf", map[string]string{"Accept-Encoding": "gzip"})
	if r2.Header().Get("X-Tile-Cache") != "l1" || a.calls.Load() != 2 { // 2 = 1 request + 1 direct call above
		t.Fatalf("second request should be an L1 hit: %s (adapter calls %d)", r2.Header().Get("X-Tile-Cache"), a.calls.Load())
	}

	// Client without gzip gets the raw MVT.
	r3 := get(h, "/tiles/connA/parcels/10/5/6.pbf", nil)
	if r3.Header().Get("Content-Encoding") != "" || !bytes.Equal(r3.Body.Bytes(), want) {
		t.Fatal("client without Accept-Encoding: gzip must receive the uncompressed tile")
	}
	if r3.Header().Get("ETag") != r1.Header().Get("ETag") {
		t.Fatal("ETag must be the same for compressed and uncompressed responses")
	}
}

func TestConditionalRequest304(t *testing.T) {
	a := &fakeAdapter{id: "connA"}
	h := setup(t, cacheCfg(), map[string]*fakeAdapter{"connA.parcels": a}, "table")
	etag := get(h, "/tiles/connA/parcels/3/1/1.pbf", nil).Header().Get("ETag")
	r := get(h, "/tiles/connA/parcels/3/1/1.pbf", map[string]string{"If-None-Match": etag})
	if r.Code != http.StatusNotModified || r.Body.Len() != 0 {
		t.Fatalf("matching If-None-Match: got %d with %d bytes", r.Code, r.Body.Len())
	}
	r = get(h, "/tiles/connA/parcels/3/1/1.pbf", map[string]string{"If-None-Match": `W/"0000000000000000", ` + etag})
	if r.Code != http.StatusNotModified {
		t.Fatalf("ETag list containing the current tag: got %d", r.Code)
	}
	r = get(h, "/tiles/connA/parcels/3/1/1.pbf", map[string]string{"If-None-Match": `W/"0000000000000000"`})
	if r.Code != 200 {
		t.Fatalf("stale ETag must get the tile, got %d", r.Code)
	}
}

func TestVersionedEndpoint(t *testing.T) {
	a := &fakeAdapter{id: "connA"}
	h := setup(t, cacheCfg(), map[string]*fakeAdapter{"connA.parcels": a}, "table")
	r := get(h, "/api/v1/tiles/connA/parcels/4/2/3.pbf", nil)
	if r.Code != 200 || r.Body.Len() == 0 {
		t.Fatalf("/api/v1/tiles: %d %s", r.Code, r.Body.String())
	}
}

func TestDifferentFiltersAreDifferentTiles(t *testing.T) {
	a := &fakeAdapter{id: "connA", body: func(t db.Tile, o db.TileOptions) []byte {
		return []byte(fmt.Sprintf("filter=%s", o.Filter))
	}}
	h := setup(t, cacheCfg(), map[string]*fakeAdapter{"connA.parcels": a}, "table")
	x := get(h, "/tiles/connA/parcels/8/1/1.pbf?filter=status='open'", nil).Body.String()
	y := get(h, "/tiles/connA/parcels/8/1/1.pbf?filter=status='closed'", nil).Body.String()
	if x == y {
		t.Fatalf("two filters returned the same cached tile: %q", x)
	}
	// Same parameters in a different order are the same tile.
	get(h, "/tiles/connA/parcels/8/2/2.pbf?a=1&b=2", nil)
	if r := get(h, "/tiles/connA/parcels/8/2/2.pbf?b=2&a=1", nil); r.Header().Get("X-Tile-Cache") != "l1" {
		t.Fatalf("parameter order must not change the cache key, got %s", r.Header().Get("X-Tile-Cache"))
	}
}

func TestTenantIsolationAcrossConnections(t *testing.T) {
	a, b := &fakeAdapter{id: "tenantA"}, &fakeAdapter{id: "tenantB"}
	// Both connections expose a layer with the same ID ("public.parcels").
	h := setup(t, cacheCfg(), map[string]*fakeAdapter{"tenantA.parcels": a, "tenantB.parcels": b}, "table")
	get(h, "/tiles/tenantA/parcels/9/9/9.pbf", nil)
	r := get(h, "/tiles/tenantB/parcels/9/9/9.pbf", nil)
	if !bytes.HasPrefix(r.Body.Bytes(), []byte("tenantB:")) || b.calls.Load() != 1 {
		t.Fatalf("tenant B received another connection's tile: %q", r.Body.Bytes()[:20])
	}
}

func TestConcurrentDuplicateRequestsHitDatabaseOnce(t *testing.T) {
	a := &fakeAdapter{id: "connA", delay: 50 * time.Millisecond}
	h := setup(t, cacheCfg(), map[string]*fakeAdapter{"connA.parcels": a}, "table")
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r := get(h, "/tiles/connA/parcels/14/100/200.pbf", nil); r.Code != 200 {
				t.Errorf("status %d", r.Code)
			}
		}()
	}
	wg.Wait()
	if a.calls.Load() != 1 {
		t.Fatalf("40 concurrent requests for one tile ran %d database queries", a.calls.Load())
	}
}

func TestFunctionLayersAreNotCached(t *testing.T) {
	a := &fakeAdapter{id: "connA"}
	h := setup(t, cacheCfg(), map[string]*fakeAdapter{"connA.parcels": a}, "function")
	get(h, "/tiles/connA/parcels/2/1/1.pbf", nil)
	r := get(h, "/tiles/connA/parcels/2/1/1.pbf", nil)
	if r.Header().Get("X-Tile-Cache") != "uncached" || a.calls.Load() != 2 {
		t.Fatalf("function layer served from %s, calls %d", r.Header().Get("X-Tile-Cache"), a.calls.Load())
	}
}

func TestInvalidateLayerOnly(t *testing.T) {
	a, b := &fakeAdapter{id: "connA"}, &fakeAdapter{id: "connB"}
	h := setup(t, cacheCfg(), map[string]*fakeAdapter{"connA.parcels": a, "connB.parcels": b}, "table")
	get(h, "/tiles/connA/parcels/5/5/5.pbf", nil)
	get(h, "/tiles/connB/parcels/5/5/5.pbf", nil)
	if err := tileService.Invalidate(context.Background(), "connA", "public.parcels"); err != nil {
		t.Fatal(err)
	}
	if r := get(h, "/tiles/connA/parcels/5/5/5.pbf", nil); r.Header().Get("X-Tile-Cache") != "generated" {
		t.Fatalf("invalidated layer served from %s", r.Header().Get("X-Tile-Cache"))
	}
	if r := get(h, "/tiles/connB/parcels/5/5/5.pbf", nil); r.Header().Get("X-Tile-Cache") != "l1" {
		t.Fatalf("other connection lost its cache: %s", r.Header().Get("X-Tile-Cache"))
	}
}

func TestQueryTimeoutReturns504(t *testing.T) {
	cfg := cacheCfg()
	cfg.GenerateTimeout = 20 * time.Millisecond
	a := &fakeAdapter{id: "connA", delay: time.Second}
	h := setup(t, cfg, map[string]*fakeAdapter{"connA.parcels": a}, "table")
	if r := get(h, "/tiles/connA/parcels/1/1/1.pbf", nil); r.Code != http.StatusGatewayTimeout {
		t.Fatalf("slow query: got %d, want 504", r.Code)
	}
}

func TestParseByteSize(t *testing.T) {
	for in, want := range map[string]int64{"1024": 1024, "256MB": 256 << 20, "512KiB": 512 << 10, "1g": 1 << 30, "1.5GB": 3 << 29} {
		if got, err := parseByteSize(in); err != nil || got != want {
			t.Errorf("parseByteSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := parseByteSize("lots"); err == nil {
		t.Error("invalid size accepted")
	}
}

func TestAcceptsGzip(t *testing.T) {
	for hdr, want := range map[string]bool{"gzip": true, "br, gzip;q=0.8": true, "gzip;q=0": false, "identity": false, "": false, "*": true} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Accept-Encoding", hdr)
		if got := acceptsGzip(r); got != want {
			t.Errorf("Accept-Encoding %q: %v, want %v", hdr, got, want)
		}
	}
}

func TestTileRange(t *testing.T) {
	x0, y0, x1, y1 := tileRange([]float64{72.4, 18.6, 73.4, 19.6}, 10)
	if x0 != 717 || x1 != 720 || y0 != 455 || y1 != 458 { // cross-checked with benchmark/bench lonlat_to_tile
		t.Fatalf("tileRange = %d,%d..%d,%d", x0, y0, x1, y1)
	}
	if n := countWarmTiles(warmRequest{MinZoom: 0, MaxZoom: 2, BBox: []float64{-180, -85, 180, 85}}); n != 1+4+16 {
		t.Fatalf("world z0-2 should be 21 tiles, got %d", n)
	}
}

func TestTilesAreCompressedOnceThroughServerMiddleware(t *testing.T) {
	a := &fakeAdapter{id: "connA"}
	h := compressExceptTiles(setup(t, cacheCfg(), map[string]*fakeAdapter{"connA.parcels": a}, "table"))
	get(h, "/tiles/connA/parcels/6/6/6.pbf", map[string]string{"Accept-Encoding": "gzip"})
	r := get(h, "/tiles/connA/parcels/6/6/6.pbf", map[string]string{"Accept-Encoding": "gzip, deflate"})
	if r.Header().Get("X-Tile-Cache") != "l1" || r.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("cached tile: source %s, encoding %q", r.Header().Get("X-Tile-Cache"), r.Header().Get("Content-Encoding"))
	}
	want, _ := a.GetTile(context.Background(), "public.parcels", db.Tile{Zoom: 6, X: 6, Y: 6}, db.TileOptions{})
	if got := gunzip(t, r.Body.Bytes()); !bytes.Equal(got, want) {
		t.Fatal("tile must be gzip-encoded exactly once (no second compression layer)")
	}
	// Non-tile responses are still compressed by the middleware.
	other := compressExceptTiles(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(bytes.Repeat([]byte("x"), 2000)) }))
	if get(other, "/api/layers", map[string]string{"Accept-Encoding": "gzip"}).Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("non-tile responses should still be compressed")
	}
}
