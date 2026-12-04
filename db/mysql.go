package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/wkb"
	log "github.com/sirupsen/logrus"
)

type MySQLAdapter struct {
	id           string
	connection   string
	db           *sql.DB
	layers       map[string]*MySQLLayer
	mu           sync.RWMutex
	serverBounds Bounds
	geoAware     bool // MySQL 8+: geographic SRSs and 'axis-order' supported
}

type MySQLLayer struct {
	ID             string
	Schema         string
	Table          string
	Description    string
	GeometryColumn string
	GeometryType   string
	IDColumn       string
	SRID           int
	Properties     map[string]Property
	ServerBounds   Bounds
	CustomBounds   *Bounds
	AxisOrder      string // axisLonLat / axisLatLon when proven by sampling, else axisUnknown
}

func (l *MySQLLayer) GetID() string             { return l.ID }
func (l *MySQLLayer) GetName() string           { return l.Table }
func (l *MySQLLayer) GetTable() string          { return l.Table }
func (l *MySQLLayer) GetSchema() string         { return l.Schema }
func (l *MySQLLayer) GetGeometryColumn() string { return l.GeometryColumn }
func (l *MySQLLayer) GetGeometryType() string   { return l.GeometryType }
func (l *MySQLLayer) GetSRID() int              { return l.SRID }
func (l *MySQLLayer) GetProperties() map[string]Property {
	return l.Properties
}
func (l *MySQLLayer) GetDescription() string {
	if l.Description != "" {
		return l.Description
	}
	return fmt.Sprintf("MySQL spatial table %s.%s", l.Schema, l.Table)
}
func (l *MySQLLayer) GetBounds() (Bounds, error) {
	if l.CustomBounds != nil {
		return *l.CustomBounds, nil
	}
	return l.ServerBounds, nil
}
func (l *MySQLLayer) GetType() string {
	return "table"
}
func (l *MySQLLayer) GetArguments() map[string]FunctionArgument {
	return nil
}

func NewMySQLAdapter(id string, connection string, serverBounds Bounds) (*MySQLAdapter, error) {
	db, err := sql.Open("mysql", connection)
	if err != nil {
		return nil, fmt.Errorf("failed to open mysql: %w", err)
	}

	db.SetConnMaxLifetime(1 * time.Hour)
	db.SetMaxOpenConns(MaxOpenConns)
	db.SetMaxIdleConns(MaxIdleConns)
	db.SetConnMaxIdleTime(5 * time.Minute)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to ping mysql: %w", err)
	}

	adapter := &MySQLAdapter{
		id:           id,
		connection:   connection,
		db:           db,
		layers:       make(map[string]*MySQLLayer),
		serverBounds: serverBounds,
		geoAware:     detectMySQLGeoAware(db),
	}

	if err := adapter.refreshLayers(); err != nil {
		log.Warnf("[MySQL] refreshLayers initial scan error: %v", err)
	}

	return adapter, nil
}

func (a *MySQLAdapter) ID() string   { return a.id }
func (a *MySQLAdapter) Type() string { return "mysql" }
func (a *MySQLAdapter) Close() error {
	if a.db != nil {
		return a.db.Close()
	}
	return nil
}

func (a *MySQLAdapter) RefreshLayers() error {
	return a.refreshLayers()
}

func (a *MySQLAdapter) Ping(ctx context.Context) error {
	if a == nil || a.db == nil {
		return errors.New("mysql connection is not initialized")
	}
	return a.db.PingContext(ctx)
}

