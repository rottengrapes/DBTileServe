<p align="center">
  <img src="static/DBTileserv.svg" width="120" height="120" alt="DBTileServe Logo" />
</p>

<h1 align="center">DBTileServe</h1>

<p align="center">
  <strong>Unified Multi-Database Spatial Vector Tile Engine &amp; Web Console</strong><br>
  Serves on-the-fly Mapbox Vector Tiles (MVT/PBF) directly from PostgreSQL/PostGIS, MySQL, Microsoft SQL Server, and MongoDB.
</p>

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-blue.svg" alt="License"></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/Go-1.23+-00ADD8?logo=go" alt="Go Version"></a>
  <a href="Dockerfile"><img src="https://img.shields.io/badge/Docker-Ready-2496ED?logo=docker" alt="Docker Ready"></a>
  <img src="https://img.shields.io/badge/OGC%20API-Records%20Compliant-10b981" alt="OGC API Records">
  <img src="https://img.shields.io/badge/UI%20Themes-Light%20(Default)%20%7C%20Dark-0d949b" alt="Theme Support">
</p>

---

## Overview

**DBTileServe** is a lightweight, high-performance spatial vector tile server written in Go. It connects simultaneously to multiple spatial databases, dynamically extracts and simplifies vector geometries, and serves them on-the-fly as standard Mapbox Vector Tiles (`{z}/{x}/{y}.pbf`).

With an integrated administration web console, dynamic runtime connection management, OGC API - Records conformance, and an in-memory LRU tile cache, DBTileServe eliminates the need for heavyweight spatial server stacks.

---

## Key Features

* **Multi-Engine Spatial Support**: Connect natively to PostgreSQL/PostGIS, MySQL 8.0+, Microsoft SQL Server 2017+, and MongoDB 4.0+.
* **Dual-Engine Tile Generation**:
  * **Database-Accelerated**: Offloads MVT serialization directly to PostgreSQL/PostGIS using native `ST_AsMVT` queries.
  * **Pure-Go Geometric Processor**: Uses an internal concurrent geometry engine (`orb`) for MySQL, SQL Server, and MongoDB, performing coordinate clipping, Douglas-Peucker simplification, and tile quantization.
* **Dynamic Connection Management**: Add, update, test, refresh, and disconnect spatial databases at runtime via REST API or the Web UI without restarting the server. State persists across restarts in a lightweight SQLite database (`data/connections.db`).
* **Interactive Web Console**: Built-in dashboard (`/`) for browsing layers, previewing maps with OpenLayers, inspecting table schemas, and configuring system settings.
* **UI Theme Options (Light Default & Dark)**: Ships with a crisp White (Light) mode as the default on initial load, alongside an Obsidian Dark mode with instant toggle in the navigation header and settings panel.
* **In-Memory LRU Tile Cache**: Thread-safe in-memory caching with SHA-256 parameter hashing, dynamic TTL expiration, and runtime cache purge API (`POST /api/cache/purge`).
* **OGC API - Records Conformance**: Implements catalog endpoints (`/ogc`, `/collections`, `/records`) for standards-compliant metadata discovery.
* **Standalone Vector Tile Inspector (`mvt.html`)**: Lightweight client using MapLibre GL JS for rapid local verification.
* **Container Ready**: Production-grade multi-stage Docker build with health checks and Prometheus metrics (`/metrics`).

---

## Supported Spatial Databases

| Database | Minimum Version | Tile Generation Method | Spatial Query Type |
|---|---|---|---|
| **PostgreSQL / PostGIS** | 12+ / 3.0+ | Database-native `ST_AsMVT` & `ST_TileEnvelope` | `ST_Intersects` (GiST index) |
| **MySQL** | 8.0+ | Go Orb engine (WKB `ST_AsBinary`) | `MBRIntersects` (SPATIAL index) |
| **Microsoft SQL Server** | 2017+ | Go Orb engine (WKB `STAsBinary`) | `Filter()` (Spatial index) |
| **MongoDB** | 4.0+ | Go Orb engine (GeoJSON `$geoWithin`) | `2dsphere` spatial index |

---

## Directory Structure

