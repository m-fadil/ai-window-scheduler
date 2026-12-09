package web

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"awsched/internal/engine"
	"awsched/internal/store"
)

const token = "test-admin-token-0123456789"

type fixture struct {
	srv    *httptest.Server
	client *http.Client
	e      *engine.Engine
	dir    string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	settings, _ := st.LoadSettings(store.Settings{Times: "07:59,13:00", TZ: "Asia/Jakarta", CatchUp: 60, Timeout: 90,
		Concurrency: 4, Prompt: "Reply only OK.", Effort: "low"}, true)
	cfg, err := engine.BuildConfig(settings)
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(st, dir, cfg)
	s, err := New(context.Background(), e, token, NewKey())
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &fixture{srv: ts, client: client, e: e, dir: dir}
}

func (f *fixture) do(t *testing.T, method, path string, form url.Values, headers map[string]string) (*http.Response, string) {
	t.Helper()
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	req, _ := http.NewRequest(method, f.srv.URL+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return resp, sb.String()
}

func (f *fixture) login(t *testing.T) {
	t.Helper()
	resp, _ := f.do(t, "POST", "/login", url.Values{"token": {token}}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("login failed: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestPagesRequireLogin(t *testing.T) {
	f := newFixture(t)
	for _, path := range []string{"/", "/settings", "/accounts/new", "/fragments/accounts", "/accounts/x"} {
		resp, _ := f.do(t, "GET", path, nil, nil)
		if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
			t.Fatalf("%s reachable without login: %d", path, resp.StatusCode)
		}
	}
	resp, _ := f.do(t, "POST", "/accounts", url.Values{"id": {"x"}, "provider": {"codex"}}, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST without login: %d", resp.StatusCode)
	}
	if accounts, _ := f.e.Store.ListAccounts(); len(accounts) != 0 {
		t.Fatal("unauthenticated request created an account")
	}
}

func TestHealthzIsPublicAndRevealsNothing(t *testing.T) {
	f := newFixture(t)
	resp, body := f.do(t, "GET", "/healthz", nil, nil)
	if resp.StatusCode != 200 || body != "ok" {
		t.Fatalf("%d %q", resp.StatusCode, body)
	}
}

func TestWrongTokenIsRejected(t *testing.T) {
	f := newFixture(t)
	resp, _ := f.do(t, "POST", "/login", url.Values{"token": {"wrong"}}, nil)
	if !strings.HasPrefix(resp.Header.Get("Location"), "/login?err=") {
		t.Fatalf("location %q", resp.Header.Get("Location"))
	}
	if resp, _ := f.do(t, "GET", "/", nil, nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatal("session granted after wrong token")
	}
}

func TestCrossOriginPostIsRefusedEvenWithSession(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	resp, _ := f.do(t, "POST", "/accounts", url.Values{"id": {"evil"}, "provider": {"codex"}}, map[string]string{"Origin": "http://evil.example"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d", resp.StatusCode)
	}
	resp, _ = f.do(t, "POST", "/accounts", url.Values{"id": {"evil"}, "provider": {"codex"}}, map[string]string{"Sec-Fetch-Site": "cross-site"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if accounts, _ := f.e.Store.ListAccounts(); len(accounts) != 0 {
		t.Fatal("cross-origin request created an account")
	}
}

func TestSecurityHeaders(t *testing.T) {
	f := newFixture(t)
	resp, _ := f.do(t, "GET", "/login", nil, nil)
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("csp %q", csp)
	}
}

func TestAccountLifecycleAndCredentialsAreNeverEchoed(t *testing.T) {
	f := newFixture(t)
	f.login(t)

	resp, _ := f.do(t, "POST", "/accounts", url.Values{"id": {"Bad Id"}, "provider": {"codex"}}, nil)
	if !strings.Contains(resp.Header.Get("Location"), "err=") {
		t.Fatalf("invalid id accepted: %s", resp.Header.Get("Location"))
	}
	resp, _ = f.do(t, "POST", "/accounts", url.Values{"id": {"codex-1"}, "provider": {"codex"}}, nil)
	if resp.Header.Get("Location") == "" || strings.Contains(resp.Header.Get("Location"), "err=") {
		t.Fatalf("create failed: %s", resp.Header.Get("Location"))
	}
	resp, _ = f.do(t, "POST", "/accounts", url.Values{"id": {"codex-1"}, "provider": {"codex"}}, nil)
	if !strings.Contains(resp.Header.Get("Location"), "err=") {
		t.Fatal("duplicate id accepted")
	}

	secret := "SUPER-SECRET-REFRESH-TOKEN"
	resp, _ = f.do(t, "POST", "/accounts/codex-1/auth", url.Values{"content": {`{"tokens":{"refresh":"` + secret + `"}}`}}, nil)
	if !strings.Contains(resp.Header.Get("Location"), "msg=") {
		t.Fatalf("paste failed: %s", resp.Header.Get("Location"))
	}
	stored, err := os.ReadFile(filepath.Join(f.dir, "acc", "codex-1", "auth.json"))
	if err != nil || !strings.Contains(string(stored), secret) {
		t.Fatalf("credentials not stored: %v", err)
	}
	for _, path := range []string{"/accounts/codex-1", "/", "/fragments/accounts"} {
		if _, body := f.do(t, "GET", path, nil, nil); strings.Contains(body, secret) {
			t.Fatalf("%s leaked the credential", path)
		}
	}

	resp, _ = f.do(t, "POST", "/accounts/codex-1/auth", url.Values{"content": {"not json"}}, nil)
	if !strings.Contains(resp.Header.Get("Location"), "err=") {
		t.Fatal("garbage credentials accepted")
	}

	f.do(t, "POST", "/accounts/codex-1/toggle", nil, nil)
	if a, _ := f.e.Store.GetAccount("codex-1"); a.Enabled {
		t.Fatal("toggle did not disable")
	}

	resp, _ = f.do(t, "POST", "/accounts/codex-1/delete", url.Values{"remove_files": {"on"}}, nil)
	if resp.Header.Get("Location") == "" {
		t.Fatal("delete did not redirect")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "acc", "codex-1")); !os.IsNotExist(err) {
		t.Fatal("credential directory survived delete with remove_files")
	}
}

func TestSettingsValidationRejectsBadInputWithoutChangingState(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	good := url.Values{"times": {"06:00"}, "tz": {"Asia/Jakarta"}, "catch_up": {"30"}, "timeout": {"60"},
		"concurrency": {"2"}, "jitter": {"1"}, "effort": {"low"}, "prompt": {"hi"}, "webhook": {""}}
	bad := func(key, value string) {
		v := url.Values{}
		for k, vals := range good {
			v[k] = vals
		}
		v.Set(key, value)
		resp, _ := f.do(t, "POST", "/settings", v, nil)
		if !strings.Contains(resp.Header.Get("Location"), "err=") {
			t.Fatalf("%s=%q accepted", key, value)
		}
		if f.e.Config().Times != "07:59,13:00" {
			t.Fatalf("%s=%q changed live settings", key, value)
		}
	}
	bad("times", "25:00")
	bad("tz", "Mars/Base")
	bad("timeout", "0")
	bad("concurrency", "0")
	bad("catch_up", "x")
	bad("webhook", "javascript:alert(1)")

	resp, _ := f.do(t, "POST", "/settings", good, nil)
	if !strings.Contains(resp.Header.Get("Location"), "msg=") || f.e.Config().Times != "06:00" {
		t.Fatalf("valid settings rejected: %s", resp.Header.Get("Location"))
	}
}

// Browsers send "Origin: null" on same-origin POSTs when the Referrer-Policy is
// no-referrer, which would make every form fail the CSRF check. A literal
// "Origin: null" must still be refused (sandboxed frames send it).
func TestNullOriginIsRefusedAndPolicyKeepsRealOrigin(t *testing.T) {
	f := newFixture(t)
	resp, _ := f.do(t, "GET", "/login", nil, nil)
	if p := resp.Header.Get("Referrer-Policy"); p == "no-referrer" || p == "" {
		t.Fatalf("Referrer-Policy %q makes browsers send Origin: null", p)
	}
	resp, _ = f.do(t, "POST", "/login", url.Values{"token": {token}}, map[string]string{"Origin": "null"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Origin: null accepted: %d", resp.StatusCode)
	}
}
