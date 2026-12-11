// Package engine drives scheduled and manual requests for every account.
//
// Semantics carried over from the single-account scheduler: a slot is claimed
// (and committed durably) before the CLI starts, so a slot is attempted at
// most once; slots older than the catch-up window are recorded as missed, never
// replayed; there is no retry loop.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	case strings.TrimSpace(s.Prompt) == "" || strings.TrimSpace(s.Effort) == "":
		return c, fmt.Errorf("default prompt and effort are required")
	}
	c.Label = schedule.Label(c.Clock) + "|" + c.Loc.String()
	return c, nil
}

type Engine struct {
	Store        *store.Store
	DataDir      string
	Now          func() time.Time
	Logf         func(format string, args ...any)
	HTTP         *http.Client
	ProviderHTTP *http.Client

	cfg   atomic.Pointer[Config]
	locks sync.Map // account id -> *sync.Mutex
	wake  chan struct{}

	semMu   sync.Mutex
	sem     chan struct{}
	semSize int
}

func New(st *store.Store, dataDir string, cfg Config) *Engine {
	e := &Engine{
		Store: st, DataDir: dataDir, Now: time.Now,
		Logf: func(string, ...any) {}, HTTP: &http.Client{Timeout: 10 * time.Second},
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
// nothing due, 1 failed, 75 skipped (busy or slot already claimed).
func (e *Engine) Step(ctx context.Context, id string, manual bool) int {
	mu := e.mutex(id)
	if !mu.TryLock() {
		if manual {
			e.Logf("%s: request skipped: another request holds the account lock", id)
		}
		return 75
	}
	defer mu.Unlock()

	acct, err := e.Store.GetAccount(id)
	if err != nil {
		e.Logf("%s: %v", id, err)
		return 1
	}
	if !acct.Enabled {
		return 0
	}
	spec, ok := provider.Get(acct.Provider)
	if !ok {
		e.Logf("%s: unknown provider %q", id, acct.Provider)
		return 1
	}
	st, err := e.Store.GetState(id)
	if err != nil {
		e.Logf("%s: %v", id, err)
		return 1
	}
	c := e.Config()
	now := e.Now().In(c.Loc)
	catchUp := time.Duration(c.CatchUp) * time.Second
	previousTrackingSince := st.TrackingSince
	dirty := false

	if st.Schedule != c.Label {
		st.Schedule = c.Label
		if since := now.Add(-catchUp); since.After(parseTime(st.TrackingSince)) {
			st.TrackingSince = iso(since)
		}
		dirty = true
	}
	if st.Running() {
		msg := "Previous request interrupted; claimed slot will not be retried"
		if st.RunningSlot != "" {
			f := false
			st.SlotOK, st.SlotError = &f, msg
		}
		f := false
		st.RunningStarted, st.RunningSlot, st.LastOK, st.LastError = "", "", &f, msg
		dirty = true
	}
	problem := provider.CredentialProblem(e.DataDir, id, spec)
	authChanged := st.AuthError != problem
	if authChanged {
		st.AuthError = problem
		dirty = true
	}

	slot := expectedSlot(now, st, c)
	lastSlot := parseTime(st.LastSlot)
	pending := !slot.IsZero() && (lastSlot.IsZero() || slot.After(lastSlot))
	inGrace := !slot.IsZero() && now.Sub(slot) <= catchUp
	var missed string
	if pending && !inGrace {
		missed = fmt.Sprintf("Missed scheduled slot %s; outside catch-up window", iso(slot))
		f := false
		st.LastSlot, st.SlotOK, st.SlotError = iso(slot), &f, missed
		pending, dirty = false, true
	}
	if dirty {
		if saved, code := e.saveScheduleStep(&st, previousTrackingSince); !saved {
			return code
		}
		previousTrackingSince = st.TrackingSince
	}
	if authChanged {
		if problem == "" {
			e.Logf("%s: credentials available", id)
		} else {
			e.Logf("%s: %s", id, problem)
		}
	}
	if missed != "" {
		e.Logf("%s: %s", id, missed)
		e.notify(id, "missed", missed)
	}
	if problem != "" {
		return 1
	}
	if manual && inGrace && !pending {
		e.Logf("%s: request skipped: this scheduled slot was already claimed", id)
		return 75
	}
	if !manual && !pending {
		return 0
	}
	if ctx.Err() != nil {
		return 1
	}

	// Stagger scheduled starts so accounts do not hit a provider in the same
	// instant; bounded so the slot stays inside the catch-up window.
	if pending && !manual {
		if wait := e.jitter(c); wait > 0 {
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return 1
			}
			now = e.Now().In(c.Loc)
		}
	}

	claimed := ""
	if pending {
		claimed = iso(slot)
		st.LastSlot, st.SlotOK, st.SlotError = claimed, nil, ""
	}
	// Persist the claim before attempting inference: at-most-once, not exactly-once.
	st.RunningStarted, st.RunningSlot = iso(now), claimed
	if saved, code := e.saveScheduleStep(&st, previousTrackingSince); !saved {
		return code
	}

	e.Logf("%s: sending one ephemeral request", id)
	start := time.Now()
	reply, tokens, err := e.execute(ctx, acct, spec, c)
	duration := time.Since(start)
	ok = err == nil
	var runError string
	if !ok {
		runError = err.Error()
		e.Logf("%s: request FAILED %s; duration=%.0fs; no retry", id, runError, duration.Seconds())
	} else {
		e.Logf("%s: request OK duration=%.0fs tokens=%s reply=%q", id, duration.Seconds(), orQ(tokens), truncate(reply, 1000))
	}

	done := e.Now().In(c.Loc)
	st.LastRunAt, st.LastOK, st.LastError = iso(done), &ok, runError
	if claimed != "" {
		st.SlotOK, st.SlotError = &ok, runError
		if ok {
			st.LastSuccessSlot = claimed
		}
	}
	if err := e.Store.SaveRequestResult(&st); err != nil {
		e.Logf("%s: cannot save request result: %v", id, err)
	}
	if err := e.Store.AddRun(store.Run{
		AccountID: id, Slot: claimed, Manual: manual, StartedAt: iso(now), DurationMS: duration.Milliseconds(),
		OK: ok, Error: runError, Tokens: tokens, Reply: truncate(reply, 1000),
	}); err != nil {
		e.Logf("%s: cannot record run: %v", id, err)
	}
	if !ok && claimed != "" {
		e.notify(id, "failed", runError)
	}
	if !ok {
		return 1
	}
	return 0
}

func (e *Engine) jitter(c Config) time.Duration {
	limit := time.Duration(c.Jitter) * time.Second
	if cap := time.Duration(c.CatchUp) * time.Second / 2; limit > cap {
		limit = cap
	}
	if limit <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(limit)))
}

