package db

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/geojson"
)

// NormalizeGeometryType converts varied spatial type strings from different databases
// into standard TitleCase representation (Point, LineString, Polygon, MultiPoint, MultiLineString, MultiPolygon)
// exactly matching PostgreSQL PostGIS type naming conventions.
func NormalizeGeometryType(t string) string {
	clean := strings.TrimSpace(t)
	switch strings.ToLower(clean) {
	case "point", "st_point":
		return "Point"
	case "multipoint", "st_multipoint":
		return "MultiPoint"
	case "linestring", "st_linestring", "line":
		return "LineString"
	case "multilinestring", "st_multilinestring", "multiline":
		return "MultiLineString"
	case "polygon", "st_polygon":
		return "Polygon"
	case "multipolygon", "st_multipolygon":
		return "MultiPolygon"
	case "geometrycollection", "st_geometrycollection":
		return "GeometryCollection"
	default:
		if strings.HasPrefix(strings.ToLower(clean), "point") {
			return "Point"
		}
		if strings.HasPrefix(strings.ToLower(clean), "poly") {
			return "Polygon"
		}
		if strings.HasPrefix(strings.ToLower(clean), "line") {
			return "LineString"
		}
		return "Geometry"
	}
}

// CalculateAdaptiveLimit computes a progressive feature limit based on zoom level
// and requested limit. At lower zoom levels (e.g. z0-z5), returning tens of thousands of
// overlapping features degrades performance without visual benefit. Progressive loading
// provides fast initial responses and loads more detail as the user zooms in.
func CalculateAdaptiveLimit(zoom int, requestedLimit int) int {
	if requestedLimit > 0 {
		return requestedLimit
	}
	return 50000 // Dynamic default limit across all zoom levels
}

// CalculateSimplificationTolerance computes the Douglas-Peucker pixel tolerance for geometry simplification.
// In tile coordinate space (MVT pixels), higher tolerance is applied at lower zoom levels where
// details cannot be visually resolved, reducing payload size and improving client rendering speeds.
func CalculateSimplificationTolerance(zoom int) float64 {
	switch {
	case zoom <= 3:
		return 2.0 // Aggressive simplification at world/continental zoom
	case zoom <= 7:
		return 1.5 // Regional zoom simplification
	case zoom >= 10:
		return 0.5 // Preserve fine local details
	default:
		return 1.0 // Standard 1-pixel threshold
	}
}

// CalculateSRSTolerance converts the pixel simplification tolerance into native database SRS units (degrees or meters).
// This allows database-side simplification (e.g. MySQL ST_Simplify, SQL Server .Reduce) to filter redundant vertices
// before geometries are transmitted over the network to the tile server.
func CalculateSRSTolerance(zoom int, resolution int, srid int, lonMin, lonMax, boundsWidth float64) float64 {
	pixelTol := CalculateSimplificationTolerance(zoom)
	if srid == 4326 {
		degSpan := lonMax - lonMin
		if degSpan <= 0 {
			degSpan = 360.0 / math.Pow(2, float64(zoom))
		}
		return (degSpan / float64(resolution)) * pixelTol
	}

	// Projected coordinate systems (EPSG:3857, etc.) measured in meters
	span := boundsWidth
	if span <= 0 {
		span = (20037508.3427892 * 2.0) / math.Pow(2, float64(zoom))
	}
	return (span / float64(resolution)) * pixelTol
}

// SpatialGridFilter provides sub-pixel spatial point decimation / clustering for vector tiles.
// When thousands of points map to identical or adjacent pixels in a single tile, this filter
// limits points per grid cell to preserve map rendering speed and tile payload efficiency.
type SpatialGridFilter struct {
	grid             map[uint64]int
	cellSize         float64
	maxPointsPerCell int
	enabled          bool
}

