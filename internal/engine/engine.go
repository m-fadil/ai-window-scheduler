// Package engine durably claims each scheduled slot before inference.
// Failed, interrupted and missed slots are never replayed.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"awsched/internal/provider"
	"awsched/internal/schedule"
	"awsched/internal/store"
)

const (
	healthSlack  = 10 * time.Second
	tickInterval = 5 * time.Second
)

// Config is validated, parsed settings.
type Config struct {
	store.Settings
	Loc   *time.Location
	Clock []schedule.Clock
	Label string // identity of the schedule; a change restarts slot tracking
}

func ValidCodexEffort(effort string) bool {
	switch effort {
	case "off", "none", "minimal", "low", "medium", "high", "xhigh":
		return true
	default:
		return false
	}
}

// BuildConfig validates settings.
func BuildConfig(s store.Settings) (Config, error) {
	c := Config{Settings: s}
	var err error
	if c.Clock, err = schedule.Parse(s.Times); err != nil {
		return c, err
	}
	if c.Loc, err = time.LoadLocation(s.TZ); err != nil {
		return c, fmt.Errorf("invalid timezone %q", s.TZ)
	}
	switch {
	case s.Timeout <= 0:
		return c, fmt.Errorf("request timeout must be positive")
	case s.CatchUp < 0:
		return c, fmt.Errorf("catch-up must be nonnegative")
	case s.Concurrency < 1:
		return c, fmt.Errorf("concurrency must be at least 1")
	case s.Jitter < 0:
		return c, fmt.Errorf("jitter must be nonnegative")
	case strings.TrimSpace(s.Prompt) == "":
		return c, fmt.Errorf("default prompt is required")
	case !ValidCodexEffort(s.Effort):
		return c, fmt.Errorf("effort must be off, none, minimal, low, medium, high or xhigh")
	}
	c.Label = schedule.Label(c.Clock) + "|" + c.Loc.String()
	return c, nil
}

type Engine struct {
	Store        *store.Store
	DataDir      string
	Now          func() time.Time
	Logger       *slog.Logger
	HTTP         *http.Client
	ProviderHTTP *http.Client

	cfg   atomic.Pointer[Config]
	locks sync.Map // account id -> *sync.Mutex
	wake  chan struct{}

	LogReplies bool
	startOnce  sync.Once
	started    time.Time
}

func New(st *store.Store, dataDir string, cfg Config) *Engine {
	webhook := provider.NewHTTPClient()
	webhook.Timeout = 10 * time.Second
	e := &Engine{
		Store: st, DataDir: dataDir, Now: time.Now,
		Logger: slog.New(slog.DiscardHandler), HTTP: webhook,
		ProviderHTTP: provider.NewHTTPClient(), wake: make(chan struct{}, 1),
	}
	e.cfg.Store(&cfg)
	return e
}

func (e *Engine) Config() Config { return *e.cfg.Load() }

// SetConfig validates, persists and applies new settings.
func (e *Engine) SetConfig(s store.Settings) error {
	c, err := BuildConfig(s)
	if err != nil {
		return err
	}
	if err := e.Store.SaveSettings(s); err != nil {
		return err
	}
	e.cfg.Store(&c)
	e.Wake()
	return nil
}

// Wake makes the loop re-evaluate immediately.
func (e *Engine) Wake() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *Engine) mutex(id string) *sync.Mutex {
	m, _ := e.locks.LoadOrStore(id, new(sync.Mutex))
	return m.(*sync.Mutex)
}

