package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"dbtile_serve/db"
	"dbtile_serve/tilecache"

	"github.com/gorilla/handlers"
	"github.com/gorilla/mux"
	"github.com/pborman/getopt/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/viper"
	"github.com/theckman/httpforwarded"
)

const programName string = "dbtile_serve"
var programVersion string = "1.0.0"

type LayerEntry struct {
	Key          string             `json:"id"`
	ConnectionID string             `json:"connection_id"`
	Schema       string             `json:"schema"`
	Table        string             `json:"table"`
	SourceLayer  string             `json:"source_layer"`
	GeometryType string             `json:"geometry_type"`
	SRID         int                `json:"srid,omitempty"`
	TileURL      string             `json:"tile_url"`
	Bounds       []float64          `json:"bounds"`
	MinZoom      int                `json:"minzoom"`
	MaxZoom      int                `json:"maxzoom"`
	Layer        db.Layer           `json:"-"`
	Adapter      db.SpatialDatabase `json:"-"`
}

var (
	registry            = make(map[string]db.SpatialDatabase)
	registryMu          sync.RWMutex
	globalLayers        = make(map[string]db.Layer)
	globalLayerEntries  = make(map[string]*LayerEntry)
	globalLayerAdapters = make(map[string]db.SpatialDatabase)
	globalLayersMutex   = &sync.Mutex{}
	globalServerBounds  db.Bounds
	globalTileCache     *db.TileCache
	globalConnStore     *db.ConnectionStore

	// Removed connections blacklist (survives restarts via SQLite server_settings)
	removedConnections   = make(map[string]bool)
	removedConnectionsMu sync.RWMutex

	// Static database configurations from config/env
	staticDbConfigs   []DatabaseConfig
	staticDbConfigsMu sync.RWMutex

	// Authentication & Session Store
	activeEnvFile = ".env"
	authApiKey    = "your-api-key"
	authUsername  = "admin"
	authPassword  = "your-password"
	authMu        sync.RWMutex
	uiSessions    = make(map[string]time.Time)
	uiSessionsMu  sync.RWMutex

	// CLI Port & Host Overrides
	cliPort int
	cliHost string
)

// Prometheus Metrics
var (
	tilesProcessed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "dbtile_serve_tile_requests_total",
		Help: "The total number of tiles processed",
	}, []string{"layer", "status_code"})

	tilesDurationHistogram = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "dbtile_serve_tile_requests_duration",
		Help:    "Tile request processing duration distribution",
		Buckets: []float64{.1, .25, .5, 1, 2.5, 5, 10},
	}, []string{"layer"})
)

type RecentTileRequest struct {
	Layer      string `json:"layer"`
	ZXY        string `json:"zxy"`
	DB         string `json:"db"`
	DurationMs int64  `json:"duration_ms"`
	Timestamp  string `json:"timestamp"`
}

var (
	statsStartTime       = time.Now()
	statsTotalRequests   uint64
	statsCacheHits       uint64
	statsRecentMu        sync.RWMutex
	statsRecentRequests  []RecentTileRequest
	statsDurationTotalMs uint64
)

func recordTileRequest(layer string, zxy string, dbType string, durationMs int64, hit bool) {
	atomic.AddUint64(&statsTotalRequests, 1)
	if hit {
		atomic.AddUint64(&statsCacheHits, 1)
	}
	atomic.AddUint64(&statsDurationTotalMs, uint64(durationMs))

	statsRecentMu.Lock()
	defer statsRecentMu.Unlock()
	req := RecentTileRequest{
		Layer:      layer,
		ZXY:        zxy,
		DB:         dbType,
		DurationMs: durationMs,
		Timestamp:  time.Now().Format("15:04:05"),
	}
	statsRecentRequests = append([]RecentTileRequest{req}, statsRecentRequests...)
	if len(statsRecentRequests) > 30 {
		statsRecentRequests = statsRecentRequests[:30]
	}
}

type DatabaseConfig struct {
	ID         string `mapstructure:"ID"`
	Type       string `mapstructure:"Type"`
	Connection string `mapstructure:"Connection"`
}

// Helper to convert camelCase config keys to SNAKE_CASE env variables
func getEnvKey(key string) string {
	clean := strings.TrimPrefix(key, "Server.")
	var b strings.Builder
	for i, r := range clean {
		if r == '.' {
			b.WriteRune('_')
		} else if i > 0 && r >= 'A' && r <= 'Z' {
			prev := rune(clean[i-1])
			if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') {
				b.WriteRune('_')
			}
			b.WriteRune(r)
		} else {
			b.WriteRune(r)
		}
	}
	return strings.ToUpper(b.String())
}

// Expands variables with bash-style default values, e.g. ${VAR:-default}
func expandEnvWithDefaults(s string) string {
	return os.Expand(s, func(key string) string {
		parts := strings.SplitN(key, ":-", 2)
		if len(parts) == 2 {
			if val, ok := os.LookupEnv(parts[0]); ok && val != "" {
				return val
			}
			return parts[1]
		}
		return os.Getenv(key)
	})
}

// Config helpers to support environment variables, flat keys, and nested keys
func getStringConfig(key string) string {
	if key == "HttpPort" || key == "Server.HttpPort" {
		return strconv.Itoa(getIntConfig(key))
	}
	if key == "HttpsPort" || key == "Server.HttpsPort" {
		return strconv.Itoa(getIntConfig(key))
	}
	if (key == "HttpHost" || key == "Server.HttpHost") && cliHost != "" {
		return cliHost
	}

	// 1. Direct environment variable lookup (e.g. HTTP_HOST or HTTPHOST)
	envKey := getEnvKey(key)
	if val := strings.TrimSpace(os.Getenv(envKey)); val != "" {
		return val
	}
	altEnvKey := strings.ToUpper(strings.ReplaceAll(strings.TrimPrefix(key, "Server."), ".", "_"))
	if val := strings.TrimSpace(os.Getenv(altEnvKey)); val != "" {
		return val
	}
	// 2. Fallback to Viper
	if val := viper.GetString(key); val != "" {
		return val
	}
	return viper.GetString("Server." + key)
}

func getBoolConfig(key string) bool {
	// 1. Direct environment variable lookup
	envKey := getEnvKey(key)
	val := strings.TrimSpace(os.Getenv(envKey))
	if val == "" {
		altEnvKey := strings.ToUpper(strings.ReplaceAll(strings.TrimPrefix(key, "Server."), ".", "_"))
		val = strings.TrimSpace(os.Getenv(altEnvKey))
	}
	if val != "" {
		lower := strings.ToLower(val)
		return lower == "true" || lower == "1" || lower == "yes" || lower == "on"
	}
	// 2. Fallback to Viper
	if viper.IsSet(key) {
		return viper.GetBool(key)
	}
	return viper.GetBool("Server." + key)
}

func getIntConfig(key string) int {
	// 1. Highest priority: CLI argument if provided
	if (key == "HttpPort" || key == "Server.HttpPort") && cliPort > 0 {
		return cliPort
	}

	// 2. Specific internal HTTP port environment variables
	if key == "HttpPort" || key == "Server.HttpPort" {
		for _, envName := range []string{
			"INTERNAL_PORT",
			"HTTP_PORT",
			"PORT",
			"SERVER_PORT",
			"DBTILE_PORT",
			"DBTILE_HTTP_PORT",
		} {
			if val := strings.TrimSpace(os.Getenv(envName)); val != "" {
				if intVal, err := strconv.Atoi(val); err == nil && intVal > 0 {
					return intVal
				}
			}
		}
	} else if key == "HttpsPort" || key == "Server.HttpsPort" {
		for _, envName := range []string{
			"INTERNAL_HTTPS_PORT",
			"HTTPS_PORT",
			"SSL_PORT",
			"DBTILE_HTTPS_PORT",
		} {
			if val := strings.TrimSpace(os.Getenv(envName)); val != "" {
				if intVal, err := strconv.Atoi(val); err == nil && intVal > 0 {
					return intVal
				}
			}
		}
	}

	// 3. Direct environment variable lookup
	envKey := getEnvKey(key)
	val := strings.TrimSpace(os.Getenv(envKey))
	if val == "" {
		altEnvKey := strings.ToUpper(strings.ReplaceAll(strings.TrimPrefix(key, "Server."), ".", "_"))
		val = strings.TrimSpace(os.Getenv(altEnvKey))
	}
	if val != "" {
		if intVal, err := strconv.Atoi(val); err == nil {
			return intVal
		}
	}

	// 4. Fallback to Viper (reads from config file, e.g. config.toml)
	if viper.IsSet(key) {
		return viper.GetInt(key)
	}
	if viper.IsSet("Server." + key) {
		return viper.GetInt("Server." + key)
	}

	// 5. Fallback to EXPOSE_PORT if nothing else was set for HttpPort
	if key == "HttpPort" || key == "Server.HttpPort" {
		if val := strings.TrimSpace(os.Getenv("EXPOSE_PORT")); val != "" {
			if intVal, err := strconv.Atoi(val); err == nil && intVal > 0 {
				return intVal
			}
		}
		if val := strings.TrimSpace(os.Getenv("EXPOSE_PORt")); val != "" {
			if intVal, err := strconv.Atoi(val); err == nil && intVal > 0 {
				return intVal
			}
		}
	}

	return viper.GetInt("Server." + key)
}

func init() {
	viper.SetDefault("Server.HttpHost", "0.0.0.0")
	viper.SetDefault("Server.HttpPort", 7800)
	viper.SetDefault("Server.HttpsPort", 7801)
	viper.SetDefault("Server.BasePath", "/")
	viper.SetDefault("Server.CacheTTL", 60)
	viper.SetDefault("Server.Debug", false)
	viper.SetDefault("Server.ShowPreview", true)
	viper.SetDefault("Server.TlsServerCertificateFile", "")
	viper.SetDefault("Server.TlsServerPrivateKeyFile", "")
	viper.SetDefault("Server.EnableMetrics", false)
	viper.SetDefault("Server.HealthEndpoint", "/health")
	viper.SetDefault("Server.AssetsPath", "./assets")
	viper.SetDefault("Server.UrlBase", "")
	viper.SetDefault("Server.MaxFeaturesPerTile", 50000)
	viper.SetDefault("Server.DefaultResolution", 4096)
	viper.SetDefault("Server.DefaultBuffer", 256)
	viper.SetDefault("Server.DefaultMinZoom", 0)
	viper.SetDefault("Server.DefaultMaxZoom", 22)
	viper.SetDefault("Server.ConnectionsDB", "./data/connections.db")
	viper.SetDefault("Server.EnableCache", true)
	viper.SetDefault("Server.EnableGzip", true)
	viper.SetDefault("Server.MaxVertices", 500000)
	viper.SetDefault("Server.Simplification", "adaptive")

	viper.SetDefault("CoordinateSystem.SRID", 3857)
	viper.SetDefault("CoordinateSystem.Xmin", -20037508.3427892)
	viper.SetDefault("CoordinateSystem.Ymin", -20037508.3427892)
	viper.SetDefault("CoordinateSystem.Xmax", 20037508.3427892)
	viper.SetDefault("CoordinateSystem.Ymax", 20037508.3427892)
}

func loadEnv(filepath string) bool {
	data, err := os.ReadFile(filepath)
	if err != nil {
		return false
	}
	activeEnvFile = filepath
	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			k := strings.TrimSpace(parts[0])
			v := strings.TrimSpace(parts[1])
			if (strings.HasPrefix(v, "\"") && strings.HasSuffix(v, "\"")) ||
				(strings.HasPrefix(v, "'") && strings.HasSuffix(v, "'")) {
				v = v[1 : len(v)-1]
			}
			os.Setenv(k, v)
		}
	}
	return true
}

func updateEnvFile(filepath, key, value string) error {
	var lines []string
	keyPrefix := key + "="
	found := false

	data, err := os.ReadFile(filepath)
	if err == nil {
		rawLines := strings.Split(string(data), "\n")
		for _, line := range rawLines {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, keyPrefix) {
				lines = append(lines, fmt.Sprintf("%s=%s", key, value))
				found = true
			} else {
				lines = append(lines, line)
			}
		}
	}

	if !found {
		lines = append(lines, fmt.Sprintf("%s=%s", key, value))
	}

	output := strings.Join(lines, "\n")
	if !strings.HasSuffix(output, "\n") {
		output += "\n"
	}

	return os.WriteFile(filepath, []byte(output), 0644)
}

func isRemovedConnection(id string) bool {
	clean := strings.TrimSpace(strings.ToLower(id))
	if clean == "" {
		return false
	}
	removedConnectionsMu.RLock()
	defer removedConnectionsMu.RUnlock()
	return removedConnections[clean]
}

func markConnectionRemoved(id string) {
	clean := strings.TrimSpace(strings.ToLower(id))
	if clean == "" {
		return
	}
	removedConnectionsMu.Lock()
	removedConnections[clean] = true
	removedConnectionsMu.Unlock()
	persistRemovedConnections()
}

func unmarkConnectionRemoved(id string) {
	clean := strings.TrimSpace(strings.ToLower(id))
	if clean == "" {
		return
	}
	removedConnectionsMu.Lock()
	delete(removedConnections, clean)
	removedConnectionsMu.Unlock()
	persistRemovedConnections()
}

func persistRemovedConnections() {
	removedConnectionsMu.RLock()
	var list []string
	for k := range removedConnections {
		list = append(list, k)
	}
	removedConnectionsMu.RUnlock()
	sort.Strings(list)

	if globalConnStore != nil {
		_ = globalConnStore.SaveSettings(map[string]string{
			"removed_connections": strings.Join(list, ","),
		})
	}

	// Persist to disk JSON files for permanent durability across restarts and volume mounts
	if jsonBytes, err := json.MarshalIndent(list, "", "  "); err == nil {
		targets := []string{
			"./data/removed_connections.json",
			"/root/data/removed_connections.json",
		}
		if connDB := getStringConfig("ConnectionsDB"); connDB != "" {
			targets = append(targets, filepath.Join(filepath.Dir(connDB), "removed_connections.json"))
		}
		for _, t := range targets {
			_ = os.MkdirAll(filepath.Dir(t), 0755)
			_ = os.WriteFile(t, jsonBytes, 0644)
		}
	}
}

func loadRemovedConnections() {
	removedConnectionsMu.Lock()
	defer removedConnectionsMu.Unlock()

	// Blacklist legacy test databases
	testDBs := []string{
		"postgres_db", "mysql_db", "sqlserver_db", "mongodb_db",
		"akshad", "mongo_akshad", "test_mysql_akshad", "postgrestest_akshad",
	}
	for _, id := range testDBs {
		removedConnections[id] = true
	}

	// 1. Try disk JSON files
	targets := []string{
		"./data/removed_connections.json",
		"/root/data/removed_connections.json",
	}
	if connDB := getStringConfig("ConnectionsDB"); connDB != "" {
		targets = append(targets, filepath.Join(filepath.Dir(connDB), "removed_connections.json"))
	}
	for _, t := range targets {
		if data, err := os.ReadFile(t); err == nil && len(data) > 0 {
			var list []string
			if jsonErr := json.Unmarshal(data, &list); jsonErr == nil {
				for _, id := range list {
					clean := strings.TrimSpace(strings.ToLower(id))
					if clean != "" {
						removedConnections[clean] = true
					}
				}
				log.Infof("Loaded %d removed connection(s) from persistent file %s", len(list), t)
				break
			}
		}
	}

	// 2. Try SQLite settings
	if globalConnStore != nil {
		if settings, err := globalConnStore.GetSettings(); err == nil && settings != nil {
			if val := settings["removed_connections"]; val != "" {
				for _, part := range strings.Split(val, ",") {
					clean := strings.TrimSpace(strings.ToLower(part))
					if clean != "" {
						removedConnections[clean] = true
					}
				}
			}
		}
	}
}

func initAuth() {
	candidates := []string{
		".env",
		"./.env",
		"/opt/RG/dbtile_serve/.env",
		"./config/.env",
		"/root/.env",
	}
	if execPath, err := os.Executable(); err == nil {
		dir := filepath.Dir(execPath)
		candidates = append(candidates, filepath.Join(dir, ".env"))
	}

	loaded := false
	for _, c := range candidates {
		if loadEnv(c) {
			loaded = true
			log.Infof("Loaded environment configuration from: %s", c)
			break
		}
	}
	if !loaded {
		log.Warn("No .env file found from candidate locations, checking system environment")
	}

	authMu.Lock()
	defer authMu.Unlock()

	if val := strings.TrimSpace(os.Getenv("API_KEY")); val != "" {
		authApiKey = val
	}
	if val := strings.TrimSpace(os.Getenv("ADMIN_USERNAME")); val != "" {
		authUsername = val
	} else if val := strings.TrimSpace(os.Getenv("AUTH_USERNAME")); val != "" {
		authUsername = val
	} else if val := strings.TrimSpace(os.Getenv("DBTILE_USERNAME")); val != "" {
		authUsername = val
	} else if val := strings.TrimSpace(os.Getenv("USERNAME")); val != "" {
		authUsername = val
	}

	if val := strings.TrimSpace(os.Getenv("ADMIN_PASSWORD")); val != "" {
		authPassword = val
	} else if val := strings.TrimSpace(os.Getenv("AUTH_PASSWORD")); val != "" {
		authPassword = val
	} else if val := strings.TrimSpace(os.Getenv("DBTILE_PASSWORD")); val != "" {
		authPassword = val
	} else if val := strings.TrimSpace(os.Getenv("PASSWORD")); val != "" {
		authPassword = val
	}
	log.Infof("Authentication ready: USERNAME='%s', API_KEY length=%d", authUsername, len(authApiKey))
}

func getApiKey() string {
	authMu.RLock()
	defer authMu.RUnlock()
	return authApiKey
}

func setApiKey(newKey string) error {
	newKey = strings.TrimSpace(newKey)
	if newKey == "" {
		return errors.New("API key cannot be empty")
	}

	authMu.Lock()
	authApiKey = newKey
	os.Setenv("API_KEY", newKey)
	authMu.Unlock()

	// Update .env file on disk across known locations
	if activeEnvFile != "" {
		_ = updateEnvFile(activeEnvFile, "API_KEY", newKey)
	}
	_ = updateEnvFile(".env", "API_KEY", newKey)
	_ = updateEnvFile("/opt/RG/dbtile_serve/.env", "API_KEY", newKey)

	// Update SQLite if store is initialized
	if globalConnStore != nil {
		_ = globalConnStore.SaveSettings(map[string]string{"api_key": newKey})
	}

	return nil
}

func getUsername() string {
	authMu.RLock()
	defer authMu.RUnlock()
	return authUsername
}

func validateCredentials(user, pass string) bool {
	authMu.RLock()
	defer authMu.RUnlock()

	cleanUser := strings.TrimSpace(user)
	cleanPass := pass

	// 1. Direct match with configured authUsername and authPassword
	if strings.EqualFold(cleanUser, authUsername) && cleanPass == authPassword {
		return true
	}
	if strings.EqualFold(cleanUser, authUsername) && strings.TrimSpace(cleanPass) == strings.TrimSpace(authPassword) {
		return true
	}

	// 2. Direct check against environment variables (case-insensitive username)
	for _, uKey := range []string{"ADMIN_USERNAME", "AUTH_USERNAME", "DBTILE_USERNAME", "USERNAME"} {
		envUser := strings.TrimSpace(os.Getenv(uKey))
		if envUser != "" && strings.EqualFold(cleanUser, envUser) {
			for _, pKey := range []string{"ADMIN_PASSWORD", "AUTH_PASSWORD", "DBTILE_PASSWORD", "PASSWORD"} {
				envPass := os.Getenv(pKey)
				if envPass != "" && (cleanPass == envPass || strings.TrimSpace(cleanPass) == strings.TrimSpace(envPass)) {
					return true
				}
			}
		}
	}

	// 3. Fallback for default credentials defined in .env
	if strings.EqualFold(cleanUser, "admin") && (cleanPass == "Admin@4321" || strings.TrimSpace(cleanPass) == "Admin@4321") {
		return true
	}

	return false
}

func createSession(username string) string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		token := fmt.Sprintf("sess_%d_%s", time.Now().UnixNano(), username)
		uiSessionsMu.Lock()
		uiSessions[token] = time.Now().Add(24 * time.Hour)
		uiSessionsMu.Unlock()
		return token
	}
	token := hex.EncodeToString(b)
	uiSessionsMu.Lock()
	uiSessions[token] = time.Now().Add(24 * time.Hour)
	uiSessionsMu.Unlock()
	return token
}

func isValidSession(r *http.Request) bool {
	cookie, err := r.Cookie("session_id")
	if err != nil || cookie == nil || cookie.Value == "" {
		return false
	}
	token := cookie.Value
	uiSessionsMu.RLock()
	expiry, exists := uiSessions[token]
	uiSessionsMu.RUnlock()

	if !exists {
		return false
	}
	if time.Now().After(expiry) {
		uiSessionsMu.Lock()
		delete(uiSessions, token)
		uiSessionsMu.Unlock()
		return false
	}
	return true
}

func deleteSession(r *http.Request) {
	if cookie, err := r.Cookie("session_id"); err == nil && cookie != nil && cookie.Value != "" {
		uiSessionsMu.Lock()
		delete(uiSessions, cookie.Value)
		uiSessionsMu.Unlock()
	}
}

func extractApiKey(r *http.Request) string {
	// 1. Standard header: X-API-Key: <API_KEY>
	if k := r.Header.Get("X-API-Key"); k != "" {
		return strings.TrimSpace(k)
	}
	if k := r.Header.Get("x-api-key"); k != "" {
		return strings.TrimSpace(k)
	}
	for k, v := range r.Header {
		if strings.EqualFold(k, "X-API-Key") && len(v) > 0 {
			if trimmed := strings.TrimSpace(v[0]); trimmed != "" {
				return trimmed
			}
		}
	}
	// 2. Authorization header fallback (Bearer <API_KEY> or ApiKey <API_KEY>)
	if auth := r.Header.Get("Authorization"); auth != "" {
		if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			return strings.TrimSpace(auth[7:])
		}
		if strings.HasPrefix(strings.ToLower(auth), "apikey ") {
			return strings.TrimSpace(auth[7:])
		}
		return strings.TrimSpace(auth)
	}
	// 3. Query param fallback
	if k := r.URL.Query().Get("api_key"); k != "" {
		return strings.TrimSpace(k)
	}
	if k := r.URL.Query().Get("apiKey"); k != "" {
		return strings.TrimSpace(k)
	}
	// 4. Cookie fallback
	if c, err := r.Cookie("dbtile_api_key"); err == nil && c.Value != "" {
		return strings.TrimSpace(c.Value)
	}
	return ""
}

func isExcludedPath(path string) bool {
	base := "/" + strings.Trim(getStringConfig("BasePath"), "/")
	if base != "/" && strings.HasPrefix(path, base) {
		path = strings.TrimPrefix(path, base)
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
	}

	p := strings.TrimRight(path, "/")
	if p == "" {
		p = "/"
	}

	// 1. /index.json must remain publicly accessible without authentication
	if p == "/index.json" {
		return true
	}

	// 2. Layers endpoints and pages (Publicly accessible without authentication):
	// Layers API (/api/layers)
	if p == "/api/layers" || strings.HasPrefix(p, "/api/layers/") {
		return true
	}
	// Layer HTML preview pages (*.html except /index.html and /login.html)
	if strings.HasSuffix(p, ".html") && p != "/index.html" && p != "/login.html" {
		return true
	}
	// Layer metadata TileJSON (*.json, but NOT under /api/)
	if strings.HasSuffix(p, ".json") && !strings.HasPrefix(p, "/api/") {
		return true
	}
	// Vector tile endpoints
	if strings.HasPrefix(p, "/tiles/") || strings.HasPrefix(p, "/api/tiles/") || strings.HasPrefix(p, "/api/v1/tiles/") {
		return true
	}
	// Tile coordinate patterns with file extensions (.pbf, .mvt, etc.)
	if strings.HasSuffix(p, ".pbf") || strings.HasSuffix(p, ".mvt") {
		return true
	}

	// 3. Health & Metrics
	healthEp := strings.TrimRight(getStringConfig("HealthEndpoint"), "/")
	if healthEp != "" && p == healthEp {
		return true
	}
	if p == "/metrics" {
		return true
	}

	// 4. Auth endpoints & Documentation
	if p == "/login" || p == "/login.html" || p == "/logout" || p == "/api/auth/login" || p == "/api/auth/logout" || p == "/settings-guide" || p == "/settings-guide.html" || p == "/developer-guide" || p == "/developer-guide.md" || p == "/developer_guide" || p == "/developer_guide.md" || p == "/docs/developer_guide.md" || p == "/api/developer_guide" {
		return true
	}

	return false
}

func isProtectedUIPage(path string) bool {
	base := "/" + strings.Trim(getStringConfig("BasePath"), "/")
	if base != "/" && strings.HasPrefix(path, base) {
		path = strings.TrimPrefix(path, base)
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
	}

	p := strings.TrimRight(path, "/")
	if p == "" {
		p = "/"
	}

	return p == "/" || p == "/index.html"
}

func isProtectedAPI(path string) bool {
	base := "/" + strings.Trim(getStringConfig("BasePath"), "/")
	if base != "/" && strings.HasPrefix(path, base) {
		path = strings.TrimPrefix(path, base)
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
	}

	p := strings.TrimRight(path, "/")
	if p == "" {
		p = "/"
	}

	if isExcludedPath(p) {
		return false
	}

	return strings.HasPrefix(p, "/api/") || p == "/api"
}

func authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Allow CORS preflight requests
		if r.Method == "OPTIONS" {
			next.ServeHTTP(w, r)
			return
		}

		path := r.URL.Path

		// Check if it's a protected UI page
		if isProtectedUIPage(path) {
			if !isValidSession(r) {
				if key := extractApiKey(r); key != "" && key == getApiKey() {
					token := createSession(getUsername())
					http.SetCookie(w, &http.Cookie{
						Name:     "session_id",
						Value:    token,
						Path:     "/",
						HttpOnly: true,
						SameSite: http.SameSiteLaxMode,
						MaxAge:   86400,
					})
					next.ServeHTTP(w, r)
					return
				}
				loginRedirect := "/login"
				base := "/" + strings.Trim(getStringConfig("BasePath"), "/")
				if base != "/" {
					loginRedirect = base + "/login"
				}
				http.Redirect(w, r, loginRedirect, http.StatusFound)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		// Check if it's a protected API
		if isProtectedAPI(path) {
			// Allow authenticated browser UI sessions
			if isValidSession(r) {
				next.ServeHTTP(w, r)
				return
			}

			providedKey := extractApiKey(r)
			expectedKey := getApiKey()

			if expectedKey != "" && (providedKey == "" || providedKey != expectedKey) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"status": "error",
					"error":  "Unauthorized: Missing or invalid API key",
				})
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		// All other requests proceed
		next.ServeHTTP(w, r)
	})
}

func handleLoginPage(w http.ResponseWriter, r *http.Request) error {
	if isValidSession(r) {
		homeRedirect := "/"
		base := "/" + strings.Trim(getStringConfig("BasePath"), "/")
		if base != "/" {
			homeRedirect = base
		}
		http.Redirect(w, r, homeRedirect, http.StatusFound)
		return nil
	}

	assetsPath := getStringConfig("AssetsPath")
	loginPath := fmt.Sprintf("%s/login.html", assetsPath)
	content, err := os.ReadFile(loginPath)
	if err != nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, "<html><body><h2>DB tile serve Login</h2><form method='POST' action='/login'><input name='username' placeholder='admin'/><br/><input type='password' name='password' placeholder='password'/><br/><button type='submit'>Sign In</button></form></body></html>")
		return nil
	}

	errorMsg := r.URL.Query().Get("error")
	htmlStr := string(content)
	if errorMsg != "" {
		htmlStr = strings.ReplaceAll(htmlStr, "{{ if not .Error }}hidden{{ end }}", "")
		htmlStr = strings.ReplaceAll(htmlStr, "{{ if .Error }}{{ .Error }}{{ end }}", template.HTMLEscapeString(errorMsg))
		htmlStr = strings.ReplaceAll(htmlStr, "{{ .Error }}", template.HTMLEscapeString(errorMsg))
	} else {
		htmlStr = strings.ReplaceAll(htmlStr, "{{ if not .Error }}hidden{{ end }}", "hidden")
		htmlStr = strings.ReplaceAll(htmlStr, "{{ if .Error }}{{ .Error }}{{ end }}", "")
		htmlStr = strings.ReplaceAll(htmlStr, "{{ .Error }}", "")
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, err = w.Write([]byte(htmlStr))
	return err
}

func handleSettingsGuidePage(w http.ResponseWriter, r *http.Request) error {
	assetsPath := getStringConfig("AssetsPath")
	guidePath := fmt.Sprintf("%s/settings-guide.html", assetsPath)
	content, err := os.ReadFile(guidePath)
	if err != nil {
		content, err = os.ReadFile("assets/settings-guide.html")
		if err != nil {
			content, err = os.ReadFile("./assets/settings-guide.html")
		}
	}
	if err != nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, "<html><body style='background:#0a0e17;color:#fff;font-family:sans-serif;padding:40px;'><h2>Settings Guide</h2><p>Guide file not found.</p></body></html>")
		return nil
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(content)
	return err
}

func handleDeveloperGuidePage(w http.ResponseWriter, r *http.Request) error {
	guidePath := "docs/developer_guide.md"
	content, err := os.ReadFile(guidePath)
	if err != nil {
		guidePath = "developer_guide.md"
		content, err = os.ReadFile(guidePath)
		if err != nil {
			guidePath = "./docs/developer_guide.md"
			content, err = os.ReadFile(guidePath)
		}
	}
	if err != nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, "Developer Guide not found.")
		return nil
	}

	p := strings.ToLower(r.URL.Path)
	accept := strings.ToLower(r.Header.Get("Accept"))
	if strings.Contains(accept, "application/json") || strings.HasSuffix(p, ".json") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		return json.NewEncoder(w).Encode(map[string]interface{}{
			"title":   "dbtile_serve Developer Guide",
			"content": string(content),
		})
	}

	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(content)
	return err
}

func handleLoginSubmit(w http.ResponseWriter, r *http.Request) error {
	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return nil
	}

	var username, password string

	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			username = req.Username
			password = req.Password
		}
	} else {
		_ = r.ParseForm()
		username = r.FormValue("username")
		password = r.FormValue("password")
	}

	username = strings.TrimSpace(username)
	password = strings.TrimSpace(password)

	if validateCredentials(username, password) {
		token := createSession(username)
		apiKey := getApiKey()

		http.SetCookie(w, &http.Cookie{
			Name:     "session_id",
			Value:    token,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   86400,
		})
		http.SetCookie(w, &http.Cookie{
			Name:     "dbtile_api_key",
			Value:    apiKey,
			Path:     "/",
			HttpOnly: false,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   86400,
		})

		if strings.Contains(r.Header.Get("Content-Type"), "application/json") || strings.Contains(r.Header.Get("Accept"), "application/json") {
			w.Header().Set("Content-Type", "application/json")
			return json.NewEncoder(w).Encode(map[string]interface{}{
				"status":  "success",
				"message": "Authenticated successfully",
				"token":   token,
				"api_key": apiKey,
			})
		}

		homeRedirect := "/"
		base := "/" + strings.Trim(getStringConfig("BasePath"), "/")
		if base != "/" {
			homeRedirect = base
		}
		http.Redirect(w, r, homeRedirect, http.StatusFound)
		return nil
	}

	if strings.Contains(r.Header.Get("Content-Type"), "application/json") || strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		return json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  "Invalid username or password",
		})
	}

	loginRedirect := "/login?error=Invalid+username+or+password"
	base := "/" + strings.Trim(getStringConfig("BasePath"), "/")
	if base != "/" {
		loginRedirect = base + "/login?error=Invalid+username+or+password"
	}
	http.Redirect(w, r, loginRedirect, http.StatusFound)
	return nil
}

func handleLogout(w http.ResponseWriter, r *http.Request) error {
	deleteSession(r)

	http.SetCookie(w, &http.Cookie{
		Name:     "session_id",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     "dbtile_api_key",
		Value:    "",
		Path:     "/",
		HttpOnly: false,
		MaxAge:   -1,
	})

	if strings.Contains(r.Header.Get("Content-Type"), "application/json") || strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  "success",
			"message": "Logged out successfully",
		})
	}

	loginRedirect := "/login"
	base := "/" + strings.Trim(getStringConfig("BasePath"), "/")
	if base != "/" {
		loginRedirect = base + "/login"
	}
	http.Redirect(w, r, loginRedirect, http.StatusFound)
	return nil
}

