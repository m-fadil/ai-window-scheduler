package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSchedulePreviewFreshVolume(t *testing.T) {
	setValidSchedulerEnv(t)
	dir := filepath.Join(t.TempDir(), "uninitialized")
	before := time.Now()
	out := requireCLI(t, dir, "", 0, "schedule", "preview", "--json")
	var report struct {
		TZ    string      `json:"tz"`
		Slots []time.Time `json:"slots"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if report.TZ != "UTC" || len(report.Slots) != 5 {
		t.Fatalf("unexpected preview: %s", out)
	}
	first := report.Slots[0]
	if !first.After(before) || first.After(time.Now().Add(24*time.Hour)) || first.UTC().Format("15:04:05") != "06:30:00" {
		t.Fatalf("not the next configured slot: %s", out)
	}
	for i, slot := range report.Slots {
		if !slot.Equal(first.AddDate(0, 0, i)) {
			t.Fatalf("expected consecutive daily slots: %s", out)
		}
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preview touched DATA_DIR: %v", err)
	}
}

func TestSchedulePreviewUsesActiveThenStoredSettings(t *testing.T) {
	setValidSchedulerEnv(t)
	c := cli{dataDir: t.TempDir()}
	st, err := c.openWrite()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	stored := defaults()
	stored.Times = "13:45"
	if err := st.SaveSettings(stored); err != nil {
		t.Fatal(err)
	}
	active := stored
	active.Times, active.TZ = "09:25", "Asia/Jakarta"
	release, err := c.activateSettings(st, active)
	if err != nil {
		t.Fatal(err)
	}
	check := func(tz, suffix string) {
		t.Helper()
		out := requireCLI(t, c.dataDir, "", 0, "schedule", "preview", "--count", "1")
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) != 2 || !strings.Contains(lines[0], tz) || !strings.HasSuffix(lines[1], suffix) {
			t.Fatalf("expected %s slot ending in %s: %s", tz, suffix, out)
		}
		if _, err := time.Parse(time.RFC3339, lines[1]); err != nil {
			t.Fatal(err)
		}
	}
	defer release()
	check("Asia/Jakarta", "T09:25:00+07:00")
	release()
	check("UTC", "T13:45:00Z")
}

func TestSchedulePreviewRejectsInvalidInput(t *testing.T) {
	setValidSchedulerEnv(t)
	dir := t.TempDir()
	for _, arg := range []string{"--count=-1", "--count=0", "--count=101", "--count=one", "unexpected"} {
		requireCLI(t, dir, "", 2, "schedule", "preview", arg)
	}
	t.Setenv("SCHEDULE_TIMES", "7:30")
	requireCLI(t, dir, "", 1, "schedule", "preview")
}
