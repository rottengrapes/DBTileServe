package db

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/paulmach/orb/encoding/wkb"
	"github.com/paulmach/orb/geojson"
	log "github.com/sirupsen/logrus"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// RecordLink represents an OGC/API navigational link.
type RecordLink struct {
	Rel   string `json:"rel"`
	Type  string `json:"type,omitempty"`
	Href  string `json:"href"`
	Title string `json:"title,omitempty"`
}

// GeoJSONFeature represents a single record row as a GeoJSON Feature.
type GeoJSONFeature struct {
	Type       string                 `json:"type"`
	ID         interface{}            `json:"id,omitempty"`
	Geometry   interface{}            `json:"geometry"`
	Properties map[string]interface{} `json:"properties"`
}

// RecordsResponse represents a GeoJSON FeatureCollection of rows/features.
type RecordsResponse struct {
	Type           string           `json:"type"`
	Features       []GeoJSONFeature `json:"features"`
	NumberMatched  int              `json:"numberMatched"`
	NumberReturned int              `json:"numberReturned"`
	TimeStamp      string           `json:"timeStamp"`
	Links          []RecordLink     `json:"links,omitempty"`
}

// QueryFeatures executes a CQL-filtered feature query on the database adapter.
func QueryFeatures(ctx context.Context, adapter SpatialDatabase, lyr Layer, opt TileOptions) (*RecordsResponse, error) {
	if adapter == nil {
		return nil, fmt.Errorf("database adapter is nil")
	}
	if lyr == nil {
		return nil, fmt.Errorf("layer is nil")
	}

	switch a := adapter.(type) {
	case *PostgreSQLAdapter:
		return queryPostgresFeatures(ctx, a, lyr, opt)
	case *MySQLAdapter:
		return queryMySQLFeatures(ctx, a, lyr, opt)
	case *SQLServerAdapter:
		return querySQLServerFeatures(ctx, a, lyr, opt)
	case *MongoDBAdapter:
		return queryMongoDBFeatures(ctx, a, lyr, opt)
	default:
		return nil, fmt.Errorf("unsupported database adapter type: %T", adapter)
	}
}

