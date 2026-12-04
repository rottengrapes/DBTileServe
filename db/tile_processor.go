package db

import (
	"math"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/mvt"
	"github.com/paulmach/orb/geojson"
)

// CalculateTileTolerance computes Douglas-Peucker simplification tolerance scaled by
// tile extent (pixel resolution) and zoom level. Operating in tile pixel coordinates
// produces consistent visual fidelity across all zoom levels.
func CalculateTileTolerance(zoom int, extent int) float64 {
	ext := float64(extent)
	switch {
	case zoom <= 3:
		return ext * 0.025
	case zoom <= 5:
		return ext * 0.020
	case zoom <= 8:
		return ext * 0.010
	case zoom <= 11:
		return ext * 0.005
	case zoom <= 14:
		return ext * 0.002
	default:
		return 0.5 // Sub-pixel threshold for high zoom levels
	}
}

// polygonRingArea calculates the signed planar area of an orb.Ring in tile space.
func polygonRingArea(ring orb.Ring) float64 {
	if len(ring) < 3 {
		return 0
	}
	area := 0.0
	j := len(ring) - 1
	for i := 0; i < len(ring); i++ {
		area += (ring[j].X() + ring[i].X()) * (ring[j].Y() - ring[i].Y())
		j = i
	}
	return area * 0.5
}

// IsTooSmall checks if a geometry in tile pixel coordinates is smaller than
// the rendering threshold. Sub-pixel geometries produce no visual detail on screen
// and can safely be omitted to minimize tile payload size.
func IsTooSmall(g orb.Geometry, threshold float64) bool {
	if g == nil {
		return true
	}
	if threshold <= 0 {
		return false
	}

	switch geom := g.(type) {
	case orb.Point, orb.MultiPoint:
		// Points have no bounding area but represent discrete locations
		return false

	case orb.LineString:
		b := geom.Bound()
		return (b.Max.X()-b.Min.X()) < threshold && (b.Max.Y()-b.Min.Y()) < threshold

	case orb.MultiLineString:
		b := geom.Bound()
		return (b.Max.X()-b.Min.X()) < threshold && (b.Max.Y()-b.Min.Y()) < threshold

	case orb.Polygon:
		b := geom.Bound()
		if (b.Max.X()-b.Min.X()) < threshold && (b.Max.Y()-b.Min.Y()) < threshold {
			return true
		}
		if len(geom) > 0 {
			area := polygonRingArea(geom[0])
			if math.Abs(area) < threshold*threshold {
				return true
			}
		}
		return false

	case orb.MultiPolygon:
		b := geom.Bound()
		return (b.Max.X()-b.Min.X()) < threshold && (b.Max.Y()-b.Min.Y()) < threshold

	case orb.Collection:
		for _, child := range geom {
			if !IsTooSmall(child, threshold) {
				return false
			}
		}
		return true

	default:
		return false
	}
}

// preReduceLineString performs fast O(N) vertex decimation on a LineString by dropping
// consecutive vertices whose squared distance is below sqTolerance. This removes redundant
// sub-pixel vertices before executing Douglas-Peucker.
func preReduceLineString(pts orb.LineString, sqTolerance float64) orb.LineString {
	if len(pts) <= 2 {
		return pts
	}
	res := make(orb.LineString, 0, len(pts)/2+2)
	res = append(res, pts[0])
	prev := pts[0]
	end := len(pts) - 1

	for i := 1; i < end; i++ {
		dx := pts[i].X() - prev.X()
		dy := pts[i].Y() - prev.Y()
		if dx*dx+dy*dy >= sqTolerance {
			res = append(res, pts[i])
			prev = pts[i]
		}
	}
	res = append(res, pts[end])
	return res
}

// preReduceRing performs fast O(N) vertex decimation on a polygon Ring while preserving
// closed-ring topology (minimum 4 points: 3 unique vertices + closing vertex).
func preReduceRing(ring orb.Ring, sqTolerance float64) orb.Ring {
	if len(ring) <= 5 {
		return ring
	}
	reduced := preReduceLineString(orb.LineString(ring), sqTolerance)
	if len(reduced) < 4 {
		return ring // Avoid collapsing ring during pre-reduction
	}
	if reduced[0] != reduced[len(reduced)-1] {
		reduced = append(reduced, reduced[0])
	}
	if math.Abs(polygonRingArea(orb.Ring(reduced))) < 1e-6 {
		return ring // Avoid zero-area collapse
	}
	return orb.Ring(reduced)
}

