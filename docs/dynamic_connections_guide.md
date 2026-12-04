# Guide: Dynamic Database Connections in dbtile_serve

The `dbtile_serve` spatial server supports registering, updating, and removing database connections dynamically at runtime via HTTP REST endpoints. This eliminates the need to restart the Go application when adding new database connectors.

---

## 1. Registration / Update Endpoint

To add a database connection or modify an existing one, send an HTTP `POST` request to the server's registration endpoint. If a connection with the same `id` already exists, `dbtile_serve` will safely close the old connection pool, initialize the new one, and reload the global spatial layers registry.

* **Endpoint**: `/api/connections`
* **Method**: `POST`
* **Headers**: 
  * `Content-Type: application/json`

### JSON Request Payload Fields
Both direct connection strings and structured connection parameters are supported:

| Field | Type | Description |
| :--- | :--- | :--- |
| `id` | String | (Optional) Unique identifier for this connection. Auto-generated if omitted. |
| `type` | String | Type of database adapter: `postgres` (`postgresql`), `mysql`, `sqlserver` (`mssql`), or `mongodb`. |
| `connection` | String | (Optional) Driver-specific connection URI or connection string (e.g., `postgresql://...`, `root:mysql@tcp(host:3306)/db`, `sqlserver://...`, `mongodb://...`). |
| `host` | String | (Optional) Database hostname or IP address (defaults to `localhost`). |
| `port` | Number / String | (Optional) Port number (defaults: PostgreSQL 5432, MySQL 3306, SQL Server 1433, MongoDB 27017). |
| `database` | String | (Optional) Database / Catalog name (also accepts `dbname`). |
| `user` | String | (Optional) Database username (also accepts `username`). |
| `password` | String | (Optional) Database password. Special characters are safely encoded. |
| `sslmode` | String | (Optional, PostgreSQL only) SSL mode (`disable`, `require`, `prefer`). Defaults to `disable`. |

---

### Database Connection String Formats

#### A. PostgreSQL / PostGIS
```json
{
  "id": "prod_postgres",
  "type": "postgres",
  "connection": "postgresql://username:password@hostname:5432/database_name?sslmode=disable"
}
```
Or with structured fields:
```json
{
  "id": "prod_postgres",
  "type": "postgres",
  "host": "localhost",
  "port": 5432,
  "database": "vistastore",
  "user": "postgres",
  "password": "secretpassword",
  "sslmode": "disable"
}
```

#### B. MySQL
```json
{
  "id": "customer_mysql",
  "type": "mysql",
  "connection": "username:password@tcp(hostname:3306)/database_name"
}
```

#### C. Microsoft SQL Server
```json
{
  "id": "records_sqlserver",
  "type": "sqlserver",
  "connection": "sqlserver://username:password@hostname:1433?database=database_name&encrypt=disable"
}
```

#### D. MongoDB
```json
{
  "id": "assets_mongo",
  "type": "mongodb",
  "connection": "mongodb://username:password@hostname:27017/database_name?authSource=admin"
}
```

---

### Response Format (Success)
* **Status Code**: `200 OK`
* **Body**:
```json
{
  "status": "success",
  "message": "Database 'prod_postgres' registered successfully with 3 spatial layers",
  "id": "prod_postgres",
  "type": "postgres",
  "layer_count": 3,
  "layers": [
    "prod_postgres.public.polygons_large",
    "prod_postgres.public.lines_large",
    "prod_postgres.public.points_large"
  ]
}
```

---

## 2. Test Connection Endpoint

To verify connectivity and spatial layer discovery before saving or registering, send a `POST` request to `/api/connections/test` with the same payload:

* **Endpoint**: `/api/connections/test`
* **Method**: `POST`
* **Response**:
```json
{
  "status": "success",
  "message": "Connection verified successfully in 12ms! Discovered 3 spatial layers.",
  "duration_ms": 12,
  "id": "prod_postgres",
  "type": "postgres",
  "layer_count": 3,
  "layers": ["public.polygons_large", "public.lines_large", "public.points_large"]
}
```

---

## 3. Deletion / Removal Endpoint

To close and remove a database connection and its associated spatial layers, send a `DELETE` request specifying the connection `id`.

* **Endpoint**: `/api/connections/{id}`
* **Method**: `DELETE`

### Response Format (Success)
* **Status Code**: `200 OK`
* **Body**:
```json
{
  "status": "success",
  "message": "Database 'prod_postgres' deleted successfully"
}
```

---

## 4. Refresh Connection & Sync Layers Endpoints

To re-inspect a database and refresh its spatial layers without restarting the server:

### A. Refresh Specific Database Connection
* **Endpoint**: `/api/connections/{id}/refresh`
* **Method**: `POST` (also accepts `GET`)
* **Response Format**:
```json
{
  "status": "success",
  "message": "Connection 'prod_postgres' refreshed successfully with 15 spatial layers",
  "id": "prod_postgres",
  "type": "postgres",
  "layer_count": 15,
  "layers": ["prod_postgres.public.roads", "prod_postgres.public.parcels"]
}
```

