package db

import (
	"fmt"
	"strings"

	"go.mongodb.org/mongo-driver/bson"
)

// ZoomStrategy categorizes tile requests into Level-of-Detail (LOD) execution tiers,
// mirroring high-performance tile servers (Martin / pg_tileserv / TileServer-GL).
type ZoomStrategy string

const (
	StrategyOverview    ZoomStrategy = "overview"    // z0–z5: World/Continental: Aggressive decimation, high simplification, 1 pt/4px sampling
	StrategySimplified  ZoomStrategy = "simplified"  // z6–z9: Regional: Simplified geometry, 1 pt/2px sampling
	StrategyGeneralized ZoomStrategy = "generalized" // z10–z12: Metro/City: Topology-preserving simplification, detailed sampling
	StrategyDetailed    ZoomStrategy = "detailed"    // z13+: Neighborhood/Street: Full precision, original geometry, high vertex budget
)

// GetZoomStrategy returns the architectural LOD strategy for a given zoom level.
func GetZoomStrategy(zoom int) ZoomStrategy {
	switch {
	case zoom <= 5:
		return StrategyOverview
	case zoom <= 9:
		return StrategySimplified
	case zoom <= 12:
		return StrategyGeneralized
	default:
		return StrategyDetailed
	}
}

// DensityTier estimates the feature density for a tile to adapt query planning dynamically.
type DensityTier string

const (
	DensitySparse DensityTier = "sparse" // < 10,000 features: normal detail
	DensityMedium DensityTier = "medium" // 10k–100k features: simplification required
	DensityDense  DensityTier = "dense"  // 100k–1M features: aggressive simplification & sampling
	DensityHuge   DensityTier = "huge"   // > 1M features: generalized/aggregated layer recommended
)

// EstimateDensityTier estimates the density tier based on zoom level and user limits/estimates.
func EstimateDensityTier(zoom int, requestedLimit int) DensityTier {
	if requestedLimit > 0 {
		switch {
		case requestedLimit <= 5000:
			return DensitySparse
		case requestedLimit <= 50000:
			return DensityMedium
		case requestedLimit <= 500000:
			return DensityDense
		default:
			return DensityHuge
		}
	}
	switch {
	case zoom <= 3:
		return DensityHuge
	case zoom <= 7:
		return DensityDense
	case zoom <= 11:
		return DensityMedium
	default:
		return DensitySparse
	}
}

// DatabaseCapabilities outlines native spatial and MVT capabilities for a database engine.
type DatabaseCapabilities struct {
	Engine               string
	NativeMVT            bool // Server-side MVT protobuf encoding (PostGIS ST_AsMVT)
	NativeSimplification bool // Server-side geometry simplification (PostGIS ST_Simplify, MySQL ST_Simplify, SQL Server .Reduce)
	NativeClipping       bool // Server-side polygon clipping (PostGIS ST_AsMVTGeom)
	NativeTransform      bool // Server-side coordinate re-projection (PostGIS ST_Transform)
	SpatialIndexing      bool // Spatial index support (GiST, SP-GiST, Spatial Index, 2dsphere)
	NativeClustering     bool // Server-side spatial clustering (PostGIS ST_ClusterDBSCAN, ST_ClusterKMeans)
	NativeAggregation    bool // Server-side polygon / grid aggregation
	Streaming            bool // Cursor / row streaming to prevent high memory accumulation
	ServerSideSampling   bool // Server-side spatial sampling
}

// GetDatabaseCapabilities returns the engine-specific capability matrix.
func GetDatabaseCapabilities(dbType string) DatabaseCapabilities {
	switch strings.ToLower(dbType) {
	case "postgres", "postgresql", "postgis":
		return DatabaseCapabilities{
			Engine:               "postgres",
			NativeMVT:            true,
			NativeSimplification: true,
			NativeClipping:       true,
			NativeTransform:      true,
			SpatialIndexing:      true,
			NativeClustering:     true,
			NativeAggregation:    true,
			Streaming:            true,
			ServerSideSampling:   true,
		}
	case "mysql", "mariadb":
		return DatabaseCapabilities{
			Engine:               "mysql",
			NativeMVT:            false,
			NativeSimplification: true,
			NativeClipping:       false,
			NativeTransform:      false,
			SpatialIndexing:      true,
			NativeClustering:     false,
			NativeAggregation:    false,
			Streaming:            true,
			ServerSideSampling:   false,
		}
	case "sqlserver", "mssql", "azure":
		return DatabaseCapabilities{
			Engine:               "sqlserver",
			NativeMVT:            false,
			NativeSimplification: true,
			NativeClipping:       false,
			NativeTransform:      false,
			SpatialIndexing:      true,
			NativeClustering:     false,
			NativeAggregation:    false,
			Streaming:            true,
			ServerSideSampling:   false,
		}
	case "mongodb", "mongo":
		return DatabaseCapabilities{
			Engine:               "mongodb",
			NativeMVT:            false,
			NativeSimplification: false,
			NativeClipping:       false,
			NativeTransform:      false,
			SpatialIndexing:      true,
			NativeClustering:     false,
			NativeAggregation:    true,
			Streaming:            true,
			ServerSideSampling:   false,
		}
	default:
		return DatabaseCapabilities{
			Engine:          dbType,
			SpatialIndexing: true,
			Streaming:       true,
		}
	}
}