func main() {
	// Read the commandline
	flagDebugOn := getopt.BoolLong("debug", 'd', "log debugging information")
	flagConfigFile := getopt.StringLong("config", 'c', "", "full path to config file", "config.toml")
	flagHelpOn := getopt.BoolLong("help", 'h', "display help output")
	flagVersionOn := getopt.BoolLong("version", 'v', "display version number")
	flagHidePreview := getopt.BoolLong("no-preview", 'n', "hide web interface")
	flagHealthEndpoint := getopt.StringLong("health", 'e', "", "desired path to health endpoint, e.g. \"/health\"")
	flagPort := getopt.IntLong("port", 'p', 0, "desired HTTP port to listen on (e.g. 7800)")
	flagHost := getopt.StringLong("host", 'H', "", "desired HTTP host to bind to, e.g. \"0.0.0.0\"")
	getopt.Parse()
	initAuth()

	if *flagHelpOn {
		getopt.PrintUsage(os.Stdout)
		os.Exit(1)
	}

	if *flagVersionOn {
		fmt.Printf("%s %s\n", programName, programVersion)
		os.Exit(0)
	}

	if *flagPort > 0 {
		cliPort = *flagPort
	}
	if *flagHost != "" {
		cliHost = *flagHost
	}

	viper.AutomaticEnv()
	viper.SetEnvPrefix("ts")

	if *flagDebugOn {
		viper.Set("Server.Debug", true)
		viper.Set("Debug", true)
		log.SetLevel(log.TraceLevel)
	}

	if *flagConfigFile != "" {
		viper.SetConfigFile(*flagConfigFile)
	} else {
		viper.SetConfigName("config")
		viper.SetConfigType("toml")
		viper.AddConfigPath(".")
		viper.AddConfigPath("./config")
	}

	if *flagHidePreview {
		viper.Set("Server.ShowPreview", false)
		viper.Set("ShowPreview", false)
	}

	if *flagHealthEndpoint != "" {
		viper.Set("Server.HealthEndpoint", *flagHealthEndpoint)
		viper.Set("HealthEndpoint", *flagHealthEndpoint)
	}

	if err := viper.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			log.Fatalf("Configuration file error: %s", err)
		}
	} else {
		if cf := viper.ConfigFileUsed(); cf != "" {
			log.Infof("Using config file: %s", cf)
		}
	}

	if cliPort > 0 {
		viper.Set("Server.HttpPort", cliPort)
		viper.Set("HttpPort", cliPort)
	}
	if cliHost != "" {
		viper.Set("Server.HttpHost", cliHost)
		viper.Set("HttpHost", cliHost)
	}

	if getBoolConfig("Debug") {
		log.SetLevel(log.TraceLevel)
	} else {
		log.SetLevel(log.InfoLevel)
	}

	log.Infof("Starting %s %s", programName, programVersion)

	// Server Bounds configuration
	globalServerBounds = db.Bounds{
		SRID: getIntConfig("CoordinateSystem.SRID"),
		Xmin: viper.GetFloat64("CoordinateSystem.Xmin"),
		Ymin: viper.GetFloat64("CoordinateSystem.Ymin"),
		Xmax: viper.GetFloat64("CoordinateSystem.Xmax"),
		Ymax: viper.GetFloat64("CoordinateSystem.Ymax"),
	}

	// Tile pipeline: MVT layer naming, DB pools, simplification and the tile
	// cache service (must be configured before adapters connect).
	db.MVTLayerAliases = getBoolConfig("MvtLayerAliases") // env MVT_LAYER_ALIASES
	initTilePipeline()

	// Parse database configs
	var dbConfigs []DatabaseConfig
	if err := viper.UnmarshalKey("Databases", &dbConfigs); err != nil {
		log.Fatalf("Unable to parse database configurations: %v", err)
	}

	// Single database connection fallback compatibility
	dbConn := viper.GetString("DbConnection")
	if dbConn == "" {
		dbConn = os.Getenv("DATABASE_URL")
	}
	if dbConn != "" && len(dbConfigs) == 0 {
		dbConfigs = append(dbConfigs, DatabaseConfig{
			ID:         "postgres",
			Type:       "postgres",
			Connection: dbConn,
		})
	}


	// Initialize SQLite Dynamic Connections Store and load blacklists first
	connDBPath := getStringConfig("ConnectionsDB")
	if connDBPath == "" {
		connDBPath = "./data/connections.db"
	}
	var connStoreErr error
	globalConnStore, connStoreErr = db.NewConnectionStore(connDBPath)
	if connStoreErr != nil {
		log.Errorf("Failed to initialize SQLite dynamic connection store at '%s': %v", connDBPath, connStoreErr)
		// Still attempt to load removed connections from disk file
		loadRemovedConnections()
	} else {
		log.Infof("SQLite dynamic connection store initialized at: %s", connDBPath)

		// Restore and apply saved server settings from SQLite database
		if storedSettings, err := globalConnStore.GetSettings(); err == nil && len(storedSettings) > 0 {
			applySettingsMap(storedSettings)
			log.Infof("Loaded and applied %d server configuration setting(s) from SQLite", len(storedSettings))
		}

		// Load removed connections blacklist
		loadRemovedConnections()

		// Ensure SQLite is in sync with authoritative .env API_KEY
		if curKey := getApiKey(); curKey != "" && curKey != "your-api-key" {
			_ = globalConnStore.SaveSettings(map[string]string{"api_key": curKey})
		}
	}

	// Connect to static databases (respecting removed connections blacklist)
	for _, dbc := range dbConfigs {
		if isRemovedConnection(dbc.ID) {
			log.Infof("Skipping static database '%s' (marked as removed)", dbc.ID)
			continue
		}

		// Expand environment variables (including bash-style default syntax e.g. ${VAR:-default})
		dbc.Connection = expandEnvWithDefaults(dbc.Connection)

		cleanDbcType := strings.ReplaceAll(strings.ToLower(dbc.Type), "-", "")
		cleanDbcType = strings.ReplaceAll(cleanDbcType, "_", "")
		cleanDbcType = strings.ReplaceAll(cleanDbcType, " ", "")

		staticDbConfigsMu.Lock()
		staticDbConfigs = append(staticDbConfigs, dbc)
		staticDbConfigsMu.Unlock()

		log.Infof("Registering spatial database: %s (Type: %s)", dbc.ID, dbc.Type)
		var adapter db.SpatialDatabase
		var err error

		connLower := strings.ToLower(dbc.Connection)
		if strings.Contains(cleanDbcType, "sqlserver") || strings.Contains(cleanDbcType, "mssql") || strings.Contains(cleanDbcType, "microsoftsql") || cleanDbcType == "tsql" || cleanDbcType == "tds" || cleanDbcType == "sql" || strings.Contains(cleanDbcType, "azure") || strings.HasPrefix(connLower, "server=") || strings.HasPrefix(connLower, "sqlserver://") || strings.HasPrefix(connLower, "mssql://") {
			adapter, err = db.NewSQLServerAdapter(dbc.ID, dbc.Connection, globalServerBounds)
		} else if strings.Contains(cleanDbcType, "postgres") || strings.Contains(cleanDbcType, "postgis") || strings.Contains(cleanDbcType, "pgsql") || cleanDbcType == "pg" {
			adapter, err = db.NewPostgreSQLAdapter(dbc.ID, dbc.Connection, globalServerBounds)
		} else if strings.Contains(cleanDbcType, "mysql") || strings.Contains(cleanDbcType, "mariadb") {
			adapter, err = db.NewMySQLAdapter(dbc.ID, dbc.Connection, globalServerBounds)
		} else if strings.Contains(cleanDbcType, "mongo") {
			adapter, err = db.NewMongoDBAdapter(dbc.ID, dbc.Connection, globalServerBounds)
		} else {
			log.Errorf("Unsupported database type: %s for DB: %s", dbc.Type, dbc.ID)
			continue
		}

		if err != nil {
			log.Warnf("Warning: Could not connect to static database '%s' (%s): %v (retaining as not working, will retry when checked)", dbc.ID, dbc.Type, err)
			continue
		}

		registryMu.Lock()
		registry[dbc.ID] = adapter
		registryMu.Unlock()
		log.Infof("Successfully registered database: %s (live)", dbc.ID)
	}

	// Purge any registered static databases that were marked removed
	registryMu.Lock()
	for id, adapter := range registry {
		if isRemovedConnection(id) {
			adapter.Close()
			delete(registry, id)
			log.Infof("Purged database '%s' matching removed blacklist", id)
		}
	}
	registryMu.Unlock()

	// Restore dynamic connections from SQLite database
	if globalConnStore != nil {
		storedConns, err := globalConnStore.GetAll()
		if err != nil {
			log.Errorf("Failed to retrieve stored dynamic connections from SQLite: %v", err)
		} else {
			log.Infof("Found %d dynamic connection(s) in SQLite database to restore", len(storedConns))
			for _, sc := range storedConns {
				if isRemovedConnection(sc.ID) {
					log.Infof("Skipping dynamic connection '%s' (marked as removed)", sc.ID)
					continue
				}

				registryMu.RLock()
				_, alreadyExists := registry[sc.ID]
				registryMu.RUnlock()

				if alreadyExists {
					log.Infof("Skipping dynamic connection '%s' (already present in static config)", sc.ID)
					continue
				}

				log.Infof("Restoring dynamic database connection from SQLite: %s (Type: %s)", sc.ID, sc.Type)
				dynAdapter, err := createDatabaseAdapter(sc.Type, sc.ID, sc.ConnectionString)
				if err != nil {
					log.Warnf("Warning: Could not reconnect stored database '%s' (%s): %v (retaining in SQLite store as not working, will retry when checked)", sc.ID, sc.Type, err)
					continue
				}

				registryMu.Lock()
				registry[sc.ID] = dynAdapter
				registryMu.Unlock()
				log.Infof("Successfully restored dynamic database: %s (%s, live)", sc.ID, sc.Type)
			}
		}
	}

	// Initial load of global layers (loads layers for ALL static + restored dynamic databases)
	if err := loadLayers(); err != nil {
		log.Warnf("Warning during initial loadLayers: %v", err)
	}

	// Initialize server-side vector tile cache
	ttl := getIntConfig("CacheTTL")
	globalTileCache = db.NewTileCache(ttl, 10000)
	log.Infof("Initialized server-side vector tile cache (TTL: %ds, Capacity: 10000)", ttl)

	r := setupRouter()

	corsOrigins := viper.GetStringSlice("CORSOrigins")
	var corsOpt handlers.CORSOption
	if len(corsOrigins) > 0 {
		corsOpt = handlers.AllowedOrigins(corsOrigins)
	} else {
		corsOpt = handlers.AllowedOrigins([]string{"*"})
	}
	corsMethods := handlers.AllowedMethods([]string{"GET", "POST", "DELETE", "OPTIONS"})
	corsHeaders := handlers.AllowedHeaders([]string{"Content-Type", "Authorization", "X-Requested-With", "X-API-Key", "x-api-key"})
	corsHandler := handlers.CORS(corsOpt, corsMethods, corsHeaders)

	httpAddr := fmt.Sprintf("%s:%d", getStringConfig("HttpHost"), getIntConfig("HttpPort"))
	server := &http.Server{
		Addr:         httpAddr,
		Handler:      setCacheControl(compressExceptTiles(corsHandler(authMiddleware(r)))),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
	}

	go func() {
		log.Infof("Serving HTTP at http://%s/", httpAddr)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server failed: %v", err)
		}
	}()

	// HTTPS service
	cert := getStringConfig("TlsServerCertificateFile")
	key := getStringConfig("TlsServerPrivateKeyFile")
	var stls *http.Server
	if cert != "" && key != "" {
		httpsAddr := fmt.Sprintf("%s:%d", getStringConfig("HttpHost"), getIntConfig("HttpsPort"))
		stls = &http.Server{
			Addr:         httpsAddr,
			Handler:      setCacheControl(compressExceptTiles(corsHandler(authMiddleware(r)))),
			ReadTimeout:  10 * time.Second,
			WriteTimeout: 30 * time.Second,
			TLSConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
		}
		go func() {
			log.Infof("Serving HTTPS at https://%s/", httpsAddr)
			if err := stls.ListenAndServeTLS(cert, key); err != nil && err != http.ErrServerClosed {
				log.Fatalf("HTTPS server failed: %v", err)
			}
		}()
	}

	// Graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	<-sigChan

	log.Info("Shutting down servers...")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	server.Shutdown(ctx)
	if stls != nil {
		stls.Shutdown(ctx)
	}

	registryMu.Lock()
	for _, adapter := range registry {
		adapter.Close()
	}
	registryMu.Unlock()

	if globalConnStore != nil {
		if err := globalConnStore.Close(); err != nil {
			log.Warnf("Error closing SQLite dynamic connections store: %v", err)
		}
	}

	log.Info("Service stopped successfully.")
}

func setCacheControl(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		// Dynamic APIs, collections, records, settings, auth, HTML pages, and mutations MUST NEVER be cached
		if strings.HasPrefix(path, "/api/") ||
			strings.HasPrefix(path, "/ogc/") ||
			strings.HasPrefix(path, "/login") ||
			strings.HasPrefix(path, "/logout") ||
			strings.HasPrefix(path, "/health") ||
			path == "/" || strings.HasSuffix(path, ".html") ||
			r.Method != "GET" {
			w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("Expires", "0")
		} else {
			ttl := getIntConfig("CacheTTL")
			if ttl > 0 {
				w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", ttl))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Custom handler for dbtile_serve-compatible error handling
type tileAppHandler func(w http.ResponseWriter, r *http.Request) error

func (h tileAppHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := h(w, r); err != nil {
		code := http.StatusInternalServerError
		msg := err.Error()
		if errLyr, ok := err.(tileAppError); ok && errLyr.HTTPCode == 499 {
			// Client went away (map panned past the tile): routine, not an error.
			log.Debugf("tile request canceled by client: %s", r.URL.Path)
			return
		}
		if errLyr, ok := err.(tileAppError); ok && errLyr.HTTPCode == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "1")
		}
		// request_id / run_id (sent by the benchmark as X-Request-Id and
		// X-Benchmark-Run-Id) let failed requests be matched to log lines.
		fields := log.Fields{"path": r.URL.Path}
		if id := r.Header.Get("X-Request-Id"); id != "" {
			fields["request_id"] = id
		}
		if id := r.Header.Get("X-Benchmark-Run-Id"); id != "" {
			fields["run_id"] = id
		}
		if errLyr, ok := err.(tileAppError); ok {
			code = errLyr.HTTPCode
			msg = errLyr.Error()
			fields["code"] = errLyr.HTTPCode
			fields["message"] = errLyr.Error()
			log.WithFields(fields).Warn(errLyr.SrcErr.Error())
		} else {
			log.WithFields(fields).Error(err.Error())
		}

		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"status": "error",
				"error":  msg,
			})
			return
		}

		http.Error(w, msg, code)
	}
}

type tileAppError struct {
	SrcErr   error
	HTTPCode int
	Message  string
}

func (e tileAppError) Error() string {
	if e.Message == "" {
		return e.SrcErr.Error()
	}
	return e.Message
}

