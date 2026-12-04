package db

import (
	"math"
	"strings"
	"testing"

	"github.com/paulmach/orb"
)

func TestMVTLayerNames(t *testing.T) {
	defer func(v bool) { MVTLayerAliases = v }(MVTLayerAliases)

	MVTLayerAliases = false
	if got := MVTLayerNames("roads", "db.roads", "default"); len(got) != 1 || got[0] != "roads" {
		t.Fatalf("aliases off: got %v, want [roads]", got)
	}
	if got := MVTLayerNames("", "db.roads"); len(got) != 1 || got[0] != "db.roads" {
		t.Fatalf("empty canonical: got %v, want first alias", got)
	}

	MVTLayerAliases = true
	got := MVTLayerNames("roads", "db.roads", "default")
	if len(got) != 3 || got[0] != "roads" || got[2] != "default" {
		t.Fatalf("aliases on: got %v", got)
	}
}

func TestEncodeLayersSingleNameShrinksTile(t *testing.T) {
	defer func(v bool) { MVTLayerAliases = v }(MVTLayerAliases)
	tp := NewTileProcessor(10, 4096, 64, 0, 0)
	for i := 0; i < 50; i++ {
		tp.AddFeature(orb.Point{float64(i * 40), float64(i * 40)}, map[string]interface{}{"n": i})
	}
	MVTLayerAliases = false
	one, _ := tp.EncodeLayers(MVTLayerNames("t", "a.t", "b.t", "c.t", "default")...)
	MVTLayerAliases = true
	five, _ := tp.EncodeLayers(MVTLayerNames("t", "a.t", "b.t", "c.t", "default")...)
	if len(five) < 4*len(one) {
		t.Fatalf("expected aliases to repeat features: single=%d aliases=%d", len(one), len(five))
	}
}

func planFor(t *testing.T, geoAware bool, srid int, axis string, lonMin, lonMax float64, order string, limit int) *mysqlIndexedPlan {
	t.Helper()
	a := &MySQLAdapter{geoAware: geoAware}
	lyr := &MySQLLayer{Schema: "s", Table: "t", SRID: srid, AxisOrder: axis}
	merc := Bounds{Xmin: 8e6, Ymin: 2e6, Xmax: 8.1e6, Ymax: 2.1e6}
	return a.buildIndexedPlan(lyr, "geom", []string{"`id`"}, lonMin, 18.9, lonMax, 19.3, merc, "", order, limit, 0)
}

func TestIndexedPlanNeverUsesOR(t *testing.T) {
	cases := []struct {
		name      string
		geoAware  bool
		srid      int
		axis      string
		lonMin    float64
		lonMax    float64
		wantUnion bool
		wantArgs  int
	}{
		{"mysql8 4326 axis unknown, lon<90: canonical + legacy branch", true, 4326, axisUnknown, 72.7, 73.1, true, 3},
		{"mysql8 4326 proven lon/lat: canonical only", true, 4326, axisLonLat, 72.7, 73.1, false, 1},
		{"mysql8 4326 unknown but lon>90: legacy impossible", true, 4326, axisUnknown, 91.5, 92.0, false, 1},
		{"srid 0 unknown: both orders", true, 0, axisUnknown, 72.7, 73.1, true, 3},
		{"srid 0 proven lat/lon: swapped only", true, 0, axisLatLon, 72.7, 73.1, false, 1},
		{"mysql5.7/mariadb 4326 is cartesian", false, 4326, axisLonLat, 72.7, 73.1, false, 1},
		{"web mercator", true, 3857, axisUnknown, 72.7, 73.1, false, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := planFor(t, c.geoAware, c.srid, c.axis, c.lonMin, c.lonMax, "", 5000)
			if p == nil {
				t.Fatal("expected a plan")
			}
			if strings.Contains(strings.ToUpper(p.sql), " OR ") {
				t.Fatalf("plan must not OR spatial predicates (defeats SPATIAL index):\n%s", p.sql)
			}
			if got := strings.Contains(p.sql, "UNION ALL"); got != c.wantUnion {
				t.Fatalf("UNION ALL = %v, want %v:\n%s", got, c.wantUnion, p.sql)
			}
			if len(p.args) != c.wantArgs || strings.Count(p.sql, "?") != c.wantArgs {
				t.Fatalf("args=%d placeholders=%d, want %d:\n%s", len(p.args), strings.Count(p.sql, "?"), c.wantArgs, p.sql)
			}
			if c.srid == 3857 != p.mercator {
				t.Fatalf("mercator flag = %v for srid %d", p.mercator, c.srid)
			}
		})
	}
}

