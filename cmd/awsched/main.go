// Command awsched schedules one lightweight request per account per slot and
// serves a small operator UI.
//
//	awsched               run the scheduler and UI
//	awsched healthcheck   local diagnostics for Docker HEALTHCHECK (no request)
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "time/tzdata"

	"awsched/internal/engine"
	"awsched/internal/store"
	"awsched/internal/web"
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

// defaults seed settings on first start only; afterwards the UI owns them.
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
	default:
		fmt.Fprintf(os.Stderr, "usage: awsched [serve|healthcheck]\n")
		os.Exit(2)
	}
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

func adminToken(dataDir string) (string, error) {
	if t := os.Getenv("ADMIN_TOKEN"); t != "" {
		return t, nil
	}
	path := filepath.Join(dataDir, "admin-token")
	if b, err := os.ReadFile(path); err == nil {
		return strings.TrimSpace(string(b)), nil
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	t := base64.RawURLEncoding.EncodeToString(raw)
	if err := os.WriteFile(path, []byte(t+"\n"), 0o600); err != nil {
		return "", err
	}
	log.Printf("generated admin token; read it with: cat %s", path)
	return t, nil
}

func cookieKey(st *store.Store) ([]byte, error) {
	if v, ok, err := st.SecretGet("cookie"); err != nil {
		return nil, err
	} else if ok {
		return base64.StdEncoding.DecodeString(v)
	}
	k := web.NewKey()
	return k, st.SecretSet("cookie", base64.StdEncoding.EncodeToString(k))
}

func serve(dataDir string) int {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	syscall.Umask(0o077)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err := os.MkdirAll(filepath.Join(dataDir, "acc"), 0o700); err != nil {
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
	token, err := adminToken(dataDir)
	if err != nil {
		log.Printf("admin token: %v", err)
		return 1
	}
	key, err := cookieKey(st)
	if err != nil {
		log.Printf("cookie key: %v", err)
		return 1
	}

	eng := engine.New(st, dataDir, cfg)
	eng.Logf = func(format string, args ...any) { log.Printf(format, args...) }
	srv, err := web.New(ctx, eng, token, key)
	if err != nil {
		log.Printf("web: %v", err)
		return 1
	}
	addr := envOr("LISTEN", "127.0.0.1:8080")
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("listen %s: %v", addr, err)
		return 1
	}
	httpSrv := &http.Server{
		Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second,
	}
	log.Printf("starting: times=%s tz=%s timeout=%ds catch_up=%ds concurrency=%d ui=http://%s",
		cfg.Times, cfg.TZ, cfg.Timeout, cfg.CatchUp, cfg.Concurrency, addr)

	done := make(chan struct{})
	go func() { eng.Run(ctx); close(done) }()
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("http: %v", err)
			stop()
		}
	}()

	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdown)
	<-done
	return 0
}
