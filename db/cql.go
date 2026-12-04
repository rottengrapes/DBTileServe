package db

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/wkt"
	"github.com/paulmach/orb/geojson"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

var spatialCQLFunctions = []string{
	"ST_INTERSECTS", "INTERSECTS",
	"ST_CONTAINS", "CONTAINS",
	"ST_WITHIN", "WITHIN",
	"ST_DISJOINT", "DISJOINT",
	"ST_TOUCHES", "TOUCHES",
	"ST_CROSSES", "CROSSES",
	"ST_OVERLAPS", "OVERLAPS",
	"ST_EQUALS", "EQUALS",
	"ST_DWITHIN", "DWITHIN",
	"BBOX", "ENVELOPE",
}

// isGenericGeomCol checks if an identifier is a standard placeholder for a geometry column.
func isGenericGeomCol(s string) bool {
	lower := strings.ToLower(strings.Trim(s, "\"[]`'"))
	return lower == "geom" || lower == "geometry" || lower == "the_geom" ||
		lower == "shape" || lower == "location" || lower == "coordinates" ||
		lower == "way" || lower == "wkb_geometry" || lower == "geog" ||
		lower == "spatial_geom"
}

// isGeomExpr checks if a string is already a SQL geometry constructor or function expression.
func isGeomExpr(s string) bool {
	s = strings.TrimSpace(s)
	upper := strings.ToUpper(s)
	return strings.HasPrefix(upper, "ST_") ||
		strings.HasPrefix(upper, "GEOMETRY::") ||
		strings.HasPrefix(upper, "GEOGRAPHY::") ||
		strings.Contains(upper, "::GEOMETRY") ||
		strings.Contains(upper, "::GEOGRAPHY")
}

// isRawWKT returns true if the input string is a raw WKT geometry (e.g. POLYGON ((...)))
func isRawWKT(s string) bool {
	upper := strings.ToUpper(strings.Trim(s, "'\""))
	if strings.HasPrefix(upper, "SRID=") {
		if semi := strings.Index(upper, ";"); semi != -1 {
			upper = strings.TrimSpace(upper[semi+1:])
		}
	}
	if strings.HasPrefix(upper, "((") {
		return true
	}
	wktPrefixes := []string{
		"POINT", "LINESTRING", "POLYGON",
		"MULTIPOINT", "MULTILINESTRING", "MULTIPOLYGON",
		"GEOMETRYCOLLECTION",
	}
	for _, p := range wktPrefixes {
		if strings.HasPrefix(upper, p) {
			rest := strings.TrimSpace(upper[len(p):])
			if strings.HasPrefix(rest, "(") ||
				strings.HasPrefix(rest, "Z") ||
				strings.HasPrefix(rest, "M") ||
				strings.HasPrefix(rest, "ZM") ||
				strings.HasPrefix(rest, "EMPTY") {
				return true
			}
		}
	}
	return false
}