func TestIndexedPlanUnsupportedSRIDFallsBack(t *testing.T) {
	if p := planFor(t, true, 32643, axisUnknown, 72.7, 73.1, "", 0); p != nil {
		t.Fatalf("expected nil plan for an unhandled SRID, got:\n%s", p.sql)
	}
}

func TestIndexedPlanOrderAndLimitApplyToUnion(t *testing.T) {
	p := planFor(t, true, 4326, axisUnknown, 72.7, 73.1, "ORDER BY `id` ASC", 100)
	if !strings.HasSuffix(strings.TrimSpace(p.sql), "ORDER BY `id` ASC LIMIT 100") {
		t.Fatalf("order/limit must apply to the combined rows:\n%s", p.sql)
	}
	if strings.Count(p.sql, "LIMIT") != 1 {
		t.Fatalf("branches must not be limited before a global ORDER BY:\n%s", p.sql)
	}
	q := planFor(t, true, 4326, axisUnknown, 72.7, 73.1, "", 100)
	if strings.Count(q.sql, "LIMIT 100") != 3 {
		t.Fatalf("without ORDER BY each branch may stop early:\n%s", q.sql)
	}
}

func TestProjectKnownAxes(t *testing.T) {
	tile := Tile{Zoom: 10, X: 719, Y: 456}
	tb := CalculateTileBounds(tile, Bounds{Xmin: -20037508.3427892, Ymin: -20037508.3427892, Xmax: 20037508.3427892, Ymax: 20037508.3427892})
	cx, cy := (tb.Xmin+tb.Xmax)/2, (tb.Ymin+tb.Ymax)/2
	lon, lat, _, _ := MercatorToLonLat(cx, cy, cx, cy)

	check := func(name string, g orb.Geometry) {
		p := g.(orb.Point)
		if math.Abs(p[0]-2048) > 0.5 || math.Abs(p[1]-2048) > 0.5 {
			t.Fatalf("%s: tile centre projected to %v, want ~(2048,2048)", name, p)
		}
	}
	check("lon/lat", projectKnownAxes(orb.Point{lon, lat}, false, false, tb, 4096))
	check("lat/lon swapped", projectKnownAxes(orb.Point{lat, lon}, false, true, tb, 4096))
	check("mercator", projectKnownAxes(orb.Point{cx, cy}, true, false, tb, 4096))

	// Matches the heuristic projector where its guesses are right (India data).
	legacy := projectGeometry(orb.Point{lon, lat}, 4326, tb, 4096).(orb.Point)
	known := projectKnownAxes(orb.Point{lon, lat}, false, false, tb, 4096).(orb.Point)
	if math.Abs(legacy[0]-known[0]) > 1e-6 || math.Abs(legacy[1]-known[1]) > 1e-6 {
		t.Fatalf("known-axis projection %v differs from legacy %v", known, legacy)
	}
}

func TestProjectKnownAxesHighLatitudeNotSwapped(t *testing.T) {
	// Oslo (lon 10.75, lat 59.91): the legacy heuristic treats |x|<=45 && |y|>=55
	// as "lat/lon" and would swap it; known-axis projection must not.
	tile := Tile{Zoom: 10, X: 542, Y: 297}
	tb := CalculateTileBounds(tile, Bounds{Xmin: -20037508.3427892, Ymin: -20037508.3427892, Xmax: 20037508.3427892, Ymax: 20037508.3427892})
	p := projectKnownAxes(orb.Point{10.75, 59.91}, false, false, tb, 4096).(orb.Point)
	if p[0] < -256 || p[0] > 4352 || p[1] < -256 || p[1] > 4352 {
		t.Fatalf("Oslo should fall inside its own tile, got %v", p)
	}
}
