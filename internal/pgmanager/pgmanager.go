// Package pgmanager runs a built-in PostgreSQL server as a child process
// (HeHe-Emby-style): initdb on first use, start, wait ready, ensure the app
// database exists, and stop cleanly on shutdown. When the parent runs as
// root, PostgreSQL runs as the postgres system user (it refuses root).
package pgmanager

import (
	"database/sql"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// Config configures the built-in PostgreSQL instance.
type Config struct {
	DataDir  string // PG data directory (e.g. <config>/pgdata)
	BinDir   string // directory with initdb/postgres; "" = auto-detect
	Port     int    // loopback port (default 5432)
	Password string // password for the hehe superuser
	LogFile  string // postgres stdout/stderr log; "" = discard
	Database string // app database name (default "hehe")
}

// Manager owns the running postgres child process.
type Manager struct {
	cfg Config
	cmd *exec.Cmd
	dsn string
	log *slog.Logger
}

// Start initializes (if needed) and starts PostgreSQL, returning a manager
// and the DSN for the app database.
func Start(cfg Config, log *slog.Logger) (*Manager, string, error) {
	if cfg.Port <= 0 {
		cfg.Port = 5432
	}
	if cfg.Database == "" {
		cfg.Database = "hehe"
	}
	m := &Manager{cfg: cfg, log: log}

	binDir, err := findBinDir(cfg.BinDir)
	if err != nil {
		return nil, "", err
	}
	cred, err := pgCredential()
	if err != nil {
		return nil, "", err
	}

	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, "", err
	}
	if cred != nil {
		// The postgres user must be able to traverse every ancestor of the
		// data dir (config dirs are often 0750 root-owned).
		ensureTraversable(cfg.DataDir)
		if err := chownDir(cfg.DataDir, cred.Uid, cred.Gid); err != nil {
			return nil, "", fmt.Errorf("chown pgdata: %w", err)
		}
	}

	if _, err := os.Stat(filepath.Join(cfg.DataDir, "PG_VERSION")); os.IsNotExist(err) {
		if err := m.initdb(binDir, cred); err != nil {
			return nil, "", err
		}
	}

	if err := m.startServer(binDir, cred); err != nil {
		return nil, "", err
	}
	if err := m.waitReady(); err != nil {
		m.Stop()
		return nil, "", err
	}
	if err := m.ensureDatabase(); err != nil {
		m.Stop()
		return nil, "", err
	}
	m.dsn = m.buildDSN(cfg.Database)
	return m, m.dsn, nil
}

// DSN returns the app database DSN.
func (m *Manager) DSN() string { return m.dsn }

// Stop asks PostgreSQL to shut down (fast) and waits for it.
func (m *Manager) Stop() error {
	if m.cmd == nil || m.cmd.Process == nil {
		return nil
	}
	m.log.Info("stopping built-in postgresql")
	m.cmd.Process.Signal(syscall.SIGINT)
	done := make(chan error, 1)
	go func() { done <- m.cmd.Wait() }()
	select {
	case <-done:
		return nil
	case <-time.After(20 * time.Second):
		m.cmd.Process.Kill()
		<-done
		return fmt.Errorf("postgresql did not stop in time; killed")
	}
}

func (m *Manager) buildDSN(db string) string {
	u := &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword("hehe", m.cfg.Password),
		Host:     net.JoinHostPort("127.0.0.1", strconv.Itoa(m.cfg.Port)),
		Path:     "/" + db,
		RawQuery: "sslmode=disable",
	}
	return u.String()
}

func (m *Manager) initdb(binDir string, cred *syscall.Credential) error {
	m.log.Info("initializing built-in postgresql data directory", "dir", m.cfg.DataDir)
	pwFile, err := os.CreateTemp("", "hehe-pgpw-*")
	if err != nil {
		return err
	}
	defer os.Remove(pwFile.Name())
	if _, err := pwFile.WriteString(m.cfg.Password + "\n"); err != nil {
		return err
	}
	pwFile.Close()
	if cred != nil {
		os.Chown(pwFile.Name(), int(cred.Uid), int(cred.Gid))
	}
	cmd := exec.Command(filepath.Join(binDir, "initdb"),
		"-D", m.cfg.DataDir,
		"-U", "hehe",
		"--encoding=UTF8",
		"--auth-host=scram-sha-256",
		"--auth-local=trust",
		"--pwfile="+pwFile.Name(),
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("initdb: %w: %s", err, tail(string(out), 500))
	}
	return nil
}

