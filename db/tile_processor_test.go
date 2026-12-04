package db

import (
	"math"
	"testing"
	"time"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/mvt"
)

func TestCalculateTileTolerance(t *testing.T) {
	extent := 4096

	tests := []struct {
		zoom     int
		expected float64
	}{
		{zoom: 0, expected: float64(extent) * 0.025},
		{zoom: 3, expected: float64(extent) * 0.025},
		{zoom: 4, expected: float64(extent) * 0.020},
		{zoom: 5, expected: float64(extent) * 0.020},
		{zoom: 6, expected: float64(extent) * 0.010},
		{zoom: 8, expected: float64(extent) * 0.010},
		{zoom: 9, expected: float64(extent) * 0.005},
		{zoom: 11, expected: float64(extent) * 0.005},
		{zoom: 12, expected: float64(extent) * 0.002},
		{zoom: 14, expected: float64(extent) * 0.002},
		{zoom: 15, expected: 0.5},
		{zoom: 20, expected: 0.5},
	}

	for _, tc := range tests {
		actual := CalculateTileTolerance(tc.zoom, extent)
		if math.Abs(actual-tc.expected) > 1e-6 {
			t.Errorf("zoom %d: expected tolerance %f, got %f", tc.zoom, tc.expected, actual)
		}
	}
}

func TestIsTooSmall(t *testing.T) {
	// Points should never be marked as too small
	pt := orb.Point{10, 10}
	if IsTooSmall(pt, 1.0) {
		t.Errorf("expected Point to never be marked as too small")
	}

	// Tiny line smaller than 0.5 pixel
	tinyLine := orb.LineString{
		orb.Point{10.0, 10.0},
		orb.Point{10.2, 10.1},
	}
	if !IsTooSmall(tinyLine, 0.5) {
		t.Errorf("expected line with width/height < 0.5 to be marked as too small")
	}

	// Normal line
	normalLine := orb.LineString{
		orb.Point{10.0, 10.0},
		orb.Point{50.0, 50.0},
	}
	if IsTooSmall(normalLine, 0.5) {
		t.Errorf("expected normal line not to be marked as too small")
	}

	// Sub-pixel polygon (0.1 x 0.1)
	tinyPoly := orb.Polygon{
		orb.Ring{
			orb.Point{0.0, 0.0},
			orb.Point{0.1, 0.0},
			orb.Point{0.1, 0.1},
			orb.Point{0.0, 0.1},
			orb.Point{0.0, 0.0},
		},
	}
	if !IsTooSmall(tinyPoly, 0.5) {
		t.Errorf("expected sub-pixel polygon to be marked as too small")
	}

	// Visible polygon
	normalPoly := orb.Polygon{
		orb.Ring{
			orb.Point{0.0, 0.0},
			orb.Point{10.0, 0.0},
			orb.Point{10.0, 10.0},
			orb.Point{0.0, 10.0},
			orb.Point{0.0, 0.0},
		},
	}
	if IsTooSmall(normalPoly, 0.5) {
		t.Errorf("expected visible polygon not to be marked as too small")
	}
}

func TestPreReduceGeometry(t *testing.T) {
	// Create a LineString with many redundant vertices within 1 pixel
	var pts orb.LineString
	for i := 0; i <= 100; i++ {
		// Points spaced by 0.1 pixels
		pts = append(pts, orb.Point{float64(i) * 0.1, 0.0})
	}
	// Total span is 0 to 10.0 with 101 vertices
	reduced := PreReduceGeometry(pts, 1.0)
	reducedLine, ok := reduced.(orb.LineString)
	if !ok {
		t.Fatalf("expected reduced geometry to be orb.LineString")
	}

	// With gridSize = 1.0, 101 vertices should reduce to ~11 vertices
	if len(reducedLine) >= len(pts) {
		t.Errorf("expected vertex reduction from %d vertices, got %d", len(pts), len(reducedLine))
	}
	if len(reducedLine) > 15 {
		t.Errorf("expected around 11 vertices after 1.0 pixel grid decimation, got %d", len(reducedLine))
	}
	// First and last point must be preserved
	if reducedLine[0] != pts[0] {
		t.Errorf("expected first point %v, got %v", pts[0], reducedLine[0])
	}
	if reducedLine[len(reducedLine)-1] != pts[len(pts)-1] {
		t.Errorf("expected last point %v, got %v", pts[len(pts)-1], reducedLine[len(reducedLine)-1])
	}
}

