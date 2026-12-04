#!/usr/bin/env bash
# ==============================================================================
# DBTileServe - Docker Image Build Script
# ==============================================================================
# Builds a standalone Docker image of dbtile_serve for deployment and use
# across other projects and docker-compose environments.
#
#   ./build.sh                    build with settings from image.env
#   ./build.sh v1.4.0 --test      run the Go tests first (in a container)
#   ./build.sh v1.4.0 --verify    start the built image once and check
#                                 /health and the tile-cache statistics API
#   ./build.sh v1.4.0 --package   also write the image as ONE file:
#                                 dist/dbtile_serve_<tag>.tar.gz
#
# The image is a single package: DBTileServe + its private Redis
# (dbtileserve_redis, unix socket only) + entrypoint. Nothing else to deploy.
# ==============================================================================

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "${SCRIPT_DIR}"

# ------------------------------------------------------------------------------
# 1. Defaults & Configuration Loading
# ------------------------------------------------------------------------------
CONFIG_FILE="${SCRIPT_DIR}/image.env"
if [[ ! -f "${CONFIG_FILE}" && -f "${SCRIPT_DIR}/build.env" ]]; then
    CONFIG_FILE="${SCRIPT_DIR}/build.env"
fi

# Load variables from configuration file if present
if [[ -f "${CONFIG_FILE}" ]]; then
    echo "==> Loading image configuration from: ${CONFIG_FILE}"
    # shellcheck disable=SC1090
    source "${CONFIG_FILE}"
fi

# Fallback defaults if not set in config file
IMAGE_NAME="${IMAGE_NAME:-dbtile_serve}"
IMAGE_TAG="${IMAGE_TAG:-latest}"
INTERNAL_PORT="${INTERNAL_PORT:-7800}"
IMAGE_REGISTRY="${IMAGE_REGISTRY:-}"
ADDITIONAL_TAGS="${ADDITIONAL_TAGS:-}"
BUILD_FLAGS="${BUILD_FLAGS:-}"
DOCKERFILE_PATH="${DOCKERFILE_PATH:-${SCRIPT_DIR}/Dockerfile}"
GO_TEST_IMAGE="${GO_TEST_IMAGE:-golang:1.23-alpine}"   # same Go as the Dockerfile
RUN_TESTS="${RUN_TESTS:-false}"
VERIFY_IMAGE="${VERIFY_IMAGE:-false}"
PACKAGE_IMAGE="${PACKAGE_IMAGE:-false}"
PACKAGE_DIR="${PACKAGE_DIR:-${SCRIPT_DIR}/dist}"
PUSH_IMAGE=false

# ------------------------------------------------------------------------------
# 2. Help / Usage Function
# ------------------------------------------------------------------------------
show_help() {
    cat << EOF
DBTileServe Docker Build Script

Usage:
  ./build.sh [OPTIONS] [TAG]

Arguments:
  TAG                       Optional image tag to build (overrides image.env)

Options:
  -t, --tag <tag>           Image tag (e.g. v1.0.0, latest, prod); also stamped as the
                            binary version (./dbtile_serve --version)
  -n, --name <name>         Image repository name (default: dbtile_serve)
  -P, --port,
  --internal-port <port>    Internal HTTP port inside container (default: 7800)
  -r, --registry <registry> Docker registry / organization prefix (e.g. ghcr.io/org)
  -c, --config <file>       Custom env config file (default: ./image.env)
  -f, --file <dockerfile>   Path to Dockerfile (default: ./Dockerfile)
  --test                    Run 'go test ./...' (incl. tile-cache tests) in ${GO_TEST_IMAGE}
                            before building; the build stops if a test fails
  --verify                  After building, start the image once and check /health,
                            the version, /api/cache/stats, dbtileserve_redis, and that
                            REDIS_URL switches to an external Redis
  --package                 Save the image as one file: dist/<name>_<tag>.tar.gz
                            (load anywhere with: docker load -i <file>)
  -p, --push                Push image(s) to registry after successful build
  --no-cache                Pass --no-cache to docker build
  -h, --help                Show this help message

Configuration File:
  You can also permanently edit ./image.env to change default tag, name,
  internal port, registry, or set RUN_TESTS=true / VERIFY_IMAGE=true.

Examples:
  ./build.sh                               # Build using settings from image.env
  ./build.sh v1.0.0                        # Build with tag v1.0.0 (internal port 7800)
  ./build.sh -t v1.0.0 -P 7800             # Build with internal port 7800 explicitly
  ./build.sh -t v1.2.0 -r rottengrapes     # Build rottengrapes/dbtile_serve:v1.2.0
  ./build.sh -t v1.3.0 --test --verify     # Test, build, then smoke-test the image
  ./build.sh -t v1.3.0 --package           # Build + dist/dbtile_serve_v1.3.0.tar.gz
  ./build.sh -t v1.0.0 --push              # Build and push to registry
EOF
}

