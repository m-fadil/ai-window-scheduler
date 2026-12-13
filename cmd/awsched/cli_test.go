package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"awsched/internal/store"
)

func invokeCLI(dir, input string, args ...string) (int, string, string) {
	var out, stderr bytes.Buffer
	c := cli{dataDir: dir, in: strings.NewReader(input), out: &out, errOut: &stderr}
	code := c.run(args)
	return code, out.String(), stderr.String()
}

func requireCLI(t *testing.T, dir, input string, wantCode int, args ...string) string {
	t.Helper()
	code, out, stderr := invokeCLI(dir, input, args...)
	if code != wantCode {
		t.Fatalf("%v: exit=%d want=%d stdout=%q stderr=%q", args, code, wantCode, out, stderr)
	}
	return out
}

func TestCLIHelpAndReadOnlyCommandsOnFreshVolume(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "uninitialized")
	help := requireCLI(t, dir, "", 0, "--help")
	for _, word := range []string{"status", "account", "config", "history", "serve", "healthcheck", "--version"} {
		if !strings.Contains(help, word) {
			t.Errorf("help is missing %q", word)
		}
	}
	if got := requireCLI(t, dir, "", 0); got != help {
		t.Fatal("bare invocation did not show root help")
	}
	for _, args := range [][]string{{"account", "add", "--help"}, {"account", "add", "a", "--help"}, {"help", "account", "add"}} {
		if got := requireCLI(t, dir, "", 0, args...); !strings.Contains(got, "--credentials") || !strings.Contains(got, "docker compose exec -T") {
			t.Fatalf("missing actionable onboarding help: %s", got)
		}
	}
	if got := requireCLI(t, dir, "", 0, "--version"); !strings.HasPrefix(got, "awsched ") || len(strings.Fields(got)) != 2 {
		t.Fatalf("invalid version output: %q", got)
	}
	if got := requireCLI(t, dir, "", 0, "status"); !strings.Contains(got, "No accounts registered") {
		t.Fatalf("missing setup hint: %s", got)
	}
	requireCLI(t, dir, "", 0, "config", "show", "--json")
	requireCLI(t, dir, "", 1, "healthcheck")
	requireCLI(t, dir, "", 2, "serve", "stray-arg")
	requireCLI(t, dir, "", 2, "account", "unknown")
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only commands touched DATA_DIR: %v", err)
	}
}

func TestCLIContextualHelpWithoutDataAccess(t *testing.T) {
	// Help must work even when the data directory cannot be opened.
	dir := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		command string
		want    []string
	}{
		{"account", []string{"list", "awsched account COMMAND --help"}},
		{"account list", []string{"one per line", "pending"}},
		{"account add", []string{"--provider NAME", "codex, claude", "~/.claude/.credentials.json", "user:inference", "--effort EFFORT", "xhigh"}},
		{"account credentials", []string{"awsched account credentials replace --help"}},
		{"account credentials replace", []string{"--credentials FILE|-", "stdin", "Claude Code OAuth"}},
		{"config set", []string{"--times", "HH:MM", "--webhook-file", "--clear-webhook"}},
	} {
		args := strings.Fields(tc.command)
		got := requireCLI(t, dir, "", 0, append(args, "--help")...)
		if alt := requireCLI(t, dir, "", 0, append([]string{"help"}, args...)...); got != alt {
			t.Errorf("%s --help and help %s disagree", tc.command, tc.command)
		}
		for _, text := range append(tc.want, "Usage: awsched "+tc.command, "Examples:") {
			if !strings.Contains(got, text) {
				t.Errorf("%s --help is missing %q:\n%s", tc.command, text, got)
			}
		}
	}
}

