package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"awsched/internal/engine"
	"awsched/internal/store"
)

const (
	activityLock    = "scheduler-active.lock"
	publicationLock = "scheduler-publication.lock"
)

type settingsView struct {
	Stored                  store.Settings
	Active                  *store.Settings
	ActiveWebhookConfigured bool
	RestartRequired         bool
}

func flockSettings(f *os.File, mode int) error {
	for {
		if err := syscall.Flock(int(f.Fd()), mode); !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func (c cli) openSettingsLock(name string, flags int) (*os.File, error) {
	return os.OpenFile(filepath.Join(c.dataDir, name), flags|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600)
}

// activateSettings is called under the daemon election lock, after validation.
// The gate keeps readers from crossing a publication between probing liveness
// and reading SQLite, even if a daemon exits and its replacement starts.
func (c cli) activateSettings(st *store.Store, settings store.Settings) (func(), error) {
	gate, err := c.openSettingsLock(publicationLock, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	defer gate.Close()
	if err := flockSettings(gate, syscall.LOCK_EX); err != nil {
		return nil, err
	}
	activity, err := c.openSettingsLock(activityLock, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	if err := flockSettings(activity, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		activity.Close()
		return nil, err
	}
	if err := st.SaveActiveSettings(settings); err != nil {
		activity.Close()
		return nil, err
	}
	return func() { activity.Close() }, nil
}

func (c cli) withSettingsView(st *store.Store, fn func(settingsView) error) error {
	d := defaults()
	readStored := func() error {
		stored, err := st.LoadSettings(d)
		if err != nil {
			return err
		}
		return fn(settingsView{Stored: stored})
	}
	gate, err := c.openSettingsLock(publicationLock, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return readStored()
	}
	if err != nil {
		return err
	}
	defer gate.Close()
	if err := flockSettings(gate, syscall.LOCK_SH); err != nil {
		return err
	}
	activity, err := c.openSettingsLock(activityLock, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return readStored()
	}
	if err != nil {
		return err
	}
	defer activity.Close()
	switch err := flockSettings(activity, syscall.LOCK_SH|syscall.LOCK_NB); {
	case err == nil:
		return readStored()
	case errors.Is(err, syscall.EWOULDBLOCK):
		stored, active, err := st.LoadSettingsWithActive(d)
		if err != nil {
			return err
		}
		// A daemon that exited during the read cannot be replaced until
		// we release the gate.
		err = flockSettings(activity, syscall.LOCK_SH|syscall.LOCK_NB)
		if err == nil {
			return readStored()
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		return fn(settingsView{Stored: stored, Active: &active.Settings,
			ActiveWebhookConfigured: active.WebhookFingerprint != "", RestartRequired: !active.Matches(stored)})
	default:
		return err
	}
}

func validateSettings(s store.Settings) (engine.Config, error) {
	if s.TZ == "" || s.TZ == "Local" {
		return engine.Config{}, fmt.Errorf("invalid timezone %q: specify a named time zone", s.TZ)
	}
	if s.Webhook != "" {
		u, err := url.Parse(s.Webhook)
		if err != nil || u.Hostname() == "" || u.User != nil || strings.Contains(s.Webhook, "#") ||
			(u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()))) {
			return engine.Config{}, errors.New("webhook requires HTTPS without userinfo or fragment (HTTP allowed for loopback only)")
		}
	}
	cfg, err := engine.BuildConfig(s)
	if err != nil {
		return cfg, err
	}
	// Health adds catch-up, timeout and ten seconds of slack.
	const healthBudget = (math.MaxInt64 - int64(10*time.Second)) / int64(time.Second)
	if int64(s.Timeout) > healthBudget || int64(s.CatchUp) > healthBudget-int64(s.Timeout) {
		return cfg, errors.New("catch-up and timeout together exceed the maximum supported duration")
	}
	if int64(s.Jitter) > math.MaxInt64/int64(time.Second) {
		return cfg, errors.New("jitter exceeds the maximum supported duration")
	}
	return cfg, nil
}

type displayedSettings struct {
	Times             string `json:"times"`
	TZ                string `json:"tz"`
	CatchUp           int    `json:"catch_up"`
	Timeout           int    `json:"timeout"`
	Concurrency       int    `json:"concurrency"`
	Jitter            int    `json:"jitter"`
	Prompt            string `json:"prompt"`
	Effort            string `json:"effort"`
	WebhookConfigured bool   `json:"webhook_configured"`
}

func displaySettings(s store.Settings) displayedSettings {
	return displayedSettings{
		Times: s.Times, TZ: s.TZ, CatchUp: s.CatchUp, Timeout: s.Timeout,
		Concurrency: s.Concurrency, Jitter: s.Jitter, Prompt: s.Prompt,
		Effort: s.Effort, WebhookConfigured: s.Webhook != "",
	}
}

func (s displayedSettings) writeText(w io.Writer, heading string) error {
	webhook := "not configured"
	if s.WebhookConfigured {
		webhook = "configured"
	}
	_, err := fmt.Fprintf(w, "%s:\n  times: %q\n  tz: %q\n  catch-up: %ds\n  timeout: %ds\n  concurrency: %d\n  jitter: %ds\n  prompt: %q\n  effort: %q\n  webhook: %s\n",
		heading, s.Times, s.TZ, s.CatchUp, s.Timeout, s.Concurrency, s.Jitter, s.Prompt, s.Effort, webhook)
	return err
}

func (c cli) configShow(args []string) error {
	fs := c.flags("config show")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return usageError("config show takes no positional arguments")
	}
	view, err := c.readSettingsView()
	if err != nil {
		return err
	}
	result := struct {
		Stored          displayedSettings  `json:"stored"`
		Active          *displayedSettings `json:"active"`
		RestartRequired bool               `json:"restart_required"`
	}{Stored: displaySettings(view.Stored)}
	if view.Active != nil {
		active := displaySettings(*view.Active)
		active.WebhookConfigured = view.ActiveWebhookConfigured
		result.Active = &active
		result.RestartRequired = view.RestartRequired
	}
	if *asJSON {
		return json.NewEncoder(c.out).Encode(result)
	}
	if err := result.Stored.writeText(c.out, "Stored settings"); err != nil {
		return err
	}
	if result.Active == nil {
		_, err := fmt.Fprintln(c.out, "Active settings: scheduler is not running")
		return err
	}
	if err := result.Active.writeText(c.out, "Active settings"); err != nil {
		return err
	}
	if result.RestartRequired {
		_, err := fmt.Fprintln(c.out, "Restart the scheduler to apply stored settings.")
		return err
	}
	return nil
}

func (c cli) readWebhook(path string) (string, error) {
	if path == "" {
		return "", usageError("--webhook-file requires a path or - for stdin")
	}
	r := c.in
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		r = f
	}
	const maxBytes = 8192
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxBytes {
		return "", usageError("webhook input exceeds %d bytes", maxBytes)
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", usageError("webhook input is empty; use --clear-webhook to remove it")
	}
	return value, nil
}

func changedSetting[T any](visited map[string]bool, name string, value *T) *T {
	if visited[name] {
		return value
	}
	return nil
}

func (c cli) configSet(args []string) error {
	fs := c.flags("config set")
	var changes store.Settings
	fs.StringVar(&changes.Times, "times", "", "comma-separated HH:MM schedule")
	fs.StringVar(&changes.TZ, "tz", "", "schedule timezone")
	fs.IntVar(&changes.CatchUp, "catch-up", 0, "catch-up window in seconds")
	fs.IntVar(&changes.Timeout, "timeout", 0, "request timeout in seconds")
	fs.IntVar(&changes.Concurrency, "concurrency", 0, "maximum concurrent requests")
	fs.IntVar(&changes.Jitter, "jitter", 0, "maximum start stagger in seconds")
	fs.StringVar(&changes.Prompt, "prompt", "", "default prompt")
	fs.StringVar(&changes.Effort, "effort", "", "default effort: off, none, minimal, low, medium, high, xhigh")
	webhookFile := fs.String("webhook-file", "", "read webhook URL from this file (or - for stdin)")
	clearWebhook := fs.Bool("clear-webhook", false, "remove the webhook URL")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return usageError("config set takes no positional arguments")
	}
	visited := make(map[string]bool, fs.NFlag())
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	if fs.NFlag() == 0 || (fs.NFlag() == 1 && visited["clear-webhook"] && !*clearWebhook) {
		return usageError("specify at least one setting to change")
	}
	if *clearWebhook && visited["webhook-file"] {
		return usageError("--webhook-file and --clear-webhook are mutually exclusive")
	}
	if visited["webhook-file"] {
		var err error
		changes.Webhook, err = c.readWebhook(*webhookFile)
		if err != nil {
			return err
		}
	}
	volume, err := c.lockForWrite(false)
	if err != nil {
		return err
	}
	defer volume.Close()
	st, err := c.openWrite()
	if err != nil {
		return err
	}
	defer st.Close()
	patch := store.SettingsPatch{
		Times:       changedSetting(visited, "times", &changes.Times),
		TZ:          changedSetting(visited, "tz", &changes.TZ),
		CatchUp:     changedSetting(visited, "catch-up", &changes.CatchUp),
		Timeout:     changedSetting(visited, "timeout", &changes.Timeout),
		Concurrency: changedSetting(visited, "concurrency", &changes.Concurrency),
		Jitter:      changedSetting(visited, "jitter", &changes.Jitter),
		Prompt:      changedSetting(visited, "prompt", &changes.Prompt),
		Effort:      changedSetting(visited, "effort", &changes.Effort),
	}
	if *clearWebhook || visited["webhook-file"] {
		patch.Webhook = &changes.Webhook
	}
	if err := st.PatchSettings(defaults(), patch, func(s store.Settings) error {
		if _, err := validateSettings(s); err != nil {
			return usageError("%v", err)
		}
		return nil
	}); err != nil {
		return err
	}
	_, err = fmt.Fprintln(c.out, "Stored settings saved. If the scheduler is running, restart it to apply changes.")
	return err
}
