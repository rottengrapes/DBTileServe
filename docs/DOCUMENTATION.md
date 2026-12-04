# Technical Documentation: Custom Multi-Database Spatial Tile Server (`dbtile_serve`)

This document provides a comprehensive technical overview of the custom spatial tile server implementation residing in `/opt/RG/vistastore/dbtile_serve`. It details feature comparisons with the official Crunchy Data `pg_tileserv`, system architecture, external dependencies, dynamic database connection management, end-to-end tile generation flows, code mappings, performance benchmarking, multi-database instance configuration, full API endpoints with request/response samples, and current limitations.

---

## 1. Official `pg_tileserv` Feature Comparison

The official Crunchy Data `pg_tileserv` is designed exclusively for PostgreSQL/PostGIS. Our custom implementation (`dbtile_serve`) extends this paradigm to support multiple spatial database engines (**PostgreSQL, MySQL, SQL Server, and MongoDB**).

### Feature Comparison Matrix

| Feature | Official `pg_tileserv` | Custom `dbtile_serve` | Support Status | Notes / Implementation Differences |
| :--- | :--- | :--- | :--- | :--- |
| **PostgreSQL / PostGIS Support** | Yes | Yes | **Fully Supported** | Uses native PostGIS `ST_AsMVTGeom` & `ST_AsMVT`. |
| **MySQL 8+ Support** | No | Yes | **Custom Feature** | Converts MySQL WKB geometries to MVT via `orb`. |
| **SQL Server Support** | No | Yes | **Custom Feature** | Queries `geometry`/`geography` WKB and packages into MVT. |
| **MongoDB (GeoJSON/2dsphere)** | No | Yes | **Custom Feature** | Queries GeoJSON 2dsphere index & serializes to MVT. |
| **Table / Layer Discovery** | Yes (`public` / all schemas) | Yes | **Fully Supported** | Auto-discovers spatial tables across all registered DBs. |
| **Function Layers** | Yes (SQL functions returning MVT) | Yes (PostgreSQL only) | **Partially Supported** | Function layers supported for Postgres; not applicable for MySQL/Mongo. |
| **Tile Coordinates (`/z/x/y.pbf`)** | Yes | Yes | **Fully Supported** | Standard Web Mercator (EPSG:3857) tiling scheme. |
| **Catalog Metadata (`/index.json`)** | Yes | Yes | **Fully Supported** | Returns JSON list of all discovered layers across all DBs. |
| **Layer Detail Endpoint (`/{layer}.json`)** | Yes | Yes | **Fully Supported** | Returns geometry type, properties schema, and extent bounds. |
| **HTML Catalog & Layer Preview** | Yes | Yes | **Fully Supported** | Custom MapLibre GL UI (`test.html` and `preview-table.html`). |
| **Query Filtering (`?filter=`)** | Yes | Yes | **Fully Supported** | Appends sanitized SQL `WHERE` / BSON query clauses. |
| **Property Selection (`?properties=`)** | Yes | Yes | **Fully Supported** | Filters feature properties returned in MVT protobuf. |
| **Feature Limit (`?limit=`)** | Yes | Yes | **Fully Supported** | Appends `LIMIT` / `TOP` / `cursor.Limit()`. |
| **Buffer & Resolution Tuning** | Yes (`?buffer=`, `?resolution=`) | Yes | **Fully Supported** | Dynamic pixel buffer and coordinate resolution (default 4096). |
| **HTTP Caching / Cache-Control** | Yes (`CacheTTL`) | Yes | **Fully Supported** | Configurable TTL header via `config.toml`. |
| **CORS / Cross-Origin Header** | Yes | Yes | **Fully Supported** | Global CORS handling for web client connections. |

---

## 2. System Architecture

`dbtile_serve` is built using Go. It abstracts spatial database backends behind a unified `SpatialDatabase` interface, allowing a single HTTP engine to dynamically serve MVT vector tiles from PostgreSQL, MySQL, SQL Server, and MongoDB simultaneously.

