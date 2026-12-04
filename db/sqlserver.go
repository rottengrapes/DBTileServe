package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "github.com/denisenkom/go-mssqldb"
	"github.com/paulmach/orb/encoding/wkb"
	"github.com/paulmach/orb/encoding/wkt"
	log "github.com/sirupsen/logrus"
)

type SQLServerAdapter struct {
	id           string
	connection   string
	db           *sql.DB
	layers       map[string]*SQLServerLayer
	mu           sync.RWMutex
	serverBounds Bounds
}

type SQLServerLayer struct {
	ID             string
	Schema         string
	Table          string
	GeometryColumn string
	GeometryType   string // 'geometry' or 'geography'
	IDColumn       string
	SRID           int
	Properties     map[string]Property
	ServerBounds   Bounds
}

func (l *SQLServerLayer) GetID() string             { return l.ID }
func (l *SQLServerLayer) GetName() string           { return l.Table }
func (l *SQLServerLayer) GetTable() string          { return l.Table }
func (l *SQLServerLayer) GetSchema() string         { return l.Schema }
func (l *SQLServerLayer) GetGeometryColumn() string { return l.GeometryColumn }
func (l *SQLServerLayer) GetGeometryType() string   { return l.GeometryType }
func (l *SQLServerLayer) GetSRID() int              { return l.SRID }
func (l *SQLServerLayer) GetProperties() map[string]Property {
	return l.Properties
}
func (l *SQLServerLayer) GetDescription() string {
	return fmt.Sprintf("SQL Server spatial table %s.%s", l.Schema, l.Table)
}
func (l *SQLServerLayer) GetBounds() (Bounds, error) {
	return l.ServerBounds, nil
}
func (l *SQLServerLayer) GetType() string {
	return "table"
}
func (l *SQLServerLayer) GetArguments() map[string]FunctionArgument {
	return nil
}

func NewSQLServerAdapter(id string, connection string, serverBounds Bounds) (*SQLServerAdapter, error) {
	db, err := sql.Open("mssql", connection)
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlserver: %w", err)
	}

	db.SetConnMaxLifetime(1 * time.Hour)
	db.SetMaxOpenConns(MaxOpenConns)
	db.SetMaxIdleConns(MaxIdleConns)
	db.SetConnMaxIdleTime(5 * time.Minute)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to ping sqlserver: %w", err)
	}

	adapter := &SQLServerAdapter{
		id:           id,
		connection:   connection,
		db:           db,
		layers:       make(map[string]*SQLServerLayer),
		serverBounds: serverBounds,
	}

	if err := adapter.refreshLayers(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to load sqlserver layers: %w", err)
	}

	return adapter, nil
}

func (a *SQLServerAdapter) ID() string   { return a.id }
func (a *SQLServerAdapter) Type() string { return "sqlserver" }
func (a *SQLServerAdapter) Close() error {
	if a.db != nil {
		return a.db.Close()
	}
	return nil
}

func (a *SQLServerAdapter) RefreshLayers() error {
	return a.refreshLayers()
}

func (a *SQLServerAdapter) Ping(ctx context.Context) error {
	if a == nil || a.db == nil {
		return errors.New("sqlserver connection is not initialized")
	}
	return a.db.PingContext(ctx)
}