func TestClipGeometry(t *testing.T) {
	minX, minY, maxX, maxY := 0.0, 0.0, 100.0, 100.0

	// 1. Point inside
	ptInside := orb.Point{50, 50}
	if ClipGeometry(ptInside, minX, minY, maxX, maxY) == nil {
		t.Errorf("expected inside point to remain")
	}

	// 2. Point outside
	ptOutside := orb.Point{150, 50}
	if ClipGeometry(ptOutside, minX, minY, maxX, maxY) != nil {
		t.Errorf("expected outside point to be clipped to nil")
	}

	// 3. Line crossing tile boundary
	line := orb.LineString{
		orb.Point{-50, 50}, // outside left
		orb.Point{150, 50}, // outside right
	}
	clippedLine := ClipGeometry(line, minX, minY, maxX, maxY)
	if clippedLine == nil {
		t.Fatalf("expected crossing line to be clipped, got nil")
	}
	cLine, ok := clippedLine.(orb.LineString)
	if !ok {
		t.Fatalf("expected LineString after clipping, got %T", clippedLine)
	}
	if len(cLine) != 2 {
		t.Fatalf("expected 2 vertices in clipped line, got %d", len(cLine))
	}
	if math.Abs(cLine[0].X()-minX) > 1e-4 || math.Abs(cLine[1].X()-maxX) > 1e-4 {
		t.Errorf("expected line to be clipped between %f and %f, got %v", minX, maxX, cLine)
	}

	// 4. Polygon crossing tile boundary
	poly := orb.Polygon{
		orb.Ring{
			orb.Point{-50, -50},
			orb.Point{150, -50},
			orb.Point{150, 150},
			orb.Point{-50, 150},
			orb.Point{-50, -50},
		},
	}
	clippedPoly := ClipGeometry(poly, minX, minY, maxX, maxY)
	if clippedPoly == nil {
		t.Fatalf("expected crossing polygon to be clipped, got nil")
	}
	cPoly, ok := clippedPoly.(orb.Polygon)
	if !ok || len(cPoly) == 0 {
		t.Fatalf("expected Polygon after clipping")
	}
	// Clipped box should be within [0, 0, 100, 100]
	bound := cPoly.Bound()
	if bound.Min.X() < minX || bound.Min.Y() < minY || bound.Max.X() > maxX || bound.Max.Y() > maxY {
		t.Errorf("clipped polygon exceeded bounding box: %v", bound)
	}
}

func TestTileProcessorBudgetLimits(t *testing.T) {
	maxFeatures := 5
	maxVertices := 20
	tp := NewTileProcessor(5, 4096, 256, maxFeatures, maxVertices)

	// Add 10 separate points (each point is 1 feature and 1 vertex)
	addedCount := 0
	for i := 0; i < 10; i++ {
		// Place each point in a different 100x100 pixel coordinate
		p := orb.Point{float64(i * 100), float64(i * 100)}
		ok := tp.AddFeature(p, map[string]interface{}{"idx": i})
		if ok {
			addedCount++
		} else {
			break
		}
	}

	// Should stop when reaching maxFeatures = 5
	if addedCount != maxFeatures {
		t.Errorf("expected to stop at maxFeatures %d, but processed %d features", maxFeatures, addedCount)
	}
	if tp.FeatureCount != maxFeatures {
		t.Errorf("expected FeatureCount %d, got %d", maxFeatures, tp.FeatureCount)
	}

	// Test MVT Encoding
	mvtBytes, err := tp.Encode("test_layer")
	if err != nil {
		t.Fatalf("failed to encode MVT: %v", err)
	}
	if len(mvtBytes) == 0 {
		t.Errorf("expected non-empty MVT byte slice")
	}

	// Decode back to verify features
	layers, err := mvt.Unmarshal(mvtBytes)
	if err != nil {
		t.Fatalf("failed to unmarshal MVT: %v", err)
	}
	if len(layers) != 1 || len(layers[0].Features) != maxFeatures {
		t.Errorf("expected %d features in MVT layer, got %d", maxFeatures, len(layers[0].Features))
	}
}

