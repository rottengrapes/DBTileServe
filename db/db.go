package db

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/paulmach/orb"
)

// Layer represents a spatial layer (table, view, function, collection, etc.)
type Layer interface {
	GetID() string
	GetName() string
	GetTable() string
	GetSchema() string
	GetGeometryColumn() string
	GetGeometryType() string
	GetSRID() int
	GetProperties() map[string]Property
	GetBounds() (Bounds, error)
	GetDescription() string
	GetType() string // "table" or "function"
	GetArguments() map[string]FunctionArgument
}

// Property represents metadata about an attribute field
type Property struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Description string `json:"description"`
	Order       int    `json:"-"`
}

// FunctionArgument represents an argument of a spatial function layer
type FunctionArgument struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Default string `json:"default,omitempty"`
	Order   int    `json:"-"`
}

// Bounds represents a 2D bounding box
type Bounds struct {
	SRID int     `json:"srid"`
	Xmin float64 `json:"xmin"`
	Ymin float64 `json:"ymin"`
	Xmax float64 `json:"xmax"`
	Ymax float64 `json:"ymax"`
}

func (b Bounds) width() float64 {
	return math.Abs(b.Xmax - b.Xmin)
}

func (b Bounds) height() float64 {
	return math.Abs(b.Ymax - b.Ymin)
}

func (b *Bounds) Sanitize() {
	if b.SRID == 4326 {
		if b.Ymin < -90 {
			b.Ymin = -90
		}
		if b.Ymax > 90 {
			b.Ymax = 90
		}
		if b.Xmin < -180 {
			b.Xmin = -180
		}
		if b.Xmax > 180 {
			b.Xmax = 180
		}
	}
}

// Tile coordinate structure
type Tile struct {
	Zoom int
	X    int
	Y    int
	Ext  string
}

func (t *Tile) String() string {
	return fmt.Sprintf("%d/%d/%d.%s", t.Zoom, t.X, t.Y, t.Ext)
}

func (t *Tile) IsValid() bool {
	if t.Zoom > 32 || t.Zoom < 0 {
		return false
	}
	worldTileSize := int(1) << uint(t.Zoom)
	if t.X < 0 || t.X >= worldTileSize ||
		t.Y < 0 || t.Y >= worldTileSize {
		return false
	}
	return true
}

// TileOptions holds all query, spatial, attribute, sorting, and MVT generation parameters.
type TileOptions struct {
	// Standard tile parameters
	Limit      int
	Offset     int
	Page       int
	PageSize   int
	Resolution int // Extent (default 4096)
	Buffer     int // Tile buffer (default 256)
	Properties []string
	Filter     string
	Where      string
	FuncArgs   map[string]string

	// Spatial parameters
	BBox             *Bounds    // Bounding-box filter
	BBoxSRID         int        // SRID for bbox (default 4326)
	GeometryWKT      string     // Arbitrary geometry filter in WKT
	PolygonWKT       string     // Polygon filter in WKT
	Point            *orb.Point // Point filter (lon, lat)
	Radius           float64    // Distance from point (in meters)
	RadiusUnit       string     // meters, kilometers, feet, miles
	SpatialPredicate string     // intersects, within, contains, overlaps, touches, crosses, disjoint, dwithin
	Centroid         bool       // Use feature centroid instead of full geometry
	Simplify         *bool      // Explicitly enable or disable simplification
	Tolerance        float64    // Simplification tolerance
	Clip             *bool      // Clip geometry to tile/bbox (default true)
	SRID             int        // Input geometry SRID override
	OutputSRID       int        // Output CRS (default 3857)

	// Column / field parameters
	Fields          []string          // Explicit columns to include
	Exclude         []string          // Columns to exclude
	GeometryColumn  string            // Override geometry column name
	GeometryType    string            // Expected geometry type (POINT, POLYGON, etc.)
	IDColumn        string            // Override feature ID column name
	IncludeGeometry bool              // Include geometry (default true)
	IncludeID       bool              // Include feature ID (default true)
	Rename          map[string]string // Rename output fields: original -> target

	// Attribute filtering
	IDs          []string // Filter by list of IDs
	ID           string   // Single feature ID filter
	Search       string   // Search text
	SearchColumn string   // Column for search
	Column       string   // Target column for operator comparison
	Operator     string   // eq, neq, gt, gte, lt, lte, in, not_in, like, ilike, is_null, is_not_null, between
	Value        string   // Target value for operator comparison

	// Sorting
	SortBy    string // Column to sort by
	SortOrder string // "ASC" or "DESC"

	// Pagination & sizing
	TileSize    int
	MaxFeatures int
}

