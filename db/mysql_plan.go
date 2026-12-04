package db

import (
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/wkb"
	"github.com/paulmach/orb/project"
	log "github.com/sirupsen/logrus"
)

// Axis order a MySQL layer's coordinates are known to be stored in.
const (
	axisUnknown = ""       // cannot tell from the data: probe both orders
	axisLonLat  = "lonlat" // longitude first (canonical for MySQL 8 geographic SRS)
	axisLatLon  = "latlon" // latitude first (only detectable for Cartesian SRID 0)
)

// detectMySQLGeoAware reports whether the server understands geographic
// SRSs and the 'axis-order' option (MySQL 8.0+; not MariaDB or MySQL 5.7).
func detectMySQLGeoAware(db *sql.DB) bool {
	var version string
	if err := db.QueryRow("SELECT VERSION()").Scan(&version); err != nil {
		return false
	}
	v := strings.ToLower(version)
	if strings.Contains(v, "mariadb") {
		return false
	}
	major, err := strconv.Atoi(strings.SplitN(v, ".", 2)[0])
	return err == nil && major >= 8
}

// isGeographicSRID reports whether the tile query treats this SRID as
// geographic lon/lat. Only 4326 gets the geographic handling; any other SRS
// keeps the legacy query path.
func (a *MySQLAdapter) isGeographicSRID(srid int) bool {
	return srid == 4326 && a.geoAware
}

// detectAxisOrder samples a layer and returns the axis order its rows are
// stored in, when the data proves it. A latitude can never exceed 90°, so any
// value beyond ±90 on an axis proves that axis is longitude.
//
// This only affects speed, never results: when the order can't be proven the
// tile query probes both orders, exactly matching the previous behaviour.
func (a *MySQLAdapter) detectAxisOrder(schema, table, col string, srid int) string {
	var geomSel string
	switch {
	case a.isGeographicSRID(srid):
		geomSel = fmt.Sprintf("ST_AsBinary(`%s`, 'axis-order=long-lat')", col)
	case srid == 0 || srid == 4326:
		geomSel = fmt.Sprintf("ST_AsBinary(`%s`)", col)
	default:
		return axisUnknown
	}
	q := fmt.Sprintf("SELECT %s FROM `%s`.`%s` WHERE `%s` IS NOT NULL LIMIT 1000", geomSel, schema, table, col)
	rows, err := a.db.Query(q)
	if err != nil {
		return axisUnknown
	}
	defer rows.Close()

	xBeyond90, yBeyond90 := false, false
	for rows.Next() {
		var raw []byte
		if rows.Scan(&raw) != nil || len(raw) == 0 {
			continue
		}
		g := parseMySQLWKB(raw)
		if g == nil {
			continue
		}
		b := g.Bound()
		if math.Max(math.Abs(b.Min.X()), math.Abs(b.Max.X())) > 90 {
			xBeyond90 = true
		}
		if math.Max(math.Abs(b.Min.Y()), math.Abs(b.Max.Y())) > 90 {
			yBeyond90 = true
		}
	}
	switch {
	case xBeyond90 && !yBeyond90:
		return axisLonLat
	case yBeyond90 && !xBeyond90 && !a.isGeographicSRID(srid):
		return axisLatLon
	}
	return axisUnknown
}

// parseMySQLWKB decodes WKB, tolerating MySQL's internal 4-byte SRID prefix.
func parseMySQLWKB(raw []byte) orb.Geometry {
	g, err := wkb.Unmarshal(raw)
	if err != nil && len(raw) > 4 {
		g, err = wkb.Unmarshal(raw[4:])
	}
	if err != nil {
		return nil
	}
	return g
}

// mysqlBranch is one index-friendly SELECT of an indexed tile query.
type mysqlBranch struct {
	where   string        // spatial predicate (one MBRIntersects, index-eligible)
	args    []interface{} // its bind arguments
	geomSel string        // expression returning WKB with x = longitude (or easting)
	swap    bool          // WKB from this branch is latitude-first and must be swapped
}

// mysqlIndexedPlan is a tile query whose spatial predicates can all use a
// SPATIAL index, plus how to interpret the geometries it returns.
type mysqlIndexedPlan struct {
	sql      string
	args     []interface{}
	mercator bool // geometries are EPSG:3857 metres (else lon/lat degrees)
}

