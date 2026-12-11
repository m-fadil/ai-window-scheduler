package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"awsched/internal/provider"
	"awsched/internal/store"
)

var jakarta = time.FixedZone("WIB", 7*3600)

func at(hhmmss string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", "2026-11-03 "+hhmmss, jakarta)
	if err != nil {
		panic(err)
	}
	return t
}

type harness struct {
	t      *testing.T
	st     *store.Store
	e      *Engine
	now    time.Time
	calls  atomic.Int32
	status int
	body   string
}

const okEvents = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n" +
	"data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"total_tokens\":5}}}\n\n"

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	settings, err := st.LoadSettings(store.Settings{
		Times: "07:59,13:00", TZ: "Asia/Jakarta", CatchUp: 60, Timeout: 90,
		Concurrency: 4, Jitter: 0, Prompt: "Reply only OK.", Effort: "low",
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := BuildConfig(settings)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, st: st, e: New(st, dir, cfg), now: at("12:00:00")}
	h.status, h.body = 200, okEvents
	h.e.Now = func() time.Time { return h.now }
	h.e.ProviderHTTP.Transport = nativeTransport(func(*http.Request) (*http.Response, error) {
		h.calls.Add(1)
		return h.response()
	})
	return h
}

func (h *harness) response() (*http.Response, error) {
	return &http.Response{StatusCode: h.status, Body: io.NopCloser(strings.NewReader(h.body))}, nil
}

func (h *harness) account(id string, withAuth bool) {
	h.t.Helper()
	if err := h.st.CreateAccount(store.Account{ID: id, Provider: "codex", Model: "m", Effort: "low", Enabled: true}); err != nil {
		h.t.Fatal(err)
	}
	if withAuth {
		h.login(id)
	}
}

