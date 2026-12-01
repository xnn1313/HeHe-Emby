// Package config loads nova-server configuration from a JSON file in the
// config directory, with environment variables taking precedence.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config is the full server configuration for M0.
type Config struct {
	// ConfigDir holds the database, logs and setup_code.txt.
	ConfigDir string `json:"-"`
	// ServerAddr is the listen address, e.g. ":8096".
	ServerAddr string `json:"server_addr"`
	// ServerName is shown to clients.
	ServerName string `json:"server_name"`
	// DBPath is the SQLite file path; empty means <ConfigDir>/nova.db.
	DBPath string `json:"db_path"`
	// Database selects the backend: sqlite | builtin | external.
	Database string `json:"database"`
	// PGDSN is the external PostgreSQL DSN (database=external).
	PGDSN string `json:"pg_dsn"`
	// PGPort is the loopback port for built-in PostgreSQL.
	PGPort int `json:"pg_port"`
	// PGDataDir is the built-in PostgreSQL data dir; empty = <ConfigDir>/pgdata.
	PGDataDir string `json:"pg_data_dir"`
	// PGBinDir optionally points at initdb/postgres binaries.
	PGBinDir string `json:"pg_bin_dir"`
	// LogLevel is the global level: debug|info|warn|error.
	LogLevel string `json:"log_level"`
	// LogModules overrides the level per module name.
	LogModules map[string]string `json:"log_modules"`
	// MemoryLimitMB is the Go soft memory limit; 0 means auto (2048 MB).
	MemoryLimitMB int `json:"memory_limit_mb"`
	// SessionTTLDays is how long a login session stays valid.
	SessionTTLDays int `json:"session_ttl_days"`
}

// Default returns the built-in defaults.
func Default() *Config {
	return &Config{
		ServerAddr:     ":8096",
		ServerName:     "NovaServer",
		Database:       "sqlite",
		PGPort:         5432,
		LogLevel:       "info",
		LogModules:     map[string]string{},
		MemoryLimitMB:  0,
		SessionTTLDays: 30,
	}
}

// Load reads <dir>/config.json if present, then applies NOVA_* env overrides.
// dir comes from NOVA_CONFIG_DIR or defaults to ./config.
func Load() (*Config, error) {
	cfg := Default()
	dir := os.Getenv("NOVA_CONFIG_DIR")
	if dir == "" {
		dir = "config"
	}
	cfg.ConfigDir = dir

	path := filepath.Join(dir, "config.json")
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	if v := os.Getenv("NOVA_SERVER_ADDR"); v != "" {
		cfg.ServerAddr = v
	}
	if v := os.Getenv("NOVA_SERVER_NAME"); v != "" {
		cfg.ServerName = v
	}
	if v := os.Getenv("NOVA_DB_PATH"); v != "" {
		cfg.DBPath = v
	}
	if v := os.Getenv("NOVA_DATABASE"); v != "" {
		cfg.Database = v
	}
	if v := os.Getenv("NOVA_PG_DSN"); v != "" {
		cfg.PGDSN = v
	}
	if v := os.Getenv("NOVA_PG_PORT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("NOVA_PG_PORT: %w", err)
		}
		cfg.PGPort = n
	}
	if v := os.Getenv("NOVA_PG_DATA_DIR"); v != "" {
		cfg.PGDataDir = v
	}
	if v := os.Getenv("NOVA_PG_BIN_DIR"); v != "" {
		cfg.PGBinDir = v
	}
	if v := os.Getenv("NOVA_LOG_LEVEL"); v != "" {
		cfg.LogLevel = strings.ToLower(v)
	}
	if v := os.Getenv("NOVA_MEMORY_LIMIT_MB"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("NOVA_MEMORY_LIMIT_MB: %w", err)
		}
		cfg.MemoryLimitMB = n
	}
	if cfg.DBPath == "" {
		cfg.DBPath = filepath.Join(dir, "nova.db")
	}
	if cfg.Database == "" {
		cfg.Database = "sqlite"
	}
	if cfg.PGPort <= 0 {
		cfg.PGPort = 5432
	}
	if cfg.PGDataDir == "" {
		cfg.PGDataDir = filepath.Join(dir, "pgdata")
	}
	if cfg.SessionTTLDays <= 0 {
		cfg.SessionTTLDays = 30
	}
	return cfg, nil
}

// Save writes the config back to <ConfigDir>/config.json (0600: the file may
// contain an external PostgreSQL DSN with a password).
func (c *Config) Save() error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(c.ConfigDir, "config.json"), append(data, '\n'), 0o600)
}

// PGPasswordPath is where the built-in PostgreSQL password is stored.
func (c *Config) PGPasswordPath() string {
	return filepath.Join(c.ConfigDir, "pg_password.txt")
}

// SetupCodePath is where the one-time initialization code is written.
func (c *Config) SetupCodePath() string {
	return filepath.Join(c.ConfigDir, "setup_code.txt")
}

// EffectiveMemoryLimitMB resolves 0 (auto) to the default 2048 MB.
func (c *Config) EffectiveMemoryLimitMB() int {
	if c.MemoryLimitMB <= 0 {
		return 2048
	}
	return c.MemoryLimitMB
}
