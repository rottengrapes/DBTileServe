package db

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/paulmach/orb"
	"go.mongodb.org/mongo-driver/bson"
)

// ReservedQueryParameters contains parameter keys reserved for server / tile engine mechanics.
// Any parameter not in this set that matches a layer property is treated as an attribute filter.
var ReservedQueryParameters = map[string]bool{
	// Spatial parameters
	"bbox": true, "bbox_srid": true, "minx": true, "miny": true, "maxx": true, "maxy": true,
	"geometry": true, "polygon": true, "point": true, "radius": true, "distance": true,
	"radius_unit": true, "distance_unit": true, "spatial_predicate": true, "predicate": true,
	"intersects": true, "within": true, "contains": true, "overlaps": true,
	"touches": true, "crosses": true, "disjoint": true, "dwithin": true,
	"centroid": true, "simplify": true, "tolerance": true, "clip": true,
	"srid": true, "input_srid": true, "output_srid": true, "crs": true,

	// Column / field parameters
	"fields": true, "columns": true, "properties": true, "exclude": true,
	"geometry_column": true, "geom_column": true, "id_column": true,
	"include_geometry": true, "include_geom": true, "include_id": true, "rename": true,

	// Attribute filtering
	"filter": true, "filters": true, "cql": true, "cql2": true, "cql_filter": true, "cql-filter": true, "cql_filters": true,
	"where": true, "ids": true, "id": true, "search": true, "search_column": true, "q": true, "query": true,
	"column": true, "operator": true, "op": true, "value": true, "val": true,
	"filter-lang": true, "filter_lang": true, "filter-crs": true, "filter_crs": true,
	"datetime": true, "datetime_column": true, "time_column": true, "date_column": true,

	// Spatial column parameters
	"geometry_type": true,

	// Sorting
	"sort_by": true, "sortby": true, "sort_order": true, "order_by": true, "orderby": true, "order": true, "sort": true,

	// Pagination / limits
	"limit": true, "offset": true, "page": true, "page_size": true, "max_features": true, "startindex": true,

	// MVT parameters
	"resolution": true, "extent": true, "tile_size": true,
	"buffer": true, "tile_buffer": true,
	"z": true, "x": true, "y": true, "format": true,

	// Database-specific and navigation parameters
	"database": true, "schema": true, "table": true, "collection": true, "layer": true, "source": true, "name": true,
	"table_url": true, "url": true, "tableId": true, "recordId": true, "collectionId": true,

	// System / auth
	"token": true, "key": true, "apikey": true, "api_key": true, "_": true,
}