// PreReduceGeometry applies fast O(N) vertex decimation across all geometry types
// before running more expensive Douglas-Peucker simplification.
func PreReduceGeometry(g orb.Geometry, gridSize float64) orb.Geometry {
	if g == nil || gridSize <= 0 {
		return g
	}
	sqTol := gridSize * gridSize

	switch geom := g.(type) {
	case orb.Point, orb.MultiPoint:
		return geom

	case orb.LineString:
		res := preReduceLineString(geom, sqTol)
		if len(res) < 2 {
			if len(geom) >= 2 {
				return geom
			}
			return nil
		}
		return res

	case orb.MultiLineString:
		nmls := make(orb.MultiLineString, 0, len(geom))
		for _, ls := range geom {
			res := preReduceLineString(ls, sqTol)
			if len(res) >= 2 {
				nmls = append(nmls, res)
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
			res := preReduceRing(ring, sqTol)
			if len(res) >= 4 && math.Abs(polygonRingArea(res)) >= 1e-6 {
				np = append(np, res)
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
			red := PreReduceGeometry(poly, gridSize)
			if p, ok := red.(orb.Polygon); ok && len(p) > 0 {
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
			red := PreReduceGeometry(child, gridSize)
			if red != nil {
				nc = append(nc, red)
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

// Cohen-Sutherland outcodes for 2D line clipping.
const (
	csInside = 0 // 0000
	csLeft   = 1 // 0001
	csRight  = 2 // 0010
	csBottom = 4 // 0100
	csTop    = 8 // 1000
)

func csOutCode(x, y, minX, minY, maxX, maxY float64) int {
	code := csInside
	if x < minX {
		code |= csLeft
	} else if x > maxX {
		code |= csRight
	}
	if y < minY {
		code |= csBottom
	} else if y > maxY {
		code |= csTop
	}
	return code
}

// clipSegment clips line segment (p0, p1) against rectangular bounds using Cohen-Sutherland algorithm.
func clipSegment(p0, p1 orb.Point, minX, minY, maxX, maxY float64) (orb.Point, orb.Point, bool) {
	x0, y0 := p0.X(), p0.Y()
	x1, y1 := p1.X(), p1.Y()
	code0 := csOutCode(x0, y0, minX, minY, maxX, maxY)
	code1 := csOutCode(x1, y1, minX, minY, maxX, maxY)

	for {
		if (code0 | code1) == 0 {
			// Trivially inside
			return orb.Point{x0, y0}, orb.Point{x1, y1}, true
		}
		if (code0 & code1) != 0 {
			// Trivially outside
			return orb.Point{}, orb.Point{}, false
		}

		var codeOut int
		if code0 != 0 {
			codeOut = code0
		} else {
			codeOut = code1
		}

		var x, y float64
		if (codeOut & csTop) != 0 {
			x = x0 + (x1-x0)*(maxY-y0)/(y1-y0)
			y = maxY
		} else if (codeOut & csBottom) != 0 {
			x = x0 + (x1-x0)*(minY-y0)/(y1-y0)
			y = minY
		} else if (codeOut & csRight) != 0 {
			y = y0 + (y1-y0)*(maxX-x0)/(x1-x0)
			x = maxX
		} else if (codeOut & csLeft) != 0 {
			y = y0 + (y1-y0)*(minX-x0)/(x1-x0)
			x = minX
		}

		if codeOut == code0 {
			x0, y0 = x, y
			code0 = csOutCode(x0, y0, minX, minY, maxX, maxY)
		} else {
			x1, y1 = x, y
			code1 = csOutCode(x1, y1, minX, minY, maxX, maxY)
		}
	}
}

// clipLineString clips a LineString into one or more LineStrings inside bounds.
func clipLineString(ls orb.LineString, minX, minY, maxX, maxY float64) []orb.LineString {
	if len(ls) < 2 {
		return nil
	}

	var results []orb.LineString
	var current orb.LineString

	for i := 0; i < len(ls)-1; i++ {
		cp0, cp1, ok := clipSegment(ls[i], ls[i+1], minX, minY, maxX, maxY)
		if ok {
			if len(current) == 0 {
				current = append(current, cp0, cp1)
			} else {
				// Connect if consecutive
				if current[len(current)-1] == cp0 {
					current = append(current, cp1)
				} else {
					if len(current) >= 2 {
						results = append(results, current)
					}
					current = orb.LineString{cp0, cp1}
				}
			}
		} else {
			if len(current) >= 2 {
				results = append(results, current)
			}
			current = nil
		}
	}

	if len(current) >= 2 {
		results = append(results, current)
	}
	return results
}

// Sutherland-Hodgman polygon clipping against a single half-plane.
func clipRingEdge(pts []orb.Point, inside func(orb.Point) bool, intersect func(orb.Point, orb.Point) orb.Point) []orb.Point {
	if len(pts) == 0 {
		return nil
	}
	var output []orb.Point
	prev := pts[len(pts)-1]
	prevInside := inside(prev)

	for _, curr := range pts {
		currInside := inside(curr)
		if currInside {
			if !prevInside {
				output = append(output, intersect(prev, curr))
			}
			output = append(output, curr)
		} else if prevInside {
			output = append(output, intersect(prev, curr))
		}
		prev = curr
		prevInside = currInside
	}
	return output
}

// clipPolygonRing clips a polygon Ring against rectangular bounds using Sutherland-Hodgman.
func clipPolygonRing(ring orb.Ring, minX, minY, maxX, maxY float64) orb.Ring {
	if len(ring) < 3 {
		return nil
	}

	pts := make([]orb.Point, len(ring))
	copy(pts, ring)
	if len(pts) > 1 && pts[0] == pts[len(pts)-1] {
		pts = pts[:len(pts)-1]
	}

	// Clip against left edge: x >= minX
	pts = clipRingEdge(pts, func(p orb.Point) bool { return p.X() >= minX },
		func(p1, p2 orb.Point) orb.Point {
			dx := p2.X() - p1.X()
			if dx == 0 {
				return orb.Point{minX, p1.Y()}
			}
			t := (minX - p1.X()) / dx
			return orb.Point{minX, p1.Y() + t*(p2.Y()-p1.Y())}
		})
	if len(pts) < 3 {
		return nil
	}

	// Clip against right edge: x <= maxX
	pts = clipRingEdge(pts, func(p orb.Point) bool { return p.X() <= maxX },
		func(p1, p2 orb.Point) orb.Point {
			dx := p2.X() - p1.X()
			if dx == 0 {
				return orb.Point{maxX, p1.Y()}
			}
			t := (maxX - p1.X()) / dx
			return orb.Point{maxX, p1.Y() + t*(p2.Y()-p1.Y())}
		})
	if len(pts) < 3 {
		return nil
	}

	// Clip against bottom edge: y >= minY
	pts = clipRingEdge(pts, func(p orb.Point) bool { return p.Y() >= minY },
		func(p1, p2 orb.Point) orb.Point {
			dy := p2.Y() - p1.Y()
			if dy == 0 {
				return orb.Point{p1.X(), minY}
			}
			t := (minY - p1.Y()) / dy
			return orb.Point{p1.X() + t*(p2.X()-p1.X()), minY}
		})
	if len(pts) < 3 {
		return nil
	}

	// Clip against top edge: y <= maxY
	pts = clipRingEdge(pts, func(p orb.Point) bool { return p.Y() <= maxY },
		func(p1, p2 orb.Point) orb.Point {
			dy := p2.Y() - p1.Y()
			if dy == 0 {
				return orb.Point{p1.X(), maxY}
			}
			t := (maxY - p1.Y()) / dy
			return orb.Point{p1.X() + t*(p2.X()-p1.X()), maxY}
		})
	if len(pts) < 3 {
		return nil
	}

	res := make(orb.Ring, 0, len(pts)+1)
	res = append(res, pts...)
	res = append(res, pts[0])
	return res
}

// ClipGeometry clips geometries to tile bounds plus buffer in tile pixel coordinates.
// Clipping before Douglas-Peucker simplification dramatically reduces vertex counts for large geometries.
func ClipGeometry(g orb.Geometry, minX, minY, maxX, maxY float64) orb.Geometry {
	if g == nil {
		return nil
	}

	b := g.Bound()
	// Trivially outside tile bounds + buffer
	if b.Max.X() < minX || b.Min.X() > maxX || b.Max.Y() < minY || b.Min.Y() > maxY {
		return nil
	}
	// Trivially inside tile bounds + buffer (no clipping required, avoids degenerate clipping artifacts)
	if b.Min.X() >= minX && b.Max.X() <= maxX && b.Min.Y() >= minY && b.Max.Y() <= maxY {
		return g
	}

	switch geom := g.(type) {
	case orb.Point:
		if geom.X() >= minX && geom.X() <= maxX && geom.Y() >= minY && geom.Y() <= maxY {
			return geom
		}
		return nil

	case orb.MultiPoint:
		nmp := make(orb.MultiPoint, 0, len(geom))
		for _, p := range geom {
			if p.X() >= minX && p.X() <= maxX && p.Y() >= minY && p.Y() <= maxY {
				nmp = append(nmp, p)
			}
		}
		if len(nmp) == 0 {
			return nil
		}
		return nmp

	case orb.LineString:
		clipped := clipLineString(geom, minX, minY, maxX, maxY)
		if len(clipped) == 0 {
			return nil
		}
		if len(clipped) == 1 {
			return clipped[0]
		}
		return orb.MultiLineString(clipped)

	case orb.MultiLineString:
		var nmls orb.MultiLineString
		for _, ls := range geom {
			clipped := clipLineString(ls, minX, minY, maxX, maxY)
			nmls = append(nmls, clipped...)
		}
		if len(nmls) == 0 {
			return nil
		}
		return nmls

	case orb.Polygon:
		np := make(orb.Polygon, 0, len(geom))
		for _, ring := range geom {
			cRing := clipPolygonRing(ring, minX, minY, maxX, maxY)
			if len(cRing) >= 4 {
				np = append(np, cRing)
			}
		}
		if len(np) == 0 {
			return nil
		}
		return np

	case orb.MultiPolygon:
		nmp := make(orb.MultiPolygon, 0, len(geom))
		for _, poly := range geom {
			clipped := ClipGeometry(poly, minX, minY, maxX, maxY)
			if p, ok := clipped.(orb.Polygon); ok && len(p) > 0 {
				nmp = append(nmp, p)
			}
		}
		if len(nmp) == 0 {
			return nil
		}
		return nmp

	case orb.Collection:
		nc := make(orb.Collection, 0, len(geom))
		for _, child := range geom {
			clipped := ClipGeometry(child, minX, minY, maxX, maxY)
			if clipped != nil {
				nc = append(nc, clipped)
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

// CountVertices calculates the total vertex count in a geometry to track vertex budgets.
func CountVertices(g orb.Geometry) int {
	if g == nil {
		return 0
	}
	switch geom := g.(type) {
	case orb.Point:
		return 1
	case orb.MultiPoint:
		return len(geom)
	case orb.LineString:
		return len(geom)
	case orb.MultiLineString:
		total := 0
		for _, ls := range geom {
			total += len(ls)
		}
		return total
	case orb.Polygon:
		total := 0
		for _, ring := range geom {
			total += len(ring)
		}
		return total
	case orb.MultiPolygon:
		total := 0
		for _, poly := range geom {
			for _, ring := range poly {
				total += len(ring)
			}
		}
		return total
	case orb.Collection:
		total := 0
		for _, child := range geom {
			total += CountVertices(child)
		}
		return total
	default:
		return 0
	}
}

// TileProcessor provides a unified, high-performance geometry processing and MVT encoding pipeline.
// Adapters (MongoDB, MySQL, SQL Server) feed projected geometries into TileProcessor, which handles
// small-feature culling, boundary clipping, O(N) vertex reduction, Douglas-Peucker simplification,
// spatial density grid filtering, and multi-tier budget management.
type TileProcessor struct {
	Zoom         int
	Extent       int
	Buffer       int
	Tolerance    float64
	MaxFeatures  int
	MaxVertices  int
	FeatureCount int
	VertexCount  int
	MinPixelSize float64
	MinX         float64
	MinY         float64
	MaxX         float64
	MaxY         float64
	GridFilter      *SpatialGridFilter
	Features        []*geojson.Feature
	DoClip          bool
	Centroid        bool
	IncludeGeometry bool
	IncludeID       bool
	Rename          map[string]string
	Exclude         map[string]bool
}

// GeometryCentroid calculates the centroid of an orb.Geometry.
func GeometryCentroid(g orb.Geometry) orb.Point {
	if g == nil {
		return orb.Point{0, 0}
	}
	switch geom := g.(type) {
	case orb.Point:
		return geom
	case orb.MultiPoint:
		if len(geom) == 0 {
			return orb.Point{0, 0}
		}
		var sx, sy float64
		for _, pt := range geom {
			sx += pt.X()
			sy += pt.Y()
		}
		return orb.Point{sx / float64(len(geom)), sy / float64(len(geom))}
	default:
		b := g.Bound()
		return b.Center()
	}
}

// ConfigureFromOptions configures the TileProcessor with custom TileOptions.
func (tp *TileProcessor) ConfigureFromOptions(opt TileOptions) {
	if opt.Clip != nil {
		tp.DoClip = *opt.Clip
	}
	if opt.Centroid {
		tp.Centroid = true
	}
	tp.IncludeGeometry = opt.IncludeGeometry
	tp.IncludeID = opt.IncludeID

	if opt.Simplify != nil && !*opt.Simplify {
		tp.Tolerance = 0
	} else if opt.Tolerance > 0 {
		tp.Tolerance = opt.Tolerance
	}

	if len(opt.Rename) > 0 {
		tp.Rename = opt.Rename
	}
	if len(opt.Exclude) > 0 {
		tp.Exclude = make(map[string]bool, len(opt.Exclude))
		for _, ex := range opt.Exclude {
			tp.Exclude[ex] = true
		}
	}
}

// NewTileProcessor initializes a vector tile processor for the target zoom and tile dimensions.
func NewTileProcessor(zoom int, extent int, buffer int, maxFeatures int, maxVertices int) *TileProcessor {
	if extent <= 0 {
		extent = 4096
	}
	if buffer < 0 {
		buffer = 256
	}
	if maxVertices <= 0 {
		maxVertices = 250000 // Safe default vertex budget per tile
	}

	tol := CalculateTileTolerance(zoom, extent) * SimplificationFactor
	if !SimplificationEnabled {
		tol = 0
	}
	minX := -float64(buffer)
	minY := -float64(buffer)
	maxX := float64(extent + buffer)
	maxY := float64(extent + buffer)

	var minPixelSize float64
	switch {
	case zoom <= 6:
		minPixelSize = 0.5
	case zoom <= 10:
		minPixelSize = 0.25
	default:
		minPixelSize = 0.0
	}

	return &TileProcessor{
		Zoom:            zoom,
		Extent:          extent,
		Buffer:          buffer,
		Tolerance:       tol,
		MaxFeatures:     maxFeatures,
		MaxVertices:     maxVertices,
		MinPixelSize:    minPixelSize,
		MinX:            minX,
		MinY:            minY,
		MaxX:            maxX,
		MaxY:            maxY,
		GridFilter:      NewSpatialGridFilter(zoom, extent),
		Features:        make([]*geojson.Feature, 0),
		DoClip:          true,
		IncludeGeometry: true,
		IncludeID:       true,
		Rename:          make(map[string]string),
		Exclude:         make(map[string]bool),
	}
}

// AddFeatureWithID processes a geometry in tile pixel coordinates with an optional feature ID and adds it to the layer.
// Returns false if the tile feature budget or vertex budget has been exhausted,
// allowing the database cursor or row scan to exit immediately.
func (tp *TileProcessor) AddFeatureWithID(id interface{}, g orb.Geometry, properties map[string]interface{}) bool {
	// Honor IncludeID setting
	if !tp.IncludeID {
		id = nil
	}

	// Budget checks: stop early if either limit is reached
	if tp.MaxFeatures > 0 && tp.FeatureCount >= tp.MaxFeatures {
		return false
	}
	if tp.MaxVertices > 0 && tp.VertexCount >= tp.MaxVertices {
		return false
	}

	// Apply property exclusion and renaming
	if (len(tp.Exclude) > 0 || len(tp.Rename) > 0) && properties != nil {
		filteredProps := make(map[string]interface{}, len(properties))
		for k, v := range properties {
			if tp.Exclude != nil && tp.Exclude[k] {
				continue
			}
			targetKey := k
			if tp.Rename != nil && tp.Rename[k] != "" {
				targetKey = tp.Rename[k]
			}
			filteredProps[targetKey] = v
		}
		properties = filteredProps
	}

	// Honor IncludeGeometry setting
	if !tp.IncludeGeometry {
		feat := &geojson.Feature{
			Geometry:   nil,
			Properties: properties,
		}
		if id != nil {
			feat.ID = id
		}
		tp.Features = append(tp.Features, feat)
		tp.FeatureCount++
		return true
	}

	if g == nil {
		return true
	}

	// Calculate Centroid if requested
	if tp.Centroid {
		g = GeometryCentroid(g)
	}

	// Sub-pixel culling for lines and polygons to avoid processing invisible features
	if tp.MinPixelSize > 0 && IsTooSmall(g, tp.MinPixelSize) {
		return true
	}

	// 1. Clip to tile bounding box + buffer (if DoClip is enabled)
	clipped := g
	if tp.DoClip {
		clipped = ClipGeometry(g, tp.MinX, tp.MinY, tp.MaxX, tp.MaxY)
		if clipped == nil {
			return true
		}
	}

	var processed orb.Geometry

	switch clipped.(type) {
	case orb.Point, orb.MultiPoint:
		// 2a. Points: Spatial-grid density filtering (spatial sampling)
		filtered := tp.GridFilter.FilterGeometry(clipped)
		if filtered == nil {
			return true
		}
		processed = filtered

	default:
		// 2b. Lines & Polygons:
		if tp.Tolerance > 0 {
			// Fast O(N) pre-reduction before Douglas-Peucker
			reduced := PreReduceGeometry(clipped, tp.Tolerance*0.5)
			if reduced == nil {
				reduced = clipped
			}
			// Douglas-Peucker simplification using tile-space pixel tolerance
			simplified := SimplifyGeometry(reduced, tp.Tolerance)
			if simplified == nil {
				simplified = clipped // Fallback to clipped geometry to guarantee features are never dropped
			}
			processed = simplified
		} else {
			processed = clipped
		}
	}

	vCount := CountVertices(processed)
	if vCount == 0 {
		return true
	}

	// Verify that adding this geometry doesn't breach the tile's vertex budget
	if tp.MaxVertices > 0 && tp.VertexCount+vCount > tp.MaxVertices && tp.FeatureCount > 0 {
		return false
	}

	feat := &geojson.Feature{
		Geometry:   processed,
		Properties: properties,
	}
	if id != nil {
		feat.ID = id
	}

	tp.Features = append(tp.Features, feat)
	tp.FeatureCount++
	tp.VertexCount += vCount

	return true
}

// AddFeature processes a geometry in tile pixel coordinates and adds it to the layer.
func (tp *TileProcessor) AddFeature(g orb.Geometry, properties map[string]interface{}) bool {
	return tp.AddFeatureWithID(nil, g, properties)
}

// MVTLayerAliases controls whether tiles repeat their features under every
// alias name (connection-prefixed ID, schema.table, "default", ...) or carry a
// single layer named after the table - the "source_layer" advertised in
// /index.json and TileJSON. Every alias is a full copy of the features, so
// aliases multiply tile size and encoding/compression time. Off by default;
// set MVT_LAYER_ALIASES=true for clients that hardcoded an alias name.
var MVTLayerAliases = false

// MVTLayerNames returns the MVT layer names a tile should carry: just the
// canonical name, or the canonical name followed by the aliases when
// MVTLayerAliases is enabled. Empty and duplicate names are dropped.
func MVTLayerNames(canonical string, aliases ...string) []string {
	if !MVTLayerAliases || len(aliases) == 0 {
		if canonical == "" {
			for _, a := range aliases {
				if a != "" {
					return []string{a}
				}
			}
		}
		return []string{canonical}
	}
	return append([]string{canonical}, aliases...)
}

// EncodeLayers marshals the processed features into an MVT protobuf payload containing one or more layer names.
func (tp *TileProcessor) EncodeLayers(layerNames ...string) ([]byte, error) {
	var mvtLayers mvt.Layers
	seen := make(map[string]bool)
	for _, name := range layerNames {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		mvtLayers = append(mvtLayers, &mvt.Layer{
			Name:     name,
			Version:  2,
			Extent:   uint32(tp.Extent),
			Features: tp.Features,
		})
	}
	return mvt.Marshal(mvtLayers)
}

// Encode marshals the processed features into an MVT protobuf payload.
func (tp *TileProcessor) Encode(layerName string) ([]byte, error) {
	return tp.EncodeLayers(layerName)
}
