package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"awsched/internal/store"
)

func TestRejectUnknownInheritedEffort(t *testing.T) {
	setValidSchedulerEnv(t)
	t.Setenv("EFFORT", "typo")
	dir := t.TempDir()
	st, err := store.Open(dbPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := loadStartupConfig(st); err == nil || !strings.Contains(err.Error(), "effort") {
		t.Fatalf("startup accepted invalid effort: %v", err)
	}
	const key = `{"api_key":"sk-local"}`
	requireCLI(t, dir, key, 1, "account", "add", "a", "--provider", "codex", "--credentials", "-")
	requireCLI(t, dir, "", 2, "config", "set", "--timeout", "40")
	requireCLI(t, dir, "", 0, "config", "set", "--effort", "off")
	requireCLI(t, dir, key, 0, "account", "add", "a", "--provider", "codex", "--credentials", "-")
	a, err := st.GetAccount("a")
	if err != nil || a.Effort != "off" {
		t.Fatalf("could not repair default: %v %+v", err, a)
	}
}

func TestWebhookTransportAndSnapshotPrivacy(t *testing.T) {
	setValidSchedulerEnv(t)
	dir := t.TempDir()
	for _, invalid := range []string{"http://public.example/private", "https://user:private@example.test", "https://example.test#private", ""} {
		code, out, stderr := invokeCLI(dir, invalid, "config", "set", "--webhook-file", "-")
		if code != 2 || strings.Contains(out+stderr, "private") {
			t.Fatalf("unsafe or disclosed URL: %d %s%s", code, out, stderr)
		}
	}
	requireCLI(t, dir, "http://127.0.0.1:8999/hooks", 0, "config", "set", "--webhook-file", "-")
	requireCLI(t, dir, "https://hooks.example.test/private", 0, "config", "set", "--webhook-file", "-")
	c := cli{dataDir: dir}
	st, err := c.openWrite()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s, err := st.LoadSettings(defaults())
	if err != nil {
		t.Fatal(err)
	}
	release, err := c.activateSettings(st, s)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	out := requireCLI(t, dir, "", 0, "config", "show", "--json")
	if !strings.Contains(out, `"restart_required":false`) || strings.Count(out, `"webhook_configured":true`) != 2 {
		t.Fatalf("active fingerprint mismatch: %s", out)
	}
	requireCLI(t, dir, "", 0, "config", "set", "--clear-webhook")
	db, err := sql.Open("sqlite", dbPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var copies int
	if err := db.QueryRow(`SELECT count(*) FROM settings WHERE instr(value,'hooks.example.test')<>0`).Scan(&copies); err != nil || copies != 0 {
		t.Fatalf("active snapshot retained cleared secret: copies=%d err=%v", copies, err)
	}
}

func TestOfflineDeleteAndPrivateHistoryJSON(t *testing.T) {
	setValidSchedulerEnv(t)
	dir := t.TempDir()
	for _, id := range []string{"remove", "keep"} {
		requireCLI(t, dir, `{"api_key":"sk-local"}`, 0, "account", "add", id, "--provider", "codex", "--credentials", "-")
	}
	c := cli{dataDir: dir}
	st, err := c.openWrite()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.AddRun(store.Run{AccountID: "remove", Error: "private", Reply: "private", Tail: "private", DurationMS: 27}); err != nil {
		t.Fatal(err)
	}
	wire := requireCLI(t, dir, "", 0, "history", "remove", "--json")
	var items []struct {
		Result   string
		Duration int64 `json:"duration_ms"`
	}
	if err := json.Unmarshal([]byte(wire), &items); err != nil || len(items) != 1 || items[0].Result != "failed" || items[0].Duration != 27 || strings.Contains(wire, "private") {
		t.Fatalf("unsafe history: %v %s", err, wire)
	}
	requireCLI(t, dir, "", 2, "account", "delete", "remove")
	lock, err := c.lockDataDir(false)
	if err != nil {
		t.Fatal(err)
	}
	requireCLI(t, dir, "", 1, "account", "delete", "remove", "--yes")
	lock.Close()
	if _, err := st.GetAccount("remove"); err != nil {
		t.Fatal("account deleted without confirmation or while running")
	}
	unrelated := filepath.Join(dir, "remove", "private-notes")
	if err := os.WriteFile(unrelated, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireCLI(t, dir, "", 0, "account", "delete", "remove", "--yes")
	if _, err := st.GetAccount("remove"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("account still present: %v", err)
	}
	if runs, err := st.ListRuns("remove", 1); err != nil || len(runs) != 0 {
		t.Fatalf("history still present: %v %v", err, runs)
	}
	if _, err := os.Stat(filepath.Join(dir, "remove", "auth.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("credential not removed: %v", err)
	}
	if got, err := os.ReadFile(unrelated); err != nil || string(got) != "mine" {
		t.Fatal("removed unrelated file")
	}
	if status := requireCLI(t, dir, "", 0, "status", "keep", "--json"); !strings.Contains(status, `"credentials":"available"`) {
		t.Fatalf("other account damaged: %s", status)
	}
}