func iso(t time.Time) string { return t.Format(time.RFC3339) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

func expectedSlot(now time.Time, st store.State, c Config) time.Time {
	slot := schedule.Latest(now, c.Loc, c.Clock)
	if since := parseTime(st.TrackingSince); !slot.IsZero() && !slot.Before(since) {
		return slot
	}
	return time.Time{}
}

// Step runs the scheduling decision for one account. Exit codes: 0 ok or
// nothing due, 1 failed, 75 skipped (busy).
func (e *Engine) Step(ctx context.Context, id string) int {
	mu := e.mutex(id)
	if !mu.TryLock() {
		return 75
	}
	defer mu.Unlock()

	acct, err := e.Store.GetAccount(id)
	if err != nil {
		e.Logger.Error("cannot read account state", "account", id, "error", err)
		return 1
	}
	if !acct.Enabled {
		return 0
	}
	spec, ok := provider.Get(acct.Provider)
	if !ok {
		e.Logger.Error("unknown provider", "account", id, "provider", acct.Provider)
		return 1
	}
	st, err := e.Store.GetState(id)
	if err != nil {
		e.Logger.Error("cannot read account state", "account", id, "error", err)
		return 1
	}
	// Normally recovered at startup. A failed commit can also leave a claim
	// behind during this process's lifetime.
	if st.Running() {
		if err := e.Store.InterruptRequest(st); err != nil {
			e.Logger.Error("cannot recover interrupted request", "account", id, "error", err)
			return 1
		}
		st, err = e.Store.GetState(id)
		if err != nil {
			e.Logger.Error("cannot read recovered state", "account", id, "error", err)
			return 1
		}
	}
	c := e.Config()
	now := e.Now().In(c.Loc)
	e.startOnce.Do(func() { e.started = now })
	catchUp := time.Duration(c.CatchUp) * time.Second
	previousTrackingSince := st.TrackingSince
	dirty := st.Schedule != c.Label
	if dirty {
		st.Schedule = c.Label
		since := now.Add(-catchUp)
		if catchUp == 0 {
			since = e.started
		}
		if since.After(parseTime(st.TrackingSince)) {
			st.TrackingSince = since.Format(time.RFC3339Nano)
		}
	}

	slot := expectedSlot(now, st, c)
	pending := !slot.IsZero() && slot.After(parseTime(st.LastSlot))
	deadline := slot.Add(catchUp)
	// Zero disables restart catch-up. A live daemon still has one polling
	// interval to wake, dispatch and acquire the writer lock for a new slot.
	if catchUp == 0 && !slot.Before(e.started) {
		deadline = slot.Add(tickInterval)
	}
	if pending && now.After(deadline) {
		return e.miss(&st, previousTrackingSince, slot)
	}
	// Local diagnostics check credentials independently. An idle tick
	// should not open, parse or retain every account's secret.
	if pending {
		problem := provider.CredentialProblem(e.DataDir, id, spec)
		if problem != st.AuthError {
			st.AuthError = problem
			dirty = true
			if problem == "" {
				e.Logger.Info("credentials available", "account", id)
			} else {
				e.Logger.Warn("credentials unavailable", "account", id, "error", problem)
			}
		}
	}
	if dirty {
		if saved, code := e.saveScheduleStep(&st, previousTrackingSince); !saved {
			return code
		}
	}
	if !pending {
		return 0
	}
	if st.AuthError != "" || ctx.Err() != nil {
		return 1
	}

	if c.Jitter > 0 && catchUp > 0 {
		remaining := deadline.Sub(e.Now())
		if wait := jitter(c, remaining); wait > 0 {
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return 1
			}
		}
	}
	started, err := e.Store.ClaimSlot(st, slot, deadline, e.Now)
	if errors.Is(err, store.ErrSlotExpired) {
		return e.miss(&st, st.TrackingSince, slot)
	}
	if err != nil {
		e.Logger.Error("cannot claim slot", "account", id, "error", err)
		return 1
	}
	if started.IsZero() {
		return 0
	}

	logger := e.Logger.With("account", id, "slot", iso(slot))
	logger.Info("sending request")
	start := time.Now()
	reply, tokens, err := e.execute(ctx, acct, spec, c)
	duration := time.Since(start)
	run := store.Run{AccountID: id, Slot: iso(slot), StartedAt: started.Format(time.RFC3339Nano),
		DurationMS: duration.Milliseconds(), OK: err == nil, Tokens: tokens}
	if err != nil {
		run.Error = err.Error()
		logger.Error("request failed; no retry", "error", run.Error, "duration_ms", run.DurationMS)
	} else {
		if e.LogReplies {
			logger = logger.With("reply", truncate(reply, 1000))
		}
		logger.Info("request completed", "duration_ms", run.DurationMS, "tokens", tokens)
	}
	if err := e.Store.FinishRequest(run, iso(e.Now().In(c.Loc))); err != nil {
		e.Logger.Error("cannot commit request outcome", "account", id, "error", err)
		e.notify(id, "failed", "Cannot save request outcome; claimed slot will not be retried")
		return 1
	}
	if !run.OK {
		e.notify(id, "failed", run.Error)
		return 1
	}
	return 0
}

