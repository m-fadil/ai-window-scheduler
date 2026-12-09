// Package provider describes how each native CLI is invoked, isolated per
// account, and how its JSON output is turned into a verdict.
package provider

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "modernc.org/sqlite"
)

// Params are the per-account request settings.
type Params struct{ Model, Effort, Prompt string }

// Spec is one provider's behaviour. Every account owns a directory; the CLI
// runs with HOME and its config-dir variable pointing inside it, so accounts
// never share credentials.
type Spec struct {
	Name         string
	DefaultModel string
	Command      func(Params) []string
	Summarize    func(lines []string) (reply, tokens string, err error)
	Env          func(dir string) []string
	AuthPath     func(dir string) string
	AuthProblem  func(dir string) string
	ValidateAuth func(content []byte) error
	// StatusCmd is a quota-free native check; nil when the CLI has none.
	StatusCmd []string
	// LoginCmd starts the CLI's own login flow; nil when it cannot be driven
	// without a terminal.
	LoginCmd []string
}

var specs = map[string]*Spec{
	"codex":  codexSpec,
	"claude": claudeSpec,
	"omp":    ompSpec,
}

// Get returns the spec for a provider name.
func Get(name string) (*Spec, bool) { s, ok := specs[name]; return s, ok }

// Names lists supported providers in stable order.
func Names() []string {
	names := make([]string, 0, len(specs))
	for n := range specs {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Home is the HOME directory used for an account's CLI process.
func Home(dir string) string { return filepath.Join(dir, "home") }

var passthrough = []string{
	"PATH", "LANG", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
}

// Environ builds a clean environment for an account's CLI. Credentials in the
// scheduler's own environment are deliberately not inherited.
func Environ(s *Spec, dir string) []string {
	env := []string{"HOME=" + Home(dir)}
	for _, k := range passthrough {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return append(env, s.Env(dir)...)
}

// PrepareDir creates the account directory tree with private permissions.
func PrepareDir(s *Spec, dir string) error {
	for _, d := range []string{dir, Home(dir), filepath.Dir(s.AuthPath(dir))} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// WriteAuth validates and atomically stores pasted credentials (mode 0600).
func WriteAuth(s *Spec, dir string, content []byte) error {
	if err := s.ValidateAuth(content); err != nil {
		return err
	}
	if err := PrepareDir(s, dir); err != nil {
		return err
	}
	path := s.AuthPath(dir)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".auth-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func jsonObject(content []byte) error {
	var v map[string]any
	if err := json.Unmarshal(content, &v); err != nil || len(v) == 0 {
		return errors.New("expected a non-empty JSON object")
	}
	return nil
}

func fileProblem(provider, path string) string {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Sprintf("%s credentials missing or not writable (%s); log in or paste auth", provider, filepath.Base(path))
	}
	f.Close()
	return ""
}

func jsonRecords(lines []string) []map[string]any {
	var out []map[string]any
	for _, line := range lines {
		var v map[string]any
		if json.Unmarshal([]byte(line), &v) == nil && v != nil {
			out = append(out, v)
		}
	}
	return out
}

func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

func asString(v any) string { s, _ := v.(string); return s }

func sum(m map[string]any, keys ...string) int64 {
	var total float64
	for _, k := range keys {
		if f, ok := m[k].(float64); ok {
			total += f
		}
	}
	return int64(total)
}

// FormatInt renders 1234567 as "1,234,567".
func FormatInt(n int64) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// ---- Codex ----

var codexSpec = &Spec{
	Name:         "codex",
	DefaultModel: "gpt-6-luna",
	Command: func(p Params) []string {
		return []string{"codex", "exec", "--ignore-user-config", "--ignore-rules",
			"--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only",
			"--color", "never", "--json", "--model", p.Model,
			"-c", fmt.Sprintf("model_reasoning_effort=%q", p.Effort), p.Prompt}
	},
	Summarize: func(lines []string) (string, string, error) {
		var reply string
		var tokens int64
		completed := false
		for _, ev := range jsonRecords(lines) {
			switch asString(ev["type"]) {
			case "turn.failed":
				return "", "", errors.New("Codex reported a failed turn")
			case "item.completed":
				if item := asMap(ev["item"]); asString(item["type"]) == "agent_message" {
					reply = asString(item["text"])
				}
			case "turn.completed":
				completed = true
				tokens = sum(asMap(ev["usage"]), "input_tokens", "output_tokens")
			}
		}
		if !completed || strings.TrimSpace(reply) == "" {
			return "", "", errors.New("Codex did not return a completed turn with a reply")
		}
		return reply, FormatInt(tokens), nil
	},
	Env:          func(dir string) []string { return []string{"CODEX_HOME=" + dir} },
	AuthPath:     func(dir string) string { return filepath.Join(dir, "auth.json") },
	AuthProblem:  func(dir string) string { return fileProblem("codex", filepath.Join(dir, "auth.json")) },
	ValidateAuth: jsonObject,
	StatusCmd:    []string{"codex", "login", "status"},
	LoginCmd:     []string{"codex", "login", "--device-auth"},
}

// ---- Claude ----

var claudeSpec = &Spec{
	Name:         "claude",
	DefaultModel: "haiku",
	Command: func(p Params) []string {
		return []string{"claude", "-p", p.Prompt, "--model", p.Model, "--effort", p.Effort,
			"--tools", "", "--no-session-persistence", "--disable-slash-commands",
			"--setting-sources", "", "--output-format", "json"}
	},
	Summarize: func(lines []string) (string, string, error) {
		for _, d := range jsonRecords(lines) {
			if asString(d["type"]) != "result" {
				continue
			}
			if ok, _ := d["is_error"].(bool); ok || asString(d["subtype"]) != "success" {
				return "", "", errors.New("Claude reported an unsuccessful result")
			}
			reply := asString(d["result"])
			if strings.TrimSpace(reply) == "" {
				return "", "", errors.New("Claude did not return a reply")
			}
			total := sum(asMap(d["usage"]), "input_tokens", "cache_creation_input_tokens",
				"cache_read_input_tokens", "output_tokens")
			return reply, FormatInt(total), nil
		}
		return "", "", errors.New("Claude did not return a result record")
	},
	Env: func(dir string) []string {
		return []string{"CLAUDE_CONFIG_DIR=" + dir, "DISABLE_UPDATES=1"}
	},
	AuthPath:     func(dir string) string { return filepath.Join(dir, ".credentials.json") },
	AuthProblem:  func(dir string) string { return fileProblem("claude", filepath.Join(dir, ".credentials.json")) },
	ValidateAuth: jsonObject,
	StatusCmd:    []string{"claude", "auth", "status", "--text"},
	LoginCmd:     []string{"claude", "auth", "login", "--claudeai"},
}

// ---- omp ----

var ompCredentialSuffixes = []string{"_API_KEY", "_TOKEN", "_KEY", "_PAT"}

func hasCredentialName(name string) bool {
	for _, s := range ompCredentialSuffixes {
		if strings.HasSuffix(name, s) {
			return true
		}
	}
	return false
}

// envFileHasCredential reports whether a dotenv body holds a non-empty value
// under a credential-shaped name.
func envFileHasCredential(content []byte) bool {
	sc := bufio.NewScanner(bytes.NewReader(content))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		name, value, ok := strings.Cut(line, "=")
		value = strings.Trim(strings.TrimSpace(value), `'"`)
		if ok && hasCredentialName(strings.TrimSpace(name)) && value != "" {
			return true
		}
	}
	return false
}

func ompRoot(dir string) string { return filepath.Join(Home(dir), ".omp") }

func ompAuthProblem(dir string) string {
	envPath := filepath.Join(ompRoot(dir), "agent", ".env")
	if content, err := os.ReadFile(envPath); err == nil {
		if envFileHasCredential(content) {
			return ""
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Sprintf("Cannot read %s: %v", envPath, err)
	}
	store := filepath.Join(ompRoot(dir), "agent", "agent.db")
	if _, err := os.Stat(store); err == nil {
		// omp creates agent.db on any run, so existence proves nothing; require
		// an enabled stored credential.
		db, err := sql.Open("sqlite", "file:"+store+"?mode=ro&_pragma=busy_timeout(2000)")
		if err != nil {
			return fmt.Sprintf("Cannot read credentials in %s: %v", store, err)
		}
		defer db.Close()
		var one int
		err = db.QueryRow("SELECT 1 FROM auth_credentials WHERE disabled_cause IS NULL LIMIT 1").Scan(&one)
		if err == nil {
			return ""
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Sprintf("Cannot read credentials in %s: %v", store, err)
		}
	}
	return "No omp credentials: add a provider API key to agent/.env or run omp login"
}

var ompSpec = &Spec{
	Name:         "omp",
	DefaultModel: "commandcode/deepseek/deepseek-v4.1-flash",
	Command: func(p Params) []string {
		return []string{"omp", "-p", "--mode", "json", "--no-session", "--no-title",
			"--no-tools", "--no-extensions", "--no-skills", "--no-rules",
			"--no-context-files", "--model", p.Model, "--thinking", p.Effort, p.Prompt}
	},
	Summarize: func(lines []string) (string, string, error) {
		var reply string
		var tokens int64
		for _, ev := range jsonRecords(lines) {
			if asString(ev["type"]) != "message_end" {
				continue
			}
			msg := asMap(ev["message"])
			if asString(msg["role"]) != "assistant" {
				continue
			}
			if r := asString(msg["stopReason"]); r == "error" || r == "aborted" {
				return "", "", errors.New("omp reported a failed turn")
			}
			tokens = sum(asMap(msg["usage"]), "input", "output", "cacheRead", "cacheWrite")
			var text strings.Builder
			parts, _ := msg["content"].([]any)
			for _, part := range parts {
				if m := asMap(part); asString(m["type"]) == "text" {
					text.WriteString(asString(m["text"]))
				}
			}
			if strings.TrimSpace(text.String()) != "" {
				reply = text.String()
			}
		}
		if strings.TrimSpace(reply) == "" {
			return "", "", errors.New("omp did not return a completed assistant reply")
		}
		return reply, FormatInt(tokens), nil
	},
	Env:         func(dir string) []string { return nil },
	AuthPath:    func(dir string) string { return filepath.Join(ompRoot(dir), "agent", ".env") },
	AuthProblem: ompAuthProblem,
	ValidateAuth: func(content []byte) error {
		if !envFileHasCredential(content) {
			return errors.New("expected NAME=value lines with a *_API_KEY, *_TOKEN, *_KEY or *_PAT name")
		}
		return nil
	},
}
