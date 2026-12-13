package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"awsched/internal/provider"
	"awsched/internal/store"
)

func TestAccountAddResumesPendingWithOriginalDefaults(t *testing.T) {
	const id, raw = "codex-1", `{"OPENAI_API_KEY":"sk-first"}`
	dir := t.TempDir()
	accountDir := filepath.Join(dir, id)
	// Block the credential directory so the first run stops after claiming ID.
	if err := os.WriteFile(accountDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EFFORT", "low")
	c := cli{dataDir: dir, out: io.Discard}
	args := []string{id, "--provider", "codex", "--credentials", "-"}
	add := func(raw string, extra ...string) error {
		c.in = strings.NewReader(raw)
		return c.accountAdd(append(args, extra...))
	}
	if err := add(raw); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("failed credential write: got %v, want pending account error", err)
	}
	st, err := store.Open(dbPath(dir), true)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pending, err := st.AccountPending(id)
	if err != nil || !pending {
		t.Fatalf("pending = %v, err = %v", pending, err)
	}
	a, err := st.GetAccount(id)
	if err != nil || a.Enabled {
		t.Fatalf("pending account enabled = %v, err = %v", a.Enabled, err)
	}
	for _, op := range []func() error{
		func() error { return c.accountEnable([]string{id}, true) },
		func() error { return c.accountEnable([]string{id}, false) },
		func() error { return c.accountReplace([]string{id, "--credentials", "-"}) },
		func() error { return c.accountSet([]string{id, "--effort", "off"}) },
	} {
		if err := op(); err == nil || !strings.Contains(err.Error(), "retry the original") {
			t.Fatalf("pending account operation: got %v, want recovery guidance", err)
		}
	}
	if err := os.Remove(accountDir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EFFORT", "high")
	if err := add(raw, "--effort", "high"); err == nil || !strings.Contains(err.Error(), "different inputs") {
		t.Fatalf("different effort on retry: got %v, want mismatch", err)
	}
	if err := add(`{"OPENAI_API_KEY":"sk-other"}`); err == nil || !strings.Contains(err.Error(), "different inputs") {
		t.Fatalf("different credentials on retry: got %v, want mismatch", err)
	}
	if err := add(raw); err != nil {
		t.Fatal(err)
	}
	a, err = st.GetAccount(id)
	if err != nil || !a.Enabled || a.Effort != "low" {
		t.Fatalf("recovered account: enabled = %v, effort = %q, err = %v", a.Enabled, a.Effort, err)
	}
	pending, err = st.AccountPending(id)
	if err != nil || pending {
		t.Fatalf("after activation pending = %v, err = %v", pending, err)
	}
}

func TestAccountAddRestartPendingReplacesOnlyMatchingPendingCredentials(t *testing.T) {
	const (
		id       = "codex-1"
		original = `{"OPENAI_API_KEY":"sk-original"}`
		newRaw   = `{"OPENAI_API_KEY":"sk-recovery"}`
	)
	dir := t.TempDir()
	accountDir := filepath.Join(dir, id)
	c := cli{dataDir: dir, out: io.Discard}
	add := func(raw, name string, extra ...string) error {
		c.in = strings.NewReader(raw)
		return c.accountAdd(append([]string{id, "--provider", name, "--credentials", "-"}, extra...))
	}
	if err := add(newRaw, "codex", "--restart-pending"); err == nil || !strings.Contains(err.Error(), "requires an existing pending account") {
		t.Fatalf("restart with no pending account: %v", err)
	}
	// Block both attempts to write credentials, testing that the digest itself
	// is durable before either attempt touches the credential file.
	if err := os.WriteFile(accountDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := add(original, "codex", "--model", "original-model", "--effort", "low"); err == nil || !strings.Contains(err.Error(), "cannot store credentials") {
		t.Fatalf("failed initial write: %v", err)
	}
	for _, test := range []struct {
		raw, provider string
		args          []string
	}{
		{`{"api_key":"sk-ant-api-test"}`, "claude", nil},
		{newRaw, "codex", []string{"--model", "different-model"}},
		{newRaw, "codex", []string{"--effort", "high"}},
	} {
		if err := add(test.raw, test.provider, append([]string{"--restart-pending"}, test.args...)...); err == nil || !strings.Contains(err.Error(), "different inputs") {
			t.Fatalf("restart with provider %s and flags %v: got %v, want mismatch", test.provider, test.args, err)
		}
	}
	if err := add(newRaw, "codex"); err == nil || !strings.Contains(err.Error(), "different inputs") {
		t.Fatalf("rejected restarts changed the digest: %v", err)
	}
	if err := add(newRaw, "codex", "--restart-pending"); err == nil || !strings.Contains(err.Error(), "cannot store credentials") {
		t.Fatalf("failed restart write: %v", err)
	}
	if err := os.Remove(accountDir); err != nil {
		t.Fatal(err)
	}
	if err := add(original, "codex"); err == nil || !strings.Contains(err.Error(), "different inputs") {
		t.Fatalf("original digest still accepted after restart: %v", err)
	}
	if err := add(newRaw, "codex"); err != nil {
		t.Fatalf("exact retry with new credentials: %v", err)
	}
	if err := add(original, "codex", "--restart-pending"); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("restart of registered account: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(accountDir, "auth.json"))
	if err != nil || string(got) != newRaw {
		t.Fatalf("recovery did not preserve the replacement credentials (read error: %v)", err)
	}
	st, err := store.Open(dbPath(dir), true)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a, err := st.GetAccount(id)
	if err != nil || !a.Enabled || a.Model != "original-model" || a.Effort != "low" {
		t.Fatalf("recovered account: %+v, err=%v", a, err)
	}
}

func TestConcurrentAccountAddPreservesWinnerCredentials(t *testing.T) {
	const id = "codex-1"
	dir := t.TempDir()
	start := make(chan struct{})
	type result struct {
		raw string
		err error
	}
	results := make(chan result, 2)
	for _, raw := range []string{`{"OPENAI_API_KEY":"sk-first"}`, `{"OPENAI_API_KEY":"sk-second"}`} {
		go func() {
			c := cli{dataDir: dir, in: strings.NewReader(raw), out: io.Discard}
			<-start
			err := c.accountAdd([]string{id, "--provider", "codex", "--credentials", "-"})
			results <- result{raw, err}
		}()
	}
	close(start)
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	if winner.err != nil || loser.err == nil || !strings.Contains(loser.err.Error(), "already registered") {
		t.Fatalf("concurrent add: got %v and %v, want success and already registered", winner.err, loser.err)
	}
	got, err := os.ReadFile(filepath.Join(dir, id, "auth.json"))
	if err != nil || string(got) != winner.raw {
		t.Fatalf("redundant add did not preserve the winning credentials (read error: %v)", err)
	}
}

func TestIncompleteClaudeOAuthCannotOnboardReplaceOrEnable(t *testing.T) {
	const raw = `{"claudeAiOauth":{"accessToken":"archived"}}`
	dir := t.TempDir()
	st, err := store.Open(dbPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateAccount(store.Account{ID: "archived", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	if err := provider.ImportCredentials(t.Context(), dir, "archived", "claude", strings.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	c := cli{dataDir: dir, out: io.Discard}
	for _, op := range []func() error{
		func() error { return c.accountAdd([]string{"new", "--provider", "claude", "--credentials", "-"}) },
		func() error { return c.accountReplace([]string{"archived", "--credentials", "-"}) },
		func() error { return c.accountEnable([]string{"archived"}, true) },
	} {
		c.in = strings.NewReader(raw)
		if err := op(); err == nil || !strings.Contains(err.Error(), "refreshToken") {
			t.Fatalf("Claude OAuth: got %v, want missing field guidance", err)
		}
	}
	if _, err := st.GetAccount("new"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("invalid input created an account: %v", err)
	}
	a, err := st.GetAccount("archived")
	if err != nil || a.Enabled {
		t.Fatalf("archived account enabled = %v, err = %v", a.Enabled, err)
	}
}

func TestAccountDisableWorksOnPreOnboardingDatabase(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dbPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateAccount(store.Account{ID: "obsolete", Provider: "removed", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	readOnly, err := store.Open(dbPath(dir), true)
	if err != nil {
		t.Fatal(err)
	}
	defer readOnly.Close()
	pending, err := readOnly.AccountPending("obsolete")
	if err != nil || pending {
		t.Fatalf("preexisting database pending = %v, err = %v", pending, err)
	}
	c := cli{dataDir: dir, out: io.Discard}
	if err := c.accountEnable([]string{"obsolete"}, false); err != nil {
		t.Fatal(err)
	}
	a, err := readOnly.GetAccount("obsolete")
	if err != nil || a.Enabled {
		t.Fatalf("obsolete account enabled = %v, err = %v", a.Enabled, err)
	}
}

func TestAccountSetClearsPromptWithoutEnabling(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dbPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	old := store.Account{ID: "test", Provider: "codex", Model: "old-model", Effort: "high", Prompt: "override"}
	if err := st.CreateAccount(old); err != nil {
		t.Fatal(err)
	}
	c := cli{dataDir: dir, out: io.Discard}
	if err := c.accountSet([]string{old.ID, "--model", "new-model", "--effort", "off", "--prompt="}); err != nil {
		t.Fatal(err)
	}
	a, err := st.GetAccount(old.ID)
	if err != nil {
		t.Fatal(err)
	}
	if a.Enabled || a.Provider != old.Provider || a.Model != "new-model" || a.Effort != "off" || a.Prompt != "" {
		t.Fatalf("unexpected account settings: %+v", a)
	}
}

func TestCredentialReplaceDoesNotBlockConcurrentImportWhileReading(t *testing.T) {
	const id, raw = "codex-1", `{"OPENAI_API_KEY":"sk-replacement"}`
	dir := t.TempDir()
	st, err := store.Open(dbPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateAccount(store.Account{ID: id, Provider: "codex"}); err != nil {
		t.Fatal(err)
	}
	// A credential update can finish before interactive input is available.
	in := io.MultiReader(onboardingReadFunc(func([]byte) (int, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if err := provider.ImportCredentials(ctx, dir, id, "codex", strings.NewReader(`{"OPENAI_API_KEY":"sk-interim"}`)); err != nil {
			t.Fatalf("concurrent credential import while reading input: %v", err)
		}
		return 0, io.EOF
	}), strings.NewReader(raw))
	c := cli{dataDir: dir, in: in, out: io.Discard}
	if err := c.accountReplace([]string{id, "--credentials", "-"}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, id, "auth.json"))
	if err != nil || string(got) != raw {
		t.Fatalf("replace did not publish the new input (read error: %v)", err)
	}
}

type onboardingReadFunc func([]byte) (int, error)

func (r onboardingReadFunc) Read(p []byte) (int, error) { return r(p) }
