// Command awsched schedules one lightweight request per account per slot.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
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

// lockDaemon blocks (as a standby) until this process owns the data volume,
// so two containers sharing a volume cannot both schedule.
func lockDaemon(ctx context.Context, dataDir string) (*os.File, error) {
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
		log.Printf("another scheduler owns %s; waiting %s", f.Name(), daemonRetry)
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

func (c cli) serve() int {
	dataDir := c.dataDir
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		log.Printf("cannot create %s: %v", dataDir, err)
		return 1
	}
	lock, err := lockDaemon(ctx, dataDir)
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		log.Printf("cannot lock data volume: %v", err)
		return 1
	}
	defer lock.Close()

	if err := provider.MigrateCredentials(ctx, dataDir); err != nil {
		log.Printf("scheduler stopped: cannot migrate credentials: %v", err)
		return 1
	}

	st, err := store.Open(dbPath(dataDir), false)
	if err != nil {
		log.Printf("scheduler stopped: %v", err)
		return 1
	}
	defer st.Close()
	cfg, err := loadStartupConfig(st)
	if err != nil {
		log.Printf("scheduler stopped: %v", err)
		return 1
	}
	release, err := c.activateSettings(st, cfg.Settings)
	if err != nil {
		log.Printf("cannot publish active scheduler settings: %v", err)
		return 1
	}
	defer release()
	eng := engine.New(st, dataDir, cfg)
	eng.Logf = log.Printf
	log.Printf("starting: times=%s tz=%s timeout=%ds catch_up=%ds concurrency=%d",
		cfg.Times, cfg.TZ, cfg.Timeout, cfg.CatchUp, cfg.Concurrency)
	eng.Run(ctx)
	return 0
}