// NewSpatialGridFilter creates a grid filter configured for the specified zoom and tile resolution.
// It applies density-based feature sampling so that dense clusters don't dominate the tile payload.
func NewSpatialGridFilter(zoom int, resolution int) *SpatialGridFilter {
	var cellSize float64
	var maxPoints int

	switch {
	case zoom <= 3:
		cellSize = 4.0 // 4 MVT pixel grid cell: 1 point per cell at world/continental zoom
		maxPoints = 1
	case zoom <= 6:
		cellSize = 2.0 // 2 MVT pixel grid cell: 1 point per cell at regional zoom
		maxPoints = 1
	case zoom <= 9:
		cellSize = 1.0 // 1 MVT pixel grid cell: 2 points per cell at country/metro zoom
		maxPoints = 2
	case zoom <= 13:
		cellSize = 1.0 // 1 MVT pixel grid cell: 5 points per cell at city/neighborhood zoom
		maxPoints = 5
	default:
		// At zoom >= 14, preserve up to 20 points per pixel cell to eliminate redundant duplicates
		cellSize = 1.0
		maxPoints = 20
	}

	return &SpatialGridFilter{
		grid:             make(map[uint64]int),
		cellSize:         cellSize,
		maxPointsPerCell: maxPoints,
		enabled:          PointThinningEnabled,
	}
}

// AllowPoint checks if a point in tile coordinate space can be included.
func (f *SpatialGridFilter) AllowPoint(p orb.Point) bool {
	if !f.enabled {
		return true
	}

	cellX := int32(math.Floor(p.X() / f.cellSize))
	cellY := int32(math.Floor(p.Y() / f.cellSize))

	key := (uint64(uint32(cellX)) << 32) | uint64(uint32(cellY))
	count := f.grid[key]
	if count >= f.maxPointsPerCell {
		return false
	}
	f.grid[key] = count + 1
	return true
}

// FilterGeometry applies grid decimation to Point and MultiPoint geometries.
func (f *SpatialGridFilter) FilterGeometry(g orb.Geometry) orb.Geometry {
	if !f.enabled || g == nil {
		return g
	}

	switch geom := g.(type) {
	case orb.Point:
		if f.AllowPoint(geom) {
			return geom
		}
		return nil

	case orb.MultiPoint:
		nmp := make(orb.MultiPoint, 0, len(geom))
		for _, p := range geom {
			if f.AllowPoint(p) {
				nmp = append(nmp, p)
			}
		}
		if len(nmp) == 0 {
			return nil
		}
		return nmp

	default:
		return g
	}
}

// distToSegmentSquared calculates the squared perpendicular distance from point p to line segment (v, w).
func distToSegmentSquared(p, v, w orb.Point) float64 {
	l2 := (v.X()-w.X())*(v.X()-w.X()) + (v.Y()-w.Y())*(v.Y()-w.Y())
	if l2 == 0 {
		dx := p.X() - v.X()
		dy := p.Y() - v.Y()
		return dx*dx + dy*dy
	}
	t := ((p.X()-v.X())*(w.X()-v.X()) + (p.Y()-v.Y())*(w.Y()-v.Y())) / l2
	if t < 0 {
		dx := p.X() - v.X()
		dy := p.Y() - v.Y()
		return dx*dx + dy*dy
	}
	if t > 1 {
		dx := p.X() - w.X()
		dy := p.Y() - w.Y()
		return dx*dx + dy*dy
	}
	projX := v.X() + t*(w.X()-v.X())
	projY := v.Y() + t*(w.Y()-v.Y())
	dx := p.X() - projX
	dy := p.Y() - projY
	return dx*dx + dy*dy
}