```
┌──────────────────────────────────────────────────────────────────────────────────────────────────┐
│                                   HTTP Explorer Client / MapLibre GL                            │
└────────────────────────────────────────────────┬─────────────────────────────────────────────────┘
                                                 │ HTTP Requests
                                                 ▼
┌──────────────────────────────────────────────────────────────────────────────────────────────────┐
│                                 dbtile_serve Router (Gorilla Mux)                                │
│                                         [Port: 17800]                                            │
├──────────────────────────────────────────────────────────────────────────────────────────────────┤
│ Catalog & Metadata API:                                                                          │
│  - GET /index.html (HTML Explorer)           - GET /index.json (JSON Catalog)                    │
│  - GET /{layer_id}.html (Layer Preview)      - GET /{layer_id}.json (Layer Metadata)             │
│                                                                                                  │
│ OGC API - Collections & Databases:                                                               │
│  - GET /ogc (Landing Page)                   - GET /ogc/conformance (Conformance)                │
│  - GET /ogc/collections (All DBs Union)      - GET /ogc/collections/{collectionId}/items (Features)│
│  - GET /ogc/collections/{id} (Table Info)    - GET /ogc/collections/catalog (Collections Catalog)│
│  - GET /ogc/databases (All Databases)        - GET /ogc/databases/{database} (Database Info)    │
│  - GET /ogc/records (All Records GeoJSON)    - GET /ogc/records/{recordId} (Single Record)       │
│  - GET /ogc/collections/{id}/queryables      - GET /ogc/api (OpenAPI 3.0 Spec)                   │
│                                                                                                  │
│ Dynamic Connection Management API:                                                               │
│  - POST /api/connections                     - DELETE /api/connections/{db}                      │
│  - POST /api/connections/{db}/refresh         - POST /api/connections/refresh                     │
│                                                                                                  │
│ Runtime Settings Management API:                                                                 │
│  - GET /api/settings                         - POST /api/settings                                │
│                                                                                                  │
│ Tile Endpoint:                                                                                   │
│  - GET /{layer_id}/{z}/{x}/{y}.pbf (MVT Binary Tile)                                             │
└────────────────────────────────────────────────┬─────────────────────────────────────────────────┘
                                                 │ Internal Routing
                                                 ▼
┌──────────────────────────────────────────────────────────────────────────────────────────────────┐
│                                      Database Factory Registry                                   │
│                                                                                                  │
│  ┌──────────────────────────┐ ┌──────────────────────┐ ┌──────────────────────┐ ┌───────────────┐ │
│  │   PostgreSQLAdapter      │ │     MySQLAdapter     │ │   SQLServerAdapter   │ │MongoDBAdapter │ │
│  │ (pgxpool / PostGIS native│ │(database/sql + orb)  │ │(database/sql + orb)  │ │ (mongo + orb) │ │
│  └─────────────┬────────────┘ └──────────┬───────────┘ └──────────┬───────────┘ └───────┬───────┘ │
└────────────────┼─────────────────────────┼────────────────────────┼───────────────────┼─────────┘
                 │                         │                        │                   │
                 ▼                         ▼                        ▼                   ▼
        ┌──────────────────┐      ┌──────────────────┐     ┌──────────────────┐ ┌─────────────────┐
        │    PostgreSQL    │      │     MySQL 8      │     │    SQL Server    │ │     MongoDB     │
        │    (PostGIS)     │      │    Database      │     │     Database     │ │    Database     │
        └──────────────────┘      └──────────────────┘     └──────────────────┘ └─────────────────┘
```

---

## 3. Complete API Reference with Dummy Requests & Responses

### A. Dynamic Connection Management APIs

#### 1. Register Database Connection (`POST /api/connections`)
Dynamically initializes and registers a new database connection pool and discovers its spatial layers at runtime.

- **Request**:
  ```http
  POST /api/connections HTTP/1.1
  Host: localhost:17800
  Content-Type: application/json

  {
    "id": "postgres_analytics",
    "type": "postgres",
    "connection": "postgresql://postgres:postgres@localhost:15432/vistastore?sslmode=disable"
  }
  ```
- **Response (`200 OK`)**:
  ```json
  {
    "status": "success",
    "message": "Database 'postgres_analytics' registered successfully"
  }
  ```

#### 2. Remove Database Connection (`DELETE /api/connections/{db}`)
Closes the connection pool for a registered database and unregisters all its spatial layers from the tile catalog.