// buildIndexedPlan returns an index-friendly tile query for the layer, or
// nil when the layer's SRID isn't handled here (the legacy query chain is
// then used unchanged).
//
// The previous first plan was
//
//	MBRIntersects(g, <lon/lat box>) OR MBRIntersects(g, <lat/lon box>)
//
// which MySQL can't serve from a SPATIAL index, so it scanned the whole table
// for every tile. Here each axis interpretation is its own SELECT with a
// single MBRIntersects, combined with UNION ALL. The second branch excludes
// rows the first already matched, so the result set is identical to the old
// OR plan - just found through the index. When the data proves its axis
// order (see detectAxisOrder) only the matching branch runs.
func (a *MySQLAdapter) buildIndexedPlan(lyr *MySQLLayer, geomCol string, baseCols []string,
	lonMin, latMin, lonMax, latMax float64, merc Bounds,
	filterClause, orderClause string, limit, offset int) *mysqlIndexedPlan {

	srid := lyr.SRID
	box := func(x0, y0, x1, y1 float64) string {
		return fmt.Sprintf("POLYGON((%f %f, %f %f, %f %f, %f %f, %f %f))", x0, y0, x1, y0, x1, y1, x0, y1, x0, y0)
	}
	lonLat := box(lonMin, latMin, lonMax, latMax)
	latLon := box(latMin, lonMin, latMax, lonMax)
	g := fmt.Sprintf("`%s`", geomCol)
	axis := lyr.AxisOrder

	var branches []mysqlBranch
	mercator := false
	switch {
	case a.isGeographicSRID(srid):
		// MySQL 8 knows EPSG:4326 is latitude-first; 'axis-order=long-lat'
		// reads our lon/lat box correctly and returns lon-first WKB.
		canonical := fmt.Sprintf("MBRIntersects(%s, ST_GeomFromText(?, 4326, 'axis-order=long-lat'))", g)
		branches = append(branches, mysqlBranch{
			where: canonical, args: []interface{}{lonLat},
			geomSel: fmt.Sprintf("ST_AsBinary(%s, 'axis-order=long-lat')", g),
		})
		// Legacy rows inserted lon/lat without axis-order: MySQL stores their
		// longitude as "latitude". Reading the lon/lat box without the option
		// matches them, and their default (latitude-first) WKB is then
		// actually lon-first. Only possible while the box's longitudes are
		// valid latitudes.
		if axis == axisUnknown && lonMin >= -90 && lonMax <= 90 {
			branches = append(branches, mysqlBranch{
				where:   fmt.Sprintf("MBRIntersects(%s, ST_GeomFromText(?, 4326)) AND NOT %s", g, canonical),
				args:    []interface{}{lonLat, lonLat},
				geomSel: fmt.Sprintf("ST_AsBinary(%s)", g),
			})
		}

	case srid == 0 || srid == 4326:
		// Cartesian storage (SRID 0, or 4326 on MySQL 5.7 / MariaDB):
		// coordinates are compared exactly as stored.
		lonFirst := fmt.Sprintf("MBRIntersects(%s, ST_GeomFromText(?, %d))", g, srid)
		if axis != axisLatLon {
			branches = append(branches, mysqlBranch{
				where: lonFirst, args: []interface{}{lonLat},
				geomSel: fmt.Sprintf("ST_AsBinary(%s)", g),
			})
		}
		if axis != axisLonLat {
			where := fmt.Sprintf("MBRIntersects(%s, ST_GeomFromText(?, %d))", g, srid)
			args := []interface{}{latLon}
			if axis == axisUnknown {
				where += " AND NOT " + lonFirst
				args = append(args, lonLat)
			}
			branches = append(branches, mysqlBranch{
				where: where, args: args, geomSel: fmt.Sprintf("ST_AsBinary(%s)", g), swap: true,
			})
		}

	case srid == 3857:
		// Web Mercator: query with the tile's own metre bounds.
		mercator = true
		branches = append(branches, mysqlBranch{
			where:   fmt.Sprintf("MBRIntersects(%s, ST_GeomFromText(?, 3857))", g),
			args:    []interface{}{box(merc.Xmin, merc.Ymin, merc.Xmax, merc.Ymax)},
			geomSel: fmt.Sprintf("ST_AsBinary(%s)", g),
		})

	default:
		return nil
	}

	from := fmt.Sprintf("`%s`.`%s`", lyr.Schema, lyr.Table)
	selectFor := func(b mysqlBranch) string {
		cols := append(append([]string{}, baseCols...),
			fmt.Sprintf("%s AS `_geom`", b.geomSel),
			fmt.Sprintf("%d AS `_swap`", map[bool]int{false: 0, true: 1}[b.swap]))
		return fmt.Sprintf("SELECT %s FROM %s WHERE %s IS NOT NULL AND %s %s",
			strings.Join(cols, ", "), from, g, b.where, filterClause)
	}
	limitClause := ""
	if limit > 0 {
		limitClause = fmt.Sprintf("LIMIT %d", limit)
		if offset > 0 {
			limitClause += fmt.Sprintf(" OFFSET %d", offset)
		}
	} else if offset > 0 {
		limitClause = fmt.Sprintf("LIMIT 18446744073709551615 OFFSET %d", offset)
	}

	plan := &mysqlIndexedPlan{mercator: mercator}
	if len(branches) == 1 {
		plan.sql = fmt.Sprintf("%s %s %s", selectFor(branches[0]), orderClause, limitClause)
		plan.args = branches[0].args
		return plan
	}

	// Several branches: UNION ALL, then order/limit over the combined rows.
	// Without ORDER BY each branch can stop early at limit+offset rows.
	var parts []string
	for _, b := range branches {
		part := selectFor(b)
		if orderClause == "" && limit > 0 {
			part += fmt.Sprintf(" LIMIT %d", limit+offset)
		}
		parts = append(parts, "("+part+")")
		plan.args = append(plan.args, b.args...)
	}
	plan.sql = fmt.Sprintf("SELECT * FROM (%s) AS `_tile` %s %s",
		strings.Join(parts, " UNION ALL "), orderClause, limitClause)
	return plan
}

// projectKnownAxes projects geometry whose axis order is known (x = lon or
// easting) into tile pixel space. Unlike projectGeometry it applies no
// per-point axis-swapping heuristics, which misplace data in some regions
// (e.g. latitudes above 55° with longitudes under 45°).
func projectKnownAxes(g orb.Geometry, mercator, swap bool, tb Bounds, resolution int) orb.Geometry {
	w, h := tb.Xmax-tb.Xmin, tb.Ymax-tb.Ymin
	res := float64(resolution)
	return project.Geometry(g, func(p orb.Point) orb.Point {
		x, y := p[0], p[1]
		if swap {
			x, y = y, x
		}
		if !mercator {
			x, y = LonLatToMercator(x, y)
		}
		return orb.Point{(x - tb.Xmin) / w * res, (tb.Ymax - y) / h * res}
	})
}

func logPlanFallback(layer string, err error) {
	log.Debugf("[MySQL] indexed tile query failed for %s, using compatibility plans: %v", layer, err)
}