func (a *SQLServerAdapter) refreshLayers() error {
	query := `
		SELECT DISTINCT
			schema_name, table_name, column_name, data_type
		FROM (
			SELECT 
				SCHEMA_NAME(o.schema_id) AS schema_name,
				o.name AS table_name,
				c.name AS column_name,
				LOWER(TYPE_NAME(c.user_type_id)) AS data_type
			FROM sys.objects o
			JOIN sys.columns c ON o.object_id = c.object_id
			WHERE o.type IN ('U', 'V')
			  AND LOWER(TYPE_NAME(c.user_type_id)) IN ('geometry', 'geography')
			  AND SCHEMA_NAME(o.schema_id) NOT IN ('sys', 'INFORMATION_SCHEMA')
			UNION
			SELECT 
				TABLE_SCHEMA AS schema_name,
				TABLE_NAME AS table_name,
				COLUMN_NAME AS column_name,
				LOWER(DATA_TYPE) AS data_type
			FROM INFORMATION_SCHEMA.COLUMNS
			WHERE LOWER(DATA_TYPE) IN ('geometry', 'geography')
			  AND TABLE_SCHEMA NOT IN ('sys', 'INFORMATION_SCHEMA')
		) t
	`

	rows, err := a.db.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()

	layers := make(map[string]*SQLServerLayer)
	for rows.Next() {
		var schema, table, col, dataType string
		if err := rows.Scan(&schema, &table, &col, &dataType); err != nil {
			return err
		}

		srid := 4326
		sridQuery := fmt.Sprintf("SELECT TOP 1 [%s].STSrid FROM [%s].[%s] WITH (NOLOCK) WHERE [%s] IS NOT NULL", col, schema, table, col)
		var sridVal sql.NullInt64
		if err := a.db.QueryRow(sridQuery).Scan(&sridVal); err == nil && sridVal.Valid {
			srid = int(sridVal.Int64)
		}
		if srid < 0 {
			srid = 4326
		}

		layerBounds := a.serverBounds
		envQuery := fmt.Sprintf("SELECT TOP 1 [%s].STEnvelope().STAsText() FROM [%s].[%s] WITH (NOLOCK) WHERE [%s] IS NOT NULL", col, schema, table, col)
		var envWKT sql.NullString
		if err := a.db.QueryRow(envQuery).Scan(&envWKT); err == nil && envWKT.Valid && envWKT.String != "" {
			if parsedEnv, pErr := wkt.Unmarshal(envWKT.String); pErr == nil && parsedEnv != nil {
				b := parsedEnv.Bound()
				pad := 0.05
				layerBounds = Bounds{
					SRID: srid,
					Xmin: b.Min.X() - pad,
					Ymin: b.Min.Y() - pad,
					Xmax: b.Max.X() + pad,
					Ymax: b.Max.Y() + pad,
				}
			}
		}

		properties := make(map[string]Property)
		propQuery := fmt.Sprintf(`
			SELECT 
				COLUMN_NAME AS column_name,
				LOWER(DATA_TYPE) AS data_type
			FROM INFORMATION_SCHEMA.COLUMNS
			WHERE TABLE_SCHEMA = '%s' AND TABLE_NAME = '%s'
			  AND LOWER(DATA_TYPE) NOT IN ('geometry', 'geography')
			ORDER BY ORDINAL_POSITION
		`, strings.ReplaceAll(schema, "'", "''"), strings.ReplaceAll(table, "'", "''"))

		propRows, err := a.db.Query(propQuery)
		if err == nil {
			order := 0
			for propRows.Next() {
				var pName, pType string
				if err := propRows.Scan(&pName, &pType); err == nil {
					properties[pName] = Property{
						Name:  pName,
						Type:  pType,
						Order: order,
					}
					order++
				}
			}
			propRows.Close()
		}

		id := fmt.Sprintf("%s.%s", schema, table)
		normGeomType := NormalizeGeometryType(dataType)
		if normGeomType == "" {
			normGeomType = strings.ToUpper(dataType)
		}

		idCol := ""
		for pName := range properties {
			if strings.EqualFold(pName, "id") || strings.EqualFold(pName, "gid") || strings.EqualFold(pName, "fid") || strings.EqualFold(pName, "objectid") {
				idCol = pName
				break
			}
		}

		layers[id] = &SQLServerLayer{
			ID:             id,
			Schema:         schema,
			Table:          table,
			GeometryColumn: col,
			GeometryType:   normGeomType,
			IDColumn:       idCol,
			SRID:           srid,
			Properties:     properties,
			ServerBounds:   layerBounds,
		}
		log.Infof("[SQLServer] Loaded layer: %s (Type: %s, SRID: %d, Props: %d)", id, normGeomType, srid, len(properties))
	}

	a.mu.Lock()
	a.layers = layers
	a.mu.Unlock()
	return nil
}

func (a *SQLServerAdapter) GetLayers() ([]Layer, error) {
	a.mu.RLock()
	if len(a.layers) == 0 {
		a.mu.RUnlock()
		if err := a.refreshLayers(); err != nil {
			log.Warnf("[SQLServer] refreshLayers retry failed: %v", err)
		}
		a.mu.RLock()
	}
	defer a.mu.RUnlock()

	var list []Layer
	for _, l := range a.layers {
		list = append(list, l)
	}
	return list, nil
}