// ParseTileOptions parses all HTTP query parameters from url.Values into a TileOptions struct.
// It supports all 14 categories defined in the dbtile-serve API specification.
func ParseTileOptions(q url.Values, lyr Layer, defaultRes int, defaultBuf int, defaultMaxFeatures int) TileOptions {
	opt := DefaultTileOptions()

	if defaultRes > 0 {
		opt.Resolution = defaultRes
	}
	if defaultBuf >= 0 {
		opt.Buffer = defaultBuf
	}
	if defaultMaxFeatures > 0 {
		opt.Limit = defaultMaxFeatures
		opt.MaxFeatures = defaultMaxFeatures
	}

	// ----------------------------------------------------
	// 10 & 11. MVT & Tile Resolution / Buffer
	// ----------------------------------------------------
	if res := getQueryIntCaseInsensitive(q, "resolution"); res > 0 {
		opt.Resolution = res
	} else if ext := getQueryIntCaseInsensitive(q, "extent"); ext > 0 {
		opt.Resolution = ext
	} else if ts := getQueryIntCaseInsensitive(q, "tile_size"); ts > 0 {
		opt.Resolution = ts
	}
	opt.TileSize = opt.Resolution

	if buf := getQueryIntCaseInsensitive(q, "buffer"); buf >= 0 {
		opt.Buffer = buf
	} else if tb := getQueryIntCaseInsensitive(q, "tile_buffer"); tb >= 0 {
		opt.Buffer = tb
	}

	// ----------------------------------------------------
	// 9. Pagination / Limits
	// ----------------------------------------------------
	if lim := getQueryIntCaseInsensitive(q, "limit"); lim > 0 {
		opt.Limit = lim
		opt.MaxFeatures = lim
	} else if mf := getQueryIntCaseInsensitive(q, "max_features"); mf > 0 {
		opt.Limit = mf
		opt.MaxFeatures = mf
	}

	if off := getQueryIntCaseInsensitive(q, "offset"); off >= 0 {
		opt.Offset = off
	}

	page := getQueryIntCaseInsensitive(q, "page")
	pageSize := getQueryIntCaseInsensitive(q, "page_size")
	if page > 0 && pageSize > 0 {
		opt.Page = page
		opt.PageSize = pageSize
		opt.Limit = pageSize
		opt.MaxFeatures = pageSize
		opt.Offset = (page - 1) * pageSize
	}

	// ----------------------------------------------------
	// 12. CRS / Projection parameters
	// ----------------------------------------------------
	if srid := parseCRS(getQueryStringCaseInsensitive(q, "srid")); srid > 0 {
		opt.SRID = srid
	} else if inSRID := parseCRS(getQueryStringCaseInsensitive(q, "input_srid")); inSRID > 0 {
		opt.SRID = inSRID
	}

	if outSRID := parseCRS(getQueryStringCaseInsensitive(q, "output_srid")); outSRID > 0 {
		opt.OutputSRID = outSRID
	}

	if crsStr := getQueryStringCaseInsensitive(q, "crs"); crsStr != "" {
		if crsVal := parseCRS(crsStr); crsVal > 0 {
			if opt.SRID == 0 {
				opt.SRID = crsVal
			}
		}
	}

	// ----------------------------------------------------
	// 1 & 5. Bounding Box parameters
	// ----------------------------------------------------
	if bboxSRID := parseCRS(getQueryStringCaseInsensitive(q, "bbox_srid")); bboxSRID > 0 {
		opt.BBoxSRID = bboxSRID
	} else if bboxSRID := parseCRS(getQueryStringCaseInsensitive(q, "bbox-crs")); bboxSRID > 0 {
		opt.BBoxSRID = bboxSRID
	} else if bboxSRID := parseCRS(getQueryStringCaseInsensitive(q, "bbox_crs")); bboxSRID > 0 {
		opt.BBoxSRID = bboxSRID
	}

	if bboxStr := getQueryStringCaseInsensitive(q, "bbox"); bboxStr != "" {
		if bbox, err := parseBBox(bboxStr); err == nil {
			bbox.SRID = opt.BBoxSRID
			opt.BBox = bbox
		}
	} else {
		minxStr := getQueryStringCaseInsensitive(q, "minx")
		minyStr := getQueryStringCaseInsensitive(q, "miny")
		maxxStr := getQueryStringCaseInsensitive(q, "maxx")
		maxyStr := getQueryStringCaseInsensitive(q, "maxy")
		if minxStr != "" && minyStr != "" && maxxStr != "" && maxyStr != "" {
			minx, err1 := strconv.ParseFloat(minxStr, 64)
			miny, err2 := strconv.ParseFloat(minyStr, 64)
			maxx, err3 := strconv.ParseFloat(maxxStr, 64)
			maxy, err4 := strconv.ParseFloat(maxyStr, 64)
			if err1 == nil && err2 == nil && err3 == nil && err4 == nil {
				opt.BBox = &Bounds{
					SRID: opt.BBoxSRID,
					Xmin: minx,
					Ymin: miny,
					Xmax: maxx,
					Ymax: maxy,
				}
			}
		}
	}

	// ----------------------------------------------------
	// 1 & 6. Geometry / Polygon filtering
	// ----------------------------------------------------
	if geomStr := getQueryStringCaseInsensitive(q, "geometry"); geomStr != "" {
		if wkt, err := GeometryInputToWKT(geomStr); err == nil && wkt != "" {
			opt.GeometryWKT = wkt
		}
	}
	if polyStr := getQueryStringCaseInsensitive(q, "polygon"); polyStr != "" {
		if wkt, err := GeometryInputToWKT(polyStr); err == nil && wkt != "" {
			opt.PolygonWKT = wkt
		}
	}

	// ----------------------------------------------------
	// 1 & 7. Point & Distance / Radius parameters
	// ----------------------------------------------------
	if ptStr := getQueryStringCaseInsensitive(q, "point"); ptStr != "" {
		if pt, err := parseCoordinatePair(ptStr); err == nil {
			opt.Point = pt
		}
	}

	radStr := getQueryStringCaseInsensitive(q, "radius")
	if radStr == "" {
		radStr = getQueryStringCaseInsensitive(q, "distance")
	}
	unitStr := getQueryStringCaseInsensitive(q, "radius_unit")
	if unitStr == "" {
		unitStr = getQueryStringCaseInsensitive(q, "distance_unit")
	}
	if radStr != "" {
		radMeters, detectedUnit := parseRadiusAndUnit(radStr, unitStr)
		opt.Radius = radMeters
		opt.RadiusUnit = detectedUnit
	}

	// ----------------------------------------------------
	// 1. Spatial Predicates
	// ----------------------------------------------------
	checkPredicateWKT := func(paramName string, predName string) {
		val := getQueryStringCaseInsensitive(q, paramName)
		if val == "" {
			return
		}
		if b, ok := parseBool(val); ok {
			if b {
				opt.SpatialPredicate = predName
			}
		} else {
			if wkt, err := GeometryInputToWKT(val); err == nil && wkt != "" {
				if opt.GeometryWKT == "" {
					opt.GeometryWKT = wkt
				}
				opt.SpatialPredicate = predName
			}
		}
	}
	checkPredicateWKT("intersects", "intersects")
	checkPredicateWKT("within", "within")
	checkPredicateWKT("contains", "contains")
	checkPredicateWKT("overlaps", "overlaps")
	checkPredicateWKT("touches", "touches")
	checkPredicateWKT("crosses", "crosses")
	checkPredicateWKT("disjoint", "disjoint")

	if dwithinStr := getQueryStringCaseInsensitive(q, "dwithin"); dwithinStr != "" {
		opt.SpatialPredicate = "dwithin"
		if dval, err := strconv.ParseFloat(dwithinStr, 64); err == nil && dval > 0 {
			opt.Radius = dval
		}
	}

	if predStr := getQueryStringCaseInsensitive(q, "spatial_predicate"); predStr != "" {
		opt.SpatialPredicate = strings.ToLower(strings.TrimSpace(predStr))
	} else if predStr := getQueryStringCaseInsensitive(q, "predicate"); predStr != "" {
		opt.SpatialPredicate = strings.ToLower(strings.TrimSpace(predStr))
	}

	if opt.SpatialPredicate == "" {
		opt.SpatialPredicate = "intersects"
	}

	// ----------------------------------------------------
	// 1. Geometry processing modifiers (centroid, clip, simplify)
	// ----------------------------------------------------
	if b, ok := parseBool(getQueryStringCaseInsensitive(q, "centroid")); ok {
		opt.Centroid = b
	}

	if clipStr := getQueryStringCaseInsensitive(q, "clip"); clipStr != "" {
		if b, ok := parseBool(clipStr); ok {
			opt.Clip = &b
		}
	}

	if simpStr := getQueryStringCaseInsensitive(q, "simplify"); simpStr != "" {
		if tolVal, err := strconv.ParseFloat(simpStr, 64); err == nil {
			opt.Tolerance = tolVal
			b := true
			opt.Simplify = &b
		} else if b, ok := parseBool(simpStr); ok {
			opt.Simplify = &b
		}
	}

	if tolStr := getQueryStringCaseInsensitive(q, "tolerance"); tolStr != "" {
		if tolVal, err := strconv.ParseFloat(tolStr, 64); err == nil && tolVal >= 0 {
			opt.Tolerance = tolVal
		}
	}

	// ----------------------------------------------------
	// 2 & 4. Column / Field parameters
	// ----------------------------------------------------
	fieldsParam := getQueryStringCaseInsensitive(q, "fields")
	if fieldsParam == "" {
		fieldsParam = getQueryStringCaseInsensitive(q, "columns")
	}
	if fieldsParam == "" {
		fieldsParam = getQueryStringCaseInsensitive(q, "properties")
	}
	if fieldsParam != "" {
		parts := strings.Split(fieldsParam, ",")
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" {
				opt.Fields = append(opt.Fields, p)
				opt.Properties = append(opt.Properties, p)
			}
		}
	} else if lyr != nil && lyr.GetProperties() != nil {
		for k := range lyr.GetProperties() {
			opt.Properties = append(opt.Properties, k)
		}
	}

	if exclParam := getQueryStringCaseInsensitive(q, "exclude"); exclParam != "" {
		parts := strings.Split(exclParam, ",")
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" {
				opt.Exclude = append(opt.Exclude, p)
			}
		}
	}

	if gc := getQueryStringCaseInsensitive(q, "geometry_column"); gc != "" {
		opt.GeometryColumn = gc
	} else if gc := getQueryStringCaseInsensitive(q, "geom_column"); gc != "" {
		opt.GeometryColumn = gc
	}

	if gt := getQueryStringCaseInsensitive(q, "geometry_type"); gt != "" {
		opt.GeometryType = gt
	}

	if ic := getQueryStringCaseInsensitive(q, "id_column"); ic != "" {
		opt.IDColumn = ic
	}

	if incGeomStr := getQueryStringCaseInsensitive(q, "include_geometry"); incGeomStr != "" {
		if b, ok := parseBool(incGeomStr); ok {
			opt.IncludeGeometry = b
		}
	} else if incGeomStr := getQueryStringCaseInsensitive(q, "include_geom"); incGeomStr != "" {
		if b, ok := parseBool(incGeomStr); ok {
			opt.IncludeGeometry = b
		}
	}

	if incIDStr := getQueryStringCaseInsensitive(q, "include_id"); incIDStr != "" {
		if b, ok := parseBool(incIDStr); ok {
			opt.IncludeID = b
		}
	}

	// Rename: supports ?rename=name:title,status:state or ?rename=name=title
	var renameParams []string
	for k, v := range q {
		if strings.EqualFold(k, "rename") {
			renameParams = append(renameParams, v...)
		}
	}
	if len(renameParams) > 0 {
		opt.Rename = parseRename(renameParams)
	}

	// ----------------------------------------------------
	// 3. Attribute filtering
	// ----------------------------------------------------
	filter := getQueryStringCaseInsensitive(q, "filter")
	if filter == "" {
		filter = getQueryStringCaseInsensitive(q, "filters")
	}
	if filter == "" {
		filter = getQueryStringCaseInsensitive(q, "cql_filter")
	}
	if filter == "" {
		filter = getQueryStringCaseInsensitive(q, "cql_filters")
	}
	if filter == "" {
		filter = getQueryStringCaseInsensitive(q, "cql")
	}
	if filter == "" {
		filter = getQueryStringCaseInsensitive(q, "cql2")
	}
	if filter == "" {
		filter = getQueryStringCaseInsensitive(q, "cql-filter")
	}
	if filter == "" {
		filter = getQueryStringCaseInsensitive(q, "cql2-text")
	}
	if filter == "" {
		filter = getQueryStringCaseInsensitive(q, "cql2_text")
	}
	filter = strings.TrimSpace(filter)
	if strings.HasPrefix(strings.ToUpper(filter), "WHERE ") {
		filter = strings.TrimSpace(filter[6:])
	}
	opt.Filter = filter

	whereStr := getQueryStringCaseInsensitive(q, "where")
	whereStr = strings.TrimSpace(whereStr)
	if strings.HasPrefix(strings.ToUpper(whereStr), "WHERE ") {
		whereStr = strings.TrimSpace(whereStr[6:])
	}
	opt.Where = whereStr

	// IDs filter: supports ?ids=1,2,3 or ?id=123
	if idsStr := getQueryStringCaseInsensitive(q, "ids"); idsStr != "" {
		parts := strings.Split(idsStr, ",")
		for _, id := range parts {
			id = strings.TrimSpace(id)
			if id != "" {
				opt.IDs = append(opt.IDs, id)
			}
		}
	}
	if singleID := getQueryStringCaseInsensitive(q, "id"); singleID != "" {
		opt.ID = singleID
		alreadyPresent := false
		for _, existing := range opt.IDs {
			if existing == singleID {
				alreadyPresent = true
				break
			}
		}
		if !alreadyPresent {
			opt.IDs = append(opt.IDs, singleID)
		}
	}

	opt.Search = getQueryStringCaseInsensitive(q, "search")
	if opt.Search == "" {
		opt.Search = getQueryStringCaseInsensitive(q, "q")
	}
	if opt.Search == "" {
		opt.Search = getQueryStringCaseInsensitive(q, "query")
	}
	opt.SearchColumn = getQueryStringCaseInsensitive(q, "search_column")

	opt.Column = getQueryStringCaseInsensitive(q, "column")
	opt.Operator = getQueryStringCaseInsensitive(q, "operator")
	if opt.Operator == "" {
		opt.Operator = getQueryStringCaseInsensitive(q, "op")
	}
	opt.Value = getQueryStringCaseInsensitive(q, "value")
	if opt.Value == "" {
		opt.Value = getQueryStringCaseInsensitive(q, "val")
	}

	// Datetime filtering: OGC API Features standard (?datetime=...)
	// Supports single timestamp (2020-01-01T00:00:00Z), interval (start/end), open interval (start/.. or ../end)
	datetimeStr := getQueryStringCaseInsensitive(q, "datetime")
	if datetimeStr != "" {
		dtCol := getQueryStringCaseInsensitive(q, "datetime_column")
		if dtCol == "" {
			dtCol = getQueryStringCaseInsensitive(q, "time_column")
		}
		if dtCol == "" {
			dtCol = getQueryStringCaseInsensitive(q, "date_column")
		}
		if dtCol == "" && lyr != nil && lyr.GetProperties() != nil {
			for propName, propDef := range lyr.GetProperties() {
				pType := strings.ToLower(propDef.Type)
				if strings.Contains(pType, "time") || strings.Contains(pType, "date") {
					dtCol = propName
					break
				}
			}
		}

		if dtCol != "" {
			var dtClause string
			cleanDt := strings.ReplaceAll(datetimeStr, "'", "''")
			if strings.Contains(cleanDt, "/") {
				parts := strings.SplitN(cleanDt, "/", 2)
				start := strings.TrimSpace(parts[0])
				end := strings.TrimSpace(parts[1])
				if start == ".." {
					dtClause = fmt.Sprintf("%s <= '%s'", dtCol, end)
				} else if end == ".." {
					dtClause = fmt.Sprintf("%s >= '%s'", dtCol, start)
				} else {
					dtClause = fmt.Sprintf("%s BETWEEN '%s' AND '%s'", dtCol, start, end)
				}
			} else {
				dtClause = fmt.Sprintf("%s = '%s'", dtCol, cleanDt)
			}
			if dtClause != "" {
				if opt.Filter != "" {
					opt.Filter = fmt.Sprintf("(%s) AND (%s)", opt.Filter, dtClause)
				} else {
					opt.Filter = dtClause
				}
			}
		}
	}

	// Support pg_tileserv-style attribute filtering for layer properties (e.g. ?continent=Europe)
	if lyr != nil && lyr.GetType() != "function" && lyr.GetProperties() != nil {
		layerProps := lyr.GetProperties()
		var attrClauses []string

		for paramKey, paramVals := range q {
			lowerKey := strings.ToLower(paramKey)
			if ReservedQueryParameters[lowerKey] || len(paramVals) == 0 {
				continue
			}

			var matchedPropName string
			var propType string
			for propName, propDef := range layerProps {
				if strings.EqualFold(propName, paramKey) {
					matchedPropName = propName
					propType = strings.ToLower(propDef.Type)
					break
				}
			}

			if matchedPropName == "" {
				continue
			}

			val := paramVals[0]
			if val == "" {
				continue
			}

			isNumeric := strings.Contains(propType, "int") || strings.Contains(propType, "float") ||
				strings.Contains(propType, "double") || strings.Contains(propType, "numeric") ||
				strings.Contains(propType, "decimal") || strings.Contains(propType, "real")

			if strings.Contains(val, ",") {
				rawItems := strings.Split(val, ",")
				var inItems []string
				allNumeric := isNumeric
				for _, item := range rawItems {
					item = strings.TrimSpace(item)
					if item == "" {
						continue
					}
					if isNumeric {
						if _, err := strconv.ParseFloat(item, 64); err != nil {
							allNumeric = false
						}
					}
					cleanItem := strings.ReplaceAll(item, "'", "''")
					inItems = append(inItems, cleanItem)
				}
				if len(inItems) > 0 {
					if allNumeric {
						attrClauses = append(attrClauses, fmt.Sprintf("%s IN (%s)", matchedPropName, strings.Join(inItems, ", ")))
					} else {
						var quoted []string
						for _, it := range inItems {
							quoted = append(quoted, fmt.Sprintf("'%s'", it))
						}
						attrClauses = append(attrClauses, fmt.Sprintf("%s IN (%s)", matchedPropName, strings.Join(quoted, ", ")))
					}
				}
			} else {
				if isNumeric {
					if _, err := strconv.ParseFloat(val, 64); err == nil {
						attrClauses = append(attrClauses, fmt.Sprintf("%s = %s", matchedPropName, val))
					} else {
						cleanVal := strings.ReplaceAll(val, "'", "''")
						attrClauses = append(attrClauses, fmt.Sprintf("%s = '%s'", matchedPropName, cleanVal))
					}
				} else {
					cleanVal := strings.ReplaceAll(val, "'", "''")
					attrClauses = append(attrClauses, fmt.Sprintf("%s = '%s'", matchedPropName, cleanVal))
				}
			}
		}

		if len(attrClauses) > 0 {
			combinedAttrFilter := strings.Join(attrClauses, " AND ")
			if opt.Filter != "" {
				opt.Filter = fmt.Sprintf("(%s) AND (%s)", opt.Filter, combinedAttrFilter)
			} else {
				opt.Filter = combinedAttrFilter
			}
		}
	}

	// ----------------------------------------------------
	// 8. Sorting
	// ----------------------------------------------------
	sortBy := getQueryStringCaseInsensitive(q, "sort_by")
	if sortBy == "" {
		sortBy = getQueryStringCaseInsensitive(q, "sortby")
	}
	if sortBy == "" {
		sortBy = getQueryStringCaseInsensitive(q, "order_by")
	}
	if sortBy == "" {
		sortBy = getQueryStringCaseInsensitive(q, "orderby")
	}
	if sortBy == "" {
		sortBy = getQueryStringCaseInsensitive(q, "sort")
	}
	if sortBy != "" {
		sortBy = strings.TrimSpace(sortBy)
		if strings.HasPrefix(sortBy, "-") {
			opt.SortBy = strings.TrimPrefix(sortBy, "-")
			opt.SortOrder = "DESC"
		} else if strings.HasPrefix(sortBy, "+") {
			opt.SortBy = strings.TrimPrefix(sortBy, "+")
			opt.SortOrder = "ASC"
		} else if strings.HasSuffix(strings.ToUpper(sortBy), " DESC") {
			opt.SortBy = strings.TrimSpace(sortBy[:len(sortBy)-5])
			opt.SortOrder = "DESC"
		} else if strings.HasSuffix(strings.ToUpper(sortBy), " ASC") {
			opt.SortBy = strings.TrimSpace(sortBy[:len(sortBy)-4])
			opt.SortOrder = "ASC"
		} else if strings.Contains(sortBy, ":") {
			parts := strings.SplitN(sortBy, ":", 2)
			opt.SortBy = strings.TrimSpace(parts[0])
			if strings.EqualFold(strings.TrimSpace(parts[1]), "desc") {
				opt.SortOrder = "DESC"
			} else {
				opt.SortOrder = "ASC"
			}
		} else {
			opt.SortBy = sortBy
		}
	}

	sortOrder := getQueryStringCaseInsensitive(q, "sort_order")
	if sortOrder == "" {
		sortOrder = getQueryStringCaseInsensitive(q, "order")
	}
	if strings.EqualFold(sortOrder, "DESC") {
		opt.SortOrder = "DESC"
	} else if strings.EqualFold(sortOrder, "ASC") {
		opt.SortOrder = "ASC"
	} else if opt.SortBy != "" && opt.SortOrder == "" {
		opt.SortOrder = "ASC"
	}

	return opt
}

