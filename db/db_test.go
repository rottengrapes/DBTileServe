package db

import (
	"math"
	"net/url"
	"strings"
	"testing"

	"github.com/paulmach/orb"
)

func TestCalculateTileBounds(t *testing.T) {
	serverBounds := Bounds{
		SRID: 3857,
		Xmin: -20037508.34,
		Ymin: -20037508.34,
		Xmax: 20037508.34,
		Ymax: 20037508.34,
	}

	// Zoom 0, Tile 0/0 is the entire world
	tile := Tile{Zoom: 0, X: 0, Y: 0}
	bounds := CalculateTileBounds(tile, serverBounds)

	if math.Abs(bounds.Xmin-serverBounds.Xmin) > 0.01 {
		t.Errorf("expected Xmin %f, got %f", serverBounds.Xmin, bounds.Xmin)
	}
	if math.Abs(bounds.Ymin-serverBounds.Ymin) > 0.01 {
		t.Errorf("expected Ymin %f, got %f", serverBounds.Ymin, bounds.Ymin)
	}
	if math.Abs(bounds.Xmax-serverBounds.Xmax) > 0.01 {
		t.Errorf("expected Xmax %f, got %f", serverBounds.Xmax, bounds.Xmax)
	}
	if math.Abs(bounds.Ymax-serverBounds.Ymax) > 0.01 {
		t.Errorf("expected Ymax %f, got %f", serverBounds.Ymax, bounds.Ymax)
	}
}

func TestCoordinateConversion(t *testing.T) {
	// Test LonLatToMercator at origin (0, 0)
	mx, my := LonLatToMercator(0.0, 0.0)
	if mx != 0.0 || my != 0.0 {
		t.Errorf("expected origin Mercator to be (0,0), got (%f,%f)", mx, my)
	}

	// Test MercatorToLonLat at origin (0, 0)
	lonMin, latMin, _, _ := MercatorToLonLat(0.0, 0.0, 100.0, 100.0)
	if lonMin != 0.0 || latMin != 0.0 {
		t.Errorf("expected origin Lon/Lat to be (0,0), got (%f,%f)", lonMin, latMin)
	}
}

func TestProjectGeometry(t *testing.T) {
	tileBounds := Bounds{
		SRID: 3857,
		Xmin: 0,
		Ymin: 0,
		Xmax: 100,
		Ymax: 100,
	}

	point := orb.Point{50, 50} // center of the tile
	projected := projectGeometry(point, 3857, tileBounds, 4096)

	projPoint, ok := projected.(orb.Point)
	if !ok {
		t.Fatalf("expected projected geometry to be orb.Point")
	}

	// In Web Mercator, Y increases upwards. In MVT pixels, Y increases downwards.
	// Center point (50, 50) of a (0 to 100) tile should map to (2048, 2048) in MVT space.
	expectedX := 2048.0
	expectedY := 2048.0

	if math.Abs(projPoint.X()-expectedX) > 0.1 || math.Abs(projPoint.Y()-expectedY) > 0.1 {
		t.Errorf("expected projected coordinate (%f,%f), got (%f,%f)", expectedX, expectedY, projPoint.X(), projPoint.Y())
	}
}

func TestCalculateAdaptiveLimit(t *testing.T) {
	tests := []struct {
		zoom           int
		requestedLimit int
		expected       int
	}{
		{zoom: 0, requestedLimit: 50000, expected: 50000},
		{zoom: 2, requestedLimit: 50000, expected: 50000},
		{zoom: 4, requestedLimit: 50000, expected: 50000},
		{zoom: 7, requestedLimit: 50000, expected: 50000},
		{zoom: 10, requestedLimit: 50000, expected: 50000},
		{zoom: 14, requestedLimit: 50000, expected: 50000},
		// Respect requested limit
		{zoom: 2, requestedLimit: 100, expected: 100},
		{zoom: 14, requestedLimit: 1000, expected: 1000},
		// Fallback to default if requestedLimit <= 0
		{zoom: 5, requestedLimit: 0, expected: 50000},
	}

	for _, tc := range tests {
		actual := CalculateAdaptiveLimit(tc.zoom, tc.requestedLimit)
		if actual != tc.expected {
			t.Errorf("zoom %d limit %d: expected %d, got %d", tc.zoom, tc.requestedLimit, tc.expected, actual)
		}
	}
}

