package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"awsched/internal/store"
)

func TestLateJitterCannotClaimOutsideWindow(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	settings := h.e.Config().Settings
	settings.Jitter = 30
	if err := h.e.SetConfig(settings); err != nil {
		t.Fatal(err)
	}
	h.step("a", "07:58:00")
	// Only a millisecond remains at dispatch. The writer becomes available
	// after the deadline, independently of the randomly chosen delay.
	deadline := at("08:00:00")
	phase := 0
	h.e.Now = func() time.Time {
		phase++
		if phase < 3 {
			return deadline.Add(-time.Millisecond)
		}
		return deadline.Add(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	code := h.e.Step(ctx, "a")
	st := h.state("a")
	if code != 0 || h.calls.Load() != 0 || st.Running() || st.LastSlot != iso(at("07:59:00")) || !strings.Contains(st.SlotError, "Missed") {
		t.Fatalf("late start was not rejected: code=%d requests=%d state=%+v", code, h.calls.Load(), st)
	}
	if runs, err := h.st.ListRuns("a", 1); err != nil || len(runs) != 0 {
		t.Fatalf("late slot counted as request: %+v %v", runs, err)
	}
}

func TestWebhookRejectsRedirectWithoutForwardingEvent(t *testing.T) {
	h := newHarness(t)
	var forwarded atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/private" {
			forwarded.Store(true)
			http.Error(w, "unexpected redirect", http.StatusForbidden)
			return
		}
		http.Redirect(w, r, "/destination", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	cfg := h.e.Config().Settings
	cfg.Webhook = server.URL + "/private"
	if err := h.e.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	logs := make(logSink, 1)
	h.e.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	h.e.notify("a", "failed", "test")
	select {
	case line := <-logs:
		if forwarded.Load() || !strings.Contains(line, `"http_status":307`) || strings.Contains(line, "/private") {
			t.Fatalf("unsafe webhook redirect: %s", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("webhook did not finish")
	}
}

func TestReplyOnlyAvailableInOptInLogs(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.body = strings.Replace(okEvents, `"OK"`, `"private text"`, 1)
	var logs bytes.Buffer
	h.e.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	h.step("a", "07:59:01")
	if strings.Contains(logs.String(), "private text") {
		t.Fatal("default logs leaked a reply")
	}
	var event struct{ Account, Slot, Tokens string }
	lines := bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte{'\n'})
	if err := json.Unmarshal(lines[len(lines)-1], &event); err != nil || event.Account != "a" || event.Slot != iso(at("07:59:00")) || event.Tokens != "5" {
		t.Fatalf("missing structured request fields: %v %+v", err, event)
	}
	h.e.LogReplies = true
	h.step("a", "13:00:01")
	if !strings.Contains(logs.String(), "private text") {
		t.Fatal("explicit debugging did not include reply")
	}
	runs, err := h.st.ListRuns("a", 10)
	if err != nil || len(runs) != 2 {
		t.Fatalf("history: %v %+v", err, runs)
	}
	for _, r := range runs {
		if r.Reply != "" || r.Tail != "" {
			t.Fatal("response content written to SQLite")
		}
	}
}

func TestSaturatedQueuePreservesOrderAndSkipsPausedAccounts(t *testing.T) {
	h := newHarness(t)
	cfg := h.e.Config().Settings
	cfg.Concurrency = 1
	if err := h.e.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "c", "d"} {
		h.account(id, true)
		if err := h.st.UpdateAccountSettings(store.Account{ID: id, Model: id}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	started := make(chan string, 4)
	release := make(chan struct{})
	var active atomic.Int32
	h.e.ProviderHTTP.Transport = nativeTransport(func(r *http.Request) (*http.Response, error) {
		if active.Add(1) != 1 {
			t.Error("parallel request exceeded concurrency of one")
		}
		defer active.Add(-1)
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		started <- body.Model
		select {
		case <-release:
			return h.response()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	ticks := make(chan struct{}, 1)
	now := at("07:59:01")
	h.e.Now = func() time.Time {
		select {
		case ticks <- struct{}{}:
		default:
		}
		return now
	}
	done := make(chan struct{})
	go func() { h.e.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	expect := func(id string) {
		t.Helper()
		select {
		case got := <-started:
			if got != id {
				t.Fatalf("expected %s, got %s", id, got)
			}
		case <-ctx.Done():
			t.Fatalf("starved account %s", id)
		}
	}
	expect("a")
	<-ticks
	for range 12 {
		h.e.Wake()
		select {
		case <-ticks:
		case <-ctx.Done():
			t.Fatal("tick blocked by saturation")
		}
	}
	h.setEnabled("b", false, now)
	close(release)
	expect("c")
	expect("d")
	if st := h.state("b"); st.LastSlot != "" {
		t.Fatalf("queued paused account ran: %+v", st)
	}
}