- **Request**:
  ```http
  DELETE /api/connections/postgres_analytics HTTP/1.1
  Host: localhost:17800
  ```
- **Response (`200 OK`)**:
  ```json
  {
    "status": "success",
    "message": "Database 'postgres_analytics' deleted successfully"
  }
  ```

#### 3. Refresh Database Connection (`POST /api/connections/{db}/refresh`)
Re-scans the specified database for new or modified spatial tables/views, updates layer definitions, and purges stale tile cache entries.

- **Request**:
  ```http
  POST /api/connections/postgres_analytics/refresh HTTP/1.1
  Host: localhost:17800
  ```
- **Response (`200 OK`)**:
  ```json
  {
    "status": "success",
    "message": "Connection 'postgres_analytics' refreshed successfully with 15 spatial layers",
    "id": "postgres_analytics",
    "type": "postgres",
    "layer_count": 15,
    "layers": ["postgres_analytics.public.roads", "postgres_analytics.public.parcels"]
  }
  ```

#### 4. Refresh All Database Connections (`POST /api/connections/refresh`)
Re-scans all active and stored databases, discovers all spatial layers, and invalidates the tile cache across all backends.

- **Request**:
  ```http
  POST /api/connections/refresh HTTP/1.1
  Host: localhost:17800
  ```
- **Response (`200 OK`)**:
  ```json
  {
    "status": "success",
    "message": "Refreshed 4 connections with 42 total spatial layers",
    "connection_count": 4,
    "layer_count": 42
  }
  ```

---

### B. Catalog & Layer Metadata APIs

#### 5. Global Layer Catalog (`GET /index.json`)
Returns a JSON list of all spatial layers discovered across all active database backends.

- **Request**:
  ```http
  GET /index.json HTTP/1.1
  Host: localhost:17800
  Accept: application/json
  ```
- **Response (`200 OK`)**:
  ```json
  [
    {
      "type": "table",
      "id": "postgres_db.public.roads_chennai",
      "name": "roads_chennai",
      "schema": "public",
      "description": "Spatial layer roads_chennai",
      "detailurl": "http://localhost:17800/postgres_db.public.roads_chennai.json"
    },
    {
      "type": "table",
      "id": "mysql_db.vistastore.roads_nashik",
      "name": "roads_nashik",
      "schema": "vistastore",
      "description": "Spatial layer roads_nashik",
      "detailurl": "http://localhost:17800/mysql_db.vistastore.roads_nashik.json"
    },
    {
      "type": "table",
      "id": "sqlserver_db.dbo.roads_delhi",
      "name": "roads_delhi",
      "schema": "dbo",
      "description": "Spatial layer roads_delhi",
      "detailurl": "http://localhost:17800/sqlserver_db.dbo.roads_delhi.json"
    },
    {
      "type": "table",
      "id": "mongodb_db.roads_mumbai",
      "name": "roads_mumbai",
      "schema": "",
      "description": "Spatial layer roads_mumbai",
      "detailurl": "http://localhost:17800/mongodb_db.roads_mumbai.json"
    }
  ]
  ```

#### 4. Single Layer Detail Metadata (`GET /{layer_id}.json`)
Returns schema properties, geometry type, SRID, tile URL pattern, and Web Mercator bounding box extents for a specific spatial layer.

- **Request**:
  ```http
  GET /postgres_db.public.roads_chennai.json HTTP/1.1
  Host: localhost:17800
  Accept: application/json
  ```
- **Response (`200 OK`)**:
  ```json
  {
    "id": "postgres_db.public.roads_chennai",
    "schema": "public",
    "name": "roads_chennai",
    "description": "Spatial layer roads_chennai",
    "geometrytype": "LineString",
    "srid": 4326,
    "extent": [
      79.9414,
      12.9249,
      80.2824,
      13.1147
    ],
    "bounds": [
      -20037508.3427892,
      -20037508.3427892,
      20037508.3427892,
      20037508.3427892
    ],
    "properties": [
      {
        "name": "id",
        "type": "integer",
        "description": "Column id"
      },
      {
        "name": "name",
        "type": "string",
        "description": "Column name"
      }
    ],
    "tileurl": "http://localhost:17800/postgres_db.public.roads_chennai/{z}/{x}/{y}.pbf"
  }
  ```