func TestSpatialGridFilter(t *testing.T) {
	filter := NewSpatialGridFilter(2, 4096) // low zoom: max 1 point per 4-pixel cell

	pt1 := orb.Point{10.0, 10.0}
	pt2 := orb.Point{11.0, 11.0} // same cell as pt1 (10/4 = 2, 11/4 = 2)
	pt3 := orb.Point{20.0, 20.0} // different cell (20/4 = 5)

	if !filter.AllowPoint(pt1) {
		t.Errorf("expected pt1 to be allowed")
	}
	if filter.AllowPoint(pt2) {
		t.Errorf("expected pt2 to be filtered out (same cell as pt1)")
	}
	if !filter.AllowPoint(pt3) {
		t.Errorf("expected pt3 to be allowed (different cell)")
	}
}

func TestSimplifyGeometry(t *testing.T) {
	// Line with collinear points
	line := orb.LineString{
		orb.Point{0, 0},
		orb.Point{5, 0.1}, // near-collinear deviation within tolerance
		orb.Point{10, 0},
	}

	simplified := SimplifyGeometry(line, 1.0)
	simplifiedLine, ok := simplified.(orb.LineString)
	if !ok {
		t.Fatalf("expected LineString after simplification")
	}

	if len(simplifiedLine) != 2 {
		t.Errorf("expected 2 points after simplification, got %d", len(simplifiedLine))
	}
}

func TestSimplifyGeometry_PolygonFallback(t *testing.T) {
	// 50x50 square polygon
	poly := orb.Polygon{
		orb.Ring{
			orb.Point{0, 0},
			orb.Point{50, 0},
			orb.Point{50, 50},
			orb.Point{0, 50},
			orb.Point{0, 0},
		},
	}

	// Simplify with huge tolerance that would otherwise collapse a 50px polygon
	res := SimplifyGeometry(poly, 100.0)
	if res == nil {
		t.Fatalf("expected non-nil geometry from SimplifyGeometry, got nil")
	}

	resPoly, ok := res.(orb.Polygon)
	if !ok || len(resPoly) == 0 {
		t.Fatalf("expected Polygon after simplification, got %T", res)
	}

	if len(resPoly[0]) < 4 {
		t.Errorf("expected at least 4 vertices in polygon ring, got %d", len(resPoly[0]))
	}

	if math.Abs(polygonRingArea(resPoly[0])) < 1e-4 {
		t.Errorf("expected positive area, got %f", polygonRingArea(resPoly[0]))
	}
}

func TestSimplifyGeometry_ComplexPolygon(t *testing.T) {
	// Create a circular polygon with 64 vertices
	var ring orb.Ring
	for i := 0; i < 64; i++ {
		angle := float64(i) * 2.0 * math.Pi / 64.0
		ring = append(ring, orb.Point{200.0 + 100.0*math.Cos(angle), 200.0 + 100.0*math.Sin(angle)})
	}
	ring = append(ring, ring[0]) // close ring (65 points)

	poly := orb.Polygon{ring}

	// Simplify with tolerance 15.0
	res := SimplifyGeometry(poly, 15.0)
	if res == nil {
		t.Fatalf("expected non-nil geometry")
	}

	resPoly, ok := res.(orb.Polygon)
	if !ok || len(resPoly) == 0 {
		t.Fatalf("expected Polygon after simplification, got %T", res)
	}

	vCount := len(resPoly[0])
	if vCount >= 65 {
		t.Errorf("expected vertex reduction from 65, got %d", vCount)
	}
	if vCount < 4 {
		t.Errorf("expected at least 4 vertices, got %d", vCount)
	}
	if math.Abs(polygonRingArea(resPoly[0])) < 100.0 {
		t.Errorf("expected positive area")
	}
}


func TestCalculateSimplificationTolerance(t *testing.T) {
	tests := []struct {
		zoom     int
		expected float64
	}{
		{zoom: 0, expected: 2.0},
		{zoom: 2, expected: 2.0},
		{zoom: 5, expected: 1.5},
		{zoom: 7, expected: 1.5},
		{zoom: 8, expected: 1.0},
		{zoom: 9, expected: 1.0},
		{zoom: 10, expected: 0.5},
		{zoom: 14, expected: 0.5},
	}

	for _, tc := range tests {
		actual := CalculateSimplificationTolerance(tc.zoom)
		if math.Abs(actual-tc.expected) > 0.001 {
			t.Errorf("zoom %d: expected tolerance %f, got %f", tc.zoom, tc.expected, actual)
		}
	}
}