func (a *MySQLAdapter) refreshLayers() error {
	type rawLayer struct {
		schema      string
		table       string
		col         string
		dataType    string
		description string
	}
	var rawLayers []rawLayer

	// 1. Primary Query: query INFORMATION_SCHEMA.COLUMNS directly without joining TABLES
	// Joining TABLES causes MySQL Error 1267 (Illegal mix of collations utf8mb3_general_ci and utf8mb3_bin).
	query := `
		SELECT 
			c.TABLE_SCHEMA, 
			c.TABLE_NAME, 
			c.COLUMN_NAME, 
			c.DATA_TYPE
		FROM INFORMATION_SCHEMA.COLUMNS c
		WHERE LOWER(c.DATA_TYPE) IN ('geometry', 'point', 'linestring', 'polygon', 'multipoint', 'multilinestring', 'multipolygon', 'geometrycollection')
		  AND LOWER(c.TABLE_SCHEMA) NOT IN ('information_schema', 'mysql', 'performance_schema', 'sys')
		ORDER BY c.TABLE_SCHEMA, c.TABLE_NAME
	`

	rows, err := a.db.Query(query)
	if err == nil {
		for rows.Next() {
			var rl rawLayer
			if scanErr := rows.Scan(&rl.schema, &rl.table, &rl.col, &rl.dataType); scanErr == nil {
				rawLayers = append(rawLayers, rl)
			}
		}
		rows.Close()
	} else {
		log.Warnf("[MySQL] INFORMATION_SCHEMA.COLUMNS query returned error: %v, attempting fallback", err)
	}

	// 2. Fallback: filter by current active database (e.g. test_mysql)
	var currentDB string
	_ = a.db.QueryRow("SELECT DATABASE()").Scan(&currentDB)

	if len(rawLayers) == 0 && currentDB != "" {
		dbQuery := `
			SELECT TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME, DATA_TYPE
			FROM INFORMATION_SCHEMA.COLUMNS
			WHERE TABLE_SCHEMA = ?
			  AND LOWER(DATA_TYPE) IN ('geometry', 'point', 'linestring', 'polygon', 'multipoint', 'multilinestring', 'multipolygon', 'geometrycollection')
			ORDER BY TABLE_NAME
		`
		if dbRows, dbErr := a.db.Query(dbQuery, currentDB); dbErr == nil {
			for dbRows.Next() {
				var rl rawLayer
				if scanErr := dbRows.Scan(&rl.schema, &rl.table, &rl.col, &rl.dataType); scanErr == nil {
					rawLayers = append(rawLayers, rl)
				}
			}
			dbRows.Close()
		}
	}

	// 3. Fallback: SHOW TABLES + SHOW COLUMNS (failsafe against permissions/collation bugs)
	if len(rawLayers) == 0 {
		var tables []string
		tblRows, tErr := a.db.Query("SHOW TABLES")
		if tErr == nil {
			for tblRows.Next() {
				var tName string
				if scanErr := tblRows.Scan(&tName); scanErr == nil {
					tables = append(tables, tName)
				}
			}
			tblRows.Close()
		}

		schemaForTables := currentDB
		if schemaForTables == "" {
			schemaForTables = "default"
		}

		for _, tbl := range tables {
			colRows, cErr := a.db.Query(fmt.Sprintf("SHOW COLUMNS FROM `%s`", tbl))
			if cErr != nil {
				continue
			}
			for colRows.Next() {
				var field, colType, null, key string
				var defVal, extra sql.NullString
				if scanErr := colRows.Scan(&field, &colType, &null, &key, &defVal, &extra); scanErr == nil {
					cTypeLower := strings.ToLower(colType)
					if strings.Contains(cTypeLower, "geometry") || strings.Contains(cTypeLower, "point") ||
						strings.Contains(cTypeLower, "linestring") || strings.Contains(cTypeLower, "polygon") {
						rawLayers = append(rawLayers, rawLayer{
							schema:   schemaForTables,
							table:    tbl,
							col:      field,
							dataType: cTypeLower,
						})
					}
				}
			}
			colRows.Close()
		}
	}

	layers := make(map[string]*MySQLLayer)
	for _, rl := range rawLayers {
		srid := 4326
		geomType := strings.ToUpper(rl.dataType)

		// Check INFORMATION_SCHEMA.ST_GEOMETRY_COLUMNS for SRS_ID and GEOMETRY_TYPE_NAME
		infoQuery := `
			SELECT SRS_ID, GEOMETRY_TYPE_NAME 
			FROM INFORMATION_SCHEMA.ST_GEOMETRY_COLUMNS 
			WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND COLUMN_NAME = ?
		`
		var srsID sql.NullInt64
		var gTypeName sql.NullString
		if err := a.db.QueryRow(infoQuery, rl.schema, rl.table, rl.col).Scan(&srsID, &gTypeName); err == nil {
			if srsID.Valid {
				srid = int(srsID.Int64)
			}
			if gTypeName.Valid && gTypeName.String != "" {
				geomType = strings.ToUpper(gTypeName.String)
			}
		}

		// Sample actual rows to determine accurate SRID, geometry type, and layer bounds
		var customBounds *Bounds
		sampleQuery := fmt.Sprintf("SELECT COALESCE(ST_SRID(`%s`), 0), COALESCE(ST_GeometryType(`%s`), ''), ST_AsBinary(`%s`) FROM `%s`.`%s` WHERE `%s` IS NOT NULL LIMIT 25",
			rl.col, rl.col, rl.col, rl.schema, rl.table, rl.col)
		if sRows, sErr := a.db.Query(sampleQuery); sErr == nil {
			var bMinX, bMinY, bMaxX, bMaxY float64
			hasCoords := false
			for sRows.Next() {
				var rSRID sql.NullInt64
				var rType sql.NullString
				var rGeomWKB []byte
				if scanErr := sRows.Scan(&rSRID, &rType, &rGeomWKB); scanErr == nil {
					if rSRID.Valid && rSRID.Int64 >= 0 {
						srid = int(rSRID.Int64)
					}
					if rType.Valid && rType.String != "" {
						geomType = strings.ToUpper(rType.String)
					}
					if len(rGeomWKB) > 0 {
						parsed, pErr := wkb.Unmarshal(rGeomWKB)
						if pErr != nil && len(rGeomWKB) > 4 {
							parsed, pErr = wkb.Unmarshal(rGeomWKB[4:])
						}
						if pErr == nil && parsed != nil {
							b := parsed.Bound()
							xMin, yMin, xMax, yMax := b.Min.X(), b.Min.Y(), b.Max.X(), b.Max.Y()
							// Check if coordinates need axis swapping (Lat, Lon)
							if (math.Abs(xMin) <= 45.0 && math.Abs(yMin) >= 55.0) || (math.Abs(xMin) <= 90.0 && math.Abs(yMin) > 90.0) {
								xMin, yMin = yMin, xMin
								xMax, yMax = yMax, xMax
							}
							if !hasCoords {
								bMinX, bMinY, bMaxX, bMaxY = xMin, yMin, xMax, yMax
								hasCoords = true
							} else {
								if xMin < bMinX {
									bMinX = xMin
								}
								if yMin < bMinY {
									bMinY = yMin
								}
								if xMax > bMaxX {
									bMaxX = xMax
								}
								if yMax > bMaxY {
									bMaxY = yMax
								}
							}
						}
					}
				}
			}
			sRows.Close()

			if hasCoords && (bMinX != bMaxX || bMinY != bMaxY) {
				customBounds = &Bounds{
					SRID: 4326,
					Xmin: bMinX - 0.02,
					Ymin: bMinY - 0.02,
					Xmax: bMaxX + 0.02,
					Ymax: bMaxY + 0.02,
				}
			}
		}

		// Query table comment safely via parameter binding (avoids collation mismatch)
		var tblComment sql.NullString
		_ = a.db.QueryRow("SELECT TABLE_COMMENT FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", rl.schema, rl.table).Scan(&tblComment)
		if tblComment.Valid {
			rl.description = tblComment.String
		}

		// Discover primary key ID column
		idColumn := ""
		pkQuery := `
			SELECT COLUMN_NAME 
			FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE 
			WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND CONSTRAINT_NAME = 'PRIMARY'
			ORDER BY ORDINAL_POSITION LIMIT 1
		`
		var pkName sql.NullString
		if err := a.db.QueryRow(pkQuery, rl.schema, rl.table).Scan(&pkName); err == nil && pkName.Valid {
			idColumn = pkName.String
		}
		if idColumn == "" {
			cRows, cErr := a.db.Query(fmt.Sprintf("SHOW COLUMNS FROM `%s`.`%s`", rl.schema, rl.table))
			if cErr == nil {
				for cRows.Next() {
					var field, colType, null, key string
					var defVal, extra sql.NullString
					if scanErr := cRows.Scan(&field, &colType, &null, &key, &defVal, &extra); scanErr == nil {
						if key == "PRI" && idColumn == "" {
							idColumn = field
						}
					}
				}
				cRows.Close()
			}
		}

		// Discover attribute properties
		properties := make(map[string]Property)
		propQuery := `
			SELECT COLUMN_NAME, DATA_TYPE, COALESCE(COLUMN_COMMENT, '') AS col_desc
			FROM INFORMATION_SCHEMA.COLUMNS
			WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
			  AND LOWER(DATA_TYPE) NOT IN ('geometry', 'point', 'linestring', 'polygon', 'multipoint', 'multilinestring', 'multipolygon', 'geometrycollection')
			ORDER BY ORDINAL_POSITION
		`
		propRows, err := a.db.Query(propQuery, rl.schema, rl.table)
		if err == nil {
			order := 0
			for propRows.Next() {
				var pName, pType, pDesc string
				if err := propRows.Scan(&pName, &pType, &pDesc); err == nil {
					properties[pName] = Property{
						Name:        pName,
						Type:        pType,
						Description: pDesc,
						Order:       order,
					}
					order++
				}
			}
			propRows.Close()
		}
		if len(properties) == 0 {
			cRows, cErr := a.db.Query(fmt.Sprintf("SHOW COLUMNS FROM `%s`.`%s`", rl.schema, rl.table))
			if cErr == nil {
				order := 0
				for cRows.Next() {
					var field, colType, null, key string
					var defVal, extra sql.NullString
					if scanErr := cRows.Scan(&field, &colType, &null, &key, &defVal, &extra); scanErr == nil {
						cTypeLower := strings.ToLower(colType)
						if !strings.Contains(cTypeLower, "geometry") && !strings.Contains(cTypeLower, "point") &&
							!strings.Contains(cTypeLower, "linestring") && !strings.Contains(cTypeLower, "polygon") {
							properties[field] = Property{
								Name:  field,
								Type:  colType,
								Order: order,
							}
							order++
						}
					}
				}
				cRows.Close()
			}
		}

		id := fmt.Sprintf("%s.%s", rl.schema, rl.table)
		normGeomType := NormalizeGeometryType(geomType)
		if normGeomType == "" {
			normGeomType = strings.ToUpper(geomType)
		}
		lyr := &MySQLLayer{
			ID:             id,
			Schema:         rl.schema,
			Table:          rl.table,
			Description:    rl.description,
			GeometryColumn: rl.col,
			GeometryType:   normGeomType,
			IDColumn:       idColumn,
			SRID:           srid,
			Properties:     properties,
			ServerBounds:   a.serverBounds,
			CustomBounds:   customBounds,
			AxisOrder:      a.detectAxisOrder(rl.schema, rl.table, rl.col, srid),
		}
		layers[id] = lyr
		if _, exists := layers[rl.table]; !exists {
			layers[rl.table] = lyr
		}
		log.Infof("[MySQL] Loaded layer: %s (Type: %s, SRID: %d, IDCol: %s, axis: %s)", id, normGeomType, srid, idColumn, lyr.AxisOrder)
	}

	a.mu.Lock()
	a.layers = layers
	a.mu.Unlock()
	return nil
}