// sanitizeIdentifier prevents SQL injection in column and identifier names.
func sanitizeIdentifier(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// sanitizeValue ensures safe, standard JSON encoding for various DB column types.
func sanitizeValue(v interface{}) interface{} {
	if v == nil {
		return nil
	}
	switch val := v.(type) {
	case time.Time:
		return val.Format(time.RFC3339Nano)
	case []byte:
		if utf8.Valid(val) {
			return string(val)
		}
		return hex.EncodeToString(val)
	case primitive.ObjectID:
		return val.Hex()
	case primitive.DateTime:
		return val.Time().Format(time.RFC3339Nano)
	case primitive.Decimal128:
		return val.String()
	case primitive.Binary:
		return hex.EncodeToString(val.Data)
	default:
		return val
	}
}

func containsStringCaseInsensitive(slice []string, val string) bool {
	for _, s := range slice {
		if strings.EqualFold(s, val) {
			return true
		}
	}
	return false
}

// -----------------------------------------------------------------------------
// PostgreSQL Feature Query Implementation
// -----------------------------------------------------------------------------

func queryPostgresFeatures(ctx context.Context, a *PostgreSQLAdapter, lyr Layer, opt TileOptions) (*RecordsResponse, error) {
	tableExpr := fmt.Sprintf("\"%s\".\"%s\"", lyr.GetSchema(), lyr.GetTable())
	geomCol := lyr.GetGeometryColumn()
	srid := lyr.GetSRID()
	idCol := opt.IDColumn

	var candidateCols []string
	if lyr.GetProperties() != nil {
		for propName := range lyr.GetProperties() {
			candidateCols = append(candidateCols, propName)
		}
	}

	whereSQL := opt.BuildSQLWhereClause("postgres", geomCol, srid, candidateCols)
	whereClause := ""
	if whereSQL != "" {
		whereClause = " WHERE " + whereSQL
	}

	// 1. Calculate numberMatched (total count matching filters)
	countSQL := fmt.Sprintf("SELECT COUNT(*) FROM %s%s", tableExpr, whereClause)
	var totalCount int
	if err := a.pool.QueryRow(ctx, countSQL).Scan(&totalCount); err != nil {
		log.Warnf("[Records] Failed to count PostgreSQL features: %v", err)
	}

	// 2. Build column selection
	var selectCols []string
	var includedProps []string
	propDefs := lyr.GetProperties()

	if len(opt.Fields) > 0 {
		for _, f := range opt.Fields {
			fClean := sanitizeIdentifier(f)
			if fClean != "" && !containsStringCaseInsensitive(opt.Exclude, fClean) {
				selectCols = append(selectCols, fmt.Sprintf("\"%s\"", fClean))
				includedProps = append(includedProps, fClean)
			}
		}
	} else if len(propDefs) > 0 {
		for p := range propDefs {
			pClean := sanitizeIdentifier(p)
			if pClean != "" && !containsStringCaseInsensitive(opt.Exclude, pClean) {
				selectCols = append(selectCols, fmt.Sprintf("\"%s\"", pClean))
				includedProps = append(includedProps, pClean)
			}
		}
	}

	// Geometry column expression
	if geomCol != "" && opt.IncludeGeometry {
		if srid == 4326 || srid == 0 {
			selectCols = append(selectCols, fmt.Sprintf("ST_AsGeoJSON(\"%s\") AS _geojson_geom", geomCol))
		} else {
			selectCols = append(selectCols, fmt.Sprintf("ST_AsGeoJSON(ST_Transform(\"%s\", 4326)) AS _geojson_geom", geomCol))
		}
	}

	// ID column expression
	if idCol != "" && !containsStringCaseInsensitive(includedProps, idCol) {
		selectCols = append(selectCols, fmt.Sprintf("\"%s\" AS _feat_id", sanitizeIdentifier(idCol)))
	}

	if len(selectCols) == 0 {
		selectCols = append(selectCols, "*")
	}

	// 3. Sorting & Pagination
	orderClause := ""
	if opt.SortBy != "" {
		sortCol := sanitizeIdentifier(opt.SortBy)
		sortOrder := "ASC"
		if strings.EqualFold(opt.SortOrder, "DESC") {
			sortOrder = "DESC"
		}
		orderClause = fmt.Sprintf(" ORDER BY \"%s\" %s", sortCol, sortOrder)
	}

	paginationClause := ""
	if opt.Limit > 0 {
		paginationClause += fmt.Sprintf(" LIMIT %d", opt.Limit)
	}
	if opt.Offset > 0 {
		paginationClause += fmt.Sprintf(" OFFSET %d", opt.Offset)
	}

	querySQL := fmt.Sprintf("SELECT %s FROM %s%s%s%s",
		strings.Join(selectCols, ", "), tableExpr, whereClause, orderClause, paginationClause)

	rows, err := a.pool.Query(ctx, querySQL)
	if err != nil {
		return nil, fmt.Errorf("failed to query postgres features: %w (SQL: %s)", err, querySQL)
	}
	defer rows.Close()

	fieldDescs := rows.FieldDescriptions()
	colNames := make([]string, len(fieldDescs))
	for i, fd := range fieldDescs {
		colNames[i] = string(fd.Name)
	}

	var features []GeoJSONFeature
	for rows.Next() {
		vals := make([]interface{}, len(fieldDescs))
		valPtrs := make([]interface{}, len(fieldDescs))
		for i := range vals {
			valPtrs[i] = &vals[i]
		}

		if err := rows.Scan(valPtrs...); err != nil {
			return nil, fmt.Errorf("failed to scan postgres row: %w", err)
		}

		feat := GeoJSONFeature{
			Type:       "Feature",
			Properties: make(map[string]interface{}),
		}

		for i, colName := range colNames {
			val := vals[i]
			if colName == "_geojson_geom" {
				if val != nil {
					switch gv := val.(type) {
					case string:
						if gv != "" {
							feat.Geometry = json.RawMessage(gv)
						}
					case []byte:
						if len(gv) > 0 {
							feat.Geometry = json.RawMessage(gv)
						}
					}
				}
			} else if colName == "_feat_id" {
				feat.ID = sanitizeValue(val)
			} else {
				feat.Properties[colName] = sanitizeValue(val)
				if feat.ID == nil && idCol != "" && strings.EqualFold(colName, idCol) {
					feat.ID = sanitizeValue(val)
				} else if feat.ID == nil && strings.EqualFold(colName, "id") {
					feat.ID = sanitizeValue(val)
				}
			}
		}

		features = append(features, feat)
	}

	if totalCount == 0 && len(features) > 0 {
		totalCount = len(features)
	}

	return &RecordsResponse{
		Type:           "FeatureCollection",
		Features:       features,
		NumberMatched:  totalCount,
		NumberReturned: len(features),
		TimeStamp:      time.Now().UTC().Format(time.RFC3339),
	}, nil
}

// -----------------------------------------------------------------------------
// MySQL Feature Query Implementation
// -----------------------------------------------------------------------------

func queryMySQLFeatures(ctx context.Context, a *MySQLAdapter, lyr Layer, opt TileOptions) (*RecordsResponse, error) {
	tableExpr := fmt.Sprintf("`%s`.`%s`", lyr.GetSchema(), lyr.GetTable())
	if lyr.GetSchema() == "" {
		tableExpr = fmt.Sprintf("`%s`", lyr.GetTable())
	}
	geomCol := lyr.GetGeometryColumn()
	srid := lyr.GetSRID()
	idCol := opt.IDColumn

	var candidateCols []string
	if lyr.GetProperties() != nil {
		for propName := range lyr.GetProperties() {
			candidateCols = append(candidateCols, propName)
		}
	}

	whereSQL := opt.BuildSQLWhereClause("mysql", geomCol, srid, candidateCols)
	whereClause := ""
	if whereSQL != "" {
		whereClause = " WHERE " + whereSQL
	}

	countSQL := fmt.Sprintf("SELECT COUNT(*) FROM %s%s", tableExpr, whereClause)
	var totalCount int
	if err := a.db.QueryRowContext(ctx, countSQL).Scan(&totalCount); err != nil {
		log.Warnf("[Records] Failed to count MySQL features: %v", err)
	}

	var selectCols []string
	var includedProps []string
	propDefs := lyr.GetProperties()

	if len(opt.Fields) > 0 {
		for _, f := range opt.Fields {
			fClean := sanitizeIdentifier(f)
			if fClean != "" && !containsStringCaseInsensitive(opt.Exclude, fClean) {
				selectCols = append(selectCols, fmt.Sprintf("`%s`", fClean))
				includedProps = append(includedProps, fClean)
			}
		}
	} else if len(propDefs) > 0 {
		for p := range propDefs {
			pClean := sanitizeIdentifier(p)
			if pClean != "" && !containsStringCaseInsensitive(opt.Exclude, pClean) {
				selectCols = append(selectCols, fmt.Sprintf("`%s`", pClean))
				includedProps = append(includedProps, pClean)
			}
		}
	}

	if geomCol != "" && opt.IncludeGeometry {
		selectCols = append(selectCols, fmt.Sprintf("ST_AsBinary(`%s`) AS `_geom`", geomCol))
	}

	if idCol != "" && !containsStringCaseInsensitive(includedProps, idCol) {
		selectCols = append(selectCols, fmt.Sprintf("`%s` AS `_feat_id`", sanitizeIdentifier(idCol)))
	}

	if len(selectCols) == 0 {
		selectCols = append(selectCols, "*")
	}

	orderClause := ""
	if opt.SortBy != "" {
		sortCol := sanitizeIdentifier(opt.SortBy)
		sortOrder := "ASC"
		if strings.EqualFold(opt.SortOrder, "DESC") {
			sortOrder = "DESC"
		}
		orderClause = fmt.Sprintf(" ORDER BY `%s` %s", sortCol, sortOrder)
	}

	paginationClause := ""
	if opt.Limit > 0 {
		if opt.Offset > 0 {
			paginationClause = fmt.Sprintf(" LIMIT %d, %d", opt.Offset, opt.Limit)
		} else {
			paginationClause = fmt.Sprintf(" LIMIT %d", opt.Limit)
		}
	} else if opt.Offset > 0 {
		paginationClause = fmt.Sprintf(" LIMIT %d, 18446744073709551615", opt.Offset)
	}

	querySQL := fmt.Sprintf("SELECT %s FROM %s%s%s%s",
		strings.Join(selectCols, ", "), tableExpr, whereClause, orderClause, paginationClause)

	rows, err := a.db.QueryContext(ctx, querySQL)
	if err != nil {
		return nil, fmt.Errorf("failed to query mysql features: %w (SQL: %s)", err, querySQL)
	}
	defer rows.Close()

	colNames, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to get mysql columns: %w", err)
	}

	var features []GeoJSONFeature
	for rows.Next() {
		vals := make([]interface{}, len(colNames))
		valPtrs := make([]interface{}, len(colNames))
		for i := range vals {
			valPtrs[i] = &vals[i]
		}

		if err := rows.Scan(valPtrs...); err != nil {
			return nil, fmt.Errorf("failed to scan mysql row: %w", err)
		}

		feat := GeoJSONFeature{
			Type:       "Feature",
			Properties: make(map[string]interface{}),
		}

		for i, colName := range colNames {
			val := vals[i]
			if colName == "_geom" {
				if b, ok := val.([]byte); ok && len(b) > 0 {
					parsedGeom, err := wkb.Unmarshal(b)
					if err == nil && parsedGeom != nil {
						feat.Geometry = geojson.NewGeometry(parsedGeom)
					}
				}
			} else if colName == "_feat_id" {
				feat.ID = sanitizeValue(val)
			} else {
				feat.Properties[colName] = sanitizeValue(val)
				if feat.ID == nil && idCol != "" && strings.EqualFold(colName, idCol) {
					feat.ID = sanitizeValue(val)
				} else if feat.ID == nil && strings.EqualFold(colName, "id") {
					feat.ID = sanitizeValue(val)
				}
			}
		}

		features = append(features, feat)
	}

	if totalCount == 0 && len(features) > 0 {
		totalCount = len(features)
	}

	return &RecordsResponse{
		Type:           "FeatureCollection",
		Features:       features,
		NumberMatched:  totalCount,
		NumberReturned: len(features),
		TimeStamp:      time.Now().UTC().Format(time.RFC3339),
	}, nil
}