```
dbtile_serve/
├── assets/                  # Web UI templates and static assets
│   ├── index.html           # Main administrative console & dashboard
│   ├── login.html           # Session authentication login screen
│   ├── preview-table.html   # Standalone table layer map viewer template
│   ├── preview-function.html# Standalone function layer viewer template
│   ├── settings-guide.html  # In-app settings and optimization guide
│   └── DBTileserv.svg       # Brand vector logo
├── config.toml              # Local server configuration
├── config.docker.toml       # Container-optimized configuration
├── data/                    # Persistent storage (SQLite dynamic connections & state)
│   ├── connections.db       # SQLite database storing registered connections
│   └── .gitkeep             # Git directory placeholder
├── db/                      # Database adapters and tile processing engine
│   ├── cache.go             # In-memory LRU tile caching layer
│   ├── conn_store.go        # SQLite dynamic connection persistence
│   ├── cql.go               # Common Query Language (CQL) filter parser
│   ├── db.go                # Core spatial interfaces and tile math
│   ├── mongodb.go           # MongoDB spatial adapter
│   ├── mysql.go             # MySQL spatial adapter
│   ├── options.go           # Query and spatial options definitions
│   ├── planner.go           # Spatial query execution planner
│   ├── postgres.go          # PostgreSQL / PostGIS adapter
│   ├── spatial_opt.go       # Spatial optimization and simplification
│   ├── sqlserver.go         # Microsoft SQL Server adapter
│   └── tile_processor.go    # Orb-based vector tile slicer & MVT encoder
├── docs/                    # Technical documentation and guides
│   ├── DOCUMENTATION.md     # Architectural specification and API reference
│   ├── QUERY_PARAMETERS_GUIDE.md # Spatial filtering, CQL, and query guide
│   ├── SETTINGS_GUIDE.md    # Guide for server configuration and UI settings
│   ├── WEBINAR_DOC.md       # 40-minute webinar script and presentation
│   ├── WEBINAR_GUIDE.md     # Webinar master reference and demo playbook
│   ├── developer_guide.md   # Developer guide & full REST API reference
│   └── dynamic_connections_guide.md # Dynamic REST connection API documentation
├── static/                  # Static media assets
│   ├── DBTileserv.png       # Official DBTileServe PNG logo
│   └── DBTileserv.svg       # Official DBTileServe vector SVG logo
├── .env                     # Local environment variables (ignored by git)
├── .env.example             # Template for environment configuration
├── .gitignore               # Git version control exclusions
├── CONTRIBUTING.md          # Open-source contribution guidelines
├── Dockerfile               # Production multi-stage Alpine container build
├── docker-compose.yml       # Production deployment service configuration
├── LICENSE                  # Apache 2.0 open-source license
├── Makefile                 # Development and build lifecycle tasks
├── SECURITY.md              # Vulnerability disclosure policy
├── go.mod                   # Go module definition
├── go.sum                   # Go module checksums
├── main.go                  # Application entry point, router, and middleware
└── mvt.html                 # Standalone MapLibre GL MVT test client
```

---

## Quickstart

### 1. Configuration (`.env`)

Copy the configuration template:

```bash
cp .env.example .env
```

Configure your environment settings in `.env`:

```bash
# ------------------------------------------------------------------------------
# 1. Authentication & Security
# ------------------------------------------------------------------------------
API_KEY=your_secure_api_key_here
ADMIN_USERNAME=admin
ADMIN_PASSWORD=Admin@4321

# ------------------------------------------------------------------------------
# 2. Server & Port Exposure
# ------------------------------------------------------------------------------
# Host port exposed for the application (default: 17800, e.g. 4500)
EXPOSE_PORT=17800

# ------------------------------------------------------------------------------
# 3. Observability & Cache
# ------------------------------------------------------------------------------
DEBUG=false
ENABLE_METRICS=true
HEALTH_ENDPOINT=/health
CACHE_TTL=60
CACHE_ENABLE=true      # Redis is built into the image (dbtileserve_redis); REDIS_URL only for your own Redis
ENABLE_GZIP=true
```

---

### 2. Run with Docker Compose (Recommended)

Start DBTileServe with Docker Compose:

```bash
# Start container in background
docker compose up --build -d

# View real-time logs
docker compose logs -f

# Stop container
docker compose down
```

The service will automatically map the container port `7800` to your host's configured `EXPOSE_PORT`:
* **Web Console**: `http://localhost:17800/` (or `http://localhost:<EXPOSE_PORT>/`)
* **Health Check**: `http://localhost:17800/health`
* **Prometheus Metrics**: `http://localhost:17800/metrics`
* **OGC Catalog**: `http://localhost:17800/ogc`

---

### 3. Build & Run as Standalone Go Binary

To compile and execute natively on your host:

```bash
# Compile binary
make build

# Run application
make run
```

---

## Environment Variables Reference