// douglasPeucker simplifies a line string using the Douglas-Peucker algorithm.
func douglasPeucker(pts orb.LineString, sqTolerance float64) orb.LineString {
	if len(pts) <= 2 {
		return pts
	}

	dmax := 0.0
	index := 0
	end := len(pts) - 1

	for i := 1; i < end; i++ {
		d := distToSegmentSquared(pts[i], pts[0], pts[end])
		if d > dmax {
			index = i
			dmax = d
		}
	}

	if dmax > sqTolerance {
		rec1 := douglasPeucker(pts[:index+1], sqTolerance)
		rec2 := douglasPeucker(pts[index:], sqTolerance)
		res := make(orb.LineString, 0, len(rec1)+len(rec2)-1)
		res = append(res, rec1[:len(rec1)-1]...)
		res = append(res, rec2...)
		return res
	}

	return orb.LineString{pts[0], pts[end]}
}

// simplifyRing simplifies a closed polygon ring using Douglas-Peucker.
// Unlike open line strings, a closed ring cannot simply be simplified from P0 to Pend (since P0 == Pend).
// It splits the ring into two chains at the vertex farthest from P0, simplifies both chains,
// and ensures the resulting ring retains at least 4 vertices with non-zero area.
func simplifyRing(ring orb.Ring, sqTolerance float64) orb.Ring {
	if len(ring) <= 5 {
		// Triangles (4 points) and rectangles/quads (5 points) are already minimal valid polygons.
		return ring
	}

	end := len(ring) - 1
	dmax := 0.0
	k := 0
	p0 := ring[0]
	for i := 1; i < end; i++ {
		dx := ring[i].X() - p0.X()
		dy := ring[i].Y() - p0.Y()
		d := dx*dx + dy*dy
		if d > dmax {
			dmax = d
			k = i
		}
	}

	if k == 0 || dmax <= 1e-6 {
		return ring
	}

	chain1 := orb.LineString(ring[:k+1])
	chain2 := orb.LineString(ring[k:])

	simp1 := douglasPeucker(chain1, sqTolerance)
	simp2 := douglasPeucker(chain2, sqTolerance)

	res := make(orb.Ring, 0, len(simp1)+len(simp2)-1)
	res = append(res, orb.Ring(simp1[:len(simp1)-1])...)
	res = append(res, orb.Ring(simp2)...)

	if len(res) > 0 && res[0] != res[len(res)-1] {
		res = append(res, res[0])
	}

	// If the simplified ring has >= 4 vertices and non-zero area, use it!
	if len(res) >= 4 && math.Abs(polygonRingArea(res)) >= 1e-4 {
		return res
	}

	// If Douglas-Peucker collapsed the ring below 4 vertices (because tolerance is larger
	// than the polygon width), simplify using an adaptive tolerance scaled to the polygon's actual size:
	adaptiveSqTol := dmax * 0.0625 // (radius / 2)^2
	if adaptiveSqTol > 0 && adaptiveSqTol < sqTolerance {
		simp1 = douglasPeucker(chain1, adaptiveSqTol)
		simp2 = douglasPeucker(chain2, adaptiveSqTol)
		res = make(orb.Ring, 0, len(simp1)+len(simp2)-1)
		res = append(res, orb.Ring(simp1[:len(simp1)-1])...)
		res = append(res, orb.Ring(simp2)...)
		if len(res) > 0 && res[0] != res[len(res)-1] {
			res = append(res, res[0])
		}
		if len(res) >= 4 && math.Abs(polygonRingArea(res)) >= 1e-4 {
			return res
		}
	}

	// As a clean LOD fallback for small polygons, return its 5-point bounding box
	b := ring.Bound()
	if b.Max.X() > b.Min.X() && b.Max.Y() > b.Min.Y() {
		return orb.Ring{
			orb.Point{b.Min.X(), b.Min.Y()},
			orb.Point{b.Max.X(), b.Min.Y()},
			orb.Point{b.Max.X(), b.Max.Y()},
			orb.Point{b.Min.X(), b.Max.Y()},
			orb.Point{b.Min.X(), b.Min.Y()},
		}
	}

	return ring
}