---

### C. Vector Tile Generation API

#### 5. MVT PBF Tile Endpoint (`GET /{layer_id}/{z}/{x}/{y}.pbf`)
Generates and returns binary Mapbox Vector Tile (MVT) protobuf tile data for the specified tile coordinates `(z, x, y)`.

- **Request**:
  ```http
  GET /postgres_db.public.roads_chennai/12/2961/1874.pbf?limit=1000&resolution=4096&buffer=256 HTTP/1.1
  Host: localhost:17800
  Accept: application/x-protobuf
  ```
- **Response (`200 OK`)**:
  ```http
  HTTP/1.1 200 OK
  Content-Type: application/vnd.mapbox-vector-tile
  Content-Length: 1428
  Cache-Control: max-age=3600

  [Binary Protobuf Stream Bytes: 0x1a 0x94 0x0b 0x0a 0x0e ...]
  ```

---

### D. System Health & Monitoring APIs

#### 6. System Health Check (`GET /health`)
Verifies tile server health and database readiness.

- **Request**:
  ```http
  GET /health HTTP/1.1
  Host: localhost:17800
  ```
- **Response (`200 OK`)**:
  ```http
  HTTP/1.1 200 OK
  Content-Type: text/plain; charset=utf-8

  OK
  ```

#### 7. Prometheus Metrics (`GET /metrics`)
Exposes Prometheus metric counters and histograms for HTTP requests and tile generation durations.

- **Request**:
  ```http
  GET /metrics HTTP/1.1
  Host: localhost:17800
  ```
- **Response (`200 OK`)**:
  ```text
  # HELP pgtileserv_requests_total Total number of tile requests
  # TYPE pgtileserv_requests_total counter
  pgtileserv_requests_total{layer="postgres_db.public.roads_chennai"} 42
  # HELP pgtileserv_request_duration_seconds Tile request duration in seconds
  # TYPE pgtileserv_request_duration_seconds histogram
  pgtileserv_request_duration_seconds_bucket{layer="postgres_db.public.roads_chennai",le="0.005"} 38
  ```

---

### E. Runtime Settings Management APIs

#### 8. Retrieve Server Settings (`GET /api/settings`)
Returns current server runtime settings (tile size, buffer, max features, vertices, cache, TTL, gzip).

- **Request**:
  ```http
  GET /api/settings HTTP/1.1
  Host: localhost:17800
  ```
- **Response (`200 OK`)**:
  ```json
  {
    "status": "success",
    "settings": {
      "tile_size": 4096,
      "buffer": 64,
      "max_features": 10000,
      "max_vertices": 500000,
      "simplification": "adaptive",
      "cache_enable": true,
      "cache_ttl": 3600,
      "gzip_enable": true
    }
  }
  ```

#### 9. Update & Persist Server Settings (`POST /api/settings`)
Updates runtime configuration in memory, persists to SQLite database across restarts, resets cache TTL, and flushes tile cache for immediate effect.

- **Request**:
  ```http
  POST /api/settings HTTP/1.1
  Host: localhost:17800
  Content-Type: application/json

  {
    "tile_size": 4096,
    "buffer": 128,
    "max_features": 25000,
    "max_vertices": 500000,
    "simplification": "adaptive",
    "cache_enable": true,
    "cache_ttl": 7200,
    "gzip_enable": true
  }
  ```
- **Response (`200 OK`)**:
  ```json
  {
    "status": "success",
    "message": "Settings saved and applied successfully across all database layers",
    "settings": {
      "tile_size": 4096,
      "buffer": 128,
      "max_features": 25000,
      "max_vertices": 500000,
      "simplification": "adaptive",
      "cache_enable": true,
      "cache_ttl": 7200,
      "gzip_enable": true
    }
  }
  ```

---

### F. Authentication & API Key Security

#### 10. Authentication & Security Architecture Overview
`dbtile_serve` incorporates multi-tiered authentication:
- **API Key Authentication**: All application APIs (`/api/connections`, `/api/stats`, `/api/settings`, `/api/cache/purge`, etc.) require a standard header:
  ```http
  X-API-Key: <API_KEY>
  ```
  Missing or invalid API keys return `401 Unauthorized` (`{"status": "error", "error": "Unauthorized: Missing or invalid API key"}`).