// BuildSQLWhereClause builds a combined WHERE SQL clause from all filters in TileOptions.
func (opt *TileOptions) BuildSQLWhereClause(dbType string, geomCol string, lyrSRID int, candidateCols []string) string {
	var clauses []string

	// 1. Filter (SQL or CQL)
	if opt.Filter != "" {
		clean := strings.TrimRight(strings.TrimSpace(opt.Filter), "; \t\r\n")
		if strings.HasPrefix(strings.ToUpper(clean), "WHERE ") {
			clean = strings.TrimSpace(clean[6:])
		}
		translated := TranslateCQLToSQLWithOptions(clean, dbType, geomCol, lyrSRID, opt.SRID)
		if translated != "" {
			clauses = append(clauses, fmt.Sprintf("(%s)", translated))
		}
	}

	// 2. Where (explicit SQL WHERE)
	if opt.Where != "" {
		cleanWhere := strings.TrimRight(strings.TrimSpace(opt.Where), "; \t\r\n")
		if strings.HasPrefix(strings.ToUpper(cleanWhere), "WHERE ") {
			cleanWhere = strings.TrimSpace(cleanWhere[6:])
		}
		translated := TranslateCQLToSQLWithOptions(cleanWhere, dbType, geomCol, lyrSRID, opt.SRID)
		if translated != "" {
			clauses = append(clauses, fmt.Sprintf("(%s)", translated))
		}
	}

	// 3. BBox
	if opt.BBox != nil {
		bboxSRID := opt.BBoxSRID
		if bboxSRID <= 0 {
			bboxSRID = 4326
		}
		bboxSQL := BuildBBoxSQL(*opt.BBox, bboxSRID, geomCol, lyrSRID, dbType)
		if bboxSQL != "" {
			clauses = append(clauses, bboxSQL)
		}
	}

	// 4. Point + Radius
	if opt.Point != nil && opt.Radius > 0 {
		ptSQL := BuildPointDistanceSQL(*opt.Point, opt.Radius, geomCol, lyrSRID, dbType)
		if ptSQL != "" {
			clauses = append(clauses, ptSQL)
		}
	}

	// 5. GeometryWKT or PolygonWKT
	filterWKT := opt.GeometryWKT
	if filterWKT == "" {
		filterWKT = opt.PolygonWKT
	}
	if filterWKT != "" {
		pred := opt.SpatialPredicate
		if pred == "" {
			pred = "intersects"
		}
		srid := opt.SRID
		if srid <= 0 {
			srid = 4326
		}
		predSQL := BuildSpatialPredicateSQL(pred, filterWKT, srid, geomCol, lyrSRID, dbType, opt.Radius)
		if predSQL != "" {
			clauses = append(clauses, predSQL)
		}
	}

	// 6. Column + Operator + Value
	if opt.Column != "" && opt.Operator != "" {
		isNum := false
		if _, err := strconv.ParseFloat(opt.Value, 64); err == nil {
			isNum = true
		}
		opSQL := BuildOperatorSQL(opt.Column, opt.Operator, opt.Value, dbType, isNum)
		if opSQL != "" {
			clauses = append(clauses, opSQL)
		}
	}

	// 7. IDs or ID
	ids := opt.IDs
	if len(ids) == 0 && opt.ID != "" {
		ids = []string{opt.ID}
	}
	if len(ids) > 0 {
		idCol := opt.IDColumn
		if idCol == "" {
			idCol = "id"
		}
		allNumeric := true
		for _, id := range ids {
			if _, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64); err != nil {
				allNumeric = false
				break
			}
		}
		idsSQL := BuildIDsSQL(ids, idCol, dbType, allNumeric)
		if idsSQL != "" {
			clauses = append(clauses, idsSQL)
		}
	}

	// 8. Search
	if opt.Search != "" {
		searchSQL := BuildSearchSQL(opt.Search, opt.SearchColumn, candidateCols, dbType)
		if searchSQL != "" {
			clauses = append(clauses, searchSQL)
		}
	}

	// 9. GeometryType
	if opt.GeometryType != "" {
		geomTypeSQL := BuildGeometryTypeSQL(opt.GeometryType, geomCol, dbType)
		if geomTypeSQL != "" {
			clauses = append(clauses, geomTypeSQL)
		}
	}

	if len(clauses) == 0 {
		return ""
	}
	if len(clauses) == 1 {
		return clauses[0]
	}
	return "(" + strings.Join(clauses, ") AND (") + ")"
}