### B. Refresh All Database Connections
* **Endpoint**: `/api/connections/refresh`
* **Method**: `POST` (also accepts `GET`)
* **Response Format**:
```json
{
  "status": "success",
  "message": "Refreshed 4 connections with 42 total spatial layers",
  "connection_count": 4,
  "layer_count": 42
}
```

---

## 5. Querying Dynamic Layers

Once registered, all discoverable spatial layers from that database are exposed via the standard `dbtile_serve` paths. The layers are prefixed with the connection's `id`.

For example, if you register a database with `id: "my_db"` containing a spatial table `public.roads`:

* **Layer Detail JSON**: `http://localhost:7800/my_db.public.roads.json`
* **Layer HTML Preview**: `http://localhost:7800/my_db.public.roads.html`
* **Vector Tile URL (MVT)**: `http://localhost:7800/my_db.public.roads/{z}/{x}/{y}.pbf`

---

## 6. Django Integration Hooks

To synchronize connections created in a web application (like Django) to the TileServer, use the following HTTP hooks inside your models/views:

```python
import json
import urllib.request
import os

def register_connection_in_tileserver(conn):
    """
    conn is a DatabaseConnection model instance.
    """
    db_type = conn.db_type
    store_name = f"store_{conn.name.lower().replace(' ', '_').replace('-', '_')}"
    details = conn.get_details()

    # Base URLs to attempt (Docker container hostname first, fallback to localhost)
    targets = [
        "http://pg-tileserv:7800",
        f"http://localhost:{os.getenv('PG_TILESERV_HOST_PORT', '7800')}",
    ]

    # Map connection details to a standard URI connection string
    connection_str = ""
    if db_type == "postgres":
        connection_str = f"postgresql://{details.get('user')}:{details.get('password')}@{details.get('host')}:{details.get('port')}/{details.get('database')}?sslmode=disable"
    elif db_type == "mysql":
        connection_str = f"{details.get('user')}:{details.get('password')}@tcp({details.get('host')}:{details.get('port')})/{details.get('database')}"
    elif db_type == "mssql" or db_type == "sqlserver":
        connection_str = f"sqlserver://{details.get('user')}:{details.get('password')}@{details.get('host')}:{details.get('port')}?database={details.get('database')}&encrypt=disable"
    elif db_type == "mongodb":
        connection_str = details.get("uri")

    if not connection_str:
        return

    payload = {
        "id": store_name,
        "type": db_type,
        "connection": connection_str
    }
    payload_bytes = json.dumps(payload).encode("utf-8")
    headers = {"Content-Type": "application/json"}

    for target in targets:
        url = f"{target}/api/connections"
        try:
            req = urllib.request.Request(url, data=payload_bytes, headers=headers, method="POST")
            with urllib.request.urlopen(req, timeout=5) as response:
                print(f"Sync success: {response.read().decode('utf-8')}")
                break
        except Exception as e:
            print(f"Failed POST to TileServer at {target}: {e}")

def unregister_connection_in_tileserver(conn):
    store_name = f"store_{conn.name.lower().replace(' ', '_').replace('-', '_')}"
    targets = [
        "http://pg-tileserv:7800",
        f"http://localhost:{os.getenv('PG_TILESERV_HOST_PORT', '7800')}",
    ]

    for target in targets:
        url = f"{target}/api/connections/{store_name}"
        try:
            req = urllib.request.Request(url, method="DELETE")
            with urllib.request.urlopen(req, timeout=5) as response:
                print(f"Sync deletion success: {response.read().decode('utf-8')}")
                break
        except Exception as e:
            print(f"Failed DELETE to TileServer at {target}: {e}")
```

---

## 5. SQLite Persistence & Container Restart Lifecycle

All dynamic database connections registered via `/api/connections` are automatically persisted into a local SQLite database (`connections.db`). When the Docker container is stopped, restarted, or rebuilt, `dbtile_serve` restores all dynamic connections and refreshes their spatial layers on startup.

### How It Works:
1. **Zero-CGO Pure Go SQLite Driver**: Uses `modernc.org/sqlite` ensuring 100% compatibility with `CGO_ENABLED=0` in Alpine Linux Docker containers.
2. **Persistent Host Mount**: In `docker-compose.yml`, the host `./data` directory is mounted to `/root/data`.
3. **Automatic Startup Restoration**:
   - `dbtile_serve` boots up and initializes static databases from `config.toml`.
   - Reads `connections.db` from `/root/data/connections.db`.
   - Re-establishes connection pools for each stored dynamic database.
   - Discovers spatial layers for all dynamic databases alongside static ones.
4. **Resilient Connection Retention**: If a remote database is temporarily unreachable or offline when containers load or restart:
   - The connection is **never removed** or deleted.
   - It is displayed with status `"not working"` (`(offline)`).
   - Working databases are displayed with status `"live"`.
   - As soon as the database container or service becomes reachable, it automatically reconnects and updates to `"live"` status.


