package db

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// TileCacheItem holds a cached MVT tile byte payload and its expiry timestamp.
type TileCacheItem struct {
	Data      []byte
	ExpiresAt time.Time
}

// TileCache provides thread-safe in-memory caching of serialized MVT vector tiles.
// Caching avoids repetitive database querying and geometry processing for identical tile requests.
type TileCache struct {
	mu       sync.RWMutex
	items    map[string]TileCacheItem
	maxItems int
	ttl      time.Duration
}

// NewTileCache creates a new TileCache with the specified TTL and maximum item capacity.
func NewTileCache(ttlSeconds int, maxItems int) *TileCache {
	if maxItems <= 0 {
		maxItems = 10000 // Default capacity: 10,000 tiles
	}
	if ttlSeconds <= 0 {
		ttlSeconds = 60
	}
	return &TileCache{
		items:    make(map[string]TileCacheItem),
		maxItems: maxItems,
		ttl:      time.Duration(ttlSeconds) * time.Second,
	}
}

// GenerateKey produces a deterministic cache key for a tile request including all query parameters.
func (c *TileCache) GenerateKey(layerID string, tile Tile, limit int, properties []string, filter string, buffer int, resolution int) string {
	sortedProps := make([]string, len(properties))
	copy(sortedProps, properties)
	sort.Strings(sortedProps)

	keyRaw := fmt.Sprintf("%s:%d:%d:%d:%d:%d:%d:%s:%s",
		layerID, tile.Zoom, tile.X, tile.Y, limit, buffer, resolution,
		strings.Join(sortedProps, ","), filter)

	h := sha256.Sum256([]byte(keyRaw))
	return fmt.Sprintf("%s:%d:%d:%d:%s", layerID, tile.Zoom, tile.X, tile.Y, hex.EncodeToString(h[:8]))
}

