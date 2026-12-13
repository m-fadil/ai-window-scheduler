package provider

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const stalePlanGrant = `{"client_id":"oaiapp_example","access_token":"old-access","refresh_token":"old-refresh","saved_at":"2020-01-01T00:00:00Z","expires_in":3600,"scopes":["chatgpt.tokens.use.direct"]}`

func TestCodexRejectsForeignKeysWithoutReplacingCredentials(t *testing.T) {
	dir := t.TempDir()
	const original = `{"api_key":"sk-proj-example"}`
	importForTest(t, dir, "a", "codex", original)
	for _, field := range []string{"api_key", "OPENAI_API_KEY"} {
		for _, key := range []string{"sk-ant-api03-private", "sk-ant-oat01-private", "sk-ant-admin01-private", "sk-or-v1-private", "sk-kimi-private"} {
			raw := `{"` + field + `":"` + key + `"}`
			err := ImportCredentials(t.Context(), dir, "a", "codex", strings.NewReader(raw))
			if err == nil || strings.Contains(err.Error(), "private") {
				t.Fatalf("foreign key in %s was accepted or disclosed: %v", field, err)
			}
		}
	}
	if string(credentialBytes(t, dir, "a/auth.json")) != original {
		t.Fatal("foreign credential replaced a working key")
	}
}

func TestHeaderCredentialsRejectWhitespaceAndControls(t *testing.T) {
	for _, tc := range []struct{ provider, raw string }{
		{"codex", `{"api_key":"sk-proj-private token"}`},
		{"codex", `{"OPENAI_API_KEY":"sk-proj-private\r\n"}`},
		{"codex", strings.Replace(staleCodex, "acct", `private\taccount`, 1)},
		{"codex", strings.Replace(staleCodex, "old-access", `private\u0000token`, 1)},
		{"codex", strings.Replace(stalePlanGrant, "old-access", `private\u00a0token`, 1)},
		{"claude", `{"ANTHROPIC_API_KEY":"sk-ant-api03-private\u007f"}`},
		{"claude", `{"api_key":"sk-ant-api03-private token"}`},
		{"custom", `{"base_url":"https://example.test","model":"m","api_key":"private\u000btoken"}`},
	} {
		err := validateOperationalCredentials(tc.provider, json.RawMessage(tc.raw))
		if err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("invalid %s header credential accepted or disclosed: %v", tc.provider, err)
		}
	}
}

func TestInvalidRefreshedHeaderIsNotStoredOrUsed(t *testing.T) {
	for _, raw := range []string{staleCodex, stalePlanGrant} {
		dir := t.TempDir()
		importForTest(t, dir, "a", "codex", raw)
		client := NewHTTPClient()
		client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != codexTokenURL && r.URL.String() != openAITokenURL {
				t.Fatal("invalid refreshed token sent to inference")
			}
			return replyHTTP(200, `{"access_token":"private\nvalue","expires_in":3600}`)
		})
		_, _, err := RunNative(t.Context(), client, dir, "a", "codex", Params{})
		if err == nil || strings.Contains(err.Error(), "private") || string(credentialBytes(t, dir, "a/auth.json")) != raw {
			t.Fatalf("invalid refresh response accepted, disclosed or stored: %v", err)
		}
	}
}