// ResolveGeneralizedTable resolves automatic level-of-detail (LOD) table names for large datasets.
// For example: roads -> roads__z0_5, roads__z6_8, roads__z9_11, roads__z12_14, roads__full.
func ResolveGeneralizedTable(baseTable string, zoom int, availableTables map[string]bool) string {
	if availableTables == nil || len(availableTables) == 0 {
		return baseTable
	}

	var candidates []string
	switch {
	case zoom <= 5:
		candidates = []string{
			fmt.Sprintf("%s__z0_5", baseTable),
			fmt.Sprintf("%s_z0_5", baseTable),
			fmt.Sprintf("%s_z5", baseTable),
		}
	case zoom <= 8:
		candidates = []string{
			fmt.Sprintf("%s__z6_8", baseTable),
			fmt.Sprintf("%s_z6_8", baseTable),
			fmt.Sprintf("%s_z8", baseTable),
		}
	case zoom <= 11:
		candidates = []string{
			fmt.Sprintf("%s__z9_11", baseTable),
			fmt.Sprintf("%s_z9_11", baseTable),
			fmt.Sprintf("%s_z11", baseTable),
		}
	case zoom <= 14:
		candidates = []string{
			fmt.Sprintf("%s__z12_14", baseTable),
			fmt.Sprintf("%s_z12_14", baseTable),
			fmt.Sprintf("%s_z14", baseTable),
		}
	default:
		candidates = []string{
			fmt.Sprintf("%s__full", baseTable),
			baseTable,
		}
	}

	for _, cand := range candidates {
		if availableTables[strings.ToLower(cand)] {
			return cand
		}
	}

	return baseTable
}

// TilePlan represents a compiled, database-aware execution plan for an MVT vector tile request.
// It bridges the HTTP request parser and database adapters by selecting the optimal LOD strategy,
// tolerance thresholds, vertex budgets, density tiers, and query clauses for the target database.
type TilePlan struct {
	Zoom            int                  `json:"zoom"`
	X               int                  `json:"x"`
	Y               int                  `json:"y"`
	Strategy        ZoomStrategy         `json:"strategy"`
	DensityTier     DensityTier          `json:"density_tier"`
	Capabilities    DatabaseCapabilities `json:"capabilities"`
	GeometryType    string               `json:"geometry_type"`
	Simplification  float64              `json:"simplification_tolerance"` // Pixel-space Douglas-Peucker tolerance
	SRSTolerance    float64              `json:"srs_tolerance"`            // Database-space SRS tolerance (degrees/meters)
	MaxFeatures     int                  `json:"max_features"`             // Progressive adaptive feature budget
	MaxVertices     int                  `json:"max_vertices"`             // Safe vertex budget per tile
	Extent          int                  `json:"extent"`                   // Tile coordinate resolution (e.g. 4096)
	Buffer          int                  `json:"buffer"`                   // Pixel margin buffer (e.g. 256)
	DoClip          bool                 `json:"do_clip"`                  // Clip geometry to tile boundary
	Centroid        bool                 `json:"centroid"`                 // Collapse polygon/lines to centroids
	SamplePoints    bool                 `json:"sample_points"`            // Apply grid sampling to points
	ClusterPoints   bool                 `json:"cluster_points"`           // Apply point clustering at low zoom
	IncludeGeometry bool                 `json:"include_geometry"`
	IncludeID       bool                 `json:"include_id"`
	TargetTable     string               `json:"target_table"`
	GeometryColumn  string               `json:"geometry_column"`
	IDColumn        string               `json:"id_column"`
	Properties      []string             `json:"properties"`
	Exclude         []string             `json:"exclude"`
	Rename          map[string]string    `json:"rename"`
	WhereClause     string               `json:"where_clause,omitempty"` // Compiled SQL WHERE clause
	BSONFilter      bson.M               `json:"bson_filter,omitempty"`  // Compiled MongoDB BSON filter
	SortBy          string               `json:"sort_by,omitempty"`
	SortOrder       string               `json:"sort_order,omitempty"`
	Offset          int                  `json:"offset,omitempty"`
}