func TestTileCache(t *testing.T) {
	cache := NewTileCache(1, 10) // 1 second TTL, 10 items capacity

	tile := Tile{Zoom: 5, X: 10, Y: 15, Ext: "mvt"}
	props := []string{"name", "type"}
	key := cache.GenerateKey("roads", tile, 5000, props, "", 256, 4096)

	// Initially cache miss
	_, found := cache.Get(key)
	if found {
		t.Errorf("expected cache miss initially")
	}

	// Set tile data
	dummyData := []byte("tile-payload-protobuf")
	cache.Set(key, dummyData)

	// Cache hit
	cached, found := cache.Get(key)
	if !found {
		t.Fatalf("expected cache hit after Set")
	}
	if string(cached) != string(dummyData) {
		t.Errorf("expected %s, got %s", string(dummyData), string(cached))
	}

	// Verify TTL expiry
	time.Sleep(1100 * time.Millisecond)
	_, found = cache.Get(key)
	if found {
		t.Errorf("expected item to expire after TTL")
	}
}

func TestTileProcessor_SmallPolygonNeverDropped(t *testing.T) {
	// Simulate 50x50 pixel polygon at zoom 7 (e.g. polygons_large 0.035 deg at zoom 7)
	poly := orb.Polygon{
		orb.Ring{
			orb.Point{100.0, 100.0},
			orb.Point{150.0, 100.0},
			orb.Point{150.0, 150.0},
			orb.Point{100.0, 150.0},
			orb.Point{100.0, 100.0},
		},
	}

	tp := NewTileProcessor(7, 4096, 256, 50000, 250000)
	added := tp.AddFeature(poly, map[string]interface{}{"name": "Zone Polygon"})
	if !added {
		t.Fatalf("expected AddFeature to return true")
	}

	if tp.FeatureCount != 1 || len(tp.Features) != 1 {
		t.Fatalf("expected 1 feature, got count %d, features len %d", tp.FeatureCount, len(tp.Features))
	}

	resPoly, ok := tp.Features[0].Geometry.(orb.Polygon)
	if !ok || len(resPoly) == 0 {
		t.Fatalf("expected feature to be a non-empty Polygon, got %T", tp.Features[0].Geometry)
	}

	if math.Abs(polygonRingArea(resPoly[0])) < 1e-4 {
		t.Errorf("expected polygon to maintain positive area, got %f", polygonRingArea(resPoly[0]))
	}

	mvtBytes, err := tp.Encode("polygons_large")
	if err != nil || len(mvtBytes) == 0 {
		t.Fatalf("expected non-empty MVT bytes, got err: %v, len: %d", err, len(mvtBytes))
	}
}

func TestAddFeatureWithID(t *testing.T) {
	tp := NewTileProcessor(5, 4096, 256, 100, 1000)
	pt := orb.Point{2048, 2048}

	added := tp.AddFeatureWithID(12345, pt, map[string]interface{}{"name": "Point 12345"})
	if !added {
		t.Fatalf("expected AddFeatureWithID to succeed")
	}

	if len(tp.Features) != 1 {
		t.Fatalf("expected 1 feature, got %d", len(tp.Features))
	}

	feat := tp.Features[0]
	if feat.ID != 12345 {
		t.Errorf("expected feature ID 12345, got %v", feat.ID)
	}

	// Test multi-layer encoding
	mvtBytes, err := tp.EncodeLayers("test_schema.test_layer", "test_layer")
	if err != nil {
		t.Fatalf("unexpected error encoding MVT layers: %v", err)
	}
	if len(mvtBytes) == 0 {
		t.Fatalf("expected non-empty MVT bytes")
	}

	layers, err := mvt.Unmarshal(mvtBytes)
	if err != nil {
		t.Fatalf("failed to unmarshal MVT bytes: %v", err)
	}
	if len(layers) != 2 {
		t.Errorf("expected 2 MVT layers, got %d", len(layers))
	}
}