func (a *MySQLAdapter) GetLayers() ([]Layer, error) {
	a.mu.RLock()
	if len(a.layers) == 0 {
		a.mu.RUnlock()
		if err := a.refreshLayers(); err != nil {
			log.Warnf("[MySQL] refreshLayers retry failed: %v", err)
		}
		a.mu.RLock()
	}
	defer a.mu.RUnlock()

	var list []Layer
	seen := make(map[string]bool)
	for _, l := range a.layers {
		if !seen[l.ID] {
			seen[l.ID] = true
			list = append(list, l)
		}
	}
	return list, nil
}

func (a *MySQLAdapter) GetLayer(id string) (Layer, error) {
	a.mu.RLock()
	if len(a.layers) == 0 {
		a.mu.RUnlock()
		if err := a.refreshLayers(); err != nil {
			log.Warnf("[MySQL] refreshLayers retry failed: %v", err)
		}
		a.mu.RLock()
	}
	defer a.mu.RUnlock()

	l, ok := a.layers[id]
	if ok {
		return l, nil
	}
	for _, lyr := range a.layers {
		if lyr.Table == id || lyr.ID == id || fmt.Sprintf("%s.%s", lyr.Schema, lyr.Table) == id ||
			strings.HasSuffix(id, "."+lyr.ID) || strings.HasSuffix(id, "."+lyr.Table) ||
			id == a.id+"."+lyr.ID || id == a.id+"."+lyr.Table {
			return lyr, nil
		}
	}
	return nil, fmt.Errorf("layer not found: %s", id)
}

