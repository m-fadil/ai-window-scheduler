package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"

	"awsched/internal/store"
)

func TestConfigShowDistinguishesStoredActiveAndStopped(t *testing.T) {
	const oldURL = "https://example.test/old-secret"
	const newURL = "https://example.test/new-secret"
	var out bytes.Buffer
	c := cli{dataDir: t.TempDir(), in: strings.NewReader(newURL), out: &out, errOut: &out}
	st, err := c.openWrite()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	settings := store.Settings{
		Times: "07:59,13:00", TZ: "UTC", CatchUp: 60, Timeout: 90,
		Concurrency: 6, Jitter: 3, Prompt: "Reply OK", Effort: "low", Webhook: oldURL,
	}
	if err := st.SaveSettings(settings); err != nil {
		t.Fatal(err)
	}
	release, err := c.activateSettings(st, settings)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := c.configSet([]string{"--webhook-file", "-"}); err != nil {
		t.Fatal(err)
	}
	show := func() (bool, bool, bool) {
		t.Helper()
		out.Reset()
		if err := c.configShow([]string{"--json"}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), oldURL) || strings.Contains(out.String(), newURL) {
			t.Fatal("config show exposed a webhook URL")
		}
		var result struct {
			Stored          displayedSettings  `json:"stored"`
			Active          *displayedSettings `json:"active"`
			RestartRequired bool               `json:"restart_required"`
		}
		if err := json.Unmarshal(out.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Active != nil, result.RestartRequired, result.Stored.WebhookConfigured
	}
	if active, restart, configured := show(); !active || !restart || !configured {
		t.Fatalf("running with changed webhook: active=%v restart=%v configured=%v", active, restart, configured)
	}
	release()
	if err := c.configSet([]string{"--clear-webhook"}); err != nil {
		t.Fatal(err)
	}
	if active, restart, configured := show(); active || restart || configured {
		t.Fatalf("stopped with cleared webhook: active=%v restart=%v configured=%v", active, restart, configured)
	}
}

func TestSettingsViewPreventsRepublishUntilCallbackReturns(t *testing.T) {
	setValidSchedulerEnv(t)
	c := cli{dataDir: t.TempDir()}
	st, err := c.openWrite()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	old := defaults()
	release, err := c.activateSettings(st, old)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	nextGate, err := c.openSettingsLock(publicationLock, os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	defer nextGate.Close()

	if err := c.withSettingsView(st, func(view settingsView) error {
		if view.Active == nil || *view.Active != old {
			t.Fatalf("expected old daemon's active settings, got %+v", view)
		}
		release()
		if err := flockSettings(nextGate, syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("replacement daemon was not blocked while status was reading: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := flockSettings(nextGate, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("replacement daemon still blocked after read: %v", err)
	}
}

func setValidSchedulerEnv(t *testing.T) {
	t.Helper()
	t.Setenv("SCHEDULE_TIMES", "06:30")
	t.Setenv("TZ", "UTC")
	t.Setenv("CATCH_UP_SECONDS", "60")
	t.Setenv("REQUEST_TIMEOUT", "17")
	t.Setenv("CONCURRENCY", "4")
	t.Setenv("START_STAGGER_SECONDS", "3")
	t.Setenv("PROMPT", "Reply OK")
	t.Setenv("EFFORT", "low")
}

func TestStartupSeedsOnlyValidEnvironment(t *testing.T) {
	setValidSchedulerEnv(t)
	baseline := defaults()
	for _, tt := range []struct {
		name, key, invalid, corrected, errorText string
	}{
		{"malformed timeout", "REQUEST_TIMEOUT", "typo", "17", "request timeout must be positive"},
		{"local timezone", "TZ", "Local", "UTC", "invalid timezone"},
		{"empty timezone", "TZ", "", "UTC", "invalid timezone"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(tt.key, tt.invalid)
			c := cli{dataDir: t.TempDir()}
			st, err := c.openWrite()
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if _, err := loadStartupConfig(st); err == nil || !strings.Contains(err.Error(), tt.errorText) {
				t.Fatalf("expected %q, got %v", tt.errorText, err)
			}
			t.Setenv(tt.key, tt.corrected)
			t.Setenv("CONCURRENCY", "5")
			want := baseline
			want.Concurrency = 5
			cfg, err := loadStartupConfig(st)
			if err != nil || cfg.Settings != want {
				t.Fatalf("corrected environment on same volume: settings=%+v err=%v", cfg.Settings, err)
			}
			t.Setenv("REQUEST_TIMEOUT", "41")
			cfg, err = loadStartupConfig(st)
			if err != nil || cfg.Settings != want {
				t.Fatalf("valid startup did not persist settings: settings=%+v err=%v", cfg.Settings, err)
			}
		})
	}
}

func TestConfigSetRepairsOnlySelectedMalformedIntegers(t *testing.T) {
	setValidSchedulerEnv(t)
	dir := t.TempDir()
	c := cli{dataDir: dir}
	st, err := c.openWrite()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	want := defaults()
	if err := st.SaveSettings(want); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE settings SET value='typo' WHERE key IN ('catch_up', 'timeout')"); err != nil {
		t.Fatal(err)
	}

	requireCLI(t, dir, "", 2, "config", "set", "--catch-up", "0", "--timeout", "0", "--prompt", "must not persist")
	requireCLI(t, dir, "", 1, "config", "set", "--catch-up", "12", "--prompt", "must not persist")
	requireCLI(t, dir, "", 1, "config", "set", "--timeout", "24")
	requireCLI(t, dir, "", 0, "config", "set", "--catch-up", "0", "--timeout", "24")
	want.CatchUp, want.Timeout = 0, 24
	if got, err := st.LoadSettings(defaults()); err != nil || got != want {
		t.Fatalf("repair changed unrelated settings or lost replacements: settings=%+v err=%v", got, err)
	}
}

func TestConfigSetRejectsLocalAndEmptyTimezone(t *testing.T) {
	setValidSchedulerEnv(t)
	dir := t.TempDir()
	requireCLI(t, dir, "", 0, "config", "set", "--tz", "UTC")
	for _, tz := range []string{"Local", ""} {
		code, _, stderr := invokeCLI(dir, "", "config", "set", "--tz="+tz)
		if code != 2 || !strings.Contains(stderr, "invalid timezone") {
			t.Fatalf("config set --tz=%q: exit=%d stderr=%q", tz, code, stderr)
		}
	}
	st, err := store.Open(dbPath(dir), true)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if got, err := st.LoadSettings(store.Settings{}); err != nil || got.TZ != "UTC" {
		t.Fatalf("invalid time zone changed stored setting: tz=%q err=%v", got.TZ, err)
	}
}

func TestConfigSetDoesNotStoreUnselectedDefaults(t *testing.T) {
	setValidSchedulerEnv(t)
	dir := t.TempDir()
	requireCLI(t, dir, "", 0, "config", "set", "--timeout", "23")
	t.Setenv("TZ", "Europe/London")
	st, err := store.Open(dbPath(dir), true)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	got, err := st.LoadSettings(defaults())
	if err != nil || got.TZ != "Europe/London" || got.Timeout != 23 {
		t.Fatalf("selected and inherited settings: tz=%q timeout=%d err=%v", got.TZ, got.Timeout, err)
	}
}
