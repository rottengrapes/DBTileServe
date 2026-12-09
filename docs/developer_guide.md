# DBTileServe — Developer Guide & API Reference

Welcome to the comprehensive **Developer Guide & API Reference** for `DBTileServe`. This single-source guide documents the complete HTTP REST API surface, database connection lifecycles, vector tile generation, tile caching & warming, layer discovery, OGC & Feature Records APIs, server management, and integration patterns.

> **Postman Collection:** Import [DBTileServe.postman_collection.json](./DBTileServe.postman_collection.json) for ready-to-run requests covering every endpoint below.

---

## Table of Contents
1. [Architecture & Design Overview](#1-architecture--design-overview)
2. [Authentication & Security](#2-authentication--security)
3. [Connection Management APIs](#3-connection-management-apis)
   - [3.1 List Connections (`GET /api/connections`)](#31-list-connections)
   - [3.2 Get Connection Details (`GET /api/connections/{id}`)](#32-get-connection-details)
   - [3.3 Add Connection (`POST /api/connections`)](#33-add-connection)
   - [3.4 Edit / Update Connection (`PUT|POST /api/connections/{id}/edit`)](#34-edit--update-connection)
   - [3.5 Refresh Connection (`POST|GET /api/connections/{id}/refresh`)](#35-refresh-connection)
   - [3.6 Refresh All Connections (`POST|GET /api/connections/refresh`)](#36-refresh-all-connections)
   - [3.7 Delete Connection (`DELETE|POST /api/connections/{id}`)](#37-delete-connection)
   - [3.8 Test Connection (`POST /api/connections/test`)](#38-test-connection)
4. [Database Connection Payload Specifications](#4-database-connection-payload-specifications)
   - [PostgreSQL / PostGIS](#41-postgresql--postgis)
   - [MySQL 8.0+](#42-mysql-80)
   - [Microsoft SQL Server](#43-microsoft-sql-server)
   - [MongoDB](#44-mongodb)
5. [Vector Tile & Layer APIs](#5-vector-tile--layer-apis)
   - [Catalog Index (`GET /index.json`)](#51-catalog-index)
   - [Layer Detail TileJSON (`GET /{layer}.json`)](#52-layer-detail-tilejson)
   - [Mapbox Vector Tile (`GET /{layer}/{z}/{x}/{y}.pbf`)](#53-mapbox-vector-tile-mvt)
   - [HTML Layer Preview (`GET /{layer}.html`)](#54-html-layer-preview)
   - [Layers Catalog API (`GET /api/layers`)](#55-layers-catalog-api)
6. [Server Telemetry, Caching & Operational APIs](#6-server-telemetry--operational-apis)
   - [Server Stats (`GET /api/stats`)](#61-server-stats)
   - [Tile Cache Stats, Invalidation, Purge & Warming (`/api/cache/*`)](#62-tile-cache-purge)
   - [Settings API (`GET|POST /api/settings`)](#63-settings-api)
   - [Health Check & Prometheus Metrics (`GET /health`, `GET /metrics`)](#64-health-check--prometheus-metrics)
   - [OGC API - Features & Records (`/ogc/*`, `/collections/*`)](#65-ogc-api---records)
   - [Feature Records API (`GET /api/records/*`)](#66-feature-records-api-geojson--cql)
   - [UI & Built-in Documentation Endpoints](#67-ui--built-in-documentation-endpoints)
7. [Client Integration Recipes](#7-client-integration-recipes)
   - [cURL Command Reference](#71-curl-command-reference)
   - [Python / Django Synchronization Hooks](#72-python--django-synchronization-hooks)
   - [JavaScript / Fetch Example](#73-javascript--fetch-example)
8. [Error Handling & HTTP Status Codes](#8-error-handling--http-status-codes)

---

## 1. Architecture & Design Overview

`DBTileServe` is a high-throughput spatial vector tile server written in Go. It connects natively to spatial databases and generates Mapbox Vector Tiles (MVT / `.pbf`) on-the-fly.

```
                           +-------------------------------------+
                           |            HTTP Client              |
                           |  (MapLibre, Web UI, cURL, Django)   |
                           +------------------+------------------+
                                              |
                                              v
                           +-------------------------------------+
                           |        Gorilla Mux + Auth           |
                           |       (Bearer / X-API-Key)          |
                           +------------------+------------------+
                                              |
                     +------------------------+------------------------+
                     |                                                 |
                     v                                                 v
       +----------------------------+                    +----------------------------+
       |   Connection Management    |                    |     Vector Tile Engine     |
       |  List, Add, Edit, Delete,  |                    |  MVT On-the-fly Generation |
       |     Refresh & Test APIs    |                    |  Orb Slicer & Tile Cache   |
       +--------------+-------------+                    +--------------+-------------+
                      |                                                 |
                      v                                                 v
       +----------------------------+                    +----------------------------+
       |   SQLite Persistent Store  |                    |      Spatial Adapters      |
       |  (connections.db + backup) |                    |  PostGIS, MySQL, MSSQL,    |
       +----------------------------+                    |          MongoDB           |
                                                         +----------------------------+
```

### Key Architectural Tenets:
1. **Dynamic Runtime Reconfiguration**: Databases can be registered, tested, edited, and removed at runtime without restarting the Go binary or container.
2. **SQLite Resilience**: Dynamic connections are persisted in `./data/connections.db` (pure-Go SQLite driver, CGO-free). When the container boots, all connections and spatial layers are automatically restored.
3. **Resilient Status Reporting**: Databases that are temporarily unreachable or offline remain in the catalog with status `"not working"`. When network reachability is restored, they automatically recover to `"live"` status upon refresh or reconnect.
4. **Instant Layer Synchronization**: When a connection is added, updated, or refreshed, spatial tables are introspected and prefixed with the connection ID (e.g., `prod_pg.public.roads`). Any outdated tiles in the LRU cache are purged automatically.

---

## 2. Authentication & Security

Administrative endpoints (`/api/connections`, `/api/settings`, `/api/cache/*`, `/api/stats`, `/api/records*`) are protected when an `API_KEY` is configured in `.env` or Server Settings.

### Auth Endpoints:
* **Login (JSON or Form)**: `POST /api/auth/login` (aliases: `POST /login`, `POST /login.html`)
  ```json
  { "username": "admin", "password": "your-password" }
  ```
  Returns `{"status": "success", "token": "<session_token>", "api_key": "<api_key>"}` when `Accept: application/json` or `Content-Type: application/json` is sent, and sets `session_id` + `dbtile_api_key` cookies.
* **Logout**: `GET | POST /api/auth/logout` (alias: `GET | POST /logout`) — clears the `session_id` cookie.
* **Login Page (HTML)**: `GET /login` (alias: `GET /login.html`).

### How to Authenticate:
You can provide the API key using any of the following four methods:

1. **Header `X-API-Key`**:
   ```http
   X-API-Key: your_secret_api_key
   ```
2. **Header `Authorization: Bearer`**:
   ```http
   Authorization: Bearer your_secret_api_key
   ```
3. **Query Parameter `?api_key=`**:
   ```http
   GET /api/connections?api_key=your_secret_api_key
   ```
4. **Browser Session Cookie**:
   Browser users logging in via `/login` or `/api/auth/login` receive an `HttpOnly` `session_id` cookie valid for 24 hours.

> **Public Endpoints (No Auth Required)**:
> - Tile metadata: `/{layer}.json`, `/index.json`
> - Vector tiles: `/api/v1/tiles/...`, `/tiles/...`, `/api/tiles/...`, `/{layer}/{z}/{x}/{y}.pbf` (and `.mvt`)
> - Layer preview: `/{layer}.html`
> - Layers list: `/api/layers`
> - Health check & Metrics: `/health`, `/metrics`
> - Auth & Guides: `/login`, `/logout`, `/api/auth/login`, `/api/auth/logout`, `/settings-guide`, `/developer-guide`, `/developer_guide.md`, `/api/developer_guide`
> - OGC APIs: `/ogc/*`, `/collections/*`, `/records/*`, `/conformance`

---

## 3. Connection Management APIs

### 3.1 List Connections

Retrieves all configured database connections (both static from configuration files and dynamic from SQLite), along with live connectivity status, connection metadata, and spatial layer counts.

* **Endpoints**:
  * `GET /api/connections`
  * `GET /api/connections/list`
* **Query Parameters** (Optional):
  * `status`: Filter by connection status (`live` or `not working`).
  * `type`: Filter by database type (`postgres`, `mysql`, `sqlserver`, `mongodb`).
  * `source`: Filter by origin (`dynamic` or `config`).
  * `search` or `q`: Search keyword matching ID, host, database name, or type.
  * `id`: If provided, returns the single connection matching this ID.

#### Request Example:
```bash
curl -s http://localhost:7800/api/connections -H "X-API-Key: secret123"
```

#### Response (`200 OK`):
```json
[
  {
    "id": "prod_postgres",
    "type": "postgres",
    "status": "live",
    "source": "dynamic",
    "connection_string": "postgresql://postgres:******@localhost:5432/vistastore?sslmode=disable",
    "host": "localhost",
    "port": 5432,
    "database": "vistastore",
    "user": "postgres",
    "layer_count": 3,
    "layers": [
      "prod_postgres.public.polygons_large",
      "prod_postgres.public.lines_large",
      "prod_postgres.public.points_large"
    ],
    "created_at": "2026-09-20T10:15:30Z",
    "updated_at": "2026-10-01T12:00:00Z"
  }
]
```

---

### 3.2 Get Connection Details

Retrieves detailed information for a single database connection by its identifier.

* **Endpoints**:
  * `GET /api/connections/{id}`
  * `GET /api/connections/get/{id}`
  * `GET /api/connections?id={id}`

#### Request Example:
```bash
curl -s http://localhost:7800/api/connections/prod_postgres -H "X-API-Key: secret123"
```

#### Response (`200 OK`):
```json
{
  "status": "success",
  "id": "prod_postgres",
  "type": "postgres",
  "connection_status": "live",
  "source": "dynamic",
  "connection_string": "postgresql://postgres:******@localhost:5432/vistastore?sslmode=disable",
  "host": "localhost",
  "port": 5432,
  "database": "vistastore",
  "user": "postgres",
  "layer_count": 3,
  "layers": [
    "prod_postgres.public.polygons_large",
    "prod_postgres.public.lines_large",
    "prod_postgres.public.points_large"
  ],
  "created_at": "2026-09-20T10:15:30Z",
  "updated_at": "2026-10-01T12:00:00Z"
}
```

---

### 3.3 Add Connection

Registers a new database connection dynamically. Tests connectivity, discovers spatial layers, registers them in the global catalog, invalidates cached tiles, and persists the connector in SQLite.

* **Endpoints**:
  * `POST /api/connections`
  * `POST /api/connections/add`
  * `POST /api/connections/create`
* **Content-Type**: `application/json` (or `application/x-www-form-urlencoded`)

#### Request Payload:
```json
{
  "id": "warehouse_pg",
  "type": "postgres",
  "host": "localhost",
  "port": 5432,
  "database": "warehouse",
  "user": "gis_user",
  "password": "StrongPassword123!",
  "sslmode": "disable"
}
```
*(Alternatively, use direct URI: `{"id": "warehouse_pg", "type": "postgres", "connection": "postgresql://gis_user:StrongPassword123!@localhost:5432/warehouse?sslmode=disable"}`)*

#### Response (`200 OK`):
```json
{
  "status": "success",
  "message": "Database 'warehouse_pg' registered successfully with 4 spatial layers",
  "id": "warehouse_pg",
  "type": "postgres",
  "connection_status": "live",
  "layer_count": 4,
  "layers": [
    "warehouse_pg.public.buildings",
    "warehouse_pg.public.cadastre",
    "warehouse_pg.public.roads",
    "warehouse_pg.public.zones"
  ]
}
```

---

### 3.4 Edit / Update Connection

Modifies parameters of an existing connection. Supports renaming connection IDs and modifying credentials. **If credentials (e.g. `password`) are omitted, existing stored passwords are automatically preserved.**

* **Endpoints**:
  * `PUT /api/connections/{id}`
  * `PATCH /api/connections/{id}`
  * `POST /api/connections/{id}/edit`
  * `POST /api/connections/{id}/update`
  * `POST /api/connections/edit` *(ID in payload)*
  * `PUT /api/connections` *(ID in payload)*
* **Content-Type**: `application/json`

#### Request Payload (Updating Host and Port only; password is preserved):
```json
{
  "host": "db-primary.internal",
  "port": 5432
}
```

#### Request Payload (Renaming ID and Changing Database):
```json
{
  "id": "warehouse_v2",
  "database": "warehouse_prod"
}
```

#### Response (`200 OK`):
```json
{
  "status": "success",
  "message": "Database 'warehouse_v2' updated successfully with 4 spatial layers",
  "id": "warehouse_v2",
  "old_id": "warehouse_pg",
  "type": "postgres",
  "connection_status": "live",
  "layer_count": 4,
  "layers": [
    "warehouse_v2.public.buildings",
    "warehouse_v2.public.cadastre",
    "warehouse_v2.public.roads",
    "warehouse_v2.public.zones"
  ]
}
```

---

### 3.5 Refresh Connection

Re-establishes connectivity to a database adapter, inspects schema changes (new or modified spatial tables), updates the global layer catalog, and purges the tile cache.

* **Endpoints**:
  * `POST /api/connections/{id}/refresh`
  * `GET /api/connections/{id}/refresh`
  * `POST /api/connections/refresh/{id}`
  * `POST /api/connections/refresh?id={id}`

#### Request Example:
```bash
curl -X POST http://localhost:7800/api/connections/warehouse_v2/refresh -H "X-API-Key: secret123"
```

#### Response (`200 OK`):
```json
{
  "status": "success",
  "connection_status": "live",
  "message": "Connection 'warehouse_v2' refreshed successfully with 5 spatial layers",
  "id": "warehouse_v2",
  "type": "postgres",
  "layer_count": 5,
  "layers": [
    "warehouse_v2.public.buildings",
    "warehouse_v2.public.cadastre",
    "warehouse_v2.public.parcels_new",
    "warehouse_v2.public.roads",
    "warehouse_v2.public.zones"
  ]
}
```

---

### 3.6 Refresh All Connections

Pings and re-synchronizes all static and dynamic databases across the server. Reconnects offline databases if reachable, syncs all spatial tables, and purges the tile cache.

* **Endpoints**:
  * `POST /api/connections/refresh`
  * `GET /api/connections/refresh`

#### Request Example:
```bash
curl -X POST http://localhost:7800/api/connections/refresh -H "X-API-Key: secret123"
```

#### Response (`200 OK`):
```json
{
  "status": "success",
  "message": "Checked all connections: 4 live, 0 not working, 38 spatial layers active",
  "connection_count": 4,
  "live_count": 4,
  "not_working_count": 0,
  "layer_count": 38
}
```

---

### 3.7 Delete Connection

Closes the active database connection pool, deletes its dynamic record from SQLite, purges its spatial layers from the catalog, and invalidates cached tiles.

* **Endpoints**:
  * `DELETE /api/connections/{id}`
  * `POST /api/connections/{id}/delete`
  * `DELETE /api/connections/delete/{id}`
  * `DELETE /api/connections/delete` *(ID in payload or query parameter `?id=`)*
  * `DELETE /api/connections?id={id}`
* **Content-Type**: `application/json`

#### Request Example:
```bash
curl -X DELETE http://localhost:7800/api/connections/warehouse_v2 -H "X-API-Key: secret123"
```

#### Response (`200 OK`):
```json
{
  "status": "success",
  "message": "Database 'warehouse_v2' disconnected and removed successfully",
  "id": "warehouse_v2"
}
```

---

### 3.8 Test Connection

Verifies connectivity and spatial table discovery for database credentials **without persisting or modifying** the running catalog.

* **Endpoints**:
  * `POST /api/connections/test`
  * `POST /api/connections/{id}/test`
* **Content-Type**: `application/json`

#### Request Payload:
```json
{
  "type": "postgres",
  "host": "localhost",
  "port": 5432,
  "database": "vistastore",
  "user": "postgres",
  "password": "password"
}
```

#### Response (`200 OK`):
```json
{
  "status": "success",
  "message": "Connection verified successfully in 14ms! Discovered 3 spatial layers.",
  "duration_ms": 14,
  "id": "postgres_vistastore",
  "type": "postgres",
  "layer_count": 3,
  "layers": [
    "public.polygons_large",
    "public.lines_large",
    "public.points_large"
  ]
}
```

---

## 4. Database Connection Payload Specifications

Both structured JSON parameters and raw connection strings/URIs are supported.

### 4.1 PostgreSQL / PostGIS
* **Type string**: `postgres` (or `postgresql`, `postgis`)
* **Default port**: `5432`
* **Structured Payload**:
  ```json
  {
    "id": "postgis_dev",
    "type": "postgres",
    "host": "localhost",
    "port": 5432,
    "database": "gis_db",
    "user": "postgres",
    "password": "secret_password",
    "sslmode": "disable"
  }
  ```
* **Direct URI Payload**:
  ```json
  {
    "id": "postgis_dev",
    "type": "postgres",
    "connection": "postgresql://postgres:secret_password@localhost:5432/gis_db?sslmode=disable"
  }
  ```

---

### 4.2 MySQL 8.0+
* **Type string**: `mysql` (or `mariadb`)
* **Default port**: `3306`
* **Structured Payload**:
  ```json
  {
    "id": "mysql_spatial",
    "type": "mysql",
    "host": "localhost",
    "port": 3306,
    "database": "spatial_data",
    "user": "root",
    "password": "mysql_password"
  }
  ```
* **Direct DSN Payload**:
  ```json
  {
    "id": "mysql_spatial",
    "type": "mysql",
    "connection": "root:mysql_password@tcp(localhost:3306)/spatial_data?parseTime=true"
  }
  ```

---

### 4.3 Microsoft SQL Server
* **Type string**: `sqlserver` (or `mssql`, `azure`)
* **Default port**: `1433`
* **Structured Payload**:
  ```json
  {
    "id": "mssql_prod",
    "type": "sqlserver",
    "host": "localhost",
    "port": 1433,
    "database": "SpatialWarehouse",
    "user": "sa",
    "password": "SQLServerPassword123!",
    "encrypt": false,
    "trust_server_certificate": true
  }
  ```
* **Direct ADO.NET Connection String**:
  ```json
  {
    "id": "mssql_prod",
    "type": "sqlserver",
    "connection": "server=localhost,1433;database=SpatialWarehouse;user id=sa;password=SQLServerPassword123!;encrypt=false;trustservercertificate=true;"
  }
  ```

---

### 4.4 MongoDB
* **Type string**: `mongodb` (or `mongo`)
* **Default port**: `27017`
* **Structured Payload**:
  ```json
  {
    "id": "mongo_spatial",
    "type": "mongodb",
    "host": "localhost",
    "port": 27017,
    "database": "fleet_db",
    "user": "admin",
    "password": "admin_password",
    "auth_source": "admin"
  }
  ```
* **Direct URI Payload**:
  ```json
  {
    "id": "mongo_spatial",
    "type": "mongodb",
    "connection": "mongodb://admin:admin_password@localhost:27017/fleet_db?authSource=admin"
  }
  ```

---

## 5. Vector Tile & Layer APIs

All spatial tables discovered across databases are automatically namespaced with `{connection_id}.{schema}.{table}`.

### 5.1 Catalog Index
Lists all available spatial layers across all connected databases.

* **Endpoint**: `GET /index.json`
* **Response**:
```json
{
  "prod_postgres.public.polygons_large": {
    "id": "prod_postgres.public.polygons_large",
    "name": "polygons_large",
    "schema": "public",
    "description": "Spatial layer polygons_large",
    "minzoom": 0,
    "maxzoom": 22,
    "bounds": [-180, -90, 180, 90],
    "center": [0, 0, 10],
    "tileurl": "http://localhost:7800/prod_postgres.public.polygons_large/{z}/{x}/{y}.pbf",
    "detailurl": "http://localhost:7800/prod_postgres.public.polygons_large.json"
  }
}
```

---

### 5.2 Layer Detail TileJSON
Returns standard Mapbox TileJSON v2.2.0 metadata for a layer.

* **Endpoint**: `GET /{layer}.json`
* **Example**: `GET /prod_postgres.public.polygons_large.json`
* **Response**:
```json
{
  "tilejson": "2.2.0",
  "name": "polygons_large",
  "tiles": [
    "http://localhost:7800/prod_postgres.public.polygons_large/{z}/{x}/{y}.pbf"
  ],
  "minzoom": 0,
  "maxzoom": 22,
  "bounds": [-180, -90, 180, 90],
  "vector_layers": [
    {
      "id": "prod_postgres.public.polygons_large",
      "fields": {
        "id": "Number",
        "name": "String",
        "category": "String"
      }
    }
  ]
}
```

---

### 5.3 Mapbox Vector Tile (MVT) & Query Parameters
Returns binary gzip-compressed Mapbox Vector Tile protocol buffer (`.pbf` / `.mvt`). All route patterns below invoke the same tile pipeline:

* **Supported Endpoints**:
  * `GET | HEAD /api/v1/tiles/{db}/{table}/{z}/{x}/{y}.{ext}` *(versioned XYZ endpoint; `{table}` may be `table` or `schema.table`)*
  * `GET /tiles/{name}/{z}/{x}/{y}.{ext}`
  * `GET /tiles/{db}/{table}/{z}/{x}/{y}.{ext}`
  * `GET /tiles/{db}/{schema}/{table}/{z}/{x}/{y}.{ext}`
  * `GET /api/tiles/{name}/{z}/{x}/{y}.{ext}`
  * `GET /{name}/{z}/{x}/{y}.{ext}`
  * `GET /{db}/{table}/{z}/{x}/{y}.{ext}`
  * `GET /{db}/{schema}/{table}/{z}/{x}/{y}.{ext}`
* **Example**: `GET /api/v1/tiles/prod_postgres/public.polygons_large/14/4823/6160.pbf`
* **Headers returned**:
  * `Content-Type: application/vnd.mapbox-vector-tile`
  * `Content-Encoding: gzip` (when `Accept-Encoding: gzip` and gzip enabled)
  * `X-Tile-Cache`: `l1` (memory LRU hit), `l2` / `shared` (Redis hit), `generated` (miss/stored), `uncached` (cache disabled or bypassed via `?no_cache=true`)
  * `Cache-Control: public, max-age=3600`

#### Comprehensive Query Parameter Reference (All 14 Categories):

`DBTileServe` supports an extensive, unified parameter set across all database backends (PostgreSQL, MySQL, SQL Server, MongoDB):

##### 1. Spatial Parameters
| Parameter | Type / Example | Purpose & Behavior |
|---|---|---|
| `bbox` | `-74.67,40.29,-73.02,41.16` | Bounding-box filter (minx,miny,maxx,maxy). |
| `geometry` | WKT or GeoJSON string | Filter using arbitrary geometry (Polygon, MultiPolygon, etc.). |
| `polygon` | WKT Polygon or GeoJSON | Polygon filter. |
| `point` | `-73.9,40.8` | Point coordinate (lon,lat or x,y) for proximity queries. |
| `radius` / `distance` | `1000` or `5km` | Distance from point (defaults to meters; supports units). |
| `radius_unit` / `distance_unit` | `meters`, `kilometers`, `feet`, `miles` | Measurement unit for radius/distance. |
| `buffer` / `tile_buffer` | `128` | Tile buffer in pixel units (default 256). |
| `intersects` | `true` | Geometry intersects predicate (default). |
| `within` | `true` | Feature within geometry predicate. |
| `contains` | `true` | Geometry contains feature predicate. |
| `overlaps` | `true` | Geometry overlaps feature predicate. |
| `touches` | `true` | Geometries touch predicate. |
| `crosses` | `true` | Geometries cross predicate. |
| `disjoint` | `true` | Geometries don't intersect predicate. |
| `dwithin` | `1000` | Within specified distance predicate. |
| `centroid` | `true` | Return feature centroid instead of complex geometry. |
| `simplify` | `true`, `false`, or `10` | Douglas-Peucker simplification flag or tolerance override. |
| `tolerance` | `2.5` | Geometry simplification tolerance in pixels or map units. |
| `clip` | `true` or `false` | Clip geometry to tile boundaries (default `true`). |
| `srid` / `input_srid` | `4326` | Input geometry SRID override. |
| `output_srid` | `3857` | Output coordinate reference system (default Web Mercator 3857). |

##### 2. Column / Field Parameters
| Parameter | Example | Purpose & Behavior |
|---|---|---|
| `fields` / `columns` | `id,name,type` | Explicit list of columns to include in the MVT. |
| `properties` | `id,name,type` | Alternative column selector. |
| `exclude` | `created_at,updated_at` | Exclude specific columns from output. |
| `geometry_column` | `geom` or `shape` | Override table's default geometry column name. |
| `id_column` | `id` or `fid` | Override feature ID column name. |
| `include_geometry` | `true` / `false` | Include or omit geometry from tile features (default `true`). |
| `include_id` | `true` / `false` | Include or omit feature ID in MVT output (default `true`). |
| `rename` | `name:title,type:kind` | Rename output property fields in the tile payload. |

##### 3. Attribute Filtering & Comparison Operators
| Parameter | Example | Purpose & Behavior |
|---|---|---|
| `filter` / `cql_filter` | `population > 1000` | CQL or SQL attribute/spatial expression. |
| `where` | `status = 'active'` | Explicit SQL WHERE clause (or ExtJSON in MongoDB). |
| `ids` | `1,2,3,4` | Comma-separated list of feature IDs. |
| `id` | `123` | Single feature ID filter. |
| `search` | `New York` | Full-text / substring search query. |
| `search_column` | `name` | Specific column to apply search query to. |
| `column` | `status` | Target column for operator comparison. |
| `operator` / `op` | `eq`, `neq`, `gt`, `gte`, `lt`, `lte`, `in`, `not_in`, `like`, `ilike`, `is_null`, `is_not_null`, `between` | Comparison operator. |
| `value` / `val` | `active` | Comparison target value. |

##### 4. Spatial Column & Geometry Type Parameters
| Parameter | Example | Purpose & Behavior |
|---|---|---|
| `geometry_column` | `the_geom` or `shape` | Target specific spatial column for multi-geometry tables. |
| `geometry_type` | `POINT`, `POLYGON`, `LINESTRING` | Filter by geometry subtype. |
| `srid` | `4326` | Spatial reference identifier for input coordinates. |
| `output_srid` | `3857` | Projection CRS for generated vector tile coordinates. |

##### 5. Bounding Box Parameters
* Combined parameter: `?bbox=minx,miny,maxx,maxy` (e.g. `?bbox=-74.67,40.29,-73.02,41.16`)
* Separate parameters: `?minx=-74.67&miny=40.29&maxx=-73.02&maxy=41.16`
* Coordinate reference: `?bbox_srid=4326`

##### 6. Polygon & Arbitrary Geometry Filtering
* WKT Polygon: `?polygon=POLYGON((0 0, 10 0, 10 10, 0 10, 0 0))`
* GeoJSON Geometry: `?geometry={"type":"Polygon","coordinates":[[[0,0],[10,0],[10,10],[0,10],[0,0]]]}`
* OGC CQL:
  * Single argument (omitted column defaults to layer geometry): `?filter=INTERSECTS(POLYGON((-74.01 40.71, -73.95 40.71, -73.95 40.75, -74.01 40.75, -74.01 40.71)))`
  * Standard two arguments: `?filter=INTERSECTS(geom, POLYGON((-74.01 40.71, ...)))`
  * Generic geometry column placeholder: `?filter=INTERSECTS(geometry, POLYGON(...))` (automatically resolves to the layer's geometry column)
  * Inverted argument order: `?filter=INTERSECTS(POLYGON(...), geom)`
  * Quoted or unquoted WKT: `?filter=INTERSECTS(geom, 'POLYGON(...)')` or `?filter=INTERSECTS('POLYGON(...)')`
  * Web Mercator (EPSG:3857) or WGS84 (EPSG:4326): Automatically coordinate-detected and transformed
  * EWKT with explicit SRID: `?filter=INTERSECTS(geom, SRID=3857;POLYGON(...))`
  * Combined with attribute filter: `?filter=INTERSECTS(geom, POLYGON(...)) AND status = 'active'`

##### 7. Distance & Proximity Parameters
* Coordinates and Radius: `?point=-73.9,40.8&radius=5000`
* Distance Units: `?distance=5&distance_unit=km` (supports `meters`, `kilometers`, `feet`, `miles`)

##### 8. Sorting & Ordering
* Order column: `?sort_by=name` or `?order_by=id`
* Descending shorthand: `?sort_by=-created_at` (leading `-` sets descending order)
* Explicit direction: `?sort_by=name&sort_order=desc` (supports `asc` and `desc`)

##### 9. Pagination & Limit Parameters
* Limit & Offset: `?limit=1000&offset=500`
* Page & Page Size: `?page=2&page_size=100` (automatically computes `limit=100&offset=100`)
* Max Features: `?max_features=5000`

##### 10. Vector Tile MVT Tuning Parameters
* Tile Extent / Resolution: `?extent=4096` or `?resolution=2048`
* Tile Buffer: `?buffer=128` or `?tile_buffer=64`
* Geometry Clipping: `?clip=true` or `?clip=false`
* Simplification Tolerance: `?simplify=true&tolerance=1.5`

##### 11. Tile Coordinates
* Standard URL Path: `/{layer}/{z}/{x}/{y}.pbf`
* Resolution parameters: `?tile_size=4096&tile_buffer=256`

##### 12. CRS & Projections
* `?crs=EPSG:4326`
* `?srid=4326&output_srid=3857`

##### 13. Query Combination Example
```text
GET /prod_pg.public.buildings/14/4823/6160.pbf?search=hospital&fields=id,name,floors,area&sort_by=name&sort_order=asc&limit=500
```

##### 14. `pg_tileserv`-Compatible Property Filtering (Table Layers):
Any query parameter matching a table column/property is automatically converted into an attribute filter:
* Single Value: `?status=active` &rarr; `status = 'active'`
* Multiple Values (IN list): `?country=France,Germany` &rarr; `country IN ('France', 'Germany')`
* Numeric Values: `?category_id=4` &rarr; `category_id = 4`
* Multiple Combined Filters: `?status=active&type=commercial` &rarr; `(status = 'active') AND (type = 'commercial')`

---

### 5.4 Multi-Database Feature Parity Matrix

| Feature | PostgreSQL / PostGIS | MySQL (5.7+ / 8.0+) | SQL Server (2016+) | MongoDB (4.0+) |
|---|---|---|---|---|
| **Layer Type: Table / View** | Yes (`ST_TileEnvelope`) | Yes (Spatial MBR & Go MVT) | Yes (`STIntersects` & Go MVT) | Yes (`$geoIntersects` & Go MVT) |
| **Layer Type: Function Layers** | **Yes** (Identical to `pg_tileserv`) | No (No procedural MVT) | No (No procedural MVT) | No (No procedural MVT) |
| **`limit` Parameter** | Yes (`LIMIT` + Zoom Adaptive) | Yes (`LIMIT` + Zoom Adaptive) | Yes (`TOP` + Zoom Adaptive) | Yes (`opts.SetLimit` + Zoom Adaptive) |
| **`resolution` Parameter** | Yes (`ST_AsMVTGeom`) | Yes (Orb tile coordinate scale) | Yes (Orb tile coordinate scale) | Yes (Orb tile coordinate scale) |
| **`buffer` Parameter** | Yes (`ST_TileEnvelope`) | Yes (Bounding box padding) | Yes (Bounding box padding) | Yes (Bounding box padding) |
| **`properties` Filtering** | Yes (`SELECT` projection) | Yes (`SELECT` projection) | Yes (`SELECT` projection) | Yes (`Find` BSON projection) |
| **`filter` Parameter** | Yes (SQL `AND (...)`) | Yes (SQL `AND (...)`) | Yes (SQL `AND (...)`) | Yes (ExtJSON & SQL parsed) |
| **`cql_filter` / `cql`** | Yes (SQL `AND (...)`) | Yes (SQL `AND (...)`) | Yes (SQL `AND (...)`) | Yes (Parsed into BSON) |
| **Property Filter (`?col=val`)** | Yes (`col = 'val'`) | Yes (`col = 'val'`) | Yes (`col = 'val'`) | Yes (`queryFilter[col] = val`) |
| **Tile Caching (LRU)** | Yes (keyed by query/filter) | Yes (keyed by query/filter) | Yes (keyed by query/filter) | Yes (keyed by query/filter) |
| **Gzip Tile Compression** | Yes | Yes | Yes | Yes |

---

### 5.5 HTML Layer Preview
Interactive MapLibre GL JS map viewer for inspecting layer geometry and attributes in a browser.

* **Endpoint**: `GET /{layer}.html`
* **Example**: `http://localhost:7800/prod_postgres.public.polygons_large.html`

---

### 5.5 Layers Catalog API
Returns array of all registered layers with schema, geometry type, and bounds metadata.

* **Endpoint**: `GET /api/layers`

---

## 6. Server Telemetry & Operational APIs

### 6.1 Server Stats
Returns real-time telemetry: connection counts, active layers, request throughput, cache hit rates, average latency, and recent tile requests.

* **Endpoint**: `GET /api/stats`
* **Method**: `GET`
* **Response**:
```json
{
  "status": "Running",
  "version": "1.0.0",
  "connections": 4,
  "layers": 38,
  "total_requests": 14205,
  "cache_hits": 11980,
  "cache_hit_rate": 84.3,
  "avg_response_ms": 3.8,
  "cache_size_items": 3410,
  "cache_max_items": 10000,
  "cache_ttl": 3600
}
```

---

### 6.2 Tile Cache Management, Stats & Warming (`/api/cache/*`)

* **Get Cache Stats**: `GET /api/cache/stats[?connection=<id>]`
  Returns cache configuration, runtime status, backend (`memory-lru`, `redis`, `memory-lru+redis`), cumulative counters, and memory LRU stats (`entries`, `bytes`, `max_bytes`, `evictions`, `expired`, `stores`, `clears`).
* **Invalidate Cache**: `POST /api/cache/invalidate`
  Invalidates cached tiles globally, per connection, or per layer (pass JSON body or query params `connection`, `layer`; omit both to invalidate all):
  ```json
  { "connection": "bench_pg", "layer": "public.bench_points" }
  ```
* **Purge All Tile Caches**: `POST /api/cache/purge`
  Invalidates all in-memory and shared tile caches across all layers immediately.
* **Start Cache Warming Job**: `POST /api/cache/warm`
  Pre-generates tiles for a layer, zoom range, and lon/lat bounding box (capped at `200,000` tiles per job):
  ```json
  {
    "connection": "bench_pg",
    "layer": "public.bench_points",
    "minzoom": 8,
    "maxzoom": 12,
    "bbox": [72.4, 18.6, 73.4, 19.6],
    "concurrency": 4,
    "query": ""
  }
  ```
* **List Warming Jobs**: `GET /api/cache/warm`
* **Get Warming Job Status**: `GET /api/cache/warm/{id}`
* **Cancel Warming Job**: `DELETE /api/cache/warm/{id}`

---

### 6.3 Settings API
Reads or updates global server settings (tile resolution, buffer sizes, max feature limits, cache TTL, simplification algorithms).

* **Get Settings**: `GET /api/settings`
* **Update Settings**: `POST /api/settings`
  ```json
  {
    "tile_size": 4096,
    "buffer": 256,
    "max_features": 50000,
    "cache_enable": true,
    "cache_ttl": 3600,
    "gzip_enable": true
  }
  ```

---

### 6.4 Health Check & Prometheus Metrics
* **Health Endpoint**: `GET /health` (`200 OK` with JSON status).
* **Prometheus Metrics**: `GET /metrics` (`tile_requests_total`, `tile_duration_seconds`, cache counters).

---

### 6.5 OGC API - Records, Collections & Databases

Full compliance with OGC API - Records Core and OGC API - Common:

#### Core Discovery:
* **Landing Page**: `GET /ogc`
* **Conformance Declaration**: `GET /ogc/conformance` (alias: `GET /conformance`)
* **OpenAPI 3.0 Specification**: `GET /ogc/api`
* **Queryables Schema**: `GET /ogc/queryables`, `GET /ogc/collections/{collectionId}/queryables`

#### Collections & Tables:
* **All Discovered Tables (Union Response)**: `GET /ogc/collections` (alias: `GET /collections`)
  * *Supports filtering*: `filter` / `cql_filter` (CQL/CQL2 expressions), `database` / `db`, `schema`, `table` / `name`, `type` / `geometry_type`, `srid`, `bbox`, `q` / `search`, `limit`, `offset`, `sortby`.
  * *Collections Catalog Mode*: `GET /ogc/collections/catalog` (alias: `GET /collections/catalog`) or `GET /ogc/collections?format=collections`.
* **Table Info**: `GET /ogc/collections/{table_id}` (also `/collections/{table_id}`, `/ogc/collections/{db}/{table}`, `/ogc/collections/{db}/{schema}/{table}`). Returns table metadata, column definitions, bounds, SRID, and links.
* **All Features**: `GET /ogc/collections/{table_id}/items` (also `/collections/{table_id}/items`, `/ogc/collections/{db}/{table}/items`, `/ogc/collections/{db}/{schema}/{table}/items`). Returns all rows/features with full CQL, bbox, datetime, attribute filtering, and sorting.
* **Single Feature**: `GET /ogc/collections/{table_id}/items/{recordId}` (and `/collections/...`, `{db}/{table}/items/{recordId}`, `{db}/{schema}/{table}/items/{recordId}`).
* **OGC Records**: `GET /ogc/records` (alias: `GET /records`), `GET /ogc/records/{recordId}`, `GET /ogc/records/{db}/{table}`, `GET /ogc/records/{db}/{schema}/{table}`.

#### Databases Endpoints (`/ogc/databases`):
* **All Databases**: `GET /ogc/databases` (lists all registered databases).
* **Database Detail**: `GET /ogc/databases/{database}` (metadata and collections summary for `{database}`).

---

### 6.6 Feature Records API (GeoJSON + CQL)
Query raw GeoJSON features/rows with CQL filtering, bounding box, projection, sorting (`+col`, `-col`, `col:asc`, `col:desc`), and pagination (`limit`, `offset`):

* `GET /api/records` (dispatcher)
* `GET /api/records/items`
* `GET /api/records/{db}/{schema}/{table}/items` & `GET /api/records/{db}/{schema}/{table}/items/{recordId}`
* `GET /api/records/{db}/{table}/items` & `GET /api/records/{db}/{table}/items/{recordId}`
* `GET /api/records/{layer}/items` & `GET /api/records/{layer}/items/{recordId}`
* Fallbacks without `/items`: `GET /api/records/{db}/{schema}/{table}`, `GET /api/records/{db}/{table}`, `GET /api/records/{layer}`

---

### 6.7 UI & Built-in Documentation Endpoints
* `GET /`, `GET /index.html` — Admin & Layer Preview Dashboard (Protected UI)
* `GET /{name}.html` — Interactive MapLibre layer preview page (Public)
* `GET /static/*` — Static frontend assets
* `GET /settings-guide`, `GET /settings-guide.html` — Settings guide page
* `GET /developer-guide`, `GET /developer_guide`, `GET /developer-guide.md`, `GET /docs/developer_guide.md`, `GET /api/developer_guide` — Embedded developer guide

---

## 7. Client Integration Recipes

### 7.1 cURL Command Reference

```bash
# 1. List all database connections
curl -s http://localhost:7800/api/connections -H "X-API-Key: $API_KEY"

# 2. Add a PostgreSQL connection
curl -X POST http://localhost:7800/api/connections \
  -H "Content-Type: application/json" \
  -H "X-API-Key: $API_KEY" \
  -d '{
    "id": "analytics_pg",
    "type": "postgres",
    "host": "localhost",
    "port": 5432,
    "database": "analytics",
    "user": "postgres",
    "password": "password"
  }'

# 3. Edit connection (Update host and port without resetting password)
curl -X POST http://localhost:7800/api/connections/analytics_pg/edit \
  -H "Content-Type: application/json" \
  -H "X-API-Key: $API_KEY" \
  -d '{
    "host": "pg-cluster.internal",
    "port": 5432
  }'

# 4. Refresh spatial layers for a connection
curl -X POST http://localhost:7800/api/connections/analytics_pg/refresh \
  -H "X-API-Key: $API_KEY"

# 5. Refresh all connections
curl -X POST http://localhost:7800/api/connections/refresh \
  -H "X-API-Key: $API_KEY"

# 6. Delete a connection
curl -X DELETE http://localhost:7800/api/connections/analytics_pg \
  -H "X-API-Key: $API_KEY"

# 7. Test connection before saving
curl -X POST http://localhost:7800/api/connections/test \
  -H "Content-Type: application/json" \
  -d '{
    "type": "mysql",
    "host": "localhost",
    "port": 3306,
    "database": "sales_geo",
    "user": "root",
    "password": "password"
  }'
```

---

### 7.2 Python / Django Synchronization Hooks

Use this synchronization module in your Django application to mirror database connections created in your Django administration or models directly into `DBTileServe`:

```python
import json
import urllib.request
import os

TILESERVER_URL = os.getenv("TILESERVER_URL", "http://localhost:7800")
API_KEY = os.getenv("TILESERVER_API_KEY", "")

def _headers():
    h = {"Content-Type": "application/json"}
    if API_KEY:
        h["X-API-Key"] = API_KEY
    return h

def sync_connection_to_tileserver(conn_id, db_type, host, port, database, user, password, sslmode="disable"):
    """
    Registers or updates a dynamic database connector in DBTileServe.
    """
    url = f"{TILESERVER_URL}/api/connections"
    payload = {
        "id": conn_id,
        "type": db_type,
        "host": host,
        "port": port,
        "database": database,
        "user": user,
        "password": password,
        "sslmode": sslmode
    }
    data = json.dumps(payload).encode("utf-8")
    req = urllib.request.Request(url, data=data, headers=_headers(), method="POST")
    try:
        with urllib.request.urlopen(req, timeout=10) as resp:
            return json.loads(resp.read().decode("utf-8"))
    except Exception as e:
        print(f"[TileServer Sync Error] Failed to register {conn_id}: {e}")
        return None

def refresh_tileserver_connection(conn_id):
    """
    Triggers layer re-inspection and cache invalidation.
    """
    url = f"{TILESERVER_URL}/api/connections/{conn_id}/refresh"
    req = urllib.request.Request(url, headers=_headers(), method="POST")
    try:
        with urllib.request.urlopen(req, timeout=10) as resp:
            return json.loads(resp.read().decode("utf-8"))
    except Exception as e:
        print(f"[TileServer Sync Error] Failed to refresh {conn_id}: {e}")
        return None

def delete_tileserver_connection(conn_id):
    """
    Removes a database connection and its spatial layers from DBTileServe.
    """
    url = f"{TILESERVER_URL}/api/connections/{conn_id}"
    req = urllib.request.Request(url, headers=_headers(), method="DELETE")
    try:
        with urllib.request.urlopen(req, timeout=10) as resp:
            return json.loads(resp.read().decode("utf-8"))
    except Exception as e:
        print(f"[TileServer Sync Error] Failed to delete {conn_id}: {e}")
        return None
```

---

### 7.3 JavaScript / Fetch Example

```javascript
const BASE_URL = 'http://localhost:7800';
const API_KEY = 'secret123';

const headers = {
  'Content-Type': 'application/json',
  'X-API-Key': API_KEY
};

// 1. Fetch live connections
async function getConnections() {
  const res = await fetch(`${BASE_URL}/api/connections`, { headers });
  const data = await res.json();
  console.log('Active Connections:', data);
}

// 2. Add dynamic connection
async function addConnection(conn) {
  const res = await fetch(`${BASE_URL}/api/connections`, {
    method: 'POST',
    headers,
    body: JSON.stringify(conn)
  });
  return await res.json();
}

// 3. Refresh connection layers
async function refreshConnection(id) {
  const res = await fetch(`${BASE_URL}/api/connections/${encodeURIComponent(id)}/refresh`, {
    method: 'POST',
    headers
  });
  return await res.json();
}

// 4. Remove connection
async function deleteConnection(id) {
  const res = await fetch(`${BASE_URL}/api/connections/${encodeURIComponent(id)}`, {
    method: 'DELETE',
    headers
  });
  return await res.json();
}
```

---

## 8. Error Handling & HTTP Status Codes

`DBTileServe` returns structured JSON error responses for all `/api/` endpoints:

```json
{
  "status": "error",
  "error": "Failed to connect to database 'warehouse_pg': dial tcp 127.0.0.1:5432: connect: connection refused"
}
```

### Common HTTP Status Codes:
| Status Code | Meaning | Cause |
| :--- | :--- | :--- |
| `200 OK` | Success | Request succeeded and payload processed. |
| `400 Bad Request` | Validation Failure | Invalid JSON payload, malformed connection string, or missing ID. |
| `401 Unauthorized` | Authentication Failure | Missing or invalid `X-API-Key`, Bearer token, or session cookie. |
| `404 Not Found` | Resource Missing | Database connection identifier or spatial layer not found. |
| `405 Method Not Allowed` | Invalid HTTP Verb | Endpoint called with unsupported HTTP verb. |
| `504 Gateway Timeout` | Connection Timeout | Database server host or port unreachable after timeout threshold (8s). |
| `500 Internal Error` | Server Exception | Adapter failure during spatial table inspection. |

---

*Documentation Version: 1.0.0*  
*Last Updated: 2026-10-01*