- **Application UI Authentication**: Console dashboard access (`/` and `/index.html`) requires session authentication via credentials configured in `.env` (`USERNAME` and `PASSWORD`). Unauthenticated visitors are automatically redirected to `/login`.
- **Authentication Exclusions**:
  - `GET /index.json`: Publicly accessible without authentication.
  - **Layers Endpoints & Pages**: Layer preview pages (`/{name}.html`), Layer TileJSON metadata (`/{name}.json`), Layers API (`/api/layers`), and vector tile endpoints (`/tiles/...`, `/{z}/{x}/{y}.pbf`) remain completely public without authentication.
- **Dynamic API Key Management**: The application API key can be dynamically updated via the Settings UI or `POST /api/settings`. Updates immediately persist to `.env` on disk and SQLite, with instant live enforcement across all endpoints without requiring server restart.

#### 11. Login Endpoint (`POST /login` or `POST /api/auth/login`)
- **Request (JSON or Form)**:
  ```http
  POST /login HTTP/1.1
  Host: localhost:17800
  Content-Type: application/json

  {
    "username": "admin",
    "password": "your-password"
  }
  ```
- **Response (`200 OK`)**:
  ```json
  {
    "status": "success",
    "message": "Authenticated successfully",
    "token": "49f0f92b7c...",
    "api_key": "your-api-key"
  }
  ```
  *(Sets HTTP-Only `session_id` cookie and `dbtile_api_key` cookie)*

#### 12. Logout Endpoint (`GET /logout` or `POST /logout`)
Clears user session and redirects to `/login`.

---

### B. OGC API - Records (Part 1: Core Standard)

`dbtile_serve` exposes all discovered spatial layers across all connected databases (PostgreSQL, MySQL, SQL Server, and MongoDB) through standard **OGC API - Records** REST endpoints.

#### 1. Landing Page (`GET /ogc`)
The entry point providing navigational links to conformance, collections, and record search.
- **Request**: `GET /ogc`
- **Response (`200 OK`)**:
  ```json
  {
    "title": "dbtile_serve OGC API - Records",
    "description": "OGC API - Records catalog service exposing spatial vector layers across PostgreSQL, MySQL, SQL Server, and MongoDB.",
    "links": [
      { "rel": "self", "type": "application/json", "href": "http://localhost:17800/ogc" },
      { "rel": "conformance", "type": "application/json", "href": "http://localhost:17800/ogc/conformance" },
      { "rel": "data", "type": "application/json", "href": "http://localhost:17800/ogc/collections" },
      { "rel": "records", "type": "application/geo+json", "href": "http://localhost:17800/ogc/records" }
    ]
  }
  ```

#### 2. Conformance Declaration (`GET /ogc/conformance` or `GET /conformance`)
Declares compliance with the OGC API - Records and OGC API - Common standards.
- **Request**: `GET /ogc/conformance`
- **Response (`200 OK`)**:
  ```json
  {
    "conformsTo": [
      "http://www.opengis.net/spec/ogcapi-records-1/1.0/conf/core",
      "http://www.opengis.net/spec/ogcapi-records-1/1.0/conf/json",
      "http://www.opengis.net/spec/ogcapi-records-1/1.0/conf/html",
      "http://www.opengis.net/spec/ogcapi-records-1/1.0/conf/sorting",
      "http://www.opengis.net/spec/ogcapi-records-1/1.0/conf/simple-query",
      "http://www.opengis.net/spec/ogcapi-common-1/1.0/conf/core",
      "http://www.opengis.net/spec/ogcapi-common-2/1.0/conf/collections"
    ]
  }
  ```

#### 3. Unified Collections & All-Tables Query (`GET /ogc/collections`)
By default, `GET /ogc/collections` returns the **union response of all tables across all connected databases**.
Each feature represents a discovered spatial table with its bounding box, database origin, schema, geometry type, SRID, column types, and navigation links.

