package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgconn"
	"github.com/jackc/pgtype"
	"github.com/jackc/pgx/v4/pgxpool"
	log "github.com/sirupsen/logrus"
)

type PostgreSQLAdapter struct {
	id             string
	connectionConn string
	pool           *pgxpool.Pool
	postgisVersion int
	layers         map[string]*PostgresLayer
	mu             sync.RWMutex
	serverBounds   Bounds
}

type PostgresLayer struct {
	ID             string
	Schema         string
	Table          string
	Description    string
	GeometryColumn string
	GeometryType   string
	IDColumn       string
	SRID           int
	Properties     map[string]Property
	IsFunction     bool
	Arguments      map[string]FunctionArgument
	ServerBounds   Bounds
}

func (l *PostgresLayer) GetID() string             { return l.ID }
func (l *PostgresLayer) GetName() string           { return l.Table }
func (l *PostgresLayer) GetTable() string          { return l.Table }
func (l *PostgresLayer) GetSchema() string         { return l.Schema }
func (l *PostgresLayer) GetGeometryColumn() string { return l.GeometryColumn }
func (l *PostgresLayer) GetGeometryType() string   { return l.GeometryType }
func (l *PostgresLayer) GetSRID() int              { return l.SRID }
func (l *PostgresLayer) GetProperties() map[string]Property {
	return l.Properties
}
func (l *PostgresLayer) GetDescription() string { return l.Description }

func (l *PostgresLayer) GetBounds() (Bounds, error) {
	return l.ServerBounds, nil
}

func (l *PostgresLayer) GetType() string {
	if l.IsFunction {
		return "function"
	}
	return "table"
}

func (l *PostgresLayer) GetArguments() map[string]FunctionArgument {
	return l.Arguments
}

func NewPostgreSQLAdapter(id string, connection string, serverBounds Bounds) (*PostgreSQLAdapter, error) {
	config, err := pgxpool.ParseConfig(connection)
	if err != nil {
		return nil, fmt.Errorf("failed to parse postgres connection string: %w", err)
	}

	config.MaxConnLifetime = 1 * time.Hour
	config.MaxConnIdleTime = 5 * time.Minute
	config.HealthCheckPeriod = 30 * time.Second
	config.MaxConns = int32(MaxOpenConns)
	if MinConns > 0 && MinConns <= MaxOpenConns {
		config.MinConns = int32(MinConns)
	}
	if ConnectTimeout > 0 {
		config.ConnConfig.ConnectTimeout = ConnectTimeout
	}

	pool, err := pgxpool.ConnectConfig(context.Background(), config)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to postgres: %w", err)
	}

	adapter := &PostgreSQLAdapter{
		id:             id,
		connectionConn: connection,
		pool:           pool,
		layers:         make(map[string]*PostgresLayer),
		serverBounds:   serverBounds,
	}

	if err := adapter.loadVersions(); err != nil {
		log.Warnf("failed to load postgis version: %v", err)
	}

	if err := adapter.refreshLayers(); err != nil {
		return nil, fmt.Errorf("failed to load layers: %w", err)
	}

	return adapter, nil
}

func (a *PostgreSQLAdapter) ID() string   { return a.id }
func (a *PostgreSQLAdapter) Type() string { return "postgres" }
func (a *PostgreSQLAdapter) Close() error {
	if a.pool != nil {
		a.pool.Close()
	}
	return nil
}

func (a *PostgreSQLAdapter) RefreshLayers() error {
	return a.refreshLayers()
}

func (a *PostgreSQLAdapter) Ping(ctx context.Context) error {
	if a == nil || a.pool == nil {
		return errors.New("postgres connection pool is not initialized")
	}
	return a.pool.Ping(ctx)
}

func (a *PostgreSQLAdapter) loadVersions() error {
	var verStr string
	err := a.pool.QueryRow(context.Background(), "SELECT postgis_full_version()").Scan(&verStr)
	if err != nil {
		return err
	}

	re := regexp.MustCompile(`([A-Z]+)="(.+?)"`)
	vers := make(map[string]string)
	for _, mtch := range re.FindAllStringSubmatch(verStr, -1) {
		vers[mtch[1]] = mtch[2]
	}

	pgisVer, ok := vers["POSTGIS"]
	if !ok {
		return errors.New("POSTGIS key missing from postgis_full_version")
	}

	pgisMajMinPat := strings.Split(strings.Split(pgisVer, " ")[0], ".")
	if len(pgisMajMinPat) >= 3 {
		pgisMaj, _ := strconv.Atoi(pgisMajMinPat[0])
		pgisMin, _ := strconv.Atoi(pgisMajMinPat[1])
		pgisPat, _ := strconv.Atoi(pgisMajMinPat[2])
		a.postgisVersion = 1000000*pgisMaj + 1000*pgisMin + pgisPat
	}
	return nil
}

