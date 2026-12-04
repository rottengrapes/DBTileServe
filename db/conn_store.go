package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	_ "modernc.org/sqlite"
)

// StoredConnection represents a persisted dynamic database connection.
type StoredConnection struct {
	ID               string    `json:"id"`
	Type             string    `json:"type"`
	ConnectionString string    `json:"connection_string"`
	PayloadJSON      string    `json:"payload_json,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// ConnectionStore manages persistence of dynamic database connections in SQLite.
type ConnectionStore struct {
	mu         sync.Mutex
	db         *sql.DB
	dbPath     string
	backupPath string
}

// NewConnectionStore creates or opens the SQLite dynamic connection database.
func NewConnectionStore(dbPath string) (*ConnectionStore, error) {
	if dbPath == "" {
		dbPath = "./data/connections.db"
	}

	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create directory for connections db at %s: %w", dir, err)
	}

	// Open SQLite database using modernc.org/sqlite (pure Go, CGO_ENABLED=0 compatible)
	sqldb, err := sql.Open("sqlite", dbPath)
	if err != nil {
		sqldb, err = sql.Open("sqlite3", dbPath)
		if err != nil {
			return nil, fmt.Errorf("failed to open sqlite database at %s: %w", dbPath, err)
		}
	}

	// SQLite concurrency configuration: single connection prevents "database is locked" errors
	sqldb.SetMaxOpenConns(1)

	// Set SQLite pragmas for optimal reliability and concurrent safety
	_, _ = sqldb.Exec("PRAGMA journal_mode = WAL;")
	_, _ = sqldb.Exec("PRAGMA busy_timeout = 5000;")
	_, _ = sqldb.Exec("PRAGMA synchronous = NORMAL;")

	// Create table if it doesn't exist
	schema := `
	CREATE TABLE IF NOT EXISTS dynamic_connections (
		id TEXT PRIMARY KEY,
		type TEXT NOT NULL,
		connection_string TEXT NOT NULL,
		payload_json TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
		updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_dynamic_connections_type ON dynamic_connections(type);
	CREATE TABLE IF NOT EXISTS server_settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL,
		updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
	);
	`
	if _, err := sqldb.Exec(schema); err != nil {
		sqldb.Close()
		return nil, fmt.Errorf("failed to initialize sqlite schema in %s: %w", dbPath, err)
	}

	store := &ConnectionStore{
		db:         sqldb,
		dbPath:     dbPath,
		backupPath: filepath.Join(dir, "connections.backup.json"),
	}

	// If SQLite is empty, check if backup JSON exists to restore from
	store.restoreFromBackupIfEmpty()

	return store, nil
}

func (s *ConnectionStore) restoreFromBackupIfEmpty() {
	s.mu.Lock()
	defer s.mu.Unlock()

	var count int
	row := s.db.QueryRow("SELECT COUNT(*) FROM dynamic_connections")
	if err := row.Scan(&count); err != nil || count > 0 {
		return
	}

	data, err := os.ReadFile(s.backupPath)
	if err != nil || len(data) == 0 {
		return
	}

	var conns []StoredConnection
	if err := json.Unmarshal(data, &conns); err != nil {
		log.Warnf("Could not parse connections backup JSON at %s: %v", s.backupPath, err)
		return
	}

	for _, c := range conns {
		_, _ = s.db.Exec(`
			INSERT OR REPLACE INTO dynamic_connections (id, type, connection_string, payload_json, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)`,
			c.ID, c.Type, c.ConnectionString, c.PayloadJSON, c.CreatedAt, c.UpdatedAt,
		)
	}
	log.Infof("Restored %d dynamic connections from backup JSON to SQLite db", len(conns))
}

// Save persists or updates a dynamic connection in the SQLite database.
func (s *ConnectionStore) Save(conn StoredConnection) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if conn.ID == "" {
		return errors.New("connection ID cannot be empty")
	}
	if conn.Type == "" {
		return errors.New("connection type cannot be empty")
	}
	if conn.ConnectionString == "" {
		return errors.New("connection string cannot be empty")
	}

	query := `
	INSERT INTO dynamic_connections (id, type, connection_string, payload_json, updated_at)
	VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)
	ON CONFLICT(id) DO UPDATE SET
		type = excluded.type,
		connection_string = excluded.connection_string,
		payload_json = excluded.payload_json,
		updated_at = CURRENT_TIMESTAMP;`

	_, err := s.db.Exec(query, conn.ID, conn.Type, conn.ConnectionString, conn.PayloadJSON)
	if err != nil {
		return fmt.Errorf("failed to save connection to sqlite: %w", err)
	}

	s.syncBackupLocked()
	return nil
}

// Delete removes a dynamic connection from the SQLite database.
func (s *ConnectionStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	cleanID := strings.TrimSpace(id)
	_, err := s.db.Exec("DELETE FROM dynamic_connections WHERE id = ? OR LOWER(TRIM(id)) = LOWER(?)", cleanID, strings.ToLower(cleanID))
	if err != nil {
		return fmt.Errorf("failed to delete connection '%s' from sqlite: %w", cleanID, err)
	}

	s.syncBackupLocked()

	// Also purge directly from backup file if present
	if backupData, bErr := os.ReadFile(s.backupPath); bErr == nil && len(backupData) > 0 {
		var backupConns []StoredConnection
		if jErr := json.Unmarshal(backupData, &backupConns); jErr == nil {
			var filtered []StoredConnection
			for _, bc := range backupConns {
				if !strings.EqualFold(strings.TrimSpace(bc.ID), cleanID) {
					filtered = append(filtered, bc)
				}
			}
			if len(filtered) != len(backupConns) {
				if bBytes, mErr := json.MarshalIndent(filtered, "", "  "); mErr == nil {
					_ = os.WriteFile(s.backupPath, bBytes, 0644)
				}
			}
		}
	}

	return nil
}

// GetAll retrieves all dynamic connections saved in the SQLite database.
func (s *ConnectionStore) GetAll() ([]StoredConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.Query(`SELECT id, type, connection_string, payload_json, created_at, updated_at FROM dynamic_connections ORDER BY created_at ASC`)
	if err != nil {
		if backupData, bErr := os.ReadFile(s.backupPath); bErr == nil && len(backupData) > 0 {
			var backupConns []StoredConnection
			if jErr := json.Unmarshal(backupData, &backupConns); jErr == nil {
				log.Warnf("Recovered %d connections from backup JSON after SQLite query error: %v", len(backupConns), err)
				return backupConns, nil
			}
		}
		return nil, fmt.Errorf("failed to query dynamic_connections: %w", err)
	}
	defer rows.Close()

	var result []StoredConnection
	for rows.Next() {
		var c StoredConnection
		var rawCreated, rawUpdated interface{}

		if err := rows.Scan(&c.ID, &c.Type, &c.ConnectionString, &c.PayloadJSON, &rawCreated, &rawUpdated); err != nil {
			log.Warnf("Failed to scan dynamic connection row: %v", err)
			continue
		}

		c.CreatedAt = parseTimeFlex(rawCreated)
		c.UpdatedAt = parseTimeFlex(rawUpdated)
		result = append(result, c)
	}

	return result, nil
}

// Get retrieves a single dynamic connection by ID from the SQLite database.
func (s *ConnectionStore) Get(id string) (*StoredConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cleanID := strings.TrimSpace(id)
	var c StoredConnection
	var rawCreated, rawUpdated interface{}
	err := s.db.QueryRow(`SELECT id, type, connection_string, payload_json, created_at, updated_at FROM dynamic_connections WHERE id = ? OR LOWER(TRIM(id)) = LOWER(?) LIMIT 1`, cleanID, strings.ToLower(cleanID)).Scan(
		&c.ID, &c.Type, &c.ConnectionString, &c.PayloadJSON, &rawCreated, &rawUpdated,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	c.CreatedAt = parseTimeFlex(rawCreated)
	c.UpdatedAt = parseTimeFlex(rawUpdated)
	return &c, nil
}

// Update updates an existing dynamic connection, supporting ID rename.
func (s *ConnectionStore) Update(oldID string, conn StoredConnection) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if conn.ID == "" {
		return errors.New("connection ID cannot be empty")
	}
	if conn.Type == "" {
		return errors.New("connection type cannot be empty")
	}
	if conn.ConnectionString == "" {
		return errors.New("connection string cannot be empty")
	}

	cleanOld := strings.TrimSpace(oldID)
	cleanNew := strings.TrimSpace(conn.ID)

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if cleanOld != "" && !strings.EqualFold(cleanOld, cleanNew) {
		_, _ = tx.Exec("DELETE FROM dynamic_connections WHERE id = ? OR LOWER(TRIM(id)) = LOWER(?)", cleanOld, strings.ToLower(cleanOld))
	}

	query := `
	INSERT INTO dynamic_connections (id, type, connection_string, payload_json, updated_at)
	VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)
	ON CONFLICT(id) DO UPDATE SET
		type = excluded.type,
		connection_string = excluded.connection_string,
		payload_json = excluded.payload_json,
		updated_at = CURRENT_TIMESTAMP;`

	if _, err := tx.Exec(query, cleanNew, conn.Type, conn.ConnectionString, conn.PayloadJSON); err != nil {
		return fmt.Errorf("failed to update connection in sqlite: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return err
	}

	s.syncBackupLocked()
	return nil
}

func (s *ConnectionStore) syncBackupLocked() {
	rows, err := s.db.Query(`SELECT id, type, connection_string, payload_json, created_at, updated_at FROM dynamic_connections ORDER BY created_at ASC`)
	if err != nil {
		return
	}
	defer rows.Close()

	var list []StoredConnection
	for rows.Next() {
		var c StoredConnection
		var rawCreated, rawUpdated interface{}
		if err := rows.Scan(&c.ID, &c.Type, &c.ConnectionString, &c.PayloadJSON, &rawCreated, &rawUpdated); err == nil {
			c.CreatedAt = parseTimeFlex(rawCreated)
			c.UpdatedAt = parseTimeFlex(rawUpdated)
			list = append(list, c)
		}
	}

	bytes, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}

	_ = os.WriteFile(s.backupPath, bytes, 0644)
}

// Close closes the SQLite database connection.
func (s *ConnectionStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

// SaveSettings persists key-value configuration settings to SQLite.
func (s *ConnectionStore) SaveSettings(settings map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare("INSERT OR REPLACE INTO server_settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)")
	if err != nil {
		return err
	}
	defer stmt.Close()

	for k, v := range settings {
		if _, err := stmt.Exec(k, v); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// GetSettings retrieves all stored configuration settings from SQLite.
func (s *ConnectionStore) GetSettings() (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.Query("SELECT key, value FROM server_settings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err == nil {
			result[k] = v
		}
	}
	return result, nil
}

func parseTimeFlex(val interface{}) time.Time {
	if val == nil {
		return time.Now()
	}
	switch v := val.(type) {
	case time.Time:
		return v
	case string:
		formats := []string{
			"2006-01-02 15:04:05",
			time.RFC3339,
			"2006-01-02T15:04:05Z",
			"2006-01-02 15:04:05.999999999-07:00",
			"2006-01-02",
		}
		for _, f := range formats {
			if t, err := time.Parse(f, v); err == nil {
				return t
			}
		}
	case []byte:
		return parseTimeFlex(string(v))
	}
	return time.Now()
}