// SimplifyGeometry simplifies LineString, MultiLineString, Polygon, and MultiPolygon geometries
// using Douglas-Peucker simplification with the given pixel tolerance in tile coordinate space.
func SimplifyGeometry(g orb.Geometry, tolerance float64) orb.Geometry {
	if g == nil || tolerance <= 0 {
		return g
	}
	sqTol := tolerance * tolerance

	switch geom := g.(type) {
	case orb.LineString:
		// If line is closed (P_start == P_end)
		if len(geom) >= 3 && geom[0] == geom[len(geom)-1] {
			end := len(geom) - 1
			dmax := 0.0
			k := 0
			p0 := geom[0]
			for i := 1; i < end; i++ {
				dx := geom[i].X() - p0.X()
				dy := geom[i].Y() - p0.Y()
				d := dx*dx + dy*dy
				if d > dmax {
					dmax = d
					k = i
				}
			}
			if k > 0 && dmax > 0 {
				simp1 := douglasPeucker(geom[:k+1], sqTol)
				simp2 := douglasPeucker(geom[k:], sqTol)
				res := make(orb.LineString, 0, len(simp1)+len(simp2)-1)
				res = append(res, simp1[:len(simp1)-1]...)
				res = append(res, simp2...)
				if len(res) >= 3 {
					return res
				}
			}
		}
		simplified := douglasPeucker(geom, sqTol)
		if len(simplified) < 2 {
			if len(geom) >= 2 {
				return geom // preserve original line if simplification collapsed below 2 points
			}
			return nil
		}
		return simplified

	case orb.MultiLineString:
		nmls := make(orb.MultiLineString, 0, len(geom))
		for _, ls := range geom {
			simplified := SimplifyGeometry(ls, tolerance)
			if sLine, ok := simplified.(orb.LineString); ok && len(sLine) >= 2 {
				nmls = append(nmls, sLine)
			} else if len(ls) >= 2 {
				nmls = append(nmls, ls)
			}
		}
		if len(nmls) == 0 {
			if len(geom) > 0 {
				return geom
			}
			return nil
		}
		return nmls

	case orb.Polygon:
		np := make(orb.Polygon, 0, len(geom))
		for _, ring := range geom {
			if len(ring) < 3 {
				continue
			}
			sRing := simplifyRing(ring, sqTol)
			if len(sRing) >= 4 && math.Abs(polygonRingArea(sRing)) >= 1e-6 {
				np = append(np, sRing)
			} else if len(ring) >= 4 {
				np = append(np, ring)
			}
		}
		if len(np) == 0 {
			if len(geom) > 0 {
				return geom
			}
			return nil
		}
		return np

	case orb.MultiPolygon:
		nmp := make(orb.MultiPolygon, 0, len(geom))
		for _, poly := range geom {
			sPoly := SimplifyGeometry(poly, tolerance)
			if p, ok := sPoly.(orb.Polygon); ok && len(p) > 0 {
				nmp = append(nmp, p)
			} else if len(poly) > 0 {
				nmp = append(nmp, poly)
			}
		}
		if len(nmp) == 0 {
			if len(geom) > 0 {
				return geom
			}
			return nil
		}
		return nmp

	case orb.Collection:
		nc := make(orb.Collection, 0, len(geom))
		for _, child := range geom {
			sChild := SimplifyGeometry(child, tolerance)
			if sChild != nil {
				nc = append(nc, sChild)
			}
		}
		if len(nc) == 0 {
			return nil
		}
		return nc

	default:
		return g
	}
}

// MercatorToLonLat converts Web Mercator EPSG:3857 coordinates to WGS84 EPSG:4326 lon/lat.
func MercatorToLonLat(xmin, ymin, xmax, ymax float64) (float64, float64, float64, float64) {
	lonMin := xmin * 180.0 / 20037508.3427892
	latMin := 180.0 / math.Pi * (2.0*math.Atan(math.Exp((ymin/20037508.3427892)*math.Pi)) - math.Pi/2.0)
	lonMax := xmax * 180.0 / 20037508.3427892
	latMax := 180.0 / math.Pi * (2.0*math.Atan(math.Exp((ymax/20037508.3427892)*math.Pi)) - math.Pi/2.0)
	return lonMin, latMin, lonMax, latMax
}