// DefaultTileOptions returns a TileOptions struct populated with default values.
func DefaultTileOptions() TileOptions {
	clip := true
	incGeom := true
	incID := true
	return TileOptions{
		Resolution:      4096,
		Buffer:          256,
		BBoxSRID:        4326,
		OutputSRID:      3857,
		Clip:            &clip,
		IncludeGeometry: incGeom,
		IncludeID:       incID,
		Rename:          make(map[string]string),
	}
}

// SpatialDatabase is the common interface for our database adapters
type SpatialDatabase interface {
	ID() string
	Type() string
	Close() error
	GetLayers() ([]Layer, error)
	GetLayer(id string) (Layer, error)
	GetTile(ctx context.Context, layerID string, tile Tile, opt TileOptions) ([]byte, error)
	RefreshLayers() error
	Ping(ctx context.Context) error
}

// CalculateTileBounds calculates the cartesian bounds that correspond to this tile under serverBounds
func CalculateTileBounds(tile Tile, serverBounds Bounds) Bounds {
	worldWidthInTiles := float64(int(1) << uint(tile.Zoom))
	tileWidth := math.Abs(serverBounds.Xmax-serverBounds.Xmin) / worldWidthInTiles

	xmin := serverBounds.Xmin + (tileWidth * float64(tile.X))
	xmax := serverBounds.Xmin + (tileWidth * float64(tile.X+1))
	ymin := serverBounds.Ymax - (tileWidth * float64(tile.Y+1))
	ymax := serverBounds.Ymax - (tileWidth * float64(tile.Y))

	return Bounds{
		SRID: serverBounds.SRID,
		Xmin: xmin,
		Ymin: ymin,
		Xmax: xmax,
		Ymax: ymax,
	}
}

// Connection-pool settings shared by every adapter (PostgreSQL pgxpool,
// MySQL / SQL Server database/sql, MongoDB driver pool). Set at startup from
// DB_POOL_MAX_SIZE / DB_POOL_MIN_SIZE (legacy: DB_MAX_OPEN_CONNS) and
// DB_CONNECT_TIMEOUT.
var (
	MaxOpenConns   = 8
	MaxIdleConns   = 8
	MinConns       = 1
	ConnectTimeout = 10 * time.Second
)

// Zoom-based simplification of Go-encoded tiles (MySQL, SQL Server, MongoDB).
// SimplificationFactor scales the per-zoom tolerances (1 = defaults,
// 0.5 = keep more detail, 2 = simplify more).
var (
	SimplificationEnabled = true
	SimplificationFactor  = 1.0
)

// PointThinningEnabled keeps only a few points per pixel cell in Go-encoded
// tiles (one per 2x2 cell up to zoom 6, more at higher zooms) so dense point
// layers stay light. Disable (TILE_POINT_THINNING_ENABLED=false) to return
// every point, as PostGIS ST_AsMVT, pg_tileserv and GeoServer do.
var PointThinningEnabled = true

// PoolStats is a snapshot of an adapter's connection pool.
type PoolStats struct {
	Open, InUse, Idle, Max int
	WaitCount              int64
	WaitDuration           time.Duration
}

// PoolStatser is implemented by adapters that can report pool statistics.
type PoolStatser interface {
	PoolStats() PoolStats
}

// Stage timing hooks, set by the server to export metrics. Adapters report
// "query" (database execution until rows are available; for PostGIS this
// includes ST_AsMVT encoding), "process" (reading rows, clipping,
// simplifying) and "encode" (MVT marshalling), plus features per tile.
var (
	StageObserver   = func(dbType, stage string, d time.Duration) {}
	FeatureObserver = func(dbType string, features int) {}
)

func observeStage(dbType, stage string, start time.Time) time.Time {
	now := time.Now()
	StageObserver(dbType, stage, now.Sub(start))
	return now
}
