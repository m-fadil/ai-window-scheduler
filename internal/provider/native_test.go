package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const completedResponse = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n" +
	"data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"total_tokens\":5}}}\n\n"

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func replyHTTP(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
}

func importForTest(t *testing.T, dir, id, name, raw string) {
	t.Helper()
	if err := ImportCredentials(t.Context(), dir, id, name, strings.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
}

func TestImportKeepsLegacyShapesAndIsolatesAccounts(t *testing.T) {
	dir := t.TempDir()
	codex := "  {\"auth_mode\":\"chatgpt\",\"OPENAI_API_KEY\":null,\"tokens\":{\"id_token\":\"id\",\"access_token\":\"old\",\"refresh_token\":\"refresh\",\"account_id\":\"acct\"},\"last_refresh\":\"\",\"profile\":{\"tier\":\"pro\"}}\n"
	claude := `{"claudeAiOauth":{"accessToken":"sk-ant-oat01-local","refreshToken":"sk-ant-ort01-refresh","expiresAt":1796979540946,"refreshTokenExpiresAt":1797898371946,"scopes":["user:inference"],"rateLimitTier":"tier"}}`
	importForTest(t, dir, "c1", "codex", codex)
	importForTest(t, dir, "c2", "claude", claude)
	if err := ImportCredentials(t.Context(), dir, "c2", "claude", strings.NewReader(`null`)); err == nil {
		t.Fatal("invalid replacement accepted")
	}
	if got := credentialBytes(t, dir, "c1/auth.json"); string(got) != codex {
		t.Fatal("Codex import did not preserve the original bytes")
	}
	if got := credentialBytes(t, dir, "c2/.credentials.json"); string(got) != claude {
		t.Fatal("Claude import did not preserve the original bytes")
	}
	var index map[string]map[string]string
	if err := json.Unmarshal(credentialBytes(t, dir, "credentials.json"), &index); err != nil ||
		len(index) != 2 || len(index["c1"]) != 2 || len(index["c2"]) != 2 ||
		index["c1"]["file"] != "c1/auth.json" || index["c2"]["file"] != "c2/.credentials.json" {
		t.Fatal("index must contain only the provider and file for each account")
	}
	if p := CredentialProblem(dir, "c1", codexSpec); p != "" {
		t.Fatalf("valid Codex credentials unavailable: %s", p)
	}
	if p := CredentialProblem(dir, "c2", claudeSpec); p != "" {
		t.Fatalf("valid Claude OAuth rejected: %s", p)
	}
	for path, mode := range map[string]os.FileMode{"credentials.json": 0o600, "c1/auth.json": 0o600, "c2/.credentials.json": 0o600, "c1": 0o700, "c2": 0o700} {
		if info, err := os.Stat(filepath.Join(dir, path)); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("invalid permissions for %s (stat error %v)", path, err)
		}
	}
	if err := os.Chmod(filepath.Join(dir, "c1/auth.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p := CredentialProblem(dir, "c1", codexSpec); !strings.Contains(p, "private") {
		t.Fatalf("group-readable credentials accepted: %s", p)
	}
}

func credentialBytes(t *testing.T, dir, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, path))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestNativeCodexRefreshIsStoredBeforeInference(t *testing.T) {
	dir := t.TempDir()
	importForTest(t, dir, "a", "codex", `{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"account_id":"acct","access_token":"old","refresh_token":"old-refresh","id_token":"old-id","profile":{"x":1}},"last_refresh":"","extra":[1,2]}`)
	importForTest(t, dir, "b", "claude", `{"api_key":"sk-ant-api-test"}`)
	indexBefore := credentialBytes(t, dir, "credentials.json")
	client := NewHTTPClient()
	calls := 0
	client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodPost {
			t.Fatal(r.Method)
		}
		switch calls {
		case 1:
			var grant map[string]string
			if r.URL.String() != codexTokenURL || json.NewDecoder(r.Body).Decode(&grant) != nil || grant["refresh_token"] != "old-refresh" || grant["grant_type"] != "refresh_token" {
				t.Fatal("incorrect refresh request")
			}
			return replyHTTP(200, `{"access_token":"new-access","refresh_token":"new-refresh","id_token":"new-id"}`)
		case 2, 3:
			if r.URL.Host != "chatgpt.com" || r.URL.Path != "/backend-api/codex/responses" || r.Header.Get("ChatGPT-Account-ID") != "acct" || r.Header.Get("Authorization") != "Bearer new-access" {
				t.Fatal("wrong endpoint, account or rotated token")
			}
			var payload struct {
				Model         string
				Stream, Store bool
			}
			if json.NewDecoder(r.Body).Decode(&payload) != nil || !payload.Stream || payload.Store || payload.Model != "model" {
				t.Fatal("unexpected inference request")
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, credentialBytes(t, dir, "a/auth.json")); err != nil {
				t.Fatal(err)
			}
			cred := compact.String()
			for _, want := range []string{`"new-refresh"`, `"new-id"`, `"profile":{"x":1}`, `"extra":[1,2]`} {
				if !strings.Contains(cred, want) {
					t.Fatal("refresh not committed before inference or lost metadata")
				}
			}
			if string(credentialBytes(t, dir, "b/.credentials.json")) != `{"api_key":"sk-ant-api-test"}` ||
				!bytes.Equal(indexBefore, credentialBytes(t, dir, "credentials.json")) {
				t.Fatal("refresh touched a sibling account")
			}
			return replyHTTP(200, completedResponse)
		default:
			t.Fatal("unexpected extra request")
			return nil, nil
		}
	})
	for range 2 {
		reply, tokens, err := RunNative(t.Context(), client, dir, "a", "codex", Params{Model: "model", Prompt: "OK"})
		if err != nil || reply != "OK" || tokens != "5" {
			t.Fatalf("unexpected result: %q %q %v", reply, tokens, err)
		}
	}
	if calls != 3 {
		t.Fatalf("got %d HTTP calls", calls)
	}
}