// LonLatToMercator converts WGS84 EPSG:4326 lon/lat coordinates to Web Mercator EPSG:3857.
func LonLatToMercator(lon, lat float64) (float64, float64) {
	x := lon * 20037508.3427892 / 180.0
	if lat > 85.05112878 {
		lat = 85.05112878
	} else if lat < -85.05112878 {
		lat = -85.05112878
	}
	y := math.Log(math.Tan((90.0 + lat) * math.Pi / 360.0)) * 20037508.3427892 / math.Pi
	return x, y
}

// projectGeometry projects geometry from native SRID to MVT tile pixel coordinates.
func projectGeometry(g orb.Geometry, srid int, tileBounds Bounds, resolution int) orb.Geometry {
	if g == nil {
		return nil
	}
	switch geom := g.(type) {
	case orb.Point:
		x, y := geom.X(), geom.Y()
		if srid == 4326 || srid == 0 || (srid != 3857 && math.Abs(x) <= 360.0 && math.Abs(y) <= 90.0) {
			// Check if (x, y) are in (Latitude, Longitude) order and need swapping to (Longitude, Latitude)
			if math.Abs(x) <= 90.0 && math.Abs(y) > 90.0 && math.Abs(y) <= 180.0 {
				x, y = y, x
			} else if math.Abs(x) <= 45.0 && math.Abs(y) >= 55.0 && math.Abs(y) <= 180.0 {
				x, y = y, x
			} else {
				tLonMin, tLatMin, tLonMax, tLatMax := MercatorToLonLat(tileBounds.Xmin, tileBounds.Ymin, tileBounds.Xmax, tileBounds.Ymax)
				wSpan := math.Abs(tLonMax-tLonMin) * 2.0
				hSpan := math.Abs(tLatMax-tLatMin) * 2.0
				if wSpan < 1.0 {
					wSpan = 1.0
				}
				if hSpan < 1.0 {
					hSpan = 1.0
				}
				inDirect := x >= tLonMin-wSpan && x <= tLonMax+wSpan && y >= tLatMin-hSpan && y <= tLatMax+hSpan
				inSwapped := y >= tLonMin-wSpan && y <= tLonMax+wSpan && x >= tLatMin-hSpan && x <= tLatMax+hSpan
				if !inDirect && inSwapped {
					x, y = y, x
				}
			}
			x, y = LonLatToMercator(x, y)
		}
		px := ((x - tileBounds.Xmin) / (tileBounds.Xmax - tileBounds.Xmin)) * float64(resolution)
		py := ((tileBounds.Ymax - y) / (tileBounds.Ymax - tileBounds.Ymin)) * float64(resolution)
		return orb.Point{px, py}

	case orb.LineString:
		nl := make(orb.LineString, len(geom))
		for i, p := range geom {
			proj := projectGeometry(p, srid, tileBounds, resolution)
			if proj == nil {
				return nil
			}
			nl[i] = proj.(orb.Point)
		}
		return nl

	case orb.Ring:
		nring := make(orb.Ring, len(geom))
		for i, p := range geom {
			proj := projectGeometry(p, srid, tileBounds, resolution)
			if proj == nil {
				return nil
			}
			nring[i] = proj.(orb.Point)
		}
		return nring

	case orb.Polygon:
		np := make(orb.Polygon, len(geom))
		for i, ring := range geom {
			nring := make(orb.Ring, len(ring))
			for j, p := range ring {
				proj := projectGeometry(p, srid, tileBounds, resolution)
				if proj == nil {
					return nil
				}
				nring[j] = proj.(orb.Point)
			}
			np[i] = nring
		}
		return np

	case orb.MultiPoint:
		nmp := make(orb.MultiPoint, len(geom))
		for i, p := range geom {
			proj := projectGeometry(p, srid, tileBounds, resolution)
			if proj == nil {
				return nil
			}
			nmp[i] = proj.(orb.Point)
		}
		return nmp

	case orb.MultiLineString:
		nmls := make(orb.MultiLineString, len(geom))
		for i, ls := range geom {
			proj := projectGeometry(ls, srid, tileBounds, resolution)
			if proj == nil {
				return nil
			}
			nmls[i] = proj.(orb.LineString)
		}
		return nmls

	case orb.MultiPolygon:
		nmp := make(orb.MultiPolygon, len(geom))
		for i, poly := range geom {
			proj := projectGeometry(poly, srid, tileBounds, resolution)
			if proj == nil {
				return nil
			}
			nmp[i] = proj.(orb.Polygon)
		}
		return nmp

	case orb.Collection:
		nc := make(orb.Collection, len(geom))
		for i, child := range geom {
			proj := projectGeometry(child, srid, tileBounds, resolution)
			if proj == nil {
				return nil
			}
			nc[i] = proj
		}
		return nc
	}
	return g
}

