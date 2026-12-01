package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadDefaultsAndEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HEHE_CONFIG_DIR", dir)
	t.Setenv("HEHE_SERVER_ADDR", ":9999")
	t.Setenv("HEHE_MEMORY_LIMIT_MB", "512")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ServerAddr != ":9999" {
		t.Errorf("ServerAddr = %q, want :9999", cfg.ServerAddr)
	}
	if cfg.MemoryLimitMB != 512 || cfg.EffectiveMemoryLimitMB() != 512 {
		t.Errorf("MemoryLimitMB = %d/%d, want 512", cfg.MemoryLimitMB, cfg.EffectiveMemoryLimitMB())
	}
	if cfg.DBPath != filepath.Join(dir, "hehe.db") {
		t.Errorf("DBPath = %q", cfg.DBPath)
	}
}

func TestLoadFileThenEnvWins(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"server_addr":":1111","server_name":"FromFile"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEHE_CONFIG_DIR", dir)
	t.Setenv("HEHE_SERVER_ADDR", ":2222")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ServerAddr != ":2222" {
		t.Errorf("env should win, got %q", cfg.ServerAddr)
	}
	if cfg.ServerName != "FromFile" {
		t.Errorf("ServerName = %q, want FromFile", cfg.ServerName)
	}
}