func (a *MySQLAdapter) GetTile(ctx context.Context, layerID string, tile Tile, opt TileOptions) ([]byte, error) {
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

	// Calculate tile bounds in server bounds CRS (Web Mercator EPSG:3857)
	tileBounds := CalculateTileBounds(tile, a.serverBounds)

	// Expand the bounding box slightly for the buffer query
	expandFactor := tileBounds.width() * float64(buffer) / float64(resolution)
	queryBounds := tileBounds
	queryBounds.Xmin -= expandFactor
	queryBounds.Ymin -= expandFactor
	queryBounds.Xmax += expandFactor
	queryBounds.Ymax += expandFactor

	// Format bounding box geometry
	var lonMin, lonMax, latMin, latMax float64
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

	bboxWKT_LongLat := fmt.Sprintf("POLYGON((%f %f, %f %f, %f %f, %f %f, %f %f))",
		lonMin, latMin, lonMax, latMin, lonMax, latMax, lonMin, latMax, lonMin, latMin)
	bboxWKT_LatLong := fmt.Sprintf("POLYGON((%f %f, %f %f, %f %f, %f %f, %f %f))",
		latMin, lonMin, latMin, lonMax, latMax, lonMax, latMax, lonMin, latMin, lonMin)

	// Build selected columns
	var cols []string
	hasIDCol := false
	if opt.IncludeID && idCol != "" {
		cols = append(cols, fmt.Sprintf("`%s`", idCol))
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
			cols = append(cols, fmt.Sprintf("`%s` AS `%s`", prop, prop))
		}
	}

	baseCols := append([]string{}, cols...) // attribute columns, used by the indexed plan
	if opt.IncludeGeometry {
		cols = append(cols, fmt.Sprintf("ST_AsBinary(`%s`) AS `_geom`", geomCol))
	}
	if len(cols) == 0 {
		cols = append(cols, "1 AS `_dummy`")
	}

	effectiveLimit := CalculateAdaptiveLimit(tile.Zoom, opt.Limit)
	limitOffsetClause := ""
	if effectiveLimit > 0 {
		limitOffsetClause = fmt.Sprintf("LIMIT %d", effectiveLimit)
	}
	if opt.Offset > 0 {
		if limitOffsetClause == "" {
			limitOffsetClause = fmt.Sprintf("LIMIT 18446744073709551615 OFFSET %d", opt.Offset)
		} else {
			limitOffsetClause = fmt.Sprintf("%s OFFSET %d", limitOffsetClause, opt.Offset)
		}
	}

	orderClause := ""
	if opt.SortBy != "" {
		sortOrder := "ASC"
		if strings.EqualFold(opt.SortOrder, "DESC") {
			sortOrder = "DESC"
		}
		orderClause = fmt.Sprintf("ORDER BY `%s` %s", opt.SortBy, sortOrder)
	}

	var candidateCols []string
	for k := range lyr.Properties {
		candidateCols = append(candidateCols, k)
	}

	extraWhere := opt.BuildSQLWhereClause("mysql", geomCol, lyr.SRID, candidateCols)
	filterClause := ""
	if extraWhere != "" {
		filterClause = fmt.Sprintf("AND (%s)", extraWhere)
	}

	primarySRID := lyr.SRID
	altSRID := 0
	if primarySRID == 0 {
		altSRID = 4326
	}

	type queryPlan struct {
		sql  string
		args []interface{}
	}

	var plans []queryPlan

	// Plan 1: MBRIntersects using primarySRID with both Long-Lat and Lat-Long envelopes
	plans = append(plans, queryPlan{
		sql: fmt.Sprintf("SELECT %s FROM `%s`.`%s` WHERE `%s` IS NOT NULL AND (MBRIntersects(`%s`, ST_GeomFromText(?, %d)) OR MBRIntersects(`%s`, ST_GeomFromText(?, %d))) %s %s %s",
			strings.Join(cols, ", "), lyr.Schema, lyr.Table, geomCol, geomCol, primarySRID, geomCol, primarySRID, filterClause, orderClause, limitOffsetClause),
		args: []interface{}{bboxWKT_LongLat, bboxWKT_LatLong},
	})

	// Plan 2: In MySQL 8, try axis-order=long-lat if SRID 4326
	if primarySRID == 4326 {
		plans = append(plans, queryPlan{
			sql: fmt.Sprintf("SELECT %s FROM `%s`.`%s` WHERE `%s` IS NOT NULL AND MBRIntersects(`%s`, ST_GeomFromText(?, 4326, 'axis-order=long-lat')) %s %s %s",
				strings.Join(cols, ", "), lyr.Schema, lyr.Table, geomCol, geomCol, filterClause, orderClause, limitOffsetClause),
			args: []interface{}{bboxWKT_LongLat},
		})
	}

	// Plan 3: MBRIntersects with altSRID (handles case where row SRID differs from column default)
	plans = append(plans, queryPlan{
		sql: fmt.Sprintf("SELECT %s FROM `%s`.`%s` WHERE `%s` IS NOT NULL AND (MBRIntersects(`%s`, ST_GeomFromText(?, %d)) OR MBRIntersects(`%s`, ST_GeomFromText(?, %d))) %s %s %s",
			strings.Join(cols, ", "), lyr.Schema, lyr.Table, geomCol, geomCol, altSRID, geomCol, altSRID, filterClause, orderClause, limitOffsetClause),
		args: []interface{}{bboxWKT_LongLat, bboxWKT_LatLong},
	})

	// Plan 4: Try ST_Intersects with primarySRID
	plans = append(plans, queryPlan{
		sql: fmt.Sprintf("SELECT %s FROM `%s`.`%s` WHERE `%s` IS NOT NULL AND (ST_Intersects(`%s`, ST_GeomFromText(?, %d)) OR ST_Intersects(`%s`, ST_GeomFromText(?, %d))) %s %s %s",
			strings.Join(cols, ", "), lyr.Schema, lyr.Table, geomCol, geomCol, primarySRID, geomCol, primarySRID, filterClause, orderClause, limitOffsetClause),
		args: []interface{}{bboxWKT_LongLat, bboxWKT_LatLong},
	})

	// Plan 5: Safe fallback: query features directly and let TileProcessor clip them in Go
	plans = append(plans, queryPlan{
		sql: fmt.Sprintf("SELECT %s FROM `%s`.`%s` WHERE `%s` IS NOT NULL %s %s %s",
			strings.Join(cols, ", "), lyr.Schema, lyr.Table, geomCol, filterClause, orderClause, limitOffsetClause),
		args: []interface{}{},
	})

	var rows *sql.Rows
	var qErr error
	stageStart := time.Now()

	// Preferred: index-friendly query (see buildIndexedPlan). The plans above
	// remain as the compatibility chain if it fails (e.g. older servers, rows
	// whose SRID differs from the column's).
	var indexed *mysqlIndexedPlan
	if opt.IncludeGeometry {
		indexed = a.buildIndexedPlan(lyr, geomCol, baseCols, lonMin, latMin, lonMax, latMax, queryBounds,
			filterClause, orderClause, effectiveLimit, opt.Offset)
	}
	if indexed != nil {
		rows, qErr = a.db.QueryContext(ctx, indexed.sql, indexed.args...)
		if qErr != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("failed to execute mysql tile query for %s: %w", layerID, qErr)
			}
			logPlanFallback(layerID, qErr)
			indexed = nil
		}
	}

	if indexed == nil {
		for _, p := range plans {
			if len(p.args) == 0 {
				rows, qErr = a.db.QueryContext(ctx, p.sql)
			} else {
				rows, qErr = a.db.QueryContext(ctx, p.sql, p.args...)
			}
			if qErr == nil {
				break
			}
		}
	}

	if qErr != nil || rows == nil {
		return nil, fmt.Errorf("failed to execute mysql tile query for %s: %w", layerID, qErr)
	}
	defer rows.Close()

	stageStart = observeStage("mysql", "query", stageStart)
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
		swapAxes := false

		for i, colName := range colsInfo {
			val := values[i]
			if val == nil {
				continue
			}

			if colName == "_swap" {
				switch v := val.(type) {
				case int64:
					swapAxes = v == 1
				case []byte:
					swapAxes = string(v) == "1"
				}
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
				if colName == lyr.IDColumn {
					featID = val
				}
				switch v := val.(type) {
				case []byte:
					propertiesMap[colName] = string(v)
				default:
					propertiesMap[colName] = v
				}
			}
		}

		if len(geomWKB) > 0 {
			var parsedGeom orb.Geometry
			var err error
			parsedGeom, err = wkb.Unmarshal(geomWKB)
			if err != nil && len(geomWKB) > 4 {
				parsedGeom, err = wkb.Unmarshal(geomWKB[4:])
			}
			if err == nil && parsedGeom != nil {
				var transformed orb.Geometry
				if indexed != nil {
					// Axis order is known from the query: no guessing.
					transformed = projectKnownAxes(parsedGeom, indexed.mercator, swapAxes, tileBounds, resolution)
				} else {
					projSrid := lyr.SRID
					if projSrid == 0 {
						projSrid = 4326
					}
					transformed = projectGeometry(parsedGeom, projSrid, tileBounds, resolution)
				}
				if transformed != nil {
					var sanitizedID interface{}
					if featID != nil {
						switch v := featID.(type) {
						case int64:
							if v >= 0 {
								sanitizedID = uint64(v)
							}
						case int:
							if v >= 0 {
								sanitizedID = uint64(v)
							}
						case uint64:
							sanitizedID = v
						case []byte:
							if n, pErr := strconv.ParseUint(string(v), 10, 64); pErr == nil {
								sanitizedID = n
							}
						case string:
							if n, pErr := strconv.ParseUint(v, 10, 64); pErr == nil {
								sanitizedID = n
							}
						}
					}
					var added bool
					if sanitizedID != nil {
						added = tp.AddFeatureWithID(sanitizedID, transformed, propertiesMap)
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
	stageStart = observeStage("mysql", "process", stageStart)
	encoded, encErr := tp.EncodeLayers(MVTLayerNames(
		lyr.Table,
		a.id+"."+lyr.ID,
		a.id+"."+lyr.Table,
		lyr.ID,
		fmt.Sprintf("%s.%s", lyr.Schema, lyr.Table),
		"default",
	)...)
	observeStage("mysql", "encode", stageStart)
	FeatureObserver("mysql", len(tp.Features))
	return encoded, encErr
}

// PoolStats reports database/sql pool statistics.
func (a *MySQLAdapter) PoolStats() PoolStats {
	st := a.db.Stats()
	return PoolStats{
		Open: st.OpenConnections, InUse: st.InUse, Idle: st.Idle, Max: st.MaxOpenConnections,
		WaitCount: st.WaitCount, WaitDuration: st.WaitDuration,
	}
}
