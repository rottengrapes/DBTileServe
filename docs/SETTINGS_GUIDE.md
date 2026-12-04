# DB tile serve &mdash; Tile Settings & Optimization Guide

This guide documents the technical mechanics, PostGIS and spatial engine interactions, defaults, and tuning recommendations for all configuration parameters available in the **Settings** view of `dbtile_serve`.

The interactive visual documentation page is also available directly at `http://localhost:17800/settings-guide.html` (or `/settings-guide`).

---

## Table of Contents
1. [Default Tile Size (Resolution)](#1-default-tile-size-resolution)
2. [Buffer Extent](#2-buffer-extent)
3. [Max Features](#3-max-features)
4. [Max Vertices](#4-max-vertices)
5. [Simplification Algorithm](#5-simplification-algorithm)
6. [Enable In-Memory Tile Cache](#6-enable-in-memory-tile-cache)
7. [Cache TTL (Time To Live)](#7-cache-ttl-time-to-live)
8. [Enable gzip Compression](#8-enable-gzip-compression)
9. [Recommended Profiles & Presets](#9-recommended-profiles--presets)
10. [Updating Settings via REST API](#10-updating-settings-via-rest-api)

---

## 1. Default Tile Size (Resolution)

- **Config Key**: `Server.DefaultResolution`
- **Default**: `4096`
- **Recommended Range**: `512` &ndash; `8192` (Typically `2048` or `4096`)

### What It Does
Vector tiles do not store latitude and longitude floating-point coordinates directly. Under the [Mapbox Vector Tile (MVT)](https://github.com/mapbox/vector-tile-spec) specification, coordinates are quantized into an integer coordinate space spanning `[0, extent]`. 
A resolution of `4096` means the tile grid is divided into $4096 \times 4096 = 16,777,216$ discrete points.

### How It Works in the Engine
1. **PostGIS**: Passed directly to `ST_AsMVTGeom(geom, bounds, extent, buffer, clip_geom)`:
   ```sql
   ST_AsMVTGeom(geom, ST_TileEnvelope(z, x, y), 4096, 256, true)
   ```
2. **MySQL, SQL Server, MongoDB**: Evaluated in `TileProcessor.Transform()`, projecting WGS84 coordinates into integer tile coordinates.

### Impact
- **Higher Values (e.g. 4096, 8192)**: Extremely smooth lines, sharp curves, no coordinate snapping on Retina/4K displays.
- **Lower Values (e.g. 1024, 2048)**: Reduced tile size in bytes, faster compression and parsing on low-end mobile devices.

---

## 2. Buffer Extent

- **Config Key**: `Server.DefaultBuffer`
- **Default**: `256` (or `64` for lightweight setups)
- **Recommended Range**: `32` &ndash; `512` px

### What It Does
An invisible margin around the tile bounding box `[0, extent]` that pulls in geometries slightly beyond the visible tile edge.

### Why It Is Essential
Without a buffer, features that span across tile boundaries suffer from visual artifacts:
- **Clipped Symbols**: Text labels or point markers near the edge get cut in half.
- **Cracked Road Polylines**: Wide line strokes (e.g., 8px road casings) render with missing caps at tile borders.
- **Polygon Seams**: Subtle hairline gaps appear between adjacent polygon tiles.

### How It Works in the Engine
- PostGIS extends the envelope query:
  ```sql
  WHERE geom && ST_Expand(ST_TileEnvelope(z, x, y), 256 * (ST_TileEnvelope_width / 4096))
  ```
- Map rendering clients (MapLibre GL, Mapbox GL) clip overlapping buffer geometry seamlessly at display time.

---

## 3. Max Features

- **Config Key**: `Server.MaxFeatures`
- **Default**: `10000`
- **Recommended Range**: `1,000` &ndash; `50,000`

### What It Does
The maximum number of distinct vector features (points, lines, polygons) that will be encoded into a single `.pbf` tile.

### Why It Matters
In datasets with millions of rows (e.g. parcel cadastres, building footprints, IoT points), low zoom levels (zoom 0 to 8) can encompass entire countries. Slicing hundreds of thousands of features into a single tile causes:
- 10MB+ payload sizes.
- Slow network transfers and high latency.
- Browser WebGL crashes and main-thread freezes.

### How It Works in the Engine
Applied as a safety cap in PostGIS SQL:
```sql
LIMIT 10000
```
When querying dynamic tables or views, this protects the server from database memory exhaustion.

---

## 4. Max Vertices

- **Config Key**: `Server.MaxVertices`
- **Default**: `500000`
- **Recommended Range**: `50,000` &ndash; `1,000,000`

### What It Does
Guards against tile payload explosion caused by complex geometries (e.g. detailed coastlines, national boundaries, LiDAR elevation contours) that have hundreds of thousands of vertices in a single feature.

### How It Works in the Engine
During tile generation, vertex counters monitor the cumulative count of points in the ring and line collections. If the threshold is reached, further geometry vertices are pruned or Douglas-Peucker simplified aggressively.

---

## 5. Simplification Algorithm

- **Config Key**: `Server.Simplification`
- **Options**: `adaptive` (Default), `douglas-peucker`, `topology-preserving`, `none`

### How It Works
Geometric simplification eliminates redundant collinear vertices based on zoom level:
- **Adaptive**: Tolerances scale dynamically according to zoom level $z$:
  $$\text{tolerance}(z) = \frac{\text{TileWidthInMeters}(z)}{4096} \times \text{Factor}$$
  - Zoom 0–4: Coarse reduction (2.0px tolerance).
  - Zoom 5–9: Medium reduction (1.0px tolerance).
  - Zoom 10+: Fine detail (0.5px tolerance).
- **Douglas-Peucker**: Classic recursive polyline decimation (`ST_Simplify(geom, tolerance)`).
- **Topology-Preserving**: Ensures interior rings and adjacent boundaries do not invert or form self-intersections (`ST_SimplifyPreserveTopology(geom, tolerance)`).
- **None**: Delivers raw precision directly from the database table.

---

## 6. Enable In-Memory Tile Cache

- **Config Key**: `Server.CacheEnable`
- **Default**: `true`
- **Recommended**: `true` for all production environments

### What It Does
Enables the internal LRU (Least Recently Used) cache store. When clients request identical vector tiles (`/{db}/{table}/{z}/{x}/{y}.pbf`), the response is served directly from RAM without hitting the spatial database.

### Performance Comparison
| Mode | Response Latency | Database CPU Load | Network Throughput |
| :--- | :--- | :--- | :--- |
| **Cache HIT** | **0.4 &ndash; 1.5 ms** | **0% (No SQL executed)** | High (memory speed) |
| **Cache MISS** | 45 &ndash; 180 ms | 100% PostGIS execution | Dependent on DB |

---

## 7. Cache TTL (Time To Live)

- **Config Key**: `Server.CacheTTL`
- **Default**: `3600` seconds (1 hour)
- **Recommended Range**: `300` &ndash; `86400` seconds

### What It Does
Determines how long a rendered vector tile remains valid in memory before it expires and is refreshed on the next request.

### Choosing the Right TTL
- **Live IoT / Vehicle Tracking**: `30` &ndash; `120` seconds.
- **Daily Updated Data**: `3600` &ndash; `14400` seconds (1 &ndash; 4 hours).
- **Static Base Maps (Boundaries, Roads)**: `86400` seconds (24 hours).

Tile cache can also be manually purged on-demand via `POST /api/cache/purge`.

---

## 8. Enable gzip Compression

- **Config Key**: `Server.GzipEnable`
- **Default**: `true`
- **Recommended**: `true`

### What It Does
Inspects client request `Accept-Encoding: gzip` headers and dynamically compresses vector tile protobuf payloads, adding `Content-Encoding: gzip`.

### Efficiency
Mapbox Vector Tile `.pbf` payloads are Protocol Buffers. Because coordinates are varint-encoded, repetitive delta values compress exceptionally well:
- Uncompressed Tile: `142 KB`
- gzip Compressed Tile: `38 KB` (**~73% bandwidth reduction**)

---

## 9. Recommended Profiles & Presets

| Profile | Tile Size | Buffer | Max Features | Simplification | Cache TTL | Ideal Use Case |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **Production Standard** | `4096` | `256` | `10,000` | `adaptive` | `3600s` | Standard web maps, balanced fidelity |
| **High Density / Cadastre** | `4096` | `128` | `25,000` | `topology-preserving` | `7200s` | Parcel boundaries, building lots |
| **Mobile / Low Latency** | `2048` | `64` | `5,000` | `douglas-peucker` | `14400s` | Low-bandwidth mobile mapping |
| **Real-time IoT Telemetry** | `4096` | `64` | `15,000` | `none` | `30s` | Live GPS fleet tracking, sensors |

---

## 10. Updating Settings via REST API

All settings can be fetched and modified programmatically. Protected API requests require the `X-API-Key` header:

### Get Current Runtime Settings
```bash
curl -s http://localhost:17800/api/settings \
  -H "X-API-Key: your-api-key"
```

### Update Settings
```bash
curl -X POST http://localhost:17800/api/settings \
  -H "Content-Type: application/json" \
  -H "X-API-Key: your-api-key" \
  -d '{
    "default_tile_size": 4096,
    "buffer": 256,
    "max_features": 10000,
    "max_vertices": 500000,
    "simplification": "adaptive",
    "cache_enabled": true,
    "cache_ttl": 3600,
    "gzip_enabled": true,
    "api_key": "your-api-key"
  }'
```

### Purge Tile Cache
```bash
curl -X POST http://localhost:17800/api/cache/purge \
  -H "X-API-Key: your-api-key"
```
