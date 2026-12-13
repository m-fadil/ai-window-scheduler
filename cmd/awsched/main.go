// Command awsched schedules one lightweight request per account per slot.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	_ "time/tzdata"

	"awsched/internal/engine"
	"awsched/internal/provider"
	"awsched/internal/store"
)

const daemonRetry = 30 * time.Second

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return -1 // Rejected by config validation if the stored config does not override it.
	}
	return n
}

// defaults seed missing scheduler settings.
func defaults() store.Settings {
	tz, supplied := os.LookupEnv("TZ")
	if !supplied {
		tz = "Asia/Jakarta"
	}
	return store.Settings{
		Times:       envOr("SCHEDULE_TIMES", "07:59,13:00"),
		TZ:          tz,
		CatchUp:     envInt("CATCH_UP_SECONDS", 60),
		Timeout:     envInt("REQUEST_TIMEOUT", 90),
		Concurrency: envInt("CONCURRENCY", 6),
		Jitter:      envInt("START_STAGGER_SECONDS", 3),
		Prompt:      envOr("PROMPT", "Reply only OK. Do not use tools."),
		Effort:      envOr("EFFORT", "low"),
	}
}

func main() {
	syscall.Umask(0o077)
	c := cli{dataDir: envOr("DATA_DIR", "/data"), in: os.Stdin, out: os.Stdout, errOut: os.Stderr}
	os.Exit(c.run(os.Args[1:]))
}

func dbPath(dataDir string) string { return filepath.Join(dataDir, "state.db") }

func (c cli) openWrite() (*store.Store, error) {
	if err := os.MkdirAll(c.dataDir, 0o700); err != nil {
		return nil, err
	}
	return store.Open(dbPath(c.dataDir), false)
}

func (c cli) lockForWrite(exclusive bool) (*os.File, error) {
	if !exclusive {
		if err := os.MkdirAll(c.dataDir, 0o700); err != nil {
			return nil, err
		}
	}
	return c.lockDataDir(exclusive)
}

// Directory locks keep offline operations mutually exclusive with daemon
// activity, CLI writes and diagnostic reads, without creating a lock file.
func (c cli) lockDataDir(exclusive bool) (*os.File, error) {
	f, err := os.OpenFile(c.dataDir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_SH
	if exclusive {
		mode = syscall.LOCK_EX
	}
	if err := flockSettings(f, mode|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("data directory is busy; stop the scheduler and wait for other commands to finish")
		}
		return nil, err
	}
	return f, nil
}

// lockDaemon blocks (as a standby) until this process owns the data volume,
// so two containers sharing a volume cannot both schedule.
func lockDaemon(ctx context.Context, dataDir string, logger *slog.Logger) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dataDir, "daemon.lock"), os.O_CREATE|os.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			return f, nil
		} else if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		logger.Warn("waiting for scheduler lock", "retry", daemonRetry)
		select {
		case <-time.After(daemonRetry):
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		}
	}
}

func loadStartupConfig(st *store.Store) (engine.Config, error) {
	var cfg engine.Config
	err := st.SeedSettings(defaults(), func(s store.Settings) error {
		var err error
		cfg, err = validateSettings(s)
		if err != nil {
			return fmt.Errorf("invalid scheduler settings (see awsched config set --help): %w", err)
		}
		return nil
	})
	return cfg, err
}

func (c cli) serve(asJSON, logReplies bool) int {
	dataDir := c.dataDir
	var handler slog.Handler
	if asJSON {
		handler = slog.NewJSONHandler(c.errOut, nil)
	} else {
		handler = slog.NewTextHandler(c.errOut, nil)
	}
	logger := slog.New(handler)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	volume, err := c.lockForWrite(false)
	if err != nil {
		logger.Error("cannot access data directory", "error", err)
		return 1
	}
	defer volume.Close()
	lock, err := lockDaemon(ctx, dataDir, logger)
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		logger.Error("cannot lock data volume", "error", err)
		return 1
	}
	defer lock.Close()

	if err := provider.MigrateCredentials(ctx, dataDir); err != nil {
		logger.Error("cannot migrate credentials", "error", err)
		return 1
	}

	st, err := store.Open(dbPath(dataDir), false)
	if err != nil {
		logger.Error("scheduler stopped", "error", err)
		return 1
	}
	defer st.Close()
	cfg, err := loadStartupConfig(st)
	if err != nil {
		logger.Error("scheduler stopped", "error", err)
		return 1
	}
	if err := st.RecoverRequests(); err != nil {
		logger.Error("cannot recover interrupted requests", "error", err)
		return 1
	}
	release, err := c.activateSettings(st, cfg.Settings)
	if err != nil {
		logger.Error("cannot publish active scheduler settings", "error", err)
		return 1
	}
	defer release()
	eng := engine.New(st, dataDir, cfg)
	eng.Logger, eng.LogReplies = logger, logReplies
	logger.Info("scheduler started", "times", cfg.Times, "tz", cfg.TZ, "timeout", cfg.Timeout,
		"catch_up", cfg.CatchUp, "concurrency", cfg.Concurrency, "log_replies", logReplies)
	eng.Run(ctx)
	return 0
}