// -----------------------------------------------------------------------------
// SQL Server Feature Query Implementation
// -----------------------------------------------------------------------------

func querySQLServerFeatures(ctx context.Context, a *SQLServerAdapter, lyr Layer, opt TileOptions) (*RecordsResponse, error) {
	tableExpr := fmt.Sprintf("[%s].[%s] WITH (NOLOCK)", lyr.GetSchema(), lyr.GetTable())
	geomCol := lyr.GetGeometryColumn()
	srid := lyr.GetSRID()
	idCol := opt.IDColumn

	var candidateCols []string
	if lyr.GetProperties() != nil {
		for propName := range lyr.GetProperties() {
			candidateCols = append(candidateCols, propName)
		}
	}

	whereSQL := opt.BuildSQLWhereClause("sqlserver", geomCol, srid, candidateCols)
	whereClause := ""
	if whereSQL != "" {
		whereClause = " WHERE " + whereSQL
	}

	countSQL := fmt.Sprintf("SELECT COUNT(*) FROM %s%s", tableExpr, whereClause)
	var totalCount int
	if err := a.db.QueryRowContext(ctx, countSQL).Scan(&totalCount); err != nil {
		log.Warnf("[Records] Failed to count SQL Server features: %v", err)
	}

	var selectCols []string
	var includedProps []string
	propDefs := lyr.GetProperties()

	if len(opt.Fields) > 0 {
		for _, f := range opt.Fields {
			fClean := sanitizeIdentifier(f)
			if fClean != "" && !containsStringCaseInsensitive(opt.Exclude, fClean) {
				selectCols = append(selectCols, fmt.Sprintf("[%s]", fClean))
				includedProps = append(includedProps, fClean)
			}
		}
	} else if len(propDefs) > 0 {
		for p := range propDefs {
			pClean := sanitizeIdentifier(p)
			if pClean != "" && !containsStringCaseInsensitive(opt.Exclude, pClean) {
				selectCols = append(selectCols, fmt.Sprintf("[%s]", pClean))
				includedProps = append(includedProps, pClean)
			}
		}
	}

	if geomCol != "" && opt.IncludeGeometry {
		selectCols = append(selectCols, fmt.Sprintf("[%s].STAsBinary() AS [_geom]", geomCol))
	}

	if idCol != "" && !containsStringCaseInsensitive(includedProps, idCol) {
		selectCols = append(selectCols, fmt.Sprintf("[%s] AS [_feat_id]", sanitizeIdentifier(idCol)))
	}

	if len(selectCols) == 0 {
		selectCols = append(selectCols, "*")
	}

	orderClause := ""
	if opt.SortBy != "" {
		sortCol := sanitizeIdentifier(opt.SortBy)
		sortOrder := "ASC"
		if strings.EqualFold(opt.SortOrder, "DESC") {
			sortOrder = "DESC"
		}
		orderClause = fmt.Sprintf(" ORDER BY [%s] %s", sortCol, sortOrder)
	}

	var querySQL string
	if opt.Offset > 0 || opt.Limit > 0 {
		if orderClause == "" {
			if idCol != "" {
				orderClause = fmt.Sprintf(" ORDER BY [%s] ASC", sanitizeIdentifier(idCol))
			} else {
				orderClause = " ORDER BY (SELECT NULL)"
			}
		}
		paginationClause := fmt.Sprintf("%s OFFSET %d ROWS", orderClause, opt.Offset)
		if opt.Limit > 0 {
			paginationClause += fmt.Sprintf(" FETCH NEXT %d ROWS ONLY", opt.Limit)
		}
		querySQL = fmt.Sprintf("SELECT %s FROM %s%s %s",
			strings.Join(selectCols, ", "), tableExpr, whereClause, paginationClause)
	} else {
		querySQL = fmt.Sprintf("SELECT %s FROM %s%s%s",
			strings.Join(selectCols, ", "), tableExpr, whereClause, orderClause)
	}

	rows, err := a.db.QueryContext(ctx, querySQL)
	if err != nil {
		return nil, fmt.Errorf("failed to query sqlserver features: %w (SQL: %s)", err, querySQL)
	}
	defer rows.Close()

	colNames, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to get sqlserver columns: %w", err)
	}

	var features []GeoJSONFeature
	for rows.Next() {
		vals := make([]interface{}, len(colNames))
		valPtrs := make([]interface{}, len(colNames))
		for i := range vals {
			valPtrs[i] = &vals[i]
		}

		if err := rows.Scan(valPtrs...); err != nil {
			return nil, fmt.Errorf("failed to scan sqlserver row: %w", err)
		}

		feat := GeoJSONFeature{
			Type:       "Feature",
			Properties: make(map[string]interface{}),
		}

		for i, colName := range colNames {
			val := vals[i]
			if colName == "_geom" {
				if b, ok := val.([]byte); ok && len(b) > 0 {
					parsedGeom, err := wkb.Unmarshal(b)
					if err != nil && len(b) > 4 {
						parsedGeom, err = wkb.Unmarshal(b[4:])
					}
					if err == nil && parsedGeom != nil {
						feat.Geometry = geojson.NewGeometry(parsedGeom)
					}
				}
			} else if colName == "_feat_id" {
				feat.ID = sanitizeValue(val)
			} else {
				feat.Properties[colName] = sanitizeValue(val)
				if feat.ID == nil && idCol != "" && strings.EqualFold(colName, idCol) {
					feat.ID = sanitizeValue(val)
				} else if feat.ID == nil && strings.EqualFold(colName, "id") {
					feat.ID = sanitizeValue(val)
				}
			}
		}

		features = append(features, feat)
	}

	if totalCount == 0 && len(features) > 0 {
		totalCount = len(features)
	}

	return &RecordsResponse{
		Type:           "FeatureCollection",
		Features:       features,
		NumberMatched:  totalCount,
		NumberReturned: len(features),
		TimeStamp:      time.Now().UTC().Format(time.RFC3339),
	}, nil
}