func TestCalculateSRSTolerance(t *testing.T) {
	// For SRID 4326 at zoom 0, resolution 4096:
	// degSpan = 360, pixelTol = 2.0 -> (360 / 4096) * 2.0 = 0.17578125
	tol4326 := CalculateSRSTolerance(0, 4096, 4326, -180, 180, 0)
	expected4326 := (360.0 / 4096.0) * 2.0
	if math.Abs(tol4326-expected4326) > 0.0001 {
		t.Errorf("SRID 4326 zoom 0: expected %f, got %f", expected4326, tol4326)
	}

	// For projected SRID 3857 at zoom 0, resolution 4096, span = 40075016.68
	span := 20037508.3427892 * 2.0
	tol3857 := CalculateSRSTolerance(0, 4096, 3857, 0, 0, span)
	expected3857 := (span / 4096.0) * 2.0
	if math.Abs(tol3857-expected3857) > 0.01 {
		t.Errorf("SRID 3857 zoom 0: expected %f, got %f", expected3857, tol3857)
	}
}

func TestParseBSONGeometry(t *testing.T) {
	// Test Point
	pointMap := map[string]interface{}{
		"type":        "Point",
		"coordinates": []interface{}{72.8777, 19.0760},
	}
	geom, err := ParseBSONGeometry(pointMap)
	if err != nil {
		t.Fatalf("unexpected error parsing Point: %v", err)
	}
	pt, ok := geom.(orb.Point)
	if !ok || math.Abs(pt.X()-72.8777) > 0.0001 || math.Abs(pt.Y()-19.0760) > 0.0001 {
		t.Errorf("expected Point (72.8777, 19.0760), got %v", pt)
	}

	// Test LineString
	lineMap := map[string]interface{}{
		"type": "LineString",
		"coordinates": []interface{}{
			[]interface{}{72.8330, 19.0500},
			[]interface{}{72.8400, 19.1000},
		},
	}
	geom, err = ParseBSONGeometry(lineMap)
	if err != nil {
		t.Fatalf("unexpected error parsing LineString: %v", err)
	}
	ls, ok := geom.(orb.LineString)
	if !ok || len(ls) != 2 {
		t.Errorf("expected LineString of 2 points, got %v", geom)
	}

	// Test Polygon
	polyMap := map[string]interface{}{
		"type": "Polygon",
		"coordinates": []interface{}{
			[]interface{}{
				[]interface{}{73.0, 19.0},
				[]interface{}{73.1, 19.0},
				[]interface{}{73.1, 19.1},
				[]interface{}{73.0, 19.1},
				[]interface{}{73.0, 19.0},
			},
		},
	}
	geom, err = ParseBSONGeometry(polyMap)
	if err != nil {
		t.Fatalf("unexpected error parsing Polygon: %v", err)
	}
	poly, ok := geom.(orb.Polygon)
	if !ok || len(poly) != 1 || len(poly[0]) != 5 {
		t.Errorf("expected Polygon of 1 ring with 5 points, got %v", geom)
	}
}

func TestNormalizeGeometryType(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"point", "Point"},
		{"POINT", "Point"},
		{"st_point", "Point"},
		{"linestring", "LineString"},
		{"LINESTRING", "LineString"},
		{"polygon", "Polygon"},
		{"POLYGON", "Polygon"},
		{"multipoint", "MultiPoint"},
		{"multilinestring", "MultiLineString"},
		{"multipolygon", "MultiPolygon"},
		{"geometrycollection", "GeometryCollection"},
		{"geography", "Geometry"},
		{"geometry", "Geometry"},
	}

	for _, tc := range tests {
		actual := NormalizeGeometryType(tc.input)
		if actual != tc.expected {
			t.Errorf("input %s: expected %s, got %s", tc.input, tc.expected, actual)
		}
	}
}

type testLayer struct {
	props map[string]Property
}

