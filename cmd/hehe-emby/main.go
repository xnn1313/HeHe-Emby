// Command hehe-emby runs the HeHe-Emby-style independent media server (M0 skeleton).
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/auth"
	"hehe-emby/internal/backup"
	"hehe-emby/internal/config"
	"hehe-emby/internal/cover"
	"hehe-emby/internal/fingerprint"
	"hehe-emby/internal/library"
	"hehe-emby/internal/logging"
	"hehe-emby/internal/memlimit"
	"hehe-emby/internal/notify"
	"hehe-emby/internal/pgmanager"
	"hehe-emby/internal/playstate"
	"hehe-emby/internal/plugins"
	"hehe-emby/internal/ratelimit"
	"hehe-emby/internal/ratings"
	"hehe-emby/internal/scheduler"
	"hehe-emby/internal/scrape"
	"hehe-emby/internal/settings"
	"hehe-emby/internal/store"
	"hehe-emby/internal/tgbot"
	"hehe-emby/internal/unhandled"
	"hehe-emby/internal/web"
)

const version = "0.26.7"

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.ConfigDir, 0o755); err != nil {
		return err
	}
	if dir := filepath.Dir(cfg.DBPath); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	logs, err := logging.NewWithFile(cfg.LogLevel, cfg.LogModules, filepath.Join(cfg.ConfigDir, "logs", "hehe.log"))
	if err != nil {
		return err
	}
	log := logs.Logger("main")
	log.Info("hehe-emby starting", "version", version, "addr", cfg.ServerAddr, "config_dir", cfg.ConfigDir)

	// Pending restore (staged from the admin UI): SQLite swaps the DB file
	// before opening; PostgreSQL applies its dump after the server starts.
	pendingInfo := backup.PendingRestoreInfo(cfg.ConfigDir)
	pendingRestore := backup.PendingRestore(cfg.ConfigDir)
	selectiveRestore := pendingInfo != nil && len(pendingInfo.Categories) > 0
	restoreErr := error(nil)
	restoreApplied := false
	if pendingRestore != "" && !selectiveRestore && cfg.Database != "builtin" && cfg.Database != "external" {
		if err := applySQLiteRestore(cfg, pendingRestore, log); err != nil {
			log.Error("restore failed, continuing with current database", "err", err)
			restoreErr = err
		} else {
			restoreApplied = true
		}
	}

	dbm := &dbManager{cfg: cfg, log: logs.Logger("pg")}
	st, err := dbm.open(cfg.Database, cfg.PGDSN)
	if err != nil {
		return err
	}
	holder := store.NewHolder(st)
	if selectiveRestore {
		// Batch 7: category restore touches only the selected tables.
		if err := applySelectiveRestore(cfg, holder, pendingInfo, log); err != nil {
			log.Error("selective restore failed, continuing", "err", err)
			restoreErr = err
		} else {
			restoreApplied = true
		}
		backup.WriteRestoreResult(cfg.ConfigDir, backup.RestoreResult{
			Backup: pendingInfo.Name, Categories: pendingInfo.Categories,
			OK: restoreErr == nil, Error: errString(restoreErr),
		})
		os.Remove(filepath.Join(cfg.ConfigDir, "restore-pending.json"))
	} else if pendingRestore != "" && (cfg.Database == "builtin" || cfg.Database == "external") {
		if err := applyPGRestore(cfg, dbm, pendingRestore, log); err != nil {
			log.Error("postgres restore failed, continuing with current database", "err", err)
			restoreErr = err
		} else {
			restoreApplied = true
		}
	}
	defer func() {
		holder.Get().Close()
		dbm.stopPG()
	}()

	if pendingRestore != "" && !selectiveRestore {
		backup.WriteRestoreResult(cfg.ConfigDir, backup.RestoreResult{
			Backup: filepath.Base(pendingRestore), OK: restoreErr == nil,
			Error: errString(restoreErr),
		})
	}
	_ = restoreApplied

	// Memory limit: settings table wins over config file after first change.
	mb := cfg.EffectiveMemoryLimitMB()
	if v, err := holder.Get().GetSetting("memory_limit_mb"); err == nil && v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			mb = n
		}
	}
	memlimit.Apply(mb)
	log.Info("memory limit applied", "mb", mb)

	authSvc := auth.NewService(holder, cfg.SetupCodePath(), time.Duration(cfg.SessionTTLDays)*24*time.Hour)
	if code, err := authSvc.EnsureSetupCode(); err != nil {
		return err
	} else if code != "" {
		log.Info("first run: open the web UI and enter this setup code", "setup_code", code, "file", cfg.SetupCodePath())
	}

	// Batch 3: record restart-apply setting values as booted, so the
	// settings UI can flag pending-restart changes.
	settings.SnapshotBoot(holder)

	libSvc := library.NewService(holder)
	libSvc.MetadataDir = filepath.Join(cfg.ConfigDir, "metadata")
	libSvc.ImageCacheDir = filepath.Join(cfg.ConfigDir, "imagecache")
	scrapeSvc := scrape.NewService(holder, libSvc, filepath.Join(cfg.ConfigDir, "metadata"), log)
	ratingsSvc := ratings.NewService(holder, libSvc, logs.Logger("ratings"))
	coverSvc := cover.NewService(holder, libSvc, filepath.Join(cfg.ConfigDir, "metadata"), logs.Logger("cover"))
	fingerprintSvc := fingerprint.NewService(holder, libSvc, logs.Logger("fingerprint"))
	pluginMgr := plugins.NewManager(holder, cfg.ConfigDir, logs.Logger("plugins"))
	notifySvc := notify.NewService(holder, logs.Logger("notify"))
	notifySvc.OnEvent = pluginMgr.Dispatch
	pluginMgr.StartEnabled()
	backupSvc := backup.NewService(cfg.ConfigDir, version, func(tmpPath string) (string, error) {
		return dbm.snapshot(holder, tmpPath)
	}, logs.Logger("backup"))
	activitySvc := activity.NewService(holder, logs.Logger("activity"))
	activitySvc.OnEvent = notifySvc.HandleActivity
	schedSvc := scheduler.NewService(holder, func(ctx context.Context, kind string, libraryID int64, progress func(int)) (string, error) {
		return runScheduledTask(ctx, kind, libraryID, progress, libSvc, scrapeSvc, backupSvc, notifySvc, activitySvc, holder, log, coverSvc)
	}, logs.Logger("scheduler"))
	playState := playstate.New()
	startedAt := time.Now()
	tgBot := tgbot.New(holder, notifySvc, tgbot.Deps{
		Status: func() string {
			libs, _ := libSvc.ListLibraries()
			total := 0
			for _, l := range libs {
				total += l.ItemCount
			}
			return fmt.Sprintf("HeHe-Emby %s\n运行 %s\n数据库 %s\n媒体库 %d 个，条目 %d\n正在播放 %d 路",
				version, time.Since(startedAt).Round(time.Second), dbm.kind(), len(libs), total, len(playState.All()))
		},
		Playing: func() string {
			all := playState.All()
			if len(all) == 0 {
				return "当前无人播放"
			}
			lines := []string{}
			for _, e := range all {
				lines = append(lines, fmt.Sprintf("%s 正在播放 %s", e.UserName, e.ItemName))
			}
			return strings.Join(lines, "\n")
		},
		Libraries: func() string {
			libs, err := libSvc.ListLibraries()
			if err != nil {
				return "读取失败：" + err.Error()
			}
			lines := []string{}
			for _, l := range libs {
				lines = append(lines, fmt.Sprintf("#%d %s（%s，%d 项）", l.ID, l.Name, l.Type, l.ItemCount))
			}
			if len(lines) == 0 {
				return "还没有媒体库"
			}
			return strings.Join(lines, "\n")
		},
		Tasks: func() string {
			tasks, err := schedSvc.ListTasks()
			if err != nil {
				return "读取失败：" + err.Error()
			}
			lines := []string{}
			for _, t := range tasks {
				state := "停用"
				if t.Enabled {
					state = "启用"
				}
				lines = append(lines, fmt.Sprintf("#%d %s（%s，每 %d 分钟，%s）", t.ID, t.Name, t.Kind, t.IntervalMinutes, state))
			}
			if len(lines) == 0 {
				return "没有计划任务"
			}
			return strings.Join(lines, "\n")
		},
		Search: func(query string) string {
			items, _, err := libSvc.ListItems(library.ListQuery{Search: query, Limit: 10})
			if err != nil {
				return "搜索失败：" + err.Error()
			}
			if len(items) == 0 {
				return "没搜到「" + query + "」"
			}
			lines := []string{}
			for _, it := range items {
				lines = append(lines, fmt.Sprintf("#%d %s（%d）", it.ID, it.Name, it.Year))
			}
			return strings.Join(lines, "\n")
		},
		Users: func() string {
			users, err := authSvc.ListUsers()
			if err != nil {
				return "读取失败：" + err.Error()
			}
			lines := []string{}
			for _, u := range users {
				tag := ""
				if u.IsAdmin {
					tag += " 管理员"
				}
				if u.Disabled {
					tag += " 已禁用"
				}
				lines = append(lines, fmt.Sprintf("#%d %s%s", u.ID, u.Name, tag))
			}
			return strings.Join(lines, "\n")
		},
		Scan: func(libraryID int64) (string, error) {
			return runScheduledTask(context.Background(), scheduler.KindScan, libraryID, func(int) {}, libSvc, scrapeSvc, backupSvc, notifySvc, activitySvc, holder, log, coverSvc)
		},
		Backup: func() (string, error) {
			return runScheduledTask(context.Background(), scheduler.KindBackup, 0, func(int) {}, libSvc, scrapeSvc, backupSvc, notifySvc, activitySvc, holder, log, coverSvc)
		},
		Restart: func() { os.Exit(0) },
	}, logs.Logger("tgbot"))

	handler := web.NewHandler(web.Deps{
		Version:     version,
		ServerName:  cfg.ServerName,
		ConfigDir:   cfg.ConfigDir,
		Auth:        authSvc,
		Library:     libSvc,
		Scrape:      scrapeSvc,
		Ratings:     ratingsSvc,
		Cover:       coverSvc,
		Fingerprint: fingerprintSvc,
		Plugins:     pluginMgr,
		Scheduler:   schedSvc,
		Activity:    activitySvc,
		Backup:      backupSvc,
		Notify:      notifySvc,
		PlayState:   playState,
		Store:       holder,
		SwitchDB: func(choice, dsn string) error {
			newStore, err := dbm.open(choice, dsn)
			if err != nil {
				return err
			}
			old := holder.Swap(newStore)
			cfg.Database = choice
			if choice == "external" {
				cfg.PGDSN = dsn
			}
			if err := cfg.Save(); err != nil {
				log.Error("save config after db switch", "err", err)
			}
			old.Close()
			log.Info("database switched", "database", dbm.kind())
			return nil
		},
		DBKind:    dbm.kind,
		Logs:      logs,
		Limiter:   ratelimit.New(),
		Unhandled: unhandled.New(),
		StartedAt: startedAt,
	})

	srv := &http.Server{
		Addr:              cfg.ServerAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go activitySvc.Start(ctx)
	go notifySvc.Start(ctx)
	go schedSvc.Start(ctx)
	go tgBot.Start(ctx)
	go sampleMetrics(ctx, holder, log)
	activitySvc.Emit(activity.TypeSystemStarted, "", "system", "",
		map[string]any{"version": version})
	if restoreApplied {
		activitySvc.Emit(activity.TypeBackupRestored, "", "system", pendingRestore,
			map[string]any{"name": pendingRestore, "applied": true})
	} else if restoreErr != nil {
		activitySvc.Emit(activity.TypeBackupFailed, "", "system", pendingRestore,
			map[string]any{"name": pendingRestore, "error": restoreErr.Error(), "stage": "restore-apply"})
	}
	go func() {
		<-ctx.Done()
		pluginMgr.StopAll()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}()

	log.Info("listening", "addr", cfg.ServerAddr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	log.Info("shutdown complete")
	return nil
}

// dbManager opens stores per database choice and owns the built-in
// PostgreSQL process (if any).
type dbManager struct {
	cfg *config.Config
	log *slog.Logger
	pg  *pgmanager.Manager
}

func (m *dbManager) kind() string {
	switch m.cfg.Database {
	case "builtin":
		return "postgres-builtin"
	case "external":
		return "postgres-external"
	default:
		return "sqlite"
	}
}

func (m *dbManager) open(choice, dsn string) (*store.Store, error) {
	switch choice {
	case "", "sqlite":
		return store.OpenSQLite(m.cfg.DBPath)
	case "external":
		if dsn == "" {
			return nil, fmt.Errorf("external PostgreSQL requires a DSN")
		}
		return store.OpenPostgres(dsn)
	case "builtin":
		if m.pg != nil {
			return store.OpenPostgres(m.pg.DSN())
		}
		pw, err := m.pgPassword()
		if err != nil {
			return nil, err
		}
		mgr, pgDSN, err := pgmanager.Start(pgmanager.Config{
			DataDir:  m.cfg.PGDataDir,
			BinDir:   m.cfg.PGBinDir,
			Port:     m.cfg.PGPort,
			Password: pw,
			LogFile:  filepath.Join(m.cfg.ConfigDir, "logs", "postgres.log"),
		}, m.log)
		if err != nil {
			return nil, err
		}
		m.pg = mgr
		st, err := store.OpenPostgres(pgDSN)
		if err != nil {
			m.stopPG()
			return nil, err
		}
		return st, nil
	default:
		return nil, fmt.Errorf("unknown database %q (sqlite, builtin or external)", choice)
	}
}

func (m *dbManager) stopPG() {
	if m.pg != nil {
		m.pg.Stop()
		m.pg = nil
	}
}

// pgPassword reads or generates the built-in PostgreSQL password.
func (m *dbManager) pgPassword() (string, error) {
	path := m.cfg.PGPasswordPath()
	if data, err := os.ReadFile(path); err == nil {
		if pw := strings.TrimSpace(string(data)); pw != "" {
			return pw, nil
		}
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	pw := hex.EncodeToString(buf)
	if err := os.WriteFile(path, []byte(pw+"\n"), 0o600); err != nil {
		return "", err
	}
	return pw, nil
}

// --- backup snapshots & restore (M4) ---

// snapshot writes a database snapshot to tmpPath.
func (m *dbManager) snapshot(holder *store.Holder, tmpPath string) (string, error) {
	st := holder.Get()
	if st.Dialect().IsPostgres() {
		bin, err := findPGBin("pg_dump", m.cfg.PGBinDir)
		if err != nil {
			return "", err
		}
		dsn := m.cfg.PGDSN
		if m.pg != nil {
			dsn = m.pg.DSN()
		}
		cmd := exec.Command(bin, "--clean", "--if-exists", "-f", tmpPath, dsn)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("pg_dump: %v: %s", err, string(out))
		}
		return "postgres", nil
	}
	escaped := strings.ReplaceAll(tmpPath, "'", "''")
	if _, err := st.DB.Exec(`VACUUM INTO '` + escaped + `'`); err != nil {
		return "", err
	}
	return "sqlite", nil
}

func findPGBin(name, binDir string) (string, error) {
	if binDir != "" {
		p := filepath.Join(binDir, name)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	for _, pattern := range []string{
		"/usr/lib/postgresql/*/bin/" + name,
		"/usr/libexec/postgresql*/" + name,
		"/usr/local/pgsql/bin/" + name,
	} {
		if matches, _ := filepath.Glob(pattern); len(matches) > 0 {
			return matches[len(matches)-1], nil
		}
	}
	return "", fmt.Errorf("%s not found", name)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// applySelectiveRestore imports only the selected categories' tables.
func applySelectiveRestore(cfg *config.Config, holder *store.Holder, info *backup.PendingInfo, log *slog.Logger) error {
	st := holder.Get()
	for _, cat := range info.Categories {
		if cat == "metadata" {
			tmp, err := os.MkdirTemp("", "nova-restore-meta-*")
			if err != nil {
				return err
			}
			defer os.RemoveAll(tmp)
			if err := backup.ExtractTo(info.Backup, tmp); err != nil {
				return err
			}
			restoreConfigFiles(cfg, tmp, log)
			continue
		}
		data, err := backup.ReadTableDump(info.Backup, cat)
		if err != nil {
			return err
		}
		n, err := st.ImportTables(data)
		if err != nil {
			return fmt.Errorf("category %s: %w", cat, err)
		}
		log.Info("selective restore category applied", "category", cat, "rows", n)
	}
	return nil
}

// applySQLiteRestore swaps in the staged backup's database + config before
// the store opens. The previous DB is kept as hehe.db.prev-<ts>.
func applySQLiteRestore(cfg *config.Config, zipPath string, log *slog.Logger) error {
	tmp, err := os.MkdirTemp("", "nova-restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := backup.ExtractTo(zipPath, tmp); err != nil {
		return err
	}
	snap := filepath.Join(tmp, "database.snapshot")
	if _, err := os.Stat(snap); err != nil {
		return fmt.Errorf("backup has no database snapshot")
	}
	prev := fmt.Sprintf("%s.prev-%d", cfg.DBPath, time.Now().Unix())
	if _, err := os.Stat(cfg.DBPath); err == nil {
		if err := os.Rename(cfg.DBPath, prev); err != nil {
			return err
		}
		os.Remove(cfg.DBPath + "-wal")
		os.Remove(cfg.DBPath + "-shm")
		log.Info("previous database kept", "path", prev)
	}
	if err := copyFile(snap, cfg.DBPath); err != nil {
		return err
	}
	restoreConfigFiles(cfg, tmp, log)
	os.Remove(filepath.Join(cfg.ConfigDir, "restore-pending.json"))
	log.Info("restore applied", "backup", zipPath)
	return nil
}

// applyPGRestore applies the staged dump to the running PostgreSQL.
func applyPGRestore(cfg *config.Config, dbm *dbManager, zipPath string, log *slog.Logger) error {
	tmp, err := os.MkdirTemp("", "nova-restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := backup.ExtractTo(zipPath, tmp); err != nil {
		return err
	}
	snap := filepath.Join(tmp, "database.snapshot")
	if _, err := os.Stat(snap); err != nil {
		return fmt.Errorf("backup has no database snapshot")
	}
	bin, err := findPGBin("psql", cfg.PGBinDir)
	if err != nil {
		return err
	}
	dsn := cfg.PGDSN
	if dbm.pg != nil {
		dsn = dbm.pg.DSN()
	}
	cmd := exec.Command(bin, "-v", "ON_ERROR_STOP=1", "-f", snap, dsn)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("psql restore: %v: %s", err, string(out))
	}
	restoreConfigFiles(cfg, tmp, log)
	os.Remove(filepath.Join(cfg.ConfigDir, "restore-pending.json"))
	log.Info("postgres restore applied", "backup", zipPath)
	return nil
}

func restoreConfigFiles(cfg *config.Config, tmp string, log *slog.Logger) {
	if src := filepath.Join(tmp, "config.json"); fileExists(src) {
		copyFile(src, filepath.Join(cfg.ConfigDir, "config.json"))
	}
	if src := filepath.Join(tmp, "pg_password.txt"); fileExists(src) {
		copyFile(src, cfg.PGPasswordPath())
	}
	metaSrc := filepath.Join(tmp, "metadata")
	if st, err := os.Stat(metaSrc); err == nil && st.IsDir() {
		filepath.WalkDir(metaSrc, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(tmp, path)
			copyFile(path, filepath.Join(cfg.ConfigDir, rel))
			return nil
		})
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = out.ReadFrom(in)
	return err
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// --- scheduled tasks (M4) ---

func runScheduledTask(ctx context.Context, kind string, libraryID int64, progress func(int), libSvc *library.Service, scrapeSvc *scrape.Service, backupSvc *backup.Service, notifySvc *notify.Service, activitySvc *activity.Service, holder *store.Holder, log *slog.Logger, coverSvc *cover.Service) (string, error) {
	st := holder.Get()
	switch kind {
	case scheduler.KindScan:
		libs, err := targetLibraries(libSvc, libraryID)
		if err != nil {
			return "", err
		}
		var added, updated, removed int
		for i, l := range libs {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			progress(i * 100 / max(1, len(libs)))
			activitySvc.Emit(activity.TypeLibraryScanStarted, "", "scheduler",
				fmt.Sprintf("library:%d", l.ID),
				map[string]any{"library_id": l.ID, "name": l.Name})
			scan, err := libSvc.ScanLibrary(l.ID)
			if err != nil {
				activitySvc.Emit(activity.TypeLibraryScanFailed, "", "scheduler",
					fmt.Sprintf("library:%d", l.ID),
					map[string]any{"library_id": l.ID, "name": l.Name, "error": err.Error()})
				return "", err
			}
			added += scan.Added
			updated += scan.Updated
			removed += scan.Removed
			activitySvc.Emit(activity.TypeLibraryScanDone, activity.SeverityInfo, "scheduler",
				fmt.Sprintf("library:%d", l.ID),
				map[string]any{"library_id": l.ID, "added": scan.Added, "updated": scan.Updated, "removed": scan.Removed, "status": scan.Status})
			progress((i + 1) * 100 / max(1, len(libs)))
			// Refresh mode: library options.refreshScan wins when set
			// to quick/full; otherwise the global embyRefreshScan;
			// legacy auto-scrape toggle still gates quick mode.
			mode := l.Options.RefreshScan
			if mode == "" || mode == "none" {
				if g := settings.Str(holder, "embyRefreshScan"); g != "" {
					mode = g
				}
			}
			if scrapeSvc.Configured() {
				switch mode {
				case "full":
					scrapeSvc.ScrapeLibrary(l.ID, true, nil)
				case "quick":
					if auto, _ := st.GetSetting(notify.SettingAutoScrape); auto != "0" {
						scrapeSvc.ScrapeLibrary(l.ID, false, nil)
					}
				default: // none: legacy auto-scrape behavior
					if auto, _ := st.GetSetting(notify.SettingAutoScrape); auto != "0" {
						scrapeSvc.ScrapeLibrary(l.ID, false, nil)
					}
				}
			}
		}
		if added > 0 {
			activitySvc.Emit(activity.TypeItemAdded, "", "scheduler", "",
				map[string]any{"count": added})
		}
		if updated > 0 {
			activitySvc.Emit(activity.TypeItemUpdated, "", "scheduler", "",
				map[string]any{"count": updated})
		}
		return fmt.Sprintf("added %d, updated %d, removed %d", added, updated, removed), nil
	case scheduler.KindScrape:
		libs, err := targetLibraries(libSvc, libraryID)
		if err != nil {
			return "", err
		}
		matched, failed := 0, 0
		for i, l := range libs {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			progress(i * 100 / max(1, len(libs)))
			m, f, err := scrapeSvc.ScrapeLibrary(l.ID, false, nil)
			if err != nil {
				return "", err
			}
			matched += m
			failed += f
		}
		if failed > 0 {
			activitySvc.Emit(activity.TypeMetadataScrapeFailed, "", "scheduler", "",
				map[string]any{"matched": matched, "failed": failed})
		}
		return fmt.Sprintf("matched %d, failed %d", matched, failed), nil
	case scheduler.KindProbe:
		libs, err := targetLibraries(libSvc, libraryID)
		if err != nil {
			return "", err
		}
		ok, failed := 0, 0
		for i, l := range libs {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			progress(i * 100 / max(1, len(libs)))
			o, f, err := scrapeSvc.ProbeLibrary(l.ID, nil)
			if err != nil {
				return "", err
			}
			ok += o
			failed += f
		}
		return fmt.Sprintf("probed %d, failed %d", ok, failed), nil
	case scheduler.KindBackup:
		keep := notify.DefaultBackupKeep
		if v, _ := st.GetSetting(notify.SettingBackupKeep); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				keep = n
			}
		}
		keepDays := 0
		if v, _ := st.GetSetting("backup_keep_days"); v != "" {
			keepDays, _ = strconv.Atoi(v)
		}
		var cats []string
		if v, _ := st.GetSetting("backup_categories"); v != "" {
			json.Unmarshal([]byte(v), &cats)
		}
		if len(cats) == 0 {
			if meta, _ := st.GetSetting(notify.SettingBackupMeta); meta != "1" {
				for _, c := range backup.AllCategoryKeys() {
					if c != "metadata" {
						cats = append(cats, c)
					}
				}
			}
		}
		norm, _ := backup.NormalizeCategories(cats)
		tables := map[string][]byte{}
		counts := map[string]int64{}
		for _, cat := range norm {
			c, _ := backup.CategoryByKey(cat)
			if len(c.Tables) == 0 {
				continue
			}
			data, n, err := st.ExportTables(c.Tables)
			if err != nil {
				activitySvc.Emit(activity.TypeBackupFailed, "", "scheduler", "",
					map[string]any{"error": err.Error()})
				return "", err
			}
			tables[cat] = data
			counts[cat] = n
		}
		info, err := backupSvc.CreateSelective(backup.CreateOptions{
			Categories: norm, Trigger: "scheduled", Keep: keep, KeepDays: keepDays,
			Tables: tables, RowCounts: counts,
		})
		if err != nil {
			activitySvc.Emit(activity.TypeBackupFailed, "", "scheduler", "",
				map[string]any{"error": err.Error()})
			return "", err
		}
		activitySvc.Emit(activity.TypeBackupCreated, "", "scheduler", info.Name,
			map[string]any{"name": info.Name, "size": info.Size})
		return "created " + info.Name, nil
	case scheduler.KindDBOptimize:
		if st.Dialect().IsPostgres() {
			if _, err := st.DB.Exec(`ANALYZE`); err != nil {
				return "", err
			}
			return "ANALYZE done", nil
		}
		if _, err := st.DB.Exec(`VACUUM`); err != nil {
			return "", err
		}
		if _, err := st.DB.Exec(`ANALYZE`); err != nil {
			return "", err
		}
		return "VACUUM+ANALYZE done", nil
	case scheduler.KindChart:
		key, _ := st.GetSetting(scrape.SettingAPIKey)
		refreshed, failed := libSvc.RefreshDueCharts(ctx, key)
		progress(100)
		return fmt.Sprintf("chart refreshed %d, failed %d (stale cache keeps serving)", refreshed, failed), nil
	case scheduler.KindCover:
		var opts struct {
			LibraryIDs []int64 `json:"library_ids"`
			Force      bool    `json:"force"`
			Apply      *bool   `json:"apply"`
		}
		_ = json.Unmarshal(scheduler.OptionsFromContext(ctx), &opts)
		ids := opts.LibraryIDs
		if libraryID > 0 && len(ids) == 0 {
			ids = []int64{libraryID}
		}
		apply := opts.Apply == nil || *opts.Apply
		results, err := coverSvc.BatchGenerateApply(ctx, ids, opts.Force, apply, progress)
		lines := []string{}
		var done, skipped, failed int
		for _, r := range results {
			line := fmt.Sprintf("library %d: %s", r.LibraryID, r.Status)
			if r.Error != "" {
				line += " (" + r.Error + ")"
			}
			lines = append(lines, line)
			switch r.Status {
			case "done":
				done++
			case "skipped-manual", "skipped-excluded":
				skipped++
			case "failed":
				failed++
			}
		}
		summary := fmt.Sprintf("cover batch done=%d skipped-manual=%d failed=%d\n%s", done, skipped, failed, strings.Join(lines, "\n"))
		if err != nil {
			return summary, err
		}
		return summary, nil
	case scheduler.KindCacheCleanup:
		libSvc.PruneImageCache()
		return "image cache pruned", nil
	}
	return "", fmt.Errorf("unknown task kind %q", kind)
}

func targetLibraries(libSvc *library.Service, libraryID int64) ([]library.Library, error) {
	if libraryID > 0 {
		l, err := libSvc.GetLibrary(libraryID)
		if err != nil {
			return nil, err
		}
		return []library.Library{*l}, nil
	}
	return libSvc.ListLibraries()
}

// sampleMetrics records one RSS/heap sample per minute into
// metrics_samples (batch 5 console memory curve), retaining 7 days.
func sampleMetrics(ctx context.Context, holder *store.Holder, log *slog.Logger) {
	record := func() {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		heapMB := float64(ms.HeapAlloc) / (1 << 20)
		rssMB := heapMB
		if data, err := os.ReadFile("/proc/self/status"); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(line, "VmRSS:") {
					fields := strings.Fields(line)
					if len(fields) >= 2 {
						if kb, err := strconv.ParseFloat(fields[1], 64); err == nil {
							rssMB = kb / 1024
						}
					}
				}
			}
		}
		db := holder.Get().DB
		now := time.Now().Unix()
		if _, err := db.Exec(`INSERT INTO metrics_samples (ts, rss_mb, heap_mb, goroutines)
			VALUES (?, ?, ?, ?) ON CONFLICT (ts) DO NOTHING`,
			now, rssMB, heapMB, runtime.NumGoroutine()); err != nil {
			log.Debug("metrics sample failed", "err", err)
			return
		}
		db.Exec(`DELETE FROM metrics_samples WHERE ts < ?`, now-7*24*3600)
	}
	record()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			record()
		}
	}
}