func (e *Engine) miss(st *store.State, trackingSince string, slot time.Time) int {
	missed := fmt.Sprintf("Missed scheduled slot %s; outside catch-up window", iso(slot))
	failed := false
	st.LastSlot, st.SlotOK, st.SlotError = iso(slot), &failed, missed
	if saved, code := e.saveScheduleStep(st, trackingSince); !saved {
		return code
	}
	e.Logger.Warn("scheduled slot missed", "account", st.AccountID, "slot", iso(slot))
	e.notify(st.AccountID, "missed", missed)
	return 0
}

func jitter(c Config, remaining time.Duration) time.Duration {
	limit := min(time.Duration(c.Jitter)*time.Second, time.Duration(c.CatchUp)*time.Second/2, remaining/2)
	if limit <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(limit)))
}

func (e *Engine) saveScheduleStep(st *store.State, trackingSince string) (bool, int) {
	saved, err := e.Store.SaveScheduleStep(st, trackingSince)
	if err != nil {
		e.Logger.Error("cannot save state", "account", st.AccountID, "error", err)
		return false, 1
	}
	return saved, 0
}

func (e *Engine) execute(ctx context.Context, a store.Account, spec *provider.Spec, c Config) (string, string, error) {
	prompt := a.Prompt
	if prompt == "" {
		prompt = c.Prompt
	}
	params := provider.Params{Model: a.Model, Effort: a.Effort, Prompt: prompt}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.Timeout)*time.Second)
	defer cancel()
	return provider.RunNative(ctx, e.ProviderHTTP, e.DataDir, a.ID, spec.Name, params)
}

func truncate(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}

// notify posts a failure event to the configured webhook. Best effort: one
// attempt, never blocks the scheduler.
func (e *Engine) notify(id, kind, message string) {
	url := e.Config().Webhook
	if url == "" {
		return
	}
	body, _ := json.Marshal(map[string]string{"account": id, "event": kind, "message": message, "text": fmt.Sprintf("[%s] %s: %s", kind, id, message)})
	go func() {
		resp, err := e.HTTP.Post(url, "application/json", bytes.NewReader(body))
		if err != nil {
			e.Logger.Error("webhook delivery failed", "account", id)
			return
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			e.Logger.Error("webhook returned non-success status", "account", id, "http_status", resp.StatusCode)
		}
	}()
}

// Run keeps a FIFO of account IDs, not a goroutine for every account on
// every tick. An ID can appear at most once, queued or in flight.
func (e *Engine) Run(ctx context.Context) {
	e.startOnce.Do(func() { e.started = e.Now() })
	var inflight sync.WaitGroup
	defer inflight.Wait()
	done := make(chan string)
	active := make(map[string]bool)
	var queue []string
	running := 0
	timer := time.NewTimer(0)
	defer timer.Stop()
	for ctx.Err() == nil {
		for running < e.Config().Concurrency && len(queue) != 0 && ctx.Err() == nil {
			id := queue[0]
			queue = queue[1:]
			running++
			inflight.Add(1)
			go func() {
				defer inflight.Done()
				e.Step(ctx, id)
				select {
				case done <- id:
				case <-ctx.Done():
				}
			}()
		}
		select {
		case <-ctx.Done():
			return
		case id := <-done:
			running--
			delete(active, id)
			continue
		case <-timer.C:
		case <-e.wake:
		}
		accounts, err := e.Store.ListAccounts()
		if err != nil {
			e.Logger.Error("cannot list accounts", "error", err)
		} else {
			for _, a := range accounts {
				if a.Enabled && !active[a.ID] {
					active[a.ID] = true
					queue = append(queue, a.ID)
				}
			}
		}
		c := e.Config()
		now := e.Now()
		wait := tickInterval
		if next := schedule.Next(now, c.Loc, c.Clock); !next.IsZero() {
			wait = min(wait, max(next.Sub(now), 0))
		}
		timer.Reset(wait)
	}
}