// BuildBSONFilter builds a combined MongoDB BSON filter map from TileOptions.
func (opt *TileOptions) BuildBSONFilter(geomCol string, idCol string, candidateCols []string) bson.M {
	result := bson.M{}

	// 1. Filter
	if opt.Filter != "" {
		fBson := parseFilterToBSON(opt.Filter, geomCol)
		for k, v := range fBson {
			result[k] = v
		}
	}

	// 2. Where
	if opt.Where != "" {
		wBson := parseFilterToBSON(opt.Where, geomCol)
		for k, v := range wBson {
			result[k] = v
		}
	}

	// 3. BBox
	if opt.BBox != nil {
		bboxBSON := BuildBBoxBSON(*opt.BBox, geomCol)
		for k, v := range bboxBSON {
			result[k] = v
		}
	}

	// 4. Point + Radius
	if opt.Point != nil && opt.Radius > 0 {
		ptBSON := BuildPointDistanceBSON(*opt.Point, opt.Radius, geomCol)
		for k, v := range ptBSON {
			result[k] = v
		}
	}

	// 5. GeometryWKT or PolygonWKT
	filterWKT := opt.GeometryWKT
	if filterWKT == "" {
		filterWKT = opt.PolygonWKT
	}
	if filterWKT != "" {
		pred := opt.SpatialPredicate
		if pred == "" {
			pred = "intersects"
		}
		predBSON := BuildSpatialPredicateBSON(pred, filterWKT, geomCol)
		if predBSON != nil {
			for k, v := range predBSON {
				result[k] = v
			}
		}
	}

	// 6. Column + Operator + Value
	if opt.Column != "" && opt.Operator != "" {
		isNum := false
		if _, err := strconv.ParseFloat(opt.Value, 64); err == nil {
			isNum = true
		}
		opBSON := BuildOperatorBSON(opt.Column, opt.Operator, opt.Value, isNum)
		if opBSON != nil {
			for k, v := range opBSON {
				result[k] = v
			}
		}
	}

	// 7. IDs or ID
	ids := opt.IDs
	if len(ids) == 0 && opt.ID != "" {
		ids = []string{opt.ID}
	}
	if len(ids) > 0 {
		if idCol == "" {
			idCol = "_id"
		}
		allNumeric := true
		for _, id := range ids {
			if _, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64); err != nil {
				allNumeric = false
				break
			}
		}
		idsBSON := BuildIDsBSON(ids, idCol, allNumeric)
		if idsBSON != nil {
			for k, v := range idsBSON {
				result[k] = v
			}
		}
	}

	// 8. Search
	if opt.Search != "" {
		searchBSON := BuildSearchBSON(opt.Search, opt.SearchColumn, candidateCols)
		if searchBSON != nil {
			for k, v := range searchBSON {
				result[k] = v
			}
		}
	}

	return result
}