func checkOutputBudget(t *testing.T, r *http.Request, field, limit string) {
	t.Helper()
	var payload map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"max_output_tokens", "max_completion_tokens", "max_tokens"} {
		want := ""
		if name == field {
			want = limit
		}
		if got := string(payload[name]); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestNoRefreshUsesImportedAccessTokenOnce(t *testing.T) {
	for _, tc := range []struct{ name, raw, endpoint, account, field, limit string }{
		{"private", staleCodex, "https://chatgpt.com/backend-api/codex/responses", "acct", "", ""},
		{"plan", stalePlanGrant, openAIResource + "/responses", "", "max_output_tokens", "1024"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			importForTest(t, dir, "a", "codex", tc.raw)
			for _, status := range []int{200, 401} {
				calls := 0
				client := NewHTTPClient()
				client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					if r.URL.String() != tc.endpoint || r.Header.Get("Authorization") != "Bearer old-access" || r.Header.Get("ChatGPT-Account-ID") != tc.account {
						t.Fatal("expected inference with the imported account and access token, without exchange")
					}
					checkOutputBudget(t, r, tc.field, tc.limit)
					if status == 401 {
						return replyHTTP(status, `{"error":"private"}`)
					}
					return replyHTTP(status, completedResponse)
				})
				reply, tokens, err := RunNative(t.Context(), client, dir, "a", "codex", Params{Model: "model", Prompt: "OK", NoRefresh: true})
				if calls != 1 || string(credentialBytes(t, dir, "a/auth.json")) != tc.raw {
					t.Fatalf("expected one request and unchanged credentials; got %d requests, err=%v", calls, err)
				}
				if status == 401 {
					if err == nil || err.Error() != "provider returned HTTP 401" {
						t.Fatalf("unexpected inference rejection: %v", err)
					}
				} else if err != nil || reply != "OK" || tokens != "5" {
					t.Fatalf("unexpected inference result: %q %q %v", reply, tokens, err)
				}
			}
		})
	}
}

func TestOutputLimitDoesNotReturnPartialText(t *testing.T) {
	for _, tc := range []struct{ provider, raw, response string }{
		{"codex", `{"api_key":"sk-proj-example"}`, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"private\"}\n\ndata: {\"type\":\"response.incomplete\",\"response\":{\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n"},
		{"claude", `{"api_key":"sk-ant-api03-example"}`, `{"type":"message","stop_reason":"max_tokens","content":[{"type":"text","text":"private"}]}`},
	} {
		dir := t.TempDir()
		importForTest(t, dir, "a", tc.provider, tc.raw)
		client := NewHTTPClient()
		client.Transport = testTransport(func(*http.Request) (*http.Response, error) {
			return replyHTTP(200, tc.response)
		})
		reply, _, err := RunNative(t.Context(), client, dir, "a", tc.provider, Params{Model: "model", Prompt: "OK"})
		if err == nil || reply != "" || strings.Contains(err.Error(), "private") {
			t.Errorf("%s returned or disclosed partial text: %q %v", tc.provider, reply, err)
		}
	}
}

func TestInferenceOutputBudgets(t *testing.T) {
	const chatReply = `{"choices":[{"finish_reason":"stop","message":{"content":"OK"}}],"usage":{"total_tokens":5}}`
	const claudeReply = `{"type":"message","stop_reason":"end_turn","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":3,"output_tokens":2}}`
	for _, tc := range []struct{ name, provider, raw, field, limit, response string }{
		{"responses", "codex", `{"OPENAI_API_KEY":"sk-svcacct-example"}`, "max_output_tokens", "1024", completedResponse},
		{"messages", "claude", `{"api_key":"sk-ant-api03-example"}`, "max_tokens", "256", claudeReply},
		{"chat", "custom", `{"base_url":"https://example.test/v1","model":"m","api_key":"token"}`, "max_tokens", "256", chatReply},
		{"reasoning", "custom", `{"base_url":"https://example.test/v1","model":"openai/o3-mini","api_key":"token"}`, "max_completion_tokens", "1024", chatReply},
		{"gpt", "custom", `{"base_url":"https://example.test/v1","model":"gpt-5.1","api_key":"token"}`, "max_completion_tokens", "1024", chatReply},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			importForTest(t, dir, "a", tc.provider, tc.raw)
			client := NewHTTPClient()
			client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
				checkOutputBudget(t, r, tc.field, tc.limit)
				return replyHTTP(200, tc.response)
			})
			reply, tokens, err := RunNative(t.Context(), client, dir, "a", tc.provider, Params{Model: "model", Prompt: "OK"})
			if err != nil || reply != "OK" || tokens != "5" {
				t.Fatalf("unexpected inference result: %q %q %v", reply, tokens, err)
			}
		})
	}
}