# ------------------------------------------------------------------------------
# 3. Parse CLI Arguments
# ------------------------------------------------------------------------------
need_value() {
    if [[ $# -lt 2 || -z "${2:-}" || "${2}" == -* ]]; then
        echo "Error: option '$1' needs a value." >&2
        exit 1
    fi
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -h|--help)
            show_help
            exit 0
            ;;
        -c|--config)
            need_value "$@"
            CONFIG_FILE="$2"
            if [[ -f "${CONFIG_FILE}" ]]; then
                echo "==> Loading custom config: ${CONFIG_FILE}"
                # shellcheck disable=SC1090
                source "${CONFIG_FILE}"
            else
                echo "Error: Config file not found at '${CONFIG_FILE}'" >&2
                exit 1
            fi
            shift 2
            ;;
        -t|--tag)
            need_value "$@"
            IMAGE_TAG="$2"
            shift 2
            ;;
        -n|--name)
            need_value "$@"
            IMAGE_NAME="$2"
            shift 2
            ;;
        -P|--port|--internal-port)
            need_value "$@"
            INTERNAL_PORT="$2"
            shift 2
            ;;
        -r|--registry)
            need_value "$@"
            IMAGE_REGISTRY="$2"
            shift 2
            ;;
        -f|--file)
            need_value "$@"
            DOCKERFILE_PATH="$2"
            shift 2
            ;;
        --test)
            RUN_TESTS=true
            shift
            ;;
        --verify)
            VERIFY_IMAGE=true
            shift
            ;;
        --package)
            PACKAGE_IMAGE=true
            shift
            ;;
        -p|--push)
            PUSH_IMAGE=true
            shift
            ;;
        --no-cache)
            BUILD_FLAGS="${BUILD_FLAGS} --no-cache"
            shift
            ;;
        -*)
            echo "Unknown option: $1" >&2
            echo "Run './build.sh --help' for usage." >&2
            exit 1
            ;;
        *)
            # Positional argument treated as tag
            IMAGE_TAG="$1"
            shift
            ;;
    esac
done

if ! [[ "${INTERNAL_PORT}" =~ ^[0-9]+$ ]] || (( INTERNAL_PORT < 1 || INTERNAL_PORT > 65535 )); then
    echo "Error: internal port must be a number between 1 and 65535 (got '${INTERNAL_PORT}')." >&2
    exit 1
fi

# ------------------------------------------------------------------------------
# 4. Construct Full Target Image Reference
# ------------------------------------------------------------------------------
# Strip trailing slashes from registry if present
IMAGE_REGISTRY="${IMAGE_REGISTRY%/}"

if [[ -n "${IMAGE_REGISTRY}" ]]; then
    PRIMARY_IMAGE="${IMAGE_REGISTRY}/${IMAGE_NAME}:${IMAGE_TAG}"
    BASE_REF="${IMAGE_REGISTRY}/${IMAGE_NAME}"
else
    PRIMARY_IMAGE="${IMAGE_NAME}:${IMAGE_TAG}"
    BASE_REF="${IMAGE_NAME}"
fi

GIT_COMMIT="$(git -C "${SCRIPT_DIR}" rev-parse --short HEAD 2>/dev/null || echo unknown)"
if [[ "${GIT_COMMIT}" != "unknown" ]] && [[ -n "$(git -C "${SCRIPT_DIR}" status --porcelain --untracked-files=no 2>/dev/null)" ]]; then
    GIT_COMMIT="${GIT_COMMIT}-dirty"
fi
BUILD_DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

# ------------------------------------------------------------------------------
# 5. Pre-flight Verifications
# ------------------------------------------------------------------------------
if ! command -v docker &> /dev/null; then
    echo "Error: 'docker' command line tool was not found in PATH." >&2
    echo "Please install Docker before running this script." >&2
    exit 1