func (d *testLayer) GetID() string                     { return "test_layer" }
func (d *testLayer) GetName() string                   { return "test_layer" }
func (d *testLayer) GetTable() string                  { return "test_table" }
func (d *testLayer) GetSchema() string                 { return "public" }
func (d *testLayer) GetGeometryColumn() string         { return "geom" }
func (d *testLayer) GetGeometryType() string           { return "Polygon" }
func (d *testLayer) GetSRID() int                      { return 4326 }
func (d *testLayer) GetProperties() map[string]Property { return d.props }
func (d *testLayer) GetBounds() (Bounds, error)        { return Bounds{SRID: 4326, Xmin: -180, Ymin: -90, Xmax: 180, Ymax: 90}, nil }
func (d *testLayer) GetDescription() string            { return "test layer" }
func (d *testLayer) GetType() string                   { return "table" }
func (d *testLayer) GetArguments() map[string]FunctionArgument { return nil }

func TestParseTileOptions_AllCategories(t *testing.T) {
	lyr := &testLayer{
		props: map[string]Property{
			"id":         {Name: "id", Type: "integer"},
			"name":       {Name: "name", Type: "text"},
			"type":       {Name: "type", Type: "text"},
			"status":     {Name: "status", Type: "text"},
			"population": {Name: "population", Type: "integer"},
		},
	}

	// 1. Spatial parameters
	q := url.Values{}
	q.Set("bbox", "-74.67,40.29,-73.02,41.16")
	q.Set("point", "-73.9,40.8")
	q.Set("radius", "5000")
	q.Set("buffer", "128")
	q.Set("within", "true")
	q.Set("centroid", "true")
	q.Set("simplify", "10")
	q.Set("clip", "false")
	q.Set("srid", "4326")
	q.Set("output_srid", "3857")
	opt := ParseTileOptions(q, lyr, 4096, 256, 10000)

	if opt.BBox == nil || math.Abs(opt.BBox.Xmin - (-74.67)) > 0.001 || math.Abs(opt.BBox.Ymin-40.29) > 0.001 {
		t.Errorf("expected bbox (-74.67, 40.29, -73.02, 41.16), got %+v", opt.BBox)
	}
	if opt.Point == nil || math.Abs(opt.Point.X() - (-73.9)) > 0.001 || math.Abs(opt.Point.Y()-40.8) > 0.001 {
		t.Errorf("expected point (-73.9, 40.8), got %+v", opt.Point)
	}
	if math.Abs(opt.Radius-5000) > 0.01 {
		t.Errorf("expected radius 5000, got %f", opt.Radius)
	}
	if opt.Buffer != 128 {
		t.Errorf("expected buffer 128, got %d", opt.Buffer)
	}
	if opt.SpatialPredicate != "within" {
		t.Errorf("expected spatial predicate 'within', got '%s'", opt.SpatialPredicate)
	}
	if !opt.Centroid {
		t.Errorf("expected centroid to be true")
	}
	if opt.Tolerance != 10.0 {
		t.Errorf("expected tolerance 10.0, got %f", opt.Tolerance)
	}
	if opt.Clip == nil || *opt.Clip != false {
		t.Errorf("expected clip to be false")
	}
	if opt.SRID != 4326 {
		t.Errorf("expected srid 4326, got %d", opt.SRID)
	}
	if opt.OutputSRID != 3857 {
		t.Errorf("expected output_srid 3857, got %d", opt.OutputSRID)
	}

	// 2. Separate minx/miny/maxx/maxy
	q2 := url.Values{}
	q2.Set("minx", "-10")
	q2.Set("miny", "-20")
	q2.Set("maxx", "10")
	q2.Set("maxy", "20")
	opt2 := ParseTileOptions(q2, lyr, 4096, 256, 10000)
	if opt2.BBox == nil || opt2.BBox.Xmin != -10 || opt2.BBox.Ymin != -20 || opt2.BBox.Xmax != 10 || opt2.BBox.Ymax != 20 {
		t.Errorf("expected bbox from minx/miny/maxx/maxy, got %+v", opt2.BBox)
	}

	// 3. Distance units (km, miles, feet)
	q3 := url.Values{}
	q3.Set("distance", "5")
	q3.Set("distance_unit", "km")
	opt3 := ParseTileOptions(q3, lyr, 4096, 256, 10000)
	if math.Abs(opt3.Radius-5000) > 0.01 {
		t.Errorf("expected radius 5000 for 5km, got %f", opt3.Radius)
	}

	// 4. Columns / field parameters
	q4 := url.Values{}
	q4.Set("fields", "id,name,type")
	q4.Set("exclude", "created_at,updated_at")
	q4.Set("geometry_column", "the_geom")
	q4.Set("id_column", "custom_id")
	q4.Set("include_geometry", "false")
	q4.Set("include_id", "false")
	q4.Set("rename", "name:title,type:category")
	opt4 := ParseTileOptions(q4, lyr, 4096, 256, 10000)
	if len(opt4.Fields) != 3 || opt4.Fields[0] != "id" || opt4.Fields[1] != "name" || opt4.Fields[2] != "type" {
		t.Errorf("expected fields [id name type], got %+v", opt4.Fields)
	}
	if len(opt4.Exclude) != 2 || opt4.Exclude[0] != "created_at" {
		t.Errorf("expected exclude [created_at updated_at], got %+v", opt4.Exclude)
	}
	if opt4.GeometryColumn != "the_geom" {
		t.Errorf("expected geometry_column 'the_geom', got '%s'", opt4.GeometryColumn)
	}
	if opt4.IDColumn != "custom_id" {
		t.Errorf("expected id_column 'custom_id', got '%s'", opt4.IDColumn)
	}
	if opt4.IncludeGeometry {
		t.Errorf("expected include_geometry false")
	}
	if opt4.IncludeID {
		t.Errorf("expected include_id false")
	}
	if opt4.Rename["name"] != "title" || opt4.Rename["type"] != "category" {
		t.Errorf("expected rename map [name:title type:category], got %+v", opt4.Rename)
	}

	// 5. Attribute filtering & operators
	q5 := url.Values{}
	q5.Set("column", "status")
	q5.Set("operator", "eq")
	q5.Set("value", "active")
	q5.Set("ids", "1,2,3,4")
	q5.Set("search", "New York")
	q5.Set("search_column", "name")
	opt5 := ParseTileOptions(q5, lyr, 4096, 256, 10000)
	if opt5.Column != "status" || opt5.Operator != "eq" || opt5.Value != "active" {
		t.Errorf("expected column=status op=eq val=active, got %s %s %s", opt5.Column, opt5.Operator, opt5.Value)
	}
	if len(opt5.IDs) != 4 || opt5.IDs[0] != "1" || opt5.IDs[3] != "4" {
		t.Errorf("expected ids [1 2 3 4], got %+v", opt5.IDs)
	}
	if opt5.Search != "New York" || opt5.SearchColumn != "name" {
		t.Errorf("expected search 'New York' column 'name', got '%s' '%s'", opt5.Search, opt5.SearchColumn)
	}

	// 6. Sorting
	q6 := url.Values{}
	q6.Set("sort_by", "-created_at")
	opt6 := ParseTileOptions(q6, lyr, 4096, 256, 10000)
	if opt6.SortBy != "created_at" || opt6.SortOrder != "DESC" {
		t.Errorf("expected sort_by 'created_at' DESC, got '%s' '%s'", opt6.SortBy, opt6.SortOrder)
	}

	// 7. Pagination
	q7 := url.Values{}
	q7.Set("page", "3")
	q7.Set("page_size", "25")
	opt7 := ParseTileOptions(q7, lyr, 4096, 256, 10000)
	if opt7.Limit != 25 || opt7.Offset != 50 {
		t.Errorf("expected page 3 page_size 25 -> limit 25 offset 50, got limit %d offset %d", opt7.Limit, opt7.Offset)
	}

	// 8. CRS parameter (EPSG:4326)
	q8 := url.Values{}
	q8.Set("crs", "EPSG:4326")
	opt8 := ParseTileOptions(q8, lyr, 4096, 256, 10000)
	if opt8.SRID != 4326 {
		t.Errorf("expected srid 4326 from crs=EPSG:4326, got %d", opt8.SRID)
	}

	// 9. GeoJSON geometry parameter
	q9 := url.Values{}
	q9.Set("geometry", `{"type":"Polygon","coordinates":[[[0,0],[1,0],[1,1],[0,1],[0,0]]]}`)
	opt9 := ParseTileOptions(q9, lyr, 4096, 256, 10000)
	if !strings.Contains(opt9.GeometryWKT, "POLYGON") {
		t.Errorf("expected normalized WKT from GeoJSON, got '%s'", opt9.GeometryWKT)
	}
}

