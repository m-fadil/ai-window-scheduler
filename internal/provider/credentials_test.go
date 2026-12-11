package provider

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMigrateCredentialsResumesPartialMigration(t *testing.T) {
	dir := t.TempDir()
	const codex = `{"OPENAI_API_KEY":"sk-example","profile":{"name":"retained"}}`
	const claude = `{"claudeAiOauth":{"accessToken":"original","expiresAt":1796979540946}}`
	const custom = `{"base_url":"https://example.test/v1","model":"m","api_key":"custom-secret"}`
	const removed = `{"provider":"omp","creds":{"saved":"legacy"}}`
	const old = `{"codex-1":{"provider":"codex","creds":` + codex + `},"claude-1":{"provider":"claude","creds":` + claude + `},"gateway-1":{"provider":"custom","creds":` + custom + `},"removed":` + removed + `}`
	writeCredentialFixture(t, dir, "credentials.json", old)
	writeCredentialFixture(t, dir, "codex-1/auth.json", codex)
	if err := MigrateCredentials(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"codex-1/auth.json": codex, "claude-1/.credentials.json": claude, "gateway-1/custom-credentials.json": custom,
	} {
		if string(credentialBytes(t, dir, path)) != want {
			t.Fatalf("migration altered %s", path)
		}
	}
	index := credentialBytes(t, dir, "credentials.json")
	var entries credentialFile
	if err := json.Unmarshal(index, &entries); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"codex-1", "claude-1", "gateway-1"} {
		if len(entries[id].Creds) != 0 || entries[id].File == "" {
			t.Errorf("migration did not replace inline credentials for %s", id)
		}
	}
	entry := entries["removed"]
	var legacy map[string]string
	if err := json.Unmarshal(entry.Creds, &legacy); err != nil || entry.Provider != "omp" || legacy["saved"] != "legacy" {
		t.Fatal("migration discarded unsupported credentials")
	}
	importForTest(t, dir, "replacement", "custom", custom)
	if p := CredentialProblem(dir, "replacement", customSpec); p != "" {
		t.Fatalf("unsupported credentials blocked import: %s", p)
	}
	index = credentialBytes(t, dir, "credentials.json")
	writeCredentialFixture(t, dir, "codex-1/auth.json", `{"OPENAI_API_KEY":"sk-new"}`)
	if err := MigrateCredentials(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(index, credentialBytes(t, dir, "credentials.json")) || string(credentialBytes(t, dir, "codex-1/auth.json")) != `{"OPENAI_API_KEY":"sk-new"}` {
		t.Fatal("second migration reverted new credentials or changed the index")
	}
}

func TestMigrationDoesNotOverwriteDifferentCredentialFile(t *testing.T) {
	dir := t.TempDir()
	const old = `{"codex-1":{"provider":"codex","creds":{"OPENAI_API_KEY":"sk-old"}}}`
	const newer = `{"OPENAI_API_KEY":"sk-new"}`
	writeCredentialFixture(t, dir, "credentials.json", old)
	writeCredentialFixture(t, dir, "codex-1/auth.json", newer)
	if err := MigrateCredentials(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "would overwrite") {
		t.Fatalf("expected migration conflict, got %v", err)
	}
	if string(credentialBytes(t, dir, "credentials.json")) != old || string(credentialBytes(t, dir, "codex-1/auth.json")) != newer {
		t.Fatal("migration destroyed one side of the conflict")
	}
}

func TestCredentialPointersCannotReadAnotherAccountOrFollowSymlinks(t *testing.T) {
	dir := t.TempDir()
	writeCredentialFixture(t, dir, "other/auth.json", `{"OPENAI_API_KEY":"sk-other"}`)
	for _, path := range []string{"other/auth.json", "../auth.json"} {
		writeCredentialFixture(t, dir, "credentials.json", `{"a":{"provider":"codex","file":"`+path+`"}}`)
		if p := CredentialProblem(dir, "a", codexSpec); !strings.Contains(p, "must be a/auth.json") {
			t.Fatalf("accepted noncanonical credential pointer %q: %s", path, p)
		}
	}
	writeCredentialFixture(t, dir, "credentials.json", `{"a":{"provider":"codex","file":"a/auth.json"}}`)
	if err := os.Symlink("other", filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	if p := CredentialProblem(dir, "a", codexSpec); !strings.Contains(p, "private directory") {
		t.Fatalf("accepted symlinked account directory: %s", p)
	}
}

func writeCredentialFixture(t *testing.T, dir, name, data string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}