// Helper parsing functions

func parseCoordinatePair(s string) (*orb.Point, error) {
	s = strings.Trim(strings.TrimSpace(s), "()[]")
	var parts []string
	if strings.Contains(s, ",") {
		parts = strings.Split(s, ",")
	} else {
		parts = strings.Fields(s)
	}
	if len(parts) < 2 {
		return nil, fmt.Errorf("invalid coordinate pair: %s", s)
	}
	x, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	y, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err1 != nil || err2 != nil {
		return nil, fmt.Errorf("invalid coordinate numbers: %s", s)
	}
	return &orb.Point{x, y}, nil
}

func parseBBox(s string) (*Bounds, error) {
	s = strings.Trim(strings.TrimSpace(s), "()[]")
	var parts []string
	if strings.Contains(s, ",") {
		parts = strings.Split(s, ",")
	} else {
		parts = strings.Fields(s)
	}
	if len(parts) < 4 {
		return nil, fmt.Errorf("invalid bbox: %s", s)
	}
	minx, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	miny, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	maxx, err3 := strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
	maxy, err4 := strconv.ParseFloat(strings.TrimSpace(parts[3]), 64)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return nil, fmt.Errorf("invalid bbox coordinates: %s", s)
	}
	return &Bounds{
		SRID: 4326,
		Xmin: minx,
		Ymin: miny,
		Xmax: maxx,
		Ymax: maxy,
	}, nil
}