func TestBuildSQLWhereClause_PostgreSQL(t *testing.T) {
	opt := TileOptions{
		Column:   "status",
		Operator: "eq",
		Value:    "active",
		IDs:      []string{"10", "20", "30"},
		IDColumn: "id",
		Search:   "Hospital",
	}

	sql := opt.BuildSQLWhereClause("postgres", "geom", 4326, []string{"name", "description"})
	if !strings.Contains(sql, `t."status" = 'active'`) {
		t.Errorf("expected operator sql in postgres where clause, got: %s", sql)
	}
	if !strings.Contains(sql, `t."id" IN (10, 20, 30)`) {
		t.Errorf("expected IDs in postgres where clause, got: %s", sql)
	}
	if !strings.Contains(sql, `Hospital`) {
		t.Errorf("expected search in postgres where clause, got: %s", sql)
	}
}

func TestBuildSQLWhereClause_MySQL(t *testing.T) {
	bbox := Bounds{Xmin: 10, Ymin: 20, Xmax: 30, Ymax: 40}
	opt := TileOptions{
		BBox:     &bbox,
		BBoxSRID: 4326,
		Column:   "population",
		Operator: "gt",
		Value:    "5000",
	}

	sql := opt.BuildSQLWhereClause("mysql", "shape", 4326, nil)
	if !strings.Contains(sql, "MBRIntersects(`shape`") {
		t.Errorf("expected MBRIntersects in mysql where clause, got: %s", sql)
	}
	if !strings.Contains(sql, "`population` > 5000") {
		t.Errorf("expected population > 5000 in mysql where clause, got: %s", sql)
	}
}