func (a *SQLServerAdapter) GetLayer(id string) (Layer, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()

	l, ok := a.layers[id]
	if !ok {
		for _, lyr := range a.layers {
			if lyr.Table == id || lyr.ID == id || fmt.Sprintf("%s.%s", lyr.Schema, lyr.Table) == id {
				return lyr, nil
			}
		}
		return nil, fmt.Errorf("layer not found: %s", id)
	}
	return l, nil
}

func (a *SQLServerAdapter) GetTile(ctx context.Context, layerID string, tile Tile, opt TileOptions) ([]byte, error) {
	a.mu.RLock()
	lyr, ok := a.layers[layerID]
	if !ok {
		for _, l := range a.layers {
			if l.Table == layerID || l.ID == layerID || fmt.Sprintf("%s.%s", l.Schema, l.Table) == layerID ||
				strings.HasSuffix(layerID, "."+l.ID) || strings.HasSuffix(layerID, "."+l.Table) ||
				layerID == a.id+"."+l.ID || layerID == a.id+"."+l.Table {
				lyr = l
				ok = true
				break
			}
		}
	}
	a.mu.RUnlock()

	if !ok {
		// Retry refreshLayers in case layers were created or refreshed dynamically
		if err := a.refreshLayers(); err == nil {
			a.mu.RLock()
			for _, l := range a.layers {
				if l.Table == layerID || l.ID == layerID || fmt.Sprintf("%s.%s", l.Schema, l.Table) == layerID ||
					strings.HasSuffix(layerID, "."+l.ID) || strings.HasSuffix(layerID, "."+l.Table) ||
					layerID == a.id+"."+l.ID || layerID == a.id+"."+l.Table {
					lyr = l
					ok = true
					break
				}
			}
			a.mu.RUnlock()
		}
	}

	if !ok {
		return nil, fmt.Errorf("layer not found: %s", layerID)
	}

	resolution := opt.Resolution
	if resolution <= 0 {
		resolution = 4096
	}
	buffer := opt.Buffer
	if buffer < 0 {
		buffer = 256
	}

	geomCol := lyr.GeometryColumn
	if opt.GeometryColumn != "" {
		geomCol = opt.GeometryColumn
	}
	idCol := lyr.IDColumn
	if opt.IDColumn != "" {
		idCol = opt.IDColumn
	}

	tileBounds := CalculateTileBounds(tile, a.serverBounds)

	expandFactor := tileBounds.width() * float64(buffer) / float64(resolution)
	queryBounds := tileBounds
	queryBounds.Xmin -= expandFactor
	queryBounds.Ymin -= expandFactor
	queryBounds.Xmax += expandFactor
	queryBounds.Ymax += expandFactor

	geomType := strings.ToLower(lyr.GeometryType)
	if geomType != "geography" {
		geomType = "geometry"
	}

	var bboxWKT string
	var lonMin, lonMax, latMin, latMax float64
	if lyr.SRID == 4326 || lyr.SRID == 0 || geomType == "geography" {
		lonMin, latMin, lonMax, latMax = MercatorToLonLat(queryBounds.Xmin, queryBounds.Ymin, queryBounds.Xmax, queryBounds.Ymax)
		if lonMin < -180 {
			lonMin = -180
		}
		if lonMax > 180 {
			lonMax = 180
		}
		if latMin < -85.051129 {
			latMin = -85.051129
		}
		if latMax > 85.051129 {
			latMax = 85.051129
		}

		// In SQL Server, both geography::STGeomFromText and geometry::STGeomFromText
		// strictly follow OGC standard WKT: X (lon) first, then Y (lat) in counter-clockwise order:
		bboxWKT = fmt.Sprintf("POLYGON((%f %f, %f %f, %f %f, %f %f, %f %f))",
			lonMin, latMin, lonMax, latMin, lonMax, latMax, lonMin, latMax, lonMin, latMin)
	} else {
		bboxWKT = fmt.Sprintf("POLYGON((%f %f, %f %f, %f %f, %f %f, %f %f))",
			queryBounds.Xmin, queryBounds.Ymin, queryBounds.Xmax, queryBounds.Ymin, queryBounds.Xmax, queryBounds.Ymax, queryBounds.Xmin, queryBounds.Ymax, queryBounds.Xmin, queryBounds.Ymin)
	}

	var cols []string
	hasIDCol := false
	if opt.IncludeID && idCol != "" {
		cols = append(cols, fmt.Sprintf("[%s]", idCol))
		hasIDCol = true
	}

	var targetProps []string
	if len(opt.Fields) > 0 {
		targetProps = opt.Fields
	} else if len(opt.Properties) > 0 {
		targetProps = opt.Properties
	} else {
		for prop := range lyr.Properties {
			targetProps = append(targetProps, prop)
		}
	}

	excludeMap := make(map[string]bool)
	for _, ex := range opt.Exclude {
		excludeMap[strings.ToLower(ex)] = true
	}

	for _, prop := range targetProps {
		if excludeMap[strings.ToLower(prop)] {
			continue
		}
		if _, ok := lyr.Properties[prop]; ok {
			if prop == idCol && hasIDCol {
				continue
			}
			cols = append(cols, fmt.Sprintf("[%s]", prop))
		}
	}

	if opt.IncludeGeometry {
		cols = append(cols, fmt.Sprintf("[%s].STAsBinary() AS [_geom]", geomCol))
	}
	if len(cols) == 0 {
		cols = append(cols, "1 AS [_dummy]")
	}

	effectiveLimit := CalculateAdaptiveLimit(tile.Zoom, opt.Limit)
	var topClause string
	var orderPaginationClause string

	orderCol := opt.SortBy
	if orderCol == "" && opt.Offset > 0 {
		if idCol != "" {
			orderCol = idCol
		} else {
			orderCol = "(SELECT NULL)"
		}
	}

	sortOrder := "ASC"
	if strings.EqualFold(opt.SortOrder, "DESC") {
		sortOrder = "DESC"
	}

	if opt.Offset > 0 {
		if orderCol == "(SELECT NULL)" {
			orderPaginationClause = fmt.Sprintf("ORDER BY %s OFFSET %d ROWS FETCH NEXT %d ROWS ONLY", orderCol, opt.Offset, effectiveLimit)
		} else {
			orderPaginationClause = fmt.Sprintf("ORDER BY [%s] %s OFFSET %d ROWS FETCH NEXT %d ROWS ONLY", orderCol, sortOrder, opt.Offset, effectiveLimit)
		}
	} else {
		if effectiveLimit > 0 {
			topClause = fmt.Sprintf("TOP %d", effectiveLimit)
		}
		if orderCol != "" {
			orderPaginationClause = fmt.Sprintf("ORDER BY [%s] %s", orderCol, sortOrder)
		}
	}

	var candidateCols []string
	for k := range lyr.Properties {
		candidateCols = append(candidateCols, k)
	}

	extraWhere := opt.BuildSQLWhereClause("sqlserver", geomCol, lyr.SRID, candidateCols)
	filterClause := ""
	if extraWhere != "" {
		filterClause = fmt.Sprintf("AND (%s)", extraWhere)
	}

	sridParam := lyr.SRID
	if sridParam < 0 {
		sridParam = 0
	}

	var sqlQuery string
	var queryArgs []interface{}

	isWholeWorld := (geomType == "geography" && (tile.Zoom <= 1 || (lonMax-lonMin) >= 180.0))

	if isWholeWorld {
		sqlQuery = fmt.Sprintf("SELECT %s %s FROM [%s].[%s] WITH (NOLOCK) WHERE [%s] IS NOT NULL %s %s",
			topClause, strings.Join(cols, ", "), lyr.Schema, lyr.Table, geomCol, filterClause, orderPaginationClause)
	} else if geomType == "geography" {
		sqlQuery = fmt.Sprintf("SELECT %s %s FROM [%s].[%s] WITH (NOLOCK) WHERE [%s] IS NOT NULL AND [%s].STIntersects(geography::STGeomFromText(?, 4326)) = 1 %s %s",
			topClause, strings.Join(cols, ", "), lyr.Schema, lyr.Table, geomCol, geomCol, filterClause, orderPaginationClause)
		queryArgs = append(queryArgs, bboxWKT)
	} else {
		sqlQuery = fmt.Sprintf("SELECT %s %s FROM [%s].[%s] WITH (NOLOCK) WHERE [%s] IS NOT NULL AND [%s].STIntersects(geometry::STGeomFromText(?, %d)) = 1 %s %s",
			topClause, strings.Join(cols, ", "), lyr.Schema, lyr.Table, geomCol, geomCol, sridParam, filterClause, orderPaginationClause)
		queryArgs = append(queryArgs, bboxWKT)
	}

	stageStart := time.Now()
	rows, err := a.db.QueryContext(ctx, sqlQuery, queryArgs...)
	if err != nil {
		if geomType != "geography" && len(queryArgs) > 0 {
			fallbackQuery1 := fmt.Sprintf("SELECT %s %s FROM [%s].[%s] WITH (NOLOCK) WHERE [%s] IS NOT NULL AND [%s].STIntersects(geometry::STGeomFromText(?, [%s].STSrid)) = 1 %s %s",
				topClause, strings.Join(cols, ", "), lyr.Schema, lyr.Table, geomCol, geomCol, geomCol, filterClause, orderPaginationClause)
			var fbErr1 error
			rows, fbErr1 = a.db.QueryContext(ctx, fallbackQuery1, bboxWKT)
			if fbErr1 == nil {
				err = nil
			}
		}
		if err != nil {
			fallbackQuery := fmt.Sprintf("SELECT %s %s FROM [%s].[%s] WITH (NOLOCK) WHERE [%s] IS NOT NULL %s %s",
				topClause, strings.Join(cols, ", "), lyr.Schema, lyr.Table, geomCol, filterClause, orderPaginationClause)
			var fbErr error
			rows, fbErr = a.db.QueryContext(ctx, fallbackQuery)
			if fbErr != nil {
				return nil, fmt.Errorf("failed to query sqlserver features: %w (fallback error: %v)", err, fbErr)
			}
		}
	}
	defer rows.Close()

	stageStart = observeStage("sqlserver", "query", stageStart)
	colsInfo, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	tp := NewTileProcessor(tile.Zoom, resolution, buffer, effectiveLimit, 250000)
	tp.ConfigureFromOptions(opt)

	for rows.Next() {
		values := make([]interface{}, len(colsInfo))
		valuePtrs := make([]interface{}, len(colsInfo))
		for i := range values {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			return nil, err
		}

		propertiesMap := make(map[string]interface{})
		var geomWKB []byte
		var featID interface{}

		for i, colName := range colsInfo {
			val := values[i]
			if val == nil {
				continue
			}

			if colName == "_geom" {
				switch v := val.(type) {
				case []byte:
					geomWKB = v
				case string:
					geomWKB = []byte(v)
				}
			} else {
				if colName == idCol {
					featID = val
				}
				switch v := val.(type) {
				case []byte:
					propertiesMap[colName] = string(v)
				case time.Time:
					propertiesMap[colName] = v.UTC().Format(time.RFC3339)
				default:
					propertiesMap[colName] = v
				}
			}
		}

		if len(geomWKB) > 0 {
			parsedGeom, err := wkb.Unmarshal(geomWKB)
			if err != nil && len(geomWKB) > 4 {
				parsedGeom, err = wkb.Unmarshal(geomWKB[4:])
			}
			if err == nil && parsedGeom != nil {
				projSrid := lyr.SRID
				if projSrid == 0 {
					projSrid = 4326
				}
				transformed := projectGeometry(parsedGeom, projSrid, tileBounds, resolution)
				if transformed != nil {
					var added bool
					if featID != nil {
						added = tp.AddFeatureWithID(featID, transformed, propertiesMap)
					} else {
						added = tp.AddFeature(transformed, propertiesMap)
					}
					if !added {
						break // Feature or vertex budget exhausted
					}
				}
			}
		}
	}

	// One layer named after the table (the advertised source_layer); the old
	// alias names are only added when MVTLayerAliases is enabled.
	stageStart = observeStage("sqlserver", "process", stageStart)
	encoded, encErr := tp.EncodeLayers(MVTLayerNames(
		lyr.Table,
		a.id+"."+lyr.ID,
		a.id+"."+lyr.Table,
		lyr.ID,
		fmt.Sprintf("%s.%s", lyr.Schema, lyr.Table),
		"default",
	)...)
	observeStage("sqlserver", "encode", stageStart)
	FeatureObserver("sqlserver", len(tp.Features))
	return encoded, encErr
}

// PoolStats reports database/sql pool statistics.
func (a *SQLServerAdapter) PoolStats() PoolStats {
	st := a.db.Stats()
	return PoolStats{
		Open: st.OpenConnections, InUse: st.InUse, Idle: st.Idle, Max: st.MaxOpenConnections,
		WaitCount: st.WaitCount, WaitDuration: st.WaitDuration,
	}
}