func parseRadiusAndUnit(radiusStr string, unitStr string) (float64, string) {
	radiusStr = strings.TrimSpace(radiusStr)
	unitStr = strings.ToLower(strings.TrimSpace(unitStr))

	if radiusStr == "" {
		return 0, unitStr
	}

	lower := strings.ToLower(radiusStr)
	switch {
	case strings.HasSuffix(lower, "km") || strings.HasSuffix(lower, "kilometers") || strings.HasSuffix(lower, "kilometer"):
		numPart := strings.TrimRight(lower, "kilometerskm ")
		if val, err := strconv.ParseFloat(strings.TrimSpace(numPart), 64); err == nil {
			return val * 1000.0, "kilometers"
		}
	case strings.HasSuffix(lower, "mi") || strings.HasSuffix(lower, "miles") || strings.HasSuffix(lower, "mile"):
		numPart := strings.TrimRight(lower, "milesmi ")
		if val, err := strconv.ParseFloat(strings.TrimSpace(numPart), 64); err == nil {
			return val * 1609.344, "miles"
		}
	case strings.HasSuffix(lower, "ft") || strings.HasSuffix(lower, "feet") || strings.HasSuffix(lower, "foot"):
		numPart := strings.TrimRight(lower, "feetfootft ")
		if val, err := strconv.ParseFloat(strings.TrimSpace(numPart), 64); err == nil {
			return val * 0.3048, "feet"
		}
	case strings.HasSuffix(lower, "m") || strings.HasSuffix(lower, "meters") || strings.HasSuffix(lower, "meter"):
		numPart := strings.TrimRight(lower, "metersm ")
		if val, err := strconv.ParseFloat(strings.TrimSpace(numPart), 64); err == nil {
			return val, "meters"
		}
	}

	val, err := strconv.ParseFloat(radiusStr, 64)
	if err != nil || val <= 0 {
		return 0, unitStr
	}

	switch unitStr {
	case "km", "kilometer", "kilometers":
		return val * 1000.0, "kilometers"
	case "mi", "mile", "miles":
		return val * 1609.344, "miles"
	case "ft", "foot", "feet":
		return val * 0.3048, "feet"
	default:
		return val, "meters"
	}
}