const staleClaude = `{"extra":42,"claudeAiOauth":{"accessToken":"sk-ant-oat01-old","refreshToken":"sk-ant-ort01-old","expiresAt":1,"scopes":["user:inference"],"subscriptionType":"pro"}}`

func TestClaudeOAuthRotationAndNoRefresh(t *testing.T) {
	dir := t.TempDir()
	importForTest(t, dir, "a", "claude", staleClaude)
	client := NewHTTPClient()
	refreshes := 0
	want := "sk-ant-oat01-old"
	client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == claudeTokenURL {
			refreshes++
			var grant map[string]string
			if json.NewDecoder(r.Body).Decode(&grant) != nil || grant["client_id"] != claudeClientID ||
				grant["refresh_token"] != "sk-ant-ort01-old" || grant["grant_type"] != "refresh_token" {
				t.Fatal("invalid refresh grant")
			}
			return replyHTTP(200, `{"access_token":"sk-ant-oat01-new","refresh_token":"sk-ant-ort01-new","expires_in":3600}`)
		}
		if r.URL.String() != claudeURL || r.Header.Get("Authorization") != "Bearer "+want ||
			r.Header.Get("anthropic-beta") != "oauth-2025-04-20" || r.Header.Get("x-api-key") != "" {
			t.Fatal("unexpected Claude OAuth request")
		}
		raw := credentialBytes(t, dir, "a/.credentials.json")
		if refreshes == 0 {
			if string(raw) != staleClaude {
				t.Fatal("--no-refresh modified credentials")
			}
		} else {
			a, err := parseClaudeAuth(raw)
			if err != nil || a.OAuth.Access != want || a.OAuth.Refresh != "sk-ant-ort01-new" || a.needsRefresh() ||
				!bytes.Contains(raw, []byte(`"subscriptionType":"pro"`)) || !bytes.Contains(raw, []byte(`"extra":42`)) {
				t.Fatal("rotation not committed before inference or lost metadata")
			}
		}
		return replyHTTP(200, `{"type":"message","stop_reason":"end_turn","content":[{"type":"text","text":"OK"}]}`)
	})
	for _, noRefresh := range []bool{true, false, false} {
		if !noRefresh {
			want = "sk-ant-oat01-new"
		}
		reply, _, err := RunNative(t.Context(), client, dir, "a", "claude", Params{Model: "haiku", Prompt: "OK", NoRefresh: noRefresh})
		if err != nil || reply != "OK" {
			t.Fatalf("Claude OAuth request failed: %v", err)
		}
	}
	if refreshes != 1 {
		t.Fatalf("refresh count: %d", refreshes)
	}
}

func TestClaudeOAuthInvalidGrantStopsRetries(t *testing.T) {
	dir := t.TempDir()
	importForTest(t, dir, "a", "claude", staleClaude)
	client := NewHTTPClient()
	calls := 0
	client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		return replyHTTP(400, `{"error":"invalid_grant","message":"sensitive"}`)
	})
	for range 2 {
		if _, _, err := RunNative(t.Context(), client, dir, "a", "claude", Params{}); err != errClaudeReimport {
			t.Fatalf("unexpected rejection: %v", err)
		}
	}
	if calls != 1 || CredentialProblem(dir, "a", claudeSpec) == "" {
		t.Fatal("rejected grant remains active")
	}
}