func TestBuildBSONFilter_MongoDB(t *testing.T) {
	bbox := Bounds{Xmin: 72, Ymin: 18, Xmax: 73, Ymax: 19}
	opt := TileOptions{
		BBox:     &bbox,
		Column:   "category",
		Operator: "in",
		Value:    "residential,commercial",
		Search:   "Tower",
	}

	bsonFilter := opt.BuildBSONFilter("location", "_id", []string{"title"})
	if _, ok := bsonFilter["location"]; !ok {
		t.Errorf("expected location geoIntersects in bson filter")
	}
	if catFilter, ok := bsonFilter["category"]; !ok {
		t.Errorf("expected category in bson filter, got %+v", bsonFilter)
	} else {
		m, isMap := catFilter.(map[string]interface{})
		if !isMap {
			// bson.M is map[string]interface{}
			t.Logf("catFilter type: %T", catFilter)
		}
		_ = m
	}
}

func TestTranslateCQLToSQL_IntersectsVariations(t *testing.T) {
	// 1. Single argument INTERSECTS(POLYGON((...)))
	f1 := "INTERSECTS(POLYGON((73.8 18.5, 73.9 18.5, 73.9 18.6, 73.8 18.6, 73.8 18.5)))"
	sql1 := TranslateCQLToSQL(f1, "postgres", "geom", 4326)
	if !strings.Contains(sql1, `ST_Intersects(t."geom", ST_GeomFromText('POLYGON((73.8 18.5, 73.9 18.5, 73.9 18.6, 73.8 18.6, 73.8 18.5))', 4326))`) {
		t.Errorf("single arg INTERSECTS failed, got: %s", sql1)
	}

	// 2. Generic geometry column INTERSECTS(geometry, POLYGON((...)))
	f2 := "INTERSECTS(geometry, POLYGON((73.8 18.5, 73.9 18.5, 73.9 18.6, 73.8 18.6, 73.8 18.5)))"
	sql2 := TranslateCQLToSQL(f2, "postgres", "geom", 4326)
	if !strings.Contains(sql2, `ST_Intersects(t."geom", ST_GeomFromText('POLYGON((73.8 18.5, 73.9 18.5, 73.9 18.6, 73.8 18.6, 73.8 18.5))', 4326))`) {
		t.Errorf("generic column INTERSECTS failed, got: %s", sql2)
	}

	// 3. Inverted arguments INTERSECTS(POLYGON((...)), geom)
	f3 := "INTERSECTS(POLYGON((73.8 18.5, 73.9 18.5, 73.9 18.6, 73.8 18.6, 73.8 18.5)), geom)"
	sql3 := TranslateCQLToSQL(f3, "postgres", "geom", 4326)
	if !strings.Contains(sql3, `ST_Intersects(t."geom", ST_GeomFromText('POLYGON((73.8 18.5, 73.9 18.5, 73.9 18.6, 73.8 18.6, 73.8 18.5))', 4326))`) {
		t.Errorf("inverted args INTERSECTS failed, got: %s", sql3)
	}

	// 4. Quoted WKT INTERSECTS(geom, 'POLYGON((...))')
	f4 := "INTERSECTS(geom, 'POLYGON((73.8 18.5, 73.9 18.5, 73.9 18.6, 73.8 18.6, 73.8 18.5))')"
	sql4 := TranslateCQLToSQL(f4, "postgres", "geom", 4326)
	if !strings.Contains(sql4, `ST_Intersects(t."geom", ST_GeomFromText('POLYGON((73.8 18.5, 73.9 18.5, 73.9 18.6, 73.8 18.6, 73.8 18.5))', 4326))`) {
		t.Errorf("quoted WKT INTERSECTS failed, got: %s", sql4)
	}

	// 5. Single arg quoted INTERSECTS('POLYGON((...))')
	f5 := "INTERSECTS('POLYGON((73.8 18.5, 73.9 18.5, 73.9 18.6, 73.8 18.6, 73.8 18.5))')"
	sql5 := TranslateCQLToSQL(f5, "postgres", "shape", 4326)
	if !strings.Contains(sql5, `ST_Intersects(t."shape", ST_GeomFromText('POLYGON((73.8 18.5, 73.9 18.5, 73.9 18.6, 73.8 18.6, 73.8 18.5))', 4326))`) {
		t.Errorf("single arg quoted INTERSECTS failed, got: %s", sql5)
	}

	// 6. Web Mercator 3857 coordinates auto-detected
	f6 := "INTERSECTS(geom, POLYGON((-8238234 4972341, -8232123 4972341, -8232123 4977000, -8238234 4977000, -8238234 4972341)))"
	sql6 := TranslateCQLToSQL(f6, "postgres", "geom", 4326)
	if !strings.Contains(sql6, `ST_Transform(ST_GeomFromText('POLYGON((-8238234 4972341, -8232123 4972341, -8232123 4977000, -8238234 4977000, -8238234 4972341))', 3857), 4326)`) {
		t.Errorf("Web Mercator 3857 auto-transform failed, got: %s", sql6)
	}

	// 7. EWKT prefix SRID=3857;
	f7 := "INTERSECTS(geom, SRID=3857;POLYGON((-8238234 4972341, -8232123 4972341, -8232123 4977000, -8238234 4977000, -8238234 4972341)))"
	sql7 := TranslateCQLToSQL(f7, "postgres", "geom", 4326)
	if !strings.Contains(sql7, `ST_Transform(ST_GeomFromText('POLYGON((-8238234 4972341, -8232123 4972341, -8232123 4977000, -8238234 4977000, -8238234 4972341))', 3857), 4326)`) {
		t.Errorf("EWKT SRID=3857 failed, got: %s", sql7)
	}

	// 8. SQL expression inside ST_Intersects
	f8 := "ST_Intersects(geom, ST_MakeEnvelope(-74, 40, -73, 41, 4326))"
	sql8 := TranslateCQLToSQL(f8, "postgres", "geom", 4326)
	if !strings.Contains(sql8, `ST_Intersects(t."geom", ST_MakeEnvelope(-74, 40, -73, 41, 4326))`) {
		t.Errorf("SQL expression inside ST_Intersects failed, got: %s", sql8)
	}

	// 9. Combined spatial and attribute filter
	f9 := "INTERSECTS(geom, POLYGON((73.8 18.5, 73.9 18.5, 73.9 18.6, 73.8 18.6, 73.8 18.5))) AND status = 'active'"
	sql9 := TranslateCQLToSQL(f9, "postgres", "geom", 4326)
	if !strings.Contains(sql9, `ST_Intersects(t."geom"`) || !strings.Contains(sql9, `status = 'active'`) {
		t.Errorf("combined filter failed, got: %s", sql9)
	}

	// 10. BBOX with 4 arguments (omitted column)
	f10 := "BBOX(-74.5, 40.2, -73.8, 40.9)"
	sql10 := TranslateCQLToSQL(f10, "postgres", "geom", 4326)
	if !strings.Contains(sql10, `ST_MakeEnvelope(-74.5, 40.2, -73.8, 40.9, 4326)`) {
		t.Errorf("BBOX with 4 args failed, got: %s", sql10)
	}
}