func (a *PostgreSQLAdapter) refreshLayers() error {
	tableLayers, err := a.getTableLayers()
	if err != nil {
		return err
	}

	funcLayers, err := a.getFunctionLayers()
	if err != nil {
		return err
	}

	a.mu.Lock()
	a.layers = make(map[string]*PostgresLayer)
	for _, l := range tableLayers {
		l.ServerBounds = a.serverBounds
		if a.pool != nil && l.Schema != "" && l.Table != "" && l.GeometryColumn != "" {
			var boxStr sql.NullString
			extentQuery := fmt.Sprintf(`SELECT ST_EstimatedExtent('%s', '%s', '%s')`,
				strings.ReplaceAll(l.Schema, "'", "''"),
				strings.ReplaceAll(l.Table, "'", "''"),
				strings.ReplaceAll(l.GeometryColumn, "'", "''"))
			if err := a.pool.QueryRow(context.Background(), extentQuery).Scan(&boxStr); err == nil && boxStr.Valid && boxStr.String != "" {
				var xmin, ymin, xmax, ymax float64
				if n, _ := fmt.Sscanf(boxStr.String, "BOX(%f %f,%f %f)", &xmin, &ymin, &xmax, &ymax); n == 4 {
					srid := l.SRID
					if srid == 0 {
						srid = 4326
					}
					l.ServerBounds = Bounds{SRID: srid, Xmin: xmin, Ymin: ymin, Xmax: xmax, Ymax: ymax}
				}
			}
		}
		a.layers[l.ID] = l
	}
	for _, l := range funcLayers {
		l.ServerBounds = a.serverBounds
		a.layers[l.ID] = l
	}
	a.mu.Unlock()
	return nil
}