// GenerateKeyFromOptions produces a deterministic cache key for a tile request with full TileOptions.
func (c *TileCache) GenerateKeyFromOptions(layerID string, tile Tile, opt TileOptions) string {
	sortedProps := make([]string, len(opt.Properties))
	copy(sortedProps, opt.Properties)
	sort.Strings(sortedProps)

	cleanFilter := strings.TrimSpace(opt.Filter)
	cleanWhere := strings.TrimSpace(opt.Where)
	cleanSortBy := strings.TrimSpace(strings.ToLower(opt.SortBy))
	cleanSortOrder := strings.ToUpper(strings.TrimSpace(opt.SortOrder))

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("%s:%d:%d:%d:%d:%d:%d:%d:%s:%s:%s:%s",
		layerID, tile.Zoom, tile.X, tile.Y, opt.Limit, opt.Offset, opt.Buffer, opt.Resolution,
		strings.Join(sortedProps, ","), cleanFilter, cleanSortBy, cleanSortOrder))

	if cleanWhere != "" {
		sb.WriteString(fmt.Sprintf(":where:%s", cleanWhere))
	}
	if len(opt.Fields) > 0 {
		sortedFields := make([]string, len(opt.Fields))
		copy(sortedFields, opt.Fields)
		sort.Strings(sortedFields)
		sb.WriteString(fmt.Sprintf(":fields:%s", strings.Join(sortedFields, ",")))
	}
	if opt.ID != "" {
		sb.WriteString(fmt.Sprintf(":id:%s", strings.TrimSpace(opt.ID)))
	}
	if opt.BBox != nil {
		sb.WriteString(fmt.Sprintf(":bbox:%.6f,%.6f,%.6f,%.6f,%d", opt.BBox.Xmin, opt.BBox.Ymin, opt.BBox.Xmax, opt.BBox.Ymax, opt.BBoxSRID))
	}
	if opt.GeometryWKT != "" {
		sb.WriteString(fmt.Sprintf(":gwkt:%s", strings.TrimSpace(opt.GeometryWKT)))
	}
	if opt.PolygonWKT != "" {
		sb.WriteString(fmt.Sprintf(":pwkt:%s", strings.TrimSpace(opt.PolygonWKT)))
	}
	if opt.Point != nil {
		sb.WriteString(fmt.Sprintf(":pt:%.6f,%.6f,%.2f,%s", opt.Point.X(), opt.Point.Y(), opt.Radius, strings.ToLower(opt.RadiusUnit)))
	}
	if opt.SpatialPredicate != "" {
		sb.WriteString(fmt.Sprintf(":pred:%s", strings.ToLower(opt.SpatialPredicate)))
	}
	if opt.Centroid {
		sb.WriteString(":centroid")
	}
	if opt.Simplify != nil {
		sb.WriteString(fmt.Sprintf(":simp:%t,%.4f", *opt.Simplify, opt.Tolerance))
	}
	if opt.Clip != nil {
		sb.WriteString(fmt.Sprintf(":clip:%t", *opt.Clip))
	}
	if opt.SRID != 0 {
		sb.WriteString(fmt.Sprintf(":srid:%d", opt.SRID))
	}
	if opt.OutputSRID != 0 {
		sb.WriteString(fmt.Sprintf(":outsrid:%d", opt.OutputSRID))
	}
	if opt.GeometryColumn != "" {
		sb.WriteString(fmt.Sprintf(":gcol:%s", strings.ToLower(strings.TrimSpace(opt.GeometryColumn))))
	}
	if opt.GeometryType != "" {
		sb.WriteString(fmt.Sprintf(":gtype:%s", strings.ToLower(strings.TrimSpace(opt.GeometryType))))
	}
	if opt.IDColumn != "" {
		sb.WriteString(fmt.Sprintf(":idcol:%s", strings.ToLower(strings.TrimSpace(opt.IDColumn))))
	}
	sb.WriteString(fmt.Sprintf(":incG:%t:incID:%t", opt.IncludeGeometry, opt.IncludeID))
	if opt.Search != "" {
		sb.WriteString(fmt.Sprintf(":search:%s:%s", strings.ToLower(opt.SearchColumn), strings.TrimSpace(opt.Search)))
	}
	if opt.Column != "" && opt.Operator != "" {
		sb.WriteString(fmt.Sprintf(":op:%s:%s:%s", strings.ToLower(opt.Column), strings.ToLower(opt.Operator), strings.TrimSpace(opt.Value)))
	}
	if len(opt.IDs) > 0 {
		sortedIDs := make([]string, len(opt.IDs))
		copy(sortedIDs, opt.IDs)
		sort.Strings(sortedIDs)
		sb.WriteString(fmt.Sprintf(":ids:%s", strings.Join(sortedIDs, ",")))
	}
	if len(opt.Exclude) > 0 {
		sortedExclude := make([]string, len(opt.Exclude))
		copy(sortedExclude, opt.Exclude)
		sort.Strings(sortedExclude)
		sb.WriteString(fmt.Sprintf(":ex:%s", strings.Join(sortedExclude, ",")))
	}
	if len(opt.Rename) > 0 {
		var renamePairs []string
		for k, v := range opt.Rename {
			renamePairs = append(renamePairs, strings.ToLower(k)+"="+v)
		}
		sort.Strings(renamePairs)
		sb.WriteString(fmt.Sprintf(":ren:%s", strings.Join(renamePairs, ",")))
	}

	h := sha256.Sum256([]byte(sb.String()))
	return fmt.Sprintf("%s:%d:%d:%d:%s", layerID, tile.Zoom, tile.X, tile.Y, hex.EncodeToString(h[:8]))
}

// Get retrieves a tile from cache if present and unexpired.
func (c *TileCache) Get(key string) ([]byte, bool) {
	c.mu.RLock()
	item, found := c.items[key]
	c.mu.RUnlock()

	if !found {
		return nil, false
	}

	if time.Now().After(item.ExpiresAt) {
		// Lazily clean up expired entry
		c.mu.Lock()
		delete(c.items, key)
		c.mu.Unlock()
		return nil, false
	}

	return item.Data, true
}

// Set stores an encoded tile in the cache. If capacity is exceeded, evicts expired or oldest entries.
func (c *TileCache) Set(key string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Evict entries if over capacity
	if len(c.items) >= c.maxItems {
		now := time.Now()
		evicted := 0
		for k, v := range c.items {
			if now.After(v.ExpiresAt) {
				delete(c.items, k)
				evicted++
				if evicted >= 100 {
					break
				}
			}
		}
		// If still over capacity, evict oldest 100 items
		if len(c.items) >= c.maxItems {
			count := 0
			for k := range c.items {
				delete(c.items, k)
				count++
				if count >= 100 {
					break
				}
			}
		}
	}

	c.items[key] = TileCacheItem{
		Data:      data,
		ExpiresAt: time.Now().Add(c.ttl),
	}
}

// Purge removes all cached items.
func (c *TileCache) Purge() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items = make(map[string]TileCacheItem)
}

// Size returns the count of items in cache.
func (c *TileCache) Size() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.items)
}

// SetTTL updates the time-to-live duration for cached items.
func (c *TileCache) SetTTL(seconds int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if seconds <= 0 {
		seconds = 60
	}
	c.ttl = time.Duration(seconds) * time.Second
}
