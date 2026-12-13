package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"awsched/internal/provider"
	"awsched/internal/store"
)

const snapshotAuth = `{"OPENAI_API_KEY":"sk-snapshot-secret"}`

func snapshotSource(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	requireCLI(t, dir, snapshotAuth, 0, "account", "add", "paused", "--provider", "codex", "--credentials", "-", "--effort", "low")
	requireCLI(t, dir, "", 0, "account", "disable", "paused")
	return dir
}

func snapshotCommand(t *testing.T, dir string, want int, args ...string) {
	t.Helper()
	code, out, stderr := invokeCLI(dir, "", args...)
	if strings.Contains(out+stderr, "snapshot-secret") {
		t.Fatal("snapshot command exposed a secret")
	}
	if code != want {
		t.Fatalf("%v: exit=%d want=%d stdout=%q stderr=%q", args, code, want, out, stderr)
	}
}

func TestSnapshotRoundTripIncludesCommittedWALAndPendingImports(t *testing.T) {
	src := snapshotSource(t)
	const extra = `{"api_key":"sk-ant-api-snapshot-secret"}`
	if err := provider.ImportCredentials(t.Context(), src, "extra", "claude", strings.NewReader(extra)); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dbPath(src), false)
	if err != nil {
		t.Fatal(err)
	}
	// Keep this connection open: committed settings, claims and history are
	// still in the WAL, as they can be after an unclean shutdown.
	defer st.Close()
	settings := store.Settings{Times: "03:04", TZ: "UTC", CatchUp: 30, Timeout: 90, Concurrency: 2, Jitter: 1, Prompt: "snapshot-secret", Effort: "low", Webhook: "https://example.test/snapshot-secret"}
	if err := st.SaveSettings(settings); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"before-file", "before-index"} {
		a := store.Account{ID: id, Provider: "codex", Effort: "low"}
		if err := st.BeginOnboarding(a, sha256.Sum256([]byte(snapshotAuth)), false, false, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(src, "before-index"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"before-index/auth.json", "paused/unrelated.json", "other.json", "daemon.lock"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(snapshotAuth), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("paused", filepath.Join(src, "other")); err != nil {
		t.Fatal(err)
	}
	const slot = "2026-08-12T03:04:00Z"
	if err := st.SaveState(store.State{AccountID: "paused", LastSlot: slot}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddRun(store.Run{AccountID: "paused", StartedAt: slot, OK: true, Reply: "snapshot-secret"}); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(t.TempDir(), "saved data", "snapshot")
	snapshotCommand(t, src, 0, "backup", backup)
	checkSnapshotTree(t, src, backup, true)
	for _, mounted := range []bool{true, false} {
		target := filepath.Join(t.TempDir(), "data")
		var original os.FileInfo
		if mounted {
			if err := os.Mkdir(target, 0o755); err != nil {
				t.Fatal(err)
			}
			original, err = os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
		}
		snapshotCommand(t, target, 0, "restore", backup)
		checkSnapshotTree(t, src, target, false)
		if current, err := os.Stat(target); err != nil || (mounted && !os.SameFile(original, current)) {
			t.Fatalf("restore replaced mount point: %v", err)
		}
		db, err := store.Open(dbPath(target), true)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := db.LoadSettings(store.Settings{}); err != nil || got != settings {
			t.Fatalf("settings not restored: %v", err)
		}
		if a, err := db.GetAccount("paused"); err != nil || a.Enabled {
			t.Fatalf("disabled account not preserved: %v", err)
		}
		if state, err := db.GetState("paused"); err != nil || state.LastSlot != slot {
			t.Fatalf("claim not restored: %v", err)
		}
		if runs, err := db.ListRuns("paused", 2); err != nil || len(runs) != 1 || !runs[0].OK || runs[0].StartedAt != slot {
			t.Fatalf("history not restored: %v", err)
		}
		for _, id := range []string{"before-file", "before-index"} {
			if pending, err := db.AccountPending(id); err != nil || !pending {
				t.Fatalf("lost pending registration %s: %v", id, err)
			}
		}
		db.Close()
		requireCLI(t, target, snapshotAuth, 0, "account", "add", "before-index", "--provider", "codex", "--credentials", "-")
	}
}

func checkSnapshotTree(t *testing.T, src, dir string, backup bool) {
	t.Helper()
	want := map[string]bool{".": true, "state.db": true, "credentials.json": true, "paused": true, "paused/auth.json": true, "extra": true, "extra/.credentials.json": true, "before-index": true, "before-index/auth.json": true}
	if backup {
		want[manifestName] = true
	}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if !want[name] {
			t.Fatalf("unexpected file copied: %s", name)
		}
		delete(want, name)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			if info.Mode().Perm() != 0o700 {
				t.Errorf("%s not private: %v", name, info.Mode())
			}
			return nil
		}
		if info.Mode() != 0o600 {
			t.Errorf("%s not a private regular file: %v", name, info.Mode())
		}
		if name != "state.db" && name != manifestName {
			original, err := os.ReadFile(filepath.Join(src, name))
			if err != nil {
				return err
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
				t.Errorf("%s contents changed: %v", name, err)
			}
		}
		return nil
	})
	if err != nil || len(want) != 0 {
		t.Fatalf("snapshot tree incomplete: missing=%v error=%v", want, err)
	}
}