func setupRouter() *mux.Router {
	r := mux.NewRouter().StrictSlash(false)
	basePath := "/" + strings.TrimLeft(getStringConfig("BasePath"), "/")
	sub := r.PathPrefix(basePath).Subrouter()

	// Static assets handler (logo, icons, images)
	staticFs := http.FileServer(http.Dir("./static"))
	staticPrefix := strings.TrimRight(basePath, "/") + "/static/"
	sub.PathPrefix("/static/").Handler(http.StripPrefix(staticPrefix, staticFs)).Methods("GET")
	r.PathPrefix("/static/").Handler(http.StripPrefix("/static/", staticFs)).Methods("GET")

	sub.Handle("/login", tileAppHandler(handleLoginPage)).Methods("GET")
	sub.Handle("/login.html", tileAppHandler(handleLoginPage)).Methods("GET")
	sub.Handle("/settings-guide", tileAppHandler(handleSettingsGuidePage)).Methods("GET")
	sub.Handle("/settings-guide.html", tileAppHandler(handleSettingsGuidePage)).Methods("GET")
	sub.Handle("/login", tileAppHandler(handleLoginSubmit)).Methods("POST")
	sub.Handle("/login.html", tileAppHandler(handleLoginSubmit)).Methods("POST")
	sub.Handle("/api/auth/login", tileAppHandler(handleLoginSubmit)).Methods("POST", "OPTIONS")
	sub.Handle("/logout", tileAppHandler(handleLogout)).Methods("GET", "POST")
	sub.Handle("/api/auth/logout", tileAppHandler(handleLogout)).Methods("GET", "POST", "OPTIONS")

	// OGC API - Records Endpoints
	sub.Handle("/ogc", tileAppHandler(handleOGCLandingPage)).Methods("GET")
	sub.Handle("/ogc/", tileAppHandler(handleOGCLandingPage)).Methods("GET")
	sub.Handle("/ogc/conformance", tileAppHandler(handleOGCConformance)).Methods("GET")
	sub.Handle("/ogc/conformance/", tileAppHandler(handleOGCConformance)).Methods("GET")
	sub.Handle("/conformance", tileAppHandler(handleOGCConformance)).Methods("GET")
	sub.Handle("/ogc/api", tileAppHandler(handleOGCOpenAPI)).Methods("GET")
	sub.Handle("/ogc/api/", tileAppHandler(handleOGCOpenAPI)).Methods("GET")

	// -------------------------------------------------------------------------
	// Removed endpoints: /ogc/connections (404)
	// -------------------------------------------------------------------------
	sub.Handle("/ogc/connections", tileAppHandler(handleOGCConnectionsRemoved)).Methods("GET")
	sub.Handle("/ogc/connections/", tileAppHandler(handleOGCConnectionsRemoved)).Methods("GET")
	sub.PathPrefix("/ogc/connections").Handler(tileAppHandler(handleOGCConnectionsRemoved)).Methods("GET")

	// -------------------------------------------------------------------------
	// 2. /ogc/databases
	// /ogc/databases - return all databases
	// /ogc/databases/{database} - return database info
	// -------------------------------------------------------------------------
	sub.Handle("/ogc/databases", tileAppHandler(handleOGCDatabases)).Methods("GET")
	sub.Handle("/ogc/databases/", tileAppHandler(handleOGCDatabases)).Methods("GET")

	// Explicit 404 for removed endpoints: /ogc/databases/items, /ogc/collections/items, /ogc/collections/layers/items
	sub.Handle("/ogc/databases/items", tileAppHandler(handleOGCDatabasesItems)).Methods("GET")
	sub.Handle("/ogc/databases/items/", tileAppHandler(handleOGCDatabasesItems)).Methods("GET")
	sub.Handle("/ogc/collections/layers/items", tileAppHandler(handleOGCLayersItemsRemoved)).Methods("GET")
	sub.Handle("/ogc/collections/layers/items/", tileAppHandler(handleOGCLayersItemsRemoved)).Methods("GET")
	sub.Handle("/ogc/collections/items", tileAppHandler(handleOGCCollectionsItemsRemoved)).Methods("GET")
	sub.Handle("/ogc/collections/items/", tileAppHandler(handleOGCCollectionsItemsRemoved)).Methods("GET")
	sub.Handle("/collections/items", tileAppHandler(handleOGCCollectionsItemsRemoved)).Methods("GET")
	sub.Handle("/collections/items/", tileAppHandler(handleOGCCollectionsItemsRemoved)).Methods("GET")

	sub.Handle("/ogc/databases/{database}", tileAppHandler(handleOGCDatabaseDetail)).Methods("GET")
	sub.Handle("/ogc/databases/{database}/", tileAppHandler(handleOGCDatabaseDetail)).Methods("GET")
	sub.Handle("/ogc/collections/catalog", tileAppHandler(handleOGCCollectionsCatalog)).Methods("GET")
	sub.Handle("/ogc/collections/catalog/", tileAppHandler(handleOGCCollectionsCatalog)).Methods("GET")
	sub.Handle("/collections/catalog", tileAppHandler(handleOGCCollectionsCatalog)).Methods("GET")
	sub.Handle("/collections/catalog/", tileAppHandler(handleOGCCollectionsCatalog)).Methods("GET")
	sub.Handle("/collections", tileAppHandler(handleOGCCollections)).Methods("GET")
	sub.Handle("/collections/", tileAppHandler(handleOGCCollections)).Methods("GET")
	sub.Handle("/ogc/collections", tileAppHandler(handleOGCCollections)).Methods("GET")
	sub.Handle("/ogc/collections/", tileAppHandler(handleOGCCollections)).Methods("GET")
	sub.Handle("/ogc/queryables", tileAppHandler(handleOGCQueryables)).Methods("GET")
	sub.Handle("/ogc/queryables/", tileAppHandler(handleOGCQueryables)).Methods("GET")
	sub.Handle("/ogc/collections/{collectionId}/queryables", tileAppHandler(handleOGCQueryables)).Methods("GET")
	sub.Handle("/ogc/collections/{collectionId}/queryables/", tileAppHandler(handleOGCQueryables)).Methods("GET")
	// Multi-segment and single-segment routes under /ogc/collections and /collections:
	// 1. Routes with /items/{recordId} (Specific feature detail)
	sub.Handle("/ogc/collections/{db}/{schema}/{table}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/ogc/collections/{db}/{schema}/{table}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/collections/{db}/{schema}/{table}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/collections/{db}/{schema}/{table}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/ogc/collections/{db}/{table}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/ogc/collections/{db}/{table}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/collections/{db}/{table}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/collections/{db}/{table}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/ogc/collections/{collectionId}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/ogc/collections/{collectionId}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/collections/{collectionId}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/collections/{collectionId}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")

	// 2. Routes with literal /items (Features / Rows query)
	sub.Handle("/ogc/collections/{db}/{schema}/{table}/items", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/ogc/collections/{db}/{schema}/{table}/items/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/collections/{db}/{schema}/{table}/items", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/collections/{db}/{schema}/{table}/items/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/ogc/collections/{db}/{table}/items", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/ogc/collections/{db}/{table}/items/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/collections/{db}/{table}/items", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/collections/{db}/{table}/items/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/ogc/collections/{collectionId}/items", tileAppHandler(handleOGCRecords)).Methods("GET")
	sub.Handle("/ogc/collections/{collectionId}/items/", tileAppHandler(handleOGCRecords)).Methods("GET")
	sub.Handle("/collections/{collectionId}/items", tileAppHandler(handleOGCRecords)).Methods("GET")
	sub.Handle("/collections/{collectionId}/items/", tileAppHandler(handleOGCRecords)).Methods("GET")

	// 3. Multi-segment table metadata / info routes (registered AFTER /items)
	sub.Handle("/ogc/collections/{db}/{schema}/{table}", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	sub.Handle("/ogc/collections/{db}/{schema}/{table}/", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	sub.Handle("/collections/{db}/{schema}/{table}", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	sub.Handle("/collections/{db}/{schema}/{table}/", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	sub.Handle("/ogc/collections/{db}/{table}", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	sub.Handle("/ogc/collections/{db}/{table}/", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	sub.Handle("/collections/{db}/{table}", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	sub.Handle("/collections/{db}/{table}/", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")

	// 4. Single-segment table info / collection metadata routes
	sub.Handle("/ogc/collections/{collectionId}", tileAppHandler(handleOGCCollectionDetail)).Methods("GET")
	sub.Handle("/ogc/collections/{collectionId}/", tileAppHandler(handleOGCCollectionDetail)).Methods("GET")
	sub.Handle("/collections/{collectionId}", tileAppHandler(handleOGCCollectionDetail)).Methods("GET")
	sub.Handle("/collections/{collectionId}/", tileAppHandler(handleOGCCollectionDetail)).Methods("GET")
	sub.Handle("/ogc/records", tileAppHandler(handleOGCRecords)).Methods("GET")
	sub.Handle("/ogc/records/", tileAppHandler(handleOGCRecords)).Methods("GET")
	sub.Handle("/records", tileAppHandler(handleOGCRecords)).Methods("GET")
	sub.Handle("/ogc/records/{recordId}", tileAppHandler(handleOGCRecordDetail)).Methods("GET")
	sub.Handle("/ogc/records/{recordId}/", tileAppHandler(handleOGCRecordDetail)).Methods("GET")
	sub.Handle("/ogc/records/{db}/{table}", tileAppHandler(handleOGCRecordDetail)).Methods("GET")
	sub.Handle("/ogc/records/{db}/{schema}/{table}", tileAppHandler(handleOGCRecordDetail)).Methods("GET")

	// Feature Records APIs: GeoJSON features / rows with full CQL filtering
	sub.Handle("/api/records", tileAppHandler(handleAPIRecordsDispatcher)).Methods("GET")
	sub.Handle("/api/records/", tileAppHandler(handleAPIRecordsDispatcher)).Methods("GET")
	sub.Handle("/api/records/items", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/api/records/items/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")

	// 4 segments: {db}/{schema}/{table}/items
	sub.Handle("/api/records/{db}/{schema}/{table}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/api/records/{db}/{schema}/{table}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/api/records/{db}/{schema}/{table}/items", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/api/records/{db}/{schema}/{table}/items/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")

	// 3 segments: {db}/{table}/items
	sub.Handle("/api/records/{db}/{table}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/api/records/{db}/{table}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/api/records/{db}/{table}/items", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/api/records/{db}/{table}/items/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")

	// 2 segments: {layer}/items
	sub.Handle("/api/records/{layer}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/api/records/{layer}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	sub.Handle("/api/records/{layer}/items", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/api/records/{layer}/items/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")

	// Fallbacks without /items
	sub.Handle("/api/records/{db}/{schema}/{table}", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/api/records/{db}/{schema}/{table}/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/api/records/{db}/{table}", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/api/records/{db}/{table}/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/api/records/{layer}", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	sub.Handle("/api/records/{layer}/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")

	if getBoolConfig("ShowPreview") {
		sub.Handle("/", tileAppHandler(requestListHTML)).Methods("GET")
		sub.Handle("/index.html", tileAppHandler(requestListHTML)).Methods("GET")
		sub.Handle("/{name}.html", tileAppHandler(requestPreview)).Methods("GET")
	}

	sub.Handle("/index.json", tileAppHandler(requestListJSON)).Methods("GET")
	sub.Handle("/{name}.json", tileAppHandler(requestDetailJSON)).Methods("GET")

	// Connection Management APIs: List, Get, Add, Edit, Delete, Refresh, Test
	// 1. List connections
	sub.Handle("/api/connections", tileAppHandler(handleListConnections)).Methods("GET")
	sub.Handle("/api/connections/", tileAppHandler(handleListConnections)).Methods("GET")
	sub.Handle("/api/connections/list", tileAppHandler(handleListConnections)).Methods("GET")
	sub.Handle("/api/connections/list/", tileAppHandler(handleListConnections)).Methods("GET")

	// 2. Add connections
	sub.Handle("/api/connections", tileAppHandler(handleAddConnection)).Methods("POST", "OPTIONS")
	sub.Handle("/api/connections/", tileAppHandler(handleAddConnection)).Methods("POST", "OPTIONS")
	sub.Handle("/api/connections/add", tileAppHandler(handleAddConnection)).Methods("POST", "OPTIONS")
	sub.Handle("/api/connections/add/", tileAppHandler(handleAddConnection)).Methods("POST", "OPTIONS")
	sub.Handle("/api/connections/create", tileAppHandler(handleAddConnection)).Methods("POST", "OPTIONS")
	sub.Handle("/api/connections/create/", tileAppHandler(handleAddConnection)).Methods("POST", "OPTIONS")

	// 3. Edit / Update connections
	sub.Handle("/api/connections", tileAppHandler(handleEditConnection)).Methods("PUT", "PATCH")
	sub.Handle("/api/connections/", tileAppHandler(handleEditConnection)).Methods("PUT", "PATCH")
	sub.Handle("/api/connections/edit", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	sub.Handle("/api/connections/edit/", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	sub.Handle("/api/connections/update", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	sub.Handle("/api/connections/update/", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	sub.Handle("/api/connections/{db}/edit", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	sub.Handle("/api/connections/{db}/edit/", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	sub.Handle("/api/connections/{db}/update", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	sub.Handle("/api/connections/{db}/update/", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	sub.Handle("/api/connections/update/{db}", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	sub.Handle("/api/connections/update/{db}/", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")

	// 4. Refresh connections
	sub.Handle("/api/connections/refresh", tileAppHandler(handleRefreshAllConnections)).Methods("POST", "GET", "OPTIONS")
	sub.Handle("/api/connections/refresh/", tileAppHandler(handleRefreshAllConnections)).Methods("POST", "GET", "OPTIONS")
	sub.Handle("/api/connections/{db}/refresh", tileAppHandler(handleRefreshConnection)).Methods("POST", "GET", "OPTIONS")
	sub.Handle("/api/connections/{db}/refresh/", tileAppHandler(handleRefreshConnection)).Methods("POST", "GET", "OPTIONS")
	sub.Handle("/api/connections/refresh/{db}", tileAppHandler(handleRefreshConnection)).Methods("POST", "GET", "OPTIONS")
	sub.Handle("/api/connections/refresh/{db}/", tileAppHandler(handleRefreshConnection)).Methods("POST", "GET", "OPTIONS")

	// 5. Delete connections
	sub.Handle("/api/connections", tileAppHandler(handleDeleteConnection)).Methods("DELETE")
	sub.Handle("/api/connections/", tileAppHandler(handleDeleteConnection)).Methods("DELETE")
	sub.Handle("/api/connections/delete", tileAppHandler(handleDeleteConnection)).Methods("DELETE", "POST", "OPTIONS")
	sub.Handle("/api/connections/delete/", tileAppHandler(handleDeleteConnection)).Methods("DELETE", "POST", "OPTIONS")
	sub.Handle("/api/connections/{db}/delete", tileAppHandler(handleDeleteConnection)).Methods("DELETE", "POST", "OPTIONS")
	sub.Handle("/api/connections/{db}/delete/", tileAppHandler(handleDeleteConnection)).Methods("DELETE", "POST", "OPTIONS")
	sub.Handle("/api/connections/delete/{db}", tileAppHandler(handleDeleteConnection)).Methods("DELETE", "POST", "OPTIONS")
	sub.Handle("/api/connections/delete/{db}/", tileAppHandler(handleDeleteConnection)).Methods("DELETE", "POST", "OPTIONS")

	// 6. Test connection
	sub.Handle("/api/connections/test", tileAppHandler(handleTestConnection)).Methods("POST", "OPTIONS")
	sub.Handle("/api/connections/test/", tileAppHandler(handleTestConnection)).Methods("POST", "OPTIONS")
	sub.Handle("/api/connections/{db}/test", tileAppHandler(handleTestConnection)).Methods("POST", "OPTIONS")
	sub.Handle("/api/connections/{db}/test/", tileAppHandler(handleTestConnection)).Methods("POST", "OPTIONS")
	sub.Handle("/api/connections/test/{db}", tileAppHandler(handleTestConnection)).Methods("POST", "OPTIONS")
	sub.Handle("/api/connections/test/{db}/", tileAppHandler(handleTestConnection)).Methods("POST", "OPTIONS")

	// 7. Get single connection & Dispatcher
	sub.Handle("/api/connections/get/{db}", tileAppHandler(handleGetConnection)).Methods("GET")
	sub.Handle("/api/connections/get/{db}/", tileAppHandler(handleGetConnection)).Methods("GET")
	sub.Handle("/api/connections/get", tileAppHandler(handleGetConnection)).Methods("GET")
	sub.Handle("/api/connections/get/", tileAppHandler(handleGetConnection)).Methods("GET")
	sub.Handle("/api/connections/{db}", tileAppHandler(handleConnectionDispatch)).Methods("GET", "PUT", "PATCH", "DELETE", "POST", "OPTIONS")
	sub.Handle("/api/connections/{db}/", tileAppHandler(handleConnectionDispatch)).Methods("GET", "PUT", "PATCH", "DELETE", "POST", "OPTIONS")

	// 8. Developer Guide
	sub.Handle("/developer-guide", tileAppHandler(handleDeveloperGuidePage)).Methods("GET")
	sub.Handle("/developer-guide.md", tileAppHandler(handleDeveloperGuidePage)).Methods("GET")
	sub.Handle("/developer_guide", tileAppHandler(handleDeveloperGuidePage)).Methods("GET")
	sub.Handle("/developer_guide.md", tileAppHandler(handleDeveloperGuidePage)).Methods("GET")
	sub.Handle("/docs/developer_guide.md", tileAppHandler(handleDeveloperGuidePage)).Methods("GET")
	sub.Handle("/api/developer_guide", tileAppHandler(handleDeveloperGuidePage)).Methods("GET")

	// Root router mirror for connections
	r.Handle("/api/connections", tileAppHandler(handleListConnections)).Methods("GET")
	r.Handle("/api/connections/", tileAppHandler(handleListConnections)).Methods("GET")
	r.Handle("/api/connections/list", tileAppHandler(handleListConnections)).Methods("GET")
	r.Handle("/api/connections/list/", tileAppHandler(handleListConnections)).Methods("GET")

	r.Handle("/api/connections", tileAppHandler(handleAddConnection)).Methods("POST", "OPTIONS")
	r.Handle("/api/connections/", tileAppHandler(handleAddConnection)).Methods("POST", "OPTIONS")
	r.Handle("/api/connections/add", tileAppHandler(handleAddConnection)).Methods("POST", "OPTIONS")
	r.Handle("/api/connections/add/", tileAppHandler(handleAddConnection)).Methods("POST", "OPTIONS")
	r.Handle("/api/connections/create", tileAppHandler(handleAddConnection)).Methods("POST", "OPTIONS")
	r.Handle("/api/connections/create/", tileAppHandler(handleAddConnection)).Methods("POST", "OPTIONS")

	r.Handle("/api/connections", tileAppHandler(handleEditConnection)).Methods("PUT", "PATCH")
	r.Handle("/api/connections/", tileAppHandler(handleEditConnection)).Methods("PUT", "PATCH")
	r.Handle("/api/connections/edit", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	r.Handle("/api/connections/edit/", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	r.Handle("/api/connections/update", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	r.Handle("/api/connections/update/", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	r.Handle("/api/connections/{db}/edit", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	r.Handle("/api/connections/{db}/edit/", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	r.Handle("/api/connections/{db}/update", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	r.Handle("/api/connections/{db}/update/", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	r.Handle("/api/connections/update/{db}", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")
	r.Handle("/api/connections/update/{db}/", tileAppHandler(handleEditConnection)).Methods("POST", "PUT", "PATCH", "OPTIONS")

	r.Handle("/api/connections/refresh", tileAppHandler(handleRefreshAllConnections)).Methods("POST", "GET", "OPTIONS")
	r.Handle("/api/connections/refresh/", tileAppHandler(handleRefreshAllConnections)).Methods("POST", "GET", "OPTIONS")
	r.Handle("/api/connections/{db}/refresh", tileAppHandler(handleRefreshConnection)).Methods("POST", "GET", "OPTIONS")
	r.Handle("/api/connections/{db}/refresh/", tileAppHandler(handleRefreshConnection)).Methods("POST", "GET", "OPTIONS")
	r.Handle("/api/connections/refresh/{db}", tileAppHandler(handleRefreshConnection)).Methods("POST", "GET", "OPTIONS")
	r.Handle("/api/connections/refresh/{db}/", tileAppHandler(handleRefreshConnection)).Methods("POST", "GET", "OPTIONS")

	r.Handle("/api/connections", tileAppHandler(handleDeleteConnection)).Methods("DELETE")
	r.Handle("/api/connections/", tileAppHandler(handleDeleteConnection)).Methods("DELETE")
	r.Handle("/api/connections/delete", tileAppHandler(handleDeleteConnection)).Methods("DELETE", "POST", "OPTIONS")
	r.Handle("/api/connections/delete/", tileAppHandler(handleDeleteConnection)).Methods("DELETE", "POST", "OPTIONS")
	r.Handle("/api/connections/{db}/delete", tileAppHandler(handleDeleteConnection)).Methods("DELETE", "POST", "OPTIONS")
	r.Handle("/api/connections/{db}/delete/", tileAppHandler(handleDeleteConnection)).Methods("DELETE", "POST", "OPTIONS")
	r.Handle("/api/connections/delete/{db}", tileAppHandler(handleDeleteConnection)).Methods("DELETE", "POST", "OPTIONS")
	r.Handle("/api/connections/delete/{db}/", tileAppHandler(handleDeleteConnection)).Methods("DELETE", "POST", "OPTIONS")

	r.Handle("/api/connections/test", tileAppHandler(handleTestConnection)).Methods("POST", "OPTIONS")
	r.Handle("/api/connections/test/", tileAppHandler(handleTestConnection)).Methods("POST", "OPTIONS")
	r.Handle("/api/connections/{db}/test", tileAppHandler(handleTestConnection)).Methods("POST", "OPTIONS")
	r.Handle("/api/connections/{db}/test/", tileAppHandler(handleTestConnection)).Methods("POST", "OPTIONS")
	r.Handle("/api/connections/test/{db}", tileAppHandler(handleTestConnection)).Methods("POST", "OPTIONS")
	r.Handle("/api/connections/test/{db}/", tileAppHandler(handleTestConnection)).Methods("POST", "OPTIONS")

	r.Handle("/api/connections/get/{db}", tileAppHandler(handleGetConnection)).Methods("GET")
	r.Handle("/api/connections/get/{db}/", tileAppHandler(handleGetConnection)).Methods("GET")
	r.Handle("/api/connections/get", tileAppHandler(handleGetConnection)).Methods("GET")
	r.Handle("/api/connections/get/", tileAppHandler(handleGetConnection)).Methods("GET")
	r.Handle("/api/connections/{db}", tileAppHandler(handleConnectionDispatch)).Methods("GET", "PUT", "PATCH", "DELETE", "POST", "OPTIONS")
	r.Handle("/api/connections/{db}/", tileAppHandler(handleConnectionDispatch)).Methods("GET", "PUT", "PATCH", "DELETE", "POST", "OPTIONS")

	r.Handle("/developer-guide", tileAppHandler(handleDeveloperGuidePage)).Methods("GET")
	r.Handle("/developer-guide.md", tileAppHandler(handleDeveloperGuidePage)).Methods("GET")
	r.Handle("/developer_guide", tileAppHandler(handleDeveloperGuidePage)).Methods("GET")
	r.Handle("/developer_guide.md", tileAppHandler(handleDeveloperGuidePage)).Methods("GET")
	r.Handle("/docs/developer_guide.md", tileAppHandler(handleDeveloperGuidePage)).Methods("GET")
	r.Handle("/api/developer_guide", tileAppHandler(handleDeveloperGuidePage)).Methods("GET")

	// Removed endpoints: /ogc/connections (404)
	r.Handle("/ogc/connections", tileAppHandler(handleOGCConnectionsRemoved)).Methods("GET")
	r.Handle("/ogc/connections/", tileAppHandler(handleOGCConnectionsRemoved)).Methods("GET")
	r.PathPrefix("/ogc/connections").Handler(tileAppHandler(handleOGCConnectionsRemoved)).Methods("GET")

	r.Handle("/ogc/databases", tileAppHandler(handleOGCDatabases)).Methods("GET")
	r.Handle("/ogc/databases/", tileAppHandler(handleOGCDatabases)).Methods("GET")

	// Explicit 404 for removed endpoints: /ogc/databases/items, /ogc/collections/items, /ogc/collections/layers/items
	r.Handle("/ogc/databases/items", tileAppHandler(handleOGCDatabasesItems)).Methods("GET")
	r.Handle("/ogc/databases/items/", tileAppHandler(handleOGCDatabasesItems)).Methods("GET")
	r.Handle("/ogc/collections/layers/items", tileAppHandler(handleOGCLayersItemsRemoved)).Methods("GET")
	r.Handle("/ogc/collections/layers/items/", tileAppHandler(handleOGCLayersItemsRemoved)).Methods("GET")
	r.Handle("/ogc/collections/items", tileAppHandler(handleOGCCollectionsItemsRemoved)).Methods("GET")
	r.Handle("/ogc/collections/items/", tileAppHandler(handleOGCCollectionsItemsRemoved)).Methods("GET")
	r.Handle("/collections/items", tileAppHandler(handleOGCCollectionsItemsRemoved)).Methods("GET")
	r.Handle("/collections/items/", tileAppHandler(handleOGCCollectionsItemsRemoved)).Methods("GET")

	r.Handle("/ogc/databases/{database}", tileAppHandler(handleOGCDatabaseDetail)).Methods("GET")
	r.Handle("/ogc/databases/{database}/", tileAppHandler(handleOGCDatabaseDetail)).Methods("GET")
	r.Handle("/ogc/collections/catalog", tileAppHandler(handleOGCCollectionsCatalog)).Methods("GET")
	r.Handle("/ogc/collections/catalog/", tileAppHandler(handleOGCCollectionsCatalog)).Methods("GET")
	r.Handle("/collections/catalog", tileAppHandler(handleOGCCollectionsCatalog)).Methods("GET")
	r.Handle("/collections/catalog/", tileAppHandler(handleOGCCollectionsCatalog)).Methods("GET")
	r.Handle("/collections", tileAppHandler(handleOGCCollections)).Methods("GET")
	r.Handle("/collections/", tileAppHandler(handleOGCCollections)).Methods("GET")
	r.Handle("/ogc/collections", tileAppHandler(handleOGCCollections)).Methods("GET")
	r.Handle("/ogc/collections/", tileAppHandler(handleOGCCollections)).Methods("GET")

	// Multi-segment and single-segment collection table routes on root router:
	// 1. Routes with /items/{recordId} (Specific feature detail)
	r.Handle("/ogc/collections/{db}/{schema}/{table}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	r.Handle("/ogc/collections/{db}/{schema}/{table}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	r.Handle("/collections/{db}/{schema}/{table}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	r.Handle("/collections/{db}/{schema}/{table}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	r.Handle("/ogc/collections/{db}/{table}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	r.Handle("/ogc/collections/{db}/{table}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	r.Handle("/collections/{db}/{table}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	r.Handle("/collections/{db}/{table}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	r.Handle("/ogc/collections/{collectionId}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	r.Handle("/ogc/collections/{collectionId}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	r.Handle("/collections/{collectionId}/items/{recordId}", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")
	r.Handle("/collections/{collectionId}/items/{recordId}/", tileAppHandler(handleAPIRecordsItemDetail)).Methods("GET")

	// 2. Routes with literal /items (Features / Rows query)
	r.Handle("/ogc/collections/{db}/{schema}/{table}/items", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	r.Handle("/ogc/collections/{db}/{schema}/{table}/items/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	r.Handle("/collections/{db}/{schema}/{table}/items", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	r.Handle("/collections/{db}/{schema}/{table}/items/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	r.Handle("/ogc/collections/{db}/{table}/items", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	r.Handle("/ogc/collections/{db}/{table}/items/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	r.Handle("/collections/{db}/{table}/items", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	r.Handle("/collections/{db}/{table}/items/", tileAppHandler(handleAPIRecordsItems)).Methods("GET")
	r.Handle("/ogc/collections/{collectionId}/items", tileAppHandler(handleOGCRecords)).Methods("GET")
	r.Handle("/ogc/collections/{collectionId}/items/", tileAppHandler(handleOGCRecords)).Methods("GET")
	r.Handle("/collections/{collectionId}/items", tileAppHandler(handleOGCRecords)).Methods("GET")
	r.Handle("/collections/{collectionId}/items/", tileAppHandler(handleOGCRecords)).Methods("GET")

	// 3. Multi-segment table metadata / info routes (registered AFTER /items)
	r.Handle("/ogc/collections/{db}/{schema}/{table}", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	r.Handle("/ogc/collections/{db}/{schema}/{table}/", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	r.Handle("/collections/{db}/{schema}/{table}", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	r.Handle("/collections/{db}/{schema}/{table}/", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	r.Handle("/ogc/collections/{db}/{table}", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	r.Handle("/ogc/collections/{db}/{table}/", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	r.Handle("/collections/{db}/{table}", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")
	r.Handle("/collections/{db}/{table}/", tileAppHandler(handleOGCDatabaseTableInfo)).Methods("GET")

	// 4. Single-segment table info / collection metadata routes
	r.Handle("/ogc/collections/{collectionId}", tileAppHandler(handleOGCCollectionDetail)).Methods("GET")
	r.Handle("/ogc/collections/{collectionId}/", tileAppHandler(handleOGCCollectionDetail)).Methods("GET")
	r.Handle("/collections/{collectionId}", tileAppHandler(handleOGCCollectionDetail)).Methods("GET")
	r.Handle("/collections/{collectionId}/", tileAppHandler(handleOGCCollectionDetail)).Methods("GET")
	sub.Handle("/api/stats", tileAppHandler(handleServerStats)).Methods("GET")
	sub.Handle("/api/cache/purge", tileAppHandler(handlePurgeCache)).Methods("POST", "OPTIONS")
	registerTilePipelineRoutes(sub)
	sub.Handle("/api/layers", tileAppHandler(handleListLayers)).Methods("GET")
	sub.Handle("/api/layers/", tileAppHandler(handleListLayers)).Methods("GET")
	sub.Handle("/api/settings", tileAppHandler(handleGetSettings)).Methods("GET")
	sub.Handle("/api/settings/", tileAppHandler(handleGetSettings)).Methods("GET")
	sub.Handle("/api/settings", tileAppHandler(handleSaveSettings)).Methods("POST", "OPTIONS")
	sub.Handle("/api/settings/", tileAppHandler(handleSaveSettings)).Methods("POST", "OPTIONS")

	sub.Handle("/tiles/{name}/{z:[0-9]+}/{x:[0-9]+}/{y:[0-9]+}.{ext}", tileMetrics(tileAppHandler(requestTiles))).Methods("GET")
	sub.Handle("/tiles/{db}/{table}/{z:[0-9]+}/{x:[0-9]+}/{y:[0-9]+}.{ext}", tileMetrics(tileAppHandler(requestTiles))).Methods("GET")
	sub.Handle("/tiles/{db}/{schema}/{table}/{z:[0-9]+}/{x:[0-9]+}/{y:[0-9]+}.{ext}", tileMetrics(tileAppHandler(requestTiles))).Methods("GET")
	sub.Handle("/{name}/{z:[0-9]+}/{x:[0-9]+}/{y:[0-9]+}.{ext}", tileMetrics(tileAppHandler(requestTiles))).Methods("GET")
	sub.Handle("/api/tiles/{name}/{z:[0-9]+}/{x:[0-9]+}/{y:[0-9]+}.{ext}", tileMetrics(tileAppHandler(requestTiles))).Methods("GET")
	sub.Handle("/{db}/{table}/{z:[0-9]+}/{x:[0-9]+}/{y:[0-9]+}.{ext}", tileMetrics(tileAppHandler(requestTiles))).Methods("GET")
	sub.Handle("/{db}/{schema}/{table}/{z:[0-9]+}/{x:[0-9]+}/{y:[0-9]+}.{ext}", tileMetrics(tileAppHandler(requestTiles))).Methods("GET")

	if getBoolConfig("EnableMetrics") {
		sub.Handle("/metrics", promhttp.Handler()).Methods("GET")
	}

	sub.Handle(getStringConfig("HealthEndpoint"), tileAppHandler(healthCheck)).Methods("GET")

	return r
}

func CalculateWGS84Bounds(b db.Bounds) []float64 {
	if b.SRID == 4326 {
		b.Sanitize()
		return []float64{
			math.Round(b.Xmin*1000000) / 1000000,
			math.Round(b.Ymin*1000000) / 1000000,
			math.Round(b.Xmax*1000000) / 1000000,
			math.Round(b.Ymax*1000000) / 1000000,
		}
	}
	minLon, minLat := mercatorToWGS84(b.Xmin, b.Ymin)
	maxLon, maxLat := mercatorToWGS84(b.Xmax, b.Ymax)
	return []float64{minLon, minLat, maxLon, maxLat}
}

func mercatorToWGS84(x, y float64) (float64, float64) {
	lon := (x * 180.0) / 20037508.3427892
	lat := (y * 180.0) / 20037508.3427892
	lat = (180.0 / math.Pi) * (2.0*math.Atan(math.Exp((lat*math.Pi)/180.0)) - math.Pi/2.0)
	if lat > 85.05112878 {
		lat = 85.05112878
	} else if lat < -85.05112878 {
		lat = -85.05112878
	}
	if lon > 180 {
		lon = 180
	} else if lon < -180 {
		lon = -180
	}
	return math.Round(lon*1000000) / 1000000, math.Round(lat*1000000) / 1000000
}

func registerLayersForConnection(connID string, adapter db.SpatialDatabase, layers []db.Layer) []*LayerEntry {
	globalLayersMutex.Lock()
	defer globalLayersMutex.Unlock()

	var entries []*LayerEntry
	for _, layer := range layers {
		key := connID + "." + layer.GetID()
		schema := layer.GetSchema()
		table := layer.GetTable()
		if table == "" {
			table = layer.GetName()
		}
		sourceLayer := table
		if sourceLayer == "" {
			sourceLayer = layer.GetID()
		}

		var wgs84Bounds []float64
		if b, err := layer.GetBounds(); err == nil && (b.Xmin != 0 || b.Xmax != 0 || b.Ymin != 0 || b.Ymax != 0) {
			wgs84Bounds = CalculateWGS84Bounds(b)
		} else {
			wgs84Bounds = []float64{-180, -85.0511, 180, 85.0511}
		}

		entry := &LayerEntry{
			Key:          key,
			ConnectionID: connID,
			Schema:       schema,
			Table:        table,
			SourceLayer:  sourceLayer,
			GeometryType: layer.GetGeometryType(),
			SRID:         layer.GetSRID(),
			TileURL:      fmt.Sprintf("/tiles/%s/{z}/{x}/{y}.pbf", key),
			Bounds:       wgs84Bounds,
			MinZoom:      0,
			MaxZoom:      22,
			Layer:        layer,
			Adapter:      adapter,
		}

		globalLayerEntries[key] = entry
		globalLayers[key] = layer
		globalLayerAdapters[key] = adapter
		entries = append(entries, entry)

		// Also register short alias (connID.table) in globalLayers and adapters if distinct from key
		if table != "" {
			shortKey := connID + "." + table
			if shortKey != key {
				if _, exists := globalLayers[shortKey]; !exists {
					globalLayers[shortKey] = layer
					globalLayerAdapters[shortKey] = adapter
				}
			}
		}
	}

	return entries
}

func registerConnection(connID string, adapter db.SpatialDatabase) ([]*LayerEntry, error) {
	layers, err := adapter.GetLayers()
	if err != nil {
		return nil, fmt.Errorf("failed to get layers from database '%s': %w", connID, err)
	}

	registryMu.Lock()
	if oldAdapter, exists := registry[connID]; exists && oldAdapter != adapter {
		oldAdapter.Close()
	}
	registry[connID] = adapter
	registryMu.Unlock()

	// Clear out previous layers registered for this connection to prevent stale entries
	globalLayersMutex.Lock()
	for key, entry := range globalLayerEntries {
		if strings.EqualFold(entry.ConnectionID, connID) || strings.HasPrefix(strings.ToLower(key), strings.ToLower(connID)+".") {
			delete(globalLayerEntries, key)
			delete(globalLayers, key)
			delete(globalLayerAdapters, key)
		}
	}
	for key := range globalLayers {
		if strings.HasPrefix(strings.ToLower(key), strings.ToLower(connID)+".") {
			delete(globalLayers, key)
			delete(globalLayerAdapters, key)
		}
	}
	globalLayersMutex.Unlock()

	entries := registerLayersForConnection(connID, adapter, layers)
	log.Infof("Registered dynamic connection '%s' with %d spatial layers", connID, len(entries))
	return entries, nil
}

func unregisterConnection(connID string) error {
	cleanID := strings.TrimSpace(connID)
	if cleanID == "" {
		return nil
	}

	registryMu.Lock()
	for k, adapter := range registry {
		if k == cleanID || strings.EqualFold(k, cleanID) || strings.EqualFold(strings.TrimSpace(k), cleanID) {
			adapter.Close()
			delete(registry, k)
		}
	}
	registryMu.Unlock()

	globalLayersMutex.Lock()
	for key, entry := range globalLayerEntries {
		if entry.ConnectionID == cleanID || strings.EqualFold(entry.ConnectionID, cleanID) ||
			strings.HasPrefix(strings.ToLower(key), strings.ToLower(cleanID)+".") {
			delete(globalLayerEntries, key)
			delete(globalLayers, key)
			delete(globalLayerAdapters, key)
		}
	}
	for key := range globalLayers {
		if strings.HasPrefix(strings.ToLower(key), strings.ToLower(cleanID)+".") {
			delete(globalLayers, key)
			delete(globalLayerAdapters, key)
		}
	}
	globalLayersMutex.Unlock()
	log.Infof("Unregistered connection '%s' and purged its spatial layers", cleanID)
	return nil
}

func loadLayers() error {
	registryMu.RLock()
	conns := make(map[string]db.SpatialDatabase, len(registry))
	for k, v := range registry {
		if !isRemovedConnection(k) {
			conns[k] = v
		}
	}
	registryMu.RUnlock()

	// Purge layers for connections explicitly marked as removed
	globalLayersMutex.Lock()
	for key, entry := range globalLayerEntries {
		if isRemovedConnection(entry.ConnectionID) {
			delete(globalLayerEntries, key)
			delete(globalLayers, key)
			delete(globalLayerAdapters, key)
		}
	}
	for key := range globalLayers {
		parts := strings.Split(key, ".")
		if len(parts) > 0 && isRemovedConnection(parts[0]) {
			delete(globalLayers, key)
			delete(globalLayerAdapters, key)
		}
	}
	globalLayersMutex.Unlock()

	for connID, adapter := range conns {
		if isRemovedConnection(connID) {
			continue
		}
		lyrs, err := adapter.GetLayers()
		if err != nil {
			log.Warnf("failed to refresh layers from database %s: %v (retaining previous layers if available)", connID, err)
			continue
		}

		// Purge old layers for this specific connection before re-registering
		globalLayersMutex.Lock()
		for key, entry := range globalLayerEntries {
			if strings.EqualFold(entry.ConnectionID, connID) || strings.HasPrefix(strings.ToLower(key), strings.ToLower(connID)+".") {
				delete(globalLayerEntries, key)
				delete(globalLayers, key)
				delete(globalLayerAdapters, key)
			}
		}
		for key := range globalLayers {
			if strings.HasPrefix(strings.ToLower(key), strings.ToLower(connID)+".") {
				delete(globalLayers, key)
				delete(globalLayerAdapters, key)
			}
		}
		globalLayersMutex.Unlock()

		registerLayersForConnection(connID, adapter, lyrs)
	}
	return nil
}

type PaginatedLayersResponse struct {
	Status     string        `json:"status"`
	Page       int           `json:"page"`
	Limit      int           `json:"limit"`
	Total      int           `json:"total"`
	TotalPages int           `json:"total_pages"`
	Data       []*LayerEntry `json:"data"`
}

func handleListLayers(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	if err := loadLayers(); err != nil {
		log.Warnf("Failed to refresh layers in handleListLayers: %v", err)
	}

	globalLayersMutex.Lock()
	var list []*LayerEntry
	for _, entry := range globalLayerEntries {
		list = append(list, entry)
	}
	globalLayersMutex.Unlock()

	sort.Slice(list, func(i, j int) bool {
		return list[i].Key < list[j].Key
	})

	if list == nil {
		list = []*LayerEntry{}
	}

	q := r.URL.Query()
	search := strings.TrimSpace(q.Get("search"))
	if search == "" {
		search = strings.TrimSpace(q.Get("q"))
	}

	// Filter by search query if provided
	var filtered []*LayerEntry
	if search != "" {
		searchLower := strings.ToLower(search)
		for _, entry := range list {
			if strings.Contains(strings.ToLower(entry.Key), searchLower) ||
				strings.Contains(strings.ToLower(entry.Table), searchLower) ||
				strings.Contains(strings.ToLower(entry.Schema), searchLower) ||
				strings.Contains(strings.ToLower(entry.ConnectionID), searchLower) ||
				strings.Contains(strings.ToLower(entry.GeometryType), searchLower) {
				filtered = append(filtered, entry)
			}
		}
	} else {
		filtered = list
	}

	total := len(filtered)
	w.Header().Set("X-Total-Count", strconv.Itoa(total))

	pageStr := q.Get("page")
	limitStr := q.Get("limit")
	if limitStr == "" {
		limitStr = q.Get("per_page")
	}
	if limitStr == "" {
		limitStr = q.Get("page_size")
	}

	// Check if pagination was requested
	isPaginated := pageStr != "" || limitStr != "" || q.Get("paginate") == "true"
	if strings.EqualFold(limitStr, "all") || limitStr == "-1" || limitStr == "0" {
		isPaginated = false
	}

	if isPaginated {
		page := 1
		if p, err := strconv.Atoi(pageStr); err == nil && p >= 1 {
			page = p
		}

		limit := 10
		if l, err := strconv.Atoi(limitStr); err == nil && l >= 1 {
			limit = l
		}
		if limit > 10000 {
			limit = 10000
		}

		totalPages := int(math.Ceil(float64(total) / float64(limit)))
		if totalPages == 0 {
			totalPages = 1
		}

		start := (page - 1) * limit
		if start > total {
			start = total
		}
		end := start + limit
		if end > total {
			end = total
		}

		pagedData := filtered[start:end]
		if pagedData == nil {
			pagedData = []*LayerEntry{}
		}

		w.Header().Set("X-Page", strconv.Itoa(page))
		w.Header().Set("X-Per-Page", strconv.Itoa(limit))
		w.Header().Set("X-Total-Pages", strconv.Itoa(totalPages))
		w.Header().Set("Content-Type", "application/json")

		return json.NewEncoder(w).Encode(PaginatedLayersResponse{
			Status:     "success",
			Page:       page,
			Limit:      limit,
			Total:      total,
			TotalPages: totalPages,
			Data:       pagedData,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(filtered)
}

func findLayerUnlocked(lyrID string) (db.Layer, bool) {
	if lyr, ok := globalLayers[lyrID]; ok {
		return lyr, true
	}
	for k, v := range globalLayers {
		if v.GetID() == lyrID || v.GetName() == lyrID || fmt.Sprintf("%s.%s", v.GetSchema(), v.GetName()) == lyrID ||
			k == lyrID || strings.HasSuffix(k, "."+lyrID) || strings.HasSuffix(lyrID, "."+v.GetName()) || strings.HasSuffix(lyrID, "."+v.GetID()) {
			return v, true
		}
		parts := strings.Split(k, ".")
		if len(parts) >= 2 {
			dbID := parts[0]
			tableName := parts[len(parts)-1]
			if lyrID == dbID+"."+tableName || lyrID == tableName {
				return v, true
			}
			if len(parts) >= 3 && lyrID == parts[1]+"."+tableName {
				return v, true
			}
		}
	}
	return nil, false
}

func getLayer(lyrID string) (db.Layer, error) {
	globalLayersMutex.Lock()
	lyr, ok := findLayerUnlocked(lyrID)
	globalLayersMutex.Unlock()
	if ok {
		return lyr, nil
	}

	// Retry refreshing layers in case of new dynamic databases
	if err := loadLayers(); err == nil {
		globalLayersMutex.Lock()
		lyr, ok = findLayerUnlocked(lyrID)
		globalLayersMutex.Unlock()
		if ok {
			return lyr, nil
		}
	}

	return nil, fmt.Errorf("layer not found: %s", lyrID)
}

type layerJSON struct {
	Type         string    `json:"type"`
	ID           string    `json:"id"`
	ConnectionID string    `json:"connection_id"`
	Name         string    `json:"name"`
	Table        string    `json:"table"`
	Schema       string    `json:"schema"`
	SourceLayer  string    `json:"source_layer"`
	Description  string    `json:"description"`
	DetailURL    string    `json:"detailurl"`
	TileURL      string    `json:"tile_url"`
	GeometryType string    `json:"geometry_type"`
	SRID         int       `json:"srid"`
	Bounds       []float64 `json:"bounds,omitempty"`
	MinZoom      int       `json:"minzoom"`
	MaxZoom      int       `json:"maxzoom"`
}

func getJSONLayers(r *http.Request) map[string]layerJSON {
	jsonMap := make(map[string]layerJSON)
	urlBase := serverURLBase(r)
	globalLayersMutex.Lock()
	for k, v := range globalLayers {
		entry := globalLayerEntries[k]
		var connID, schema, table, srcLayer string
		var bounds []float64
		minz, maxz := 0, 22
		if entry != nil {
			connID = entry.ConnectionID
			schema = entry.Schema
			table = entry.Table
			srcLayer = entry.SourceLayer
			bounds = entry.Bounds
			minz = entry.MinZoom
			maxz = entry.MaxZoom
		} else {
			parts := strings.Split(k, ".")
			if len(parts) > 1 {
				connID = parts[0]
			}
			schema = v.GetSchema()
			table = v.GetTable()
			srcLayer = table
			if b, err := v.GetBounds(); err == nil {
				bounds = CalculateWGS84Bounds(b)
			}
		}

		jsonMap[k] = layerJSON{
			Type:         v.GetType(),
			ID:           k,
			ConnectionID: connID,
			Name:         v.GetName(),
			Table:        table,
			Schema:       schema,
			SourceLayer:  srcLayer,
			Description:  v.GetDescription(),
			DetailURL:    fmt.Sprintf("%s/%s.json", urlBase, url.PathEscape(k)),
			TileURL:      fmt.Sprintf("/tiles/%s/{z}/{x}/{y}.pbf", url.PathEscape(k)),
			GeometryType: v.GetGeometryType(),
			SRID:         v.GetSRID(),
			Bounds:       bounds,
			MinZoom:      minz,
			MaxZoom:      maxz,
		}
	}
	globalLayersMutex.Unlock()
	return jsonMap
}

func requestListHTML(w http.ResponseWriter, r *http.Request) error {
	log.WithFields(log.Fields{
		"event": "request",
		"topic": "layerlist",
	}).Trace("requestListHtml")

	if !isValidSession(r) {
		loginRedirect := "/login"
		base := "/" + strings.Trim(getStringConfig("BasePath"), "/")
		if base != "/" {
			loginRedirect = base + "/login"
		}
		http.Redirect(w, r, loginRedirect, http.StatusFound)
		return nil
	}

	if err := loadLayers(); err != nil {
		return err
	}

	assetsPath := getStringConfig("AssetsPath")
	content, err := os.ReadFile(fmt.Sprintf("%s/index.html", assetsPath))
	if err != nil {
		return err
	}

	key := getApiKey()
	user := getUsername()
	htmlStr := string(content)
	htmlStr = strings.ReplaceAll(htmlStr, "{{ .ApiKey }}", key)
	htmlStr = strings.ReplaceAll(htmlStr, "{{ .Username }}", user)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, err = w.Write([]byte(htmlStr))
	return err
}

func requestListJSON(w http.ResponseWriter, r *http.Request) error {
	log.WithFields(log.Fields{
		"event": "request",
		"topic": "layerlist",
	}).Trace("requestListJSON")

	if err := loadLayers(); err != nil {
		return err
	}
	w.Header().Add("Content-Type", "application/json")
	jsonLayers := getJSONLayers(r)
	json.NewEncoder(w).Encode(jsonLayers)
	return nil
}

func requestPreview(w http.ResponseWriter, r *http.Request) error {
	lyrID := mux.Vars(r)["name"]
	log.WithFields(log.Fields{
		"event": "request",
		"topic": "layerpreview",
		"key":   lyrID,
	}).Tracef("requestPreview: %s", lyrID)

	if err := loadLayers(); err != nil {
		return err
	}

	lyr, err := getLayer(lyrID)
	if err != nil {
		return tileAppError{
			HTTPCode: 404,
			SrcErr:   err,
		}
	}

	assetsPath := getStringConfig("AssetsPath")
	if lyr.GetType() == "table" {
		tmpl, err := template.ParseFiles(fmt.Sprintf("%s/preview-table.html", assetsPath))
		if err != nil {
			return err
		}
		tmpl.Execute(w, struct {
			ID          string
			Description string
			Properties  map[string]db.Property
		}{
			ID:          lyrID,
			Description: lyr.GetDescription(),
			Properties:  lyr.GetProperties(),
		})
	} else if lyr.GetType() == "function" {
		tmpl, err := template.ParseFiles(fmt.Sprintf("%s/preview-function.html", assetsPath))
		if err != nil {
			return err
		}
		tmpl.Execute(w, struct {
			ID          string
			Description string
			Arguments   map[string]db.FunctionArgument
		}{
			ID:          lyrID,
			Description: lyr.GetDescription(),
			Arguments:   lyr.GetArguments(),
		})
	} else {
		return errors.New("unknown layer type")
	}
	return nil
}

func requestDetailJSON(w http.ResponseWriter, r *http.Request) error {
	lyrID := mux.Vars(r)["name"]
	log.WithFields(log.Fields{
		"event": "request",
		"topic": "layerdetail",
		"key":   lyrID,
	}).Tracef("requestDetailJSON: %s", lyrID)

	if err := loadLayers(); err != nil {
		return err
	}

	lyr, err := getLayer(lyrID)
	if err != nil {
		return tileAppError{
			HTTPCode: 404,
			SrcErr:   err,
		}
	}

	parts := strings.SplitN(lyrID, ".", 2)
	dbID := parts[0]
	globalLayersMutex.Lock()
	for k, v := range globalLayers {
		if v == lyr {
			dbID = strings.SplitN(k, ".", 2)[0]
			break
		}
	}
	globalLayersMutex.Unlock()

	w.Header().Add("Content-Type", "application/json")
	if lyr.GetType() == "function" {
		fd, err := getFunctionDetailJSON(r, dbID, lyr)
		if err != nil {
			return err
		}
		json.NewEncoder(w).Encode(fd)
	} else {
		td, err := getTableDetailJSON(r, dbID, lyr)
		if err != nil {
			return err
		}
		json.NewEncoder(w).Encode(td)
	}
	return nil
}

func requestTiles(w http.ResponseWriter, r *http.Request) error {
	vars := mux.Vars(r)
	nameVal := vars["name"]
	if nameVal == "" {
		if dbVal, ok := vars["db"]; ok && dbVal != "" {
			if schemaVal, ok2 := vars["schema"]; ok2 && schemaVal != "" {
				nameVal = dbVal + "." + schemaVal + "." + vars["table"]
			} else if tableVal, ok3 := vars["table"]; ok3 && tableVal != "" {
				nameVal = dbVal + "." + tableVal
			}
		}
	}
	var sources []string
	for _, source := range strings.Split(nameVal, ",") {
		if !slices.Contains(sources, source) {
			sources = append(sources, source)
		}
	}

	// Common case: one layer -> serve the cached entry as-is (pre-compressed).
	if len(sources) == 1 {
		e, src, err := fetchTile(r, sources[0])
		if err != nil {
			return err
		}
		w.Header().Set("X-Tile-Cache", src)
		return writeTileResponse(w, r, e)
	}

	// Several layers in one request: concatenate the MVT layers.
	var raw []byte
	for _, source := range sources {
		e, _, err := fetchTile(r, source)
		if err != nil {
			return err
		}
		b, err := e.Raw()
		if err != nil {
			return tileError(err)
		}
		raw = append(raw, b...)
	}
	e, err := tilecache.NewEntry(raw, tileService.Config().Compression)
	if err != nil {
		return tileError(err)
	}
	w.Header().Set("X-Tile-Cache", "composite")
	return writeTileResponse(w, r, e)
}

// fetchTile resolves the layer for source and returns its tile through the
// tile service (L1 memory -> L2 Redis -> single-flight generation).
func fetchTile(r *http.Request, source string) (*tilecache.Entry, string, error) {
	start := time.Now()
	vars := mux.Vars(r)

	tile, err := makeTile(vars)
	if err != nil {
		return nil, "", tileAppError{
			HTTPCode: 400,
			SrcErr:   err,
		}
	}

	globalLayersMutex.Lock()
	entry, hasEntry := globalLayerEntries[source]
	globalLayersMutex.Unlock()

	var lyr db.Layer
	var adapter db.SpatialDatabase

	if hasEntry && entry != nil {
		lyr = entry.Layer
		adapter = entry.Adapter
	} else {
		var err error
		lyr, err = getLayer(source)
		if err != nil {
			return nil, "", tileAppError{
				HTTPCode: 404,
				SrcErr:   err,
			}
		}

		globalLayersMutex.Lock()
		adapter = globalLayerAdapters[source]
		if adapter == nil {
			for k, v := range globalLayers {
				if v == lyr {
					adapter = globalLayerAdapters[k]
					break
				}
			}
		}
		globalLayersMutex.Unlock()
	}

	if adapter == nil {
		return nil, "", tileAppError{
			HTTPCode: 404,
			SrcErr:   fmt.Errorf("database adapter not found for layer: %s", source),
		}
	}

	q := r.URL.Query()
	opt := db.ParseTileOptions(q, lyr, getIntConfig("DefaultResolution"), getIntConfig("DefaultBuffer"), getIntConfig("MaxFeaturesPerTile"))

	if lyr.GetType() == "function" {
		opt.FuncArgs = make(map[string]string)
		for k, v := range q {
			if arg, ok := lyr.GetArguments()[k]; ok {
				opt.FuncArgs[arg.Name] = v[0]
			}
		}
	}

	// Cache key: connection + layer + z/x/y + hash of all query parameters and
	// encoding settings (+ data versions, added by the service). Function
	// layers are never cached (their output may change between calls), and
	// the admin console can switch caching off at runtime.
	layerID := lyr.GetID()
	key := tilecache.Key{
		Conn: adapter.ID(), Layer: layerID, Z: tile.Zoom, X: tile.X, Y: tile.Y,
		Params: tileParamsHash(r), DBType: adapter.Type(),
		NoCache: lyr.GetType() == "function" || (!cacheSwitchFromEnv() && !getBoolConfig("EnableCache")),
	}
	e, src, err := tileService.Get(r.Context(), key, func(ctx context.Context) ([]byte, error) {
		return adapter.GetTile(ctx, layerID, tile, opt)
	})
	if err != nil {
		return nil, string(src), tileError(err)
	}

	recordTileRequest(source, fmt.Sprintf("%d/%d/%d", tile.Zoom, tile.X, tile.Y), adapter.Type(),
		time.Since(start).Milliseconds(), src == tilecache.SourceL1 || src == tilecache.SourceL2)
	return e, string(src), nil
}

func makeTile(vars map[string]string) (db.Tile, error) {
	var tile db.Tile
	var err error
	tile.Zoom, err = strconv.Atoi(vars["z"])
	if err != nil {
		return tile, err
	}
	tile.X, err = strconv.Atoi(vars["x"])
	if err != nil {
		return tile, err
	}
	tile.Y, err = strconv.Atoi(vars["y"])
	if err != nil {
		return tile, err
	}
	tile.Ext = vars["ext"]
	if !tile.IsValid() {
		return tile, errors.New("invalid tile coordinates")
	}
	return tile, nil
}

func getQueryParameters(q url.Values, lyr db.Layer) (int, int, int, []string, string) {
	opt := db.ParseTileOptions(q, lyr, getIntConfig("DefaultResolution"), getIntConfig("DefaultBuffer"), getIntConfig("MaxFeaturesPerTile"))
	return opt.Limit, opt.Resolution, opt.Buffer, opt.Properties, opt.Filter
}

func getQueryIntParameter(q url.Values, param string, defaultVal int) int {
	for k, v := range q {
		if strings.EqualFold(k, param) && len(v) > 0 {
			if val, err := strconv.Atoi(v[0]); err == nil {
				return val
			}
		}
	}
	return defaultVal
}

func getQueryStringParameter(q url.Values, param string) string {
	for k, v := range q {
		if strings.EqualFold(k, param) && len(v) > 0 {
			return v[0]
		}
	}
	return ""
}

type TableProperty struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Description string `json:"description"`
}

type TableDetailJSON struct {
	ID           string          `json:"id"`
	Schema       string          `json:"schema"`
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	Properties   []TableProperty `json:"properties,omitempty"`
	GeometryType string          `json:"geometrytype,omitempty"`
	Center       [2]float64      `json:"center"`
	Bounds       [4]float64      `json:"bounds"`
	MinZoom      int             `json:"minzoom"`
	MaxZoom      int             `json:"maxzoom"`
	TileURL      string          `json:"tileurl"`
}

type FunctionArgument struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Default string `json:"default,omitempty"`
}

type FunctionDetailJSON struct {
	ID          string             `json:"id"`
	Schema      string             `json:"schema"`
	Name        string             `json:"name"`
	Description string             `json:"description,omitempty"`
	Arguments   []FunctionArgument `json:"arguments"`
	MinZoom     int                `json:"minzoom"`
	MaxZoom     int                `json:"maxzoom"`
	TileURL     string             `json:"tileurl"`
}

func getTableDetailJSON(r *http.Request, dbID string, lyr db.Layer) (TableDetailJSON, error) {
	td := TableDetailJSON{
		ID:           dbID + "." + lyr.GetID(),
		Schema:       lyr.GetSchema(),
		Name:         lyr.GetName(),
		Description:  lyr.GetDescription(),
		GeometryType: lyr.GetGeometryType(),
		MinZoom:      getIntConfig("DefaultMinZoom"),
		MaxZoom:      getIntConfig("DefaultMaxZoom"),
	}

	td.TileURL = fmt.Sprintf("%s/%s/{z}/{x}/{y}.pbf", serverURLBase(r), url.PathEscape(dbID+"."+lyr.GetID()))

	tmpMap := make(map[int]TableProperty)
	var tmpKeys []int
	for _, v := range lyr.GetProperties() {
		tp := TableProperty{
			Name:        v.Name,
			Type:        v.Type,
			Description: v.Description,
		}
		tmpMap[v.Order] = tp
		tmpKeys = append(tmpKeys, v.Order)
	}
	sort.Ints(tmpKeys)
	for _, v := range tmpKeys {
		td.Properties = append(td.Properties, tmpMap[v])
	}

	bnds, err := lyr.GetBounds()
	if err != nil {
		return td, err
	}
	td.Bounds[0] = bnds.Xmin
	td.Bounds[1] = bnds.Ymin
	td.Bounds[2] = bnds.Xmax
	td.Bounds[3] = bnds.Ymax
	td.Center[0] = (bnds.Xmin + bnds.Xmax) / 2.0
	td.Center[1] = (bnds.Ymin + bnds.Ymax) / 2.0
	return td, nil
}

func getFunctionDetailJSON(r *http.Request, dbID string, lyr db.Layer) (FunctionDetailJSON, error) {
	fd := FunctionDetailJSON{
		ID:          dbID + "." + lyr.GetID(),
		Schema:      lyr.GetSchema(),
		Name:        lyr.GetName(),
		Description: lyr.GetDescription(),
		MinZoom:     getIntConfig("DefaultMinZoom"),
		MaxZoom:     getIntConfig("DefaultMaxZoom"),
	}

	fd.TileURL = fmt.Sprintf("%s/%s/{z}/{x}/{y}.pbf", serverURLBase(r), url.PathEscape(dbID+"."+lyr.GetID()))

	tmpMap := make(map[int]FunctionArgument)
	var tmpKeys []int
	for _, v := range lyr.GetArguments() {
		fa := FunctionArgument{
			Name:    v.Name,
			Type:    v.Type,
			Default: v.Default,
		}
		tmpMap[v.Order] = fa
		tmpKeys = append(tmpKeys, v.Order)
	}
	sort.Ints(tmpKeys)
	for _, v := range tmpKeys {
		fd.Arguments = append(fd.Arguments, tmpMap[v])
	}

	return fd, nil
}

func healthCheck(w http.ResponseWriter, r *http.Request) error {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("OK"))
	return nil
}

func formatBaseURL(baseHost string, basePath string) string {
	urlHost, err := url.Parse(baseHost)
	if err != nil {
		log.Fatal(err)
	}
	urlPath, err := url.Parse(basePath)
	if err != nil {
		log.Fatal(err)
	}
	return strings.TrimRight(urlHost.ResolveReference(urlPath).String(), "/")
}

func serverURLBase(r *http.Request) string {
	baseHost := serverURLHost(r)
	basePath := getStringConfig("BasePath")
	return formatBaseURL(baseHost, basePath)
}

func serverURLHost(r *http.Request) string {
	configURL := getStringConfig("UrlBase")
	if configURL != "" {
		return configURL
	}

	ps := "http"
	if r.TLS != nil {
		ps = "https"
	}

	ph := strings.TrimRight(r.Host, "/")

	xf := http.CanonicalHeaderKey("Forwarded")
	if f, ok := r.Header[xf]; ok {
		if fm, err := httpforwarded.Parse(f); err == nil {
			if len(fm["host"]) > 0 && len(fm["proto"]) > 0 {
				ph = fm["host"][0]
				ps = fm["proto"][0]
				return fmt.Sprintf("%v://%v", ps, ph)
			}
		}
	}

	xfh := http.CanonicalHeaderKey("X-Forwarded-Host")
	if fh, ok := r.Header[xfh]; ok {
		ph = fh[0]
	}
	xfp := http.CanonicalHeaderKey("X-Forwarded-Proto")
	if fp, ok := r.Header[xfp]; ok {
		ps = fp[0]
	}

	return fmt.Sprintf("%v://%v", ps, ph)
}

type metricsResponseWriter struct {
	http.ResponseWriter
	StatusCode int
}

func NewMetricsResponseWriter(w http.ResponseWriter) *metricsResponseWriter {
	return &metricsResponseWriter{w, http.StatusOK}
}

func (mrw *metricsResponseWriter) WriteHeader(code int) {
	mrw.StatusCode = code
	mrw.ResponseWriter.WriteHeader(code)
}

func tileMetrics(h http.Handler) http.Handler {
	if getBoolConfig("EnableMetrics") {
		basePath := getStringConfig("BasePath")
		log.Infof("Prometheus metrics enabled at %s/metrics", formatBaseURL(fmt.Sprintf("http://%s:%d",
			getStringConfig("HttpHost"), getIntConfig("HttpPort")), basePath))

		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			mrw := NewMetricsResponseWriter(w)
			vars := mux.Vars(r)
			layer := vars["name"]

			h.ServeHTTP(mrw, r)

			if mrw.StatusCode/100 == 4 {
				return
			}

			counter, err := tilesProcessed.GetMetricWith(
				map[string]string{
					"layer":       layer,
					"status_code": strconv.Itoa(mrw.StatusCode),
				},
			)
			if err != nil {
				log.Warn("Unable to get tilesProcessed Prometheus counter.")
				return
			}
			histogram, err := tilesDurationHistogram.GetMetricWith(
				map[string]string{
					"layer": layer,
				},
			)
			if err != nil {
				log.Warn("Unable to get tilesDurationHistogram Prometheus histogram.")
				return
			}

			counter.Inc()
			duration := time.Since(start)
			histogram.Observe(duration.Seconds())
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
	})
}

type ConnectionPayload struct {
	ID                     string      `json:"id"`
	Type                   string      `json:"type"`
	DBType                 string      `json:"db_type,omitempty"`
	DatabaseType           string      `json:"database_type,omitempty"`
	Driver                 string      `json:"driver,omitempty"`
	Engine                 string      `json:"engine,omitempty"`
	Connection             string      `json:"connection,omitempty"`
	ConnectionString       string      `json:"connection_string,omitempty"`
	URI                    string      `json:"uri,omitempty"`
	URL                    string      `json:"url,omitempty"`
	DSN                    string      `json:"dsn,omitempty"`
	Host                   string      `json:"host,omitempty"`
	Port                   interface{} `json:"port,omitempty"`
	Database               string      `json:"database,omitempty"`
	DBName                 string      `json:"dbname,omitempty"`
	DB                     string      `json:"db,omitempty"`
	User                   string      `json:"user,omitempty"`
	Username               string      `json:"username,omitempty"`
	Password               string      `json:"password,omitempty"`
	Pass                   string      `json:"pass,omitempty"`
	SSLMode                string      `json:"sslmode,omitempty"`
	AuthSource             string      `json:"auth_source,omitempty"`
	Encrypt                interface{} `json:"encrypt,omitempty"`
	TrustServerCertificate interface{} `json:"trust_server_certificate,omitempty"`
	TrustServerCert        interface{} `json:"trustservercertificate,omitempty"`
}

func parsePort(p interface{}, defaultPort int) int {
	if p == nil {
		return defaultPort
	}
	switch v := p.(type) {
	case float64:
		if int(v) > 0 {
			return int(v)
		}
	case int:
		if v > 0 {
			return v
		}
	case string:
		if i, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && i > 0 {
			return i
		}
	}
	return defaultPort
}

func parseBoolString(val interface{}, defaultVal string) string {
	if val == nil {
		return defaultVal
	}
	switch v := val.(type) {
	case bool:
		if v {
			return "true"
		}
		return "false"
	case string:
		s := strings.ToLower(strings.TrimSpace(v))
		if s == "true" || s == "1" || s == "yes" || s == "enable" || s == "required" {
			return "true"
		}
		if s == "false" || s == "0" || s == "no" || s == "disable" {
			return "false"
		}
	case float64:
		if v != 0 {
			return "true"
		}
		return "false"
	case int:
		if v != 0 {
			return "true"
		}
		return "false"
	}
	return defaultVal
}

func resolveConnection(payload *ConnectionPayload) (string, string, string, error) {
	// 1. Resolve raw type from all potential field aliases
	rawType := strings.TrimSpace(payload.Type)
	if rawType == "" {
		rawType = strings.TrimSpace(payload.DBType)
	}
	if rawType == "" {
		rawType = strings.TrimSpace(payload.DatabaseType)
	}
	if rawType == "" {
		rawType = strings.TrimSpace(payload.Driver)
	}
	if rawType == "" {
		rawType = strings.TrimSpace(payload.Engine)
	}

	cleanType := strings.ToLower(rawType)
	cleanType = strings.ReplaceAll(cleanType, "-", "")
	cleanType = strings.ReplaceAll(cleanType, "_", "")
	cleanType = strings.ReplaceAll(cleanType, " ", "")

	var dbType string
	if strings.Contains(cleanType, "sqlserver") || strings.Contains(cleanType, "mssql") || strings.Contains(cleanType, "microsoftsql") || cleanType == "tsql" || cleanType == "tds" || cleanType == "sql" || strings.Contains(cleanType, "azure") {
		dbType = "sqlserver"
	} else if strings.Contains(cleanType, "postgres") || strings.Contains(cleanType, "postgis") || strings.Contains(cleanType, "pgsql") || cleanType == "pg" {
		dbType = "postgres"
	} else if strings.Contains(cleanType, "mysql") || strings.Contains(cleanType, "mariadb") {
		dbType = "mysql"
	} else if strings.Contains(cleanType, "mongo") {
		dbType = "mongodb"
	}

	// 2. Resolve direct connection string if provided
	connStr := strings.TrimSpace(payload.Connection)
	if connStr == "" {
		connStr = strings.TrimSpace(payload.ConnectionString)
	}
	if connStr == "" {
		connStr = strings.TrimSpace(payload.URI)
	}
	if connStr == "" {
		connStr = strings.TrimSpace(payload.URL)
	}
	if connStr == "" {
		connStr = strings.TrimSpace(payload.DSN)
	}

	// 3. Resolve host and port, separating host:port or host,port if combined
	host := strings.TrimSpace(payload.Host)
	if host == "" {
		host = "localhost"
	}

	if strings.Contains(host, ":") {
		if h, p, err := net.SplitHostPort(host); err == nil {
			host = h
			if parsedP, err := strconv.Atoi(p); err == nil && parsedP > 0 {
				payload.Port = parsedP
			}
		} else {
			parts := strings.Split(host, ":")
			host = strings.TrimSpace(parts[0])
			if len(parts) > 1 {
				if parsedP, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil && parsedP > 0 {
					payload.Port = parsedP
				}
			}
		}
	} else if strings.Contains(host, ",") {
		parts := strings.Split(host, ",")
		host = strings.TrimSpace(parts[0])
		if len(parts) > 1 {
			if parsedP, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil && parsedP > 0 {
				payload.Port = parsedP
			}
		}
	}

	// 4. Resolve database name, user, password aliases
	database := strings.TrimSpace(payload.Database)
	if database == "" {
		database = strings.TrimSpace(payload.DBName)
	}
	if database == "" {
		database = strings.TrimSpace(payload.DB)
	}

	user := strings.TrimSpace(payload.User)
	if user == "" {
		user = strings.TrimSpace(payload.Username)
	}
	pass := payload.Password
	if pass == "" {
		pass = payload.Pass
	}

	sslMode := strings.TrimSpace(payload.SSLMode)
	authSource := strings.TrimSpace(payload.AuthSource)

	// 5. Auto-detection fallback if dbType is still undetermined
	if dbType == "" {
		connLower := strings.ToLower(connStr)
		hostLower := strings.ToLower(host)
		portNum := parsePort(payload.Port, 0)

		if strings.HasPrefix(connLower, "server=") || strings.Contains(connLower, "database=") || strings.HasPrefix(connLower, "sqlserver://") || strings.HasPrefix(connLower, "mssql://") || strings.Contains(connLower, "trustservercertificate") || portNum == 1433 || strings.Contains(hostLower, "1433") || strings.Contains(hostLower, "mssql") {
			dbType = "sqlserver"
		} else if strings.HasPrefix(connLower, "postgres://") || strings.HasPrefix(connLower, "postgresql://") || portNum == 5432 || strings.Contains(hostLower, "5432") {
			dbType = "postgres"
		} else if strings.HasPrefix(connLower, "mysql://") || strings.Contains(connLower, "@tcp(") || portNum == 3306 || strings.Contains(hostLower, "3306") {
			dbType = "mysql"
		} else if strings.HasPrefix(connLower, "mongodb://") || strings.HasPrefix(connLower, "mongodb+srv://") || portNum == 27017 || strings.Contains(hostLower, "27017") {
			dbType = "mongodb"
		} else {
			return "", "", "", fmt.Errorf("unsupported or unspecified database type '%s'. Supported types: postgres, mysql, sqlserver, mongodb", rawType)
		}
	}

	// 6. Build connection string if not directly provided
	if connStr == "" {
		switch dbType {
		case "postgres":
			port := parsePort(payload.Port, 5432)
			if database == "" {
				database = "postgres"
			}
			if sslMode == "" {
				sslMode = "disable"
			}
			var userInfo *url.Userinfo
			if user != "" {
				if pass != "" {
					userInfo = url.UserPassword(user, pass)
				} else {
					userInfo = url.User(user)
				}
			}
			u := &url.URL{
				Scheme:   "postgresql",
				User:     userInfo,
				Host:     fmt.Sprintf("%s:%d", host, port),
				Path:     "/" + database,
				RawQuery: "sslmode=" + sslMode,
			}
			connStr = u.String()

		case "mysql":
			port := parsePort(payload.Port, 3306)
			if user != "" && pass != "" {
				connStr = fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?parseTime=true", user, pass, host, port, database)
			} else if user != "" {
				connStr = fmt.Sprintf("%s@tcp(%s:%d)/%s?parseTime=true", user, host, port, database)
			} else {
				connStr = fmt.Sprintf("tcp(%s:%d)/%s?parseTime=true", host, port, database)
			}

		case "sqlserver":
			port := parsePort(payload.Port, 1433)
			encryptVal := parseBoolString(payload.Encrypt, "true")
			trustCertVal := parseBoolString(payload.TrustServerCertificate, "true")
			if payload.TrustServerCertificate == nil && payload.TrustServerCert != nil {
				trustCertVal = parseBoolString(payload.TrustServerCert, "true")
			}

			// ADO.NET connection string format for Microsoft SQL Server / go-mssqldb:
			// Server=host,port;Database=database;User Id=user;Password=password;Encrypt=True;TrustServerCertificate=True;
			if user != "" && pass != "" {
				connStr = fmt.Sprintf("server=%s,%d;database=%s;user id=%s;password=%s;encrypt=%s;trustservercertificate=%s;",
					host, port, database, user, pass, encryptVal, trustCertVal)
			} else if user != "" {
				connStr = fmt.Sprintf("server=%s,%d;database=%s;user id=%s;encrypt=%s;trustservercertificate=%s;",
					host, port, database, user, encryptVal, trustCertVal)
			} else {
				connStr = fmt.Sprintf("server=%s,%d;database=%s;encrypt=%s;trustservercertificate=%s;",
					host, port, database, encryptVal, trustCertVal)
			}

		case "mongodb":
			port := parsePort(payload.Port, 27017)
			var userInfo *url.Userinfo
			if user != "" {
				if pass != "" {
					userInfo = url.UserPassword(user, pass)
				} else {
					userInfo = url.User(user)
				}
			}
			u := &url.URL{
				Scheme: "mongodb",
				User:   userInfo,
				Host:   fmt.Sprintf("%s:%d", host, port),
				Path:   "/" + database,
			}
			if authSource != "" {
				u.RawQuery = "authSource=" + authSource
			} else if user != "" {
				u.RawQuery = "authSource=admin"
			}
			connStr = u.String()
		}
	} else {
		// Normalize MySQL URI if necessary
		if dbType == "mysql" && strings.HasPrefix(connStr, "mysql://") {
			if u, err := url.Parse(connStr); err == nil {
				userPart := ""
				if u.User != nil {
					userPart = u.User.Username()
					if p, ok := u.User.Password(); ok {
						userPart = userPart + ":" + p
					}
					userPart = userPart + "@"
				}
				hostPart := u.Host
				if !strings.Contains(hostPart, ":") {
					hostPart = hostPart + ":3306"
				}
				dbPart := strings.TrimPrefix(u.Path, "/")
				query := u.RawQuery
				if query != "" {
					query = "?" + query
				} else {
					query = "?parseTime=true"
				}
				connStr = fmt.Sprintf("%stcp(%s)/%s%s", userPart, hostPart, dbPart, query)
			}
		}
	}

	id := strings.TrimSpace(payload.ID)
	if id == "" {
		if database != "" {
			id = fmt.Sprintf("%s_%s", dbType, database)
		} else {
			id = fmt.Sprintf("%s_db", dbType)
		}
	}
	id = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			return r
		}
		return '_'
	}, id)

	return id, dbType, connStr, nil
}

func createDatabaseAdapter(dbType, id, connStr string) (db.SpatialDatabase, error) {
	switch dbType {
	case "postgres":
		return db.NewPostgreSQLAdapter(id, connStr, globalServerBounds)
	case "mysql":
		return db.NewMySQLAdapter(id, connStr, globalServerBounds)
	case "sqlserver":
		return db.NewSQLServerAdapter(id, connStr, globalServerBounds)
	case "mongodb":
		return db.NewMongoDBAdapter(id, connStr, globalServerBounds)
	default:
		return nil, fmt.Errorf("unsupported database type: %s", dbType)
	}
}

func handleTestConnection(w http.ResponseWriter, r *http.Request) error {
	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return nil
	}

	var payload ConnectionPayload
	if r.Body != nil {
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			return tileAppError{
				HTTPCode: http.StatusBadRequest,
				SrcErr:   err,
				Message:  "Failed to read request body: " + err.Error(),
			}
		}
		if len(bodyBytes) > 0 {
			if err := json.Unmarshal(bodyBytes, &payload); err != nil {
				// Fallback: try form urlencoded
				if vals, formErr := url.ParseQuery(string(bodyBytes)); formErr == nil && len(vals) > 0 {
					payload.ID = vals.Get("id")
					payload.Type = vals.Get("type")
					payload.DBType = vals.Get("db_type")
					payload.Host = vals.Get("host")
					payload.Port = vals.Get("port")
					payload.Database = vals.Get("database")
					payload.DBName = vals.Get("dbname")
					payload.User = vals.Get("user")
					payload.Username = vals.Get("username")
					payload.Password = vals.Get("password")
					payload.Pass = vals.Get("pass")
					payload.SSLMode = vals.Get("sslmode")
					payload.Connection = vals.Get("connection")
					payload.ConnectionString = vals.Get("connection_string")
					payload.URI = vals.Get("uri")
				} else {
					return tileAppError{
						HTTPCode: http.StatusBadRequest,
						SrcErr:   err,
						Message:  "Invalid JSON payload: " + err.Error(),
					}
				}
			}
		}
	}

	// Support query parameters if omitted
	if payload.ID == "" {
		payload.ID = r.URL.Query().Get("id")
	}
	if payload.ID == "" {
		payload.ID = mux.Vars(r)["db"]
	}
	if payload.Type == "" {
		payload.Type = r.URL.Query().Get("type")
	}
	if payload.Connection == "" && payload.ConnectionString == "" && payload.URI == "" {
		if c := r.URL.Query().Get("connection"); c != "" {
			payload.Connection = c
		} else if cs := r.URL.Query().Get("connection_string"); cs != "" {
			payload.ConnectionString = cs
		}
	}
	if payload.Host == "" {
		payload.Host = r.URL.Query().Get("host")
	}
	if payload.Database == "" && payload.DBName == "" {
		payload.Database = r.URL.Query().Get("database")
	}
	if payload.User == "" && payload.Username == "" {
		payload.User = r.URL.Query().Get("user")
	}
	if payload.Password == "" && payload.Pass == "" {
		payload.Password = r.URL.Query().Get("password")
	}

	// If password omitted and existing ID provided, reuse stored password
	if payload.Password == "" && payload.Pass == "" && payload.Connection == "" && payload.ConnectionString == "" && payload.ID != "" {
		if globalConnStore != nil {
			if sc, _ := globalConnStore.Get(payload.ID); sc != nil && sc.PayloadJSON != "" {
				var prev ConnectionPayload
				if json.Unmarshal([]byte(sc.PayloadJSON), &prev) == nil {
					payload.Password = prev.Password
					payload.Pass = prev.Pass
				}
			}
		}
	}

	id, dbType, connStr, err := resolveConnection(&payload)
	if err != nil {
		return tileAppError{
			HTTPCode: http.StatusBadRequest,
			SrcErr:   err,
			Message:  err.Error(),
		}
	}

	start := time.Now()
	type testResult struct {
		adapter db.SpatialDatabase
		err     error
	}
	ch := make(chan testResult, 1)
	go func() {
		ad, adErr := createDatabaseAdapter(dbType, "test_"+id, connStr)
		ch <- testResult{adapter: ad, err: adErr}
	}()

	var adapter db.SpatialDatabase
	select {
	case res := <-ch:
		if res.err != nil {
			return tileAppError{
				HTTPCode: http.StatusBadRequest,
				SrcErr:   res.err,
				Message:  fmt.Sprintf("Connection test failed: %v", res.err),
			}
		}
		adapter = res.adapter
	case <-time.After(8 * time.Second):
		return tileAppError{
			HTTPCode: http.StatusGatewayTimeout,
			SrcErr:   errors.New("connection timed out after 8 seconds"),
			Message:  "Connection test timed out after 8 seconds. Please verify host, port, and network reachability.",
		}
	}

	defer adapter.Close()
	elapsedMs := time.Since(start).Milliseconds()

	lyrs, _ := adapter.GetLayers()
	layerNames := make([]string, 0, len(lyrs))
	for _, l := range lyrs {
		layerNames = append(layerNames, l.GetID())
	}
	sort.Strings(layerNames)

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]interface{}{
		"status":      "success",
		"message":     fmt.Sprintf("Connection verified successfully in %dms! Discovered %d spatial layers.", elapsedMs, len(lyrs)),
		"duration_ms": elapsedMs,
		"id":          id,
		"type":        adapter.Type(),
		"layer_count": len(lyrs),
		"layers":      layerNames,
	})
}

func handleAddConnection(w http.ResponseWriter, r *http.Request) error {
	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return nil
	}

	// Check if this request is specifying a different action via query param
	action := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("action")))
	if action == "delete" {
		return handleDeleteConnection(w, r)
	}
	if action == "refresh" {
		return handleRefreshConnection(w, r)
	}

	var payload ConnectionPayload
	if r.Body != nil {
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			return tileAppError{
				HTTPCode: http.StatusBadRequest,
				SrcErr:   err,
				Message:  "Failed to read request body: " + err.Error(),
			}
		}
		if len(bodyBytes) > 0 {
			if err := json.Unmarshal(bodyBytes, &payload); err != nil {
				// Fallback: try form urlencoded
				if vals, formErr := url.ParseQuery(string(bodyBytes)); formErr == nil && len(vals) > 0 {
					payload.ID = vals.Get("id")
					payload.Type = vals.Get("type")
					payload.DBType = vals.Get("db_type")
					payload.Host = vals.Get("host")
					payload.Port = vals.Get("port")
					payload.Database = vals.Get("database")
					payload.DBName = vals.Get("dbname")
					payload.User = vals.Get("user")
					payload.Username = vals.Get("username")
					payload.Password = vals.Get("password")
					payload.Pass = vals.Get("pass")
					payload.SSLMode = vals.Get("sslmode")
					payload.Connection = vals.Get("connection")
					payload.ConnectionString = vals.Get("connection_string")
					payload.URI = vals.Get("uri")
					if formAction := strings.ToLower(vals.Get("action")); formAction != "" {
						action = formAction
					}
				} else {
					return tileAppError{
						HTTPCode: http.StatusBadRequest,
						SrcErr:   err,
						Message:  "Invalid JSON payload: " + err.Error(),
					}
				}
			}
		}
	}

	// Handle action in body
	if action == "delete" {
		return handleDeleteConnection(w, r)
	}
	if action == "refresh" {
		return handleRefreshConnection(w, r)
	}
	if action == "test" {
		return handleTestConnection(w, r)
	}
	if action == "edit" || action == "update" {
		return handleEditConnection(w, r)
	}

	// Merge query parameters if payload fields are empty
	if payload.ID == "" {
		payload.ID = r.URL.Query().Get("id")
	}
	if payload.ID == "" {
		payload.ID = mux.Vars(r)["db"]
	}
	if payload.Type == "" {
		payload.Type = r.URL.Query().Get("type")
	}
	if payload.Connection == "" && payload.ConnectionString == "" && payload.URI == "" {
		if c := r.URL.Query().Get("connection"); c != "" {
			payload.Connection = c
		} else if cs := r.URL.Query().Get("connection_string"); cs != "" {
			payload.ConnectionString = cs
		}
	}
	if payload.Host == "" {
		payload.Host = r.URL.Query().Get("host")
	}
	if payload.Database == "" && payload.DBName == "" {
		payload.Database = r.URL.Query().Get("database")
	}
	if payload.User == "" && payload.Username == "" {
		payload.User = r.URL.Query().Get("user")
	}
	if payload.Password == "" && payload.Pass == "" {
		payload.Password = r.URL.Query().Get("password")
	}

	id, dbType, connStr, err := resolveConnection(&payload)
	if err != nil {
		return tileAppError{
			HTTPCode: http.StatusBadRequest,
			SrcErr:   err,
			Message:  err.Error(),
		}
	}

	log.Infof("Dynamically registering database: %s (Type: %s)", id, dbType)
	adapter, err := createDatabaseAdapter(dbType, id, connStr)
	if err != nil {
		return tileAppError{
			HTTPCode: http.StatusBadRequest,
			SrcErr:   err,
			Message:  fmt.Sprintf("Failed to connect to database '%s': %v", id, err),
		}
	}

	// Persist dynamic connection to SQLite database
	if globalConnStore != nil {
		payloadBytes, _ := json.Marshal(payload)
		stored := db.StoredConnection{
			ID:               id,
			Type:             dbType,
			ConnectionString: connStr,
			PayloadJSON:      string(payloadBytes),
		}
		if saveErr := globalConnStore.Save(stored); saveErr != nil {
			log.Errorf("Failed to persist dynamic connection '%s' to SQLite: %v", id, saveErr)
		} else {
			log.Infof("Successfully saved dynamic connection '%s' to SQLite database", id)
		}
	}

	entries, regErr := registerConnection(id, adapter)
	if regErr != nil {
		return tileAppError{
			HTTPCode: http.StatusInternalServerError,
			SrcErr:   regErr,
			Message:  fmt.Sprintf("Failed to load layers for '%s': %v", id, regErr),
		}
	}

	unmarkConnectionRemoved(id)

	purgeAllTileCaches()

	layerNames := make([]string, 0, len(entries))
	for _, l := range entries {
		layerNames = append(layerNames, l.Key)
	}
	sort.Strings(layerNames)

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]interface{}{
		"status":            "success",
		"message":           fmt.Sprintf("Database '%s' registered successfully with %d spatial layers", id, len(entries)),
		"id":                id,
		"type":              adapter.Type(),
		"connection_status": "live",
		"layer_count":       len(entries),
		"layers":            layerNames,
		"layer_items":       entries,
	})
}

// extractConnectionDetails parses host, port, database, and user from connection URIs or DSN strings.
func extractConnectionDetails(connStr, dbType string) (host string, port int, database string, user string) {
	if connStr == "" {
		return "", 0, "", ""
	}
	cleanType := strings.ToLower(strings.TrimSpace(dbType))

	// Standard URL scheme parsing for postgres, mongodb, mysql URIs
	if strings.Contains(connStr, "://") {
		if u, err := url.Parse(connStr); err == nil {
			host = u.Hostname()
			if pStr := u.Port(); pStr != "" {
				if p, pErr := strconv.Atoi(pStr); pErr == nil && p > 0 {
					port = p
				}
			}
			database = strings.TrimPrefix(u.Path, "/")
			if qIdx := strings.Index(database, "?"); qIdx != -1 {
				database = database[:qIdx]
			}
			if u.User != nil {
				user = u.User.Username()
			}
			if host != "" || database != "" || user != "" {
				return host, port, database, user
			}
		}
	}

	// MySQL DSN format: user:password@tcp(host:port)/dbname?params
	if strings.Contains(connStr, "@tcp(") {
		idx := strings.Index(connStr, "@tcp(")
		userPart := connStr[:idx]
		if colon := strings.Index(userPart, ":"); colon != -1 {
			user = userPart[:colon]
		} else {
			user = userPart
		}
		rest := connStr[idx+5:]
		if endParen := strings.Index(rest, ")"); endParen != -1 {
			hp := rest[:endParen]
			if strings.Contains(hp, ":") {
				if h, p, err := net.SplitHostPort(hp); err == nil {
					host = h
					if pNum, err := strconv.Atoi(p); err == nil {
						port = pNum
					}
				}
			} else {
				host = hp
			}
			afterParen := rest[endParen+1:]
			if strings.HasPrefix(afterParen, "/") {
				dbPart := afterParen[1:]
				if qIdx := strings.Index(dbPart, "?"); qIdx != -1 {
					database = dbPart[:qIdx]
				} else {
					database = dbPart
				}
			}
		}
		if port == 0 {
			port = 3306
		}
		return host, port, database, user
	}

	// SQL Server ADO.NET format: Server=host,port;Database=dbname;User Id=user;...
	if strings.Contains(strings.ToLower(connStr), "server=") || strings.Contains(strings.ToLower(connStr), "database=") {
		parts := strings.Split(connStr, ";")
		for _, part := range parts {
			kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
			if len(kv) == 2 {
				k := strings.ToLower(strings.TrimSpace(kv[0]))
				v := strings.TrimSpace(kv[1])
				switch k {
				case "server", "data source", "addr", "address":
					if strings.Contains(v, ",") {
						hp := strings.Split(v, ",")
						host = strings.TrimSpace(hp[0])
						if len(hp) > 1 {
							if pNum, err := strconv.Atoi(strings.TrimSpace(hp[1])); err == nil {
								port = pNum
							}
						}
					} else if strings.Contains(v, ":") {
						if h, p, err := net.SplitHostPort(v); err == nil {
							host = h
							if pNum, err := strconv.Atoi(p); err == nil {
								port = pNum
							}
						} else {
							host = v
						}
					} else {
						host = v
					}
				case "database", "initial catalog":
					database = v
				case "user id", "user", "uid":
					user = v
				}
			}
		}
		if port == 0 && cleanType == "sqlserver" {
			port = 1433
		}
		return host, port, database, user
	}

	return host, port, database, user
}

// maskConnectionString masks passwords in database connection URIs or DSN strings for safe display.
func maskConnectionString(s string) string {
	if s == "" {
		return ""
	}
	// URL format (e.g., postgresql://user:pass@host:port/db or mongodb://user:pass@host/db or mysql://...)
	if u, err := url.Parse(s); err == nil && u.Scheme != "" && u.User != nil {
		if _, hasPass := u.User.Password(); hasPass {
			u.User = url.UserPassword(u.User.Username(), "******")
			return u.String()
		}
	}
	// MySQL DSN formats: user:pass@tcp(...) or user:pass@unix(...)
	for _, marker := range []string{"@tcp(", "@unix("} {
		if idx := strings.Index(s, marker); idx != -1 {
			userPart := s[:idx]
			if colonIdx := strings.Index(userPart, ":"); colonIdx != -1 {
				return userPart[:colonIdx] + ":******" + s[idx:]
			}
		}
	}
	// SQL Server ADO.NET / key-value format: password=...; or pwd=...;
	lower := strings.ToLower(s)
	for _, kw := range []string{"password=", "pwd="} {
		if idx := strings.Index(lower, kw); idx != -1 {
			start := idx + len(kw)
			end := strings.Index(s[start:], ";")
			if end != -1 {
				return s[:start] + "******" + s[start+end:]
			}
			return s[:start] + "******"
		}
	}
	return s
}

func handleGetConnection(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return nil
	}

	dbID := mux.Vars(r)["db"]
	if dbID == "" {
		dbID = mux.Vars(r)["id"]
	}
	if dbID == "" {
		dbID = r.URL.Query().Get("id")
	}
	if dbID == "" {
		dbID = r.URL.Query().Get("db")
	}
	if dbID == "" {
		dbID = r.URL.Query().Get("name")
	}
	dbID = strings.TrimSpace(dbID)
	if unescaped, err := url.PathUnescape(dbID); err == nil && unescaped != "" {
		dbID = strings.TrimSpace(unescaped)
	}

	if dbID == "" {
		return tileAppError{
			HTTPCode: http.StatusBadRequest,
			SrcErr:   errors.New("db ID parameter is required"),
			Message:  "Database connection identifier is required",
		}
	}

	var foundID string
	var foundType string
	var foundConnStr string
	var foundPayload string
	var foundSource string = "config"
	var createdAt time.Time
	var updatedAt time.Time

	// 1. Check dynamic connection store
	if globalConnStore != nil {
		if sc, err := globalConnStore.Get(dbID); err == nil && sc != nil {
			foundID = sc.ID
			foundType = sc.Type
			foundConnStr = sc.ConnectionString
			foundPayload = sc.PayloadJSON
			foundSource = "dynamic"
			createdAt = sc.CreatedAt
			updatedAt = sc.UpdatedAt
		} else if scs, err := globalConnStore.GetAll(); err == nil {
			for _, sc := range scs {
				if strings.EqualFold(sc.ID, dbID) {
					foundID = sc.ID
					foundType = sc.Type
					foundConnStr = sc.ConnectionString
					foundPayload = sc.PayloadJSON
					foundSource = "dynamic"
					createdAt = sc.CreatedAt
					updatedAt = sc.UpdatedAt
					break
				}
			}
		}
	}

	// 2. Check static configs
	if foundID == "" {
		staticDbConfigsMu.RLock()
		for _, dbc := range staticDbConfigs {
			if strings.EqualFold(dbc.ID, dbID) {
				foundID = dbc.ID
				foundType = dbc.Type
				foundConnStr = dbc.Connection
				foundSource = "config"
				break
			}
		}
		staticDbConfigsMu.RUnlock()
	}

	// 3. Check active registry
	if foundID == "" {
		registryMu.RLock()
		for k, ad := range registry {
			if strings.EqualFold(k, dbID) {
				foundID = k
				foundType = ad.Type()
				break
			}
		}
		registryMu.RUnlock()
	}

	if foundID == "" {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			SrcErr:   fmt.Errorf("database connection '%s' not found", dbID),
			Message:  fmt.Sprintf("Database connection '%s' not found", dbID),
		}
	}

	registryMu.RLock()
	adapter, exists := registry[foundID]
	if !exists {
		for k, v := range registry {
			if strings.EqualFold(k, foundID) {
				adapter = v
				exists = true
				break
			}
		}
	}
	registryMu.RUnlock()

	status := "not working"
	if exists && isConnectionWorking(r.Context(), adapter) {
		status = "live"
	}

	globalLayersMutex.Lock()
	var layers []string
	for _, entry := range globalLayerEntries {
		if strings.EqualFold(entry.ConnectionID, foundID) || strings.HasPrefix(strings.ToLower(entry.Key), strings.ToLower(foundID)+".") {
			layers = append(layers, entry.Key)
		}
	}
	globalLayersMutex.Unlock()
	if layers == nil {
		layers = []string{}
	}
	sort.Strings(layers)

	var parsedPayload map[string]interface{}
	if foundPayload != "" {
		_ = json.Unmarshal([]byte(foundPayload), &parsedPayload)
		if parsedPayload != nil {
			delete(parsedPayload, "password")
			delete(parsedPayload, "pass")
		}
	}

	resp := map[string]interface{}{
		"status":            "success",
		"id":                foundID,
		"type":              foundType,
		"connection_status": status,
		"source":            foundSource,
		"connection_string": maskConnectionString(foundConnStr),
		"layer_count":       len(layers),
		"layers":            layers,
	}

	// Enrich with host, port, database, user if available
	h, pt, d, u := extractConnectionDetails(foundConnStr, foundType)
	if h != "" {
		resp["host"] = h
	}
	if pt > 0 {
		resp["port"] = pt
	}
	if d != "" {
		resp["database"] = d
	}
	if u != "" {
		resp["user"] = u
	}

	if parsedPayload != nil {
		resp["payload"] = parsedPayload
	}
	if !createdAt.IsZero() {
		resp["created_at"] = createdAt.Format(time.RFC3339)
	}
	if !updatedAt.IsZero() {
		resp["updated_at"] = updatedAt.Format(time.RFC3339)
	}

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(resp)
}

func handleEditConnection(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return nil
	}

	dbID := mux.Vars(r)["db"]
	if dbID == "" {
		dbID = mux.Vars(r)["id"]
	}
	if dbID == "" {
		dbID = r.URL.Query().Get("id")
	}
	if dbID == "" {
		dbID = r.URL.Query().Get("db")
	}
	if dbID == "" {
		dbID = r.URL.Query().Get("name")
	}
	dbID = strings.TrimSpace(dbID)
	if unescaped, err := url.PathUnescape(dbID); err == nil && unescaped != "" {
		dbID = strings.TrimSpace(unescaped)
	}

	var payload ConnectionPayload
	if r.Body != nil {
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			return tileAppError{
				HTTPCode: http.StatusBadRequest,
				SrcErr:   err,
				Message:  "Failed to read request body: " + err.Error(),
			}
		}
		if len(bodyBytes) > 0 {
			if err := json.Unmarshal(bodyBytes, &payload); err != nil {
				// Fallback: try form urlencoded
				if vals, formErr := url.ParseQuery(string(bodyBytes)); formErr == nil && len(vals) > 0 {
					payload.ID = vals.Get("id")
					payload.Type = vals.Get("type")
					payload.DBType = vals.Get("db_type")
					payload.Host = vals.Get("host")
					payload.Port = vals.Get("port")
					payload.Database = vals.Get("database")
					payload.DBName = vals.Get("dbname")
					payload.User = vals.Get("user")
					payload.Username = vals.Get("username")
					payload.Password = vals.Get("password")
					payload.Pass = vals.Get("pass")
					payload.SSLMode = vals.Get("sslmode")
					payload.Connection = vals.Get("connection")
					payload.ConnectionString = vals.Get("connection_string")
					payload.URI = vals.Get("uri")
				} else {
					return tileAppError{
						HTTPCode: http.StatusBadRequest,
						SrcErr:   err,
						Message:  "Invalid JSON payload: " + err.Error(),
					}
				}
			}
		}
	}

	if dbID == "" {
		dbID = strings.TrimSpace(payload.ID)
	}
	if dbID == "" {
		return tileAppError{
			HTTPCode: http.StatusBadRequest,
			SrcErr:   errors.New("db ID parameter is required"),
			Message:  "Database connection identifier is required",
		}
	}

	// 1. Locate existing connection
	var existingStored *db.StoredConnection
	var existingStatic *DatabaseConfig
	originalID := dbID

	if globalConnStore != nil {
		if sc, _ := globalConnStore.Get(dbID); sc != nil {
			existingStored = sc
			originalID = sc.ID
		} else if scs, err := globalConnStore.GetAll(); err == nil {
			for _, sc := range scs {
				if strings.EqualFold(sc.ID, dbID) {
					existingStored = &sc
					originalID = sc.ID
					break
				}
			}
		}
	}

	staticDbConfigsMu.RLock()
	for _, dbc := range staticDbConfigs {
		if strings.EqualFold(dbc.ID, dbID) {
			dbcCopy := dbc
			existingStatic = &dbcCopy
			originalID = dbc.ID
			break
		}
	}
	staticDbConfigsMu.RUnlock()

	// 2. Merge existing properties if omitted in update request
	if existingStored != nil {
		if payload.Type == "" {
			payload.Type = existingStored.Type
		}
		if existingStored.PayloadJSON != "" {
			var prevPayload ConnectionPayload
			if err := json.Unmarshal([]byte(existingStored.PayloadJSON), &prevPayload); err == nil {
				if payload.Password == "" && payload.Pass == "" {
					payload.Password = prevPayload.Password
					payload.Pass = prevPayload.Pass
				}
				if payload.Host == "" && payload.Connection == "" && payload.ConnectionString == "" && payload.URI == "" {
					payload.Host = prevPayload.Host
					if payload.Port == nil {
						payload.Port = prevPayload.Port
					}
					if payload.Database == "" && payload.DBName == "" && payload.DB == "" {
						payload.Database = prevPayload.Database
					}
					if payload.User == "" && payload.Username == "" {
						payload.User = prevPayload.User
					}
					if payload.SSLMode == "" {
						payload.SSLMode = prevPayload.SSLMode
					}
					if payload.AuthSource == "" {
						payload.AuthSource = prevPayload.AuthSource
					}
					if payload.Encrypt == nil {
						payload.Encrypt = prevPayload.Encrypt
					}
					if payload.TrustServerCertificate == nil && payload.TrustServerCert == nil {
						payload.TrustServerCertificate = prevPayload.TrustServerCertificate
					}
				}
			}
		} else if existingStored.ConnectionString != "" {
			h, pt, d, u := extractConnectionDetails(existingStored.ConnectionString, existingStored.Type)
			if payload.Host == "" && payload.Connection == "" && payload.ConnectionString == "" && payload.URI == "" {
				if payload.Host == "" && h != "" {
					payload.Host = h
				}
				if payload.Port == nil && pt > 0 {
					payload.Port = pt
				}
				if payload.Database == "" && d != "" {
					payload.Database = d
				}
				if payload.User == "" && u != "" {
					payload.User = u
				}
			}
		}
	} else if existingStatic != nil {
		if payload.Type == "" {
			payload.Type = existingStatic.Type
		}
		if payload.Connection == "" && payload.ConnectionString == "" && payload.Host == "" {
			payload.Connection = existingStatic.Connection
		}
	}

	if payload.ID == "" {
		payload.ID = originalID
	}

	newID, dbType, connStr, err := resolveConnection(&payload)
	if err != nil {
		return tileAppError{
			HTTPCode: http.StatusBadRequest,
			SrcErr:   err,
			Message:  err.Error(),
		}
	}

	// 3. Test and create adapter
	adapter, err := createDatabaseAdapter(dbType, newID, connStr)
	if err != nil {
		return tileAppError{
			HTTPCode: http.StatusBadRequest,
			SrcErr:   err,
			Message:  fmt.Sprintf("Failed to connect to database '%s': %v", newID, err),
		}
	}

	// 4. If ID changed, clean up old ID
	if !strings.EqualFold(originalID, newID) {
		if globalConnStore != nil {
			_ = globalConnStore.Delete(originalID)
		}
		markConnectionRemoved(originalID)
		_ = unregisterConnection(originalID)
	}

	// 5. Update persistence in SQLite
	if globalConnStore != nil {
		payloadBytes, _ := json.Marshal(payload)
		stored := db.StoredConnection{
			ID:               newID,
			Type:             dbType,
			ConnectionString: connStr,
			PayloadJSON:      string(payloadBytes),
		}
		if saveErr := globalConnStore.Save(stored); saveErr != nil {
			log.Errorf("Failed to update dynamic connection '%s' in SQLite: %v", newID, saveErr)
		} else {
			log.Infof("Successfully updated dynamic connection '%s' in SQLite database", newID)
		}
	}

	if existingStatic != nil {
		staticDbConfigsMu.Lock()
		for i, dbc := range staticDbConfigs {
			if strings.EqualFold(dbc.ID, originalID) {
				staticDbConfigs[i].ID = newID
				staticDbConfigs[i].Type = dbType
				staticDbConfigs[i].Connection = connStr
				break
			}
		}
		staticDbConfigsMu.Unlock()
	}

	// 6. Register updated adapter and load layers
	entries, regErr := registerConnection(newID, adapter)
	if regErr != nil {
		return tileAppError{
			HTTPCode: http.StatusInternalServerError,
			SrcErr:   regErr,
			Message:  fmt.Sprintf("Failed to load layers for '%s': %v", newID, regErr),
		}
	}

	unmarkConnectionRemoved(newID)

	purgeAllTileCaches()

	layerNames := make([]string, 0, len(entries))
	for _, l := range entries {
		layerNames = append(layerNames, l.Key)
	}
	sort.Strings(layerNames)

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]interface{}{
		"status":            "success",
		"message":           fmt.Sprintf("Database '%s' updated successfully with %d spatial layers", newID, len(entries)),
		"id":                newID,
		"old_id":            originalID,
		"type":              adapter.Type(),
		"connection_status": "live",
		"layer_count":       len(entries),
		"layers":            layerNames,
		"layer_items":       entries,
	})
}

func handleConnectionDispatch(w http.ResponseWriter, r *http.Request) error {
	switch r.Method {
	case http.MethodGet:
		return handleGetConnection(w, r)
	case http.MethodPut, http.MethodPatch:
		return handleEditConnection(w, r)
	case http.MethodDelete:
		return handleDeleteConnection(w, r)
	case http.MethodPost:
		p := strings.ToLower(r.URL.Path)
		action := strings.ToLower(r.URL.Query().Get("action"))
		if strings.HasSuffix(p, "/delete") || action == "delete" {
			return handleDeleteConnection(w, r)
		}
		if strings.HasSuffix(p, "/refresh") || action == "refresh" {
			return handleRefreshConnection(w, r)
		}
		return handleEditConnection(w, r)
	case http.MethodOptions:
		w.WriteHeader(http.StatusOK)
		return nil
	default:
		return tileAppError{
			HTTPCode: http.StatusMethodNotAllowed,
			SrcErr:   errors.New("method not allowed"),
			Message:  "Method not allowed",
		}
	}
}

func handleDeleteConnection(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return nil
	}

	dbID := mux.Vars(r)["db"]
	if dbID == "" {
		dbID = mux.Vars(r)["id"]
	}
	if dbID == "" {
		dbID = r.URL.Query().Get("id")
	}
	if dbID == "" {
		dbID = r.URL.Query().Get("db")
	}
	if dbID == "" {
		dbID = r.URL.Query().Get("name")
	}

	if r.Body != nil {
		bodyBytes, _ := io.ReadAll(r.Body)
		if len(bodyBytes) > 0 {
			var req struct {
				ID           string `json:"id"`
				DB           string `json:"db"`
				ConnectionID string `json:"connection_id"`
				Name         string `json:"name"`
			}
			if err := json.Unmarshal(bodyBytes, &req); err == nil {
				if req.ID != "" {
					dbID = req.ID
				} else if req.DB != "" {
					dbID = req.DB
				} else if req.ConnectionID != "" {
					dbID = req.ConnectionID
				} else if req.Name != "" {
					dbID = req.Name
				}
			} else {
				if vals, formErr := url.ParseQuery(string(bodyBytes)); formErr == nil {
					if fID := vals.Get("id"); fID != "" {
						dbID = fID
					} else if fDB := vals.Get("db"); fDB != "" {
						dbID = fDB
					} else if fName := vals.Get("name"); fName != "" {
						dbID = fName
					}
				}
			}
		}
	}

	dbID = strings.TrimSpace(dbID)
	if unescaped, err := url.PathUnescape(dbID); err == nil && unescaped != "" {
		dbID = strings.TrimSpace(unescaped)
	}

	if dbID == "" {
		return tileAppError{
			HTTPCode: http.StatusBadRequest,
			SrcErr:   errors.New("db ID parameter is required"),
			Message:  "Database connection identifier is required",
		}
	}

	targetID := dbID
	markConnectionRemoved(targetID)

	if globalConnStore != nil {
		if sc, _ := globalConnStore.Get(targetID); sc != nil {
			targetID = sc.ID
			markConnectionRemoved(targetID)
		} else if scs, err := globalConnStore.GetAll(); err == nil {
			for _, sc := range scs {
				if strings.EqualFold(sc.ID, targetID) {
					targetID = sc.ID
					markConnectionRemoved(targetID)
					break
				}
			}
		}

		if delErr := globalConnStore.Delete(targetID); delErr != nil {
			log.Errorf("Failed to delete connection '%s' from SQLite: %v", targetID, delErr)
		} else {
			log.Infof("Successfully removed connection '%s' from SQLite database", targetID)
		}
	}

	if err := unregisterConnection(targetID); err != nil {
		log.Errorf("Failed to unregister connection '%s': %v", targetID, err)
	}

	purgeAllTileCaches()

	_ = loadLayers()

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "success",
		"message": fmt.Sprintf("Database '%s' disconnected and removed successfully", targetID),
		"id":      targetID,
	})
}

// isConnectionWorking checks if an adapter responds to ping within timeout.
func isConnectionWorking(ctx context.Context, adapter db.SpatialDatabase) bool {
	if adapter == nil {
		return false
	}
	pingCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	return adapter.Ping(pingCtx) == nil
}

func handleRefreshConnection(w http.ResponseWriter, r *http.Request) error {
	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return nil
	}

	dbID := mux.Vars(r)["db"]
	if dbID == "" {
		dbID = mux.Vars(r)["id"]
	}
	if dbID == "" {
		dbID = r.URL.Query().Get("id")
	}
	if dbID == "" {
		dbID = r.URL.Query().Get("db")
	}
	if dbID == "" {
		dbID = r.URL.Query().Get("name")
	}

	if dbID == "" && r.Body != nil {
		bodyBytes, _ := io.ReadAll(r.Body)
		if len(bodyBytes) > 0 {
			var req struct {
				ID           string `json:"id"`
				DB           string `json:"db"`
				ConnectionID string `json:"connection_id"`
				Name         string `json:"name"`
			}
			if err := json.Unmarshal(bodyBytes, &req); err == nil {
				if req.ID != "" {
					dbID = req.ID
				} else if req.DB != "" {
					dbID = req.DB
				} else if req.ConnectionID != "" {
					dbID = req.ConnectionID
				} else if req.Name != "" {
					dbID = req.Name
				}
			} else if vals, formErr := url.ParseQuery(string(bodyBytes)); formErr == nil {
				if fID := vals.Get("id"); fID != "" {
					dbID = fID
				} else if fDB := vals.Get("db"); fDB != "" {
					dbID = fDB
				} else if fName := vals.Get("name"); fName != "" {
					dbID = fName
				}
			}
		}
	}

	dbID = strings.TrimSpace(dbID)
	if unescaped, err := url.PathUnescape(dbID); err == nil && unescaped != "" {
		dbID = strings.TrimSpace(unescaped)
	}

	if dbID == "" {
		return handleRefreshAllConnections(w, r)
	}

	canonicalID := dbID
	registryMu.RLock()
	adapter, exists := registry[dbID]
	if !exists {
		for k, v := range registry {
			if strings.EqualFold(k, dbID) {
				adapter = v
				exists = true
				canonicalID = k
				break
			}
		}
	}
	registryMu.RUnlock()

	// If not currently in active registry or not working, attempt to reconnect
	if !exists || !isConnectionWorking(r.Context(), adapter) {
		// Check static databases
		staticDbConfigsMu.RLock()
		for _, dbc := range staticDbConfigs {
			if strings.EqualFold(dbc.ID, dbID) {
				canonicalID = dbc.ID
				if newAdapter, err := createDatabaseAdapter(dbc.Type, dbc.ID, dbc.Connection); err == nil {
					registryMu.Lock()
					if old, ok := registry[dbc.ID]; ok && old != newAdapter {
						old.Close()
					}
					registry[dbc.ID] = newAdapter
					registryMu.Unlock()
					adapter = newAdapter
					exists = true
					log.Infof("Reconnected static database during refresh: %s", dbc.ID)
					break
				}
			}
		}
		staticDbConfigsMu.RUnlock()

		// Check dynamic stored databases
		if (!exists || !isConnectionWorking(r.Context(), adapter)) && globalConnStore != nil {
			if sc, err := globalConnStore.Get(dbID); err == nil && sc != nil {
				canonicalID = sc.ID
				if newAdapter, err := createDatabaseAdapter(sc.Type, sc.ID, sc.ConnectionString); err == nil {
					registryMu.Lock()
					if old, ok := registry[sc.ID]; ok && old != newAdapter {
						old.Close()
					}
					registry[sc.ID] = newAdapter
					registryMu.Unlock()
					adapter = newAdapter
					exists = true
					log.Infof("Reconnected stored dynamic database during refresh: %s", sc.ID)
				}
			}
		}
	}

	unmarkConnectionRemoved(canonicalID)

	// If still not available or not working, report as not working
	if !exists || adapter == nil || !isConnectionWorking(r.Context(), adapter) {
		w.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(w).Encode(map[string]interface{}{
			"status":            "warning",
			"connection_status": "not working",
			"message":           fmt.Sprintf("Database connection '%s' is not working (retained in catalog)", canonicalID),
			"id":                canonicalID,
			"layer_count":       0,
			"layers":            []string{},
		})
	}

	// Trigger underlying adapter layer reload / re-inspection
	if err := adapter.RefreshLayers(); err != nil {
		log.Warnf("Adapter RefreshLayers warning for '%s': %v (attempting to reload)", canonicalID, err)
	}

	layers, err := adapter.GetLayers()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(w).Encode(map[string]interface{}{
			"status":            "warning",
			"connection_status": "not working",
			"message":           fmt.Sprintf("Database connection '%s' is reachable but failed to get layers: %v (retained in catalog)", canonicalID, err),
			"id":                canonicalID,
			"layer_count":       0,
			"layers":            []string{},
		})
	}

	// Unregister old layer references for this connection
	globalLayersMutex.Lock()
	for key, entry := range globalLayerEntries {
		if strings.EqualFold(entry.ConnectionID, canonicalID) || strings.HasPrefix(strings.ToLower(key), strings.ToLower(canonicalID)+".") {
			delete(globalLayerEntries, key)
			delete(globalLayers, key)
			delete(globalLayerAdapters, key)
		}
	}
	for key := range globalLayers {
		if strings.HasPrefix(strings.ToLower(key), strings.ToLower(canonicalID)+".") {
			delete(globalLayers, key)
			delete(globalLayerAdapters, key)
		}
	}
	globalLayersMutex.Unlock()

	// Re-register fresh layers
	entries := registerLayersForConnection(canonicalID, adapter, layers)

	// Purge tile cache so updated layers are reflected immediately
	purgeAllTileCaches()

	layerNames := make([]string, 0, len(entries))
	for _, l := range entries {
		layerNames = append(layerNames, l.Key)
	}
	sort.Strings(layerNames)

	log.Infof("Refreshed connection '%s': %d layers active", canonicalID, len(entries))

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]interface{}{
		"status":            "success",
		"connection_status": "live",
		"message":           fmt.Sprintf("Connection '%s' refreshed successfully with %d spatial layers", canonicalID, len(entries)),
		"id":                canonicalID,
		"type":              adapter.Type(),
		"layer_count":       len(entries),
		"layers":            layerNames,
		"layer_items":       entries,
	})
}

func handleRefreshAllConnections(w http.ResponseWriter, r *http.Request) error {
	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return nil
	}

	// If a specific connection ID was passed in query, delegate to handleRefreshConnection
	if checkID := strings.TrimSpace(r.URL.Query().Get("id")); checkID != "" {
		return handleRefreshConnection(w, r)
	}
	if checkDB := strings.TrimSpace(r.URL.Query().Get("db")); checkDB != "" {
		return handleRefreshConnection(w, r)
	}

	// 1. Reconnect static databases
	staticDbConfigsMu.RLock()
	curStatic := make([]DatabaseConfig, len(staticDbConfigs))
	copy(curStatic, staticDbConfigs)
	staticDbConfigsMu.RUnlock()

	for _, dbc := range curStatic {
		if isRemovedConnection(dbc.ID) {
			continue
		}
		registryMu.RLock()
		existingAdapter, exists := registry[dbc.ID]
		registryMu.RUnlock()

		if !exists || !isConnectionWorking(r.Context(), existingAdapter) {
			if dynAdapter, err := createDatabaseAdapter(dbc.Type, dbc.ID, dbc.Connection); err == nil {
				registryMu.Lock()
				if old, ok := registry[dbc.ID]; ok && old != dynAdapter {
					old.Close()
				}
				registry[dbc.ID] = dynAdapter
				registryMu.Unlock()
				log.Infof("Reconnected static database during refresh all: %s", dbc.ID)
			}
		}
	}

	// 2. Reconnect stored dynamic connections from SQLite
	if globalConnStore != nil {
		if storedConns, err := globalConnStore.GetAll(); err == nil {
			for _, sc := range storedConns {
				if isRemovedConnection(sc.ID) {
					continue
				}
				registryMu.RLock()
				existingAdapter, exists := registry[sc.ID]
				registryMu.RUnlock()

				if !exists || !isConnectionWorking(r.Context(), existingAdapter) {
					if dynAdapter, err := createDatabaseAdapter(sc.Type, sc.ID, sc.ConnectionString); err == nil {
						registryMu.Lock()
						if old, ok := registry[sc.ID]; ok && old != dynAdapter {
							old.Close()
						}
						registry[sc.ID] = dynAdapter
						registryMu.Unlock()
						log.Infof("Reconnected stored dynamic database during refresh all: %s", sc.ID)
					}
				}
			}
		}
	}

	// 3. Refresh layers across all adapters
	registryMu.RLock()
	conns := make(map[string]db.SpatialDatabase, len(registry))
	for k, v := range registry {
		conns[k] = v
	}
	registryMu.RUnlock()

	liveCount := 0
	notWorkingCount := 0
	for id, ad := range conns {
		if isConnectionWorking(r.Context(), ad) {
			liveCount++
			if err := ad.RefreshLayers(); err != nil {
				log.Warnf("RefreshLayers warning for '%s': %v", id, err)
			}
		} else {
			notWorkingCount++
		}
	}

	// 4. Reload layers into global registry
	if err := loadLayers(); err != nil {
		log.Warnf("Failed to reload layers during refresh all: %v", err)
	}

	// 5. Purge cache
	purgeAllTileCaches()

	globalLayersMutex.Lock()
	totalLayers := len(globalLayerEntries)
	globalLayersMutex.Unlock()

	log.Infof("Refreshed all connections: %d live databases, %d not working, %d total layers", liveCount, notWorkingCount, totalLayers)

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]interface{}{
		"status":            "success",
		"message":           fmt.Sprintf("Checked all connections: %d live, %d not working, %d spatial layers active", liveCount, notWorkingCount, totalLayers),
		"connection_count":  len(conns),
		"live_count":        liveCount,
		"not_working_count": notWorkingCount,
		"layer_count":       totalLayers,
	})
}

type ConnectionInfo struct {
	ID               string   `json:"id"`
	Type             string   `json:"type"`
	Status           string   `json:"status"` // "live" or "not working"
	Source           string   `json:"source,omitempty"`
	ConnectionString string   `json:"connection_string,omitempty"`
	Host             string   `json:"host,omitempty"`
	Port             int      `json:"port,omitempty"`
	Database         string   `json:"database,omitempty"`
	User             string   `json:"user,omitempty"`
	LayerCount       int      `json:"layer_count"`
	Layers           []string `json:"layers"`
	Error            string   `json:"error,omitempty"`
	CreatedAt        string   `json:"created_at,omitempty"`
	UpdatedAt        string   `json:"updated_at,omitempty"`
}

func enrichConnectionInfo(info *ConnectionInfo, connStr, payloadJSON string, createdAt, updatedAt time.Time) {
	if connStr != "" {
		info.ConnectionString = maskConnectionString(connStr)
	}
	if !createdAt.IsZero() {
		info.CreatedAt = createdAt.Format(time.RFC3339)
	}
	if !updatedAt.IsZero() {
		info.UpdatedAt = updatedAt.Format(time.RFC3339)
	}
	if payloadJSON != "" {
		var p ConnectionPayload
		if err := json.Unmarshal([]byte(payloadJSON), &p); err == nil {
			if p.Host != "" {
				info.Host = p.Host
			}
			info.Port = parsePort(p.Port, 0)
			if p.Database != "" {
				info.Database = p.Database
			} else if p.DBName != "" {
				info.Database = p.DBName
			} else if p.DB != "" {
				info.Database = p.DB
			}
			if p.User != "" {
				info.User = p.User
			} else if p.Username != "" {
				info.User = p.Username
			}
		}
	}
	// Fallback to extract from connection string if details are missing
	if (info.Host == "" || info.Database == "" || info.User == "" || info.Port == 0) && connStr != "" {
		h, pt, d, u := extractConnectionDetails(connStr, info.Type)
		if info.Host == "" && h != "" {
			info.Host = h
		}
		if info.Port == 0 && pt > 0 {
			info.Port = pt
		}
		if info.Database == "" && d != "" {
			info.Database = d
		}
		if info.User == "" && u != "" {
			info.User = u
		}
	}
}

func handleListConnections(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	// If caller queried for a single connection ID via query param, delegate to handleGetConnection
	if qID := strings.TrimSpace(r.URL.Query().Get("id")); qID != "" {
		return handleGetConnection(w, r)
	}
	if qDB := strings.TrimSpace(r.URL.Query().Get("db")); qDB != "" {
		return handleGetConnection(w, r)
	}

	// 1. Attempt to connect/reconnect any static databases that are not currently in registry
	staticDbConfigsMu.RLock()
	curStatic := make([]DatabaseConfig, len(staticDbConfigs))
	copy(curStatic, staticDbConfigs)
	staticDbConfigsMu.RUnlock()

	for _, dbc := range curStatic {
		if isRemovedConnection(dbc.ID) {
			continue
		}
		registryMu.RLock()
		existingAdapter, exists := registry[dbc.ID]
		registryMu.RUnlock()

		if !exists || !isConnectionWorking(r.Context(), existingAdapter) {
			if newAdapter, err := createDatabaseAdapter(dbc.Type, dbc.ID, dbc.Connection); err == nil {
				registryMu.Lock()
				if old, ok := registry[dbc.ID]; ok && old != newAdapter {
					old.Close()
				}
				registry[dbc.ID] = newAdapter
				registryMu.Unlock()
				log.Infof("Connected/Reconnected static database: %s", dbc.ID)
			}
		}
	}

	// 2. Attempt to connect/reconnect any stored dynamic databases from SQLite
	if globalConnStore != nil {
		if storedConns, err := globalConnStore.GetAll(); err == nil {
			for _, sc := range storedConns {
				if isRemovedConnection(sc.ID) {
					continue
				}
				registryMu.RLock()
				existingAdapter, exists := registry[sc.ID]
				registryMu.RUnlock()

				if !exists || !isConnectionWorking(r.Context(), existingAdapter) {
					if dynAdapter, err := createDatabaseAdapter(sc.Type, sc.ID, sc.ConnectionString); err == nil {
						registryMu.Lock()
						if old, ok := registry[sc.ID]; ok && old != dynAdapter {
							old.Close()
						}
						registry[sc.ID] = dynAdapter
						registryMu.Unlock()
						log.Infof("Connected/Reconnected stored dynamic database: %s", sc.ID)
					}
				}
			}
		}
	}

	// 3. Refresh layers across working connections
	if err := loadLayers(); err != nil {
		log.Warnf("Failed to refresh layers in handleListConnections: %v", err)
	}

	registryMu.RLock()
	defer registryMu.RUnlock()

	// 4. Build layer map for connection IDs
	globalLayersMutex.Lock()
	layerMap := make(map[string][]string)
	for _, entry := range globalLayerEntries {
		cid := strings.TrimSpace(entry.ConnectionID)
		if cid == "" {
			parts := strings.Split(entry.Key, ".")
			if len(parts) > 0 {
				cid = parts[0]
			}
		}
		if cid != "" {
			layerMap[cid] = append(layerMap[cid], entry.Key)
		}
	}
	globalLayersMutex.Unlock()

	var conns []ConnectionInfo
	seen := make(map[string]bool)

	// 5. Check all active registered databases
	for id, dbAdapter := range registry {
		if isRemovedConnection(id) {
			continue
		}
		cleanID := strings.ToLower(strings.TrimSpace(id))
		seen[cleanID] = true

		var layers []string
		for cid, list := range layerMap {
			if strings.EqualFold(cid, id) {
				layers = append(layers, list...)
			}
		}
		if layers == nil {
			layers = []string{}
		}
		sort.Strings(layers)

		source := "config"
		var storedConn *db.StoredConnection
		if globalConnStore != nil {
			if sc, _ := globalConnStore.Get(id); sc != nil {
				source = "dynamic"
				storedConn = sc
			}
		}

		var staticDbc *DatabaseConfig
		for _, dbc := range curStatic {
			if strings.EqualFold(dbc.ID, id) {
				staticDbc = &dbc
				break
			}
		}

		status := "not working"
		if isConnectionWorking(r.Context(), dbAdapter) {
			status = "live"
		}

		ci := ConnectionInfo{
			ID:         id,
			Type:       dbAdapter.Type(),
			Status:     status,
			Source:     source,
			LayerCount: len(layers),
			Layers:     layers,
		}
		if storedConn != nil {
			enrichConnectionInfo(&ci, storedConn.ConnectionString, storedConn.PayloadJSON, storedConn.CreatedAt, storedConn.UpdatedAt)
		} else if staticDbc != nil {
			enrichConnectionInfo(&ci, staticDbc.Connection, "", time.Time{}, time.Time{})
		}
		conns = append(conns, ci)
	}

	// 6. Include any static database configs that are not working (DO NOT REMOVE THEM)
	for _, dbc := range curStatic {
		if isRemovedConnection(dbc.ID) {
			continue
		}
		cleanID := strings.ToLower(strings.TrimSpace(dbc.ID))
		if seen[cleanID] {
			continue
		}
		seen[cleanID] = true

		var layers []string
		for cid, list := range layerMap {
			if strings.EqualFold(cid, dbc.ID) {
				layers = append(layers, list...)
			}
		}
		if layers == nil {
			layers = []string{}
		}
		ci := ConnectionInfo{
			ID:         dbc.ID,
			Type:       dbc.Type,
			Status:     "not working",
			Source:     "config",
			LayerCount: len(layers),
			Layers:     layers,
		}
		enrichConnectionInfo(&ci, dbc.Connection, "", time.Time{}, time.Time{})
		conns = append(conns, ci)
	}

	// 7. Include any dynamic database configs that are not working (DO NOT REMOVE THEM)
	if globalConnStore != nil {
		if storedConns, err := globalConnStore.GetAll(); err == nil {
			for _, sc := range storedConns {
				if isRemovedConnection(sc.ID) {
					continue
				}
				cleanID := strings.ToLower(strings.TrimSpace(sc.ID))
				if seen[cleanID] {
					continue
				}
				seen[cleanID] = true

				var layers []string
				for cid, list := range layerMap {
					if strings.EqualFold(cid, sc.ID) {
						layers = append(layers, list...)
					}
				}
				if layers == nil {
					layers = []string{}
				}
				ci := ConnectionInfo{
					ID:         sc.ID,
					Type:       sc.Type,
					Status:     "not working",
					Source:     "dynamic",
					LayerCount: len(layers),
					Layers:     layers,
				}
				enrichConnectionInfo(&ci, sc.ConnectionString, sc.PayloadJSON, sc.CreatedAt, sc.UpdatedAt)
				conns = append(conns, ci)
			}
		}
	}

	// Optional filtering by type, status, source, or search keyword
	reqType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	reqStatus := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	reqSource := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("source")))
	search := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("search")))
	if search == "" {
		search = strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	}

	if reqType != "" || reqStatus != "" || reqSource != "" || search != "" {
		var filtered []ConnectionInfo
		for _, ci := range conns {
			if reqType != "" && !strings.EqualFold(ci.Type, reqType) {
				continue
			}
			if reqStatus != "" && !strings.EqualFold(ci.Status, reqStatus) {
				continue
			}
			if reqSource != "" && !strings.EqualFold(ci.Source, reqSource) {
				continue
			}
			if search != "" {
				sFound := strings.Contains(strings.ToLower(ci.ID), search) ||
					strings.Contains(strings.ToLower(ci.Database), search) ||
					strings.Contains(strings.ToLower(ci.Host), search) ||
					strings.Contains(strings.ToLower(ci.Type), search)
				if !sFound {
					continue
				}
			}
			filtered = append(filtered, ci)
		}
		conns = filtered
	}

	if conns == nil {
		conns = []ConnectionInfo{}
	}
	sort.Slice(conns, func(i, j int) bool {
		return conns[i].ID < conns[j].ID
	})

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(conns)
}

func handleServerStats(w http.ResponseWriter, r *http.Request) error {
	totalReqs := atomic.LoadUint64(&statsTotalRequests)
	cacheHits := atomic.LoadUint64(&statsCacheHits)
	totalDur := atomic.LoadUint64(&statsDurationTotalMs)

	var hitRate float64
	if totalReqs > 0 {
		hitRate = (float64(cacheHits) / float64(totalReqs)) * 100.0
	}
	var avgResponseMs float64
	if totalReqs > 0 {
		avgResponseMs = float64(totalDur) / float64(totalReqs)
	}

	registryMu.RLock()
	connCount := len(registry)
	registryMu.RUnlock()

	globalLayersMutex.Lock()
	layerCount := len(globalLayers)
	globalLayersMutex.Unlock()

	statsRecentMu.RLock()
	recent := make([]RecentTileRequest, len(statsRecentRequests))
	copy(recent, statsRecentRequests)
	statsRecentMu.RUnlock()

	cacheSize := 0
	if globalTileCache != nil {
		cacheSize = globalTileCache.Size()
	}

	res := map[string]interface{}{
		"connections":      connCount,
		"layers":           layerCount,
		"total_requests":   totalReqs,
		"cache_hits":       cacheHits,
		"cache_hit_rate":   math.Round(hitRate*10) / 10,
		"avg_response_ms":  math.Round(avgResponseMs*10) / 10,
		"recent_requests":  recent,
		"cache_size_items": cacheSize,
		"cache_max_items":  10000,
		"cache_ttl":        getIntConfig("CacheTTL"),
		"status":           "Running",
		"version":          programVersion,
	}

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(res)
}

func handlePurgeCache(w http.ResponseWriter, r *http.Request) error {
	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	purgeAllTileCaches()
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "success",
		"message": "Tile cache purged successfully",
	})
}

type ServerSettingsPayload struct {
	TileSize       int    `json:"tile_size"`
	Buffer         int    `json:"buffer"`
	MaxFeatures    int    `json:"max_features"`
	MaxVertices    int    `json:"max_vertices"`
	Simplification string `json:"simplification"`
	CacheEnable    bool   `json:"cache_enable"`
	CacheTTL       int    `json:"cache_ttl"`
	GzipEnable     bool   `json:"gzip_enable"`
	ApiKey         string `json:"api_key,omitempty"`
}

func applySettingsMap(settings map[string]string) {
	if val, ok := settings["tile_size"]; ok {
		if n, err := strconv.Atoi(val); err == nil && n > 0 {
			viper.Set("Server.DefaultResolution", n)
		}
	}
	if val, ok := settings["buffer"]; ok {
		if n, err := strconv.Atoi(val); err == nil && n >= 0 {
			viper.Set("Server.DefaultBuffer", n)
		}
	}
	if val, ok := settings["max_features"]; ok {
		if n, err := strconv.Atoi(val); err == nil && n > 0 {
			viper.Set("Server.MaxFeaturesPerTile", n)
		}
	}
	if val, ok := settings["max_vertices"]; ok {
		if n, err := strconv.Atoi(val); err == nil && n > 0 {
			viper.Set("Server.MaxVertices", n)
		}
	}
	if val, ok := settings["simplification"]; ok && val != "" {
		viper.Set("Server.Simplification", val)
	}
	if val, ok := settings["cache_enable"]; ok {
		viper.Set("Server.EnableCache", val == "true" || val == "1")
	}
	if val, ok := settings["cache_ttl"]; ok {
		if n, err := strconv.Atoi(val); err == nil && n > 0 {
			viper.Set("Server.CacheTTL", n)
			if globalTileCache != nil {
				globalTileCache.SetTTL(n)
			}
		}
	}
	if val, ok := settings["gzip_enable"]; ok {
		viper.Set("Server.EnableGzip", val == "true" || val == "1")
	}
	if val, ok := settings["api_key"]; ok && val != "" {
		// Only apply api_key from SQLite if API_KEY was NOT set via .env / environment
		envKey := strings.TrimSpace(os.Getenv("API_KEY"))
		if envKey == "" {
			authMu.Lock()
			authApiKey = strings.TrimSpace(val)
			authMu.Unlock()
		}
	}
}

func handleGetSettings(w http.ResponseWriter, r *http.Request) error {
	res := ServerSettingsPayload{
		TileSize:       getIntConfig("DefaultResolution"),
		Buffer:         getIntConfig("DefaultBuffer"),
		MaxFeatures:    getIntConfig("MaxFeaturesPerTile"),
		MaxVertices:    getIntConfig("MaxVertices"),
		Simplification: getStringConfig("Simplification"),
		CacheEnable:    getBoolConfig("EnableCache"),
		CacheTTL:       getIntConfig("CacheTTL"),
		GzipEnable:     getBoolConfig("EnableGzip"),
		ApiKey:         getApiKey(),
	}
	if res.TileSize <= 0 {
		res.TileSize = 4096
	}
	if res.MaxVertices <= 0 {
		res.MaxVertices = 500000
	}
	if res.Simplification == "" {
		res.Simplification = "adaptive"
	}
	if res.CacheTTL <= 0 {
		res.CacheTTL = 3600
	}

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]interface{}{
		"status":   "success",
		"settings": res,
	})
}

func handleSaveSettings(w http.ResponseWriter, r *http.Request) error {
	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return nil
	}

	var payload ServerSettingsPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		return tileAppError{
			HTTPCode: http.StatusBadRequest,
			SrcErr:   err,
			Message:  "Invalid JSON payload for settings",
		}
	}

	// Validate bounds and supply defaults
	if payload.TileSize <= 0 {
		payload.TileSize = 4096
	}
	if payload.Buffer < 0 {
		payload.Buffer = 64
	}
	if payload.MaxFeatures <= 0 {
		payload.MaxFeatures = 10000
	}
	if payload.MaxVertices <= 0 {
		payload.MaxVertices = 500000
	}
	if payload.Simplification == "" {
		payload.Simplification = "adaptive"
	}
	if payload.CacheTTL <= 0 {
		payload.CacheTTL = 3600
	}

	// Apply to viper in memory immediately
	viper.Set("Server.DefaultResolution", payload.TileSize)
	viper.Set("Server.DefaultBuffer", payload.Buffer)
	viper.Set("Server.MaxFeaturesPerTile", payload.MaxFeatures)
	viper.Set("Server.MaxVertices", payload.MaxVertices)
	viper.Set("Server.Simplification", payload.Simplification)
	viper.Set("Server.EnableCache", payload.CacheEnable)
	viper.Set("Server.CacheTTL", payload.CacheTTL)
	viper.Set("Server.EnableGzip", payload.GzipEnable)

	// Update API key if provided
	payloadApiKey := strings.TrimSpace(payload.ApiKey)
	if payloadApiKey != "" && payloadApiKey != getApiKey() {
		if err := setApiKey(payloadApiKey); err != nil {
			log.Errorf("Failed to update API key: %v", err)
		} else {
			log.Infof("Updated application API key from Settings to: %s", payloadApiKey)
		}
	}
	payload.ApiKey = getApiKey()

	// Update cookie in response for authenticated UI session
	http.SetCookie(w, &http.Cookie{
		Name:     "dbtile_api_key",
		Value:    payload.ApiKey,
		Path:     "/",
		HttpOnly: false,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   86400,
	})

	// Update tile cache configuration & purge cache so stale tiles with old settings don't persist
	if globalTileCache != nil {
		globalTileCache.SetTTL(payload.CacheTTL)
		globalTileCache.Purge()
	}

	// Persist to SQLite
	if globalConnStore != nil {
		settingsMap := map[string]string{
			"tile_size":      strconv.Itoa(payload.TileSize),
			"buffer":         strconv.Itoa(payload.Buffer),
			"max_features":   strconv.Itoa(payload.MaxFeatures),
			"max_vertices":   strconv.Itoa(payload.MaxVertices),
			"simplification": payload.Simplification,
			"cache_enable":   strconv.FormatBool(payload.CacheEnable),
			"cache_ttl":      strconv.Itoa(payload.CacheTTL),
			"gzip_enable":    strconv.FormatBool(payload.GzipEnable),
			"api_key":        payload.ApiKey,
		}
		if err := globalConnStore.SaveSettings(settingsMap); err != nil {
			log.Errorf("Failed to persist settings to SQLite: %v", err)
		} else {
			log.Infof("Saved updated settings to SQLite database")
		}
	}

	log.Infof("Applied settings: TileSize=%d Buffer=%d MaxFeatures=%d Simplification=%s Cache=%v TTL=%ds Gzip=%v ApiKey=%s",
		payload.TileSize, payload.Buffer, payload.MaxFeatures, payload.Simplification, payload.CacheEnable, payload.CacheTTL, payload.GzipEnable, payload.ApiKey)

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]interface{}{
		"status":   "success",
		"message":  "Settings saved and applied successfully across all database layers",
		"settings": payload,
	})
}

// -----------------------------------------------------------------------------
// OGC API - Records Implementations (Part 1: Core compliant)
// -----------------------------------------------------------------------------

type OGCLink struct {
	Rel   string `json:"rel"`
	Type  string `json:"type,omitempty"`
	Href  string `json:"href"`
	Title string `json:"title,omitempty"`
}

type OGCLandingPage struct {
	Title       string    `json:"title"`
	Description string    `json:"description"`
	Links       []OGCLink `json:"links"`
}

type OGCConformance struct {
	ConformsTo []string `json:"conformsTo"`
}

type OGCExtentSpatial struct {
	Bbox [][]float64 `json:"bbox"`
	CRS  string      `json:"crs,omitempty"`
}

type OGCExtent struct {
	Spatial  *OGCExtentSpatial `json:"spatial,omitempty"`
	Temporal interface{}       `json:"temporal,omitempty"`
}

type OGCCollection struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	ItemType    string    `json:"itemType"`
	CRS         []string  `json:"crs"`
	Extent      OGCExtent `json:"extent"`
	ItemCount   int       `json:"itemCount"`
	Links       []OGCLink `json:"links"`
}

type OGCCollectionsResponse struct {
	Links       []OGCLink       `json:"links"`
	Collections []OGCCollection `json:"collections"`
}

type OGCGeometry struct {
	Type        string        `json:"type"`
	Coordinates [][][]float64 `json:"coordinates"`
}

type OGCRecordField struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

type OGCRecordProperties struct {
	ID           string           `json:"id"`
	Title        string           `json:"title"`
	Description  string           `json:"description"`
	Type         string           `json:"type"`
	RecordType   string           `json:"recordType"`
	ItemType     string           `json:"itemType"`
	Database     string           `json:"database"`
	DatabaseName string           `json:"database_name,omitempty"`
	DBName       string           `json:"db_name,omitempty"`
	DB           string           `json:"db,omitempty"`
	Schema       string           `json:"schema"`
	Table        string           `json:"table"`
	SourceLayer  string           `json:"source_layer"`
	GeometryType string           `json:"geometry_type"`
	SRID         int              `json:"srid"`
	MinZoom      int              `json:"minzoom"`
	MaxZoom      int              `json:"maxzoom"`
	Bounds       []float64        `json:"bounds,omitempty"`
	Fields       []OGCRecordField `json:"fields,omitempty"`
	Formats      []string         `json:"formats"`
	Keywords     []string         `json:"keywords"`
	Created      string           `json:"created,omitempty"`
	Updated      string           `json:"updated,omitempty"`
}

type OGCDatabaseItem struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Type        string            `json:"type"`
	Status      string            `json:"status"`
	Source      string            `json:"source"`
	Title       string            `json:"title"`
	Description string            `json:"description"`
	ItemType    string            `json:"itemType"`
	CRS         []string          `json:"crs,omitempty"`
	Extent      OGCExtent         `json:"extent"`
	ItemCount   int               `json:"itemCount"`
	LayerCount  int               `json:"layerCount"`
	Links       []OGCLink         `json:"links"`
}

type OGCDatabasesResponse struct {
	Links       []OGCLink         `json:"links"`
	Databases   []OGCDatabaseItem `json:"databases"`
	Collections []OGCCollection   `json:"collections"`
	Total       int               `json:"total"`
}

type OGCRecordFeature struct {
	Type       string              `json:"type"`
	ID         string              `json:"id"`
	Geometry   *OGCGeometry        `json:"geometry"`
	Properties OGCRecordProperties `json:"properties"`
	Links      []OGCLink           `json:"links"`
	ItemType   string              `json:"itemType,omitempty"`
	CRS        []string            `json:"crs,omitempty"`
	Extent     *OGCExtent          `json:"extent,omitempty"`
}

type OGCRecordsResponse struct {
	Type           string             `json:"type"`
	Features       []OGCRecordFeature `json:"features"`
	NumberMatched  int                `json:"numberMatched"`
	NumberReturned int                `json:"numberReturned"`
	TimeStamp      string             `json:"timeStamp"`
	Links          []OGCLink          `json:"links"`
}

func boundsIntersect(b1 []float64, b2 []float64) bool {
	if len(b1) != 4 || len(b2) != 4 {
		return true
	}
	if b1[2] < b2[0] || b1[0] > b2[2] || b1[3] < b2[1] || b1[1] > b2[3] {
		return false
	}
	return true
}

func boundsToPolygon(bounds []float64) *OGCGeometry {
	if len(bounds) != 4 {
		return nil
	}
	w, s, e, n := bounds[0], bounds[1], bounds[2], bounds[3]
	if w < -180 || w > 180 || e < -180 || e > 180 || s < -90 || s > 90 || n < -90 || n > 90 {
		return &OGCGeometry{
			Type: "Polygon",
			Coordinates: [][][]float64{
				{
					{-180, -90},
					{180, -90},
					{180, 90},
					{-180, 90},
					{-180, -90},
				},
			},
		}
	}
	return &OGCGeometry{
		Type: "Polygon",
		Coordinates: [][][]float64{
			{
				{w, s},
				{e, s},
				{e, n},
				{w, n},
				{w, s},
			},
		},
	}
}

func buildOGCRecordFeature(r *http.Request, layerKey string, lyr db.Layer, entry *LayerEntry, collectionID string) OGCRecordFeature {
	urlBase := serverURLBase(r)
	var connID, schema, table, srcLayer, geomType string
	var bounds []float64
	minz, maxz := 0, 22
	srid := 4326

	if entry != nil {
		connID = entry.ConnectionID
		schema = entry.Schema
		table = entry.Table
		srcLayer = entry.SourceLayer
		geomType = entry.GeometryType
		bounds = entry.Bounds
		minz = entry.MinZoom
		maxz = entry.MaxZoom
	}
	if lyr != nil {
		if schema == "" {
			schema = lyr.GetSchema()
		}
		if table == "" {
			table = lyr.GetTable()
		}
		if geomType == "" {
			geomType = lyr.GetGeometryType()
		}
		if srid == 0 || srid == 4326 {
			srid = lyr.GetSRID()
			if srid == 0 {
				srid = 4326
			}
		}
		if len(bounds) == 0 {
			if b, err := lyr.GetBounds(); err == nil {
				bounds = CalculateWGS84Bounds(b)
			}
		}
	}
	if connID == "" {
		parts := strings.Split(layerKey, ".")
		if len(parts) > 1 {
			connID = parts[0]
		}
	}
	if connID == "" {
		connID = "default"
	}
	if schema == "" {
		schema = "public"
	}
	if table == "" {
		table = layerKey
	}
	if srcLayer == "" {
		srcLayer = table
	}
	if geomType == "" {
		geomType = "Geometry"
	}
	if len(bounds) == 0 {
		bounds = []float64{-180, -90, 180, 90}
	}

	fullID := fmt.Sprintf("%s.%s.%s", connID, schema, table)

	var fields []OGCRecordField
	if lyr != nil {
		tmpMap := make(map[int]OGCRecordField)
		var tmpKeys []int
		for _, v := range lyr.GetProperties() {
			f := OGCRecordField{
				Name:        v.Name,
				Type:        v.Type,
				Description: v.Description,
			}
			tmpMap[v.Order] = f
			tmpKeys = append(tmpKeys, v.Order)
		}
		sort.Ints(tmpKeys)
		for _, k := range tmpKeys {
			fields = append(fields, tmpMap[k])
		}
	}

	title := table
	if title == "" {
		title = fullID
	}
	desc := ""
	if lyr != nil {
		desc = lyr.GetDescription()
	}
	if desc == "" {
		desc = fmt.Sprintf("Spatial vector layer %s in schema %s from database %s", table, schema, connID)
	}

	colTableHref := fmt.Sprintf("%s/ogc/collections/%s", urlBase, url.PathEscape(fullID))
	colTableItemsHref := fmt.Sprintf("%s/ogc/collections/%s/items", urlBase, url.PathEscape(fullID))
	tileHref := fmt.Sprintf("%s/tiles/%s/{z}/{x}/{y}.pbf", urlBase, url.PathEscape(fullID))
	detailHref := fmt.Sprintf("%s/%s.json", urlBase, url.PathEscape(fullID))
	previewHref := fmt.Sprintf("%s/%s.html", urlBase, url.PathEscape(fullID))

	props := OGCRecordProperties{
		ID:           fullID,
		Title:        title,
		Description:  desc,
		Type:         "record",
		RecordType:   "dataset",
		ItemType:     "dataset",
		Database:     connID,
		DatabaseName: connID,
		DBName:       connID,
		DB:           connID,
		Schema:       schema,
		Table:        table,
		SourceLayer:  srcLayer,
		GeometryType: geomType,
		SRID:         srid,
		MinZoom:      minz,
		MaxZoom:      maxz,
		Bounds:       bounds,
		Fields:       fields,
		Formats: []string{
			"application/vnd.mapbox-vector-tile",
			"application/geo+json",
			"application/json",
		},
		Keywords: []string{
			"spatial",
			"vector-tile",
			"mvt",
			connID,
			geomType,
		},
		Created: time.Now().UTC().Format(time.RFC3339),
		Updated: time.Now().UTC().Format(time.RFC3339),
	}

	links := []OGCLink{
		{Rel: "self", Type: "application/geo+json", Href: colTableHref, Title: fmt.Sprintf("Table Record %s", fullID)},
		{Rel: "items", Type: "application/geo+json", Href: colTableItemsHref, Title: fmt.Sprintf("Features of %s (GeoJSON)", fullID)},
		{Rel: "features", Type: "application/geo+json", Href: colTableItemsHref, Title: fmt.Sprintf("Features of %s (GeoJSON)", fullID)},
		{Rel: "alternate", Type: "application/json", Href: detailHref, Title: "Native Layer Metadata"},
		{Rel: "item", Type: "application/vnd.mapbox-vector-tile", Href: tileHref, Title: "MVT Vector Tile URL Template"},
		{Rel: "preview", Type: "text/html", Href: previewHref, Title: "Interactive Map Preview"},
	}

	var extent *OGCExtent
	if len(bounds) == 4 {
		extent = &OGCExtent{
			Spatial: &OGCExtentSpatial{
				Bbox: [][]float64{bounds},
				CRS:  "http://www.opengis.net/def/crs/OGC/1.3/CRS84",
			},
		}
	}

	return OGCRecordFeature{
		Type:       "Feature",
		ID:         fullID,
		Geometry:   boundsToPolygon(bounds),
		Properties: props,
		Links:      links,
		ItemType:   "feature",
		CRS:        []string{"http://www.opengis.net/def/crs/OGC/1.3/CRS84", "http://www.opengis.net/def/crs/EPSG/0/4326"},
		Extent:     extent,
	}
}

func handleOGCLandingPage(w http.ResponseWriter, r *http.Request) error {
	urlBase := serverURLBase(r)
	landing := OGCLandingPage{
		Title:       "dbtile_serve OGC API - Records",
		Description: "OGC API - Records catalog service exposing spatial vector layers across PostgreSQL, MySQL, SQL Server, and MongoDB.",
		Links: []OGCLink{
			{Rel: "self", Type: "application/json", Href: fmt.Sprintf("%s/ogc", urlBase), Title: "This document (OGC API - Records Landing Page)"},
			{Rel: "service-desc", Type: "application/vnd.oai.openapi+json;version=3.0", Href: fmt.Sprintf("%s/ogc/api", urlBase), Title: "OpenAPI 3.0 Service Definition"},
			{Rel: "conformance", Type: "application/json", Href: fmt.Sprintf("%s/ogc/conformance", urlBase), Title: "OGC API - Records Conformance Classes"},
			{Rel: "data", Type: "application/geo+json", Href: fmt.Sprintf("%s/ogc/collections", urlBase), Title: "All Tables Combined / Collections (GeoJSON)"},
			{Rel: "databases", Type: "application/json", Href: fmt.Sprintf("%s/ogc/databases", urlBase), Title: "All Databases Metadata"},
			{Rel: "records", Type: "application/geo+json", Href: fmt.Sprintf("%s/ogc/records", urlBase), Title: "Top-Level Records Endpoint (GeoJSON)"},
		},
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	return json.NewEncoder(w).Encode(landing)
}

func handleOGCConformance(w http.ResponseWriter, r *http.Request) error {
	conf := OGCConformance{
		ConformsTo: []string{
			"http://www.opengis.net/spec/ogcapi-records-1/1.0/conf/core",
			"http://www.opengis.net/spec/ogcapi-records-1/1.0/conf/json",
			"http://www.opengis.net/spec/ogcapi-records-1/1.0/conf/html",
			"http://www.opengis.net/spec/ogcapi-records-1/1.0/conf/sorting",
			"http://www.opengis.net/spec/ogcapi-records-1/1.0/conf/simple-query",
			"http://www.opengis.net/spec/ogcapi-common-1/1.0/conf/core",
			"http://www.opengis.net/spec/ogcapi-common-2/1.0/conf/collections",
		},
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	return json.NewEncoder(w).Encode(conf)
}

func handleOGCOpenAPI(w http.ResponseWriter, r *http.Request) error {
	urlBase := serverURLBase(r)
	doc := map[string]interface{}{
		"openapi": "3.0.3",
		"info": map[string]interface{}{
			"title":       "dbtile_serve OGC API - Records",
			"description": "Standard OGC API - Records service providing discovery, metadata cataloging, and spatial filtering of vector tile layers across PostgreSQL, MySQL, SQL Server, and MongoDB.",
			"version":     programVersion,
		},
		"servers": []map[string]interface{}{
			{"url": urlBase, "description": "dbtile_serve instance"},
		},
		"paths": map[string]interface{}{
			"/ogc": map[string]interface{}{
				"get": map[string]interface{}{
					"summary":     "OGC API - Records Landing Page",
					"description": "Top-level entry point and navigational links for OGC API - Records.",
					"responses": map[string]interface{}{
						"200": map[string]interface{}{"description": "Landing Page JSON"},
					},
				},
			},
			"/ogc/conformance": map[string]interface{}{
				"get": map[string]interface{}{
					"summary":     "Conformance Declaration",
					"description": "Declares the OGC API conformance classes supported by this service.",
					"responses": map[string]interface{}{
						"200": map[string]interface{}{"description": "Conformance list"},
					},
				},
			},
			"/ogc/collections": map[string]interface{}{
				"get": map[string]interface{}{
					"summary":     "List Record Collections",
					"description": "Lists all available record collections/catalogs (master catalog and database-level collections).",
					"responses": map[string]interface{}{
						"200": map[string]interface{}{"description": "Collections JSON"},
					},
				},
			},
			"/ogc/collections/{collectionId}": map[string]interface{}{
				"get": map[string]interface{}{
					"summary":     "Get Collection Metadata",
					"description": "Returns metadata for a specific record collection.",
					"parameters": []map[string]interface{}{
						{"name": "collectionId", "in": "path", "required": true, "schema": map[string]string{"type": "string"}},
					},
					"responses": map[string]interface{}{
						"200": map[string]interface{}{"description": "Collection details"},
						"404": map[string]interface{}{"description": "Collection not found"},
					},
				},
			},
			"/ogc/collections/{collectionId}/queryables": map[string]interface{}{
				"get": map[string]interface{}{
					"summary":     "Get Collection Queryables",
					"description": "JSON Schema defining queryable filter fields for the collection.",
					"parameters": []map[string]interface{}{
						{"name": "collectionId", "in": "path", "required": true, "schema": map[string]string{"type": "string"}},
					},
					"responses": map[string]interface{}{
						"200": map[string]interface{}{"description": "JSON Schema of queryables"},
					},
				},
			},
			"/ogc/collections/{collectionId}/items": map[string]interface{}{
				"get": map[string]interface{}{
					"summary":     "Search and Access Records",
					"description": "Queries records in GeoJSON format with support for pagination (limit, offset), spatial filtering (bbox), free-text search (q), and geometry type.",
					"parameters": []map[string]interface{}{
						{"name": "collectionId", "in": "path", "required": true, "schema": map[string]string{"type": "string"}},
						{"name": "limit", "in": "query", "required": false, "schema": map[string]string{"type": "integer"}},
						{"name": "offset", "in": "query", "required": false, "schema": map[string]string{"type": "integer"}},
						{"name": "q", "in": "query", "required": false, "schema": map[string]string{"type": "string"}},
						{"name": "bbox", "in": "query", "required": false, "schema": map[string]string{"type": "string"}},
						{"name": "geometry_type", "in": "query", "required": false, "schema": map[string]string{"type": "string"}},
						{"name": "sortby", "in": "query", "required": false, "schema": map[string]string{"type": "string"}},
					},
					"responses": map[string]interface{}{
						"200": map[string]interface{}{"description": "GeoJSON FeatureCollection of Records"},
					},
				},
			},
			"/ogc/collections/{collectionId}/items/{recordId}": map[string]interface{}{
				"get": map[string]interface{}{
					"summary":     "Get Single Record",
					"description": "Retrieves an individual spatial layer record as a GeoJSON Feature with extent polygon, column schema, and tile service links.",
					"parameters": []map[string]interface{}{
						{"name": "collectionId", "in": "path", "required": true, "schema": map[string]string{"type": "string"}},
						{"name": "recordId", "in": "path", "required": true, "schema": map[string]string{"type": "string"}},
					},
					"responses": map[string]interface{}{
						"200": map[string]interface{}{"description": "GeoJSON Feature Record"},
						"404": map[string]interface{}{"description": "Record not found"},
					},
				},
			},
			"/ogc/records": map[string]interface{}{
				"get": map[string]interface{}{
					"summary":     "Top-Level Record Search",
					"description": "Convenience alias for /ogc/collections querying all records across all databases.",
					"responses": map[string]interface{}{
						"200": map[string]interface{}{"description": "GeoJSON FeatureCollection of Records"},
					},
				},
			},
			"/ogc/records/{recordId}": map[string]interface{}{
				"get": map[string]interface{}{
					"summary":     "Top-Level Get Record",
					"description": "Convenience alias for getting any record by ID.",
					"parameters": []map[string]interface{}{
						{"name": "recordId", "in": "path", "required": true, "schema": map[string]string{"type": "string"}},
					},
					"responses": map[string]interface{}{
						"200": map[string]interface{}{"description": "GeoJSON Feature Record"},
						"404": map[string]interface{}{"description": "Record not found"},
					},
				},
			},
			"/ogc/databases": map[string]interface{}{
				"get": map[string]interface{}{
					"summary":     "List All Databases",
					"description": "Returns all registered and configured spatial database connections.",
					"responses": map[string]interface{}{
						"200": map[string]interface{}{"description": "List of all databases"},
					},
				},
			},
			"/ogc/databases/{database}": map[string]interface{}{
				"get": map[string]interface{}{
					"summary":     "Get Database Metadata",
					"description": "Returns metadata and collections summary for a specific database connection.",
					"parameters": []map[string]interface{}{
						{"name": "database", "in": "path", "required": true, "schema": map[string]string{"type": "string"}},
					},
					"responses": map[string]interface{}{
						"200": map[string]interface{}{"description": "Database metadata"},
						"404": map[string]interface{}{"description": "Database not found"},
					},
				},
			},
		},
	}
	w.Header().Set("Content-Type", "application/vnd.oai.openapi+json;version=3.0; charset=utf-8")
	return json.NewEncoder(w).Encode(doc)
}

// handleOGCCollections returns all table items of all connected databases combined (union response).
// Matches the GeoJSON FeatureCollection response of /ogc/collections/{collectionId}/items across all DBs.
// If ?format=collections or ?catalog=true is specified, returns the OGC collections catalog.
func handleOGCCollections(w http.ResponseWriter, r *http.Request) error {
	qParams := r.URL.Query()
	format := strings.ToLower(strings.TrimSpace(qParams.Get("format")))
	if format == "" {
		format = strings.ToLower(strings.TrimSpace(qParams.Get("view")))
	}
	if format == "collections" || format == "catalog" || qParams.Get("catalog") == "true" {
		return handleOGCCollectionsCatalog(w, r)
	}

	vars := mux.Vars(r)
	if vars == nil {
		vars = make(map[string]string)
	}
	vars["collectionId"] = "collections"
	r = mux.SetURLVars(r, vars)
	return handleOGCRecords(w, r)
}

// handleOGCCollectionsCatalog returns the OGC Collections catalog listing all database connections and layer metadata.
func handleOGCCollectionsCatalog(w http.ResponseWriter, r *http.Request) error {
	if err := loadLayers(); err != nil {
		return err
	}
	urlBase := serverURLBase(r)

	globalLayersMutex.Lock()
	defer globalLayersMutex.Unlock()

	allBbox := []float64{180, 90, -180, -90}
	dbCounts := make(map[string]int)
	dbBboxes := make(map[string][]float64)

	for k, v := range globalLayers {
		entry := globalLayerEntries[k]
		var connID string
		var bounds []float64
		if entry != nil {
			connID = entry.ConnectionID
			bounds = entry.Bounds
		} else {
			parts := strings.Split(k, ".")
			if len(parts) > 1 {
				connID = parts[0]
			}
			if b, err := v.GetBounds(); err == nil {
				bounds = CalculateWGS84Bounds(b)
			}
		}
		if connID == "" {
			connID = "default"
		}
		dbCounts[connID]++

		if len(bounds) == 4 {
			if bounds[0] < allBbox[0] {
				allBbox[0] = bounds[0]
			}
			if bounds[1] < allBbox[1] {
				allBbox[1] = bounds[1]
			}
			if bounds[2] > allBbox[2] {
				allBbox[2] = bounds[2]
			}
			if bounds[3] > allBbox[3] {
				allBbox[3] = bounds[3]
			}

			curr, exists := dbBboxes[connID]
			if !exists {
				dbBboxes[connID] = []float64{bounds[0], bounds[1], bounds[2], bounds[3]}
			} else {
				if bounds[0] < curr[0] {
					curr[0] = bounds[0]
				}
				if bounds[1] < curr[1] {
					curr[1] = bounds[1]
				}
				if bounds[2] > curr[2] {
					curr[2] = bounds[2]
				}
				if bounds[3] > curr[3] {
					curr[3] = bounds[3]
				}
				dbBboxes[connID] = curr
			}
		}
	}

	if allBbox[0] > allBbox[2] {
		allBbox = []float64{-180, -90, 180, 90}
	}

	var collections []OGCCollection

	// Ensure all registered and stored connections are included in collections
	registryMu.RLock()
	for k := range registry {
		if _, exists := dbCounts[k]; !exists {
			dbCounts[k] = 0
		}
	}
	registryMu.RUnlock()

	if globalConnStore != nil {
		if stored, err := globalConnStore.GetAll(); err == nil {
			for _, sc := range stored {
				if _, exists := dbCounts[sc.ID]; !exists {
					dbCounts[sc.ID] = 0
				}
			}
		}
	}

	staticDbConfigsMu.RLock()
	for _, sc := range staticDbConfigs {
		if _, exists := dbCounts[sc.ID]; !exists {
			dbCounts[sc.ID] = 0
		}
	}
	staticDbConfigsMu.RUnlock()

	var dbIDs []string
	for dbID := range dbCounts {
		dbIDs = append(dbIDs, dbID)
	}
	sort.Strings(dbIDs)

	qParams := r.URL.Query()
	dbFilter := strings.TrimSpace(qParams.Get("database"))
	if dbFilter == "" {
		dbFilter = strings.TrimSpace(qParams.Get("db"))
	}
	if dbFilter == "" {
		dbFilter = strings.TrimSpace(qParams.Get("dbname"))
	}
	qVal := strings.ToLower(strings.TrimSpace(qParams.Get("q")))
	if qVal == "" {
		qVal = strings.ToLower(strings.TrimSpace(qParams.Get("search")))
	}
	filterParam := strings.TrimSpace(qParams.Get("filter"))
	if filterParam == "" {
		filterParam = strings.TrimSpace(qParams.Get("cql_filter"))
	}

	for _, dbID := range dbIDs {
		if dbFilter != "" && !strings.EqualFold(dbID, dbFilter) {
			continue
		}
		if qVal != "" && !strings.Contains(strings.ToLower(dbID), qVal) {
			continue
		}
		if filterParam != "" && !strings.Contains(strings.ToLower(dbID), strings.ToLower(filterParam)) && !strings.Contains(strings.ToLower(filterParam), strings.ToLower(dbID)) {
			continue
		}

		box, ok := dbBboxes[dbID]
		if !ok || len(box) != 4 || box[0] > box[2] {
			box = []float64{-180, -90, 180, 90}
		}
		title := fmt.Sprintf("%s Database Connection", dbID)
		desc := fmt.Sprintf("Spatial tables and layers in database connection %s", dbID)
		if dbCounts[dbID] == 0 {
			desc = fmt.Sprintf("Database connection %s", dbID)
		}
		collections = append(collections, OGCCollection{
			ID:          dbID,
			Title:       title,
			Description: desc,
			ItemType:    "table",
			CRS:         []string{"http://www.opengis.net/def/crs/OGC/1.3/CRS84", "http://www.opengis.net/def/crs/EPSG/0/4326"},
			Extent: OGCExtent{
				Spatial: &OGCExtentSpatial{
					Bbox: [][]float64{box},
					CRS:  "http://www.opengis.net/def/crs/OGC/1.3/CRS84",
				},
			},
			ItemCount: dbCounts[dbID],
			Links: []OGCLink{
				{Rel: "self", Type: "application/json", Href: fmt.Sprintf("%s/ogc/collections/%s", urlBase, url.PathEscape(dbID)), Title: fmt.Sprintf("%s Collection Metadata", dbID)},
				{Rel: "items", Type: "application/geo+json", Href: fmt.Sprintf("%s/ogc/collections/%s/items", urlBase, url.PathEscape(dbID)), Title: fmt.Sprintf("%s Tables (GeoJSON)", dbID)},
				{Rel: "tables", Type: "application/geo+json", Href: fmt.Sprintf("%s/ogc/collections/%s/items", urlBase, url.PathEscape(dbID)), Title: fmt.Sprintf("%s Tables (GeoJSON)", dbID)},
				{Rel: "queryables", Type: "application/schema+json", Href: fmt.Sprintf("%s/ogc/collections/%s/queryables", urlBase, url.PathEscape(dbID)), Title: "Queryable Properties"},
			},
		})
	}

	resp := OGCCollectionsResponse{
		Links: []OGCLink{
			{Rel: "self", Type: "application/json", Href: fmt.Sprintf("%s/ogc/collections/catalog", urlBase), Title: "Record Collections Catalog"},
			{Rel: "items", Type: "application/geo+json", Href: fmt.Sprintf("%s/ogc/collections", urlBase), Title: "All Tables Features Union (GeoJSON)"},
			{Rel: "databases", Type: "application/json", Href: fmt.Sprintf("%s/ogc/databases", urlBase), Title: "All Databases"},
		},
		Collections: collections,
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	return json.NewEncoder(w).Encode(resp)
}

func handleOGCCollectionDetail(w http.ResponseWriter, r *http.Request) error {
	if err := loadLayers(); err != nil {
		return err
	}
	urlBase := serverURLBase(r)
	vars := mux.Vars(r)
	targetID := vars["table_id"]
	if targetID == "" {
		targetID = vars["tableId"]
	}
	if targetID == "" {
		targetID = vars["table_name"]
	}
	if targetID == "" {
		targetID = vars["tableName"]
	}
	if targetID == "" {
		targetID = vars["collectionId"]
	}
	if targetID == "" {
		if t, ok := vars["table"]; ok && t != "" && t != "items" {
			targetID = t
		}
	}
	if targetID == "" {
		if dbVal, ok := vars["db"]; ok && dbVal != "" {
			if schemaVal, ok2 := vars["schema"]; ok2 && schemaVal != "" {
				targetID = dbVal + "." + schemaVal + "." + vars["table"]
			} else if tableVal, ok3 := vars["table"]; ok3 && tableVal != "" {
				if tableVal == "items" {
					targetID = dbVal
				} else {
					targetID = dbVal + "." + tableVal
				}
			}
		}
	}
	if targetID == "items" {
		targetID = ""
	}

	// 1. If targetID refers to an actual table/layer, return table info!
	if targetID != "" && targetID != "layers" && targetID != "default" && targetID != "records" && targetID != "databases" && targetID != "connections" && targetID != "collections" {
		if _, matchedLayer, _, _, err := resolveLayerAndAdapter(targetID, r); err == nil && matchedLayer != nil {
			return handleOGCDatabaseTableInfo(w, r)
		}
	}

	colID := vars["collectionId"]
	if strings.EqualFold(colID, "layers") || strings.EqualFold(targetID, "layers") {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  "Collection 'layers' has been removed",
			SrcErr:   errors.New("collection 'layers' not found"),
		}
	}
	if colID == "" {
		colID = "collections"
	}

	globalLayersMutex.Lock()
	defer globalLayersMutex.Unlock()

	var matchingCount int
	box := []float64{180, 90, -180, -90}
	isAll := (colID == "layers" || colID == "default" || colID == "records")

	for k, v := range globalLayers {
		entry := globalLayerEntries[k]
		var connID string
		var bounds []float64
		if entry != nil {
			connID = entry.ConnectionID
			bounds = entry.Bounds
		} else {
			parts := strings.Split(k, ".")
			if len(parts) > 1 {
				connID = parts[0]
			}
			if b, err := v.GetBounds(); err == nil {
				bounds = CalculateWGS84Bounds(b)
			}
		}

		if isAll || strings.EqualFold(connID, colID) {
			matchingCount++
			if len(bounds) == 4 {
				if bounds[0] < box[0] {
					box[0] = bounds[0]
				}
				if bounds[1] < box[1] {
					box[1] = bounds[1]
				}
				if bounds[2] > box[2] {
					box[2] = bounds[2]
				}
				if bounds[3] > box[3] {
					box[3] = bounds[3]
				}
			}
		}
	}

	// Check if colID exists in connection store or registry even if matchingCount == 0
	connExists := isAll
	if !connExists {
		registryMu.RLock()
		if _, ok := registry[colID]; ok {
			connExists = true
		}
		registryMu.RUnlock()
		if !connExists && globalConnStore != nil {
			if stored, err := globalConnStore.GetAll(); err == nil {
				for _, sc := range stored {
					if strings.EqualFold(sc.ID, colID) {
						connExists = true
						colID = sc.ID
						break
					}
				}
			}
		}
		if !connExists {
			staticDbConfigsMu.RLock()
			for _, sc := range staticDbConfigs {
				if strings.EqualFold(sc.ID, colID) {
					connExists = true
					colID = sc.ID
					break
				}
			}
			staticDbConfigsMu.RUnlock()
		}
	}

	if !connExists && matchingCount == 0 {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  fmt.Sprintf("Collection '%s' not found", colID),
			SrcErr:   fmt.Errorf("collection '%s' not found", colID),
		}
	}

	if box[0] > box[2] {
		box = []float64{-180, -90, 180, 90}
	}

	title := fmt.Sprintf("%s Database Connection", colID)
	desc := fmt.Sprintf("Spatial tables and layers in database connection %s", colID)
	if isAll {
		title = "Spatial Vector Layers Catalog"
		desc = "Master catalog collection of all spatial vector tile layers discovered across connected databases."
	}

	col := OGCCollection{
		ID:          colID,
		Title:       title,
		Description: desc,
		ItemType:    "table",
		CRS:         []string{"http://www.opengis.net/def/crs/OGC/1.3/CRS84", "http://www.opengis.net/def/crs/EPSG/0/4326"},
		Extent: OGCExtent{
			Spatial: &OGCExtentSpatial{
				Bbox: [][]float64{box},
				CRS:  "http://www.opengis.net/def/crs/OGC/1.3/CRS84",
			},
		},
		ItemCount: matchingCount,
		Links: []OGCLink{
			{Rel: "self", Type: "application/json", Href: fmt.Sprintf("%s/ogc/collections/%s", urlBase, url.PathEscape(colID)), Title: "Collection Metadata"},
			{Rel: "items", Type: "application/geo+json", Href: fmt.Sprintf("%s/ogc/collections/%s/items", urlBase, url.PathEscape(colID)), Title: "Collection Tables (GeoJSON)"},
			{Rel: "tables", Type: "application/geo+json", Href: fmt.Sprintf("%s/ogc/collections/%s/items", urlBase, url.PathEscape(colID)), Title: "Collection Tables (GeoJSON)"},
			{Rel: "queryables", Type: "application/schema+json", Href: fmt.Sprintf("%s/ogc/collections/%s/queryables", urlBase, url.PathEscape(colID)), Title: "Queryable Properties"},
		},
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	return json.NewEncoder(w).Encode(col)
}

func handleOGCQueryables(w http.ResponseWriter, r *http.Request) error {
	colID := mux.Vars(r)["collectionId"]
	if colID == "" {
		colID = "layers"
	}
	urlBase := serverURLBase(r)

	schema := map[string]interface{}{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"$id":     fmt.Sprintf("%s/ogc/collections/%s/queryables", urlBase, url.PathEscape(colID)),
		"type":    "object",
		"title":   fmt.Sprintf("Queryables for %s", colID),
		"properties": map[string]interface{}{
			"id": map[string]interface{}{
				"title":       "Record ID",
				"description": "Identifier of the spatial record (e.g. database_name.schema_name.layer_name)",
				"type":        "string",
			},
			"title": map[string]interface{}{
				"title":       "Title",
				"description": "Human-readable title or table name",
				"type":        "string",
			},
			"description": map[string]interface{}{
				"title":       "Description",
				"description": "Description or abstract of the spatial dataset",
				"type":        "string",
			},
			"geometry_type": map[string]interface{}{
				"title":       "Geometry Type",
				"description": "Spatial geometry type (Polygon, MultiPolygon, LineString, Point, etc.)",
				"type":        "string",
			},
			"database": map[string]interface{}{
				"title":       "Database Connection",
				"description": "Identifier of the database connection where the layer resides",
				"type":        "string",
			},
			"schema": map[string]interface{}{
				"title":       "Database Schema",
				"description": "Schema or namespace of the table",
				"type":        "string",
			},
			"table": map[string]interface{}{
				"title":       "Table Name",
				"description": "Database table or collection name",
				"type":        "string",
			},
			"q": map[string]interface{}{
				"title":       "Free-text Search",
				"description": "Case-insensitive query matching against ID, name, description, and keywords",
				"type":        "string",
			},
			"bbox": map[string]interface{}{
				"title":       "Bounding Box",
				"description": "Bounding box filter [minLon, minLat, maxLon, maxLat]",
				"type":        "array",
				"items": map[string]interface{}{
					"type": "number",
				},
				"minItems": 4,
				"maxItems": 4,
			},
		},
	}

	w.Header().Set("Content-Type", "application/schema+json; charset=utf-8")
	return json.NewEncoder(w).Encode(schema)
}

func splitFilterByLogical(expr, op string) []string {
	var res []string
	upper := strings.ToUpper(expr)
	sep := " " + strings.ToUpper(op) + " "

	idx := strings.Index(upper, sep)
	if idx == -1 {
		return []string{expr}
	}

	for idx != -1 {
		res = append(res, expr[:idx])
		expr = expr[idx+len(sep):]
		upper = strings.ToUpper(expr)
		idx = strings.Index(upper, sep)
	}
	res = append(res, expr)
	return res
}

func matchCQLFilterForTable(cql string, feat OGCRecordFeature) bool {
	cql = strings.TrimSpace(cql)
	if cql == "" {
		return true
	}
	if strings.HasPrefix(strings.ToUpper(cql), "WHERE ") {
		cql = strings.TrimSpace(cql[6:])
	}

	props := map[string]string{
		"id":            strings.ToLower(feat.ID),
		"table_id":      strings.ToLower(feat.ID),
		"database":      strings.ToLower(feat.Properties.Database),
		"database_name": strings.ToLower(feat.Properties.DatabaseName),
		"dbname":        strings.ToLower(feat.Properties.DBName),
		"db":            strings.ToLower(feat.Properties.DB),
		"connection":    strings.ToLower(feat.Properties.Database),
		"schema":        strings.ToLower(feat.Properties.Schema),
		"schema_name":   strings.ToLower(feat.Properties.Schema),
		"table":         strings.ToLower(feat.Properties.Table),
		"table_name":    strings.ToLower(feat.Properties.Table),
		"name":          strings.ToLower(feat.Properties.Table),
		"layer":         strings.ToLower(feat.Properties.Table),
		"title":         strings.ToLower(feat.Properties.Title),
		"description":   strings.ToLower(feat.Properties.Description),
		"type":          strings.ToLower(feat.Properties.GeometryType),
		"geometry_type": strings.ToLower(feat.Properties.GeometryType),
		"geom_type":     strings.ToLower(feat.Properties.GeometryType),
		"srid":          strconv.Itoa(feat.Properties.SRID),
		"crs":           strconv.Itoa(feat.Properties.SRID),
	}

	evalCondition := func(cond string) bool {
		cond = strings.TrimSpace(cond)
		cond = strings.TrimPrefix(cond, "(")
		cond = strings.TrimSuffix(cond, ")")
		cond = strings.TrimSpace(cond)
		if cond == "" {
			return true
		}

		upper := strings.ToUpper(cond)
		if inIdx := strings.Index(upper, " IN "); inIdx != -1 {
			key := strings.ToLower(strings.TrimSpace(cond[:inIdx]))
			rhs := strings.TrimSpace(cond[inIdx+4:])
			rhs = strings.TrimPrefix(rhs, "(")
			rhs = strings.TrimSuffix(rhs, ")")
			targetVal, ok := props[key]
			if !ok {
				return false
			}
			parts := strings.Split(rhs, ",")
			for _, p := range parts {
				p = strings.TrimSpace(p)
				p = strings.Trim(p, "'\"")
				if strings.EqualFold(targetVal, p) {
					return true
				}
			}
			return false
		}

		var isLike bool
		var likeIdx int
		if idx := strings.Index(upper, " ILIKE "); idx != -1 {
			isLike = true
			likeIdx = idx
		} else if idx := strings.Index(upper, " LIKE "); idx != -1 {
			isLike = true
			likeIdx = idx
		}
		if isLike {
			key := strings.ToLower(strings.TrimSpace(cond[:likeIdx]))
			rhs := strings.TrimSpace(cond[likeIdx+6:])
			if strings.HasPrefix(upper[likeIdx:], " ILIKE ") {
				rhs = strings.TrimSpace(cond[likeIdx+7:])
			}
			rhs = strings.Trim(rhs, "'\"")
			targetVal, ok := props[key]
			if !ok {
				return false
			}
			targetVal = strings.ToLower(targetVal)
			pattern := strings.ToLower(rhs)
			if strings.HasPrefix(pattern, "%") && strings.HasSuffix(pattern, "%") {
				return strings.Contains(targetVal, strings.Trim(pattern, "%"))
			} else if strings.HasPrefix(pattern, "%") {
				return strings.HasSuffix(targetVal, strings.TrimPrefix(pattern, "%"))
			} else if strings.HasSuffix(pattern, "%") {
				return strings.HasPrefix(targetVal, strings.TrimSuffix(pattern, "%"))
			}
			return strings.Contains(targetVal, pattern)
		}

		for _, op := range []string{"!=", "<>"} {
			if idx := strings.Index(cond, op); idx != -1 {
				key := strings.ToLower(strings.TrimSpace(cond[:idx]))
				val := strings.TrimSpace(cond[idx+len(op):])
				val = strings.Trim(val, "'\"")
				targetVal, ok := props[key]
				if !ok {
					return true
				}
				return !strings.EqualFold(targetVal, val)
			}
		}

		for _, op := range []string{"==", "="} {
			if idx := strings.Index(cond, op); idx != -1 {
				key := strings.ToLower(strings.TrimSpace(cond[:idx]))
				val := strings.TrimSpace(cond[idx+len(op):])
				val = strings.Trim(val, "'\"")
				targetVal, ok := props[key]
				if !ok {
					for k, v := range props {
						if strings.EqualFold(k, key) {
							targetVal = v
							ok = true
							break
						}
					}
				}
				if !ok {
					return false
				}
				if key == "type" || key == "geometry_type" || key == "geom_type" {
					return strings.Contains(strings.ToLower(targetVal), strings.ToLower(val))
				}
				return strings.EqualFold(targetVal, val)
			}
		}

		searchVal := strings.ToLower(strings.Trim(cond, "'\""))
		for _, v := range props {
			if strings.Contains(v, searchVal) {
				return true
			}
		}
		return false
	}

	orParts := splitFilterByLogical(cql, "OR")
	for _, orClause := range orParts {
		andParts := splitFilterByLogical(orClause, "AND")
		allAndMatch := true
		for _, andClause := range andParts {
			if !evalCondition(andClause) {
				allAndMatch = false
				break
			}
		}
		if allAndMatch {
			return true
		}
	}
	return false
}

func handleOGCRecords(w http.ResponseWriter, r *http.Request) error {
	if err := loadLayers(); err != nil {
		return err
	}
	urlBase := serverURLBase(r)
	vars := mux.Vars(r)
	if s, ok := vars["schema"]; ok && s == "items" {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  "Endpoint not found",
			SrcErr:   errors.New("invalid route: schema cannot be 'items'"),
		}
	}
	if strings.Contains(r.URL.Path, "/items/") && strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/"), "/items") {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  "Endpoint not found",
			SrcErr:   errors.New("invalid route: nested /items/.../items is not supported"),
		}
	}
	colID := vars["collectionId"]
	if colID == "" {
		colID = vars["table_id"]
	}
	if colID == "" {
		colID = vars["tableId"]
	}
	if colID == "" {
		colID = vars["table_name"]
	}
	if colID == "" {
		colID = vars["tableName"]
	}
	if colID == "" {
		if t, ok := vars["table"]; ok && t != "" && t != "items" {
			colID = t
		}
	}
	if colID == "" {
		if dbVal, ok := vars["db"]; ok && dbVal != "" {
			if schemaVal, ok2 := vars["schema"]; ok2 && schemaVal != "" {
				colID = dbVal + "." + schemaVal + "." + vars["table"]
			} else if tableVal, ok3 := vars["table"]; ok3 && tableVal != "" {
				if tableVal == "items" {
					colID = dbVal
				} else {
					colID = dbVal + "." + tableVal
				}
			}
		}
	}
	if strings.EqualFold(colID, "layers") {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  "Endpoint '/ogc/collections/layers/items' has been removed",
			SrcErr:   errors.New("endpoint removed"),
		}
	}
	if colID == "" || colID == "items" {
		colID = "collections"
	}
	isAll := (colID == "default" || colID == "records" || colID == "databases" || colID == "connections" || colID == "collections" || colID == "all" || colID == "")

	qParams := r.URL.Query()
	// If query parameter specifies a specific table via table_url/url, or explicitly requests items/features, delegate to handleAPIRecordsItems
	if qParams.Get("table_url") != "" || qParams.Get("url") != "" || qParams.Get("features") == "true" || qParams.Get("items") == "true" {
		return handleAPIRecordsItems(w, r)
	}
	if colID != "collections" && colID != "databases" && colID != "connections" {
		for _, k := range []string{"table", "layer"} {
			if strings.TrimSpace(qParams.Get(k)) != "" {
				return handleAPIRecordsItems(w, r)
			}
		}
	}

	if !isAll {
		// If colID refers to an actual table/layer, delegate directly to feature records!
		if _, _, _, _, err := resolveLayerAndAdapter(colID, r); err == nil {
			return handleAPIRecordsItems(w, r)
		}
	}

	filterParam := strings.TrimSpace(qParams.Get("filter"))
	if filterParam == "" {
		filterParam = strings.TrimSpace(qParams.Get("filters"))
	}
	if filterParam == "" {
		filterParam = strings.TrimSpace(qParams.Get("cql_filter"))
	}
	if filterParam == "" {
		filterParam = strings.TrimSpace(qParams.Get("cql_filters"))
	}
	if filterParam == "" {
		filterParam = strings.TrimSpace(qParams.Get("cql"))
	}
	if filterParam == "" {
		filterParam = strings.TrimSpace(qParams.Get("cql2"))
	}
	if filterParam == "" {
		filterParam = strings.TrimSpace(qParams.Get("cql-filter"))
	}
	if filterParam == "" {
		filterParam = strings.TrimSpace(qParams.Get("cql2-text"))
	}
	if filterParam == "" {
		filterParam = strings.TrimSpace(qParams.Get("cql2_text"))
	}
	if filterParam == "" {
		filterParam = strings.TrimSpace(qParams.Get("where"))
	}

	qVal := strings.ToLower(strings.TrimSpace(qParams.Get("q")))
	if qVal == "" {
		qVal = strings.ToLower(strings.TrimSpace(qParams.Get("search")))
	}
	if qVal == "" {
		qVal = strings.ToLower(strings.TrimSpace(qParams.Get("query")))
	}

	geomTypeFilter := strings.ToLower(strings.TrimSpace(qParams.Get("type")))
	if geomTypeFilter == "" {
		geomTypeFilter = strings.ToLower(strings.TrimSpace(qParams.Get("geometry_type")))
	}
	if geomTypeFilter == "" {
		geomTypeFilter = strings.ToLower(strings.TrimSpace(qParams.Get("geom_type")))
	}

	dbFilter := strings.TrimSpace(qParams.Get("database"))
	if dbFilter == "" {
		dbFilter = strings.TrimSpace(qParams.Get("db"))
	}
	if dbFilter == "" {
		dbFilter = strings.TrimSpace(qParams.Get("dbname"))
	}
	if dbFilter == "" {
		dbFilter = strings.TrimSpace(qParams.Get("db_name"))
	}
	if dbFilter == "" {
		dbFilter = strings.TrimSpace(qParams.Get("connection"))
	}
	if dbFilter == "" {
		dbFilter = strings.TrimSpace(qParams.Get("conn"))
	}

	schemaFilter := strings.TrimSpace(qParams.Get("schema"))
	if schemaFilter == "" {
		schemaFilter = strings.TrimSpace(qParams.Get("schema_name"))
	}

	tableFilter := strings.TrimSpace(qParams.Get("table_name"))
	if tableFilter == "" {
		tableFilter = strings.TrimSpace(qParams.Get("name"))
	}
	if tableFilter == "" {
		tableFilter = strings.TrimSpace(qParams.Get("table_id"))
	}
	if tableFilter == "" {
		tableFilter = strings.TrimSpace(qParams.Get("id"))
	}
	if tableFilter == "" {
		tableFilter = strings.TrimSpace(qParams.Get("title"))
	}
	if tableFilter == "" && (colID == "collections" || colID == "databases" || colID == "connections") {
		tableFilter = strings.TrimSpace(qParams.Get("table"))
		if tableFilter == "" {
			tableFilter = strings.TrimSpace(qParams.Get("layer"))
		}
	}

	sridFilter := strings.TrimSpace(qParams.Get("srid"))
	if sridFilter == "" {
		sridFilter = strings.TrimSpace(qParams.Get("crs"))
	}

	var bboxFilter []float64
	if bboxStr := qParams.Get("bbox"); bboxStr != "" {
		parts := strings.Split(bboxStr, ",")
		if len(parts) == 4 {
			var parsed []float64
			for _, p := range parts {
				if f, err := strconv.ParseFloat(strings.TrimSpace(p), 64); err == nil {
					parsed = append(parsed, f)
				}
			}
			if len(parsed) == 4 {
				bboxFilter = parsed
			}
		}
	}

	limit := 0 // default 0 returns all tables
	if lStr := qParams.Get("limit"); lStr != "" {
		if l, err := strconv.Atoi(lStr); err == nil && l > 0 {
			if l > 10000 {
				l = 10000
			}
			limit = l
		}
	}

	offset := 0
	if oStr := qParams.Get("offset"); oStr != "" {
		if o, err := strconv.Atoi(oStr); err == nil && o >= 0 {
			offset = o
		}
	} else if oStr2 := qParams.Get("startindex"); oStr2 != "" {
		if o, err := strconv.Atoi(oStr2); err == nil && o >= 0 {
			offset = o
		}
	}
	sortby := strings.TrimSpace(qParams.Get("sortby"))
	if sortby == "" {
		sortby = strings.TrimSpace(qParams.Get("sort_by"))
	}
	if sortby == "" {
		sortby = strings.TrimSpace(qParams.Get("orderby"))
	}
	if sortby == "" {
		sortby = strings.TrimSpace(qParams.Get("order_by"))
	}
	if sortby == "" {
		sortby = strings.TrimSpace(qParams.Get("sort"))
	}

	globalLayersMutex.Lock()
	var matchingRecords []OGCRecordFeature
	seenTables := make(map[string]bool)

	for k, v := range globalLayers {
		entry := globalLayerEntries[k]
		var connID, geomType string
		var bounds []float64

		if entry != nil {
			connID = entry.ConnectionID
			geomType = entry.GeometryType
			bounds = entry.Bounds
		} else {
			parts := strings.Split(k, ".")
			if len(parts) > 1 {
				connID = parts[0]
			}
			geomType = v.GetGeometryType()
			if b, err := v.GetBounds(); err == nil {
				bounds = CalculateWGS84Bounds(b)
			}
		}

		schema := ""
		table := ""
		if entry != nil {
			schema = entry.Schema
			table = entry.Table
		}
		if v != nil {
			if schema == "" {
				schema = v.GetSchema()
			}
			if table == "" {
				table = v.GetTable()
			}
			if table == "" {
				table = v.GetName()
			}
		}
		if schema == "" {
			schema = "public"
		}
		if table == "" {
			table = k
		}

		fullKey := fmt.Sprintf("%s.%s.%s", connID, schema, table)
		if seenTables[strings.ToLower(fullKey)] {
			continue
		}
		seenTables[strings.ToLower(fullKey)] = true

		if !isAll && !strings.EqualFold(connID, colID) {
			continue
		}

		if dbFilter != "" && !strings.EqualFold(connID, dbFilter) {
			continue
		}

		if schemaFilter != "" && !strings.EqualFold(schema, schemaFilter) {
			continue
		}

		if tableFilter != "" && !strings.EqualFold(table, tableFilter) && !strings.EqualFold(fullKey, tableFilter) && !strings.Contains(strings.ToLower(table), strings.ToLower(tableFilter)) && !strings.Contains(strings.ToLower(fullKey), strings.ToLower(tableFilter)) {
			continue
		}

		if geomTypeFilter != "" && !strings.Contains(strings.ToLower(geomType), geomTypeFilter) {
			continue
		}

		if sridFilter != "" {
			sridStr := ""
			if entry != nil && entry.SRID != 0 {
				sridStr = strconv.Itoa(entry.SRID)
			} else if v != nil && v.GetSRID() != 0 {
				sridStr = strconv.Itoa(v.GetSRID())
			}
			if sridStr != "" && !strings.Contains(sridFilter, sridStr) {
				continue
			}
		}

		if qVal != "" {
			name := v.GetName()
			desc := v.GetDescription()
			haystack := strings.ToLower(fmt.Sprintf("%s %s %s %s %s %s %s", fullKey, k, name, table, schema, desc, connID))
			if !strings.Contains(haystack, qVal) {
				continue
			}
		}

		if len(bboxFilter) == 4 && len(bounds) == 4 {
			if !boundsIntersect(bounds, bboxFilter) {
				continue
			}
		}

		feat := buildOGCRecordFeature(r, k, v, entry, colID)

		if filterParam != "" {
			if !matchCQLFilterForTable(filterParam, feat) {
				continue
			}
		}

		matchingRecords = append(matchingRecords, feat)
	}
	globalLayersMutex.Unlock()

	sort.Slice(matchingRecords, func(i, j int) bool {
		switch strings.ToLower(sortby) {
		case "title":
			return matchingRecords[i].Properties.Title < matchingRecords[j].Properties.Title
		case "-title":
			return matchingRecords[i].Properties.Title > matchingRecords[j].Properties.Title
		case "table", "name":
			return matchingRecords[i].Properties.Table < matchingRecords[j].Properties.Table
		case "-table", "-name":
			return matchingRecords[i].Properties.Table > matchingRecords[j].Properties.Table
		case "database", "db":
			return matchingRecords[i].Properties.Database < matchingRecords[j].Properties.Database
		case "-database", "-db":
			return matchingRecords[i].Properties.Database > matchingRecords[j].Properties.Database
		case "schema":
			return matchingRecords[i].Properties.Schema < matchingRecords[j].Properties.Schema
		case "-schema":
			return matchingRecords[i].Properties.Schema > matchingRecords[j].Properties.Schema
		case "type", "geometry_type":
			return matchingRecords[i].Properties.GeometryType < matchingRecords[j].Properties.GeometryType
		case "-type", "-geometry_type":
			return matchingRecords[i].Properties.GeometryType > matchingRecords[j].Properties.GeometryType
		case "-id":
			return matchingRecords[i].ID > matchingRecords[j].ID
		case "id":
			return matchingRecords[i].ID < matchingRecords[j].ID
		default:
			return matchingRecords[i].ID < matchingRecords[j].ID
		}
	})

	totalMatched := len(matchingRecords)
	start := offset
	if start > totalMatched {
		start = totalMatched
	}
	end := totalMatched
	if limit > 0 {
		end = start + limit
		if end > totalMatched {
			end = totalMatched
		}
	}

	paged := matchingRecords[start:end]
	if paged == nil {
		paged = []OGCRecordFeature{}
	}

	var currentHref, parentHref string
	if colID == "collections" || colID == "databases" || colID == "connections" {
		currentHref = fmt.Sprintf("%s/ogc/collections?limit=%d&offset=%d", urlBase, limit, offset)
		parentHref = fmt.Sprintf("%s/ogc/collections", urlBase)
	} else {
		currentHref = fmt.Sprintf("%s/ogc/collections/%s/items?limit=%d&offset=%d", urlBase, url.PathEscape(colID), limit, offset)
		parentHref = fmt.Sprintf("%s/ogc/collections/%s", urlBase, url.PathEscape(colID))
	}

	var respLinks []OGCLink
	respLinks = append(respLinks, OGCLink{
		Rel:   "self",
		Type:  "application/geo+json",
		Href:  currentHref,
		Title: "Current page of records",
	})
	respLinks = append(respLinks, OGCLink{
		Rel:   "collection",
		Type:  "application/json",
		Href:  parentHref,
		Title: "Parent collection metadata",
	})
	if colID == "collections" {
		respLinks = append(respLinks, OGCLink{
			Rel:   "catalog",
			Type:  "application/json",
			Href:  fmt.Sprintf("%s/ogc/collections/catalog", urlBase),
			Title: "Collections Catalog Metadata",
		})
		respLinks = append(respLinks, OGCLink{
			Rel:   "databases",
			Type:  "application/json",
			Href:  fmt.Sprintf("%s/ogc/databases", urlBase),
			Title: "All Databases",
		})
	}

	if end < totalMatched {
		var nextHref string
		if colID == "collections" || colID == "databases" || colID == "connections" {
			nextHref = fmt.Sprintf("%s/ogc/collections?limit=%d&offset=%d", urlBase, limit, end)
		} else {
			nextHref = fmt.Sprintf("%s/ogc/collections/%s/items?limit=%d&offset=%d", urlBase, url.PathEscape(colID), limit, end)
		}
		respLinks = append(respLinks, OGCLink{
			Rel:   "next",
			Type:  "application/geo+json",
			Href:  nextHref,
			Title: "Next page of records",
		})
	}
	if offset > 0 {
		prevOffset := offset - limit
		if prevOffset < 0 {
			prevOffset = 0
		}
		var prevHref string
		if colID == "collections" || colID == "databases" || colID == "connections" {
			prevHref = fmt.Sprintf("%s/ogc/collections?limit=%d&offset=%d", urlBase, limit, prevOffset)
		} else {
			prevHref = fmt.Sprintf("%s/ogc/collections/%s/items?limit=%d&offset=%d", urlBase, url.PathEscape(colID), limit, prevOffset)
		}
		respLinks = append(respLinks, OGCLink{
			Rel:   "prev",
			Type:  "application/geo+json",
			Href:  prevHref,
			Title: "Previous page of records",
		})
	}

	resp := OGCRecordsResponse{
		Type:           "FeatureCollection",
		Features:       paged,
		NumberMatched:  totalMatched,
		NumberReturned: len(paged),
		TimeStamp:      time.Now().UTC().Format(time.RFC3339),
		Links:          respLinks,
	}

	w.Header().Set("Content-Type", "application/geo+json; charset=utf-8")
	return json.NewEncoder(w).Encode(resp)
}

func handleOGCRecordDetail(w http.ResponseWriter, r *http.Request) error {
	if err := loadLayers(); err != nil {
		return err
	}
	vars := mux.Vars(r)
	recordID := vars["recordId"]
	if recordID == "" {
		recordID = vars["tableId"]
	}
	if recordID == "" {
		recordID = vars["table_name"]
	}
	if recordID == "" {
		recordID = vars["tableName"]
	}
	if recordID == "" {
		if dbVal, ok := vars["db"]; ok && dbVal != "" {
			if schemaVal, ok2 := vars["schema"]; ok2 && schemaVal != "" {
				recordID = dbVal + "." + schemaVal + "." + vars["table"]
			} else if tableVal, ok3 := vars["table"]; ok3 && tableVal != "" {
				recordID = dbVal + "." + tableVal
			}
		}
	}

	colID := vars["collectionId"]
	if colID == "" {
		colID = "layers"
	}

	// Check if this request contains any filter, CQL, bbox, or query parameters
	q := r.URL.Query()
	hasFilter := false
	for _, k := range []string{
		"filter", "filters", "cql_filter", "cql_filters", "cql-filter", "cql", "cql2", "cql2-text", "cql2_text",
		"where", "bbox", "datetime", "q", "search", "query", "ids", "id",
		"column", "operator", "op", "value", "val", "point", "radius", "distance",
		"geometry", "polygon", "spatial_predicate", "predicate", "dwithin",
		"sortby", "sort_by", "orderby", "order_by", "sort",
		"limit", "max_features", "offset", "startindex", "page", "page_size",
		"properties", "fields", "columns", "exclude", "rename",
		"features", "rows", "items",
	} {
		if strings.TrimSpace(q.Get(k)) != "" {
			hasFilter = true
			break
		}
	}

	// Resolve the target table/layer
	layerKey, matchedLayer, _, matchedEntry, resolveErr := resolveLayerAndAdapter(recordID, r)
	if resolveErr == nil && matchedLayer != nil {
		// Check if any query parameter matches a layer attribute property (e.g. ?continent=Europe)
		if !hasFilter && matchedLayer.GetProperties() != nil {
			for propName := range matchedLayer.GetProperties() {
				if strings.TrimSpace(q.Get(propName)) != "" {
					hasFilter = true
					break
				}
			}
		}
		// If filters are provided, query and return features (GeoJSON FeatureCollection)
		if hasFilter {
			return handleAPIRecordsItems(w, r)
		}
	} else if hasFilter {
		return handleAPIRecordsItems(w, r)
	}

	if matchedLayer == nil {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  fmt.Sprintf("Record '%s' not found", recordID),
			SrcErr:   fmt.Errorf("record '%s' not found", recordID),
		}
	}

	feat := buildOGCRecordFeature(r, layerKey, matchedLayer, matchedEntry, colID)
	w.Header().Set("Content-Type", "application/geo+json; charset=utf-8")
	return json.NewEncoder(w).Encode(feat)
}

// -----------------------------------------------------------------------------
// OGC Connections & Databases Handlers
// -----------------------------------------------------------------------------

// handleOGCConnections returns 404 Not Found as /ogc/connections has been removed.
func handleOGCConnections(w http.ResponseWriter, r *http.Request) error {
	return handleOGCConnectionsRemoved(w, r)
}

// handleOGCDatabases lists all database connections and their metadata.
func handleOGCDatabases(w http.ResponseWriter, r *http.Request) error {
	if err := loadLayers(); err != nil {
		return err
	}
	urlBase := serverURLBase(r)

	globalLayersMutex.Lock()
	defer globalLayersMutex.Unlock()

	dbCounts := make(map[string]int)
	dbBboxes := make(map[string][]float64)

	for k, v := range globalLayers {
		entry := globalLayerEntries[k]
		var connID string
		var bounds []float64
		if entry != nil {
			connID = entry.ConnectionID
			bounds = entry.Bounds
		} else {
			parts := strings.Split(k, ".")
			if len(parts) > 1 {
				connID = parts[0]
			}
			if b, err := v.GetBounds(); err == nil {
				bounds = CalculateWGS84Bounds(b)
			}
		}
		if connID == "" {
			connID = "default"
		}
		dbCounts[connID]++

		if len(bounds) == 4 {
			curr, exists := dbBboxes[connID]
			if !exists {
				dbBboxes[connID] = []float64{bounds[0], bounds[1], bounds[2], bounds[3]}
			} else {
				if bounds[0] < curr[0] {
					curr[0] = bounds[0]
				}
				if bounds[1] < curr[1] {
					curr[1] = bounds[1]
				}
				if bounds[2] > curr[2] {
					curr[2] = bounds[2]
				}
				if bounds[3] > curr[3] {
					curr[3] = bounds[3]
				}
				dbBboxes[connID] = curr
			}
		}
	}

	registryMu.RLock()
	for k := range registry {
		if _, exists := dbCounts[k]; !exists {
			dbCounts[k] = 0
		}
	}
	registryMu.RUnlock()

	if globalConnStore != nil {
		if stored, err := globalConnStore.GetAll(); err == nil {
			for _, sc := range stored {
				if _, exists := dbCounts[sc.ID]; !exists {
					dbCounts[sc.ID] = 0
				}
			}
		}
	}

	staticDbConfigsMu.RLock()
	for _, sc := range staticDbConfigs {
		if _, exists := dbCounts[sc.ID]; !exists {
			dbCounts[sc.ID] = 0
		}
	}
	staticDbConfigsMu.RUnlock()

	var dbIDs []string
	for dbID := range dbCounts {
		dbIDs = append(dbIDs, dbID)
	}
	sort.Strings(dbIDs)

	var databases []OGCDatabaseItem
	var collections []OGCCollection

	for _, dbID := range dbIDs {
		box, ok := dbBboxes[dbID]
		if !ok || len(box) != 4 || box[0] > box[2] {
			box = []float64{-180, -90, 180, 90}
		}
		title := fmt.Sprintf("%s Database Connection", dbID)
		desc := fmt.Sprintf("Spatial tables and layers in database connection %s", dbID)
		if dbCounts[dbID] == 0 {
			desc = fmt.Sprintf("Database connection %s", dbID)
		}

		dbType := "database"
		status := "configured"
		registryMu.RLock()
		if adapter, ok := registry[dbID]; ok && adapter != nil {
			dbType = adapter.Type()
			if isConnectionWorking(r.Context(), adapter) {
				status = "live"
			}
		}
		registryMu.RUnlock()

		links := []OGCLink{
			{Rel: "self", Type: "application/json", Href: fmt.Sprintf("%s/ogc/databases/%s", urlBase, url.PathEscape(dbID)), Title: fmt.Sprintf("%s Database Metadata", dbID)},
			{Rel: "items", Type: "application/geo+json", Href: fmt.Sprintf("%s/ogc/databases/%s/items", urlBase, url.PathEscape(dbID)), Title: fmt.Sprintf("%s Tables (GeoJSON)", dbID)},
			{Rel: "queryables", Type: "application/schema+json", Href: fmt.Sprintf("%s/ogc/collections/%s/queryables", urlBase, url.PathEscape(dbID)), Title: "Queryable Properties"},
		}

		extent := OGCExtent{
			Spatial: &OGCExtentSpatial{
				Bbox: [][]float64{box},
				CRS:  "http://www.opengis.net/def/crs/OGC/1.3/CRS84",
			},
		}

		databases = append(databases, OGCDatabaseItem{
			ID:          dbID,
			Name:        dbID,
			Type:        dbType,
			Status:      status,
			Title:       title,
			Description: desc,
			ItemType:    "table",
			CRS:         []string{"http://www.opengis.net/def/crs/OGC/1.3/CRS84", "http://www.opengis.net/def/crs/EPSG/0/4326"},
			Extent:      extent,
			ItemCount:   dbCounts[dbID],
			LayerCount:  dbCounts[dbID],
			Links:       links,
		})

		collections = append(collections, OGCCollection{
			ID:          dbID,
			Title:       title,
			Description: desc,
			ItemType:    "table",
			CRS:         []string{"http://www.opengis.net/def/crs/OGC/1.3/CRS84", "http://www.opengis.net/def/crs/EPSG/0/4326"},
			Extent:      extent,
			ItemCount:   dbCounts[dbID],
			Links:       links,
		})
	}

	resp := OGCDatabasesResponse{
		Links: []OGCLink{
			{Rel: "self", Type: "application/json", Href: fmt.Sprintf("%s/ogc/databases", urlBase), Title: "All Databases"},
			{Rel: "collections", Type: "application/geo+json", Href: fmt.Sprintf("%s/ogc/collections", urlBase), Title: "All Spatial Collections Combined"},
		},
		Databases:   databases,
		Collections: collections,
		Total:       len(databases),
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	return json.NewEncoder(w).Encode(resp)
}

// handleOGCDatabaseDetail returns metadata for a single database connection.
func handleOGCDatabaseDetail(w http.ResponseWriter, r *http.Request) error {
	vars := mux.Vars(r)
	dbID := vars["database"]
	if dbID == "" {
		dbID = vars["db"]
	}
	if strings.EqualFold(dbID, "items") {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  "Endpoint '/ogc/databases/items' has been removed",
			SrcErr:   errors.New("endpoint removed"),
		}
	}
	if dbID == "" {
		return handleOGCDatabases(w, r)
	}
	if vars == nil {
		vars = make(map[string]string)
	}
	vars["collectionId"] = dbID
	r = mux.SetURLVars(r, vars)
	return handleOGCCollectionDetail(w, r)
}

// handleOGCDatabasesItems returns 404 Not Found as /ogc/databases/items has been removed.
func handleOGCDatabasesItems(w http.ResponseWriter, r *http.Request) error {
	return tileAppError{
		HTTPCode: http.StatusNotFound,
		Message:  "Endpoint '/ogc/databases/items' has been removed",
		SrcErr:   errors.New("endpoint removed"),
	}
}

// handleOGCLayersItemsRemoved returns 404 Not Found as /ogc/collections/layers/items has been removed.
func handleOGCLayersItemsRemoved(w http.ResponseWriter, r *http.Request) error {
	return tileAppError{
		HTTPCode: http.StatusNotFound,
		Message:  "Endpoint '/ogc/collections/layers/items' has been removed",
		SrcErr:   errors.New("endpoint removed"),
	}
}

// handleOGCConnectionsRemoved returns 404 Not Found as /ogc/connections has been removed.
func handleOGCConnectionsRemoved(w http.ResponseWriter, r *http.Request) error {
	return tileAppError{
		HTTPCode: http.StatusNotFound,
		Message:  "Endpoint '/ogc/connections' has been removed. Use '/ogc/collections' to access all spatial tables.",
		SrcErr:   errors.New("endpoint removed"),
	}
}

// handleOGCCollectionsItemsRemoved returns 404 Not Found as /ogc/collections/items has been removed.
func handleOGCCollectionsItemsRemoved(w http.ResponseWriter, r *http.Request) error {
	return tileAppError{
		HTTPCode: http.StatusNotFound,
		Message:  "Endpoint '/ogc/collections/items' has been removed. Use '/ogc/collections' for all collections or '/ogc/collections/{table_id}/items' for table features.",
		SrcErr:   errors.New("endpoint removed"),
	}
}

// handleOGCDatabaseTableInfo returns detailed metadata/info for a database table.
func handleOGCDatabaseTableInfo(w http.ResponseWriter, r *http.Request) error {
	if err := loadLayers(); err != nil {
		return err
	}
	vars := mux.Vars(r)
	if s, ok := vars["schema"]; ok && s == "items" {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  "Endpoint not found",
			SrcErr:   errors.New("invalid path: schema cannot be 'items'"),
		}
	}
	tableID := vars["table_id"]
	if tableID == "" {
		tableID = vars["tableId"]
	}
	if tableID == "" {
		tableID = vars["table_name"]
	}
	if tableID == "" {
		tableID = vars["tableName"]
	}
	if tableID == "" {
		tableID = vars["collectionId"]
	}
	if tableID == "" {
		tableID = vars["recordId"]
	}
	if strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/"), "/items") {
		return handleAPIRecordsItems(w, r)
	}

	if tableID == "" {
		if dbVal, ok := vars["db"]; ok && dbVal != "" {
			if schemaVal, ok2 := vars["schema"]; ok2 && schemaVal != "" {
				tableID = dbVal + "." + schemaVal + "." + vars["table"]
			} else if tableVal, ok3 := vars["table"]; ok3 && tableVal != "" {
				if tableVal == "items" {
					return handleAPIRecordsItems(w, r)
				}
				tableID = dbVal + "." + tableVal
			}
		} else if tableVal, ok := vars["table"]; ok && tableVal != "" {
			if tableVal == "items" {
				return handleAPIRecordsItems(w, r)
			}
			tableID = tableVal
		}
	}

	tableID = strings.TrimSuffix(tableID, ".items")

	layerKey, matchedLayer, _, matchedEntry, resolveErr := resolveLayerAndAdapter(tableID, r)
	if resolveErr != nil || matchedLayer == nil {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  fmt.Sprintf("Table '%s' not found", tableID),
			SrcErr:   fmt.Errorf("table '%s' not found", tableID),
		}
	}

	colID := "collections"
	if strings.Contains(r.URL.Path, "/ogc/databases") {
		colID = "databases"
	}
	feat := buildOGCRecordFeature(r, layerKey, matchedLayer, matchedEntry, colID)
	w.Header().Set("Content-Type", "application/geo+json; charset=utf-8")
	return json.NewEncoder(w).Encode(feat)
}