| Variable | Default | Description |
|---|---|---|
| `EXPOSE_PORT` | `17800` | Host port exposed for DBTileServe (mapped in Docker Compose or read directly by the binary). |
| `API_KEY` | *(None)* | Secret token required for administrative REST APIs (`/api/connections`, `/api/settings`, `/api/cache/purge`). Passed via `X-API-Key` header. |
| `ADMIN_USERNAME` | `admin` | Username for web console session login (`/login`). |
| `ADMIN_PASSWORD` | `Admin@4321` | Password for web console session login. |
| `DEBUG` | `false` | Enable verbose trace-level logging. |
| `ENABLE_METRICS` | `true` | Expose Prometheus metrics at `/metrics`. |
| `HEALTH_ENDPOINT` | `/health` | Path for container liveness and health probes. |
| `CACHE_TTL` | `60` | In-memory tile cache time-to-live in seconds. |
| `CACHE_ENABLE` | `true` | Tile cache on/off (memory L1 + Redis L2). `false` = every tile from the database, no Redis. Older names `TILE_CACHE_ENABLED` / `ENABLE_CACHE` apply only when it is unset. |
| `ENABLE_GZIP` | `true` | Enable or disable gzip compression for tile responses. |
| `CONNECTIONS_DB` | `./data/connections.db` | Filepath for the SQLite metadata database storing dynamic connections. |
| `DEFAULT_RESOLUTION` | `4096` | Extent resolution coordinate grid for MVT tiles (typically 4096). |
| `DEFAULT_BUFFER` | `256` | Tile boundary buffer in pixels to prevent edge clipping artifacts. |
| `MAX_FEATURES_PER_TILE` | `50000` | Safety limit for maximum features encoded per tile (`MAX_FEATURES` is not read). |
| `MAX_VERTICES` | `500000` | Safety budget for maximum vertices encoded per tile. |
| `SIMPLIFICATION` | `adaptive` | Douglas-Peucker simplification mode (`none`, `fixed`, `adaptive`). |
| `MVT_LAYER_ALIASES` | `false` | When `false`, each tile has one MVT layer named after the table (the `source_layer` in `/index.json`). `true` also repeats the features under the legacy alias names (`<db>.<schema>.<table>`, `<schema>.<table>`, `default`, …); each alias is a full copy, so tiles get several times larger. |
| `TILE_CACHE_ENABLED` | `= ENABLE_CACHE` | Older name of `CACHE_ENABLE`. |
| `TILE_CACHE_TTL` | `= CACHE_TTL` | Cached tile lifetime (seconds, or `1h` / `30m`). |
| `TILE_MEMORY_CACHE_MAX_SIZE` | `256MB` | L1 memory budget (LRU eviction). |
| `REDIS_URL` | *(empty)* | Empty: the image's own Redis, **dbtileserve_redis**, is the L2 cache (unix socket inside the container, no TCP port, so it never touches another Redis). Set (e.g. `redis://my-redis:6379/0`): that Redis is used and dbtileserve_redis is not started. |
| `EMBEDDED_REDIS_MAXMEMORY` | `256mb` | Memory budget of dbtileserve_redis (LRU eviction, no persistence). |
| `EMBEDDED_REDIS` | `true` | `false` = no dbtileserve_redis, memory cache only. |
| `TILE_SINGLEFLIGHT_ENABLED` | `true` | One database query for concurrent requests of the same uncached tile. |
| `TILE_MAX_CONCURRENCY` | `2 × DB pool` | Max tiles generated at once; cache hits are never limited. |
| `TILE_QUERY_TIMEOUT` | `30s` | Tile generation timeout (504 when exceeded). |
| `TILE_COMPRESSION_ENABLED` | `= ENABLE_GZIP` | Store tiles gzip-compressed once; serve them as-is to gzip clients. |
| `TILE_SIMPLIFICATION_ENABLED` | `true` | Zoom-based simplification for MySQL / SQL Server / MongoDB tiles. |
| `TILE_HTTP_MAX_AGE` / `TILE_HTTP_CACHE_CONTROL` | `= CACHE_TTL` | Browser/CDN caching of tiles; ETag + `If-None-Match` (304) always on. |
| `DB_POOL_MAX_SIZE` / `DB_POOL_MIN_SIZE` | `8` / `1` | Connection pool per database, all adapters (legacy: `DB_MAX_OPEN_CONNS`). |
| `DB_CONNECT_TIMEOUT` | `10s` | Connection timeout for new pool connections. |

---

## Vector Tile URL Formats