fi

if ! docker info &> /dev/null; then
    echo "Error: Docker daemon is not running or current user lacks permissions." >&2
    echo "Please start Docker or run with appropriate permissions (e.g., sudo usermod -aG docker \$USER)." >&2
    exit 1
fi

if [[ ! -f "${DOCKERFILE_PATH}" ]]; then
    echo "Error: Dockerfile not found at '${DOCKERFILE_PATH}'." >&2
    exit 1
fi

# ------------------------------------------------------------------------------
# 6. Go Tests (optional, --test)
# ------------------------------------------------------------------------------
# Runs in a throw-away Go container on a copy of the sources, so go.mod/go.sum
# on the host are never modified (the Dockerfile also runs 'go mod tidy').
if [[ "${RUN_TESTS}" == "true" ]]; then
    echo "==> Running Go tests in ${GO_TEST_IMAGE} (tile cache, cache keys, adapters)..."
    docker run --rm \
        -v "${SCRIPT_DIR}:/src:ro" \
        -v dbtile_serve_gomod:/go/pkg/mod \
        -e GOPROXY="https://proxy.golang.org,https://goproxy.io,direct" \
        -e GODEBUG="http2client=0" \
        -e CGO_ENABLED=0 \
        "${GO_TEST_IMAGE}" sh -ec '
            apk add --no-cache git >/dev/null
            mkdir -p /app && cd /src
            tar --exclude=./data --exclude=./benchmark --exclude=./.git -cf - . | tar -xf - -C /app
            cd /app && go mod tidy && go test ./...'
    echo "==> Go tests passed."
fi

# ------------------------------------------------------------------------------
# 7. Build the Docker Image
# ------------------------------------------------------------------------------
echo "=========================================================================="
echo " Building DBTileServe Docker Image"
echo "=========================================================================="
echo " Image Reference : ${PRIMARY_IMAGE}"
echo " Version / Commit: ${IMAGE_TAG} / ${GIT_COMMIT}"
echo " Internal Port   : ${INTERNAL_PORT}"
echo " Dockerfile      : ${DOCKERFILE_PATH}"
echo " Build Context   : ${SCRIPT_DIR}"
if [[ -n "${ADDITIONAL_TAGS}" ]]; then
    echo " Extra Tags      : ${ADDITIONAL_TAGS}"
fi
echo " Tests / Verify  : ${RUN_TESTS} / ${VERIFY_IMAGE}"
echo " Package (.tar.gz): ${PACKAGE_IMAGE}"
echo " Push on Finish  : ${PUSH_IMAGE}"
echo "=========================================================================="

BUILD_CMD=(docker build
    --build-arg "INTERNAL_PORT=${INTERNAL_PORT}"
    --build-arg "VERSION=${IMAGE_TAG}"
    --build-arg "GIT_COMMIT=${GIT_COMMIT}"
    --build-arg "BUILD_DATE=${BUILD_DATE}"
    -f "${DOCKERFILE_PATH}" -t "${PRIMARY_IMAGE}")

# Add additional tag arguments directly into docker build
for extra_tag in ${ADDITIONAL_TAGS}; do
    BUILD_CMD+=(-t "${BASE_REF}:${extra_tag}")
done

# Append any custom build flags
if [[ -n "${BUILD_FLAGS}" ]]; then
    # shellcheck disable=SC2206
    EXTRA_FLAGS=(${BUILD_FLAGS})
    BUILD_CMD+=("${EXTRA_FLAGS[@]}")
fi

BUILD_CMD+=("${SCRIPT_DIR}")

echo "==> Executing: ${BUILD_CMD[*]}"
"${BUILD_CMD[@]}"

echo ""
echo "==> Docker image built successfully: ${PRIMARY_IMAGE}"

# Single package check (always, takes a second): the image must contain
# DBTileServe, the embedded Redis (dbtileserve_redis) and the entrypoint.
if ! docker run --rm --entrypoint sh "${PRIMARY_IMAGE}" -c \
        'test -x ./dbtile_serve && command -v redis-server >/dev/null && command -v redis-cli >/dev/null \
         && test -x /usr/local/bin/docker-entrypoint.sh && test -x /sbin/tini'; then
    echo "Error: ${PRIMARY_IMAGE} is incomplete (needs dbtile_serve, redis-server/redis-cli, tini and" >&2
    echo "       /usr/local/bin/docker-entrypoint.sh). Check the Dockerfile." >&2
    exit 1