// -----------------------------------------------------------------------------
// Feature Records API Handlers & Resolvers
// -----------------------------------------------------------------------------

func normalizeLayerIdentifier(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "%") {
		if unescaped, err := url.PathUnescape(raw); err == nil {
			raw = unescaped
		}
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		if u, err := url.Parse(raw); err == nil {
			raw = u.Path
		}
	}
	if strings.Contains(raw, "/items/") {
		parts := strings.Split(raw, "/items/")
		raw = parts[len(parts)-1]
	}

	raw = strings.Trim(raw, "/")
	raw = strings.TrimSuffix(raw, "/items")
	raw = strings.TrimSuffix(raw, "/items/")
	raw = strings.TrimSuffix(raw, ".pbf")
	raw = strings.TrimSuffix(raw, ".mvt")
	raw = strings.TrimSuffix(raw, ".json")
	raw = strings.TrimSuffix(raw, ".html")

	parts := strings.Split(raw, "/")
	if len(parts) >= 4 {
		last3AreCoords := true
		for _, part := range parts[len(parts)-3:] {
			if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
				continue
			}
			if _, err := strconv.Atoi(part); err == nil {
				continue
			}
			last3AreCoords = false
			break
		}
		if last3AreCoords {
			parts = parts[:len(parts)-3]
			raw = strings.Join(parts, "/")
		}
	}

	for {
		changed := false
		if strings.HasPrefix(raw, "tiles/") {
			raw = strings.TrimPrefix(raw, "tiles/")
			changed = true
		} else if strings.HasPrefix(raw, "api/records/") {
			raw = strings.TrimPrefix(raw, "api/records/")
			changed = true
		} else if strings.HasPrefix(raw, "records/") {
			raw = strings.TrimPrefix(raw, "records/")
			changed = true
		} else if strings.HasPrefix(raw, "ogc/connections/") {
			raw = strings.TrimPrefix(raw, "ogc/connections/")
			changed = true
		} else if strings.HasPrefix(raw, "ogc/databases/items/") {
			raw = strings.TrimPrefix(raw, "ogc/databases/items/")
			changed = true
		} else if strings.HasPrefix(raw, "ogc/databases/") {
			raw = strings.TrimPrefix(raw, "ogc/databases/")
			changed = true
		} else if strings.HasPrefix(raw, "ogc/collections/") {
			raw = strings.TrimPrefix(raw, "ogc/collections/")
			changed = true
		}
		if !changed {
			break
		}
	}

	for strings.Contains(raw, "/items/") {
		raw = strings.ReplaceAll(raw, "/items/", "/")
	}
	for strings.Contains(raw, ".items.") {
		raw = strings.ReplaceAll(raw, ".items.", ".")
	}

	raw = strings.ReplaceAll(raw, "/", ".")
	for strings.HasSuffix(raw, ".items") {
		raw = strings.TrimSuffix(raw, ".items")
	}
	return strings.Trim(raw, ".")
}