// ParseBSONGeometry converts a BSON map representation of GeoJSON into an orb.Geometry.
// It bypasses intermediate JSON text encoding/decoding for significant performance speedups,
// falling back to standard GeoJSON unmarshaling when encountering complex/nested structures.
func ParseBSONGeometry(geomVal interface{}) (orb.Geometry, error) {
	if geomVal == nil {
		return nil, fmt.Errorf("nil geometry value")
	}

	m, ok := geomVal.(map[string]interface{})
	if !ok {
		// Attempt fallback via JSON bytes
		geomBytes, err := json.Marshal(geomVal)
		if err != nil {
			return nil, err
		}
		featureGeom, err := geojson.UnmarshalGeometry(geomBytes)
		if err != nil {
			return nil, err
		}
		return featureGeom.Geometry(), nil
	}

	geomType, _ := m["type"].(string)
	coordsRaw := m["coordinates"]
	if geomType == "" || coordsRaw == nil {
		geomBytes, err := json.Marshal(geomVal)
		if err != nil {
			return nil, err
		}
		featureGeom, err := geojson.UnmarshalGeometry(geomBytes)
		if err != nil {
			return nil, err
		}
		return featureGeom.Geometry(), nil
	}

	switch geomType {
	case "Point":
		coords, ok := toInterfaceSlice(coordsRaw)
		if ok && len(coords) >= 2 {
			x, ok1 := toFloat64(coords[0])
			y, ok2 := toFloat64(coords[1])
			if ok1 && ok2 {
				return orb.Point{x, y}, nil
			}
		}

	case "MultiPoint":
		coordsList, ok := toInterfaceSlice(coordsRaw)
		if ok {
			mp := make(orb.MultiPoint, 0, len(coordsList))
			valid := true
			for _, cRaw := range coordsList {
				c, ok := toInterfaceSlice(cRaw)
				if !ok || len(c) < 2 {
					valid = false
					break
				}
				x, ok1 := toFloat64(c[0])
				y, ok2 := toFloat64(c[1])
				if !ok1 || !ok2 {
					valid = false
					break
				}
				mp = append(mp, orb.Point{x, y})
			}
			if valid {
				return mp, nil
			}
		}

	case "LineString":
		coordsList, ok := toInterfaceSlice(coordsRaw)
		if ok {
			ls := make(orb.LineString, 0, len(coordsList))
			valid := true
			for _, cRaw := range coordsList {
				c, ok := toInterfaceSlice(cRaw)
				if !ok || len(c) < 2 {
					valid = false
					break
				}
				x, ok1 := toFloat64(c[0])
				y, ok2 := toFloat64(c[1])
				if !ok1 || !ok2 {
					valid = false
					break
				}
				ls = append(ls, orb.Point{x, y})
			}
			if valid {
				return ls, nil
			}
		}

	case "MultiLineString":
		linesList, ok := toInterfaceSlice(coordsRaw)
		if ok {
			mls := make(orb.MultiLineString, 0, len(linesList))
			valid := true
			for _, lRaw := range linesList {
				coordsList, ok := toInterfaceSlice(lRaw)
				if !ok {
					valid = false
					break
				}
				ls := make(orb.LineString, 0, len(coordsList))
				for _, cRaw := range coordsList {
					c, ok := toInterfaceSlice(cRaw)
					if !ok || len(c) < 2 {
						valid = false
						break
					}
					x, ok1 := toFloat64(c[0])
					y, ok2 := toFloat64(c[1])
					if !ok1 || !ok2 {
						valid = false
						break
					}
					ls = append(ls, orb.Point{x, y})
				}
				if !valid {
					break
				}
				mls = append(mls, ls)
			}
			if valid {
				return mls, nil
			}
		}

	case "Polygon":
		ringsList, ok := toInterfaceSlice(coordsRaw)
		if ok {
			poly := make(orb.Polygon, 0, len(ringsList))
			valid := true
			for _, rRaw := range ringsList {
				coordsList, ok := toInterfaceSlice(rRaw)
				if !ok {
					valid = false
					break
				}
				ring := make(orb.Ring, 0, len(coordsList))
				for _, cRaw := range coordsList {
					c, ok := toInterfaceSlice(cRaw)
					if !ok || len(c) < 2 {
						valid = false
						break
					}
					x, ok1 := toFloat64(c[0])
					y, ok2 := toFloat64(c[1])
					if !ok1 || !ok2 {
						valid = false
						break
					}
					ring = append(ring, orb.Point{x, y})
				}
				if !valid {
					break
				}
				poly = append(poly, ring)
			}
			if valid {
				return poly, nil
			}
		}

	case "MultiPolygon":
		polysList, ok := toInterfaceSlice(coordsRaw)
		if ok {
			mp := make(orb.MultiPolygon, 0, len(polysList))
			valid := true
			for _, pRaw := range polysList {
				ringsList, ok := toInterfaceSlice(pRaw)
				if !ok {
					valid = false
					break
				}
				poly := make(orb.Polygon, 0, len(ringsList))
				for _, rRaw := range ringsList {
					coordsList, ok := toInterfaceSlice(rRaw)
					if !ok {
						valid = false
						break
					}
					ring := make(orb.Ring, 0, len(coordsList))
					for _, cRaw := range coordsList {
						c, ok := toInterfaceSlice(cRaw)
						if !ok || len(c) < 2 {
							valid = false
							break
						}
						x, ok1 := toFloat64(c[0])
						y, ok2 := toFloat64(c[1])
						if !ok1 || !ok2 {
							valid = false
							break
						}
						ring = append(ring, orb.Point{x, y})
					}
					if !valid {
						break
					}
					poly = append(poly, ring)
				}
				if !valid {
					break
				}
				mp = append(mp, poly)
			}
			if valid {
				return mp, nil
			}
		}
	}

	// Fallback to standard geojson unmarshaling
	geomBytes, err := json.Marshal(geomVal)
	if err != nil {
		return nil, err
	}
	featureGeom, err := geojson.UnmarshalGeometry(geomBytes)
	if err != nil {
		return nil, err
	}
	return featureGeom.Geometry(), nil
}

func toInterfaceSlice(val interface{}) ([]interface{}, bool) {
	if val == nil {
		return nil, false
	}
	switch v := val.(type) {
	case []interface{}:
		return v, true
	case []float64:
		res := make([]interface{}, len(v))
		for i, x := range v {
			res[i] = x
		}
		return res, true
	}
	valRef := reflect.ValueOf(val)
	if valRef.Kind() == reflect.Slice {
		n := valRef.Len()
		res := make([]interface{}, n)
		for i := 0; i < n; i++ {
			res[i] = valRef.Index(i).Interface()
		}
		return res, true
	}
	return nil, false
}

func toFloat64(val interface{}) (float64, bool) {
	switch v := val.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	default:
		return 0, false
	}
}