func (a *PostgreSQLAdapter) getTableLayers() ([]*PostgresLayer, error) {
	layerSQL := `
	SELECT
		Format('%s.%s', n.nspname, c.relname) AS id,
		n.nspname AS schema,
		c.relname AS table,
		coalesce(d.description, '') AS description,
		a.attname AS geometry_column,
		coalesce(nullif(postgis_typmod_srid(a.atttypmod), 0), 4326) AS srid,
		rtrim(postgis_typmod_type(a.atttypmod), 'ZM') AS geometry_type,
		coalesce(case when it.typname is not null then ia.attname else null end, '') AS id_column,
		(
			SELECT array_agg(ARRAY[sa.attname, st.typname, coalesce(da.description,''), sa.attnum::text]::text[] ORDER BY sa.attnum)
			FROM pg_attribute sa
			JOIN pg_type st ON sa.atttypid = st.oid
			LEFT JOIN pg_description da ON (c.oid = da.objoid and sa.attnum = da.objsubid)
			WHERE sa.attrelid = c.oid
			AND sa.attnum > 0
			AND NOT sa.attisdropped
			AND st.typname NOT IN ('geometry', 'geography')
		) AS props
	FROM pg_class c
	JOIN pg_namespace n ON (c.relnamespace = n.oid)
	JOIN pg_attribute a ON (a.attrelid = c.oid)
	JOIN pg_type t ON (a.atttypid = t.oid)
	LEFT JOIN pg_description d ON (c.oid = d.objoid and d.objsubid = 0)
	LEFT JOIN pg_index i ON (c.oid = i.indrelid AND i.indisprimary AND i.indnatts = 1)
	LEFT JOIN pg_attribute ia ON (ia.attrelid = i.indexrelid)
	LEFT JOIN pg_type it ON (ia.atttypid = it.oid AND it.typname in ('int2', 'int4', 'int8'))
	WHERE c.relkind IN ('r', 'v', 'm', 'p', 'f')
		AND t.typname = 'geometry'
		AND has_table_privilege(c.oid, 'select')
		AND has_schema_privilege(n.oid, 'usage')
	ORDER BY 1
	`

	rows, err := a.pool.Query(context.Background(), layerSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var layers []*PostgresLayer
	for rows.Next() {
		var (
			id, schema, table, description, geometryColumn string
			srid                                           int
			geometryType, idColumn                         string
			atts                                           pgtype.TextArray
		)

		err := rows.Scan(&id, &schema, &table, &description, &geometryColumn, &srid, &geometryType, &idColumn, &atts)
		if err != nil {
			return nil, err
		}

		properties := make(map[string]Property)
		if atts.Status == pgtype.Present {
			arrLen := atts.Dimensions[0].Length
			arrStart := atts.Dimensions[0].LowerBound - 1
			elmLen := atts.Dimensions[1].Length
			for i := arrStart; i < arrLen; i++ {
				pos := i * elmLen
				elmID := atts.Elements[pos].String
				elm := Property{
					Name:        elmID,
					Type:        atts.Elements[pos+1].String,
					Description: atts.Elements[pos+2].String,
				}
				elm.Order, _ = strconv.Atoi(atts.Elements[pos+3].String)
				properties[elmID] = elm
			}
		}

		layers = append(layers, &PostgresLayer{
			ID:             id,
			Schema:         schema,
			Table:          table,
			Description:    description,
			GeometryColumn: geometryColumn,
			GeometryType:   geometryType,
			IDColumn:       idColumn,
			SRID:           srid,
			Properties:     properties,
			IsFunction:     false,
		})
	}
	return layers, nil
}

func (a *PostgreSQLAdapter) getFunctionLayers() ([]*PostgresLayer, error) {
	layerSQL := `
		SELECT
			Format('%s.%s', n.nspname, p.proname) AS id,
			n.nspname AS nspname,
			p.proname AS proname,
			coalesce(d.description, '') AS description,
			coalesce(p.proargnames, ARRAY[]::text[]) AS argnames,
			coalesce(string_to_array(oidvectortypes(p.proargtypes),', '), ARRAY[]::text[]) AS argtypes,
			coalesce(string_to_array(regexp_replace(pg_get_expr(p.proargdefaults, 0::Oid), '''([a-zA-Z0-9_\-\.]+)''::[a-z1-9]+', '\1'),', ', 'g'), ARRAY[]::text[]) AS argdefaults
		FROM pg_proc p
		JOIN pg_namespace n ON (p.pronamespace = n.oid)
		LEFT JOIN pg_description d ON (p.oid = d.objoid)
		WHERE p.proargtypes[0:2] = ARRAY[23::oid, 23::oid, 23::oid]
		AND p.proargnames[1:3] = ARRAY['z'::text, 'x'::text, 'y'::text]
		AND prorettype = 17
		AND has_schema_privilege(n.oid, 'usage')
		AND has_function_privilege(Format('%s.%s(%s)', quote_ident(n.nspname), quote_ident(p.proname), oidvectortypes(proargtypes)), 'execute')
		ORDER BY 1
	`

	rows, err := a.pool.Query(context.Background(), layerSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var layers []*PostgresLayer
	for rows.Next() {
		var (
			id, schema, function, description string
			argnames, argtypes, argdefaults   []string
		)

		err := rows.Scan(&id, &schema, &function, &description, &argnames, &argtypes, &argdefaults)
		if err != nil {
			return nil, err
		}

		args := make(map[string]FunctionArgument)
		arglen := len(argnames)
		defstart := arglen - len(argdefaults)
		for i := 3; i < arglen; i++ {
			argdef := ""
			if i-defstart >= 0 {
				argdef = argdefaults[i-defstart]
			}
			args[argnames[i]] = FunctionArgument{
				Order:   i - 3,
				Name:    argnames[i],
				Type:    argtypes[i],
				Default: argdef,
			}
		}

		layers = append(layers, &PostgresLayer{
			ID:          id,
			Schema:      schema,
			Table:       function,
			Description: description,
			IsFunction:  true,
			Arguments:   args,
		})
	}
	return layers, nil
}

func (a *PostgreSQLAdapter) GetLayers() ([]Layer, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()

	var list []Layer
	for _, l := range a.layers {
		list = append(list, l)
	}
	return list, nil
}

func (a *PostgreSQLAdapter) GetLayer(id string) (Layer, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()

	l, ok := a.layers[id]
	if !ok {
		for _, lyr := range a.layers {
			if lyr.Table == id {
				return lyr, nil
			}
		}
		return nil, fmt.Errorf("layer not found: %s", id)
	}
	return l, nil
}

func (a *PostgreSQLAdapter) GetTile(ctx context.Context, layerID string, tile Tile, opt TileOptions) ([]byte, error) {
	a.mu.RLock()
	lyr, ok := a.layers[layerID]
	if !ok {
		for _, l := range a.layers {
			if l.Table == layerID {
				lyr = l
				ok = true
				break
			}
		}
	}
	a.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("layer not found: %s", layerID)
	}

	if lyr.IsFunction {
		// Invoke Function Layer using fast execution
		keys := []string{"x => $1", "y => $2", "z => $3"}
		vals := []interface{}{tile.X, tile.Y, tile.Zoom}
		i := 4
		for k, v := range opt.FuncArgs {
			if arg, ok := lyr.Arguments[k]; ok {
				keys = append(keys, fmt.Sprintf("%s => $%d", arg.Name, i))
				vals = append(vals, v)
				i++
			}
		}
		sql := fmt.Sprintf("SELECT \"%s\".\"%s\"(%s)", lyr.Schema, lyr.Table, strings.Join(keys, ", "))
		var mvt []byte
		err := a.pool.QueryRow(ctx, sql, vals...).Scan(&mvt)
		if err != nil {
			return nil, err
		}
		return mvt, nil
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

	tileSrid := 3857
	if opt.OutputSRID > 0 {
		tileSrid = opt.OutputSRID
	}

	doClip := true
	if opt.Clip != nil {
		doClip = *opt.Clip
	}

	// Build selection list
	var selectCols []string
	if opt.IncludeGeometry {
		geomExpr := fmt.Sprintf(`ST_Force2D(t."%s")`, geomCol)
		if opt.Centroid {
			geomExpr = fmt.Sprintf(`ST_Centroid(%s)`, geomExpr)
		}
		if opt.Tolerance > 0 {
			geomExpr = fmt.Sprintf(`ST_Simplify(%s, %f)`, geomExpr, opt.Tolerance)
		} else if opt.Simplify != nil && *opt.Simplify {
			geomExpr = fmt.Sprintf(`ST_Simplify(%s, %f)`, geomExpr, CalculateSRSTolerance(tile.Zoom, resolution, lyr.SRID, 0, 0, 0))
		}

		selectCols = append(selectCols, fmt.Sprintf(`ST_AsMVTGeom(
			ST_Transform(%s, %d),
			ST_TileEnvelope($1::int, $2::int, $3::int),
			%d,
			%d,
			%t
		) AS "%s"`, geomExpr, tileSrid, resolution, buffer, doClip, geomCol))
	}

	if opt.IncludeID && idCol != "" {
		selectCols = append(selectCols, fmt.Sprintf(`t."%s"`, idCol))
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
		if _, ok := lyr.Properties[prop]; ok && prop != idCol && prop != geomCol {
			if renameTo, ok := opt.Rename[prop]; ok && renameTo != "" {
				selectCols = append(selectCols, fmt.Sprintf(`t."%s" AS "%s"`, prop, renameTo))
			} else {
				selectCols = append(selectCols, fmt.Sprintf(`t."%s"`, prop))
			}
		}
	}

	if len(selectCols) == 0 {
		selectCols = append(selectCols, "1 AS _dummy")
	}
	selectList := strings.Join(selectCols, ", ")

	// Canonical layer name = table (advertised source_layer); the layer ID is
	// only used as a second, alias copy when MVTLayerAliases is enabled.
	mvtName := lyr.ID
	if !MVTLayerAliases && lyr.Table != "" {
		mvtName = lyr.Table
	}
	mvtParams := fmt.Sprintf("'%s', %d", mvtName, resolution)
	if geomCol != "" {
		mvtParams += fmt.Sprintf(", '%s'", geomCol)
	}
	if a.postgisVersion >= 3000000 && idCol != "" {
		mvtParams += fmt.Sprintf(", '%s'", idCol)
	}

	effectiveLimit := CalculateAdaptiveLimit(tile.Zoom, opt.Limit)
	limitOffsetClause := ""
	if effectiveLimit > 0 {
		limitOffsetClause = fmt.Sprintf("LIMIT %d", effectiveLimit)
	}
	if opt.Offset > 0 {
		if limitOffsetClause == "" {
			limitOffsetClause = fmt.Sprintf("LIMIT ALL OFFSET %d", opt.Offset)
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
		orderClause = fmt.Sprintf(`ORDER BY t."%s" %s`, opt.SortBy, sortOrder)
	}

	lyrSRID := lyr.SRID
	if lyrSRID <= 0 {
		lyrSRID = 4326
	}

	// z/x/y are bind parameters ($1..$3): the SQL text is then identical for
	// every tile of a layer, so pgx prepares it once and reuses the plan.
	// Inlining them made each tile a new statement (parse + plan + later
	// DEALLOCATE from pgx's statement cache) - ~2.4 transactions per tile.
	//
	// The query area is the tile plus its buffer (margin = buffer/extent),
	// matching what ST_AsMVTGeom keeps; features in the buffer zone were
	// previously never fetched, so symbols were cut off at tile edges.
	margin := float64(buffer) / float64(resolution)
	envelope := `ST_TileEnvelope($1::int, $2::int, $3::int)`
	if margin > 0 {
		if a.postgisVersion >= 3001000 {
			envelope = fmt.Sprintf(`ST_TileEnvelope($1::int, $2::int, $3::int, margin => %g)`, margin)
		} else {
			envelope = fmt.Sprintf(`ST_Expand(ST_TileEnvelope($1::int, $2::int, $3::int), (ST_XMax(ST_TileEnvelope($1::int, $2::int, $3::int)) - ST_XMin(ST_TileEnvelope($1::int, $2::int, $3::int))) * %g)`, margin)
		}
	}
	if lyrSRID != 3857 {
		envelope = fmt.Sprintf(`ST_Transform(%s, %d)`, envelope, lyrSRID)
	}

	// With clipping on (the default) the index-only bounding-box test is
	// enough: ST_AsMVTGeom clips to the same tile+buffer area and returns NULL
	// for anything outside it, and those rows are dropped in the outer query.
	// Without clipping, the exact ST_Intersects test decides membership.
	bboxOnly := doClip && opt.IncludeGeometry
	var tileIntersects, outerWhere string
	if bboxOnly {
		tileIntersects = fmt.Sprintf(`t."%s" && %s`, geomCol, envelope)
		outerWhere = fmt.Sprintf(`WHERE mvtgeom."%s" IS NOT NULL`, geomCol)
	} else {
		tileIntersects = fmt.Sprintf(`ST_Intersects(t."%s", %s)`, geomCol, envelope)
	}

	var candidateCols []string
	for k := range lyr.Properties {
		candidateCols = append(candidateCols, k)
	}

	extraWhere := opt.BuildSQLWhereClause("postgres", geomCol, lyrSRID, candidateCols)
	whereClause := tileIntersects
	if extraWhere != "" {
		whereClause = fmt.Sprintf("%s AND (%s)", tileIntersects, extraWhere)
	}

	// Build ST_TileEnvelope query.
	// By default the tile carries one layer named after the table (the
	// source_layer advertised in /index.json). With MVTLayerAliases enabled it
	// also carries a full copy under the layer ID, as before.
	var sql string
	if MVTLayerAliases && lyr.Table != "" && lyr.Table != lyr.ID {
		mvtParamsTable := fmt.Sprintf("'%s', %d", lyr.Table, resolution)
		if geomCol != "" {
			mvtParamsTable += fmt.Sprintf(", '%s'", geomCol)
		}
		if a.postgisVersion >= 3000000 && idCol != "" {
			mvtParamsTable += fmt.Sprintf(", '%s'", idCol)
		}

		sql = fmt.Sprintf(`
			SELECT coalesce(ST_AsMVT(mvtgeom, %s), ''::bytea) || coalesce(ST_AsMVT(mvtgeom, %s), ''::bytea) FROM (
				SELECT %s
				FROM "%s"."%s" t
				WHERE %s
				%s
				%s
			) mvtgeom
			%s
		`, mvtParams, mvtParamsTable, selectList, lyr.Schema, lyr.Table, whereClause, orderClause, limitOffsetClause, outerWhere)
	} else {
		sql = fmt.Sprintf(`
			SELECT ST_AsMVT(mvtgeom, %s) FROM (
				SELECT %s
				FROM "%s"."%s" t
				WHERE %s
				%s
				%s
			) mvtgeom
			%s
		`, mvtParams, selectList, lyr.Schema, lyr.Table, whereClause, orderClause, limitOffsetClause, outerWhere)
	}

	var mvt []byte
	stageStart := time.Now()
	err := a.pool.QueryRow(ctx, sql, tile.Zoom, tile.X, tile.Y).Scan(&mvt)
	observeStage("postgres", "query", stageStart) // includes ST_AsMVT encoding
	if err != nil {
		if pgconn.Timeout(err) {
			return nil, fmt.Errorf("database query timeout: %w", err)
		}
		return nil, fmt.Errorf("SQL execution error: %w", err)
	}
	return mvt, nil
}

// PoolStats reports pgxpool statistics. pgxpool has no separate wait-time
// counter: WaitCount counts acquires that found no idle connection, and
// WaitDuration is the total acquire time (dominated by those waits).
func (a *PostgreSQLAdapter) PoolStats() PoolStats {
	st := a.pool.Stat()
	return PoolStats{
		Open: int(st.TotalConns()), InUse: int(st.AcquiredConns()), Idle: int(st.IdleConns()),
		Max: int(st.MaxConns()), WaitCount: st.EmptyAcquireCount(), WaitDuration: st.AcquireDuration(),
	}
}
