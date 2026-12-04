package db

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/geojson"
	log "github.com/sirupsen/logrus"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type MongoDBAdapter struct {
	id           string
	connection   string
	client       *mongo.Client
	db           *mongo.Database
	layers       map[string]*MongoDBLayer
	mu           sync.RWMutex
	serverBounds Bounds
}

type MongoDBLayer struct {
	ID             string
	Schema         string
	Collection     string
	Description    string
	GeometryColumn string
	GeometryType   string
	IDColumn       string
	SRID           int
	Properties     map[string]Property
	ServerBounds   Bounds
}

func (l *MongoDBLayer) GetID() string             { return l.ID }
func (l *MongoDBLayer) GetName() string           { return l.Collection }
func (l *MongoDBLayer) GetTable() string          { return l.Collection }
func (l *MongoDBLayer) GetSchema() string         { return l.Schema }
func (l *MongoDBLayer) GetGeometryColumn() string { return l.GeometryColumn }
func (l *MongoDBLayer) GetGeometryType() string   { return l.GeometryType }
func (l *MongoDBLayer) GetSRID() int              { return 4326 }
func (l *MongoDBLayer) GetProperties() map[string]Property {
	return l.Properties
}
func (l *MongoDBLayer) GetDescription() string {
	if l.Description != "" {
		return l.Description
	}
	return fmt.Sprintf("MongoDB spatial collection %s.%s (geom: %s)", l.Schema, l.Collection, l.GeometryColumn)
}
func (l *MongoDBLayer) GetBounds() (Bounds, error) {
	return l.ServerBounds, nil
}
func (l *MongoDBLayer) GetType() string {
	return "table"
}
func (l *MongoDBLayer) GetArguments() map[string]FunctionArgument {
	return nil
}