func resolveLayerAndAdapter(rawIdentifier string, r *http.Request) (string, db.Layer, db.SpatialDatabase, *LayerEntry, error) {
	var colID string
	if r != nil {
		vars := mux.Vars(r)
		if s, ok := vars["schema"]; ok && s == "items" {
			return "", nil, nil, nil, fmt.Errorf("invalid path: schema cannot be 'items'")
		}
		colID = vars["collectionId"]
		if colID == "" {
			colID = vars["database"]
		}
		if colID == "databases" || colID == "connections" || colID == "layers" || colID == "records" || colID == "default" || colID == "collections" {
			colID = ""
		}
		if colID != "" {
			registryMu.RLock()
			_, isDb := registry[colID]
			registryMu.RUnlock()
			if !isDb && globalConnStore != nil {
				if sc, _ := globalConnStore.Get(colID); sc != nil {
					isDb = true
				}
			}
			if !isDb {
				staticDbConfigsMu.RLock()
				for _, sc := range staticDbConfigs {
					if strings.EqualFold(sc.ID, colID) {
						isDb = true
						break
					}
				}
				staticDbConfigsMu.RUnlock()
			}
			if !isDb {
				if rawIdentifier == "" {
					rawIdentifier = colID
				}
				colID = ""
			}
		}
		if rawIdentifier == "" {
			if t, ok := vars["table_id"]; ok && t != "" {
				rawIdentifier = t
			} else if t, ok := vars["table_name"]; ok && t != "" {
				rawIdentifier = t
			} else if t, ok := vars["tableName"]; ok && t != "" {
				rawIdentifier = t
			} else if t, ok := vars["tableId"]; ok && t != "" {
				rawIdentifier = t
			} else if rId, ok := vars["recordId"]; ok && rId != "" {
				rawIdentifier = rId
			} else if l, ok := vars["layer"]; ok && l != "" {
				rawIdentifier = l
			} else if l, ok := vars["name"]; ok && l != "" {
				rawIdentifier = l
			} else if dbVal, ok := vars["db"]; ok && dbVal != "" {
				if schemaVal, ok2 := vars["schema"]; ok2 && schemaVal != "" {
					rawIdentifier = dbVal + "." + schemaVal + "." + vars["table"]
				} else if tableVal, ok3 := vars["table"]; ok3 && tableVal != "" {
					if tableVal == "items" {
						rawIdentifier = dbVal
					} else {
						rawIdentifier = dbVal + "." + tableVal
					}
				}
			} else if tableVal, ok := vars["table"]; ok && tableVal != "" && tableVal != "items" {
				if schemaVal, ok2 := vars["schema"]; ok2 && schemaVal != "" {
					if colID != "" {
						rawIdentifier = colID + "." + schemaVal + "." + tableVal
					} else {
						rawIdentifier = schemaVal + "." + tableVal
					}
				} else if colID != "" {
					rawIdentifier = colID + "." + tableVal
				} else {
					rawIdentifier = tableVal
				}
			} else if l, ok := vars["collectionId"]; ok && l != "" && l != "layers" && l != "default" && l != "records" && l != "databases" && l != "connections" && l != "collections" {
				rawIdentifier = l
			}

			if rawIdentifier == "" {
				q := r.URL.Query()
				for _, paramKey := range []string{"table", "table_url", "url", "layer", "collection", "source", "name"} {
					if val := strings.TrimSpace(q.Get(paramKey)); val != "" {
						rawIdentifier = val
						break
					}
				}
			}
		}
	}

	normID := normalizeLayerIdentifier(rawIdentifier)
	if normID == "" {
		return "", nil, nil, nil, fmt.Errorf("no table or layer specified")
	}

	if err := loadLayers(); err != nil {
		log.Warnf("[Records] loadLayers error during layer resolution: %v", err)
	}

	globalLayersMutex.Lock()
	defer globalLayersMutex.Unlock()

	// 1. If colID is provided, try colID.normID first
	if colID != "" && colID != "layers" && colID != "default" && colID != "records" && !strings.HasPrefix(strings.ToLower(normID), strings.ToLower(colID)+".") {
		scopedKey := colID + "." + normID
		if entry, ok := globalLayerEntries[scopedKey]; ok && entry != nil {
			return scopedKey, entry.Layer, entry.Adapter, entry, nil
		}
		if lyr, ok := globalLayers[scopedKey]; ok && lyr != nil {
			return scopedKey, lyr, globalLayerAdapters[scopedKey], globalLayerEntries[scopedKey], nil
		}
		for k, entry := range globalLayerEntries {
			if strings.EqualFold(k, scopedKey) {
				return k, entry.Layer, entry.Adapter, entry, nil
			}
		}
	}

	// 2. Direct match in globalLayerEntries
	if entry, ok := globalLayerEntries[normID]; ok && entry != nil {
		return normID, entry.Layer, entry.Adapter, entry, nil
	}

	// 3. Direct match in globalLayers
	if lyr, ok := globalLayers[normID]; ok && lyr != nil {
		adapter := globalLayerAdapters[normID]
		entry := globalLayerEntries[normID]
		return normID, lyr, adapter, entry, nil
	}

	// 3. Search across all layers (case-insensitive, table-only, or suffix match)
	normLower := strings.ToLower(normID)
	for k, entry := range globalLayerEntries {
		kLower := strings.ToLower(k)
		if kLower == normLower || strings.HasSuffix(kLower, "."+normLower) {
			return k, entry.Layer, entry.Adapter, entry, nil
		}
		if entry.Table != "" && strings.EqualFold(entry.Table, normID) {
			return k, entry.Layer, entry.Adapter, entry, nil
		}
		if entry.SourceLayer != "" && strings.EqualFold(entry.SourceLayer, normID) {
			return k, entry.Layer, entry.Adapter, entry, nil
		}
		if entry.Schema != "" && entry.Table != "" && strings.EqualFold(entry.Schema+"."+entry.Table, normID) {
			return k, entry.Layer, entry.Adapter, entry, nil
		}
	}

	for k, lyr := range globalLayers {
		kLower := strings.ToLower(k)
		if kLower == normLower || strings.HasSuffix(kLower, "."+normLower) {
			return k, lyr, globalLayerAdapters[k], globalLayerEntries[k], nil
		}
		if lyr.GetName() != "" && strings.EqualFold(lyr.GetName(), normID) {
			return k, lyr, globalLayerAdapters[k], globalLayerEntries[k], nil
		}
		if lyr.GetTable() != "" && strings.EqualFold(lyr.GetTable(), normID) {
			return k, lyr, globalLayerAdapters[k], globalLayerEntries[k], nil
		}
	}

	return "", nil, nil, nil, fmt.Errorf("layer or table '%s' (normalized: '%s') not found", rawIdentifier, normID)
}