func (h *harness) login(id string) {
	h.t.Helper()
	if err := provider.ImportCredentials(h.t.Context(), h.e.DataDir, id, "codex", strings.NewReader(`{"OPENAI_API_KEY":"sk-test"}`)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) step(id, when string, manual bool) int {
	h.now = at(when)
	return h.e.Step(context.Background(), id, manual)
}

func (h *harness) state(id string) store.State {
	h.t.Helper()
	st, err := h.st.GetState(id)
	if err != nil {
		h.t.Fatal(err)
	}
	return st
}

func (h *harness) problem(id, when string) string {
	h.t.Helper()
	a, _ := h.st.GetAccount(id)
	return AccountProblem(a, h.state(id), h.e.Config(), h.e.DataDir, at(when))
}

func TestRestartInsideGraceRunsOnceAndKeepsClaim(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	if code := h.step("a", "13:00:01", false); code != 0 || h.calls.Load() != 1 {
		t.Fatalf("first step code=%d calls=%d", code, h.calls.Load())
	}
	// A fresh engine over the same database models a restart.
	e2 := New(h.st, h.e.DataDir, h.e.Config())
	e2.Now = func() time.Time { return at("13:00:20") }
	e2.ProviderHTTP = h.e.ProviderHTTP
	if code := e2.Step(context.Background(), "a", false); code != 0 || h.calls.Load() != 1 {
		t.Fatalf("restart replayed the slot: code=%d calls=%d", code, h.calls.Load())
	}
	if got := h.state("a").LastSuccessSlot; got != at("13:00:00").Format(time.RFC3339) {
		t.Fatalf("last_success_slot=%q", got)
	}
}

func TestFreshStartOutsideGraceWaitsForNextSlot(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.step("a", "14:00:00", false)
	if h.calls.Load() != 0 {
		t.Fatal("request sent outside the catch-up window")
	}
	if p := h.problem("a", "14:00:00"); p != "" {
		t.Fatalf("fresh install should be healthy, got %q", p)
	}
}

func TestLateRestartRecordsMissAndManualDoesNotHideIt(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.step("a", "07:58:00", false) // starts tracking just before 07:59
	h.step("a", "13:01:01", false) // 13:00 slot is 61s old
	if st := h.state("a"); st.SlotOK == nil || *st.SlotOK {
		t.Fatalf("miss not recorded: %+v", st)
	}
	if h.calls.Load() != 0 {
		t.Fatalf("a missed slot must not be replayed, calls=%d", h.calls.Load())
	}
	before := h.calls.Load()
	h.step("a", "13:01:30", true) // manual outside grace is an extra request
	if h.calls.Load() != before+1 {
		t.Fatal("manual run should send")
	}
	if p := h.problem("a", "13:05:00"); !strings.Contains(p, "Missed scheduled slot") {
		t.Fatalf("manual success hid the miss: %q", p)
	}
}

func TestFailedSlotIsNotRetriedAndNextSuccessHeals(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.status, h.body = 503, `{"error":"upstream private data"}`
	if code := h.step("a", "07:59:01", false); code != 1 {
		t.Fatalf("code=%d", code)
	}
	h.step("a", "07:59:10", false)
	if h.calls.Load() != 1 {
		t.Fatalf("failed slot was retried: %d calls", h.calls.Load())
	}
	if p := h.problem("a", "08:30:00"); p != "provider returned HTTP 503" {
		t.Fatalf("problem=%q", p)
	}
	h.status, h.body = 200, okEvents
	h.step("a", "13:00:02", false)
	if p := h.problem("a", "13:00:30"); p != "" {
		t.Fatalf("next success did not heal: %q", p)
	}
	runs, _ := h.st.ListRuns("a", 10)
	if len(runs) != 2 || runs[1].OK || runs[1].Error != "provider returned HTTP 503" || runs[1].Tail != "" {
		t.Fatalf("history wrong: %+v", runs)
	}
}

func TestInterruptedClaimIsNotReplayed(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.step("a", "07:58:00", false)
	st := h.state("a")
	st.LastSlot = at("07:59:00").Format(time.RFC3339)
	st.RunningStarted, st.RunningSlot = at("07:59:01").Format(time.RFC3339), st.LastSlot
	if err := h.st.SaveState(st); err != nil {
		t.Fatal(err)
	}
	h.step("a", "07:59:20", false)
	if h.calls.Load() != 0 {
		t.Fatal("interrupted claim was replayed")
	}
	if p := h.problem("a", "07:59:30"); !strings.Contains(p, "interrupted") {
		t.Fatalf("problem=%q", p)
	}
}

func TestManualClaimsDueSlotAndSchedulerDoesNotDuplicate(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.step("a", "07:58:00", false)
	if code := h.step("a", "07:59:10", true); code != 0 {
		t.Fatalf("manual code=%d", code)
	}
	h.step("a", "07:59:20", false)
	if code := h.step("a", "07:59:30", true); code != 75 {
		t.Fatalf("second manual in grace should be refused, got %d", code)
	}
	if h.calls.Load() != 1 {
		t.Fatalf("calls=%d", h.calls.Load())
	}
}

func TestMissingAuthWaitsAndLoginWithinGraceRecovers(t *testing.T) {
	h := newHarness(t)
	h.account("a", false)
	if code := h.step("a", "07:59:05", false); code != 1 || h.calls.Load() != 0 {
		t.Fatalf("code=%d calls=%d", code, h.calls.Load())
	}
	if !strings.Contains(h.problem("a", "07:59:06"), "credentials missing") {
		t.Fatal("auth problem not reported")
	}
	h.login("a")
	h.step("a", "07:59:30", false)
	if h.calls.Load() != 1 {
		t.Fatal("slot should run once credentials appear inside the grace window")
	}
}

func TestClockRollbackDoesNotReplayOlderSlot(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.step("a", "13:00:01", false)
	h.step("a", "07:59:30", false) // clock moved back a day-part
	h.step("a", "13:00:10", false)
	if h.calls.Load() != 1 {
		t.Fatalf("calls=%d", h.calls.Load())
	}
}

func TestSuccessfulHTTPWithoutModelResultIsFailure(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.body = "data: {\"type\":\"response.created\"}\n\n"
	if code := h.step("a", "07:59:01", false); code != 1 {
		t.Fatalf("code=%d", code)
	}
	if p := h.problem("a", "08:00:00"); !strings.Contains(p, "without a completed response") {
		t.Fatalf("problem=%q", p)
	}
}

func TestAccountsAreIndependent(t *testing.T) {
	h := newHarness(t)
	h.account("good", true)
	h.account("bad", false)
	h.step("good", "07:59:01", false)
	h.step("bad", "07:59:01", false)
	if h.problem("good", "07:59:30") != "" {
		t.Fatal("healthy account affected by a sibling")
	}
	if h.problem("bad", "07:59:30") == "" {
		t.Fatal("account without credentials reported healthy")
	}
	problems, enabled, err := Health(h.st, h.e.DataDir, h.e.Config(), at("07:59:30"))
	if err != nil || enabled != 2 || len(problems) != 1 || problems[0].ID != "bad" {
		t.Fatalf("aggregate wrong: %v %d %v", problems, enabled, err)
	}
}

func TestHealthDetectsUnprocessedDueSlot(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.step("a", "07:59:00", false)
	if p := h.problem("a", "14:00:00"); !strings.Contains(p, "no successful completion") {
		t.Fatalf("problem=%q", p)
	}
}

func TestScheduleChangeRestartsTrackingButKeepsHistory(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.step("a", "13:00:01", false)
	s := h.e.Config().Settings
	s.Times = "13:00,18:00"
	if err := h.e.SetConfig(s); err != nil {
		t.Fatal(err)
	}
	h.step("a", "13:00:30", false)
	if h.calls.Load() != 1 {
		t.Fatalf("slot replayed after schedule edit: %d", h.calls.Load())
	}
}

func TestRestartWithChangedTimezoneDoesNotReplayClaim(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.step("a", "13:00:01", false)
	old := h.state("a")
	if h.calls.Load() != 1 || old.LastSlot == "" {
		t.Fatal("first scheduler did not claim the slot")
	}
	s := h.e.Config().Settings
	s.TZ, s.Times = "UTC", "06:00,11:00"
	cfg, err := BuildConfig(s)
	if err != nil {
		t.Fatal(err)
	}
	restarted := New(h.st, h.e.DataDir, cfg)
	restarted.Now, restarted.ProviderHTTP = h.e.Now, h.e.ProviderHTTP
	h.e = restarted
	h.step("a", "13:00:30", false)
	if h.calls.Load() != 1 || h.state("a").LastSlot != old.LastSlot {
		t.Fatal("restart replayed the same absolute slot under a different timezone")
	}
}

func (h *harness) setEnabled(id string, enabled bool, now time.Time) {
	h.t.Helper()
	if err := h.st.SetAccountEnabled(id, enabled, func() time.Time { return now }); err != nil {
		h.t.Fatal(err)
	}
}

func TestDisabledAccountIsSkippedEvenWhenAlreadyQueued(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.setEnabled("a", false, at("12:59:00"))
	// Step may still be queued from a tick that listed the account as enabled.
	if code := h.step("a", "13:00:01", false); code != 0 || h.calls.Load() != 0 || h.state("a").LastSlot != "" {
		t.Fatalf("disabled account was not skipped: exit=%d, calls=%d", code, h.calls.Load())
	}
}

func TestDisableAfterEnabledReadSkipsDurableClaim(t *testing.T) {
	for _, test := range []struct {
		name   string
		manual bool
	}{{"scheduled", false}, {"manual", true}} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t)
			h.account("a", true)
			h.step("a", "07:58:00", false)
			// Step has read both the account and state before sampling the clock.
			h.e.Now = func() time.Time {
				now := at("07:59:01")
				h.setEnabled("a", false, now)
				return now
			}
			if code := h.e.Step(t.Context(), "a", test.manual); code != 0 || h.calls.Load() != 0 {
				t.Fatalf("disabled account dispatched: exit=%d, calls=%d", code, h.calls.Load())
			}
			if st := h.state("a"); st.LastSlot != "" || st.Running() {
				t.Fatalf("disabled account claimed a request: %+v", st)
			}
		})
	}
}