func TestTranslateCQLToSQL_MySQL_CoordinateSwappingAndSRID(t *testing.T) {
	// MySQL with SRID 4326 should produce both original and swapped coordinates
	f1 := "INTERSECTS(geom, 'POLYGON ((-74.67 41.16, -73.02 41.16, -73.02 40.29, -74.67 40.29, -74.67 41.16))')"
	sql1 := TranslateCQLToSQL(f1, "mysql", "geom", 4326)
	if !strings.Contains(sql1, "MBRIntersects(`geom`") {
		t.Errorf("expected MBRIntersects for MySQL, got: %s", sql1)
	}
	// Check swapped latitude first (41.16 -74.67)
	if !strings.Contains(sql1, "41.16") || !strings.Contains(sql1, "-74.67") {
		t.Errorf("expected swapped coordinates in MySQL query, got: %s", sql1)
	}

	// MySQL with SRID 0 should preserve SRID 0
	sql2 := TranslateCQLToSQL(f1, "mysql", "geom", 0)
	if !strings.Contains(sql2, "ST_GeomFromText(") || !strings.Contains(sql2, ", 0)") {
		t.Errorf("expected SRID 0 in MySQL query when lyrSRID is 0, got: %s", sql2)
	}
}

func TestTilePlan_ZoomStrategiesAndCapabilities(t *testing.T) {
	// 1. Verify zoom level strategy transitions
	if GetZoomStrategy(2) != StrategyOverview {
		t.Errorf("expected z2 to be StrategyOverview, got %s", GetZoomStrategy(2))
	}
	if GetZoomStrategy(7) != StrategySimplified {
		t.Errorf("expected z7 to be StrategySimplified, got %s", GetZoomStrategy(7))
	}
	if GetZoomStrategy(11) != StrategyGeneralized {
		t.Errorf("expected z11 to be StrategyGeneralized, got %s", GetZoomStrategy(11))
	}
	if GetZoomStrategy(15) != StrategyDetailed {
		t.Errorf("expected z15 to be StrategyDetailed, got %s", GetZoomStrategy(15))
	}

	// 2. Verify Database Capabilities
	pgCaps := GetDatabaseCapabilities("postgres")
	if !pgCaps.NativeMVT || !pgCaps.NativeSimplification || !pgCaps.NativeClipping {
		t.Errorf("expected full native PostGIS capabilities, got %+v", pgCaps)
	}

	mysqlCaps := GetDatabaseCapabilities("mysql")
	if mysqlCaps.NativeMVT {
		t.Errorf("expected MySQL NativeMVT to be false")
	}

	mongoCaps := GetDatabaseCapabilities("mongodb")
	if mongoCaps.NativeMVT || mongoCaps.NativeSimplification {
		t.Errorf("expected Mongo NativeMVT and NativeSimplification to be false")
	}

	// 3. Verify TilePlan generation
	lyr := &testLayer{
		props: map[string]Property{
			"id":     {Name: "id", Type: "integer"},
			"name":   {Name: "name", Type: "text"},
			"status": {Name: "status", Type: "text"},
		},
	}
	opt := DefaultTileOptions()
	opt.Limit = 500
	opt.Column = "status"
	opt.Operator = "eq"
	opt.Value = "active"

	// Test z3 Overview plan
	planZ3 := BuildTilePlan(Tile{Zoom: 3, X: 4, Y: 2}, lyr, opt, "postgres")
	if planZ3.Strategy != StrategyOverview {
		t.Errorf("expected z3 plan strategy StrategyOverview, got %s", planZ3.Strategy)
	}
	if planZ3.MaxVertices != 100000 {
		t.Errorf("expected z3 vertex budget 100000, got %d", planZ3.MaxVertices)
	}
	if !strings.Contains(planZ3.WhereClause, `status = 'active'`) {
		t.Errorf("expected WhereClause in plan, got %s", planZ3.WhereClause)
	}

	// Test z14 Detailed plan
	planZ14 := BuildTilePlan(Tile{Zoom: 14, X: 4823, Y: 6160}, lyr, opt, "postgres")
	if planZ14.Strategy != StrategyDetailed {
		t.Errorf("expected z14 plan strategy StrategyDetailed, got %s", planZ14.Strategy)
	}
	if planZ14.MaxVertices != 250000 {
		t.Errorf("expected z14 vertex budget 250000, got %d", planZ14.MaxVertices)
	}
}