func NewMongoDBAdapter(id string, connection string, serverBounds Bounds) (*MongoDBAdapter, error) {
	clientOptions := options.Client().ApplyURI(connection)
	clientOptions.SetMaxPoolSize(uint64(max(16, MaxOpenConns)))
	clientOptions.SetMinPoolSize(uint64(max(0, MinConns)))
	clientOptions.SetMaxConnIdleTime(5 * time.Minute)
	if ConnectTimeout > 0 {
		clientOptions.SetConnectTimeout(ConnectTimeout)
		clientOptions.SetServerSelectionTimeout(ConnectTimeout)
	}
	clientOptions.SetMaxConnIdleTime(30 * time.Minute)

	client, err := mongo.Connect(context.Background(), clientOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to mongodb: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := client.Ping(ctx, nil); err != nil {
		client.Disconnect(context.Background())
		return nil, fmt.Errorf("failed to ping mongodb: %w", err)
	}

	// Retrieve database name from connection string or default to "admin"
	dbName := "admin"
	if u, err := url.Parse(connection); err == nil {
		path := strings.TrimPrefix(u.Path, "/")
		if path != "" {
			dbName = path
		} else {
			authSource := u.Query().Get("authSource")
			if authSource != "" {
				dbName = authSource
			}
		}
	}

	adapter := &MongoDBAdapter{
		id:           id,
		connection:   connection,
		client:       client,
		db:           client.Database(dbName),
		layers:       make(map[string]*MongoDBLayer),
		serverBounds: serverBounds,
	}

	if err := adapter.refreshLayers(); err != nil {
		client.Disconnect(context.Background())
		return nil, fmt.Errorf("failed to refresh mongodb layers: %w", err)
	}

	return adapter, nil
}

func (a *MongoDBAdapter) ID() string   { return a.id }
func (a *MongoDBAdapter) Type() string { return "mongodb" }
func (a *MongoDBAdapter) Close() error {
	if a.client != nil {
		return a.client.Disconnect(context.Background())
	}
	return nil
}

func (a *MongoDBAdapter) RefreshLayers() error {
	return a.refreshLayers()
}

func (a *MongoDBAdapter) Ping(ctx context.Context) error {
	if a == nil || a.client == nil {
		return errors.New("mongodb client is not initialized")
	}
	return a.client.Ping(ctx, nil)
}

func (a *MongoDBAdapter) refreshLayers() error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	collections, err := a.db.ListCollectionNames(ctx, bson.M{})
	if err != nil {
		return err
	}

	layers := make(map[string]*MongoDBLayer)
	dbName := a.db.Name()

	for _, collName := range collections {
		if strings.HasPrefix(collName, "system.") {
			continue
		}

		coll := a.db.Collection(collName)
		geomField := ""

		// Discover indexes to locate 2dsphere or 2d spatial fields
		if cursor, err := coll.Indexes().List(ctx); err == nil {
			var rawIndexes []bson.M
			if err := cursor.All(ctx, &rawIndexes); err == nil {
				for _, idx := range rawIndexes {
					switch keyVal := idx["key"].(type) {
					case bson.M:
						for k, v := range keyVal {
							vStr := fmt.Sprint(v)
							if vStr == "2dsphere" || vStr == "2d" {
								geomField = k
								break
							}
						}
					case bson.D:
						for _, elem := range keyVal {
							vStr := fmt.Sprint(elem.Value)
							if vStr == "2dsphere" || vStr == "2d" {
								geomField = elem.Key
								break
							}
						}
					case map[string]interface{}:
						for k, v := range keyVal {
							vStr := fmt.Sprint(v)
							if vStr == "2dsphere" || vStr == "2d" {
								geomField = k
								break
							}
						}
					}
					if geomField != "" {
						break
					}
				}
			}
		}

		// Inspect sample document to confirm geomField and detect geometry type & properties
		properties := make(map[string]Property)
		geomType := "GEOMETRY"
		layerBounds := a.serverBounds

		var sample bson.M
		err = coll.FindOne(ctx, bson.M{}).Decode(&sample)
		if err == nil {
			// If 2dsphere index wasn't found, search sample document for GeoJSON geometry fields
			if geomField == "" {
				candidateFields := []string{"location", "geometry", "geom", "coordinates", "shape", "geo", "position", "location_coord", "the_geom"}
				for _, cf := range candidateFields {
					if val, ok := sample[cf]; ok {
						if _, pErr := parseMongoDBGeometry(val); pErr == nil {
							geomField = cf
							break
						}
					}
				}
				if geomField == "" {
					for k, val := range sample {
						if k == "_id" {
							continue
						}
						if _, pErr := parseMongoDBGeometry(val); pErr == nil {
							geomField = k
							break
						}
					}
				}
				// Default fallback
				if geomField == "" {
					if _, hasLoc := sample["location"]; hasLoc {
						geomField = "location"
					} else {
						geomField = "geometry"
					}
				}
			}

			// Detect specific geometry type and calculate initial layer bounds from sample
			if gVal, ok := sample[geomField]; ok {
				if parsedGeom, pErr := parseMongoDBGeometry(gVal); pErr == nil && parsedGeom != nil {
					geomType = strings.ToUpper(parsedGeom.GeoJSONType())
					b := parsedGeom.Bound()
					pad := 0.05
					layerBounds = Bounds{
						SRID: 4326,
						Xmin: b.Min.X() - pad,
						Ymin: b.Min.Y() - pad,
						Xmax: b.Max.X() + pad,
						Ymax: b.Max.Y() + pad,
					}
				}
			}

			// Extract properties
			order := 0
			for k, v := range sample {
				if k == "_id" || k == geomField {
					continue
				}
				propType := "string"
				switch v.(type) {
				case int, int32, int64, uint, uint32, uint64:
					propType = "integer"
				case float32, float64, primitive.Decimal128:
					propType = "numeric"
				case bool:
					propType = "boolean"
				case time.Time, primitive.DateTime, primitive.Timestamp:
					propType = "datetime"
				}

				properties[k] = Property{
					Name:  k,
					Type:  propType,
					Order: order,
				}
				order++
			}
		} else {
			if geomField == "" {
				geomField = "geometry"
			}
		}

		id := fmt.Sprintf("%s.%s", dbName, collName)
		normGeomType := NormalizeGeometryType(geomType)
		layers[id] = &MongoDBLayer{
			ID:             id,
			Schema:         dbName,
			Collection:     collName,
			Description:    fmt.Sprintf("MongoDB spatial collection %s.%s", dbName, collName),
			GeometryColumn: geomField,
			GeometryType:   normGeomType,
			IDColumn:       "_id",
			SRID:           4326,
			Properties:     properties,
			ServerBounds:   layerBounds,
		}
		log.Infof("[MongoDB] Loaded layer: %s (Type: %s, GeomField: %s, Props: %d)", id, normGeomType, geomField, len(properties))
	}

	a.mu.Lock()
	a.layers = layers
	a.mu.Unlock()
	return nil
}