func TestNativeClaudeUsesExplicitKeyAndDoesNotLogUpstreamBody(t *testing.T) {
	dir := t.TempDir()
	importForTest(t, dir, "a", "claude", `{"ANTHROPIC_API_KEY":"sk-ant-api-test","claudeAiOauth":{"accessToken":"unused"}}`)
	client := NewHTTPClient()
	status := 200
	client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != claudeURL || r.Header.Get("x-api-key") != "sk-ant-api-test" || r.Header.Get("Authorization") != "" || r.Header.Get("anthropic-version") == "" {
			t.Fatal("wrong Claude request")
		}
		if status != 200 {
			return replyHTTP(status, `{"error":"secret marker"}`)
		}
		return replyHTTP(200, `{"type":"message","stop_reason":"end_turn","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":3,"output_tokens":2}}`)
	})
	p := Params{Model: "haiku", Prompt: "OK"}
	reply, tokens, err := RunNative(t.Context(), client, dir, "a", "claude", p)
	if err != nil || reply != "OK" || tokens != "5" {
		t.Fatalf("unexpected result: %q %q %v", reply, tokens, err)
	}
	status = 429
	if _, _, err := RunNative(context.Background(), client, dir, "a", "claude", p); err == nil || err.Error() != "provider returned HTTP 429" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestOpenAIStreamRejectsFailedOrMissingCompletion(t *testing.T) {
	for _, wire := range []string{
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n",
		"data: {\"type\":\"response.failed\"}\n\n" + completedResponse,
		"data: {\"type\":\"response.completed\"}\n\n",
	} {
		if _, _, err := readOpenAIStream(strings.NewReader(wire)); err == nil {
			t.Fatal("incomplete or failed stream reported successful")
		}
	}
}

const staleCodex = `{"auth_mode":"chatgpt","tokens":{"account_id":"acct","access_token":"old-access","refresh_token":"old-refresh"}}`

func TestCodexImportRejectsWrongProviderWithoutReplacing(t *testing.T) {
	dir := t.TempDir()
	importForTest(t, dir, "a", "codex", staleCodex)
	if err := ImportCredentials(t.Context(), dir, "a", "codex", strings.NewReader(`{"claudeAiOauth":{"accessToken":"wrong"}}`)); err == nil {
		t.Fatal("Codex accepted a Claude credential file")
	}
	if got := string(credentialBytes(t, dir, "a/auth.json")); got != staleCodex {
		t.Fatal("rejected import changed the stored credentials")
	}
}

func TestCodexRefreshDoesNotBlockOtherAccounts(t *testing.T) {
	dir := t.TempDir()
	importForTest(t, dir, "a", "codex", staleCodex)
	importForTest(t, dir, "b", "codex", staleCodex)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	a := NewHTTPClient()
	a.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != codexTokenURL {
			return replyHTTP(200, completedResponse)
		}
		close(entered)
		select {
		case <-release:
			return replyHTTP(200, `{"access_token":"rotated-a"}`)
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
	go func() {
		_, _, err := RunNative(ctx, a, dir, "a", "codex", Params{})
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("account A did not start its refresh")
	}
	b := NewHTTPClient()
	b.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == codexTokenURL {
			return replyHTTP(200, `{"access_token":"rotated-b"}`)
		}
		if r.Header.Get("Authorization") != "Bearer rotated-b" {
			t.Error("account B used the wrong access token")
		}
		return replyHTTP(200, completedResponse)
	})
	if _, _, err := RunNative(ctx, b, dir, "b", "codex", Params{}); err != nil {
		t.Fatalf("account B could not refresh independently: %v", err)
	}
	const replacement = `{"api_key":"sk-replacement"}`
	if err := ImportCredentials(ctx, dir, "b", "codex", strings.NewReader(replacement)); err != nil {
		t.Fatalf("account B could not import independently: %v", err)
	}
	waitCtx, stopWaiting := context.WithTimeout(ctx, 50*time.Millisecond)
	err := ImportCredentials(waitCtx, dir, "a", "codex", strings.NewReader(replacement))
	stopWaiting()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("same-account import did not wait for refresh: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := string(credentialBytes(t, dir, "b/auth.json")); got != replacement {
		t.Fatal("account A refresh altered account B's replacement")
	}
}

func TestCodexChecksRotationSpaceBeforeSendingGrant(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		id, metadata string
		wantGrant    bool
	}{
		{"compact", "[" + strings.Repeat("0,", 1_250_000) + "0]", true},
		{"full", `"` + strings.Repeat("x", maxCredentials-1024) + `"`, false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			raw := strings.TrimSuffix(staleCodex, "}") + `,"metadata":` + tc.metadata + "}"
			importForTest(t, dir, tc.id, "codex", raw)
			grant := false
			client := NewHTTPClient()
			client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() == codexTokenURL {
					grant = true
					return replyHTTP(200, `{"access_token":"rotated"}`)
				}
				return replyHTTP(200, completedResponse)
			})
			_, _, err := RunNative(t.Context(), client, dir, tc.id, "codex", Params{})
			if tc.wantGrant {
				if err != nil || !grant {
					t.Fatalf("credential with compact metadata could not rotate: %v", err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(credentialBytes(t, dir, tc.id+"/auth.json"), &fields); err != nil || string(fields["metadata"]) != tc.metadata {
					t.Fatal("rotation changed retained metadata")
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "no room for token rotation") || grant {
					t.Fatalf("rotation must stop before sending the grant: %v", err)
				}
				if string(credentialBytes(t, dir, tc.id+"/auth.json")) != raw {
					t.Fatal("rejected rotation changed stored credentials")
				}
			}
		})
	}
}

