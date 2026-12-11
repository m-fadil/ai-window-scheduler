package provider

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCustomImportRejectsInvalidReplacement(t *testing.T) {
	dir := t.TempDir()
	const good = `{"base_url":"https://example.test/api/v1","model":"m","api_key":"token"}`
	importForTest(t, dir, "a", "custom", good)
	for _, input := range []string{
		`{"base_url":"ftp://example.test/v1","model":"m","api_key":"k"}`,
		`{"base_url":"https://u:p@example.test/v1","model":"m","api_key":"k"}`,
		`{"base_url":"https://example.test/v1?q=1","model":"m","api_key":"k"}`,
		`{"base_url":"https://example.test/v1#fragment","model":"m","api_key":"k"}`,
		`{"base_url":"https://example.test/v1","model":" ","api_key":"k"}`,
		`{"base_url":"https://example.test/v1","model":"m"}`,
	} {
		if err := ImportCredentials(t.Context(), dir, "a", "custom", strings.NewReader(input)); err == nil {
			t.Fatalf("accepted invalid custom configuration: %s", input)
		}
	}
	if string(credentialBytes(t, dir, "a/custom-credentials.json")) != good {
		t.Fatal("invalid import overwrote the existing account credentials")
	}
}

func TestCustomDoesNotFollowRedirects(t *testing.T) {
	dir := t.TempDir()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected request to redirect target")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer target.Close()
	start := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer custom-test" {
			t.Error("unexpected request to custom endpoint")
		}
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer start.Close()
	importForTest(t, dir, "a", "custom", `{"base_url":"`+start.URL+`/v1","model":"m","api_key":"custom-test"}`)
	if _, _, err := RunNative(t.Context(), NewHTTPClient(), dir, "a", "custom", Params{Prompt: "OK"}); err == nil || err.Error() != "provider returned HTTP 307" {
		t.Fatalf("unexpected redirect result: %v", err)
	}
}

func TestCustomRejectsIncompleteTextAndRedactsErrorBodies(t *testing.T) {
	dir := t.TempDir()
	importForTest(t, dir, "a", "custom", `{"base_url":"https://example.test/v1","model":"m","api_key":"token"}`)
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{200, `{"choices":[{"finish_reason":"length","message":{"content":"partial"}}]}`, "no completed text reply"},
		{200, `{"error":{"message":"secret marker"}}`, "invalid chat completion"},
		{429, "secret marker", "HTTP 429"},
	} {
		client := NewHTTPClient()
		client.Transport = testTransport(func(*http.Request) (*http.Response, error) { return replyHTTP(tc.status, tc.body) })
		_, _, err := RunNative(t.Context(), client, dir, "a", "custom", Params{Prompt: "OK"})
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret marker") {
			t.Fatalf("unexpected provider error: %v", err)
		}
	}
}