func (a *MongoDBAdapter) GetLayers() ([]Layer, error) {
	a.mu.RLock()
	if len(a.layers) == 0 {
		a.mu.RUnlock()
		if err := a.refreshLayers(); err != nil {
			log.Warnf("[MongoDB] refreshLayers retry failed: %v", err)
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

func (a *MongoDBAdapter) GetLayer(id string) (Layer, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()

	l, ok := a.layers[id]
	if ok {
		return l, nil
	}
	for _, lyr := range a.layers {
		if lyr.Collection == id || lyr.ID == id || fmt.Sprintf("%s.%s", lyr.Schema, lyr.Collection) == id {
			return lyr, nil
		}
	}
	return nil, fmt.Errorf("layer not found: %s", id)
}

func (a *MongoDBAdapter) GetTile(ctx context.Context, layerID string, tile Tile, opt TileOptions) ([]byte, error) {
	a.mu.RLock()
	lyr, ok := a.layers[layerID]
	if !ok {
		for _, l := range a.layers {
			if l.Collection == layerID || l.ID == layerID || fmt.Sprintf("%s.%s", l.Schema, l.Collection) == layerID ||
				strings.HasSuffix(layerID, "."+l.ID) || strings.HasSuffix(layerID, "."+l.Collection) ||
				layerID == a.id+"."+l.ID || layerID == a.id+"."+l.Collection {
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
				if l.Collection == layerID || l.ID == layerID || fmt.Sprintf("%s.%s", l.Schema, l.Collection) == layerID ||
					strings.HasSuffix(layerID, "."+l.ID) || strings.HasSuffix(layerID, "."+l.Collection) ||
					layerID == a.id+"."+l.ID || layerID == a.id+"."+l.Collection {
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
	} else {
		idCol = "_id"
	}

	tileBounds := CalculateTileBounds(tile, a.serverBounds)

	expandFactor := tileBounds.width() * float64(buffer) / float64(resolution)
	queryBounds := tileBounds
	queryBounds.Xmin -= expandFactor
	queryBounds.Ymin -= expandFactor
	queryBounds.Xmax += expandFactor
	queryBounds.Ymax += expandFactor

	// MongoDB GeoJSON coordinates in EPSG:4326 (Lon/Lat)
	lonMin, latMin, lonMax, latMax := MercatorToLonLat(queryBounds.Xmin, queryBounds.Ymin, queryBounds.Xmax, queryBounds.Ymax)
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

	isWholeWorld := (tile.Zoom <= 1 || (lonMax-lonMin) >= 180.0)

	// Construct geoIntersects filter with COUNTER-CLOCKWISE polygon winding order:
	var queryFilter bson.M
	if isWholeWorld {
		queryFilter = bson.M{
			geomCol: bson.M{"$exists": true, "$ne": nil},
		}
	} else {
		queryFilter = bson.M{
			geomCol: bson.M{
				"$geoIntersects": bson.M{
					"$geometry": bson.M{
						"type":        "Polygon",
						"coordinates": [][][]float64{densifiedBox(lonMin, latMin, lonMax, latMax)},
					},
				},
			},
		}
	}

	var candidateCols []string
	for k := range lyr.Properties {
		candidateCols = append(candidateCols, k)
	}

	extraBSON := opt.BuildBSONFilter(geomCol, idCol, candidateCols)
	for k, v := range extraBSON {
		queryFilter[k] = v
	}

	opts := options.Find()
	effectiveLimit := CalculateAdaptiveLimit(tile.Zoom, opt.Limit)
	if effectiveLimit > 0 {
		opts.SetLimit(int64(effectiveLimit))
		opts.SetBatchSize(int32(effectiveLimit))
	}
	if opt.Offset > 0 {
		opts.SetSkip(int64(opt.Offset))
	}
	if opt.SortBy != "" {
		sortDir := 1
		if strings.EqualFold(opt.SortOrder, "DESC") {
			sortDir = -1
		}
		opts.SetSort(bson.D{{Key: opt.SortBy, Value: sortDir}})
	}

	// Projection: select geometry, requested properties, and id for feature ID assignment
	proj := bson.M{}
	if opt.IncludeGeometry {
		proj[geomCol] = 1
	}
	if opt.IncludeID {
		proj[idCol] = 1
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
			proj[prop] = 1
		}
	}
	opts.SetProjection(proj)

	coll := a.db.Collection(lyr.Collection)
	stageStart := time.Now()
	cursor, err := coll.Find(ctx, queryFilter, opts)
	if err != nil {
		// Fallback query without $geoIntersects in case 2dsphere index is missing
		fallbackFilter := bson.M{
			geomCol: bson.M{"$exists": true, "$ne": nil},
		}
		for k, v := range extraBSON {
			fallbackFilter[k] = v
		}
		var fbErr error
		cursor, fbErr = coll.Find(ctx, fallbackFilter, opts)
		if fbErr != nil {
			return nil, fmt.Errorf("failed to query mongodb: %w (fallback error: %v)", err, fbErr)
		}
	}
	defer cursor.Close(ctx)
	stageStart = observeStage("mongodb", "query", stageStart)

	tp := NewTileProcessor(tile.Zoom, resolution, buffer, effectiveLimit, 250000)
	tp.ConfigureFromOptions(opt)

	for cursor.Next(ctx) {
		var doc bson.M
		if err := cursor.Decode(&doc); err != nil {
			return nil, err
		}

		var featID interface{}
		idKey := idCol
		if idKey == "" {
			idKey = "_id"
		}
		if rawID, ok := doc[idKey]; ok {
			switch idVal := rawID.(type) {
			case primitive.ObjectID:
				featID = idVal.Hex()
			case primitive.DateTime:
				featID = idVal.Time().UnixMilli()
			case int64, int32, int, uint64, uint32, string:
				featID = idVal
			default:
				featID = fmt.Sprint(idVal)
			}
		}

		propertiesMap := make(map[string]interface{})
		for k, v := range doc {
			if k == geomCol {
				continue
			}
			if v == nil {
				continue
			}
			if k == "_id" {
				if oid, ok := v.(primitive.ObjectID); ok {
					propertiesMap["_id"] = oid.Hex()
					continue
				}
			}
			propertiesMap[k] = sanitizeMongoValue(v)
		}

		if geomVal, ok := doc[geomCol]; ok {
			parsedGeom, err := parseMongoDBGeometry(geomVal)
			if err == nil && parsedGeom != nil {
				transformed := projectGeometry(parsedGeom, 4326, tileBounds, resolution)
				if transformed != nil {
					if !tp.AddFeatureWithID(featID, transformed, propertiesMap) {
						break // Feature or vertex budget exhausted
					}
				}
			}
		}
	}

	// One layer named after the table (the advertised source_layer); the old
	// alias names are only added when MVTLayerAliases is enabled.
	stageStart = observeStage("mongodb", "process", stageStart)
	encoded, encErr := tp.EncodeLayers(MVTLayerNames(
		lyr.Collection,
		a.id+"."+lyr.ID,
		a.id+"."+lyr.Collection,
		lyr.ID,
		fmt.Sprintf("%s.%s", lyr.Schema, lyr.Collection),
		"default",
	)...)
	observeStage("mongodb", "encode", stageStart)
	FeatureObserver("mongodb", len(tp.Features))
	return encoded, encErr
}

// parseFilterToBSON parses ExtJSON or SQL/CQL-like filter expressions into a BSON filter map
func parseFilterToBSON(filter string, geomCol string) bson.M {
	result := bson.M{}
	filter = strings.TrimSpace(filter)
	if filter == "" {
		return result
	}

	// 1. Try standard MongoDB Extended JSON first
	var extraFilter bson.M
	if err := bson.UnmarshalExtJSON([]byte(filter), true, &extraFilter); err == nil && len(extraFilter) > 0 {
		return extraFilter
	}

	// 2. Extract any CQL spatial filters (INTERSECTS, BBOX, etc.) or raw WKT
	spatialBSON, remaining := ExtractCQLSpatialFilterToBSON(filter, geomCol)
	for k, v := range spatialBSON {
		result[k] = v
	}
	filter = strings.TrimSpace(remaining)
	if filter == "" {
		return result
	}

	// 3. Parse SQL/CQL expressions: remove optional leading "WHERE "
	if strings.HasPrefix(strings.ToUpper(filter), "WHERE ") {
		filter = strings.TrimSpace(filter[6:])
	}

	// Split by top-level " AND " (or " and ")
	parts := splitFilterByAnd(filter)
	for _, part := range parts {
		part = strings.TrimSpace(part)
		part = strings.TrimPrefix(part, "(")
		part = strings.TrimSuffix(part, ")")
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		// Check IN clause: field IN ('val1', 'val2') or field IN (1, 2)
		if inIdx := strings.Index(strings.ToUpper(part), " IN "); inIdx != -1 {
			field := strings.TrimSpace(part[:inIdx])
			valPart := strings.TrimSpace(part[inIdx+4:])
			valPart = strings.TrimPrefix(valPart, "(")
			valPart = strings.TrimSuffix(valPart, ")")
			items := strings.Split(valPart, ",")
			var inVals []interface{}
			for _, it := range items {
				it = strings.TrimSpace(it)
				inVals = append(inVals, parseLiteralValue(it))
			}
			result[field] = bson.M{"$in": inVals}
			continue
		}

		// Check operators: >=, <=, !=, <>, =, >, <, LIKE
		if idx := strings.Index(part, ">="); idx != -1 {
			field := strings.TrimSpace(part[:idx])
			val := parseLiteralValue(strings.TrimSpace(part[idx+2:]))
			result[field] = bson.M{"$gte": val}
		} else if idx := strings.Index(part, "<="); idx != -1 {
			field := strings.TrimSpace(part[:idx])
			val := parseLiteralValue(strings.TrimSpace(part[idx+2:]))
			result[field] = bson.M{"$lte": val}
		} else if idx := strings.Index(part, "!="); idx != -1 {
			field := strings.TrimSpace(part[:idx])
			val := parseLiteralValue(strings.TrimSpace(part[idx+2:]))
			result[field] = bson.M{"$ne": val}
		} else if idx := strings.Index(part, "<>"); idx != -1 {
			field := strings.TrimSpace(part[:idx])
			val := parseLiteralValue(strings.TrimSpace(part[idx+2:]))
			result[field] = bson.M{"$ne": val}
		} else if idx := strings.Index(part, "="); idx != -1 {
			field := strings.TrimSpace(part[:idx])
			val := parseLiteralValue(strings.TrimSpace(part[idx+1:]))
			result[field] = val
		} else if idx := strings.Index(part, ">"); idx != -1 {
			field := strings.TrimSpace(part[:idx])
			val := parseLiteralValue(strings.TrimSpace(part[idx+1:]))
			result[field] = bson.M{"$gt": val}
		} else if idx := strings.Index(part, "<"); idx != -1 {
			field := strings.TrimSpace(part[:idx])
			val := parseLiteralValue(strings.TrimSpace(part[idx+1:]))
			result[field] = bson.M{"$lt": val}
		} else if likeIdx := strings.Index(strings.ToUpper(part), " LIKE "); likeIdx != -1 {
			field := strings.TrimSpace(part[:likeIdx])
			valStr := strings.TrimSpace(part[likeIdx+6:])
			valStr = strings.Trim(valStr, "'\"")
			valStr = strings.ReplaceAll(valStr, "%", ".*")
			result[field] = bson.M{"$regex": valStr, "$options": "i"}
		}
	}

	return result
}

func parseLiteralValue(s string) interface{} {
	s = strings.TrimSpace(s)
	if (strings.HasPrefix(s, "'") && strings.HasSuffix(s, "'")) ||
		(strings.HasPrefix(s, "\"") && strings.HasSuffix(s, "\"")) {
		if len(s) >= 2 {
			return s[1 : len(s)-1]
		}
		return ""
	}
	if strings.EqualFold(s, "true") {
		return true
	}
	if strings.EqualFold(s, "false") {
		return false
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f
	}
	return s
}

func splitFilterByAnd(s string) []string {
	var parts []string
	depth := 0
	start := 0
	upper := strings.ToUpper(s)
	for i := 0; i < len(s); i++ {
		if s[i] == '(' {
			depth++
		} else if s[i] == ')' {
			if depth > 0 {
				depth--
			}
		} else if depth == 0 && i+5 <= len(s) && upper[i:i+5] == " AND " {
			parts = append(parts, s[start:i])
			start = i + 5
			i += 4
		}
	}
	if start < len(s) {
		parts = append(parts, s[start:])
	}
	return parts
}

// parseMongoDBGeometry decodes varied BSON geometry representations (primitive.D,
// primitive.M, coordinate slices, GeoJSON documents) into an orb.Geometry directly.
func parseMongoDBGeometry(geomVal interface{}) (orb.Geometry, error) {
	if geomVal == nil {
		return nil, fmt.Errorf("nil geometry value")
	}

	if og, ok := geomVal.(orb.Geometry); ok {
		return og, nil
	}

	// Direct coordinate slice check [lon, lat] for 2D Point
	if slice, ok := mongoToInterfaceSlice(geomVal); ok && len(slice) == 2 {
		x, ok1 := mongoToFloat64(slice[0])
		y, ok2 := mongoToFloat64(slice[1])
		if ok1 && ok2 {
			return orb.Point{x, y}, nil
		}
	}

	// Extract map representation from varied BSON types
	var m map[string]interface{}
	switch v := geomVal.(type) {
	case map[string]interface{}:
		m = v
	case primitive.D:
		m = v.Map()
	case primitive.M:
		m = map[string]interface{}(v)
	}

	// Check for point object with lat/lon or x/y
	if m != nil {
		var x, y float64
		var hasX, hasY bool
		if vx, ok := m["lng"]; ok {
			x, hasX = mongoToFloat64(vx)
		} else if vx, ok := m["lon"]; ok {
			x, hasX = mongoToFloat64(vx)
		} else if vx, ok := m["longitude"]; ok {
			x, hasX = mongoToFloat64(vx)
		} else if vx, ok := m["x"]; ok {
			x, hasX = mongoToFloat64(vx)
		}

		if vy, ok := m["lat"]; ok {
			y, hasY = mongoToFloat64(vy)
		} else if vy, ok := m["latitude"]; ok {
			y, hasY = mongoToFloat64(vy)
		} else if vy, ok := m["y"]; ok {
			y, hasY = mongoToFloat64(vy)
		}

		if hasX && hasY && m["type"] == nil {
			return orb.Point{x, y}, nil
		}
	}

	if m == nil {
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
		geomBytes, err := json.Marshal(m)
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
		coords, ok := mongoToInterfaceSlice(coordsRaw)
		if ok && len(coords) >= 2 {
			x, ok1 := mongoToFloat64(coords[0])
			y, ok2 := mongoToFloat64(coords[1])
			if ok1 && ok2 {
				return orb.Point{x, y}, nil
			}
		}
	case "MultiPoint":
		coordsList, ok := mongoToInterfaceSlice(coordsRaw)
		if ok {
			mp := make(orb.MultiPoint, 0, len(coordsList))
			valid := true
			for _, cRaw := range coordsList {
				c, ok := mongoToInterfaceSlice(cRaw)
				if !ok || len(c) < 2 {
					valid = false
					break
				}
				x, ok1 := mongoToFloat64(c[0])
				y, ok2 := mongoToFloat64(c[1])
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
		coordsList, ok := mongoToInterfaceSlice(coordsRaw)
		if ok {
			ls := make(orb.LineString, 0, len(coordsList))
			valid := true
			for _, cRaw := range coordsList {
				c, ok := mongoToInterfaceSlice(cRaw)
				if !ok || len(c) < 2 {
					valid = false
					break
				}
				x, ok1 := mongoToFloat64(c[0])
				y, ok2 := mongoToFloat64(c[1])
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
	case "Polygon":
		ringsList, ok := mongoToInterfaceSlice(coordsRaw)
		if ok {
			poly := make(orb.Polygon, 0, len(ringsList))
			valid := true
			for _, rRaw := range ringsList {
				coordsList, ok := mongoToInterfaceSlice(rRaw)
				if !ok {
					valid = false
					break
				}
				ring := make(orb.Ring, 0, len(coordsList))
				for _, cRaw := range coordsList {
					c, ok := mongoToInterfaceSlice(cRaw)
					if !ok || len(c) < 2 {
						valid = false
						break
					}
					x, ok1 := mongoToFloat64(c[0])
					y, ok2 := mongoToFloat64(c[1])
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
	}

	// Fallback to standard GeoJSON unmarshaling from converted map
	geomBytes, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	featureGeom, err := geojson.UnmarshalGeometry(geomBytes)
	if err != nil {
		return nil, err
	}
	return featureGeom.Geometry(), nil
}

func mongoToInterfaceSlice(val interface{}) ([]interface{}, bool) {
	if val == nil {
		return nil, false
	}
	switch v := val.(type) {
	case []interface{}:
		return v, true
	case primitive.A:
		return []interface{}(v), true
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

func mongoToFloat64(val interface{}) (float64, bool) {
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
	case string:
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f, true
		}
		return 0, false
	default:
		return 0, false
	}
}

// sanitizeMongoValue converts BSON primitives (primitive.DateTime, primitive.Timestamp,
// primitive.ObjectID, primitive.Decimal128, etc.) into scalar types (string, int64, float64, bool)
// that are strictly compatible with the MVT (Mapbox Vector Tile) protobuf encoder.
func sanitizeMongoValue(val interface{}) interface{} {
	if val == nil {
		return nil
	}
	switch v := val.(type) {
	case primitive.DateTime:
		return v.Time().UTC().Format(time.RFC3339)
	case primitive.Timestamp:
		return time.Unix(int64(v.T), 0).UTC().Format(time.RFC3339)
	case primitive.ObjectID:
		return v.Hex()
	case primitive.Decimal128:
		return v.String()
	case primitive.Binary:
		return hex.EncodeToString(v.Data)
	case primitive.Regex:
		return fmt.Sprintf("/%s/%s", v.Pattern, v.Options)
	case primitive.JavaScript:
		return string(v)
	case time.Time:
		return v.UTC().Format(time.RFC3339)
	case primitive.D:
		if b, err := json.Marshal(v.Map()); err == nil {
			return string(b)
		}
		return fmt.Sprint(v)
	case primitive.M:
		if b, err := json.Marshal(v); err == nil {
			return string(b)
		}
		return fmt.Sprint(v)
	case primitive.A:
		if b, err := json.Marshal([]interface{}(v)); err == nil {
			return string(b)
		}
		return fmt.Sprint(v)
	case []byte:
		return string(v)
	case string, bool, float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return v
	default:
		if s, ok := val.(fmt.Stringer); ok {
			return s.String()
		}
		if b, err := json.Marshal(val); err == nil {
			return string(b)
		}
		return fmt.Sprint(val)
	}
}

// densifiedBox returns a closed, counter-clockwise lon/lat ring for a tile
// query box. MongoDB's 2dsphere index treats polygon edges as great circles,
// so a 4-corner box bows toward the pole between its corners and misses
// features just inside the tile's north/south edges (about 0.1 degree for a
// zoom-5 tile at 20-30 degrees latitude). Splitting each edge into short
// segments makes the edges follow the parallels; the tile processor clips to
// the exact tile afterwards.
func densifiedBox(lonMin, latMin, lonMax, latMax float64) [][]float64 {
	const segments = 32
	ring := make([][]float64, 0, 4*segments+1)
	edge := func(x0, y0, x1, y1 float64) {
		for i := 0; i < segments; i++ {
			f := float64(i) / segments
			ring = append(ring, []float64{x0 + (x1-x0)*f, y0 + (y1-y0)*f})
		}
	}
	edge(lonMin, latMin, lonMax, latMin) // south, west -> east
	edge(lonMax, latMin, lonMax, latMax) // east, south -> north
	edge(lonMax, latMax, lonMin, latMax) // north, east -> west
	edge(lonMin, latMax, lonMin, latMin) // west, north -> south
	return append(ring, []float64{lonMin, latMin})
}
