# Performance, Caching and Benchmarks

This document describes DBTileServe's tile pipeline: how a tile request is
served, the two-level cache, database-specific optimisations, configuration,
and the benchmark against Martin and GeoServer/GeoWebCache.

## Architecture

```
 client (MapLibre / OpenLayers, XYZ vector source)
   │  GET /tiles/{conn}/{layer}/{z}/{x}/{y}.pbf      (also /api/v1/tiles/…, /api/tiles/…)
   ▼
 HTTP middleware: cache headers · CORS · auth (tiles are public) · gzip for non-tile responses
   ▼
 requestTiles ── fetchTile: resolve layer → parse options → cache key
   ▼
 tilecache.Service
   ├─ L1 memory LRU (sharded, byte-bounded, TTL) ─────────── hit → response
   ├─ single-flight: one generation per key, ref-counted waiters
   ├─ L2 Redis (optional, shared by workers, circuit breaker) ─ hit → store L1 → response
   └─ generate (bounded by TILE_MAX_CONCURRENCY, TILE_QUERY_TIMEOUT)
         ▼
      database adapter (common interface, database-specific SQL)
        PostgreSQL/PostGIS  ST_AsMVT + ST_AsMVTGeom in the database
        MySQL / SQL Server / MongoDB  spatial index query → Go: clip, simplify, encode (orb)
         ▼
      gzip once (BestSpeed) → store L2 + L1 → response
   ▼
 response: Content-Type application/vnd.mapbox-vector-tile, Content-Encoding gzip,
           ETag, Cache-Control, Vary; If-None-Match → 304
```

Code: `tilecache/` (cache, single-flight, metrics), `tile_pipeline.go` (configuration,
keys, HTTP handling, invalidation, pool metrics), `tile_warm.go` (warming),
`db/` (adapters).

## Request lifecycle

1. **Routing.** Tile routes are public (no API key) and bypass the response-compression
   middleware: tiles are already stored compressed.
2. **Layer resolution.** The layer and its database adapter are looked up in the
   in-memory registry (no database round trip).