func TestAccountListAndStatusRows(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if got := requireCLI(t, dir, "", 0, "account", "list"); got != "" {
		t.Fatalf("unexpected empty list: %q", got)
	}
	const oauth = `{"claudeAiOauth":{"accessToken":"sk-ant-oat01-private","refreshToken":"sk-ant-ort01-private","expiresAt":1234567890000,"scopes":["user:inference"]}}`
	requireCLI(t, dir, strings.Replace(oauth, "user:inference", "user:profile", 1), 1, "account", "add", "bad", "--provider", "claude", "--credentials", "-")
	requireCLI(t, dir, oauth, 0, "account", "add", "z", "--provider", "claude", "--credentials", "-", "--model", "claude-test", "--label", "Work account")
	requireCLI(t, dir, "", 0, "account", "disable", "z")
	requireCLI(t, dir, `{"api_key":"sk-test"}`, 0, "account", "add", "a", "--provider", "codex", "--credentials", "-", "--model", "example", "--effort", "low")
	requireCLI(t, dir, `{"api_key":"private","base_url":"https://example.org","model":"gateway"}`, 0, "account", "add", "b", "--provider", "custom", "--credentials", "-")
	if got := requireCLI(t, dir, "", 0, "account", "list"); got != "a\nb\nz\n" {
		t.Fatalf("unexpected IDs: %q", got)
	}
	for _, args := range [][]string{{"status"}, {"status", "z"}} {
		out := requireCLI(t, dir, "", 0, args...)
		if strings.Contains(out, "private") || strings.Contains(out, "Model:") || strings.Contains(out, "Effort:") {
			t.Fatalf("unexpected status details: %s", out)
		}
		rows := map[string]bool{}
		for line := range strings.SplitSeq(out, "\n") {
			rows[strings.Join(strings.Fields(line), " ")] = true
		}
		if !rows["z Work account claude claude-test - disabled available never never"] || (len(args) == 1 &&
			(!rows["a - codex example low enabled available never never"] || !rows["b - custom gateway - enabled available never never"])) {
			t.Fatalf("missing status row: %s", out)
		}
	}
	requireCLI(t, dir, "", 0, "account", "set", "z", "--label", "Personal")
	requireCLI(t, dir, "", 0, "account", "set", "z", "--model", "another-model")
	requireCLI(t, dir, "", 2, "account", "set", "z", "--label", "bad\nrow")
	var report statusReport
	wire := requireCLI(t, dir, "", 0, "status", "z", "--json")
	if err := json.Unmarshal([]byte(wire), &report); err != nil || len(report.Accounts) != 1 || report.Accounts[0].Label != "Personal" {
		t.Fatalf("label not preserved: %s", wire)
	}
	requireCLI(t, dir, "", 0, "account", "set", "z", "--label=")
	if got := requireCLI(t, dir, "", 0, "status", "z"); !strings.Contains(strings.Join(strings.Fields(got), " "), "z - claude another-model - disabled") {
		t.Fatalf("clearing label changed account settings: %s", got)
	}
}