func (e *Engine) saveScheduleStep(st *store.State, trackingSince string) (bool, int) {
	saved, err := e.Store.SaveScheduleStep(st, trackingSince)
	if err != nil {
		e.Logf("%s: cannot save state: %v", st.AccountID, err)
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
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func orQ(s string) string {
	if s == "" {
		return "?"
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
			e.Logf("webhook: delivery failed")
			return
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			e.Logf("webhook: returned HTTP %d", resp.StatusCode)
		}
	}()
}

// Run loops until ctx ends: every tick it steps all enabled accounts, bounded
// by the configured concurrency.
func (e *Engine) Run(ctx context.Context) {
	var inflight sync.WaitGroup
	defer inflight.Wait()
	for ctx.Err() == nil {
		e.tick(ctx, &inflight)
		c := e.Config()
		now := e.Now()
		wait := tickInterval
		if next := schedule.Next(now, c.Loc, c.Clock); !next.IsZero() && next.Sub(now) < wait {
			wait = max(next.Sub(now), 0)
		}
		select {
		case <-time.After(wait):
		case <-e.wake:
		case <-ctx.Done():
		}
	}
}

func (e *Engine) tick(ctx context.Context, inflight *sync.WaitGroup) {
	accounts, err := e.Store.ListAccounts()
	if err != nil {
		e.Logf("tick: %v", err)
		return
	}
	sem := e.semaphore()
	for _, a := range accounts {
		if !a.Enabled {
			continue
		}
		inflight.Add(1)
		go func(id string) {
			defer inflight.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			e.Step(ctx, id, false)
		}(a.ID)
	}
}

// semaphore returns the shared slot pool, resized when concurrency changes.
func (e *Engine) semaphore() chan struct{} {
	e.semMu.Lock()
	defer e.semMu.Unlock()
	if n := e.Config().Concurrency; e.sem == nil || n != e.semSize {
		e.sem, e.semSize = make(chan struct{}, n), n
	}
	return e.sem
}