func TestOpenAIRefreshRejectionAndRecovery(t *testing.T) {
	const signIn = `{"client_id":"oaiapp_example","access_token":"old","refresh_token":"old-refresh","saved_at":"2020-01-01T00:00:00Z","expires_in":3600,"scopes":["chatgpt.tokens.use.direct"]}`
	for _, tc := range []struct {
		name, raw, failure string
		status             int
		terminal           bool
	}{
		{"codex-terminal", staleCodex, `{"error":{"code":"refresh_token_reused","message":"private"}}`, 401, true},
		{"signin-terminal", signIn, `{"error":"invalid_grant","error_description":"private"}`, 400, true},
		{"signin-invalid-client", signIn, `{"error":"invalid_client","error_description":"private"}`, 400, false},
		{"codex-transient", staleCodex, `{"error":{"code":"invalid_grant","message":"private"}}`, 503, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			importForTest(t, dir, "a", "codex", tc.raw)
			client := NewHTTPClient()
			grants := 0
			client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() == codexTokenURL || r.URL.String() == openAITokenURL {
					grants++
					return replyHTTP(tc.status, tc.failure)
				}
				if r.Header.Get("Authorization") != "Bearer sk-replacement" {
					t.Fatal("inference ran with rejected credentials")
				}
				return replyHTTP(200, completedResponse)
			})
			for range 2 {
				_, _, err := RunNative(t.Context(), client, dir, "a", "codex", Params{})
				if err == nil || strings.Contains(err.Error(), "private") || errors.Is(err, errCodexReimport) != tc.terminal {
					t.Fatalf("wrong refresh failure: %v", err)
				}
			}
			if tc.terminal {
				if grants != 1 || !strings.Contains(CredentialProblem(dir, "a", codexSpec), "account credentials replace") {
					t.Fatal("terminal rejection was not persisted for health and subsequent requests")
				}
			} else if got := string(credentialBytes(t, dir, "a/auth.json")); grants != 2 || got != tc.raw {
				t.Fatal("nonterminal failure changed the credentials or suppressed a later attempt")
			}
			importForTest(t, dir, "a", "codex", `{"api_key":"sk-replacement"}`)
			if reply, _, err := RunNative(t.Context(), client, dir, "a", "codex", Params{}); reply != "OK" || err != nil {
				t.Fatalf("replacement credentials did not recover: %v", err)
			}
		})
	}
}

func TestOpenAIRequestOmitsDisabledReasoning(t *testing.T) {
	dir := t.TempDir()
	importForTest(t, dir, "a", "codex", `{"api_key":"sk-example"}`)
	for _, effort := range []string{"off", "low"} {
		client := NewHTTPClient()
		client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
			var request map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			reasoning, ok := request["reasoning"]
			if (effort == "off" && ok) || (effort == "low" && string(reasoning) != `{"effort":"low"}`) {
				t.Errorf("reasoning for effort %q: %s", effort, reasoning)
			}
			return replyHTTP(200, completedResponse)
		})
		if _, _, err := RunNative(t.Context(), client, dir, "a", "codex", Params{Effort: effort}); err != nil {
			t.Fatal(err)
		}
	}
}

type stalledBody struct{ ctx context.Context }

func (b stalledBody) Read([]byte) (int, error) { <-b.ctx.Done(); return 0, b.ctx.Err() }
func (stalledBody) Close() error               { return nil }

func TestNativePreservesTimeoutAfterResponseHeaders(t *testing.T) {
	for _, tc := range []struct{ id, provider, raw string }{
		{"responses", "codex", `{"api_key":"sk-example"}`},
		{"refresh", "codex", staleCodex},
		{"messages", "claude", `{"api_key":"sk-ant-api-test"}`},
		{"gateway", "custom", `{"base_url":"https://example.test","model":"m","api_key":"token"}`},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			importForTest(t, dir, "a", tc.provider, tc.raw)
			client := NewHTTPClient()
			headers := false
			client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
				headers = true
				return &http.Response{StatusCode: 200, Body: stalledBody{r.Context()}}, nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
			defer cancel()
			if _, _, err := RunNative(ctx, client, dir, "a", tc.provider, Params{}); !headers || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v after headers=%t, want deadline exceeded after headers", err, headers)
			}
		})
	}
}