fi
echo "==> Single package OK: DBTileServe + dbtileserve_redis (embedded Redis) in one image"

# ------------------------------------------------------------------------------
# 8. Smoke Test the Built Image (optional, --verify)
# ------------------------------------------------------------------------------
# Starts the image without any database, then checks: the stamped version,
# /health, and that /api/cache/stats exposes the tile-cache counters
# (hits/misses per connection) used by the benchmark dashboard.
if [[ "${VERIFY_IMAGE}" == "true" ]]; then
    VERIFY_NAME="dbtile-serve-verify-$$"
    VERIFY_KEY="verify-$$-${RANDOM}"
    cleanup_verify() { docker rm -f "${VERIFY_NAME}" >/dev/null 2>&1 || true; }
    trap cleanup_verify EXIT

    echo ""
    echo "==> Verifying image ${PRIMARY_IMAGE}..."
    echo "    version: $(docker run --rm --entrypoint ./dbtile_serve "${PRIMARY_IMAGE}" --version 2>/dev/null | tail -n 1)"
    docker run -d --name "${VERIFY_NAME}" -e API_KEY="${VERIFY_KEY}" -e ENABLE_METRICS=true "${PRIMARY_IMAGE}" >/dev/null

    healthy=false
    for _ in $(seq 1 30); do
        if docker exec "${VERIFY_NAME}" curl -fsS "http://localhost:${INTERNAL_PORT}/health" >/dev/null 2>&1; then
            healthy=true
            break
        fi
        sleep 1
    done
    if [[ "${healthy}" != "true" ]]; then
        echo "Error: /health did not answer within 30 s. Container logs:" >&2
        docker logs --tail 40 "${VERIFY_NAME}" >&2 || true
        exit 1
    fi
    echo "    /health            OK"

    stats="$(docker exec "${VERIFY_NAME}" curl -fsS -H "X-API-Key: ${VERIFY_KEY}" "http://localhost:${INTERNAL_PORT}/api/cache/stats" || true)"
    if ! grep -q '"counters"' <<< "${stats}"; then
        echo "Error: /api/cache/stats does not report tile-cache counters. Response: ${stats:-<empty>}" >&2
        exit 1
    fi
    backend="$(sed -n 's/.*"backend":"\([^"]*\)".*/\1/p' <<< "${stats}")"
    echo "    /api/cache/stats   OK (tile cache: ${backend:-unknown})"

    # dbtileserve_redis: private, unix socket only (no TCP port).
    if docker exec "${VERIFY_NAME}" redis-cli -s /run/dbtileserve_redis/redis.sock ping 2>/dev/null | grep -q PONG \
        && grep -q '"redis_mode":"embedded"' <<< "${stats}"; then
        echo "    dbtileserve_redis  OK (unix socket, used as L2 cache)"
    else
        echo "Error: dbtileserve_redis is not running or not used as the L2 cache. Container logs:" >&2
        docker logs --tail 40 "${VERIFY_NAME}" >&2 || true
        exit 1
    fi
    if docker exec "${VERIFY_NAME}" sh -c 'netstat -ltn 2>/dev/null | grep -Eq ":(6379|6380) "'; then
        echo "Error: dbtileserve_redis opened a TCP port (it must use the unix socket only)." >&2
        exit 1
    fi
    echo "    no Redis TCP port  OK (cannot affect any other Redis)"

    if docker exec "${VERIFY_NAME}" curl -fsS "http://localhost:${INTERNAL_PORT}/metrics" 2>/dev/null | grep -q 'dbtile_tile_cache_requests_total\|dbtile_tile_responses_total\|dbtile_serve_tile_requests_total'; then
        echo "    /metrics           OK"
    else
        echo "    /metrics           not exposed (ENABLE_METRICS) - not an error"
    fi
    cleanup_verify

    # REDIS_URL set -> DBTileServe uses that Redis and dbtileserve_redis is not
    # started. The URL points at a closed local port on purpose: no real Redis
    # is contacted, DBTileServe just falls back to its memory cache.
    docker run -d --name "${VERIFY_NAME}" -e API_KEY="${VERIFY_KEY}" \
        -e REDIS_URL="redis://127.0.0.1:1/0" "${PRIMARY_IMAGE}" >/dev/null
    for _ in $(seq 1 30); do
        docker exec "${VERIFY_NAME}" curl -fsS "http://localhost:${INTERNAL_PORT}/health" >/dev/null 2>&1 && break
        sleep 1
    done
    stats="$(docker exec "${VERIFY_NAME}" curl -fsS -H "X-API-Key: ${VERIFY_KEY}" "http://localhost:${INTERNAL_PORT}/api/cache/stats" || true)"
    if grep -q '"redis_mode":"external"' <<< "${stats}" \
        && ! docker exec "${VERIFY_NAME}" sh -c 'pgrep redis-server >/dev/null'; then
        echo "    REDIS_URL          OK (external Redis used, dbtileserve_redis not started)"
    else
        echo "Error: with REDIS_URL set, the external Redis must be used and dbtileserve_redis must not run." >&2
        docker logs --tail 40 "${VERIFY_NAME}" >&2 || true
        exit 1
    fi
    cleanup_verify
    trap - EXIT
    echo "==> Image verified."
fi

# ------------------------------------------------------------------------------
# 9. Single-file package (optional, --package)
# ------------------------------------------------------------------------------
PACKAGE_FILE=""
if [[ "${PACKAGE_IMAGE}" == "true" ]]; then
    mkdir -p "${PACKAGE_DIR}"
    PACKAGE_FILE="${PACKAGE_DIR}/${IMAGE_NAME//\//_}_${IMAGE_TAG//\//_}.tar.gz"
    echo ""
    echo "==> Packaging ${PRIMARY_IMAGE} -> ${PACKAGE_FILE}"
    docker save "${PRIMARY_IMAGE}" | gzip -c > "${PACKAGE_FILE}.tmp"
    mv -f "${PACKAGE_FILE}.tmp" "${PACKAGE_FILE}"
    if command -v sha256sum >/dev/null 2>&1; then
        (cd "${PACKAGE_DIR}" && sha256sum "$(basename "${PACKAGE_FILE}")" > "$(basename "${PACKAGE_FILE}").sha256")
    elif command -v shasum >/dev/null 2>&1; then
        (cd "${PACKAGE_DIR}" && shasum -a 256 "$(basename "${PACKAGE_FILE}")" > "$(basename "${PACKAGE_FILE}").sha256")
    fi
    echo "==> Package ready: ${PACKAGE_FILE} ($(du -h "${PACKAGE_FILE}" | cut -f1))"
fi

# ------------------------------------------------------------------------------
# 10. Push to Registry (Optional)
# ------------------------------------------------------------------------------
if [[ "${PUSH_IMAGE}" == "true" ]]; then
    echo ""
    echo "==> Pushing ${PRIMARY_IMAGE} to registry..."
    docker push "${PRIMARY_IMAGE}"

    for extra_tag in ${ADDITIONAL_TAGS}; do
        echo "==> Pushing ${BASE_REF}:${extra_tag} to registry..."
        docker push "${BASE_REF}:${extra_tag}"
    done
    echo "==> All images pushed successfully!"
fi

# ------------------------------------------------------------------------------
# 11. Usage Instructions for Other Projects
# ------------------------------------------------------------------------------
cat << EOF

==========================================================================
 SUCCESS! DBTileServe Image is Ready for Use
==========================================================================
Primary Image : ${PRIMARY_IMAGE}
Version       : ${IMAGE_TAG} (commit ${GIT_COMMIT})
Internal Port : ${INTERNAL_PORT}

ENVIRONMENT (full list with comments: .env.example)
  Required in production (the built-in defaults are public):
    API_KEY            secret for /api/* admin endpoints (connections, settings, cache)
    ADMIN_PASSWORD     web console password (user: ADMIN_USERNAME, default admin)
  Recommended:
    volume /root/data  keeps connections added in the UI (SQLite) across restarts
    URL_BASE           public URL when behind a proxy/domain (used in TileJSON links)
  Optional (sensible defaults):
    Tile cache   CACHE_ENABLE=true (default; false = no cache, no Redis)
                 TILE_CACHE_TTL=3600  TILE_MEMORY_CACHE_MAX_SIZE=256MB
                 REDIS_URL empty    -> dbtileserve_redis, the Redis INSIDE this image
                                       (unix socket, no TCP port: never touches another Redis)
                 REDIS_URL=redis://host:6379/0 in .env -> that Redis is used instead
                 EMBEDDED_REDIS_MAXMEMORY=256mb  (EMBEDDED_REDIS=false = memory cache only)
    Performance  DB_POOL_MAX_SIZE=8  TILE_MAX_CONCURRENCY  TILE_QUERY_TIMEOUT=30s  ENABLE_GZIP=true
    Tiles        DEFAULT_BUFFER=256  MAX_FEATURES_PER_TILE=50000  MAX_VERTICES=500000  SIMPLIFICATION=adaptive
    Ops          ENABLE_METRICS=true  HEALTH_ENDPOINT=/health  DEBUG=false  BASE_PATH=/
    Databases    none needed at start: add them in the console / POST /api/connections,
                 or DATABASE_URL=postgresql://user:pass@host:5432/db (single PostGIS)

HOW TO USE IN OTHER PROJECTS:

1. Direct 'docker run' command (default internal port ${INTERNAL_PORT}):
   docker run -d \\
     --name dbtile-serve \\
     -p 4500:${INTERNAL_PORT} \\
     -e API_KEY=change-me-to-a-long-random-key \\
     -e ADMIN_USERNAME=admin \\
     -e ADMIN_PASSWORD=change-me \\
     -e TILE_CACHE_TTL=3600 \\
     -e CACHE_ENABLE=true \\
     -v \$(pwd)/data:/root/data \\
     ${PRIMARY_IMAGE}

   # One container: DBTileServe + dbtileserve_redis (its private L2 tile cache).
   # No Redis port is opened, so an existing Redis on this host is unaffected.
   # To use your own Redis instead: -e REDIS_URL=redis://<host>:6379/0

   # Different internal port: '-e INTERNAL_PORT=8080' (it takes precedence over HTTP_PORT / PORT)
   # Check the tile cache:  curl -H "X-API-Key: <key>" http://localhost:4500/api/cache/stats

2. In another project's 'docker-compose.yml':
   -----------------------------------------------------------------
   services:
     dbtile-serve:
       image: ${PRIMARY_IMAGE}
       restart: unless-stopped
       ports:
         - "\${EXPOSE_PORT:-4500}:${INTERNAL_PORT}"
       environment:
         - INTERNAL_PORT=${INTERNAL_PORT}
         - API_KEY=\${API_KEY:?set API_KEY}
         - ADMIN_USERNAME=\${ADMIN_USERNAME:-admin}
         - ADMIN_PASSWORD=\${ADMIN_PASSWORD:?set ADMIN_PASSWORD}
         - URL_BASE=\${URL_BASE:-}
         - ENABLE_METRICS=true
         - TILE_CACHE_ENABLED=true
         - TILE_CACHE_TTL=\${TILE_CACHE_TTL:-3600}
         - TILE_MEMORY_CACHE_MAX_SIZE=\${TILE_MEMORY_CACHE_MAX_SIZE:-256MB}
         - CACHE_ENABLE=\${CACHE_ENABLE:-true}
         - REDIS_URL=\${REDIS_URL:-}            # empty = dbtileserve_redis (inside the image)
         - EMBEDDED_REDIS_MAXMEMORY=\${EMBEDDED_REDIS_MAXMEMORY:-256mb}
         - DB_POOL_MAX_SIZE=\${DB_POOL_MAX_SIZE:-8}
         - DEBUG=false
       volumes:
         - ./dbtile-data:/root/data
       deploy:
         resources:
           limits:
             memory: 1536M                      # app + memory cache + embedded Redis
   -----------------------------------------------------------------
   No separate Redis service is needed. (Several replicas sharing ONE cache:
   run your own Redis and set REDIS_URL=redis://<host>:6379/0 on every replica.)

3. Ship as one file (offline servers): ./build.sh ${IMAGE_TAG} --package
   -> dist/${IMAGE_NAME}_${IMAGE_TAG}.tar.gz (+ .sha256)
   # On the destination server:
   docker load -i ${IMAGE_NAME}_${IMAGE_TAG}.tar.gz
==========================================================================
EOF