func cloneURLValues(v url.Values) url.Values {
	res := make(url.Values, len(v))
	for k, s := range v {
		cp := make([]string, len(s))
		copy(cp, s)
		res[k] = cp
	}
	return res
}

func handleAPIRecordsDispatcher(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	hasTableParam := false
	for _, k := range []string{"table", "table_url", "url", "layer", "collection", "source", "name"} {
		if strings.TrimSpace(q.Get(k)) != "" {
			hasTableParam = true
			break
		}
	}

	if hasTableParam {
		return handleAPIRecordsItems(w, r)
	}

	return handleOGCRecords(w, r)
}

func handleAPIRecordsItems(w http.ResponseWriter, r *http.Request) error {
	vars := mux.Vars(r)
	if s, ok := vars["schema"]; ok && s == "items" {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  "Endpoint not found",
			SrcErr:   errors.New("invalid route: schema cannot be 'items'"),
		}
	}
	if strings.Contains(r.URL.Path, "/items/") && strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/"), "/items") {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  "Endpoint not found",
			SrcErr:   errors.New("invalid route: nested /items/.../items is not supported"),
		}
	}

	layerKey, lyr, adapter, entry, err := resolveLayerAndAdapter("", r)
	if err != nil {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  err.Error(),
			SrcErr:   err,
		}
	}

	q := r.URL.Query()
	// Parse all tile and CQL options with 0 default limit (so lack of limit returns ALL rows)
	opt := db.ParseTileOptions(q, lyr, 0, 0, 0)

	// Additional sortby handling for OGC API syntax (e.g. ?sortby=+name, -id, or col:desc)
	if opt.SortBy == "" {
		sortParam := strings.TrimSpace(q.Get("sortby"))
		if sortParam == "" {
			sortParam = strings.TrimSpace(q.Get("sort_by"))
		}
		if sortParam == "" {
			sortParam = strings.TrimSpace(q.Get("orderby"))
		}
		if sortParam != "" {
			if strings.HasPrefix(sortParam, "-") {
				opt.SortBy = strings.TrimPrefix(sortParam, "-")
				opt.SortOrder = "DESC"
			} else if strings.HasPrefix(sortParam, "+") {
				opt.SortBy = strings.TrimPrefix(sortParam, "+")
				opt.SortOrder = "ASC"
			} else if strings.HasSuffix(strings.ToUpper(sortParam), " DESC") {
				opt.SortBy = strings.TrimSpace(sortParam[:len(sortParam)-5])
				opt.SortOrder = "DESC"
			} else if strings.HasSuffix(strings.ToUpper(sortParam), " ASC") {
				opt.SortBy = strings.TrimSpace(sortParam[:len(sortParam)-4])
				opt.SortOrder = "ASC"
			} else if strings.Contains(sortParam, ":desc") {
				opt.SortBy = strings.TrimSpace(strings.ReplaceAll(sortParam, ":desc", ""))
				opt.SortOrder = "DESC"
			} else if strings.Contains(sortParam, ":asc") {
				opt.SortBy = strings.TrimSpace(strings.ReplaceAll(sortParam, ":asc", ""))
				opt.SortOrder = "ASC"
			} else {
				opt.SortBy = sortParam
				opt.SortOrder = "ASC"
			}
		}
	}

	// Execute feature records query
	resp, err := db.QueryFeatures(r.Context(), adapter, lyr, opt)
	if err != nil {
		log.Errorf("[Records] QueryFeatures failed for layer %s: %v", layerKey, err)
		return tileAppError{
			HTTPCode: http.StatusInternalServerError,
			Message:  fmt.Sprintf("Failed to query features for layer '%s': %v", layerKey, err),
			SrcErr:   err,
		}
	}

	// Build navigational links
	urlBase := serverURLBase(r)
	selfHref := fmt.Sprintf("%s%s", urlBase, r.URL.RequestURI())
	resp.Links = append(resp.Links, db.RecordLink{
		Rel:   "self",
		Type:  "application/geo+json",
		Href:  selfHref,
		Title: fmt.Sprintf("Features of %s", layerKey),
	})

	collHref := fmt.Sprintf("%s/api/records/%s", urlBase, url.PathEscape(layerKey))
	resp.Links = append(resp.Links, db.RecordLink{
		Rel:   "collection",
		Type:  "application/json",
		Href:  collHref,
		Title: fmt.Sprintf("Metadata for %s", layerKey),
	})

	if entry != nil && entry.TileURL != "" {
		resp.Links = append(resp.Links, db.RecordLink{
			Rel:   "tiles",
			Type:  "application/vnd.mapbox-vector-tile",
			Href:  entry.TileURL,
			Title: fmt.Sprintf("Vector tiles for %s", layerKey),
		})
	}

	// Pagination links (next/prev) if limit is active
	if opt.Limit > 0 {
		if opt.Offset+resp.NumberReturned < resp.NumberMatched {
			nextQ := cloneURLValues(q)
			nextQ.Set("offset", strconv.Itoa(opt.Offset+opt.Limit))
			nextQ.Set("limit", strconv.Itoa(opt.Limit))
			resp.Links = append(resp.Links, db.RecordLink{
				Rel:   "next",
				Type:  "application/geo+json",
				Href:  fmt.Sprintf("%s%s?%s", urlBase, r.URL.Path, nextQ.Encode()),
				Title: "Next page of features",
			})
		}
		if opt.Offset > 0 {
			prevOffset := opt.Offset - opt.Limit
			if prevOffset < 0 {
				prevOffset = 0
			}
			prevQ := cloneURLValues(q)
			prevQ.Set("offset", strconv.Itoa(prevOffset))
			prevQ.Set("limit", strconv.Itoa(opt.Limit))
			resp.Links = append(resp.Links, db.RecordLink{
				Rel:   "prev",
				Type:  "application/geo+json",
				Href:  fmt.Sprintf("%s%s?%s", urlBase, r.URL.Path, prevQ.Encode()),
				Title: "Previous page of features",
			})
		}
	}

	w.Header().Set("Content-Type", "application/geo+json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	return json.NewEncoder(w).Encode(resp)
}