// detectWKTCoordinateSRID infers whether coordinates in a WKT geometry are in EPSG:3857 (meters) or EPSG:4326 (degrees).
func detectWKTCoordinateSRID(wktStr string) int {
	upper := strings.ToUpper(wktStr)
	if strings.HasPrefix(upper, "SRID=") {
		if semi := strings.Index(upper, ";"); semi > 5 {
			if sridVal, err := strconv.Atoi(upper[5:semi]); err == nil && sridVal > 0 {
				return sridVal
			}
		}
	}

	var currentNum strings.Builder
	hasMercatorCoord := false

	for i := 0; i < len(wktStr); i++ {
		c := wktStr[i]
		if (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '+' || c == 'e' || c == 'E' {
			currentNum.WriteByte(c)
		} else {
			if currentNum.Len() > 0 {
				numStr := currentNum.String()
				currentNum.Reset()
				if val, err := strconv.ParseFloat(numStr, 64); err == nil {
					if math.Abs(val) > 180.0 {
						hasMercatorCoord = true
						break
					}
				}
			}
		}
	}
	if currentNum.Len() > 0 {
		if val, err := strconv.ParseFloat(currentNum.String(), 64); err == nil {
			if math.Abs(val) > 180.0 {
				hasMercatorCoord = true
			}
		}
	}

	if hasMercatorCoord {
		return 3857
	}
	return 4326
}

// swapOrbCoords recursively swaps X and Y (e.g. Longitude and Latitude) of any orb.Geometry.
func swapOrbCoords(g orb.Geometry) orb.Geometry {
	if g == nil {
		return nil
	}
	switch geom := g.(type) {
	case orb.Point:
		return orb.Point{geom[1], geom[0]}
	case orb.MultiPoint:
		res := make(orb.MultiPoint, len(geom))
		for i, pt := range geom {
			res[i] = orb.Point{pt[1], pt[0]}
		}
		return res
	case orb.LineString:
		res := make(orb.LineString, len(geom))
		for i, pt := range geom {
			res[i] = orb.Point{pt[1], pt[0]}
		}
		return res
	case orb.MultiLineString:
		res := make(orb.MultiLineString, len(geom))
		for i, ls := range geom {
			nls := make(orb.LineString, len(ls))
			for j, pt := range ls {
				nls[j] = orb.Point{pt[1], pt[0]}
			}
			res[i] = nls
		}
		return res
	case orb.Ring:
		res := make(orb.Ring, len(geom))
		for i, pt := range geom {
			res[i] = orb.Point{pt[1], pt[0]}
		}
		return res
	case orb.Polygon:
		res := make(orb.Polygon, len(geom))
		for i, ring := range geom {
			nring := make(orb.Ring, len(ring))
			for j, pt := range ring {
				nring[j] = orb.Point{pt[1], pt[0]}
			}
			res[i] = nring
		}
		return res
	case orb.MultiPolygon:
		res := make(orb.MultiPolygon, len(geom))
		for i, poly := range geom {
			npoly := make(orb.Polygon, len(poly))
			for j, ring := range poly {
				nring := make(orb.Ring, len(ring))
				for k, pt := range ring {
					nring[k] = orb.Point{pt[1], pt[0]}
				}
				npoly[j] = nring
			}
			res[i] = npoly
		}
		return res
	case orb.Collection:
		res := make(orb.Collection, len(geom))
		for i, c := range geom {
			res[i] = swapOrbCoords(c)
		}
		return res
	default:
		return g
	}
}

// swapWKTCoordinates parses a WKT string, swaps X and Y in all coordinates, and re-marshals to WKT.
func swapWKTCoordinates(wktStr string) string {
	g, err := wkt.Unmarshal(wktStr)
	if err != nil || g == nil {
		return ""
	}
	swapped := swapOrbCoords(g)
	return wkt.MarshalString(swapped)
}

// TranslateCQLToSQL parses any CQL spatial functions (like INTERSECTS(geom, POLYGON(...)))
// and raw WKT expressions in the filter string and converts them into valid SQL for the target database.
func TranslateCQLToSQL(filter string, dbType string, geomCol string, srid int) string {
	return TranslateCQLToSQLWithOptions(filter, dbType, geomCol, srid, 0)
}

// TranslateCQLToSQLWithOptions parses CQL spatial functions with explicit input SRID awareness.
func TranslateCQLToSQLWithOptions(filter string, dbType string, geomCol string, srid int, optSRID int) string {
	filter = strings.TrimSpace(filter)
	if filter == "" {
		return ""
	}

	if srid < 0 || (srid == 0 && dbType != "mysql") {
		srid = 4326
	}

	if geomCol == "" {
		geomCol = "geom"
	}

	// If the entire filter is a raw WKT string (e.g. ?filter=POLYGON ((...))),
	// automatically wrap it in an INTERSECTS predicate.
	if isRawWKT(filter) {
		filter = fmt.Sprintf("INTERSECTS(%s, %s)", geomCol, filter)
	}

	result := filter
	i := 0

	for i < len(result) {
		matchedFunc := ""
		for _, sf := range spatialCQLFunctions {
			if i > 0 && isWordChar(result[i-1]) {
				continue
			}
			if len(result)-i >= len(sf) && strings.EqualFold(result[i:i+len(sf)], sf) {
				// Ensure it's followed by '(' or whitespace then '('
				rem := strings.TrimLeftFunc(result[i+len(sf):], unicode.IsSpace)
				if strings.HasPrefix(rem, "(") {
					matchedFunc = sf
					break
				}
			}
		}

		if matchedFunc == "" {
			i++
			continue
		}

		// Find opening parenthesis
		openIdx := strings.Index(result[i:], "(")
		if openIdx == -1 {
			i += len(matchedFunc)
			continue
		}
		openParenPos := i + openIdx

		// Find matching closing parenthesis
		depth := 1
		inQuote := false
		quoteChar := byte(0)
		closeParenPos := -1

		for j := openParenPos + 1; j < len(result); j++ {
			c := result[j]
			if inQuote {
				if c == quoteChar {
					if j+1 < len(result) && result[j+1] == quoteChar {
						j++ // escaped quote
					} else {
						inQuote = false
					}
				}
			} else {
				if c == '\'' || c == '"' {
					inQuote = true
					quoteChar = c
				} else if c == '(' {
					depth++
				} else if c == ')' {
					depth--
					if depth == 0 {
						closeParenPos = j
						break
					}
				}
			}
		}

		if closeParenPos == -1 {
			i += len(matchedFunc)
			continue
		}

		argsStr := result[openParenPos+1 : closeParenPos]
		args := splitTopLevelArgs(argsStr)

		replacement := buildSpatialSQL(matchedFunc, args, dbType, geomCol, srid, optSRID)

		// Replace the spatial function call with the generated SQL
		result = result[:i] + replacement + result[closeParenPos+1:]
		i += len(replacement)
	}

	return result
}

func isWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func buildSpatialSQL(funcName string, args []string, dbType string, defaultGeomCol string, srid int, optSRID int) string {
	if len(args) == 0 {
		return ""
	}

	upperFunc := strings.ToUpper(strings.TrimSpace(funcName))

	if upperFunc == "BBOX" || upperFunc == "ENVELOPE" {
		targetCol := defaultGeomCol
		var minx, miny, maxx, maxy string

		if len(args) >= 5 {
			givenCol := strings.Trim(strings.TrimSpace(args[0]), "\"[]`'")
			if !isGenericGeomCol(givenCol) && givenCol != "" {
				targetCol = givenCol
			}
			minx = strings.TrimSpace(args[1])
			miny = strings.TrimSpace(args[2])
			maxx = strings.TrimSpace(args[3])
			maxy = strings.TrimSpace(args[4])
		} else if len(args) >= 4 {
			minx = strings.TrimSpace(args[0])
			miny = strings.TrimSpace(args[1])
			maxx = strings.TrimSpace(args[2])
			maxy = strings.TrimSpace(args[3])
		} else {
			return ""
		}

		if targetCol == "" {
			targetCol = "geom"
		}

		switch dbType {
		case "postgres":
			if srid == 4326 || srid <= 0 {
				return fmt.Sprintf("ST_Intersects(t.\"%s\", ST_MakeEnvelope(%s, %s, %s, %s, 4326))", targetCol, minx, miny, maxx, maxy)
			}
			return fmt.Sprintf("ST_Intersects(t.\"%s\", ST_Transform(ST_MakeEnvelope(%s, %s, %s, %s, 4326), %d))", targetCol, minx, miny, maxx, maxy, srid)
		case "mysql":
			bboxWKT := fmt.Sprintf("POLYGON((%s %s, %s %s, %s %s, %s %s, %s %s))", minx, miny, maxx, miny, maxx, maxy, minx, maxy, minx, miny)
			return fmt.Sprintf("MBRIntersects(`%s`, ST_GeomFromText('%s', %d))", targetCol, bboxWKT, srid)
		case "sqlserver":
			bboxWKT := fmt.Sprintf("POLYGON((%s %s, %s %s, %s %s, %s %s, %s %s))", minx, miny, maxx, miny, maxx, maxy, minx, maxy, minx, miny)
			return fmt.Sprintf("([%s].STIntersects(geometry::STGeomFromText('%s', %d)) = 1)", targetCol, bboxWKT, srid)
		default:
			return ""
		}
	}

	var colArg string
	var geomArg string

	if len(args) == 1 {
		colArg = defaultGeomCol
		geomArg = args[0]
	} else {
		// len(args) >= 2
		if isRawWKT(args[0]) || isGeomExpr(args[0]) {
			geomArg = args[0]
			colArg = args[1]
		} else {
			colArg = args[0]
			geomArg = args[1]
		}
	}

	targetCol := defaultGeomCol
	givenCol := strings.Trim(strings.TrimSpace(colArg), "\"[]`'")
	if givenCol != "" {
		if !isGenericGeomCol(givenCol) && defaultGeomCol == "" {
			targetCol = givenCol
		} else if !isGenericGeomCol(givenCol) && !strings.EqualFold(givenCol, defaultGeomCol) {
			targetCol = givenCol
		}
	}
	if targetCol == "" {
		targetCol = "geom"
	}

	geomArg = strings.TrimSpace(geomArg)
	if geomArg == "" {
		return ""
	}

	isExpr := isGeomExpr(geomArg)
	cleanWKT := strings.Trim(geomArg, "'\"")

	inputSRID := optSRID
	if !isExpr {
		upperWKT := strings.ToUpper(cleanWKT)
		if strings.HasPrefix(upperWKT, "SRID=") {
			if semi := strings.Index(upperWKT, ";"); semi > 5 {
				if parsed, err := strconv.Atoi(upperWKT[5:semi]); err == nil && parsed > 0 {
					inputSRID = parsed
				}
				cleanWKT = cleanWKT[semi+1:]
			}
		}
		if norm, err := GeometryInputToWKT(cleanWKT); err == nil && norm != "" {
			cleanWKT = norm
		}
		if inputSRID <= 0 {
			inputSRID = detectWKTCoordinateSRID(cleanWKT)
		}
	}

	targetSRID := srid
	if targetSRID < 0 || (targetSRID == 0 && dbType != "mysql") {
		targetSRID = 4326
	}

	escapedWKT := strings.ReplaceAll(cleanWKT, "'", "''")

	switch dbType {
	case "postgres":
		geomRef := fmt.Sprintf("t.\"%s\"", targetCol)
		var geomExpr string
		if isExpr {
			geomExpr = geomArg
		} else if inputSRID == targetSRID {
			geomExpr = fmt.Sprintf("ST_GeomFromText('%s', %d)", escapedWKT, targetSRID)
		} else {
			geomExpr = fmt.Sprintf("ST_Transform(ST_GeomFromText('%s', %d), %d)", escapedWKT, inputSRID, targetSRID)
		}

		switch upperFunc {
		case "INTERSECTS", "ST_INTERSECTS":
			return fmt.Sprintf("ST_Intersects(%s, %s)", geomRef, geomExpr)
		case "CONTAINS", "ST_CONTAINS":
			return fmt.Sprintf("ST_Contains(%s, %s)", geomRef, geomExpr)
		case "WITHIN", "ST_WITHIN":
			return fmt.Sprintf("ST_Within(%s, %s)", geomRef, geomExpr)
		case "DISJOINT", "ST_DISJOINT":
			return fmt.Sprintf("ST_Disjoint(%s, %s)", geomRef, geomExpr)
		case "TOUCHES", "ST_TOUCHES":
			return fmt.Sprintf("ST_Touches(%s, %s)", geomRef, geomExpr)
		case "CROSSES", "ST_CROSSES":
			return fmt.Sprintf("ST_Crosses(%s, %s)", geomRef, geomExpr)
		case "OVERLAPS", "ST_OVERLAPS":
			return fmt.Sprintf("ST_Overlaps(%s, %s)", geomRef, geomExpr)
		case "EQUALS", "ST_EQUALS":
			return fmt.Sprintf("ST_Equals(%s, %s)", geomRef, geomExpr)
		case "DWITHIN", "ST_DWITHIN":
			dist := "0"
			if len(args) >= 3 {
				dist = strings.TrimSpace(args[2])
			}
			return fmt.Sprintf("ST_DWithin(%s, %s, %s)", geomRef, geomExpr, dist)
		default:
			return fmt.Sprintf("ST_Intersects(%s, %s)", geomRef, geomExpr)
		}

	case "mysql":
		geomRef := fmt.Sprintf("`%s`", targetCol)
		var geomExpr string
		var geomExprSwapped string
		if isExpr {
			geomExpr = geomArg
		} else {
			geomExpr = fmt.Sprintf("ST_GeomFromText('%s', %d)", escapedWKT, targetSRID)
			if sw := swapWKTCoordinates(cleanWKT); sw != "" && sw != cleanWKT {
				escapedSw := strings.ReplaceAll(sw, "'", "''")
				geomExprSwapped = fmt.Sprintf("ST_GeomFromText('%s', %d)", escapedSw, targetSRID)
			}
		}

		switch upperFunc {
		case "INTERSECTS", "ST_INTERSECTS":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(MBRIntersects(%s, %s) OR MBRIntersects(%s, %s) OR ST_Intersects(%s, %s) OR ST_Intersects(%s, %s))",
					geomRef, geomExpr, geomRef, geomExprSwapped, geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("(MBRIntersects(%s, %s) OR ST_Intersects(%s, %s))", geomRef, geomExpr, geomRef, geomExpr)
		case "CONTAINS", "ST_CONTAINS":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(ST_Contains(%s, %s) OR ST_Contains(%s, %s))", geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("ST_Contains(%s, %s)", geomRef, geomExpr)
		case "WITHIN", "ST_WITHIN":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(ST_Within(%s, %s) OR ST_Within(%s, %s))", geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("ST_Within(%s, %s)", geomRef, geomExpr)
		case "DISJOINT", "ST_DISJOINT":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(ST_Disjoint(%s, %s) AND ST_Disjoint(%s, %s))", geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("ST_Disjoint(%s, %s)", geomRef, geomExpr)
		case "TOUCHES", "ST_TOUCHES":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(ST_Touches(%s, %s) OR ST_Touches(%s, %s))", geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("ST_Touches(%s, %s)", geomRef, geomExpr)
		case "CROSSES", "ST_CROSSES":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(ST_Crosses(%s, %s) OR ST_Crosses(%s, %s))", geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("ST_Crosses(%s, %s)", geomRef, geomExpr)
		case "OVERLAPS", "ST_OVERLAPS":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(ST_Overlaps(%s, %s) OR ST_Overlaps(%s, %s))", geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("ST_Overlaps(%s, %s)", geomRef, geomExpr)
		case "EQUALS", "ST_EQUALS":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(ST_Equals(%s, %s) OR ST_Equals(%s, %s))", geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("ST_Equals(%s, %s)", geomRef, geomExpr)
		default:
			if geomExprSwapped != "" {
				return fmt.Sprintf("(MBRIntersects(%s, %s) OR MBRIntersects(%s, %s) OR ST_Intersects(%s, %s) OR ST_Intersects(%s, %s))",
					geomRef, geomExpr, geomRef, geomExprSwapped, geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("(MBRIntersects(%s, %s) OR ST_Intersects(%s, %s))", geomRef, geomExpr, geomRef, geomExpr)
		}

	case "sqlserver":
		geomRef := fmt.Sprintf("[%s]", targetCol)
		var geomExpr string
		if isExpr {
			geomExpr = geomArg
		} else {
			geomExpr = fmt.Sprintf("geometry::STGeomFromText('%s', %d)", escapedWKT, targetSRID)
		}

		switch upperFunc {
		case "INTERSECTS", "ST_INTERSECTS":
			return fmt.Sprintf("(%s.STIntersects(%s) = 1)", geomRef, geomExpr)
		case "CONTAINS", "ST_CONTAINS":
			return fmt.Sprintf("(%s.STContains(%s) = 1)", geomRef, geomExpr)
		case "WITHIN", "ST_WITHIN":
			return fmt.Sprintf("(%s.STWithin(%s) = 1)", geomRef, geomExpr)
		case "DISJOINT", "ST_DISJOINT":
			return fmt.Sprintf("(%s.STDisjoint(%s) = 1)", geomRef, geomExpr)
		case "TOUCHES", "ST_TOUCHES":
			return fmt.Sprintf("(%s.STTouches(%s) = 1)", geomRef, geomExpr)
		case "CROSSES", "ST_CROSSES":
			return fmt.Sprintf("(%s.STCrosses(%s) = 1)", geomRef, geomExpr)
		case "OVERLAPS", "ST_OVERLAPS":
			return fmt.Sprintf("(%s.STOverlaps(%s) = 1)", geomRef, geomExpr)
		case "EQUALS", "ST_EQUALS":
			return fmt.Sprintf("(%s.STEquals(%s) = 1)", geomRef, geomExpr)
		default:
			return fmt.Sprintf("(%s.STIntersects(%s) = 1)", geomRef, geomExpr)
		}
	}

	return ""
}

// splitTopLevelArgs splits function argument strings by top-level commas, respecting quotes and parentheses.
func splitTopLevelArgs(s string) []string {
	var args []string
	depth := 0
	inQuote := false
	quoteChar := byte(0)
	start := 0

	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			if c == quoteChar {
				if i+1 < len(s) && s[i+1] == quoteChar {
					i++ // escaped quote
				} else {
					inQuote = false
				}
			}
		} else {
			if c == '\'' || c == '"' {
				inQuote = true
				quoteChar = c
			} else if c == '(' {
				depth++
			} else if c == ')' {
				if depth > 0 {
					depth--
				}
			} else if c == ',' && depth == 0 {
				args = append(args, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	if start < len(s) {
		args = append(args, strings.TrimSpace(s[start:]))
	}
	return args
}

// ParseWKTToPolygonCoordinates parses a WKT Polygon string into GeoJSON coordinate rings ([][][]float64).
func ParseWKTToPolygonCoordinates(wkt string) ([][][]float64, error) {
	upper := strings.ToUpper(strings.TrimSpace(wkt))
	if !strings.HasPrefix(upper, "POLYGON") {
		return nil, fmt.Errorf("expected POLYGON WKT, got: %s", wkt)
	}

	content := strings.TrimPrefix(upper, "POLYGON")
	content = strings.TrimSpace(content)

	var rings [][][]float64
	depth := 0
	ringStart := -1

	for i := 0; i < len(content); i++ {
		if content[i] == '(' {
			depth++
			if depth == 2 {
				ringStart = i + 1
			}
		} else if content[i] == ')' {
			if depth == 2 && ringStart != -1 {
				ringStr := content[ringStart:i]
				coords := parseCoordinateRing(ringStr)
				if len(coords) >= 3 {
					// Ensure ring is closed
					first := coords[0]
					last := coords[len(coords)-1]
					if first[0] != last[0] || first[1] != last[1] {
						coords = append(coords, first)
					}
					rings = append(rings, coords)
				}
				ringStart = -1
			}
			depth--
		}
	}

	if len(rings) == 0 {
		return nil, fmt.Errorf("no valid rings found in WKT")
	}

	return rings, nil
}

func parseCoordinateRing(s string) [][]float64 {
	var ring [][]float64
	pairs := strings.Split(s, ",")
	for _, pair := range pairs {
		pair = strings.TrimSpace(pair)
		parts := strings.Fields(pair)
		if len(parts) >= 2 {
			lon, err1 := strconv.ParseFloat(parts[0], 64)
			lat, err2 := strconv.ParseFloat(parts[1], 64)
			if err1 == nil && err2 == nil {
				ring = append(ring, []float64{lon, lat})
			}
		}
	}
	return ring
}

// ExtractCQLSpatialFilterToBSON extracts any CQL spatial predicates (INTERSECTS, BBOX, etc.)
// from the filter string and converts them into a MongoDB BSON spatial query ($geoIntersects).
// It returns the BSON map and the remaining non-spatial filter string.
func ExtractCQLSpatialFilterToBSON(filter string, defaultGeomCol string) (bson.M, string) {
	result := bson.M{}
	remaining := filter

	if defaultGeomCol == "" {
		defaultGeomCol = "geometry"
	}

	// Check if entire filter is raw WKT
	if isRawWKT(filter) {
		if rings, err := ParseWKTToPolygonCoordinates(filter); err == nil {
			result[defaultGeomCol] = bson.M{
				"$geoIntersects": bson.M{
					"$geometry": bson.M{
						"type":        "Polygon",
						"coordinates": rings,
					},
				},
			}
			return result, ""
		}
	}

	for _, sf := range spatialCQLFunctions {
		for {
			idx := strings.Index(strings.ToUpper(remaining), sf)
			if idx == -1 {
				break
			}

			// Verify boundary
			if idx > 0 && isWordChar(remaining[idx-1]) {
				break
			}

			openParenPos := strings.Index(remaining[idx:], "(")
			if openParenPos == -1 {
				break
			}
			openParenPos += idx

			// Find matching close paren
			depth := 1
			closeParenPos := -1
			for j := openParenPos + 1; j < len(remaining); j++ {
				if remaining[j] == '(' {
					depth++
				} else if remaining[j] == ')' {
					depth--
					if depth == 0 {
						closeParenPos = j
						break
					}
				}
			}

			if closeParenPos == -1 {
				break
			}

			argsStr := remaining[openParenPos+1 : closeParenPos]
			args := splitTopLevelArgs(argsStr)

			if strings.EqualFold(sf, "BBOX") || strings.EqualFold(sf, "ENVELOPE") {
				var minx, miny, maxx, maxy float64
				var e1, e2, e3, e4 error
				if len(args) >= 5 {
					minx, e1 = strconv.ParseFloat(strings.TrimSpace(args[1]), 64)
					miny, e2 = strconv.ParseFloat(strings.TrimSpace(args[2]), 64)
					maxx, e3 = strconv.ParseFloat(strings.TrimSpace(args[3]), 64)
					maxy, e4 = strconv.ParseFloat(strings.TrimSpace(args[4]), 64)
				} else if len(args) >= 4 {
					minx, e1 = strconv.ParseFloat(strings.TrimSpace(args[0]), 64)
					miny, e2 = strconv.ParseFloat(strings.TrimSpace(args[1]), 64)
					maxx, e3 = strconv.ParseFloat(strings.TrimSpace(args[2]), 64)
					maxy, e4 = strconv.ParseFloat(strings.TrimSpace(args[3]), 64)
				}
				if e1 == nil && e2 == nil && e3 == nil && e4 == nil {
					ring := [][]float64{
						{minx, miny},
						{maxx, miny},
						{maxx, maxy},
						{minx, maxy},
						{minx, miny},
					}
					result[defaultGeomCol] = bson.M{
						"$geoIntersects": bson.M{
							"$geometry": bson.M{
								"type":        "Polygon",
								"coordinates": [][][]float64{ring},
							},
						},
					}
				}
			} else {
				var geomArg, colArg string
				if len(args) == 1 {
					geomArg = args[0]
					colArg = defaultGeomCol
				} else if len(args) >= 2 {
					if isRawWKT(args[0]) || strings.HasPrefix(strings.TrimSpace(args[0]), "{") {
						geomArg = args[0]
						colArg = args[1]
					} else {
						colArg = args[0]
						geomArg = args[1]
					}
				}
				targetCol := defaultGeomCol
				givenCol := strings.Trim(strings.TrimSpace(colArg), "\"[]`'")
				if givenCol != "" && !isGenericGeomCol(givenCol) {
					targetCol = givenCol
				}
				if targetCol == "" {
					targetCol = "geometry"
				}

				wktStr := strings.Trim(strings.TrimSpace(geomArg), "'\"")
				if rings, err := ParseWKTToPolygonCoordinates(wktStr); err == nil {
					result[targetCol] = bson.M{
						"$geoIntersects": bson.M{
							"$geometry": bson.M{
								"type":        "Polygon",
								"coordinates": rings,
							},
						},
					}
				} else if parsedGeom, err := wkt.Unmarshal(wktStr); err == nil && parsedGeom != nil {
					g := geojson.NewGeometry(parsedGeom)
					result[targetCol] = bson.M{
						"$geoIntersects": bson.M{
							"$geometry": bson.M{
								"type":        g.Type,
								"coordinates": g.Coordinates,
							},
						},
					}
				}
			}

			// Remove this spatial function call from remaining string
			remaining = strings.TrimSpace(remaining[:idx] + remaining[closeParenPos+1:])
			remaining = strings.TrimPrefix(remaining, "AND ")
			remaining = strings.TrimPrefix(remaining, "and ")
			remaining = strings.TrimSuffix(remaining, " AND")
			remaining = strings.TrimSuffix(remaining, " and")
		}
	}

	return result, remaining
}

// GeometryInputToWKT normalizes a geometry input (which may be GeoJSON or WKT) into standard WKT.
func GeometryInputToWKT(input string) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", nil
	}

	// Check if it's GeoJSON
	if strings.HasPrefix(input, "{") {
		geom, err := geojson.UnmarshalGeometry([]byte(input))
		if err == nil && geom != nil && geom.Geometry() != nil {
			return wkt.MarshalString(geom.Geometry()), nil
		}
		feat, err := geojson.UnmarshalFeature([]byte(input))
		if err == nil && feat != nil && feat.Geometry != nil {
			return wkt.MarshalString(feat.Geometry), nil
		}
	}

	// If raw coordinate ring like ((lon lat, ...))
	if strings.HasPrefix(input, "((") {
		return "POLYGON " + input, nil
	}

	return input, nil
}

// BuildBBoxSQL generates database-specific SQL to filter features intersecting a bounding box.
func BuildBBoxSQL(bbox Bounds, bboxSRID int, geomCol string, lyrSRID int, dbType string) string {
	if bboxSRID <= 0 {
		bboxSRID = 4326
	}
	if lyrSRID < 0 || (lyrSRID == 0 && dbType != "mysql") {
		lyrSRID = 4326
	}
	if geomCol == "" {
		geomCol = "geom"
	}

	switch dbType {
	case "postgres":
		if bboxSRID == lyrSRID {
			return fmt.Sprintf("ST_Intersects(t.\"%s\", ST_MakeEnvelope(%f, %f, %f, %f, %d))",
				geomCol, bbox.Xmin, bbox.Ymin, bbox.Xmax, bbox.Ymax, lyrSRID)
		}
		return fmt.Sprintf("ST_Intersects(t.\"%s\", ST_Transform(ST_MakeEnvelope(%f, %f, %f, %f, %d), %d))",
			geomCol, bbox.Xmin, bbox.Ymin, bbox.Xmax, bbox.Ymax, bboxSRID, lyrSRID)

	case "mysql":
		bboxWKT := fmt.Sprintf("POLYGON((%f %f, %f %f, %f %f, %f %f, %f %f))",
			bbox.Xmin, bbox.Ymin, bbox.Xmax, bbox.Ymin, bbox.Xmax, bbox.Ymax, bbox.Xmin, bbox.Ymax, bbox.Xmin, bbox.Ymin)
		bboxWKTSwapped := fmt.Sprintf("POLYGON((%f %f, %f %f, %f %f, %f %f, %f %f))",
			bbox.Ymin, bbox.Xmin, bbox.Ymin, bbox.Xmax, bbox.Ymax, bbox.Xmax, bbox.Ymax, bbox.Xmin, bbox.Ymin, bbox.Xmin)
		return fmt.Sprintf("(MBRIntersects(`%s`, ST_GeomFromText('%s', %d)) OR MBRIntersects(`%s`, ST_GeomFromText('%s', %d)))",
			geomCol, bboxWKT, lyrSRID, geomCol, bboxWKTSwapped, lyrSRID)

	case "sqlserver":
		bboxWKT := fmt.Sprintf("POLYGON((%f %f, %f %f, %f %f, %f %f, %f %f))",
			bbox.Xmin, bbox.Ymin, bbox.Xmax, bbox.Ymin, bbox.Xmax, bbox.Ymax, bbox.Xmin, bbox.Ymax, bbox.Xmin, bbox.Ymin)
		return fmt.Sprintf("([%s].STIntersects(geometry::STGeomFromText('%s', %d)) = 1)", geomCol, bboxWKT, lyrSRID)

	default:
		return ""
	}
}

// BuildBBoxBSON generates a MongoDB BSON spatial filter for a bounding box.
func BuildBBoxBSON(bbox Bounds, geomCol string) bson.M {
	if geomCol == "" {
		geomCol = "geometry"
	}
	return bson.M{
		geomCol: bson.M{
			"$geoIntersects": bson.M{
				"$geometry": bson.M{
					"type": "Polygon",
					"coordinates": [][][]float64{
						{
							{bbox.Xmin, bbox.Ymin},
							{bbox.Xmax, bbox.Ymin},
							{bbox.Xmax, bbox.Ymax},
							{bbox.Xmin, bbox.Ymax},
							{bbox.Xmin, bbox.Ymin},
						},
					},
				},
			},
		},
	}
}

// BuildPointDistanceSQL generates database-specific SQL to filter features within a distance from a point.
func BuildPointDistanceSQL(pt orb.Point, radiusMeters float64, geomCol string, lyrSRID int, dbType string) string {
	if radiusMeters <= 0 {
		radiusMeters = 1000
	}
	if geomCol == "" {
		geomCol = "geom"
	}

	switch dbType {
	case "postgres":
		return fmt.Sprintf("ST_DWithin(ST_Transform(t.\"%s\", 4326)::geography, ST_SetSRID(ST_Point(%f, %f), 4326)::geography, %f)",
			geomCol, pt.X(), pt.Y(), radiusMeters)

	case "mysql":
		return fmt.Sprintf("ST_Distance_Sphere(`%s`, ST_GeomFromText('POINT(%f %f)', 4326)) <= %f",
			geomCol, pt.X(), pt.Y(), radiusMeters)

	case "sqlserver":
		return fmt.Sprintf("([%s].STDistance(geography::Point(%f, %f, 4326)) <= %f)",
			geomCol, pt.Y(), pt.X(), radiusMeters)

	default:
		return ""
	}
}

// BuildPointDistanceBSON generates a MongoDB BSON spatial filter for a point distance.
func BuildPointDistanceBSON(pt orb.Point, radiusMeters float64, geomCol string) bson.M {
	if geomCol == "" {
		geomCol = "geometry"
	}
	return bson.M{
		geomCol: bson.M{
			"$geoWithin": bson.M{
				"$centerSphere": []interface{}{
					[]float64{pt.X(), pt.Y()},
					radiusMeters / 6378100.0,
				},
			},
		},
	}
}

// BuildSpatialPredicateSQL generates database-specific SQL for spatial predicates (intersects, within, contains, etc.).
func BuildSpatialPredicateSQL(predicate string, filterWKT string, srid int, geomCol string, lyrSRID int, dbType string, distance float64) string {
	cleanWKT := strings.Trim(strings.TrimSpace(filterWKT), "'\"")
	cleanWKT = strings.ReplaceAll(cleanWKT, "'", "''")
	if cleanWKT == "" {
		return ""
	}
	if srid < 0 || (srid == 0 && dbType != "mysql") {
		srid = 4326
	}
	if lyrSRID < 0 || (lyrSRID == 0 && dbType != "mysql") {
		lyrSRID = 4326
	}
	if geomCol == "" {
		geomCol = "geom"
	}
	pred := strings.ToLower(strings.TrimSpace(predicate))
	if pred == "" {
		pred = "intersects"
	}

	switch dbType {
	case "postgres":
		geomRef := fmt.Sprintf("t.\"%s\"", geomCol)
		var geomExpr string
		if srid == lyrSRID {
			geomExpr = fmt.Sprintf("ST_GeomFromText('%s', %d)", cleanWKT, lyrSRID)
		} else {
			geomExpr = fmt.Sprintf("ST_Transform(ST_GeomFromText('%s', %d), %d)", cleanWKT, srid, lyrSRID)
		}

		switch pred {
		case "within":
			return fmt.Sprintf("ST_Within(%s, %s)", geomRef, geomExpr)
		case "contains":
			return fmt.Sprintf("ST_Contains(%s, %s)", geomExpr, geomRef)
		case "overlaps":
			return fmt.Sprintf("ST_Overlaps(%s, %s)", geomRef, geomExpr)
		case "touches":
			return fmt.Sprintf("ST_Touches(%s, %s)", geomRef, geomExpr)
		case "crosses":
			return fmt.Sprintf("ST_Crosses(%s, %s)", geomRef, geomExpr)
		case "disjoint":
			return fmt.Sprintf("ST_Disjoint(%s, %s)", geomRef, geomExpr)
		case "dwithin":
			if distance <= 0 {
				distance = 1000
			}
			return fmt.Sprintf("ST_DWithin(%s, %s, %f)", geomRef, geomExpr, distance)
		default:
			return fmt.Sprintf("ST_Intersects(%s, %s)", geomRef, geomExpr)
		}

	case "mysql":
		geomRef := fmt.Sprintf("`%s`", geomCol)
		geomExpr := fmt.Sprintf("ST_GeomFromText('%s', %d)", cleanWKT, lyrSRID)
		var geomExprSwapped string
		if sw := swapWKTCoordinates(cleanWKT); sw != "" && sw != cleanWKT {
			escapedSw := strings.ReplaceAll(sw, "'", "''")
			geomExprSwapped = fmt.Sprintf("ST_GeomFromText('%s', %d)", escapedSw, lyrSRID)
		}

		switch pred {
		case "within":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(ST_Within(%s, %s) OR ST_Within(%s, %s))", geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("ST_Within(%s, %s)", geomRef, geomExpr)
		case "contains":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(ST_Contains(%s, %s) OR ST_Contains(%s, %s))", geomExpr, geomRef, geomExprSwapped, geomRef)
			}
			return fmt.Sprintf("ST_Contains(%s, %s)", geomExpr, geomRef)
		case "overlaps":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(ST_Overlaps(%s, %s) OR ST_Overlaps(%s, %s))", geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("ST_Overlaps(%s, %s)", geomRef, geomExpr)
		case "touches":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(ST_Touches(%s, %s) OR ST_Touches(%s, %s))", geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("ST_Touches(%s, %s)", geomRef, geomExpr)
		case "crosses":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(ST_Crosses(%s, %s) OR ST_Crosses(%s, %s))", geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("ST_Crosses(%s, %s)", geomRef, geomExpr)
		case "disjoint":
			if geomExprSwapped != "" {
				return fmt.Sprintf("(ST_Disjoint(%s, %s) AND ST_Disjoint(%s, %s))", geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("ST_Disjoint(%s, %s)", geomRef, geomExpr)
		default:
			if geomExprSwapped != "" {
				return fmt.Sprintf("(MBRIntersects(%s, %s) OR MBRIntersects(%s, %s) OR ST_Intersects(%s, %s) OR ST_Intersects(%s, %s))",
					geomRef, geomExpr, geomRef, geomExprSwapped, geomRef, geomExpr, geomRef, geomExprSwapped)
			}
			return fmt.Sprintf("(MBRIntersects(%s, %s) OR ST_Intersects(%s, %s))", geomRef, geomExpr, geomRef, geomExpr)
		}

	case "sqlserver":
		geomRef := fmt.Sprintf("[%s]", geomCol)
		geomExpr := fmt.Sprintf("geometry::STGeomFromText('%s', %d)", cleanWKT, lyrSRID)

		switch pred {
		case "within":
			return fmt.Sprintf("(%s.STWithin(%s) = 1)", geomRef, geomExpr)
		case "contains":
			return fmt.Sprintf("(%s.STContains(%s) = 1)", geomExpr, geomRef)
		case "overlaps":
			return fmt.Sprintf("(%s.STOverlaps(%s) = 1)", geomRef, geomExpr)
		case "touches":
			return fmt.Sprintf("(%s.STTouches(%s) = 1)", geomRef, geomExpr)
		case "crosses":
			return fmt.Sprintf("(%s.STCrosses(%s) = 1)", geomRef, geomExpr)
		case "disjoint":
			return fmt.Sprintf("(%s.STDisjoint(%s) = 1)", geomRef, geomExpr)
		default:
			return fmt.Sprintf("(%s.STIntersects(%s) = 1)", geomRef, geomExpr)
		}
	}
	return ""
}

// BuildSpatialPredicateBSON generates a MongoDB BSON spatial filter for a geometry.
func BuildSpatialPredicateBSON(predicate string, filterWKT string, geomCol string) bson.M {
	if geomCol == "" {
		geomCol = "geometry"
	}
	pred := strings.ToLower(strings.TrimSpace(predicate))
	mongoOp := "$geoIntersects"
	if pred == "within" {
		mongoOp = "$geoWithin"
	}

	if rings, err := ParseWKTToPolygonCoordinates(filterWKT); err == nil {
		return bson.M{
			geomCol: bson.M{
				mongoOp: bson.M{
					"$geometry": bson.M{
						"type":        "Polygon",
						"coordinates": rings,
					},
				},
			},
		}
	}
	return nil
}

// BuildOperatorSQL builds an attribute comparison SQL clause with proper escaping and type handling.
func BuildOperatorSQL(col string, op string, val string, dbType string, isNumeric bool) string {
	cleanCol := strings.Trim(strings.TrimSpace(col), "`\"[]")
	if cleanCol == "" {
		return ""
	}

	var colRef string
	switch dbType {
	case "postgres":
		colRef = fmt.Sprintf("t.\"%s\"", cleanCol)
	case "mysql":
		colRef = fmt.Sprintf("`%s`", cleanCol)
	case "sqlserver":
		colRef = fmt.Sprintf("[%s]", cleanCol)
	default:
		colRef = cleanCol
	}

	op = strings.ToLower(strings.TrimSpace(op))
	cleanVal := strings.ReplaceAll(val, "'", "''")

	switch op {
	case "eq", "=":
		if isNumeric {
			return fmt.Sprintf("%s = %s", colRef, cleanVal)
		}
		return fmt.Sprintf("%s = '%s'", colRef, cleanVal)

	case "neq", "!=", "<>":
		if isNumeric {
			return fmt.Sprintf("%s <> %s", colRef, cleanVal)
		}
		return fmt.Sprintf("%s <> '%s'", colRef, cleanVal)

	case "gt", ">":
		if isNumeric {
			return fmt.Sprintf("%s > %s", colRef, cleanVal)
		}
		return fmt.Sprintf("%s > '%s'", colRef, cleanVal)

	case "gte", ">=":
		if isNumeric {
			return fmt.Sprintf("%s >= %s", colRef, cleanVal)
		}
		return fmt.Sprintf("%s >= '%s'", colRef, cleanVal)

	case "lt", "<":
		if isNumeric {
			return fmt.Sprintf("%s < %s", colRef, cleanVal)
		}
		return fmt.Sprintf("%s < '%s'", colRef, cleanVal)

	case "lte", "<=":
		if isNumeric {
			return fmt.Sprintf("%s <= %s", colRef, cleanVal)
		}
		return fmt.Sprintf("%s <= '%s'", colRef, cleanVal)

	case "in":
		items := strings.Split(cleanVal, ",")
		var inItems []string
		for _, item := range items {
			item = strings.TrimSpace(item)
			if item != "" {
				if isNumeric {
					inItems = append(inItems, item)
				} else {
					inItems = append(inItems, fmt.Sprintf("'%s'", item))
				}
			}
		}
		if len(inItems) > 0 {
			return fmt.Sprintf("%s IN (%s)", colRef, strings.Join(inItems, ", "))
		}
		return ""

	case "not_in":
		items := strings.Split(cleanVal, ",")
		var inItems []string
		for _, item := range items {
			item = strings.TrimSpace(item)
			if item != "" {
				if isNumeric {
					inItems = append(inItems, item)
				} else {
					inItems = append(inItems, fmt.Sprintf("'%s'", item))
				}
			}
		}
		if len(inItems) > 0 {
			return fmt.Sprintf("%s NOT IN (%s)", colRef, strings.Join(inItems, ", "))
		}
		return ""

	case "like":
		pattern := cleanVal
		if !strings.Contains(pattern, "%") {
			pattern = "%" + pattern + "%"
		}
		return fmt.Sprintf("%s LIKE '%s'", colRef, pattern)

	case "ilike":
		pattern := cleanVal
		if !strings.Contains(pattern, "%") {
			pattern = "%" + pattern + "%"
		}
		if dbType == "postgres" {
			return fmt.Sprintf("%s::text ILIKE '%s'", colRef, pattern)
		}
		return fmt.Sprintf("%s LIKE '%s'", colRef, pattern)

	case "is_null":
		return fmt.Sprintf("%s IS NULL", colRef)

	case "is_not_null":
		return fmt.Sprintf("%s IS NOT NULL", colRef)

	case "between":
		parts := strings.Split(cleanVal, ",")
		if len(parts) == 1 {
			parts = strings.Fields(cleanVal)
		}
		if len(parts) >= 2 {
			v1 := strings.TrimSpace(parts[0])
			v2 := strings.TrimSpace(parts[1])
			if isNumeric {
				return fmt.Sprintf("%s BETWEEN %s AND %s", colRef, v1, v2)
			}
			return fmt.Sprintf("%s BETWEEN '%s' AND '%s'", colRef, v1, v2)
		}
		return ""

	default:
		return ""
	}
}

// BuildOperatorBSON builds a MongoDB BSON operator query.
func BuildOperatorBSON(col string, op string, val string, isNumeric bool) bson.M {
	cleanCol := strings.Trim(strings.TrimSpace(col), "`\"[]")
	if cleanCol == "" {
		return nil
	}

	op = strings.ToLower(strings.TrimSpace(op))

	var parsedVal interface{} = val
	if isNumeric {
		if f, err := strconv.ParseFloat(val, 64); err == nil {
			parsedVal = f
		}
	}

	switch op {
	case "eq", "=":
		return bson.M{cleanCol: parsedVal}
	case "neq", "!=", "<>":
		return bson.M{cleanCol: bson.M{"$ne": parsedVal}}
	case "gt", ">":
		return bson.M{cleanCol: bson.M{"$gt": parsedVal}}
	case "gte", ">=":
		return bson.M{cleanCol: bson.M{"$gte": parsedVal}}
	case "lt", "<":
		return bson.M{cleanCol: bson.M{"$lt": parsedVal}}
	case "lte", "<=":
		return bson.M{cleanCol: bson.M{"$lte": parsedVal}}
	case "in":
		items := strings.Split(val, ",")
		var inVals []interface{}
		for _, item := range items {
			item = strings.TrimSpace(item)
			if item != "" {
				if isNumeric {
					if f, err := strconv.ParseFloat(item, 64); err == nil {
						inVals = append(inVals, f)
						continue
					}
				}
				inVals = append(inVals, item)
			}
		}
		return bson.M{cleanCol: bson.M{"$in": inVals}}
	case "not_in":
		items := strings.Split(val, ",")
		var inVals []interface{}
		for _, item := range items {
			item = strings.TrimSpace(item)
			if item != "" {
				if isNumeric {
					if f, err := strconv.ParseFloat(item, 64); err == nil {
						inVals = append(inVals, f)
						continue
					}
				}
				inVals = append(inVals, item)
			}
		}
		return bson.M{cleanCol: bson.M{"$nin": inVals}}
	case "like":
		return bson.M{cleanCol: bson.M{"$regex": strings.ReplaceAll(val, "%", ".*")}}
	case "ilike":
		return bson.M{cleanCol: bson.M{"$regex": strings.ReplaceAll(val, "%", ".*"), "$options": "i"}}
	case "is_null":
		return bson.M{cleanCol: nil}
	case "is_not_null":
		return bson.M{cleanCol: bson.M{"$ne": nil}}
	case "between":
		parts := strings.Split(val, ",")
		if len(parts) >= 2 {
			v1Str := strings.TrimSpace(parts[0])
			v2Str := strings.TrimSpace(parts[1])
			if isNumeric {
				f1, _ := strconv.ParseFloat(v1Str, 64)
				f2, _ := strconv.ParseFloat(v2Str, 64)
				return bson.M{cleanCol: bson.M{"$gte": f1, "$lte": f2}}
			}
			return bson.M{cleanCol: bson.M{"$gte": v1Str, "$lte": v2Str}}
		}
		return nil
	default:
		return nil
	}
}

// BuildIDsSQL builds an ID filter SQL clause for a list of IDs.
func BuildIDsSQL(ids []string, idCol string, dbType string, isNumeric bool) string {
	if len(ids) == 0 || idCol == "" {
		return ""
	}
	cleanCol := strings.Trim(strings.TrimSpace(idCol), "`\"[]")
	var colRef string
	switch dbType {
	case "postgres":
		colRef = fmt.Sprintf("t.\"%s\"", cleanCol)
	case "mysql":
		colRef = fmt.Sprintf("`%s`", cleanCol)
	case "sqlserver":
		colRef = fmt.Sprintf("[%s]", cleanCol)
	default:
		colRef = cleanCol
	}

	allNumeric := isNumeric
	var quoted []string
	var numeric []string
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, err := strconv.ParseInt(id, 10, 64); err != nil {
			allNumeric = false
		}
		clean := strings.ReplaceAll(id, "'", "''")
		quoted = append(quoted, fmt.Sprintf("'%s'", clean))
		numeric = append(numeric, clean)
	}

	if len(quoted) == 0 {
		return ""
	}

	if allNumeric {
		return fmt.Sprintf("%s IN (%s)", colRef, strings.Join(numeric, ", "))
	}
	return fmt.Sprintf("%s IN (%s)", colRef, strings.Join(quoted, ", "))
}

// BuildIDsBSON builds a MongoDB BSON filter for a list of IDs.
func BuildIDsBSON(ids []string, idCol string, isNumeric bool) bson.M {
	if len(ids) == 0 {
		return nil
	}
	if idCol == "" {
		idCol = "_id"
	}
	var inVals []interface{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if idCol == "_id" {
			if oid, err := primitive.ObjectIDFromHex(id); err == nil {
				inVals = append(inVals, oid)
				continue
			}
		}
		if isNumeric {
			if n, err := strconv.ParseInt(id, 10, 64); err == nil {
				inVals = append(inVals, n)
				continue
			}
		}
		inVals = append(inVals, id)
	}
	return bson.M{idCol: bson.M{"$in": inVals}}
}

// BuildSearchSQL builds a search filter SQL clause.
func BuildSearchSQL(search string, searchCol string, candidateCols []string, dbType string) string {
	search = strings.TrimSpace(search)
	if search == "" {
		return ""
	}
	cleanSearch := strings.ReplaceAll(search, "'", "''")

	if searchCol != "" {
		cleanCol := strings.Trim(strings.TrimSpace(searchCol), "`\"[]")
		switch dbType {
		case "postgres":
			return fmt.Sprintf("t.\"%s\"::text ILIKE '%%%s%%'", cleanCol, cleanSearch)
		case "mysql":
			return fmt.Sprintf("`%s` LIKE '%%%s%%'", cleanCol, cleanSearch)
		case "sqlserver":
			return fmt.Sprintf("[%s] LIKE '%%%s%%'", cleanCol, cleanSearch)
		}
	}

	if len(candidateCols) == 0 {
		return ""
	}

	var orClauses []string
	for _, col := range candidateCols {
		cleanCol := strings.Trim(strings.TrimSpace(col), "`\"[]")
		switch dbType {
		case "postgres":
			orClauses = append(orClauses, fmt.Sprintf("t.\"%s\"::text ILIKE '%%%s%%'", cleanCol, cleanSearch))
		case "mysql":
			orClauses = append(orClauses, fmt.Sprintf("`%s` LIKE '%%%s%%'", cleanCol, cleanSearch))
		case "sqlserver":
			orClauses = append(orClauses, fmt.Sprintf("[%s] LIKE '%%%s%%'", cleanCol, cleanSearch))
		}
	}
	if len(orClauses) == 1 {
		return orClauses[0]
	}
	if len(orClauses) > 1 {
		return fmt.Sprintf("(%s)", strings.Join(orClauses, " OR "))
	}
	return ""
}

// BuildSearchBSON builds a MongoDB BSON search query.
func BuildSearchBSON(search string, searchCol string, candidateCols []string) bson.M {
	search = strings.TrimSpace(search)
	if search == "" {
		return nil
	}
	if searchCol != "" {
		return bson.M{searchCol: bson.M{"$regex": search, "$options": "i"}}
	}
	if len(candidateCols) == 0 {
		return nil
	}
	var orList []bson.M
	for _, col := range candidateCols {
		orList = append(orList, bson.M{col: bson.M{"$regex": search, "$options": "i"}})
	}
	return bson.M{"$or": orList}
}

// BuildGeometryTypeSQL builds a geometry type filter SQL clause.
func BuildGeometryTypeSQL(geomType string, geomCol string, dbType string) string {
	geomType = strings.TrimSpace(geomType)
	if geomType == "" || geomCol == "" {
		return ""
	}
	cleanCol := strings.Trim(geomCol, "`\"[]")
	switch dbType {
	case "postgres":
		return fmt.Sprintf("ST_GeometryType(t.\"%s\") ILIKE '%%%s%%'", cleanCol, geomType)
	case "mysql":
		return fmt.Sprintf("ST_GeometryType(`%s`) = '%s'", cleanCol, strings.ToUpper(geomType))
	case "sqlserver":
		return fmt.Sprintf("UPPER([%s].STGeometryType()) = UPPER('%s')", cleanCol, geomType)
	default:
		return ""
	}
}