func TestResumingAccountSkipsPausedSlotAndKeepsHistory(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.step("a", "07:59:01", false)
	before := h.state("a")
	h.setEnabled("a", false, at("08:00:00"))
	h.setEnabled("a", true, at("13:00:30"))
	h.step("a", "13:00:30", false) // Within grace, but the account was paused at 13:00.
	h.step("a", "13:10:00", false)
	if st := h.state("a"); h.calls.Load() != 1 || st.LastSlot != before.LastSlot || st.LastSuccessSlot != before.LastSuccessSlot {
		t.Fatalf("resuming processed the paused slot: calls=%d, state=%+v", h.calls.Load(), st)
	}
	if p := h.problem("a", "13:10:00"); p != "" {
		t.Fatalf("paused slot reported as unhealthy: %q", p)
	}
	h.now = at("07:59:01").AddDate(0, 0, 1)
	if code := h.e.Step(t.Context(), "a", false); code != 0 || h.calls.Load() != 2 {
		t.Fatalf("first new due slot did not run: exit=%d, calls=%d", code, h.calls.Load())
	}
	runs, err := h.st.ListRuns("a", 10)
	if err != nil || len(runs) != 2 || runs[1].Slot != before.LastSlot {
		t.Fatalf("run history after resuming: %+v, err=%v", runs, err)
	}
}

