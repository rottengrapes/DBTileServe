# Vector Tile Query Parameters Guide (`dbtile_serve`)

This guide provides a comprehensive reference for passing query parameters, CQL spatial and attribute filters, bounding boxes, proximity queries, and styling/pagination options to the `dbtile_serve` tile server.

All parameters documented here are **fully supported across all four spatial database engines**:
- **PostgreSQL / PostGIS**
- **MySQL (8.0+ / 5.7+)**
- **Microsoft SQL Server (2016+)**
- **MongoDB (4.0+)**

---

## Table of Contents
1. [URL Structure & Basic Syntax](#1-url-structure--basic-syntax)
2. [Frontend Integration (MapLibre / Mapbox / OpenLayers)](#2-frontend-integration-maplibre--mapbox--openlayers)
3. [Parameter Categories & Complete Syntax](#3-parameter-categories--complete-syntax)
   - [Category 1: Spatial Bounding Box Filters](#category-1-spatial-bounding-box-filters)
   - [Category 2: Proximity & Distance Radius Filters](#category-2-proximity--distance-radius-filters)
   - [Category 3: Arbitrary Geometry & Polygon Filters](#category-3-arbitrary-geometry--polygon-filters)
   - [Category 4: OGC CQL Spatial & Attribute Filters](#category-4-ogc-cql-spatial--attribute-filters)
   - [Category 5: Dynamic Table Property Filters (`pg_tileserv` style)](#category-5-dynamic-table-property-filters-pg_tileserv-style)
   - [Category 6: Operator Comparison Queries](#category-6-operator-comparison-queries)
   - [Category 7: Feature ID & IDs Filter](#category-7-feature-id--ids-filter)
   - [Category 8: Substring / Text Search](#category-8-substring--text-search)
   - [Category 9: Column Selection, Renaming & Exclusion](#category-9-column-selection-renaming--exclusion)
   - [Category 10: Sorting & Ordering](#category-10-sorting--ordering)
   - [Category 11: Pagination & Limits](#category-11-pagination--limits)
   - [Category 12: MVT Resolution, Extent & Buffer Tuning](#category-12-mvt-resolution-extent--buffer-tuning)
   - [Category 13: Geometry Processing Modifiers (Centroid, Simplification, Clipping)](#category-13-geometry-processing-modifiers)
   - [Category 14: CRS & Projections](#category-14-crs--projections)
4. [Real-World Use Cases & Practical Recipes](#4-real-world-use-cases--practical-recipes)
   - [Use Case 1: Real Estate & Property Discovery (Dropdowns & Price Sliders)](#use-case-1-real-estate--property-discovery)
   - [Use Case 2: Logistics & "Find Near Me" (Proximity Radius Catchment)](#use-case-2-logistics--find-near-me)
   - [Use Case 3: Disaster Management & Custom Drawn Geofence (CQL Spatial Intersects)](#use-case-3-disaster-management--custom-drawn-geofence)
   - [Use Case 4: Mobile & Low-Bandwidth Performance Optimization (Centroid + Simplification)](#use-case-4-mobile--low-bandwidth-performance-optimization)
   - [Use Case 5: Interactive Search Bar & Leaderboard (Search + Ordering + Pagination)](#use-case-5-interactive-search-bar--leaderboard)
   - [Use Case 6: Dynamic UI Filter Integration in `mvt.html` / MapLibre GL](#use-case-6-dynamic-ui-filter-integration-in-mvthtml--maplibre-gl)
5. [Combining Multiple Query Parameters](#5-combining-multiple-query-parameters)
6. [Database Engine Execution Details](#6-database-engine-execution-details)
7. [Ready-to-Use Examples & cURL Commands](#7-ready-to-use-examples--curl-commands)

---

## 1. URL Structure & Basic Syntax

Vector tiles are served in standard Mapbox Vector Tile format (`.pbf`). Query parameters are appended to the standard Slippy Map tile URL using `?key=value&key2=value2`:

```text
http://<host>:<port>/{connection_id}.{schema}.{table}/{z}/{x}/{y}.pbf?param1=val1&param2=val2
```

### URL Parameter Rules:
- **Case-Insensitive Keys**: Parameter names are case-insensitive (`?filter=...`, `?FILTER=...`, and `?Filter=...` all work).
- **URL Encoding**: When passing spaces, commas, or special characters (like quotes in WKT or CQL), URL-encode them (e.g. space &rarr; `%20` or `+`, `'` &rarr; `%27`).
- **Deterministic Caching**: All parameters are hashed into the tile cache key. If you change a parameter, you will automatically receive the freshly filtered tile.

---

## 2. Frontend Integration (MapLibre / Mapbox / OpenLayers)

### MapLibre GL JS / Mapbox GL JS (as in `mvt.html`)

```javascript
// Base tile URL with filters
const MVT_URL = "http://localhost:17800/prod_pg.public.buildings/{z}/{x}/{y}.pbf" +
    "?status=active" +
    "&fields=id,name,floors,height" +
    "&limit=500";

map.addSource("buildings-source", {
    type: "vector",
    tiles: [MVT_URL],
    minzoom: 0,
    maxzoom: 22
});

map.addLayer({
    id: "buildings-fill",
    type: "fill",
    source: "buildings-source",
    "source-layer": "prod_pg.public.buildings", // or layer table name
    paint: {
        "fill-color": "#0080ff",
        "fill-opacity": 0.6
    }
});
```

---

## 3. Parameter Categories & Complete Syntax

---

### Category 1: Spatial Bounding Box Filters

Filter features so only geometries intersecting a custom bounding box are returned in the tile.

| Parameter | Type / Format | Description |
| :--- | :--- | :--- |
| `bbox` | `minx,miny,maxx,maxy` | Comma-separated bounds (lon_min, lat_min, lon_max, lat_max) |
| `minx`, `miny`, `maxx`, `maxy` | Float numbers | Individual bounding box coordinates |
| `bbox_srid` | Integer (e.g. `4326`, `3857`) | Coordinate reference system of bbox (default `4326`) |

#### Examples:
```text
# Combined bbox
?bbox=-74.05,40.70,-73.95,40.80

# Separate coordinates
?minx=-74.05&miny=40.70&maxx=-73.95&maxy=40.80

# Bounding box in Web Mercator meters
?bbox=-8240000,4970000,-8230000,4980000&bbox_srid=3857
```

---

### Category 2: Proximity & Distance Radius Filters

Find all features located within a specific radial distance from a point.

| Parameter | Type / Format | Description |
| :--- | :--- | :--- |
| `point` | `lon,lat` or `x,y` | Center coordinate (e.g. `-73.985,40.748`) |
| `radius` / `distance` | Number or Number+Unit | Distance from point (defaults to meters). Accepts inline unit suffix (`500m`, `5km`, `3mi`, `1000ft`) |
| `radius_unit` / `distance_unit` | String | Measurement unit: `meters`, `kilometers` (`km`), `miles` (`mi`), `feet` (`ft`) |

#### Examples:
```text
# 500 meters around point (lon, lat)
?point=-73.9851,40.7488&radius=500

# 5 kilometers with unit parameter
?point=-73.9851,40.7488&distance=5&distance_unit=km

# Inline unit string
?point=-73.9851,40.7488&radius=3mi
```

---

### Category 3: Arbitrary Geometry & Polygon Filters

Filter features against custom polygonal boundaries passed as Well-Known Text (WKT) or GeoJSON.

| Parameter | Format | Description |
| :--- | :--- | :--- |
| `polygon` | WKT `POLYGON((...))` | WKT Polygon boundary |
| `geometry` | WKT or GeoJSON String | Arbitrary WKT or GeoJSON geometry object |
| `spatial_predicate` / `predicate` | String | Predicate: `intersects` (default), `within`, `contains`, `overlaps`, `touches`, `crosses`, `disjoint`, `dwithin` |

#### Examples:
```text
# Filter by WKT Polygon
?polygon=POLYGON((-74.01 40.71, -73.95 40.71, -73.95 40.75, -74.01 40.75, -74.01 40.71))

# Filter by GeoJSON geometry string
?geometry={"type":"Polygon","coordinates":[[[-74.01,40.71],[-73.95,40.71],[-73.95,40.75],[-74.01,40.75],[-74.01,40.71]]]}

# Specify 'within' predicate (features strictly inside polygon)
?polygon=POLYGON((-74.01 40.71, -73.95 40.71, -73.95 40.75, -74.01 40.75, -74.01 40.71))&spatial_predicate=within
```

---

### Category 4: OGC CQL Spatial & Attribute Filters

The `filter` parameter accepts standard OGC Common Query Language (CQL), SQL WHERE expressions, and spatial predicates.

| Query Parameter Alias | Purpose |
| :--- | :--- |
| `filter` | Standard CQL / SQL filter expression |
| `cql_filter`, `cql`, `cql-filter` | Geoserver / OGC compatible aliases |
| `where` | Explicit SQL WHERE clause (or MongoDB ExtJSON) |

#### Supported CQL Spatial Functions:
- `INTERSECTS(geom, POLYGON(...))`
- `CONTAINS(geom, POLYGON(...))`
- `WITHIN(geom, POLYGON(...))`
- `DISJOINT(geom, POLYGON(...))`
- `TOUCHES(geom, POLYGON(...))`
- `CROSSES(geom, POLYGON(...))`
- `OVERLAPS(geom, POLYGON(...))`
- `EQUALS(geom, POLYGON(...))`
- `DWITHIN(geom, POINT(...), 500)`
- `BBOX(geom, minx, miny, maxx, maxy)` or `BBOX(minx, miny, maxx, maxy)`

#### Flexible CQL Syntax Handling:
1. **Single Argument (Omitted Column Name)**:
   The geometry column is optional. The engine automatically inserts the table's geometry column:
   ```text
   ?filter=INTERSECTS(POLYGON((-74.01 40.71, -73.95 40.71, -73.95 40.75, -74.01 40.75, -74.01 40.71)))
   ```
2. **Inverted Arguments**:
   Works regardless of argument order:
   ```text
   ?filter=INTERSECTS(POLYGON((-74.01 40.71, ...)), geom)
   ```
3. **Generic Geometry Column Placeholders**:
   Placeholders like `geom`, `geometry`, `the_geom`, `shape` are automatically mapped to the table's real geometry column.
4. **Quoted or Unquoted WKT**:
   Both `INTERSECTS(geom, POLYGON(...))` and `INTERSECTS(geom, 'POLYGON(...)')` are valid.
5. **Raw WKT Directly in `filter`**:
   Passing a raw WKT string automatically wraps it in an `INTERSECTS` check:
   ```text
   ?filter=POLYGON((-74.01 40.71, -73.95 40.71, -73.95 40.75, -74.01 40.75, -74.01 40.71))
   ```
6. **Automatic Coordinate System Detection**:
   Coordinates in meters (e.g. Web Mercator $X, Y > 180$) are automatically detected and transformed.
7. **EWKT with Explicit SRID**:
   ```text
   ?filter=INTERSECTS(geom, SRID=3857;POLYGON((-8238234 4972341, -8232123 4972341, -8232123 4977000, -8238234 4977000, -8238234 4972341)))
   ```
8. **Combining Spatial & Attribute CQL**:
   ```text
   ?filter=INTERSECTS(POLYGON((...))) AND status = 'active' AND height >= 50
   ```

---

### Category 5: Dynamic Table Property Filters (`pg_tileserv` style)

Any URL query parameter that matches a column of the requested table is automatically converted into an attribute filter without writing SQL or CQL:

| Parameter Pattern | SQL Generated | MongoDB Generated |
| :--- | :--- | :--- |
| `?status=active` | `status = 'active'` | `{"status": "active"}` |
| `?type=residential,commercial` | `type IN ('residential', 'commercial')` | `{"type": {"$in": ["residential", "commercial"]}}` |
| `?floors=5` | `floors = 5` (numeric unquoted) | `{"floors": 5}` |
| `?category_id=1,2,3` | `category_id IN (1, 2, 3)` | `{"category_id": {"$in": [1, 2, 3]}}` |
| `?country=France&active=true` | `(country = 'France') AND (active = true)` | `{"country": "France", "active": true}` |

---

### Category 6: Operator Comparison Queries

When you want explicit structured comparisons without writing raw SQL:

| Parameter | Options | Description |
| :--- | :--- | :--- |
| `column` | String | Target column name |
| `operator` / `op` | `eq`, `neq`, `gt`, `gte`, `lt`, `lte`, `in`, `not_in`, `like`, `ilike`, `is_null`, `is_not_null`, `between` | Comparison operator |
| `value` / `val` | String / Number / Range | Comparison target value |

#### Operator Syntax Reference:
```text
# Equals: status = 'active'
?column=status&operator=eq&value=active

# Greater than or equal: height >= 100
?column=height&operator=gte&value=100

# Between range: year BETWEEN 2000 AND 2025
?column=year&operator=between&value=2000,2025

# In list: zone IN ('commercial', 'industrial')
?column=zone&operator=in&value=commercial,industrial

# Substring match: name LIKE '%Hospital%'
?column=name&operator=like&value=%Hospital%

# Is null check
?column=deleted_at&operator=is_null
```

---

### Category 7: Feature ID & IDs Filter

Filter features by single or multiple primary key IDs:

| Parameter | Example | Description |
| :--- | :--- | :--- |
| `ids` | `1,2,3,4,5` | Comma-separated list of feature IDs (`IN (...)`) |
| `id` | `42` | Single feature ID filter |
| `id_column` | `custom_id` or `gid` | Override default feature ID column name |

#### Examples:
```text
# Specific list of IDs
?ids=101,102,103

# Single ID
?id=5001

# Override primary key column
?id_column=osm_id&ids=482910,482911
```

---

### Category 8: Substring / Text Search

Quick text search across columns:

| Parameter | Example | Description |
| :--- | :--- | :--- |
| `search` | `Hospital` | Text to search for (case-insensitive substring match) |
| `search_column` | `name` | Target column to search (if omitted, searches all text columns) |

#### Examples:
```text
# Search 'Central' in 'name' column
?search=Central&search_column=name

# Search 'University' across all candidate text columns
?search=University
```

---

### Category 9: Column Selection, Renaming & Exclusion

Control which feature properties are serialized into the MVT vector tile payload. Omitting unwanted properties reduces tile size and accelerates map rendering:

| Parameter | Example | Description |
| :--- | :--- | :--- |
| `fields` / `columns` / `properties` | `id,name,floors` | Include ONLY these properties in the tile |
| `exclude` | `created_at,metadata` | Exclude specific properties from the tile |
| `rename` | `name:title,type:category` | Rename property keys in the generated MVT |
| `include_geometry` | `true` or `false` | Include or omit geometry (default `true`) |
| `include_id` | `true` or `false` | Include or omit feature ID in MVT output (default `true`) |

#### Examples:
```text
# Only keep id and name
?fields=id,name

# Keep everything except large metadata columns
?exclude=raw_json,history_log

# Rename 'facility_name' to 'title' in tile properties
?rename=facility_name:title,bldg_type:type
```

---

### Category 10: Sorting & Ordering

Sort features inside the tile:

| Parameter | Example | Description |
| :--- | :--- | :--- |
| `sort_by` / `order_by` | `population` | Column to sort by |
| `sort_order` / `order` | `asc` or `desc` | Direction (default `asc`) |
| Shorthand prefix | `-created_at` or `+name` | Leading `-` means descending, `+` means ascending |

#### Examples:
```text
# Sort by height descending
?sort_by=height&sort_order=desc

# Shorthand descending
?sort_by=-created_at
```

---

### Category 11: Pagination & Limits

Control the maximum number of features returned per tile:

| Parameter | Example | Description |
| :--- | :--- | :--- |
| `limit` / `max_features` | `500` | Maximum number of features returned in the tile |
| `offset` | `100` | Number of features to skip |
| `page` & `page_size` | `page=2&page_size=50` | Automatically sets `limit=50&offset=50` |

> **Note**: Even if no limit is requested, the tile engine applies a safe adaptive limit to prevent network freezes on dense datasets at low zoom levels.

#### Examples:
```text
# Limit to 100 features
?limit=100

# Second page of 50 features
?page=2&page_size=50
```

---

### Category 12: MVT Resolution, Extent & Buffer Tuning

Fine-tune vector tile pixel resolution and buffer margins:

| Parameter | Default | Recommended | Description |
| :--- | :--- | :--- | :--- |
| `resolution` / `extent` / `tile_size` | `4096` | `2048` or `4096` | Tile coordinate extent in pixels |
| `buffer` / `tile_buffer` | `256` | `64` to `256` | Extra pixel buffer around tile boundary to prevent clipped label cutoffs |

#### Examples:
```text
# Standard high-resolution tile with 128px buffer
?resolution=4096&buffer=128

# Compact lower-resolution tile for fast mobile networks
?resolution=2048&buffer=64
```

---

### Category 13: Geometry Processing Modifiers

Modify geometries on-the-fly before packaging into vector tiles:

| Parameter | Type / Example | Description |
| :--- | :--- | :--- |
| `centroid` | `true` or `false` | Convert polygons and lines to their center `Point` (ideal for label placement) |
| `simplify` | `true`, `false`, or Number | Enable/disable Douglas-Peucker simplification, or specify tolerance |
| `tolerance` | Float (e.g. `1.5`) | Simplification pixel tolerance threshold |
| `clip` | `true` or `false` | Clip geometries to tile boundary + buffer (default `true`) |

#### Examples:
```text
# Render polygons as centroid points
?centroid=true

# Custom simplification tolerance
?simplify=true&tolerance=2.0

# Disable tile boundary clipping
?clip=false
```

---

### Category 14: CRS & Projections

Specify coordinate systems for inputs or outputs:

| Parameter | Example | Description |
| :--- | :--- | :--- |
| `srid` / `input_srid` / `crs` | `4326` or `EPSG:4326` | Spatial Reference System of input coordinates (default 4326) |
| `output_srid` | `3857` | Output projection (default Web Mercator `3857`) |
| `geometry_column` | `shape` | Select specific spatial column for multi-geometry tables |
| `geometry_type` | `POINT`, `POLYGON` | Filter by geometry subtype |

#### Examples:
```text
# Input coordinates are in EPSG:4326
?crs=EPSG:4326

# Target specific geometry column
?geometry_column=the_geom
```

---

## 4. Real-World Use Cases & Practical Recipes

---

### Use Case 1: Real Estate & Property Discovery
**Goal**: A real estate portal allows users to filter millions of land parcels by property type, status, and price range, showing only the highest-value properties first.

* **Business Requirements**:
  - Show only `residential` or `commercial` properties
  - Filter for `active` listings
  - Minimum price: `$500,000`
  - Show the top 100 listings sorted from most expensive to least expensive
  - Send only essential fields (`id`, `address`, `price`, `type`) to save mobile bandwidth

* **Request URL**:
  ```text
  http://localhost:17800/realty_db.public.parcels/{z}/{x}/{y}.pbf
    ?type=residential,commercial
    &status=active
    &column=price&operator=gte&value=500000
    &fields=id,address,price,type
    &sort_by=-price
    &limit=100
  ```

* **What Happens Behind the Scenes**:
  - `?type=residential,commercial` translates to `type IN ('residential', 'commercial')`.
  - `?status=active` translates to `status = 'active'`.
  - `&column=price&operator=gte&value=500000` translates to `price >= 500000`.
  - `&sort_by=-price` executes `ORDER BY price DESC`.
  - The database trims 25,000 dense parcels down to the top 100, shrinking tile payload from **2.4 MB** down to **16 KB**.

---

### Use Case 2: Logistics & "Find Near Me"
**Goal**: A delivery dispatch dashboard needs to find all operational courier hubs or charging stations located within a **5-kilometer catchment radius** around a distribution center at `(-73.9851, 40.7488)`.

* **Business Requirements**:
  - Center point: `(-73.9851, 40.7488)`
  - Catchment radius: `5 km`
  - Operational status: `available`
  - Include contact details: `name`, `capacity`, `phone`

* **Request URL**:
  ```text
  http://localhost:17800/logistics_db.public.hubs/{z}/{x}/{y}.pbf
    ?point=-73.9851,40.7488
    &radius=5km
    &status=available
    &fields=id,name,capacity,phone
  ```

* **What Happens Behind the Scenes**:
  - The server parses `5km` into meters (`5000.0 m`).
  - **PostgreSQL**: Queries using `ST_DWithin(t."geom", ST_SetSRID(ST_Point(-73.9851, 40.7488), 4326)::geography, 5000)`.
  - **MySQL**: Uses `ST_Distance_Sphere(geom, ST_GeomFromText('POINT(-73.9851 40.7488)', 4326)) <= 5000`.
  - **SQL Server**: Uses `geom.STDistance(geometry::STGeomFromText('POINT(-73.9851 40.7488)', 4326)) <= 5000`.
  - **MongoDB**: Runs geospatial `$centerSphere: [[-73.9851, 40.7488], 5000 / 6378137]`.

---

### Use Case 3: Disaster Management & Custom Drawn Geofence
**Goal**: An emergency response commander draws a polygon hazard perimeter (wildfire evacuation zone or flood surge) on a map and needs to render only the **high-risk public infrastructure** inside that exact zone.

* **Business Requirements**:
  - Filter by drawn polygon: `POLYGON((-74.01 40.71, -73.95 40.71, -73.95 40.75, -74.01 40.75, -74.01 40.71))`
  - Infrastructure types: `hospital` or `power_station`
  - Risk classification: `high`

* **Request URL**:
  ```text
  http://localhost:17800/emergency_db.public.infrastructure/{z}/{x}/{y}.pbf
    ?filter=INTERSECTS(POLYGON((-74.01 40.71, -73.95 40.71, -73.95 40.75, -74.01 40.75, -74.01 40.71))) 
    AND category IN ('hospital', 'power_station') 
    AND risk_level = 'high'
  ```

* **What Happens Behind the Scenes**:
  - OGC CQL parser recognizes `INTERSECTS(...)`, automatically detects coordinate system `EPSG:4326`, and binds the layer's geometry column.
  - Combines the spatial polygon check with attribute filters (`category IN (...) AND risk_level = 'high'`).
  - Guarantees zero features outside the boundary are processed or transmitted.

---

### Use Case 4: Mobile & Low-Bandwidth Performance Optimization
**Goal**: A city inspection app renders **100,000 building footprint polygons** on mobile phones. Detailed polygon geometry causes frame drops and high memory consumption on mobile devices.

* **Business Requirements**:
  - Convert heavy polygon buildings into lightweight point centroids (`Point`) for fast marker rendering
  - Apply Douglas-Peucker simplification tolerance (`2.0 px`)
  - Drop 15 internal tracking columns and keep only `id`, `facility_name`, `category`
  - Rename `facility_name` to `title` so the frontend can easily read `feature.properties.title`
  - Reduce tile buffer to `64 px` to minimize cross-tile duplication

* **Request URL**:
  ```text
  http://localhost:17800/city_db.public.buildings/{z}/{x}/{y}.pbf
    ?centroid=true
    &simplify=true&tolerance=2.0
    &fields=id,facility_name,category
    &rename=facility_name:title
    &buffer=64
  ```

* **What Happens Behind the Scenes**:
  - `centroid=true` computes the centroid of each building polygon (`ST_Centroid` in PostGIS or planar centroid in Go `TileProcessor`).
  - `fields=...` eliminates heavy metadata columns from the MVT binary buffer.
  - `rename=facility_name:title` remaps the property key inside the protobuf dictionary.
  - Client memory usage drops by **90%**, and tiles render at 60 FPS on mobile.

---

### Use Case 5: Interactive Search Bar & Leaderboard
**Goal**: A healthcare directory provides an autocomplete search bar for hospitals and displays the **Top 25 largest facilities** by number of beds with pagination.

* **Business Requirements**:
  - Search term: `"Memorial"` in the `name` column
  - Sort by bed count descending
  - Page 1: 25 results
  - Page 2: 25 results

* **Request URLs**:
  ```text
  # Page 1 (Top 25)
  http://localhost:17800/health_db.public.hospitals/{z}/{x}/{y}.pbf
    ?search=Memorial
    &search_column=name
    &sort_by=-beds
    &page=1&page_size=25

  # Page 2 (Next 25)
  http://localhost:17800/health_db.public.hospitals/{z}/{x}/{y}.pbf
    ?search=Memorial
    &search_column=name
    &sort_by=-beds
    &page=2&page_size=25
  ```

* **What Happens Behind the Scenes**:
  - `search=Memorial` executes case-insensitive substring matching (`ILIKE '%Memorial%'` or MongoDB `$regex`).
  - `sort_by=-beds` adds `ORDER BY beds DESC` (shorthand `-` indicates descending order).
  - `page=2&page_size=25` calculates `LIMIT 25 OFFSET 25` (or SQL Server `OFFSET 25 ROWS FETCH NEXT 25 ROWS ONLY`).

---

### Use Case 6: Dynamic UI Filter Integration in `mvt.html` / MapLibre GL
**Goal**: Seamlessly wire up dropdowns, sliders, and search inputs in your web app to update vector tiles in real-time without reloading the page.

* **HTML Controls**:
  ```html
  <div class="filter-bar">
      <!-- Search Input -->
      <input type="text" id="searchInput" placeholder="Search by name..." />

      <!-- Category Dropdown -->
      <select id="categorySelect">
          <option value="">All Categories</option>
          <option value="commercial">Commercial</option>
          <option value="residential">Residential</option>
          <option value="industrial">Industrial</option>
      </select>

      <!-- Min Floors Slider -->
      <label>Min Floors: <span id="floorsVal">1</span></label>
      <input type="range" id="floorsSlider" min="1" max="50" value="1" />
  </div>
  ```

* **JavaScript Controller**:
  ```javascript
  const BASE_URL = "http://localhost:17800/prod_pg.public.buildings/{z}/{x}/{y}.pbf";

  function buildDynamicTileUrl() {
      const params = new URLSearchParams();

      // 1. Category dropdown
      const category = document.getElementById("categorySelect").value;
      if (category) {
          params.set("type", category);
      }

      // 2. Search text
      const search = document.getElementById("searchInput").value.trim();
      if (search) {
          params.set("search", search);
          params.set("search_column", "name");
      }

      // 3. Minimum floors slider (structured operator)
      const floors = document.getElementById("floorsSlider").value;
      if (parseInt(floors, 10) > 1) {
          params.set("column", "floors");
          params.set("operator", "gte");
          params.set("value", floors);
      }

      // 4. Performance & field defaults
      params.set("fields", "id,name,floors,type");
      params.set("limit", "500");

      const query = params.toString();
      return query ? `${BASE_URL}?${query}` : BASE_URL;
  }

  function refreshMapTiles() {
      const newUrl = buildDynamicTileUrl();
      const source = map.getSource("mvt-source");

      if (source && source.setTiles) {
          // Smoothly updates vector tiles on the map
          source.setTiles([newUrl]);
      }
  }

  // Bind event listeners
  document.getElementById("categorySelect").addEventListener("change", refreshMapTiles);
  document.getElementById("searchInput").addEventListener("input", refreshMapTiles);
  document.getElementById("floorsSlider").addEventListener("input", function (e) {
      document.getElementById("floorsVal").innerText = e.target.value;
      refreshMapTiles();
  });
  ```

---

## 5. Combining Multiple Query Parameters

You can combine any number of parameters across all 14 categories. The engine joins them seamlessly with `AND`:

```text
http://localhost:17800/prod_pg.public.parcels/{z}/{x}/{y}.pbf
  ?status=active
  &category=commercial,industrial
  &column=assessed_value&operator=gte&value=500000
  &fields=id,parcel_id,owner,assessed_value,zoning
  &rename=assessed_value:value,parcel_id:code
  &sort_by=-assessed_value
  &limit=250
  &resolution=4096
  &buffer=128
```

---

## 6. Database Engine Execution Details

Here is how each database executes these parameters:

### PostgreSQL / PostGIS
- Executes **100% database-side** inside PostGIS.
- Uses native `ST_TileEnvelope`, `ST_AsMVTGeom`, and `ST_AsMVT`.
- Filters, sorting, and limits are injected directly into the SQL query:
  ```sql
  SELECT ST_AsMVT(mvtgeom, 'layer_name', 4096, 'geom') FROM (
      SELECT ST_AsMVTGeom(ST_Transform(t."geom", 3857), ST_TileEnvelope(14, 4823, 6160), 4096, 128, true) AS "geom",
             t."id", t."name" AS "title"
      FROM "public"."parcels" t
      WHERE ST_Intersects(t."geom", ST_Transform(ST_TileEnvelope(14, 4823, 6160), 4326))
        AND (t."status" = 'active')
      ORDER BY t."assessed_value" DESC
      LIMIT 250
  ) mvtgeom;
  ```

### MySQL (8.0+ / 5.7+)
- Applies SQL filters, bounding box, sorting, and limits in MySQL:
  ```sql
  SELECT `id`, `name`, ST_AsBinary(`geom`) AS `_geom`
  FROM `db`.`parcels`
  WHERE `geom` IS NOT NULL
    AND (MBRIntersects(`geom`, ST_GeomFromText(?, 4326)) OR MBRIntersects(`geom`, ST_GeomFromText(?, 4326)))
    AND (`status` = 'active')
  ORDER BY `assessed_value` DESC
  LIMIT 250;
  ```
- Streaming rows are transformed and clipped into MVT protocol buffers in Go via the in-memory tile processor.

### Microsoft SQL Server
- Injects spatial envelope and filters into SQL Server:
  ```sql
  SELECT TOP 250 [id], [name], [geom].STAsBinary() AS [_geom]
  FROM [dbo].[parcels] WITH (NOLOCK)
  WHERE [geom] IS NOT NULL
    AND ([geom].STIntersects(geometry::STGeomFromText(?, 4326)) = 1)
    AND ([status] = 'active')
  ORDER BY [assessed_value] DESC;
  ```
- Slices and packages geometries into MVT in Go.

### MongoDB
- Converts spatial and attribute filters into BSON queries:
  ```json
  {
    "geometry": {
      "$geoIntersects": {
        "$geometry": {
          "type": "Polygon",
          "coordinates": [...]
        }
      }
    },
    "status": "active"
  }
  ```
- Reads coordinates directly via high-speed BSON deserializer and compiles MVT vector tiles.

---

## 7. Ready-to-Use Examples & cURL Commands

### 1. Bounding Box Filter
```bash
curl -o tile.pbf "http://localhost:17800/my_db.public.roads/12/1205/1539.pbf?bbox=-74.05,40.70,-73.95,40.80"
```

### 2. Proximity Query (3km Radius from Point)
```bash
curl -o tile.pbf "http://localhost:17800/my_db.public.pois/14/4823/6160.pbf?point=-73.9851,40.7488&radius=3km"
```

### 3. OGC CQL Spatial Intersects + Attribute Filter
```bash
curl -o tile.pbf "http://localhost:17800/my_db.public.zones/13/2411/3080.pbf?filter=INTERSECTS(POLYGON((-74.01%2040.71,-73.95%2040.71,-73.95%2040.75,-74.01%2040.75,-74.01%2040.71)))%20AND%20status='active'"
```

### 4. Dynamic Column Filters + Column Selection + Rename
```bash
curl -o tile.pbf "http://localhost:17800/my_db.public.buildings/14/4823/6160.pbf?status=active&type=commercial,office&fields=id,name,height&rename=name:title"
```

### 5. Text Search + Sorting + Limit
```bash
curl -o tile.pbf "http://localhost:17800/my_db.public.hospitals/12/1205/1539.pbf?search=General&sort_by=-capacity&limit=50"
```

### 6. Convert Polygons to Centroids + High Buffer
```bash
curl -o tile.pbf "http://localhost:17800/my_db.public.countries/4/4/6.pbf?centroid=true&buffer=256"
```
