package engine

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"awsched/internal/provider"
	"awsched/internal/store"
)

type nativeTransport func(*http.Request) (*http.Response, error)

func (f nativeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCustomRequestClaimsAndRecordsScheduledSlot(t *testing.T) {
	h := newHarness(t)
	if err := h.st.CreateAccount(store.Account{ID: "native", Provider: "custom", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := provider.ImportCredentials(t.Context(), h.e.DataDir, "native", "custom", strings.NewReader(`{"base_url":"https://gateway.example/v1/","model":"test-model","api_key":"token"}`)); err != nil {
		t.Fatal(err)
	}
	requests := 0
	h.e.ProviderHTTP.Transport = nativeTransport(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.String() != "https://gateway.example/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer token" {
			t.Fatal("wrong custom request endpoint or credentials")
		}
		var req struct {
			Model    string
			Stream   bool
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "test-model" || req.Stream ||
			len(req.Messages) != 1 || req.Messages[0].Role != "user" || req.Messages[0].Content != "Reply only OK." {
			t.Fatalf("invalid custom request: %+v, error %v", req, err)
		}
		if st := h.state("native"); st.LastSlot == "" || !st.Running() {
			t.Fatal("slot was not claimed before inference")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
			`{"choices":[{"message":{"content":"OK"},"finish_reason":"stop"}],"usage":{"total_tokens":5}}`,
		))}, nil
	})
	if code := h.step("native", "07:59:01", false); code != 0 {
		t.Fatalf("first slot failed: %d", code)
	}
	h.step("native", "07:59:02", false)
	if requests != 1 {
		t.Fatalf("HTTP requests=%d, want 1", requests)
	}
	runs, err := h.st.ListRuns("native", 1)
	if err != nil || len(runs) != 1 || !runs[0].OK || runs[0].Reply != "OK" || runs[0].Tokens != "5" {
		t.Fatalf("invalid custom run history: %+v, error %v", runs, err)
	}
	if p := h.problem("native", "07:59:03"); p != "" {
		t.Fatalf("successful HTTP slot is unhealthy: %s", p)
	}
}