func TestResumeBeforeFirstStepDoesNotReopenPausedSlot(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.setEnabled("a", false, at("07:58:00"))
	h.setEnabled("a", true, at("07:59:00").Add(time.Millisecond))
	h.step("a", "07:59:01", false)
	if h.calls.Load() != 0 {
		t.Fatal("first step replayed a slot from before resume")
	}
	if code := h.step("a", "13:00:01", false); code != 0 || h.calls.Load() != 1 {
		t.Fatalf("new due slot did not run: exit=%d, calls=%d", code, h.calls.Load())
	}
}

func TestStaleStepDoesNotRecordMissedSlotAfterResume(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.step("a", "07:58:00", false)
	h.e.Now = func() time.Time {
		h.setEnabled("a", false, at("07:58:01"))
		h.setEnabled("a", true, at("13:09:00"))
		return at("13:10:00")
	}
	if code := h.e.Step(t.Context(), "a", false); code != 0 {
		t.Fatalf("stale step exited %d", code)
	}
	if st := h.state("a"); st.LastSlot != "" || !parseTime(st.TrackingSince).Equal(at("13:09:00")) {
		t.Fatalf("stale step overwrote the resumed account: %+v", st)
	}
}

func TestRequestResultSurvivesResumeWithoutOverwritingTracking(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.e.ProviderHTTP.Transport = nativeTransport(func(*http.Request) (*http.Response, error) {
		h.setEnabled("a", false, at("07:59:02"))
		h.setEnabled("a", true, at("13:09:00"))
		h.now = at("13:09:01")
		return h.response()
	})
	if code := h.step("a", "07:59:01", false); code != 0 {
		t.Fatalf("claimed request did not finish: exit=%d", code)
	}
	h.step("a", "13:10:00", false)
	if st := h.state("a"); st.Running() || st.LastSlot != iso(at("07:59:00")) || st.LastSuccessSlot != st.LastSlot {
		t.Fatalf("the completed request or resume boundary was lost: %+v", st)
	}
}

func TestWebhookFailureDoesNotLogURLOrTransportDetails(t *testing.T) {
	h := newHarness(t)
	settings := h.e.Config().Settings
	settings.Webhook = "https://example.test/secret-webhook"
	if err := h.e.SetConfig(settings); err != nil {
		t.Fatal(err)
	}
	h.e.HTTP.Transport = nativeTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("secret-transport-details")
	})
	logs := make(chan string, 1)
	h.e.Logf = func(format string, args ...any) { logs <- fmt.Sprintf(format, args...) }
	h.e.notify("a", "failed", "example")
	select {
	case msg := <-logs:
		if !strings.Contains(msg, "delivery failed") || strings.Contains(msg, "secret-") {
			t.Fatalf("unexpected webhook log %q", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("webhook failure was not reported")
	}
}

func TestConcurrentStepsOnOneAccountSendOnce(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.now = at("07:59:01")
	release := make(chan struct{})
	started := make(chan struct{}, 2)
	h.e.ProviderHTTP.Transport = nativeTransport(func(*http.Request) (*http.Response, error) {
		h.calls.Add(1)
		started <- struct{}{}
		<-release
		return h.response()
	})
	first := make(chan int)
	go func() { first <- h.e.Step(context.Background(), "a", false) }()
	<-started
	if code := h.e.Step(context.Background(), "a", true); code != 75 {
		t.Fatalf("overlapping manual run should be refused, got %d", code)
	}
	close(release)
	if code := <-first; code != 0 || h.calls.Load() != 1 {
		t.Fatalf("code=%d calls=%d", code, h.calls.Load())
	}
}

func TestLoopRunsEachAccountOncePerSlotThenStops(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	h.account("b", true)
	h.now = at("07:59:02")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.e.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for h.calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	h.e.Wake() // another tick inside the same slot must not resend
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not stop")
	}
	if h.calls.Load() != 2 {
		t.Fatalf("calls=%d, want one per account", h.calls.Load())
	}
}

func TestShutdownDuringRequestIsAFailureNotASuccess(t *testing.T) {
	h := newHarness(t)
	h.account("a", true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.e.ProviderHTTP.Transport = nativeTransport(func(r *http.Request) (*http.Response, error) {
		cancel()
		return nil, r.Context().Err()
	})
	h.now = at("07:59:01")
	if code := h.e.Step(ctx, "a", false); code != 1 {
		t.Fatalf("code=%d", code)
	}
	if st := h.state("a"); st.LastSuccessSlot != "" || st.Running() {
		t.Fatalf("state after shutdown: %+v", st)
	}
}