Once a database is connected, tiles can be consumed directly by web mapping libraries (MapLibre GL JS, Mapbox GL JS, OpenLayers, Leaflet):

* **Single-Table / Global Layers**:
  ```
  http://localhost:17800/tiles/{table}/{z}/{x}/{y}.pbf
  ```
* **Connection-Scoped Layers**:
  ```
  http://localhost:17800/tiles/{connection_id}/{table}/{z}/{x}/{y}.pbf
  http://localhost:17800/tiles/{connection_id}/{schema}/{table}/{z}/{x}/{y}.pbf
  ```
* **With Attribute Filtering**:
  ```
  http://localhost:17800/tiles/public.parcels/{z}/{x}/{y}.pbf?status=active&min_area=500
  ```
* **With CQL Filtering**:
  ```
  http://localhost:17800/tiles/public.parcels/{z}/{x}/{y}.pbf?cql_filter=zoning='commercial' AND area > 1000
  ```

---

## OGC API & Feature REST Endpoints

DBTileServe provides full OGC API - Records and Features endpoints for querying tables, schemas, metadata, and raw GeoJSON features across all connected databases:

* **Unified Tables Catalog (Union of all DBs)**:
  ```http
  GET /ogc/collections
  ```
  *Supports full filtering*: `filter` / `cql_filter` (CQL expressions, e.g. `?filter=database = 'Testing_postgres' AND type = 'Point'`), `database`, `schema`, `table`, `type`, `srid`, `bbox`, `q` (search), `limit`, `offset`, and `sortby`.
  *(For standard collections metadata catalog, query `GET /ogc/collections/catalog` or `?format=collections`)*

* **Table Info / Metadata**:
  ```http
  GET /ogc/collections/{table_id}
  GET /ogc/collections/{db}/{table}
  GET /ogc/collections/{db}/{schema}/{table}
  ```
  *Returns table schema, column definitions, data types, bounding box, geometry type, and links.*

* **Table Features / Rows (GeoJSON)**:
  ```http
  GET /ogc/collections/{table_id}/items
  GET /ogc/collections/{db}/{table}/items
  GET /ogc/collections/{db}/{schema}/{table}/items
  GET /ogc/collections/{table_id}/items/{record_id}
  ```
  *Supports full filtering*: CQL filters (`filter=...`), bounding box (`bbox=...`), datetime, attribute filters (`?col=val`), proximity (`point=&radius=`), and sorting.

* **OGC Databases Endpoints (`/ogc/databases`)**:
  ```http
  GET /ogc/databases                              # Returns all registered databases
  GET /ogc/databases/{database}                   # Returns metadata for a specific database
  ```

---

Open [mvt.html](mvt.html) in any modern browser to test and inspect vector tile output without external dependencies:

```
file:///opt/RG/dbtile_serve/mvt.html?layer=public.my_table&host=http://localhost:17800
```

---

## Documentation Index

Explore comprehensive technical documentation in the [`docs/`](docs/) directory:

* [**OGC API & Feature Records Documentation**](docs/OGC_API_DOCUMENTATION.md): Complete guide for OGC collections, connections, tables, features GeoJSON, and all filter parameter keys (`filter`, `filters`, `cql_filter`, `bbox`, `datetime`, `q`, `sortby`, etc.).
* [**Query Parameters Guide**](docs/QUERY_PARAMETERS_GUIDE.md): Comprehensive reference for spatial filters, CQL expressions, clipping, and pagination in vector tiles.
* [**Developer Guide & API Reference**](docs/developer_guide.md): Complete guide for connection management, tile endpoints, server telemetry, and frontend recipes.
* [**Technical Documentation & Specification**](docs/DOCUMENTATION.md): Complete architectural specification and OGC API - Records compliance.
* [**Performance & Caching Guide**](docs/PERFORMANCE.md): Request lifecycle, two-level tile cache, invalidation and warming APIs, tuning, and the benchmark against Martin and GeoServer.
* [**Settings & Configuration Guide**](docs/SETTINGS_GUIDE.md): Guide covering server parameters, caching strategies, and safety budgets.
* [**Dynamic Connections Guide**](docs/dynamic_connections_guide.md): How to add, update, test, and remove database connections via REST API and Web UI.

---

## Contributing

Contributions are welcome! Please review [CONTRIBUTING.md](CONTRIBUTING.md) before submitting pull requests, and see [SECURITY.md](SECURITY.md) for security reporting procedures.

---

## License

This project is licensed under the **Apache License, Version 2.0**. See the [LICENSE](LICENSE) file for details.