// -----------------------------------------------------------------------------
// MongoDB Feature Query Implementation
// -----------------------------------------------------------------------------

func queryMongoDBFeatures(ctx context.Context, a *MongoDBAdapter, lyr Layer, opt TileOptions) (*RecordsResponse, error) {
	coll := a.db.Collection(lyr.GetTable())
	geomCol := lyr.GetGeometryColumn()
	idCol := opt.IDColumn
	if idCol == "" {
		idCol = "_id"
	}

	var candidateCols []string
	if lyr.GetProperties() != nil {
		for propName := range lyr.GetProperties() {
			candidateCols = append(candidateCols, propName)
		}
	}

	filter := opt.BuildBSONFilter(geomCol, idCol, candidateCols)

	// Calculate total count
	totalCount, err := coll.CountDocuments(ctx, filter)
	if err != nil {
		log.Warnf("[Records] Failed to count MongoDB documents: %v", err)
	}

	findOpts := options.Find()
	if opt.Limit > 0 {
		findOpts.SetLimit(int64(opt.Limit))
	}
	if opt.Offset > 0 {
		findOpts.SetSkip(int64(opt.Offset))
	}
	if opt.SortBy != "" {
		sortDir := 1
		if strings.EqualFold(opt.SortOrder, "DESC") {
			sortDir = -1
		}
		findOpts.SetSort(bson.D{{Key: opt.SortBy, Value: sortDir}})
	}

	if len(opt.Fields) > 0 {
		proj := bson.M{idCol: 1}
		if geomCol != "" {
			proj[geomCol] = 1
		}
		for _, f := range opt.Fields {
			fClean := strings.TrimSpace(f)
			if fClean != "" && !containsStringCaseInsensitive(opt.Exclude, fClean) {
				proj[fClean] = 1
			}
		}
		findOpts.SetProjection(proj)
	}

	cursor, err := coll.Find(ctx, filter, findOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to query mongodb: %w", err)
	}
	defer cursor.Close(ctx)

	var features []GeoJSONFeature
	for cursor.Next(ctx) {
		var doc bson.M
		if err := cursor.Decode(&doc); err != nil {
			log.Warnf("[Records] Failed to decode MongoDB document: %v", err)
			continue
		}

		feat := GeoJSONFeature{
			Type:       "Feature",
			Properties: make(map[string]interface{}),
		}

		// Extract ID
		if rawID, ok := doc[idCol]; ok {
			feat.ID = sanitizeValue(rawID)
		} else if rawID2, ok2 := doc["_id"]; ok2 {
			feat.ID = sanitizeValue(rawID2)
		}

		// Extract Geometry
		if geomCol != "" && opt.IncludeGeometry {
			if rawGeom, ok := doc[geomCol]; ok {
				parsedGeom, geomErr := parseMongoDBGeometry(rawGeom)
				if geomErr == nil && parsedGeom != nil {
					feat.Geometry = geojson.NewGeometry(parsedGeom)
				}
			}
		}

		// Extract Properties
		for k, v := range doc {
			if k == geomCol {
				continue
			}
			if len(opt.Fields) > 0 && !containsStringCaseInsensitive(opt.Fields, k) {
				continue
			}
			if containsStringCaseInsensitive(opt.Exclude, k) {
				continue
			}
			feat.Properties[k] = sanitizeMongoValue(v)
		}

		features = append(features, feat)
	}

	if totalCount == 0 && len(features) > 0 {
		totalCount = int64(len(features))
	}

	return &RecordsResponse{
		Type:           "FeatureCollection",
		Features:       features,
		NumberMatched:  int(totalCount),
		NumberReturned: len(features),
		TimeStamp:      time.Now().UTC().Format(time.RFC3339),
	}, nil
}