// BuildTilePlan compiles a TilePlan from the requested Tile coordinates, Layer metadata, and TileOptions.
func BuildTilePlan(tile Tile, lyr Layer, opt TileOptions, dbType string) TilePlan {
	strategy := GetZoomStrategy(tile.Zoom)
	caps := GetDatabaseCapabilities(dbType)
	density := EstimateDensityTier(tile.Zoom, opt.Limit)

	res := opt.Resolution
	if res <= 0 {
		res = 4096
	}
	buf := opt.Buffer
	if buf < 0 {
		buf = 256
	}

	geomType := "Geometry"
	if lyr != nil && lyr.GetGeometryType() != "" {
		geomType = NormalizeGeometryType(lyr.GetGeometryType())
	}
	if opt.GeometryType != "" {
		geomType = NormalizeGeometryType(opt.GeometryType)
	}

	targetTable := ""
	if lyr != nil {
		targetTable = lyr.GetTable()
	}

	geomCol := "geom"
	if lyr != nil && lyr.GetGeometryColumn() != "" {
		geomCol = lyr.GetGeometryColumn()
	}
	if opt.GeometryColumn != "" {
		geomCol = opt.GeometryColumn
	}

	idCol := "id"
	if opt.IDColumn != "" {
		idCol = opt.IDColumn
	} else if strings.EqualFold(dbType, "mongodb") {
		idCol = "_id"
	}

	// Calculate Douglas-Peucker pixel tolerance
	pixelTol := CalculateSimplificationTolerance(tile.Zoom)
	if opt.Tolerance > 0 {
		pixelTol = opt.Tolerance
	} else if opt.Simplify != nil && !*opt.Simplify {
		pixelTol = 0
	} else if density == DensityHuge {
		pixelTol = pixelTol * 2.0 // Boost simplification on massive datasets
	}

	lyrSRID := 4326
	if lyr != nil && lyr.GetSRID() > 0 {
		lyrSRID = lyr.GetSRID()
	}

	srsTol := 0.0
	if pixelTol > 0 {
		srsTol = CalculateSRSTolerance(tile.Zoom, res, lyrSRID, 0, 0, 0)
	}

	// Progressive adaptive feature budget
	effectiveLimit := CalculateAdaptiveLimit(tile.Zoom, opt.Limit)

	// Safe vertex budget scaled by zoom level and density tier
	maxVertices := 250000
	switch strategy {
	case StrategyOverview:
		maxVertices = 100000
	case StrategySimplified:
		maxVertices = 150000
	case StrategyGeneralized:
		maxVertices = 200000
	default:
		maxVertices = 250000
	}
	if density == DensityHuge {
		maxVertices = 80000
	}

	doClip := true
	if opt.Clip != nil {
		doClip = *opt.Clip
	}

	samplePoints := (geomType == "Point" || geomType == "MultiPoint") && (strategy != StrategyDetailed)
	clusterPoints := (geomType == "Point" || geomType == "MultiPoint") && (strategy == StrategyOverview)

	var candidateCols []string
	if lyr != nil && lyr.GetProperties() != nil {
		for k := range lyr.GetProperties() {
			candidateCols = append(candidateCols, k)
		}
	}

	var whereSQL string
	var bsonFilter bson.M
	if strings.EqualFold(dbType, "mongodb") {
		bsonFilter = opt.BuildBSONFilter(geomCol, idCol, candidateCols)
	} else {
		whereSQL = opt.BuildSQLWhereClause(dbType, geomCol, lyrSRID, candidateCols)
	}

	return TilePlan{
		Zoom:            tile.Zoom,
		X:               tile.X,
		Y:               tile.Y,
		Strategy:        strategy,
		DensityTier:     density,
		Capabilities:    caps,
		GeometryType:    geomType,
		Simplification:  pixelTol,
		SRSTolerance:    srsTol,
		MaxFeatures:     effectiveLimit,
		MaxVertices:     maxVertices,
		Extent:          res,
		Buffer:          buf,
		DoClip:          doClip,
		Centroid:        opt.Centroid,
		SamplePoints:    samplePoints,
		ClusterPoints:   clusterPoints,
		IncludeGeometry: opt.IncludeGeometry,
		IncludeID:       opt.IncludeID,
		TargetTable:     targetTable,
		GeometryColumn:  geomCol,
		IDColumn:        idCol,
		Properties:      opt.Fields,
		Exclude:         opt.Exclude,
		Rename:          opt.Rename,
		WhereClause:     whereSQL,
		BSONFilter:      bsonFilter,
		SortBy:          opt.SortBy,
		SortOrder:       opt.SortOrder,
		Offset:          opt.Offset,
	}
}
