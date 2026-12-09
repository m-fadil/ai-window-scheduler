package provider

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func lines(s string) []string { return strings.Split(strings.TrimSpace(s), "\n") }

func TestOmpSummarizeReadsReplyAndUsage(t *testing.T) {
	reply, tokens, err := ompSpec.Summarize(lines(`{"type":"message_start"}
{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"OK"}],"usage":{"input":1000,"output":234,"cacheRead":0,"cacheWrite":0}}}`))
	if err != nil || reply != "OK" || tokens != "1,234" {
		t.Fatalf("%q %q %v", reply, tokens, err)
	}
}

func TestStructuredProviderErrorIsNotASuccess(t *testing.T) {
	if _, _, err := ompSpec.Summarize(lines(`{"type":"message_end","message":{"role":"assistant","stopReason":"error","content":[{"type":"text","text":"OK"}]}}`)); err == nil {
		t.Fatal("omp error accepted")
	}
	if _, _, err := claudeSpec.Summarize(lines(`{"type":"result","subtype":"success","is_error":true,"result":"OK"}`)); err == nil {
		t.Fatal("claude is_error accepted")
	}
	if _, _, err := codexSpec.Summarize(lines(`{"type":"item.completed","item":{"type":"agent_message","text":"OK"}}
{"type":"turn.failed"}`)); err == nil {
		t.Fatal("codex failed turn accepted")
	}
}

func TestCodexNeedsCompletedTurnWithReply(t *testing.T) {
	if _, _, err := codexSpec.Summarize(lines(`{"type":"item.completed","item":{"type":"agent_message","text":"OK"}}`)); err == nil {
		t.Fatal("reply without turn.completed accepted")
	}
	reply, tokens, err := codexSpec.Summarize(lines(`{"type":"item.completed","item":{"type":"agent_message","text":"OK"}}
{"type":"turn.completed","usage":{"input_tokens":12000,"output_tokens":5}}`))
	if err != nil || reply != "OK" || tokens != "12,005" {
		t.Fatalf("%q %q %v", reply, tokens, err)
	}
}

func TestClaudeResultRecord(t *testing.T) {
	reply, tokens, err := claudeSpec.Summarize(lines(`not json
{"type":"result","subtype":"success","result":"OK","usage":{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":3}}`))
	if err != nil || reply != "OK" || tokens != "6" {
		t.Fatalf("%q %q %v", reply, tokens, err)
	}
	if _, _, err := claudeSpec.Summarize(lines(`{"type":"system"}`)); err == nil {
		t.Fatal("missing result accepted")
	}
}

func TestEnvironDoesNotLeakSchedulerCredentials(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "leak")
	t.Setenv("HTTPS_PROXY", "http://proxy:3128")
	env := strings.Join(Environ(claudeSpec, "/data/acc/c1"), "\n")
	if strings.Contains(env, "leak") {
		t.Fatal("scheduler credentials inherited by account CLI")
	}
	for _, want := range []string{"HOME=/data/acc/c1/home", "CLAUDE_CONFIG_DIR=/data/acc/c1", "DISABLE_UPDATES=1", "HTTPS_PROXY=http://proxy:3128"} {
		if !strings.Contains(env, want) {
			t.Fatalf("missing %s in %s", want, env)
		}
	}
}

func TestAccountsDoNotShareDirectories(t *testing.T) {
	a, b := Environ(codexSpec, "/d/acc/a"), Environ(codexSpec, "/d/acc/b")
	if strings.Join(a, ",") == strings.Join(b, ",") {
		t.Fatal("identical environments for different accounts")
	}
}

func TestWriteAuthValidatesAndIsPrivate(t *testing.T) {
	dir := t.TempDir()
	if err := WriteAuth(codexSpec, dir, []byte("nope")); err == nil {
		t.Fatal("invalid JSON accepted")
	}
	if codexSpec.AuthProblem(dir) == "" {
		t.Fatal("rejected credentials were stored")
	}
	if err := WriteAuth(codexSpec, dir, []byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(codexSpec.AuthPath(dir))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v err %v", info.Mode(), err)
	}
	if p := codexSpec.AuthProblem(dir); p != "" {
		t.Fatalf("problem after write: %s", p)
	}
}

func TestOmpAuthAcceptsAnyProviderCredentialAndEmptyDBDoesNotCount(t *testing.T) {
	dir := t.TempDir()
	if ompSpec.AuthProblem(dir) == "" {
		t.Fatal("empty dir reported as authenticated")
	}
	if err := WriteAuth(ompSpec, dir, []byte("# note\nexport OPENAI_API_KEY='sk-x'\n")); err != nil {
		t.Fatal(err)
	}
	if p := ompSpec.AuthProblem(dir); p != "" {
		t.Fatal(p)
	}
	if err := WriteAuth(ompSpec, dir, []byte("COMMAND_CODE_API_KEY=\n")); err == nil {
		t.Fatal("blank credential accepted")
	}

	// omp creates agent.db on any run: only an enabled stored credential counts.
	db2 := t.TempDir()
	if err := PrepareDir(ompSpec, db2); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(ompRoot(db2), "agent", "agent.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE auth_credentials (id INTEGER PRIMARY KEY, disabled_cause TEXT)"); err != nil {
		t.Fatal(err)
	}
	if ompSpec.AuthProblem(db2) == "" {
		t.Fatal("empty credential table counted as auth")
	}
	if _, err := db.Exec("INSERT INTO auth_credentials(disabled_cause) VALUES ('revoked')"); err != nil {
		t.Fatal(err)
	}
	if ompSpec.AuthProblem(db2) == "" {
		t.Fatal("disabled credential counted as auth")
	}
	if _, err := db.Exec("INSERT INTO auth_credentials(disabled_cause) VALUES (NULL)"); err != nil {
		t.Fatal(err)
	}
	if p := ompSpec.AuthProblem(db2); p != "" {
		t.Fatalf("enabled credential not accepted: %s", p)
	}
}

func TestFormatInt(t *testing.T) {
	for in, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567"} {
		if got := FormatInt(in); got != want {
			t.Fatalf("%d -> %s", in, got)
		}
	}
}