func TestSnapshotRejectsTamperingBeforePublication(t *testing.T) {
	src := snapshotSource(t)
	for _, name := range []string{"state.db", "credentials.json", "paused/auth.json", manifestName, "symlink", "fifo"} {
		t.Run(name, func(t *testing.T) {
			backup := filepath.Join(t.TempDir(), "backup")
			snapshotCommand(t, src, 0, "backup", backup)
			switch name {
			case "symlink", "fifo":
				path := filepath.Join(backup, "paused/auth.json")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if name == "symlink" {
					if err := os.Symlink(filepath.Join(src, "paused/auth.json"), path); err != nil {
						t.Fatal(err)
					}
				} else if err := unix.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
			case manifestName:
				if err := os.WriteFile(filepath.Join(backup, name), []byte(`{"version":9}`), 0o600); err != nil {
					t.Fatal(err)
				}
			default:
				// Even syntactically valid JSON changes must be detected.
				f, err := os.OpenFile(filepath.Join(backup, name), os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteString("\n"); err != nil {
					t.Fatal(err)
				}
				f.Close()
			}
			target := t.TempDir()
			snapshotCommand(t, target, 1, "restore", backup)
			if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
				t.Fatalf("failed restore left partial data: %v %v", entries, err)
			}
		})
	}
}

func TestSnapshotExcludesActiveWritersAndOverlappingPaths(t *testing.T) {
	src, parent := snapshotSource(t), t.TempDir()
	backup := filepath.Join(parent, "backup")
	lock, err := (cli{dataDir: src}).lockDataDir(false)
	if err != nil {
		t.Fatal(err)
	}
	snapshotCommand(t, src, 1, "backup", backup)
	lock.Close()
	snapshotCommand(t, src, 0, "backup", backup)
	target := t.TempDir()
	lock, err = (cli{dataDir: target}).lockDataDir(false)
	if err != nil {
		t.Fatal(err)
	}
	snapshotCommand(t, target, 1, "restore", backup)
	lock.Close()
	snapshotCommand(t, src, 1, "backup", backup)
	snapshotCommand(t, src, 1, "backup", target)
	snapshotCommand(t, src, 1, "restore", backup)
	snapshotCommand(t, src, 1, "backup", filepath.Join(src, "nested", "snapshot"))
	snapshotCommand(t, filepath.Join(backup, "nested"), 1, "restore", backup)
	alias := filepath.Join(parent, "alias")
	if err := os.Symlink(src, alias); err != nil {
		t.Fatal(err)
	}
	snapshotCommand(t, src, 1, "backup", filepath.Join(alias, "nested", "copy"))
	for _, dir := range []string{src, backup} {
		if _, err := os.Stat(filepath.Join(dir, "nested")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("nested path changed: %v", err)
		}
	}
	snapshotCommand(t, target, 0, "restore", backup)
}

func TestSnapshotRejectsInvalidIndexWithoutPublishingSecrets(t *testing.T) {
	src, parent := snapshotSource(t), t.TempDir()
	index := `{"paused":{"provider":"codex","file":"../snapshot-secret"}}`
	if err := os.WriteFile(filepath.Join(src, "credentials.json"), []byte(index), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshotCommand(t, src, 1, "backup", filepath.Join(parent, "backup"))
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatalf("failed backup left partial data: %v %v", entries, err)
	}
}

func TestSnapshotRestoreRollsBackOnLateCollision(t *testing.T) {
	target := t.TempDir()
	lock, err := (cli{dataDir: target}).lockDataDir(true)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	stage, err := os.MkdirTemp(target, ".stage")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(stage, "account"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath(stage), []byte("restore"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath(target), []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := publishRestore(stage, target, lock); err == nil {
		t.Fatal("restore overwrote a late arrival")
	}
	if got, err := os.ReadFile(dbPath(target)); err != nil || string(got) != "existing" {
		t.Fatalf("existing data changed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "account")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restore left partial credentials: %v", err)
	}
}
