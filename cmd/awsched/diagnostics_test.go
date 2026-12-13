package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"awsched/internal/store"
)

func diagnosticStore(t *testing.T) (string, *store.Store, store.Settings) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dbPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := store.Settings{Times: "07:59", TZ: "UTC", Timeout: 5, Concurrency: 1, Prompt: "stored-secret", Effort: "low"}
	if err := st.SaveSettings(s); err != nil {
		t.Fatal(err)
	}
	return dir, st, s
}

func TestDoctorReadOnlyAndLocalFailures(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	requireCLI(t, missing, "", 1, "doctor")
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("doctor created DATA_DIR: %v", err)
	}
	dir, st, s := diagnosticStore(t)
	if err := st.CreateAccount(store.Account{ID: "missing-key", Provider: "custom"}); err != nil {
		t.Fatal(err)
	}
	s.TZ = "invalid-secret"
	if err := st.SaveSettings(s); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := invokeCLI(dir, "", "doctor")
	if code != 1 || strings.Contains(out+stderr, "secret") || !strings.Contains(stderr, "0700") || !strings.Contains(stderr, "config") || !strings.Contains(stderr, "credentials replace missing-key") {
		t.Fatalf("doctor exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "missing-key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("doctor created an account directory: %v", err)
	}
}

func TestAccountTestExplicitInferenceOnly(t *testing.T) {
	dir, st, s := diagnosticStore(t)
	var calls atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var request struct {
			Model    string
			Messages []struct{ Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Model != "local" || len(request.Messages) != 1 || r.Header.Get("Authorization") != "Bearer key-secret" {
			t.Error("invalid gateway request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		want := map[int32]string{1: "stored-secret", 2: "active-secret", 3: "override-secret"}
		if request.Messages[0].Content != want[n] {
			t.Errorf("wrong prompt for request %d", n)
		}
		if n == 3 {
			fmt.Fprint(w, `{"choices":[{"message":{"content":"partial-secret"},"finish_reason":"length"}]}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"reply-secret"},"finish_reason":"stop"}],"usage":{"total_tokens":17}}`)
	}))
	defer gateway.Close()
	credentials := fmt.Sprintf(`{"base_url":%q,"api_key":"key-secret","model":"local"}`, gateway.URL)
	requireCLI(t, dir, credentials, 0, "account", "add", "local", "--provider", "custom", "--credentials", "-")
	requireCLI(t, dir, "", 0, "account", "disable", "local")
	before, err := st.GetState("local")
	if err != nil {
		t.Fatal(err)
	}
	out := requireCLI(t, dir, "", 0, "doctor")
	if !strings.Contains(out, "stopped") || !strings.Contains(out, "quick_check OK") || strings.Contains(out, "secret") || calls.Load() != 0 {
		t.Fatalf("doctor was not local and safe: %q, calls=%d", out, calls.Load())
	}
	test := func(wantCode int) {
		t.Helper()
		code, out, stderr := invokeCLI(dir, "", "account", "test", "local", "--no-refresh")
		if code != wantCode || strings.Contains(out+stderr, "secret") || strings.Contains(out+stderr, gateway.URL) {
			t.Fatalf("account test exit=%d stdout=%q stderr=%q", code, out, stderr)
		}
		if code == 0 && (!strings.Contains(out, "tokens=17") || !strings.Contains(out, "duration=")) {
			t.Errorf("missing completion metrics: %s", out)
		}
	}
	invalid := s
	invalid.Timeout = 0
	if err := st.SaveSettings(invalid); err != nil {
		t.Fatal(err)
	}
	test(1)
	if calls.Load() != 0 {
		t.Fatal("invalid settings triggered inference")
	}
	if err := st.SaveSettings(s); err != nil {
		t.Fatal(err)
	}
	test(0)
	s.Prompt = "active-secret"
	release, err := (cli{dataDir: dir}).activateSettings(st, s)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	test(0)
	requireCLI(t, dir, "", 0, "account", "set", "local", "--prompt", "override-secret")
	test(1)
	if err := st.BeginOnboarding(store.Account{ID: "pending", Provider: "custom"}, [32]byte{}, false, false, false); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := invokeCLI(dir, "", "account", "test", "pending")
	if code != 1 || !strings.Contains(stderr, "pending") || calls.Load() != 3 {
		t.Fatalf("pending test exit=%d stderr=%q calls=%d", code, stderr, calls.Load())
	}
	after, err := st.GetState("local")
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("diagnostics changed scheduler state: %+v -> %+v (%v)", before, after, err)
	}
	runs, err := st.ListRuns("local", 10)
	if err != nil || len(runs) != 0 {
		t.Fatalf("unexpected run history: %+v (%v)", runs, err)
	}
}