func TestCLIAccountLifecycleAndSafeHistory(t *testing.T) {
	dir := t.TempDir()
	const initial = `{"api_key":"sk-local-initial"}`
	const replacement = `{"api_key":"sk-local-replacement"}`
	const legacySecret = "legacy-secret-never-print"
	input := filepath.Join(dir, "host-auth.json")
	if err := os.WriteFile(input, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	requireCLI(t, dir, "", 0, "account", "add", "codex-a", "--provider", "codex", "--credentials", input, "--model", "gpt-4.1", "--effort", "off")
	requireCLI(t, dir, `{"claudeAiOauth":{"accessToken":"old"}}`, 1, "account", "add", "bad-claude", "--provider", "claude", "--credentials", "-")
	requireCLI(t, dir, replacement, 1, "account", "add", "codex-a", "--provider", "codex", "--credentials", "-")
	file := filepath.Join(dir, "codex-a", "auth.json")
	assertFile := func(want string) {
		t.Helper()
		got, err := os.ReadFile(file)
		if err != nil || string(got) != want {
			t.Fatalf("unexpected credentials file content (read error: %v)", err)
		}
	}
	assertFile(initial)
	requireCLI(t, dir, `{"claudeAiOauth":{"accessToken":"wrong"}}`, 1, "account", "credentials", "replace", "codex-a", "--credentials", "-")
	assertFile(initial)
	requireCLI(t, dir, replacement, 0, "account", "credentials", "replace", "codex-a", "--credentials", "-")
	assertFile(replacement)
	requireCLI(t, dir, "", 0, "account", "disable", "codex-a")
	st, err := store.Open(dbPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a, err := st.GetAccount("codex-a")
	if err != nil || a.Enabled || a.Model != "gpt-4.1" || a.Effort != "off" {
		t.Fatalf("unexpected account settings: model=%q effort=%q enabled=%v error=%v", a.Model, a.Effort, a.Enabled, err)
	}
	if _, err := st.GetAccount("bad-claude"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("invalid import registered an account: %v", err)
	}
	if err := st.AddRun(store.Run{AccountID: a.ID, StartedAt: "2026-07-01T07:59:00Z", Error: legacySecret, Reply: legacySecret, Tail: legacySecret}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddRun(store.Run{AccountID: a.ID, StartedAt: "2026-07-01T13:00:00Z", Error: "context deadline exceeded", Reply: legacySecret}); err != nil {
		t.Fatal(err)
	}
	history := requireCLI(t, dir, "", 0, "history", a.ID, "--limit", "1")
	if !strings.Contains(history, "Provider request timed out") || strings.Contains(history, "07:59") || strings.Contains(history, legacySecret) {
		t.Fatalf("unexpected limited history: %s", history)
	}
	if got := requireCLI(t, dir, "", 0, "history", a.ID); strings.Contains(got, legacySecret) {
		t.Fatal("history disclosed legacy response data")
	}
	requireCLI(t, dir, "", 2, "history", a.ID, "--limit", "0")
	requireCLI(t, dir, "", 2, "history", a.ID, "--limit", "201")
	state, err := st.GetState(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	failed := false
	state.LastOK, state.LastError = &failed, legacySecret
	if err := st.SaveState(state); err != nil {
		t.Fatal(err)
	}
	var status statusReport
	wire := requireCLI(t, dir, "", 0, "status", a.ID, "--json")
	if err := json.Unmarshal([]byte(wire), &status); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(wire, legacySecret) || len(status.Accounts) != 1 || status.Accounts[0].State != "disabled" || status.Accounts[0].Credentials != "available" || status.Accounts[0].RunResult != "failed" {
		t.Fatalf("unexpected status: %s", wire)
	}
	requireCLI(t, dir, "", 0, "account", "set", a.ID, "--model", "gpt-4.1-mini", "--prompt", "OK only.")
	requireCLI(t, dir, "", 0, "account", "set", a.ID, "--prompt=")
	edited, err := st.GetAccount(a.ID)
	if err != nil || edited.Enabled || edited.Model != "gpt-4.1-mini" || edited.Effort != "off" || edited.Prompt != "" {
		t.Fatalf("account edit did not preserve unrelated settings or restore prompt inheritance: %+v (%v)", edited, err)
	}
	requireCLI(t, dir, "", 0, "account", "enable", a.ID)
	if a, err := st.GetAccount(a.ID); err != nil || !a.Enabled {
		t.Fatalf("account was not enabled: %v", err)
	}
}

func TestStatusAndHealthFollowRunningScheduleUntilRestart(t *testing.T) {
	dir := t.TempDir()
	requireCLI(t, dir, "", 0, "config", "set", "--times", "06:00,18:00", "--tz", "UTC")
	requireCLI(t, dir, `{"api_key":"sk-local"}`, 0, "account", "add", "a", "--provider", "codex", "--credentials", "-")
	c := cli{dataDir: dir}
	st, err := c.openWrite()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	old, err := st.LoadSettings(defaults())
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := validateSettings(old)
	if err != nil {
		t.Fatal(err)
	}
	state, err := st.GetState("a")
	if err != nil {
		t.Fatal(err)
	}
	state.Schedule, state.TrackingSince = cfg.Label, time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339)
	if err := st.SaveState(state); err != nil {
		t.Fatal(err)
	}
	release, err := c.activateSettings(st, old)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	requireCLI(t, dir, "", 2, "config", "set", "--times", "07:30", "--tz", "Bad/Timezone")
	if got, err := st.LoadSettings(defaults()); err != nil || got != old {
		t.Fatalf("invalid config changed stored settings: %v", err)
	}
	requireCLI(t, dir, "", 0, "config", "set", "--times", "19:30")
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	report, err := c.readStatus("", now)
	if err != nil || report.Daemon != "running" || !report.RestartRequired || report.NextSlot == nil || report.NextSlot.Hour() != 18 {
		t.Fatalf("status used new schedule before restart: %+v (%v)", report, err)
	}
	requireCLI(t, dir, "", 0, "healthcheck")
	release()
	requireCLI(t, dir, "", 1, "healthcheck")
	report, err = c.readStatus("", now)
	if err != nil || report.Daemon != "stopped" || report.RestartRequired || report.NextSlot != nil {
		t.Fatalf("stale snapshot counted as running: %+v (%v)", report, err)
	}
	stored, err := st.LoadSettings(defaults())
	if err != nil {
		t.Fatal(err)
	}
	releaseNew, err := c.activateSettings(st, stored)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseNew()
	report, err = c.readStatus("", now)
	if err != nil || report.RestartRequired || report.NextSlot == nil || report.NextSlot.Hour() != 19 || report.NextSlot.Minute() != 30 {
		t.Fatalf("status did not switch to new schedule on restart: %+v (%v)", report, err)
	}
}

func TestConfigConcurrentPatchesPreserveBothChanges(t *testing.T) {
	dir := t.TempDir()
	requireCLI(t, dir, "", 0, "config", "set", "--times", "08:00")
	start := make(chan struct{})
	failures := make(chan string, 2)
	for _, patch := range [][]string{{"--timeout", "21"}, {"--concurrency", "7"}} {
		go func() {
			<-start
			code, _, stderr := invokeCLI(dir, "", append([]string{"config", "set"}, patch...)...)
			if code != 0 {
				failures <- stderr
			} else {
				failures <- ""
			}
		}()
	}
	close(start)
	for range 2 {
		if failure := <-failures; failure != "" {
			t.Fatal(failure)
		}
	}
	st, err := store.Open(dbPath(dir), true)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s, err := st.LoadSettings(defaults())
	if err != nil || s.Timeout != 21 || s.Concurrency != 7 || s.Times != "08:00" {
		t.Fatalf("concurrent patch lost a setting: timeout=%d concurrency=%d times=%q err=%v", s.Timeout, s.Concurrency, s.Times, err)
	}
}

func TestCLIHelpFlagAsLiteralPrompt(t *testing.T) {
	dir := t.TempDir()
	requireCLI(t, dir, "", 0, "config", "set", "--prompt", "--help")
	requireCLI(t, dir, `{"api_key":"sk-local"}`, 0, "account", "add", "a", "--provider", "codex", "--credentials", "-")
	requireCLI(t, dir, "", 0, "account", "set", "a", "--prompt", "-h")
	st, err := store.Open(dbPath(dir), true)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if s, err := st.LoadSettings(defaults()); err != nil || s.Prompt != "--help" {
		t.Fatalf("config prompt not persisted: %q (%v)", s.Prompt, err)
	}
	if a, err := st.GetAccount("a"); err != nil || a.Prompt != "-h" {
		t.Fatalf("account prompt not persisted: %q (%v)", a.Prompt, err)
	}
	requireCLI(t, dir, "", 2, "status", "", "--json")
	requireCLI(t, dir, "", 2, "status", "--json", "")
}

func TestStatusPendingAndCurrentAttempt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const raw = `{"api_key":"sk-local"}`
	args := []string{"account", "add", "a", "--provider", "codex", "--credentials", "-"}
	requireCLI(t, dir, raw, 1, args...)
	c := cli{dataDir: dir}
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	report, err := c.readStatus("a", now)
	if err != nil || len(report.Accounts) != 1 || report.Accounts[0].State != "pending" {
		t.Fatalf("unfinished registration did not report pending: %+v (%v)", report, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	requireCLI(t, dir, raw, 0, args...)
	st, err := c.openWrite()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	state, err := st.GetState("a")
	if err != nil {
		t.Fatal(err)
	}
	state.RunningStarted, state.LastRunAt = now.Add(-time.Second).Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339)
	if err := st.SaveState(state); err != nil {
		t.Fatal(err)
	}
	assertAttempt := func(want string) {
		t.Helper()
		report, err := c.readStatus("a", now)
		if err != nil || len(report.Accounts) != 1 {
			t.Fatalf("status did not report the account: %+v (%v)", report, err)
		}
		a := report.Accounts[0]
		if a.State != "enabled" || a.RunResult != want || a.LastRun != state.RunningStarted {
			t.Fatalf("status did not pair %s with current attempt start: %+v", want, a)
		}
	}
	assertAttempt("interrupted")
	s, err := st.LoadSettings(defaults())
	if err != nil {
		t.Fatal(err)
	}
	release, err := c.activateSettings(st, s)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	assertAttempt("running")
}
