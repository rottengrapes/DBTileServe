# OGC API & Feature Records Documentation (`dbtile_serve`)

Welcome to the comprehensive API and filtering reference for **`dbtile_serve`**. This guide covers:
- **OGC API - Records & Features (Part 1: Core)** endpoints.
- **Unified Collection & Table Feature Access** (`/ogc/collections/{table_id}` and `/ogc/collections/{table_id}/items`).
- **Unified Feature Records API** (`/api/records`).
- **All Filter Options, Parameter Keys & Filtering Syntax** (CQL, Attribute queries, BBOX, Datetime, Search, Sorting, Proximity).
- **Multi-Database Engine Execution** (PostgreSQL / PostGIS, MySQL 8+, Microsoft SQL Server, MongoDB).
- **Practical Examples, cURL Commands & GeoJSON Payloads**.

---

## Table of Contents
1. [Architecture & Hierarchical Navigation Model](#1-architecture--hierarchical-navigation-model)
2. [Complete API Endpoints Reference](#2-complete-api-endpoints-reference)
   - [OGC Core & Conformance Endpoints](#ogc-core--conformance-endpoints)
   - [OGC Collections Navigation (Connections & Tables)](#ogc-collections-navigation-connections--tables)
   - [OGC Feature Records (Rows as GeoJSON)](#ogc-feature-records-rows-as-geojson)
   - [Unified Feature Records API (`/api/records`)](#unified-feature-records-api-apirecords)
   - [Vector Tiles API (`MVT / .pbf`)](#vector-tiles-api-mvt--pbf)
   - [Dynamic Database Connections API](#dynamic-database-connections-api)
3. [Filtering Parameter Keys & Options](#3-filtering-parameter-keys--options)
   - [Comprehensive Parameter Keys Reference Table](#comprehensive-parameter-keys-reference-table)
   - [1. CQL & SQL Filtering (`filter`, `filters`, `cql_filter`, `where`)](#1-cql--sql-filtering-filter-filters-cql_filter-where)
   - [2. Attribute Filtering (`?column=value` & `?column=val1,val2`)](#2-attribute-filtering-columnvalue--columnval1val2)
   - [3. Spatial Bounding Box Filtering (`bbox`, `bbox-crs`)](#3-spatial-bounding-box-filtering-bbox-bbox-crs)
   - [4. Temporal / Datetime Filtering (`datetime`, `datetime_column`)](#4-temporal--datetime-filtering-datetime-datetime_column)
   - [5. Full-Text & Substring Search (`q`, `search`, `query`)](#5-full-text--substring-search-q-search-query)
   - [6. Proximity & Radius Filters (`point`, `radius`, `dwithin`)](#6-proximity--radius-filters-point-radius-dwithin)
   - [7. Geometry & Polygon Filters (`geometry`, `polygon`)](#7-geometry--polygon-filters-geometry-polygon)
   - [8. Primary Key / ID Filtering (`ids`, `id`)](#8-primary-key--id-filtering-ids-id)
   - [9. Sorting & Ordering (`sortby`, `sort_by`, `orderby`)](#9-sorting--ordering-sortby-sort_by-orderby)
   - [10. Pagination & Limits (`limit`, `offset`, `page`, `page_size`)](#10-pagination--limits-limit-offset-page-page_size)
   - [11. Field Selection & Renaming (`properties`, `fields`, `exclude`, `rename`)](#11-field-selection--renaming-properties-fields-exclude-rename)
4. [OGC Common Query Language (CQL) Syntax Guide](#4-ogc-common-query-language-cql-syntax-guide)
   - [Attribute Operators](#attribute-operators)
   - [Spatial Functions](#spatial-functions)
   - [Combining Multiple Conditions](#combining-multiple-conditions)
5. [Database Engine Compatibility Matrix](#5-database-engine-compatibility-matrix)
6. [Ready-to-Use Examples & cURL Commands](#6-ready-to-use-examples--curl-commands)

---

## 1. Architecture & Hierarchical Navigation Model

`dbtile_serve` implements a clean, intuitive structure that organizes multi-database geospatial infrastructure into standard OGC API endpoints:

```
┌────────────────────────────────────────────────────────────────────────────────────────┐
│ LEVEL 1: Unified Tables Catalog                                                        │
│ Endpoint: GET /ogc/collections                                                         │
│ Returns all tables across all connected databases (Postgres, MySQL, SQL Server, Mongo) │
└──────────────────────────────────────────┬─────────────────────────────────────────────┘
                                           │
                                           ▼
┌────────────────────────────────────────────────────────────────────────────────────────┐
│ LEVEL 2: Table Metadata & Schema Information (Table Info)                              │
│ Endpoint: GET /ogc/collections/{table_id}                                              │
│ Example:  GET /ogc/collections/Testing_postgres.public.airports                        │
│ Returns table bounds, geometry type, SRID, column types, and navigation links          │
└──────────────────────────────────────────┬─────────────────────────────────────────────┘
                                           │
                                           ▼
┌────────────────────────────────────────────────────────────────────────────────────────┐
│ LEVEL 3: Features / Rows in Table (OGC API Features)                                   │
│ Endpoint: GET /ogc/collections/{table_id}/items                                        │
│ Example:  GET /ogc/collections/Testing_postgres.public.airports/items                  │
│ Returns all rows/features as GeoJSON with full CQL, bbox, datetime & attribute filters │
└────────────────────────────────────────────────────────────────────────────────────────┘
```

---

## 2. Complete API Endpoints Reference

### OGC Core & Conformance Endpoints

| Method | Endpoint | Description | Response Content-Type |
| :--- | :--- | :--- | :--- |
| `GET` | `/ogc` | Landing page providing links to conformance, API definition, and collections. | `application/json` |
| `GET` | `/ogc/conformance` | Lists conformance classes (OGC API Core, GeoJSON, CQL2-text, Features Part 1). | `application/json` |
| `GET` | `/ogc/api` | OpenAPI 3.0 JSON specification describing all routes and schema definitions. | `application/vnd.oai.openapi+json` |
| `GET` | `/ogc/queryables` | Top-level JSON Schema describing queryable properties across all collections. | `application/schema+json` |

#### Example: Landing Page Request
```bash
curl -X GET "http://localhost:4500/ogc" -H "Accept: application/json"
```

### OGC Databases Routing Endpoints

| Method | Endpoint | Description | Response Format |
| :--- | :--- | :--- | :--- |
| `GET` | `/ogc/databases` | **Returns all databases.** Lists all registered and configured database connections with metadata, bounds, item counts, and links. | JSON Object (`databases`, `collections`) |
| `GET` | `/ogc/databases/{database}` | **Returns database metadata.** Details for a specific database connection including table count and spatial bounds. | JSON Object |

---

### OGC Collections Navigation (Connections & Tables)

| Method | Endpoint | Description | Response Format |
| :--- | :--- | :--- | :--- |
| `GET` | `/ogc/collections` | **Returns all tables across all connected databases combined** (union response matching `/ogc/collections/{collectionId}/items`).<br>**Filters Supported:**<br>• `filter` / `cql_filter` (CQL/CQL2 expressions: `=`, `!=`, `LIKE`, `IN`, `AND`, `OR`, e.g. `?filter=database='testmongo' AND type='Point'`)<br>• `database` / `db` / `dbname` (filter by database connection)<br>• `schema` (filter by schema name)<br>• `table` / `table_name` / `name` (filter by table name)<br>• `type` / `geometry_type` (filter by geometry type, e.g. Point, Polygon)<br>• `srid` (filter by SRID, e.g. 4326)<br>• `q` / `search` / `query` (full-text search across all table metadata)<br>• `bbox` (spatial bbox intersection filter `minx,miny,maxx,maxy`)<br>• `limit` & `offset` / `startindex` (pagination)<br>• `sortby` (sort by `title`, `table`, `database`, `schema`, `type`, `id`)<br>*Pass `?format=collections` or visit `/ogc/collections/catalog` for collections metadata catalog.* | GeoJSON `FeatureCollection` |
| `GET` | `/ogc/collections/catalog` | Lists all database connections (e.g., `Testing_postgres`, `testmongo`). Supports `database`, `q`, and `filter`. | JSON Catalog |
| `GET` | `/ogc/collections/{table_id}` | **Returns table info.** Returns detailed metadata, columns with data types, bounding box, geometry type, SRID, and links for `{table_id}` (supports table name, `{db}.{table}`, or `{db}.{schema}.{table}`). If `{table_id}` is a database connection ID, returns database collection metadata. | GeoJSON `Feature` / JSON Metadata |
| `GET` | `/ogc/collections/{table_id}/items` | **Returns all features / rows** for the specified table. Supports full CQL filtering, bbox, datetime, attribute filters, limit, offset, and sortby. If `{table_id}` is a database connection ID, returns all tables for that database. | GeoJSON `FeatureCollection` |
| `GET` | `/ogc/collections/{db}/{table}` | **Returns table info** using path tokens for database and table. | GeoJSON `Feature` |
| `GET` | `/ogc/collections/{db}/{table}/items` | **Returns all features** for `{db}/{table}`. | GeoJSON `FeatureCollection` |
| `GET` | `/ogc/collections/{db}/{schema}/{table}` | **Returns table info** using path tokens for database, schema, and table. | GeoJSON `Feature` |
| `GET` | `/ogc/collections/{db}/{schema}/{table}/items` | **Returns all features** for `{db}/{schema}/{table}`. | GeoJSON `FeatureCollection` |
| `GET` | `/ogc/collections/{table_id}/items/{recordId}` | Retrieves a single feature row by its primary key / ID. | GeoJSON `Feature` |

---

### Unified Feature Records API (`/api/records`)

The `/api/records` family provides a direct, highly flexible endpoint structure for querying features or tables:

| Method | Endpoint | Description |
| :--- | :--- | :--- |
| `GET` | `/api/records` | Top-level dispatcher. If `?table=...` or `?url=...` is passed, returns features. Otherwise returns table catalog. |
| `GET` | `/api/records/items?table={table}` | Returns all rows/features for the specified table URL or table name. |
| `GET` | `/api/records/{layer}/items` | Returns all rows/features for `{layer}` (e.g., `Testing_postgres.airports`). |
| `GET` | `/api/records/{db}/{table}/items` | Returns all rows/features for connection `{db}` and table `{table}`. |
| `GET` | `/api/records/{db}/{schema}/{table}/items` | Returns all rows/features for connection `{db}`, schema `{schema}`, and table `{table}`. |
| `GET` | `/api/records/{layer}/items/{recordId}` | Retrieves a single feature by ID from `{layer}`. |

---

### Vector Tiles API (`MVT / .pbf`)

Fast binary Mapbox Vector Tiles for map clients (MapLibre GL, Mapbox GL JS, OpenLayers, Leaflet):

| Method | Endpoint | Description | Content-Type |
| :--- | :--- | :--- | :--- |
| `GET` | `/tiles/{layer}/{z}/{x}/{y}.pbf` | Standard vector tile endpoint. Supports all filtering parameters. | `application/vnd.mapbox-vector-tile` |
| `GET` | `/tiles/{db}/{table}/{z}/{x}/{y}.pbf` | Multi-segment vector tile endpoint. | `application/vnd.mapbox-vector-tile` |
| `GET` | `/tiles/{db}/{schema}/{table}/{z}/{x}/{y}.pbf` | Database, schema, and table vector tile endpoint. | `application/vnd.mapbox-vector-tile` |
| `GET` | `/{layer}/{z}/{x}/{y}.pbf` | Direct root tile endpoint compatibility shortcut. | `application/vnd.mapbox-vector-tile` |

---

### Dynamic Database Connections API

| Method | Endpoint | Description | Payload Format |
| :--- | :--- | :--- | :--- |
| `GET` | `/api/connections` | Lists all active database connections and connection status. | JSON Array |
| `POST` | `/api/connections` | Registers a new database connection dynamically (PostgreSQL, MySQL, SQL Server, MongoDB) with SQLite persistence. | JSON Object |
| `DELETE` | `/api/connections/{id}` | Disconnects and removes a database connection. | JSON Status |
| `POST` | `/api/connections/{id}/refresh` | Re-scans and discovers newly added spatial tables in the database. | JSON Status |
| `POST` | `/api/connections/refresh` | Re-scans all registered databases. | JSON Status |

---

## 3. Filtering Parameter Keys & Options

All filtering parameter keys are available across **both** Feature Records endpoints (`/ogc/.../items` and `/api/records/.../items`) and Vector Tile endpoints (`/tiles/.../z/x/y.pbf`).

### Comprehensive Parameter Keys Reference Table

| Category | Parameter Key(s) | Aliases / Alternatives | Description & Accepted Formats |
| :--- | :--- | :--- | :--- |
| **CQL / SQL Filter** | `filter` | `filters`, `cql_filter`, `cql_filters`, `cql-filter`, `cql`, `cql2`, `cql2-text` | Full OGC CQL spatial/attribute expression or SQL `WHERE` clause. |
| **Filter Language** | `filter-lang` | `filter_lang` | Language specification: `cql-text`, `cql2-text`, `sql`. |
| **Filter CRS** | `filter-crs` | `filter_crs` | Coordinate Reference System for geometries inside the filter (e.g. `EPSG:4326`). |
| **Explicit WHERE** | `where` | — | Direct SQL `WHERE` clause (sanitized and executed per engine). |
| **Bounding Box** | `bbox` | `minx`, `miny`, `maxx`, `maxy` | Bounding box filter: `minx,miny,maxx,maxy` (e.g., `-125,25,-65,50`). |
| **BBOX CRS** | `bbox-crs` | `bbox_crs`, `bbox_srid` | SRID/CRS of the bbox coordinates (default `4326`). |
| **Datetime** | `datetime` | — | ISO 8601 instant or interval (`start/end`, `start/..`, `../end`). |
| **Datetime Column** | `datetime_column` | `time_column`, `date_column` | Specifies the date/time column to filter against (auto-detected if omitted). |
| **Full-Text Search** | `q` | `search`, `query` | Substring match against string columns or record fields. |
| **Search Column** | `search_column` | — | Restricts the search term to a single specified column. |
| **Attribute Equality** | `?{column}={value}` | — | Exact column match: `?continent=Europe` or `?status=active`. |
| **Attribute IN List** | `?{column}={v1,v2}` | — | Multiple value match: `?type=civilian,military`. |
| **Comparison Op** | `column`, `operator`, `value` | `op`, `val` | Operator comparison: `?column=elevation&op=>=&value=1000`. |
| **Feature IDs** | `ids` | `id` | Comma-separated primary key IDs: `?ids=101,102,103` or `?id=101`. |
| **Point & Radius** | `point`, `radius` | `distance`, `dwithin` | Proximity search: `?point=-73.985,40.748&radius=5000&radius_unit=m`. |
| **Radius Unit** | `radius_unit` | `distance_unit` | Unit for radius: `m`, `meters`, `km`, `mi`, `miles`, `ft`, `feet`. |
| **Spatial Predicate** | `spatial_predicate` | `predicate` | Spatial test: `intersects`, `within`, `contains`, `overlaps`, `dwithin`, `disjoint`. |
| **Arbitrary Geometry** | `geometry` | `polygon` | WKT or GeoJSON geometry string to filter against. |
| **Sorting** | `sortby` | `sort_by`, `orderby`, `order_by`, `sort` | Column name with sort direction (`+col`, `-col`, `col:asc`, `col:desc`, `col ASC`). |
| **Sort Direction** | `sort_order` | `order` | Explicit order: `ASC` or `DESC`. |
| **Limit** | `limit` | `max_features` | Maximum number of rows/features to return. Default `0` returns all records. |
| **Offset** | `offset` | `startindex` | Number of features to skip for pagination. |
| **Page-based** | `page`, `page_size` | — | Alternative pagination: `?page=2&page_size=50`. |
| **Field Selection** | `properties` | `fields`, `columns` | Comma-separated list of columns to include in the output GeoJSON. |
| **Field Exclusion** | `exclude` | — | Comma-separated list of columns to omit from output. |
| **Column Renaming** | `rename` | — | Renames properties: `?rename=old_name:new_name,id:feature_id`. |
| **Geometry Flags** | `include_geometry` | `include_geom` | Set `false` to omit geometry from records (returns GeoJSON with null geometry). |
| **ID Column** | `id_column` | — | Overrides the primary key column name used for feature ID. |

---

### 1. CQL & SQL Filtering (`filter`, `filters`, `cql_filter`, `where`)

The server supports standard OGC CQL (Common Query Language) expressions. You can pass them using either `filter`, `filters`, or `cql_filter`.

#### Example 1: Attribute Filtering with Comparison Operators
```text
GET /ogc/collections/Testing_postgres.public.airports/items?filter=type = 'large_airport' AND elevation_ft > 1000
```
Or using the `filters` alias:
```text
GET /api/records/Testing_postgres.airports/items?filters=continent = 'EU' AND scheduled_service = 'yes'
```

#### Example 2: String Pattern Matching (`LIKE` / `ILIKE`)
```text
GET /api/records/Testing_postgres.airports/items?filter=name ILIKE '%International%'
```

#### Example 3: List Containment (`IN`)
```text
GET /api/records/Testing_postgres.airports/items?filter=iso_country IN ('US', 'CA', 'MX')
```

#### Example 4: Range Filtering (`BETWEEN`)
```text
GET /api/records/Testing_postgres.airports/items?filter=elevation_ft BETWEEN 500 AND 2500
```

---

### 2. Attribute Filtering (`?column=value` & `?column=val1,val2`)

Any query parameter that matches a column/property name in the target layer is automatically applied as an attribute filter.

#### Single Attribute Equality:
```text
GET /api/records/Testing_postgres.airports/items?type=small_airport
```
*Generated SQL:* `type = 'small_airport'`

#### Multiple Attribute Values (Automated `IN` Clause):
```text
GET /api/records/Testing_postgres.airports/items?iso_country=US,CA,MX
```
*Generated SQL:* `iso_country IN ('US', 'CA', 'MX')`

#### Numeric Matching:
```text
GET /api/records/Testing_postgres.airports/items?elevation_ft=1200
```
*Generated SQL:* `elevation_ft = 1200`

#### Combining Multiple Column Parameters:
```text
GET /api/records/Testing_postgres.airports/items?type=large_airport&iso_country=FR&scheduled_service=yes
```
*Generated SQL:* `type = 'large_airport' AND iso_country = 'FR' AND scheduled_service = 'yes'`

---

### 3. Spatial Bounding Box Filtering (`bbox`, `bbox-crs`)

Filter features to those that intersect a geographic bounding box formatted as `minx,miny,maxx,maxy` (West, South, East, North).

#### Standard WGS84 BBOX:
```text
GET /ogc/collections/Testing_postgres.public.airports/items?bbox=-124.84,24.39,-66.88,49.38
```

#### BBOX with Custom CRS:
```text
GET /api/records/Testing_postgres.airports/items?bbox=-13897000,3000000,-7445000,6300000&bbox-crs=EPSG:3857
```

---

### 4. Temporal / Datetime Filtering (`datetime`, `datetime_column`)

Follows the OGC API Features Part 1 temporal filter specification. Supports timestamps in ISO 8601 format.

#### Exact Timestamp Match:
```text
GET /api/records/sensors/items?datetime=2024-06-15T12:00:00Z
```

#### Closed Interval (`start/end`):
```text
GET /api/records/sensors/items?datetime=2024-01-01T00:00:00Z/2024-12-31T23:59:59Z
```
*Generated SQL:* `timestamp_col BETWEEN '2024-01-01T00:00:00Z' AND '2024-12-31T23:59:59Z'`

#### Open Start Interval (`../end`):
```text
GET /api/records/sensors/items?datetime=../2024-06-01T00:00:00Z
```
*Generated SQL:* `timestamp_col <= '2024-06-01T00:00:00Z'`

#### Open End Interval (`start/..`):
```text
GET /api/records/sensors/items?datetime=2024-06-01T00:00:00Z/..
```
*Generated SQL:* `timestamp_col >= '2024-06-01T00:00:00Z'`

#### Explicit Datetime Column:
If a table has multiple date/time columns (e.g. `created_at` and `updated_at`), specify the target column:
```text
GET /api/records/orders/items?datetime=2024-01-01/2024-03-31&datetime_column=created_at
```

---

### 5. Full-Text & Substring Search (`q`, `search`, `query`)

Matches a keyword across text attributes in the layer:

```text
GET /api/records/Testing_postgres.airports/items?q=Heathrow
```

#### Restricting Search to a Specific Column:
```text
GET /api/records/Testing_postgres.airports/items?q=London&search_column=municipality
```

---

### 6. Proximity & Radius Filters (`point`, `radius`, `dwithin`)

Find all features located within a given distance from a point coordinate (`longitude,latitude`).

#### In Meters:
```text
GET /api/records/Testing_postgres.airports/items?point=-0.454,51.470&radius=25000&radius_unit=m
```

#### In Kilometers:
```text
GET /api/records/Testing_postgres.airports/items?point=-0.454,51.470&radius=25&radius_unit=km
```

#### In Miles:
```text
GET /api/records/Testing_postgres.airports/items?point=-73.985,40.748&radius=15&radius_unit=mi
```

---

### 7. Geometry & Polygon Filters (`geometry`, `polygon`)

Filter features against an arbitrary Well-Known Text (WKT) or GeoJSON geometry:

```text
GET /api/records/Testing_postgres.airports/items?geometry=POLYGON((-10 40, 10 40, 10 60, -10 60, -10 40))&spatial_predicate=intersects
```

Available spatial predicates:
- `intersects` (Default)
- `within`
- `contains`
- `overlaps`
- `crosses`
- `touches`
- `disjoint`

---

### 8. Primary Key / ID Filtering (`ids`, `id`)

Retrieve one or more specific features by their primary key:

```text
GET /api/records/Testing_postgres.airports/items?ids=2434,2435,2436
```
Or single ID:
```text
GET /api/records/Testing_postgres.airports/items?id=2434
```

---

### 9. Sorting & Ordering (`sortby`, `sort_by`, `orderby`)

Sort records by one or more attributes in ascending or descending order.

#### OGC API Standard Prefix Syntax:
- `+column` &rarr; Ascending
- `-column` &rarr; Descending

```text
GET /api/records/Testing_postgres.airports/items?sortby=+name
GET /api/records/Testing_postgres.airports/items?sortby=-elevation_ft
```

#### Colon Suffix Syntax:
```text
GET /api/records/Testing_postgres.airports/items?sortby=elevation_ft:desc
GET /api/records/Testing_postgres.airports/items?sortby=name:asc
```

#### Space Suffix Syntax:
```text
GET /api/records/Testing_postgres.airports/items?sortby=elevation_ft DESC
```

---

### 10. Pagination & Limits (`limit`, `offset`, `page`, `page_size`)

By default, `/api/records/.../items` and `/ogc/.../items` return **all matching rows** (`limit=0`). When pagination is desired, use `limit` and `offset`:

```text
GET /api/records/Testing_postgres.airports/items?limit=25&offset=50
```

#### Page-based Pagination:
```text
GET /api/records/Testing_postgres.airports/items?page=3&page_size=25
```
*Automatically sets `offset=50` and `limit=25`.*

When `limit` is specified, the response includes `numberMatched`, `numberReturned`, and hypermedia `next` and `prev` navigation links.

---

### 11. Field Selection & Renaming (`properties`, `fields`, `exclude`, `rename`)

Optimize payload size by including only the properties required by the client application.

#### Include Only Specific Columns:
```text
GET /api/records/Testing_postgres.airports/items?properties=name,iata_code,municipality,elevation_ft
```

#### Exclude Heavy or Sensitive Columns:
```text
GET /api/records/Testing_postgres.airports/items?exclude=raw_payload,internal_notes
```

#### Rename Columns in Output GeoJSON:
```text
GET /api/records/Testing_postgres.airports/items?properties=name,iata_code&rename=iata_code:iata,name:airport_name
```

---

## 4. OGC Common Query Language (CQL) Syntax Guide

`dbtile_serve` includes an internal CQL translation engine (`db/cql.go`) that parses CQL expressions and translates them into native, indexed SQL or BSON queries.

### Attribute Operators

| Operator | Description | CQL Example |
| :--- | :--- | :--- |
| `=` | Equality | `type = 'heliport'` |
| `!=` or `<>` | Inequality | `status != 'closed'` |
| `<` | Less than | `elevation_ft < 500` |
| `<=` | Less than or equal to | `elevation_ft <= 1000` |
| `>` | Greater than | `passengers > 5000000` |
| `>=` | Greater than or equal to | `rating >= 4.5` |
| `LIKE` | Case-sensitive pattern match (`%` wildcard) | `name LIKE 'London%'` |
| `ILIKE` | Case-insensitive pattern match | `name ILIKE '%international%'` |
| `IN (...)` | List containment | `iso_country IN ('US', 'CA', 'GB')` |
| `NOT IN (...)` | Negative list containment | `type NOT IN ('closed', 'seaplane_base')` |
| `BETWEEN ... AND ...` | Closed range check | `elevation_ft BETWEEN 1000 AND 3000` |
| `IS NULL` | Null check | `iata_code IS NULL` |
| `IS NOT NULL` | Not null check | `iata_code IS NOT NULL` |

### Spatial Functions

| Function | Description | Example |
| :--- | :--- | :--- |
| `INTERSECTS(geom, WKT)` | Tests if feature geometry intersects given geometry. | `INTERSECTS(geom, POINT(-0.127 51.507))` |
| `WITHIN(geom, WKT)` | Tests if feature geometry is completely within given geometry. | `WITHIN(geom, POLYGON((-1 51, 1 51, 1 53, -1 53, -1 51)))` |
| `CONTAINS(geom, WKT)` | Tests if feature geometry contains given geometry. | `CONTAINS(geom, POINT(-0.127 51.507))` |
| `DWITHIN(geom, WKT, dist)` | Tests if feature is within `dist` units of geometry. | `DWITHIN(geom, POINT(-73.98 40.75), 0.05)` |
| `BBOX(geom, w, s, e, n)` | Bounding box intersection check. | `BBOX(geom, -10, 40, 10, 60)` |

### Combining Multiple Conditions

Combine spatial and attribute expressions using boolean operators:
```text
filter=(type = 'large_airport' OR type = 'medium_airport') AND elevation_ft >= 500 AND iso_country IN ('FR', 'DE', 'ES')
```

---

## 5. Database Engine Compatibility Matrix

`dbtile_serve` abstracts the underlying engine so that the exact same query syntax works across all 4 database types:

| Capability | PostgreSQL (PostGIS) | MySQL (8.0+) | Microsoft SQL Server | MongoDB (4.0+) |
| :--- | :--- | :--- | :--- | :--- |
| **GeoJSON Records Query** | `ST_AsGeoJSON(geom)` | `ST_AsGeoJSON(geom)` | Native WKB &rarr; Orb GeoJSON | Native GeoJSON documents |
| **All Features (`limit=0`)** | Supported | Supported | Supported | Supported |
| **CQL Attribute Filters** | Translated to native SQL | Translated to native SQL | Translated to native SQL | Translated to BSON query |
| **CQL Spatial Functions** | `ST_Intersects`, `ST_DWithin` | `ST_Intersects`, `ST_Distance` | `.STIntersects()`, `.STDistance()` | `$geoIntersects`, `$geoWithin`, `$nearSphere` |
| **Bounding Box (`bbox`)** | `geom && ST_MakeEnvelope` | `ST_Intersects(geom, ST_GeomFromText)` | `geom.STIntersects(geometry::STGeomFromText)` | `$geoWithin: { $box: [...] }` |
| **Datetime Filter** | Native `TIMESTAMP` filter | Native `DATETIME` filter | Native `DATETIME2` filter | Native ISODate filter |
| **Substring Search (`q`)** | `ILIKE` on text columns | `LIKE` on text columns | `LIKE` on text columns | `$regex` on string fields |
| **Sorting (`sortby`)** | `ORDER BY col ASC/DESC` | `ORDER BY col ASC/DESC` | `ORDER BY col ASC/DESC` | `.Sort(bson.D{{Key: col, Value: 1/-1}})` |
| **Pagination (`limit`/`offset`)** | `LIMIT x OFFSET y` | `LIMIT x OFFSET y` | `OFFSET y ROWS FETCH NEXT x ROWS ONLY` | `.Skip(y).Limit(x)` |

---

## 6. Ready-to-Use Examples & cURL Commands

### 1. Discover all DB Tables Combined (Union Response on `/ogc/collections`):
```bash
curl -s -X GET "http://localhost:4500/ogc/collections" | jq .
```

### 2. Filter Tables on `/ogc/collections` with CQL expressions:
Filter tables by database connection and geometry type directly:
```bash
curl -s -X GET "http://localhost:4500/ogc/collections?filter=database%20%3D%20%27Testing_postgres%27%20AND%20type%20%3D%20%27Point%27" | jq .
```
Or filter using direct parameters:
```bash
curl -s -X GET "http://localhost:4500/ogc/collections?database=Testing_postgres&schema=public&sortby=table" | jq .
```

### 3. OGC Databases Endpoints:
```bash
# List all registered databases
curl -s -X GET "http://localhost:4500/ogc/databases" | jq .

# Get specific database metadata
curl -s -X GET "http://localhost:4500/ogc/databases/Testing_postgres" | jq .
```

### 6. Table Info vs Feature Rows on `/ogc/collections`:
```bash
# Table Info (metadata, fields, SRID, bounds, links)
curl -s -X GET "http://localhost:4500/ogc/collections/Testing_postgres.public.airports" | jq .

# All Features / Rows (GeoJSON FeatureCollection)
curl -s -X GET "http://localhost:4500/ogc/collections/Testing_postgres.public.airports/items" | jq .
```

### 7. Fetch All Features with CQL Filter:
```bash
curl -s -X GET "http://localhost:4500/ogc/collections/Testing_postgres.public.airports/items?filter=type%20%3D%20%27large_airport%27%20AND%20elevation_ft%20%3E%201000" | jq .
```

### 8. Fetch Features with Multiple Attribute Values & Sorting:
```bash
curl -s -X GET "http://localhost:4500/ogc/collections/Testing_postgres.public.airports/items?iso_country=US,CA&sortby=-elevation_ft&limit=10" | jq .
```

### 9. Fetch Features in a Geographic Bounding Box:
```bash
curl -s -X GET "http://localhost:4500/ogc/collections/Testing_postgres.public.airports/items?bbox=-125.0,24.0,-66.9,49.5&limit=50" | jq .
```

### 10. Search Features by Keyword with Column Restriction:
```bash
curl -s -X GET "http://localhost:4500/ogc/collections/Testing_postgres.public.airports/items?q=JFK&search_column=ident" | jq .
```

### 11. Fetch Single Feature by Primary Key:
```bash
curl -s -X GET "http://localhost:4500/ogc/collections/Testing_postgres.public.airports/items/2434" | jq .
```

---

## 7. Summary of URL Mappings

| Desired Action | Recommended URL Pattern | Response Format |
| :--- | :--- | :--- |
| **All Tables (Union of all DBs)** | `GET /ogc/collections` | GeoJSON `FeatureCollection` (table items with bounds, database, schema, fields) |
| **Filtered Tables Catalog** | `GET /ogc/collections?filter=database='X' AND type='Point'`<br>`GET /ogc/collections?database=X&type=Point&sortby=table` | GeoJSON `FeatureCollection` |
| **Collections Catalog List** | `GET /ogc/collections/catalog`<br>`GET /ogc/collections?format=collections` | JSON Catalog list |
| **All Registered Databases** | `GET /ogc/databases` | JSON Object (`databases`, `collections`) |
| **Table Info / Metadata** | `GET /ogc/collections/{table_id}`<br>`GET /ogc/collections/{db}/{table}`<br>`GET /ogc/collections/{db}/{schema}/{table}` | GeoJSON `Feature` (metadata, fields, SRID, extent) |
| **All Features in Table** | `GET /ogc/collections/{table_id}/items`<br>`GET /ogc/collections/{db}/{table}/items`<br>`GET /ogc/collections/{db}/{schema}/{table}/items`<br>`GET /api/records/{layer}/items` | GeoJSON `FeatureCollection` (rows/features with full CQL & param filtering) |
| **Single Feature by ID** | `GET /ogc/collections/{table_id}/items/{recordId}` | GeoJSON `Feature` |
| **Vector Tile (.pbf)** | `GET /tiles/{table_id}/{z}/{x}/{y}.pbf`<br>`GET /tiles/{db}/{table}/{z}/{x}/{y}.pbf`<br>`GET /tiles/{db}/{schema}/{table}/{z}/{x}/{y}.pbf` | Mapbox Vector Tile (`application/vnd.mapbox-vector-tile`) |
| **Layer Metadata (JSON)** | `GET /{connectionId}.{table}.json` | JSON Metadata |
| **Interactive Map Preview** | `GET /{connectionId}.{table}.html` | HTML / MapLibre GL UI |
