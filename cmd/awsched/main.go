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
	"strings"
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
		fmt.Fprintf(os.Stderr, "invalid %s: %q\n", key, v)
		os.Exit(2)
	}
	return n
}

// defaults seed missing scheduler settings.
func defaults() store.Settings {
	return store.Settings{
		Times:       envOr("SCHEDULE_TIMES", "07:59,13:00"),
		TZ:          envOr("TZ", "Asia/Jakarta"),
		CatchUp:     envInt("CATCH_UP_SECONDS", 60),
		Timeout:     envInt("REQUEST_TIMEOUT", 90),
		Concurrency: envInt("CONCURRENCY", 6),
		Jitter:      envInt("START_STAGGER_SECONDS", 3),
		Prompt:      envOr("PROMPT", "Reply only OK. Do not use tools."),
		Effort:      envOr("EFFORT", "low"),
	}
}

func main() {
	dataDir := envOr("DATA_DIR", "/data")
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "serve":
		os.Exit(serve(dataDir))
	case "healthcheck":
		os.Exit(healthcheck(dataDir))
	case "add-account":
		args := os.Args[2:]
		if len(args) < 2 || len(args) > 4 || (len(args) == 4 && args[1] != "codex") {
			usage()
			os.Exit(2)
		}
		var model, effort string
		if len(args) >= 3 {
			model = args[2]
		}
		if len(args) == 4 {
			effort = args[3]
		}
		if err := addAccount(dataDir, args[0], args[1], model, effort); err != nil {
			fmt.Fprintf(os.Stderr, "add-account: %v\n", err)
			os.Exit(1)
		}
	case "import-credentials":
		if len(os.Args) != 3 {
			usage()
			os.Exit(2)
		}
		if err := importCredentials(dataDir, os.Args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "import-credentials: %v\n", err)
			os.Exit(1)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: awsched [serve | healthcheck | add-account ID codex [MODEL [EFFORT]] | add-account ID claude [MODEL] | add-account ID custom | import-credentials ID < FILE]")
}

func dbPath(dataDir string) string { return filepath.Join(dataDir, "state.db") }

func healthcheck(dataDir string) int {
	st, err := store.Open(dbPath(dataDir), true)
	if err != nil {
		fmt.Println("unhealthy:", err)
		return 1
	}
	defer st.Close()
	settings, err := st.LoadSettings(defaults(), false)
	if err == nil {
		var cfg engine.Config
		if cfg, err = engine.BuildConfig(settings); err == nil {
			problems, enabled, herr := engine.Health(st, dataDir, cfg, time.Now())
			if herr != nil {
				err = herr
			} else if len(problems) > 0 {
				parts := make([]string, len(problems))
				for i, p := range problems {
					parts[i] = p.ID + ": " + p.Reason
				}
				fmt.Println("unhealthy: " + strings.Join(parts, "; "))
				return 1
			} else {
				fmt.Printf("healthy: %d enabled account(s)\n", enabled)
				return 0
			}
		}
	}
	fmt.Println("unhealthy:", err)
	return 1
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

func addAccount(dataDir, id, providerName, model, effort string) error {
	if !store.ValidID(id) {
		return fmt.Errorf("invalid id %q: use lowercase letters, digits, '-' or '_' (max 64)", id)
	}
	spec, ok := provider.Get(providerName)
	if !ok {
		return fmt.Errorf("unknown provider %q", providerName)
	}
	if spec.Name == "custom" && model != "" {
		return errors.New("set the custom model in the imported credentials JSON")
	}
	if model == "" {
		model = spec.DefaultModel
	}

	syscall.Umask(0o077)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	st, err := store.Open(dbPath(dataDir), false)
	if err != nil {
		return err
	}
	defer st.Close()
	if spec.Name == "codex" && effort == "" {
		settings, err := st.LoadSettings(defaults(), false)
		if err != nil {
			return err
		}
		effort = settings.Effort
	}
	return st.CreateAccount(store.Account{
		ID: id, Provider: spec.Name, Model: model, Effort: effort, Enabled: true,
	})
}

func importCredentials(dataDir, id string) error {
	st, err := store.Open(dbPath(dataDir), true)
	if err != nil {
		return err
	}
	defer st.Close()
	account, err := st.GetAccount(id)
	if err != nil {
		return fmt.Errorf("account %q: %w", id, err)
	}
	if _, ok := provider.Get(account.Provider); !ok {
		return fmt.Errorf("JSON import is not supported for %s", account.Provider)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return provider.ImportCredentials(ctx, dataDir, id, account.Provider, os.Stdin)
}

func serve(dataDir string) int {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	syscall.Umask(0o077)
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
	settings, err := st.LoadSettings(defaults(), true)
	if err != nil {
		log.Printf("scheduler stopped: %v", err)
		return 1
	}
	cfg, err := engine.BuildConfig(settings)
	if err != nil {
		log.Printf("invalid stored settings (fix them in %s): %v", dbPath(dataDir), err)
		return 1
	}
	eng := engine.New(st, dataDir, cfg)
	eng.Logf = log.Printf
	log.Printf("starting: times=%s tz=%s timeout=%ds catch_up=%ds concurrency=%d",
		cfg.Times, cfg.TZ, cfg.Timeout, cfg.CatchUp, cfg.Concurrency)
	eng.Run(ctx)
	return 0
}