func (m *Manager) startServer(binDir string, cred *syscall.Credential) error {
	m.log.Info("starting built-in postgresql", "port", m.cfg.Port, "dir", m.cfg.DataDir)
	cmd := exec.Command(filepath.Join(binDir, "postgres"),
		"-D", m.cfg.DataDir,
		"-p", strconv.Itoa(m.cfg.Port),
		"-c", "listen_addresses=127.0.0.1",
		"-c", "unix_socket_directories="+m.cfg.DataDir,
		"-c", "logging_collector=off",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
	if m.cfg.LogFile != "" {
		os.MkdirAll(filepath.Dir(m.cfg.LogFile), 0o755)
		f, err := os.OpenFile(m.cfg.LogFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err == nil {
			defer f.Close()
			cmd.Stdout = f
			cmd.Stderr = f
		}
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start postgres: %w", err)
	}
	m.cmd = cmd
	return nil
}

func (m *Manager) waitReady() error {
	deadline := time.Now().Add(60 * time.Second)
	dsn := m.buildDSN("postgres")
	for time.Now().Before(deadline) {
		if m.cmd.ProcessState != nil && m.cmd.ProcessState.Exited() {
			return fmt.Errorf("postgresql exited during startup (see %s)", m.cfg.LogFile)
		}
		db, err := sql.Open("pgx", dsn)
		if err == nil {
			err = db.Ping()
			db.Close()
			if err == nil {
				return nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("postgresql did not become ready in 60s (see %s)", m.cfg.LogFile)
}

func (m *Manager) ensureDatabase() error {
	db, err := sql.Open("pgx", m.buildDSN("postgres"))
	if err != nil {
		return err
	}
	defer db.Close()
	var exists bool
	err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)`, m.cfg.Database).Scan(&exists)
	if err != nil {
		return fmt.Errorf("check database: %w", err)
	}
	if exists {
		return nil
	}
	// Database name is our own constant/config value; quote it safely.
	if _, err := db.Exec(`CREATE DATABASE "` + m.cfg.Database + `"`); err != nil {
		return fmt.Errorf("create database: %w", err)
	}
	return nil
}

func findBinDir(configured string) (string, error) {
	if configured != "" {
		if fileExists(filepath.Join(configured, "initdb")) {
			return configured, nil
		}
		return "", fmt.Errorf("pg_bin_dir %s does not contain initdb", configured)
	}
	if p, err := exec.LookPath("initdb"); err == nil {
		return filepath.Dir(p), nil
	}
	for _, pattern := range []string{"/usr/libexec/postgresql*/initdb", "/usr/lib/postgresql/*/bin/initdb", "/usr/local/pgsql/bin/initdb"} {
		matches, _ := filepath.Glob(pattern)
		if len(matches) > 0 {
			return filepath.Dir(matches[len(matches)-1]), nil
		}
	}
	return "", fmt.Errorf("postgresql binaries not found (install postgresql or set pg_bin_dir)")
}

// pgCredential returns credentials for the postgres system user when we run
// as root (postgres refuses to run as root); nil means run as ourselves.
func pgCredential() (*syscall.Credential, error) {
	if os.Geteuid() != 0 {
		return nil, nil
	}
	u, err := user.Lookup("postgres")
	if err != nil {
		return nil, fmt.Errorf("running as root but no postgres system user exists; create one or run as non-root")
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return nil, err
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return nil, err
	}
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}, nil
}

func chownDir(dir string, uid, gid uint32) error {
	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Chown(path, int(uid), int(gid))
	})
}

// ensureTraversable adds others-execute to every ancestor of dir so the
// postgres user can reach the data directory.
func ensureTraversable(dir string) {
	for p := filepath.Dir(dir); ; p = filepath.Dir(p) {
		if info, err := os.Stat(p); err == nil && info.Mode().Perm()&0o001 == 0 {
			os.Chmod(p, info.Mode().Perm()|0o001)
		}
		if p == "/" || p == "." {
			break
		}
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