- **Request**: `GET /ogc/collections`
- **Supported Query & Filter Parameters**:
  - `filter` / `cql_filter` / `filters`: CQL/CQL2 expressions evaluated against table metadata (e.g. `?filter=database = 'Testing_postgres' AND type = 'Point'`, supports `=`, `==`, `!=`, `<>`, `LIKE`, `ILIKE`, `IN`, `AND`, `OR`).
  - `database` / `db` / `dbname`: Filter by database connection ID.
  - `schema` / `schema_name`: Filter by database schema.
  - `table` / `table_name` / `name`: Filter by table name.
  - `type` / `geometry_type`: Filter by geometry type (`Point`, `Polygon`, `LineString`, `MultiPolygon`, etc.).
  - `srid` / `crs`: Filter by spatial reference identifier (e.g. `4326`).
  - `bbox`: Spatial bounding box filter `minx,miny,maxx,maxy` (only tables intersecting this bbox are returned).
  - `q` / `search` / `query`: Case-insensitive text search across table name, schema, database, description, and title.
  - `limit` & `offset` / `startindex`: Pagination controls (default `limit=0` returns all discovered tables).
  - `sortby`: Sort tables by `title`, `-title`, `table`, `-table`, `database`, `-database`, `schema`, `-schema`, `type`, `-type`, `id`, `-id`.
  - `format=collections`: Switch to standard OGC Collections catalog list (or query `/ogc/collections/catalog`).

- **Example Response (`200 OK`)**:
  ```json
  {
    "type": "FeatureCollection",
    "features": [
      {
        "type": "Feature",
        "id": "Testing_postgres.public.airports",
        "geometry": {
          "type": "Polygon",
          "coordinates": [[[-180.0, -90.0], [180.0, -90.0], [180.0, 90.0], [-180.0, 90.0], [-180.0, -90.0]]]
        },
        "properties": {
          "id": "Testing_postgres.public.airports",
          "title": "airports",
          "description": "Spatial vector layer airports in schema public from database Testing_postgres",
          "database": "Testing_postgres",
          "db_name": "Testing_postgres",
          "db": "Testing_postgres",
          "schema": "public",
          "table": "airports",
          "geometry_type": "Point",
          "srid": 4326,
          "fields": [
            { "name": "id", "type": "int4" },
            { "name": "ident", "type": "varchar" },
            { "name": "name", "type": "varchar" }
          ]
        },
        "links": [
          { "rel": "self", "type": "application/geo+json", "href": "http://localhost:17800/ogc/collections/Testing_postgres.public.airports" },
          { "rel": "items", "type": "application/geo+json", "href": "http://localhost:17800/ogc/collections/Testing_postgres.public.airports/items" },
          { "rel": "item", "type": "application/vnd.mapbox-vector-tile", "href": "http://localhost:17800/tiles/Testing_postgres.public.airports/{z}/{x}/{y}.pbf" }
        ]
      }
    ],
    "numberMatched": 1,
    "numberReturned": 1,
    "timeStamp": "2026-10-30T16:00:00Z"
  }
  ```

#### 4. Table Info vs Feature Rows Routing

The OGC Collections API strictly separates table metadata inspection from feature data queries:

* **Table Info Endpoint (`GET /ogc/collections/{table_id}`)**:
  - Returns detailed table metadata, bounding box geometry, schema, columns with data types, SRID, and links.
  - Supports identifier formats:
    - `{table_name}` (e.g. `airports`)
    - `{db}.{table_name}` (e.g. `Testing_postgres.airports`)
    - `{db}.{schema}.{table_name}` (e.g. `Testing_postgres.public.airports`)
    - Multi-segment paths: `GET /ogc/collections/{db}/{table}` or `GET /ogc/collections/{db}/{schema}/{table}`
  - If `{table_id}` matches a database connection name, returns the collection metadata for that database.

* **All Features Endpoint (`GET /ogc/collections/{table_id}/items`)**:
  - Returns all rows/features from the target table as a GeoJSON `FeatureCollection`.
  - Supports all querying and filtering parameters:
    - `filter` / `filters` / `cql_filter`: OGC CQL / SQL expressions on table attributes.
    - `?{column}={value}`: Direct property filters (e.g. `?type=large_airport`).
    - `bbox`: Spatial bounding box filter (`minx,miny,maxx,maxy`).
    - `datetime`: ISO 8601 timestamps and intervals.
    - `point` & `radius`: Distance/proximity search.
    - `q` / `search`: Full-text substring search.
    - `sortby`: Attribute sorting (`col`, `-col`).
    - `limit` & `offset`: Pagination (default `limit=0` returns all records).
  - Also accessible via multi-segment paths:
    - `GET /ogc/collections/{db}/{table}/items`
    - `GET /ogc/collections/{db}/{schema}/{table}/items`


