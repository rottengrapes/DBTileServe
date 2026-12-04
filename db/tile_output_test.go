package db

import (
	"fmt"
	"math"
	"testing"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/mvt"
)

// wiggly returns a 400-vertex line across the tile with tiny zig-zags that
// simplification should remove at low zoom.
func wiggly() orb.LineString {
	ls := orb.LineString{}
	for i := 0; i < 400; i++ {
		ls = append(ls, orb.Point{float64(i) * 10, 2000 + math.Mod(float64(i), 2)*3})
	}
	return ls
}

func vertices(t *testing.T, zoom int) int {
	t.Helper()
	tp := NewTileProcessor(zoom, 4096, 64, 0, 0)
	tp.AddFeature(wiggly(), map[string]interface{}{"k": "v"})
	b, err := tp.Encode("lines")
	if err != nil {
		t.Fatal(err)
	}
	layers, err := mvt.Unmarshal(b)
	if err != nil || len(layers) != 1 || len(layers[0].Features) != 1 {
		t.Fatalf("invalid MVT: %v (%d layers)", err, len(layers))
	}
	return len(layers[0].Features[0].Geometry.(orb.LineString))
}

func TestSimplificationSwitchAndFactor(t *testing.T) {
	defer func(e bool, f float64) { SimplificationEnabled, SimplificationFactor = e, f }(SimplificationEnabled, SimplificationFactor)

	SimplificationEnabled, SimplificationFactor = true, 1
	low := vertices(t, 4)
	if low >= 400 {
		t.Fatalf("zoom 4 should simplify the line, kept %d of 400 vertices", low)
	}
	SimplificationEnabled = false
	if off := vertices(t, 4); off <= low {
		t.Fatalf("TILE_SIMPLIFICATION_ENABLED=false should keep more vertices: off=%d on=%d", off, low)
	}
	SimplificationEnabled, SimplificationFactor = true, 0.01
	if fine := vertices(t, 4); fine <= low {
		t.Fatalf("a smaller factor should keep more detail: factor 0.01 -> %d, factor 1 -> %d", fine, low)
	}
}

func TestEncodedTileIsValidAndClipped(t *testing.T) {
	tp := NewTileProcessor(12, 4096, 64, 0, 0)
	// A polygon extending far beyond the tile on every side, and a point inside.
	tp.AddFeatureWithID(uint64(7), orb.Polygon{{{-5000, -5000}, {9000, -5000}, {9000, 9000}, {-5000, 9000}, {-5000, -5000}}},
		map[string]interface{}{"name": "big", "value": 1.5})
	tp.AddFeature(orb.Point{100, 200}, map[string]interface{}{"name": "pt"})
	b, err := tp.Encode("parcels")
	if err != nil {
		t.Fatal(err)
	}
	layers, err := mvt.Unmarshal(b)
	if err != nil {
		t.Fatalf("tile does not decode as MVT: %v", err)
	}
	l := layers[0]
	if l.Name != "parcels" || l.Extent != 4096 || l.Version != 2 || len(l.Features) != 2 {
		t.Fatalf("unexpected layer: name=%s extent=%d version=%d features=%d", l.Name, l.Extent, l.Version, len(l.Features))
	}
	for _, f := range l.Features {
		bd := f.Geometry.Bound()
		if bd.Min.X() < -64 || bd.Min.Y() < -64 || bd.Max.X() > 4096+64 || bd.Max.Y() > 4096+64 {
			t.Fatalf("geometry not clipped to tile + buffer: %v", bd)
		}
		if f.Properties["name"] == "big" && fmt.Sprint(f.ID) != "7" {
			t.Fatalf("feature id lost: %v", f.ID)
		}
	}
}

func TestDensifiedBoxFollowsParallels(t *testing.T) {
	ring := densifiedBox(68, 8, 97.5, 37)
	if len(ring) != 4*32+1 || ring[0][0] != ring[len(ring)-1][0] || ring[0][1] != ring[len(ring)-1][1] {
		t.Fatalf("ring must be closed with 129 vertices, got %d", len(ring))
	}
	maxGap := 0.0
	for i := 1; i < len(ring); i++ {
		maxGap = math.Max(maxGap, math.Hypot(ring[i][0]-ring[i-1][0], ring[i][1]-ring[i-1][1]))
		if y := ring[i][1]; y < 8 || y > 37 {
			t.Fatalf("vertex outside the box: %v", ring[i])
		}
	}
	if maxGap > 1.0 {
		t.Fatalf("edges not densified enough: longest segment %.2f degrees", maxGap)
	}
}

func TestPointThinningSwitch(t *testing.T) {
	defer func(v bool) { PointThinningEnabled = v }(PointThinningEnabled)
	count := func() int {
		tp := NewTileProcessor(5, 4096, 64, 0, 0)
		for i := 0; i < 100; i++ { // 100 points within one 1x1 cell
			tp.AddFeature(orb.Point{100 + float64(i)*0.001, 100}, map[string]interface{}{"i": i})
		}
		return len(tp.Features)
	}
	PointThinningEnabled = true
	if n := count(); n != 1 {
		t.Fatalf("thinning on: expected 1 point per cell at z5, got %d", n)
	}
	PointThinningEnabled = false
	if n := count(); n != 100 {
		t.Fatalf("thinning off: every point must be kept, got %d", n)
	}
}