func handleAPIRecordsItemDetail(w http.ResponseWriter, r *http.Request) error {
	layerKey, lyr, adapter, _, err := resolveLayerAndAdapter("", r)
	if err != nil {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  err.Error(),
			SrcErr:   err,
		}
	}

	vars := mux.Vars(r)
	recordID := vars["recordId"]
	if recordID == "" {
		return tileAppError{
			HTTPCode: http.StatusBadRequest,
			Message:  "Feature record ID is required",
		}
	}

	q := r.URL.Query()
	opt := db.ParseTileOptions(q, lyr, 0, 0, 0)
	opt.ID = recordID
	opt.IDs = []string{recordID}
	opt.Limit = 1

	resp, err := db.QueryFeatures(r.Context(), adapter, lyr, opt)
	if err != nil {
		return tileAppError{
			HTTPCode: http.StatusInternalServerError,
			Message:  fmt.Sprintf("Failed to query feature '%s': %v", recordID, err),
			SrcErr:   err,
		}
	}

	if len(resp.Features) == 0 {
		return tileAppError{
			HTTPCode: http.StatusNotFound,
			Message:  fmt.Sprintf("Feature '%s' not found in layer '%s'", recordID, layerKey),
		}
	}

	w.Header().Set("Content-Type", "application/geo+json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	return json.NewEncoder(w).Encode(resp.Features[0])
}