#### 6. OGC Databases Routing (`/ogc/databases`)

* **`GET /ogc/databases`**: Lists all registered database connections with summary statistics and links.
* **`GET /ogc/databases/{database}`**: Returns metadata and collections summary for `{database}`.

#### 7. Single Feature by Record ID (`GET /ogc/collections/{table_id}/items/{recordId}`)
Retrieves an individual feature by its primary key ID from the specified layer:
```http
GET /ogc/collections/Testing_postgres.public.airports/items/2434 HTTP/1.1
```

#### 8. Collection Queryables (`GET /ogc/collections/{collectionId}/queryables` or `GET /ogc/queryables`)
Returns JSON Schema declaring the discoverable query attributes supported across the catalogue (`id`, `title`, `description`, `geometry_type`, `database`, `schema`, `table`, `q`, `bbox`).

---

## 4. Codebase Directory Mapping (`/opt/RG/vistastore/dbtile_serve`)

| File / Folder | Responsibility / Role |
| :--- | :--- |
| **`main.go`** | HTTP router initialization, `config.toml` & `.env` loading, API key validation middleware, UI session authentication, REST route registration, dynamic connection endpoints, settings persistence. |
| **`.env`** | Runtime environment credentials (`API_KEY`, `USERNAME`, `PASSWORD`). |
| **`assets/login.html`** | Dedicated login UI template with dark glassmorphic styling, error reporting, and credentials submission. |
| **`assets/index.html`** | Primary frontend interactive console with API key configuration in Settings, automated `X-API-Key` request injection, user profile pill, and logout controls. |
| **`config.toml`** | Configuration file specifying server port, coordinate bounds, and database DSN connections. |
| **`db/db.go`** | Core `SpatialDatabase` and `Layer` interfaces, `CalculateTileBounds`, and Mercator projection utilities. |
| **`db/postgres.go`** | PostgreSQL/PostGIS adapter using `pgxpool`, PostGIS native MVT generation, and function layer execution. |
| **`db/mysql.go`** | MySQL adapter handling `ST_AsBinary`, WKB parsing, CCW polygon bounding queries, and `orb` MVT packaging. |
| **`db/sqlserver.go`** | SQL Server adapter handling `STAsBinary`, T-SQL parameterization, and WKB MVT transformation. |
| **`db/mongodb.go`** | MongoDB spatial adapter handling `$geoWithin` queries and GeoJSON translation. |
| **`mvt.html`** | Standalone frontend interactive explorer dashboard using MapLibre GL JS for vector tile visualization. |
| **`assets/preview-table.html`** | Single-layer MapLibre GL preview template with dynamic WGS84 bounds auto-zooming. |
| **`docs/`** | Technical guides and documentation (`DOCUMENTATION.md`, `SETTINGS_GUIDE.md`, `dynamic_connections_guide.md`, `QUERY_PARAMETERS_GUIDE.md`, `developer_guide.md`). |

---

## 5. Official `pg_tileserv` Independence

**Official `pg_tileserv` is NOT required as a dependency.**
- `dbtile_serve` is a standalone Go application that compiles into a single executable binary.
- It directly manages native TCP database connections (`pgx`, `mysql`, `mssql`, `mongo-driver`).
- All MVT tile generation, layer discovery, REST routing, and MapLibre GL UI previews are completely self-contained.

---

## 6. Final Assessment & Summary

### Can `dbtile_serve` be considered a complete replacement for official `pg_tileserv`?

**YES, and it extends its capabilities significantly.**
`dbtile_serve` provides complete feature parity for PostgreSQL/PostGIS vector tile serving while adding native support for **MySQL, SQL Server, and MongoDB**, enabling unified spatial vector tile rendering across disparate database systems from a single application engine.