3. **Cache key.** `t:{connection}:{layer}:{data versions}:{z}:{x}:{y}:{params}` where
   `params` hashes every query parameter (sorted, so order doesn't matter) plus the
   server settings that change tile bytes (extent, buffer, feature cap, layer aliases,
   simplification). Data versions are the global, connection and layer invalidation
   counters.
4. **L1 lookup** (in-process). Hit → respond.
5. **Single-flight.** Concurrent requests for the same key wait for one generation. The
   generation runs on its own context: a client that disconnects doesn't fail the
   others, and the query is cancelled only when *every* waiter has gone.
6. **L2 lookup** (Redis, 100 ms timeout). Hit → copy into L1 → respond.
7. **Generation.** Waits for one of `TILE_MAX_CONCURRENCY` slots (cache hits never
   wait), then runs the adapter with `TILE_QUERY_TIMEOUT`.
8. **Store.** The tile is gzip-compressed once, its ETag computed once, then stored in
   Redis and L1. Empty tiles are cached too.
9. **Response.** Gzip clients get the stored bytes as-is; others get it decompressed.
   `If-None-Match` matching the ETag → `304 Not Modified`.

Errors: queue full → `503` with `Retry-After`, timeout → `504`, client gone → logged at
debug level only. Failed generations are never cached.

## Caching

| | L1 memory | L2 Redis |
|---|---|---|
| Scope | one process | shared by all workers, survives restarts |
| Eviction | LRU by bytes (`TILE_MEMORY_CACHE_MAX_SIZE`) + TTL | Redis TTL (+ your `maxmemory-policy`) |
| Value | gzip body + ETag | 1-byte flags + 8-byte hash + gzip body (no serialisation layer) |
| Failure | — | 100 ms timeouts; after an error Redis is bypassed for 5 s, so an outage degrades to L1 + database |

**Redis in the Docker image (dbtileserve_redis).** With `CACHE_ENABLE=true`
(default) and no `REDIS_URL`, the image starts its own private Redis
(`docker-entrypoint.sh`) and uses it as L2: it listens only on a unix socket
inside the container (`/run/dbtileserve_redis/redis.sock`, TCP disabled), so it
can neither clash with nor reach any other Redis on the host or network. It has
no persistence and an LRU budget of `EMBEDDED_REDIS_MAXMEMORY` (256 MB); if it
dies it is restarted, and meanwhile tiles come from L1 and the database.
`REDIS_URL` in `.env` (or the environment) replaces it with that Redis - keys
are prefixed (`REDIS_KEY_PREFIX`, default `dbt:`), always carry a TTL, and are
never flushed. `EMBEDDED_REDIS=false` = memory cache only; `CACHE_ENABLE=false`
= no cache and no Redis. `GET /api/cache/stats` reports
`"redis_mode": "embedded" | "external" | ""`.

**Invalidation** uses data versions embedded in keys, so it is O(1) and works across
workers: bumping a version makes older entries unreachable (they then age out).

```bash
# one layer / one connection / everything (API key required)
curl -X POST -H "X-API-Key: $API_KEY" -H 'Content-Type: application/json' \
     -d '{"connection":"main","layer":"public.roads"}' http://host/api/cache/invalidate
curl -X POST -H "X-API-Key: $API_KEY" -d '{"connection":"main"}' http://host/api/cache/invalidate
curl -X POST -H "X-API-Key: $API_KEY" http://host/api/cache/invalidate        # or /api/cache/purge
```

The invalidating worker sees the change immediately; other workers within
`TILE_CACHE_VERSION_REFRESH` (default 1 s). Adding, updating or removing a connection
purges all tiles, as before.

**Tenant isolation.** Keys always include the connection ID, so two connections exposing
the same `schema.table` never share tiles (the previous cache keyed on `schema.table`
only), and different filters/parameters never share tiles. Tile endpoints are
unauthenticated by design (as before); if tile data must not be cached by shared
proxies, set `TILE_HTTP_CACHE_CONTROL=private, max-age=60`.

**Statistics:** `GET /api/cache/stats[?connection=<id>]` (API key). Besides the
configuration (`backend`, `ttl_seconds`, ...) it returns cumulative counters for
the process (`counters`) and per connection (`connections`): `requests`, `hits`
(`l1_hits` + `l2_hits`), `misses` (`generated` + `shared` + `miss_errors`),
`uncached` (cache disabled/bypassed: neither hit nor miss), `canceled`, lookup and
generation time totals, plus L1 `evictions`, `expired`, `rejected_oversize`.
Counters never reset; measure an interval by subtracting two snapshots, and
check that `instance_id` is unchanged (it changes on restart). `redis_server`
holds server-wide Redis INFO values and must not be read as this service's
hit/miss counts.

## Background warming

```bash
curl -X POST -H "X-API-Key: $API_KEY" -H 'Content-Type: application/json' http://host/api/cache/warm -d '{
  "connection": "main", "layer": "public.roads", "minzoom": 8, "maxzoom": 13,
  "bbox": [72.6, 18.8, 73.2, 19.4], "concurrency": 4 }'
curl -H "X-API-Key: $API_KEY" http://host/api/cache/warm            # list jobs
curl -H "X-API-Key: $API_KEY" http://host/api/cache/warm/warm-1     # progress
curl -X DELETE -H "X-API-Key: $API_KEY" http://host/api/cache/warm/warm-1   # cancel
```

Warm jobs use the normal pipeline (same keys, single-flight, generation limit). A job's
concurrency is capped at half of `TILE_MAX_CONCURRENCY` so live traffic always has
slots, and a job is limited to 200,000 tiles. An optional `query` adds tile query
parameters (filters) to warm a filtered variant.

## Database-specific optimisations

**PostgreSQL / PostGIS** (native `ST_AsMVT`)
- z/x/y are bind parameters: one prepared statement per layer is reused for every
  tile. They used to be inlined, making each tile a new statement in pgx's statement
  cache (parse + plan + later `DEALLOCATE`): ~2.4 transactions per tile, now ~1.
- Query area is the tile **plus its buffer** (`ST_TileEnvelope(…, margin => buffer/extent)`)
  with an index-only `&&` test; `ST_AsMVTGeom` clips to the same area and rows that clip
  to nothing are dropped. Features in the buffer zone used to be missed (symbols cut at
  tile edges); tiles now contain exactly the features Martin returns.
- Pool: was fixed at 4 connections, now `DB_POOL_MAX_SIZE` (default 8), with
  `DB_POOL_MIN_SIZE`, idle timeout, health checks and connect timeout.
- One MVT layer per tile (was two copies).

**MySQL** (Go encoder)
- Spatial predicates are index-eligible (`UNION ALL` of single `MBRIntersects` instead
  of `OR`, which forced full table scans); axis order detected per layer.
- One MVT layer per tile (was five copies).

**SQL Server, MongoDB** (Go encoder): one MVT layer per tile (was five copies), shared
pool settings and pool metrics (SQL Server), connect/server-selection timeouts (MongoDB).
SQL Server's `STIntersects` and MongoDB's `$geoIntersects` already use spatial indexes.

**All Go-encoded adapters**: zoom-based simplification can be switched off or scaled
(`TILE_SIMPLIFICATION_ENABLED`, `TILE_SIMPLIFICATION_FACTOR`). Tolerances by zoom
(tile units at extent 4096): z0–3 2.5 %, z4–5 2 %, z6–8 1 %, z9–11 0.5 %, z12–14 0.2 %,
z15+ 0.5 units. Simplification runs on tile-space coordinates after clipping, and
polygons that would degenerate keep their original rings.

## Metatiles (investigated, not enabled)

A 2×2 metatile query (fetch and transform features once, encode four tiles) was measured
against four single-tile queries on PostGIS (median of 5, warm database):

| | effect of a 2×2 metatile |
|---|---|
| sparse tiles, z10–14 | 1.3–3.5× faster, but from ~0.5 ms to ~0.2 ms |
| heavy polygon tiles, z8 | 1.55× faster |
| dense point tiles, z8–10 | 1.5× **slower** (join + grouping overhead) |
| other cases | within ±15 % |

Gains appear only where queries already take under a millisecond, and the first tile
of a block waits for all four (e.g. ~610 ms instead of ~180 ms for a dense z10 polygon
tile), while neighbouring tiles are generated whether requested or not. Per the
"enable only where benchmarks show an improvement" rule, metatiles are not implemented;
`TILE_METATILE_ENABLED` has no effect.

## Configuration

| Variable | Default | Notes |
|---|---|---|
| `CACHE_ENABLE` | true | main switch; older names `TILE_CACHE_ENABLED` / `ENABLE_CACHE` apply when unset |
| `TILE_CACHE_TTL` | `CACHE_TTL` | seconds or `1h` |
| `TILE_MEMORY_CACHE_MAX_SIZE` | `256MB` | L1 byte budget |
| `REDIS_URL` | empty = dbtileserve_redis (inside the image) | set = use that Redis instead |
| `EMBEDDED_REDIS` / `EMBEDDED_REDIS_MAXMEMORY` | `true` / `256mb` | dbtileserve_redis on/off and memory budget |
| `REDIS_TIMEOUT`, `REDIS_POOL_SIZE`, `REDIS_KEY_PREFIX` | `100ms`, driver default, `dbt:` | |
| `TILE_SINGLEFLIGHT_ENABLED` | `true` | |
| `TILE_MAX_CONCURRENCY` | 2 × pool size (min 4 × CPUs) | generations at once |
| `TILE_QUERY_TIMEOUT` | `30s` | |
| `TILE_COMPRESSION_ENABLED` | `ENABLE_GZIP` (true) | |
| `TILE_SIMPLIFICATION_ENABLED` / `TILE_SIMPLIFICATION_FACTOR` | `true` / `1` | Go-encoded adapters |
| `TILE_HTTP_MAX_AGE` / `TILE_HTTP_CACHE_CONTROL` | `CACHE_TTL` / — | browser & CDN caching |
| `DB_POOL_MAX_SIZE` / `DB_POOL_MIN_SIZE` | `8` / `1` | every adapter; legacy `DB_MAX_OPEN_CONNS` |
| `DB_CONNECT_TIMEOUT` | `10s` | |
| `MVT_LAYER_ALIASES` | `false` | `true` restores the duplicated alias layers |

Older variables (`ENABLE_CACHE`, `CACHE_TTL`, `ENABLE_GZIP`, `DB_MAX_OPEN_CONNS`) keep
working; the new names take precedence. Runtime cache on/off from the settings page is
honoured unless `TILE_CACHE_ENABLED` is set explicitly.

**Production recommendations**
- One container: the built-in dbtileserve_redis is used automatically, nothing to
  configure. Several replicas that should share one cache: point every replica at
  the same Redis with `REDIS_URL=redis://<host>:6379/0` (that Redis should have
  `maxmemory` and `allkeys-lru`).
- `DB_POOL_MAX_SIZE` ≈ the database's comfortable parallel query count (cores × 2–4);
  keep `TILE_MAX_CONCURRENCY` at 1–2 × pool size.
- `TILE_CACHE_TTL` as long as your data allows; call the invalidation API after loads.
- Put a CDN or reverse proxy in front and raise `TILE_HTTP_MAX_AGE` for public data.

## Metrics (`/metrics`, `ENABLE_METRICS=true`)

| Metric | Meaning |
|---|---|
| `dbtile_tile_responses_total{source}` | l1, l2, generated, shared, uncached; hit ratio = (l1+l2)/total |
| `dbtile_tile_cache_requests_total{level,result}` | per-level hits and misses |
| `dbtile_tile_cache_lookup_seconds{level}` | L1 / Redis lookup time |
| `dbtile_tile_generation_seconds{db_type}` | generation time (query + encode) |
| `dbtile_tile_stage_seconds{db_type,stage}` | query / process / encode |
| `dbtile_tile_generation_queue_seconds` | wait for a generation slot |
| `dbtile_tile_generations_inflight` | current generations |
| `dbtile_tile_generation_errors_total{reason}` | error / timeout / canceled |
| `dbtile_tile_features{db_type}`, `dbtile_tile_size_bytes` | features and bytes per tile |
| `dbtile_db_pool_*{connection,db_type}` | open / in-use / idle / max, wait count and time |
| `dbtile_tile_cache_memory_bytes`, `…_entries` | L1 occupancy |
| `dbtile_tile_cache_evictions_total`, `…_expired_total`, `…_rejected_total` | L1 LRU evictions, TTL expirations found on lookup, tiles too large for a shard |
| `dbtile_tile_cache_redis_errors_total{op}` | Redis failures |
| `dbtile_serve_tile_requests_total`, `…_duration` | existing per-layer request metrics (RPS, status) |

Successful tile requests aren't logged; failures are, and client cancellations only at
debug level.

## Client usage

Use a standard XYZ vector source; the browser cache plus ETag revalidation avoids
refetching tiles, and MapLibre/OpenLayers only request missing tiles and keep loaded
ones while neighbours load.

```js
map.addSource('roads', { type: 'vector', tiles: ['https://host/api/v1/tiles/main/public.roads/{z}/{x}/{y}.pbf'], maxzoom: 16 });
// layers use "source-layer": "roads"  (the table name, as in /index.json)
```

## Benchmark

See [`benchmark/pg/README.md`](../benchmark/pg/README.md) for the setup and commands, and
the results section there.
