FROM golang:1.23-alpine AS builder

WORKDIR /app

# Install git and ca-certificates for direct VCS fallbacks
RUN apk add --no-cache git ca-certificates

# 1. Disable HTTP/2 for Go client to prevent "stream error: INTERNAL_ERROR"
# 2. Provide multi-proxy fallback (Google proxy -> goproxy.io -> direct git)
ENV GODEBUG="http2client=0"
ENV GOPROXY="https://proxy.golang.org,https://goproxy.io,direct"

# Copy all project files including go.mod and source code
COPY . .

# Run tidy to resolve any missing dependencies (such as modernc.org/sqlite) into go.sum
RUN go mod tidy

# Compile optimized static binary. VERSION is stamped into the binary
# (`./dbtile_serve --version`); build.sh passes the image tag.
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w -X main.programVersion=${VERSION}" -o dbtile_serve .

# ------------------------------------------------------------------------------
# Final Runtime Container
# ------------------------------------------------------------------------------
FROM alpine:latest

ARG VERSION=dev
ARG GIT_COMMIT=unknown
ARG BUILD_DATE=unknown
LABEL org.opencontainers.image.title="DBTileServe" \
      org.opencontainers.image.description="Multi-database vector tile server (PostGIS, MySQL, SQL Server, MongoDB) with a two-level tile cache" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${GIT_COMMIT}" \
      org.opencontainers.image.created="${BUILD_DATE}" \
      org.opencontainers.image.licenses="Apache-2.0"

# redis: embedded, private L2 tile cache (unix socket only, see docker-entrypoint.sh)
# tini:  PID 1 - forwards signals and reaps child processes
RUN apk --no-cache add ca-certificates curl tzdata redis tini

COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod 755 /usr/local/bin/docker-entrypoint.sh

WORKDIR /root/

COPY --from=builder /app/dbtile_serve .
COPY --from=builder /app/config.toml .
COPY --from=builder /app/config.docker.toml ./config.docker.toml
COPY --from=builder /app/assets ./assets
COPY --from=builder /app/docs ./docs
COPY --from=builder /app/static ./static
COPY --from=builder /app/mvt.html ./mvt.html

RUN mkdir -p /root/data

ARG INTERNAL_PORT=7800
ENV HTTP_HOST=0.0.0.0
ENV HTTP_PORT=${INTERNAL_PORT}
ENV INTERNAL_PORT=${INTERNAL_PORT}
# Embedded Redis L2 cache (set EMBEDDED_REDIS=false for memory-only, or
# REDIS_URL=redis://host:6379/0 to use an external Redis instead).
ENV EMBEDDED_REDIS=true
ENV EMBEDDED_REDIS_MAXMEMORY=256mb

EXPOSE ${INTERNAL_PORT}
EXPOSE 7800
EXPOSE 7801

# Liveness: /health (HEALTH_ENDPOINT can rename it; override this check then).
HEALTHCHECK --interval=15s --timeout=5s --start-period=10s --retries=3 \
  CMD curl -fsS "http://localhost:${INTERNAL_PORT:-7800}/health" >/dev/null || exit 1

ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/docker-entrypoint.sh"]
CMD ["./dbtile_serve"]