func parseRename(params []string) map[string]string {
	result := make(map[string]string)
	for _, p := range params {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		pairs := strings.Split(p, ",")
		for _, pair := range pairs {
			pair = strings.TrimSpace(pair)
			var src, dst string
			if strings.Contains(pair, ":") {
				parts := strings.SplitN(pair, ":", 2)
				src = strings.TrimSpace(parts[0])
				dst = strings.TrimSpace(parts[1])
			} else if strings.Contains(pair, "=") {
				parts := strings.SplitN(pair, "=", 2)
				src = strings.TrimSpace(parts[0])
				dst = strings.TrimSpace(parts[1])
			}
			if src != "" && dst != "" {
				result[src] = dst
			}
		}
	}
	return result
}

func parseCRS(s string) int {
	s = strings.TrimSpace(strings.ToUpper(s))
	if s == "" {
		return 0
	}
	if strings.HasPrefix(s, "EPSG:") {
		s = strings.TrimPrefix(s, "EPSG:")
	} else if strings.HasPrefix(s, "SRID=") {
		s = strings.TrimPrefix(s, "SRID=")
	}
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		return n
	}
	return 0
}

func parseBool(s string) (bool, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "true", "t", "1", "yes", "y", "on":
		return true, true
	case "false", "f", "0", "no", "n", "off":
		return false, true
	default:
		return false, false
	}
}

func getQueryStringCaseInsensitive(q url.Values, param string) string {
	for k, v := range q {
		if strings.EqualFold(k, param) && len(v) > 0 {
			return strings.TrimSpace(v[0])
		}
	}
	return ""
}

func getQueryIntCaseInsensitive(q url.Values, param string) int {
	for k, v := range q {
		if strings.EqualFold(k, param) && len(v) > 0 {
			if val, err := strconv.Atoi(strings.TrimSpace(v[0])); err == nil {
				return val
			}
		}
	}
	return -1
}
