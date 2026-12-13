package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestClaimAndOutcomeRollBackWithHistory(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateAccount(Account{ID: "a", Provider: "codex", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	slot := time.Date(2026, 11, 3, 13, 0, 0, 0, time.UTC)
	now := func() time.Time { return slot.Add(3 * time.Millisecond) }
	claim := func() (time.Time, error) {
		return s.ClaimSlot(State{AccountID: "a"}, slot, slot.Add(time.Minute), now)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := s.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TRIGGER deny_insert BEFORE INSERT ON runs BEGIN SELECT RAISE(ABORT, 'history full'); END`)
	if _, err := claim(); err == nil {
		t.Fatal("claimed without durable attempt")
	}
	if st, err := s.GetState("a"); err != nil || st.Running() || st.LastSlot != "" {
		t.Fatalf("claim leaked after rollback: %+v %v", st, err)
	}
	exec(`DROP TRIGGER deny_insert`)
	start, err := claim()
	if err != nil || !start.Equal(now()) {
		t.Fatalf("claim: %v %v", start, err)
	}
	if second, err := claim(); err != nil || !second.IsZero() {
		t.Fatalf("duplicate claim: %v %v", second, err)
	}
	runs, err := s.ListRuns("a", 10)
	if err != nil || len(runs) != 1 || runs[0].Error != RunInProgress {
		t.Fatalf("missing pending history: %+v %v", runs, err)
	}
	run := runs[0]
	run.OK, run.Error, run.DurationMS = true, "", 65
	exec(`CREATE TRIGGER deny_finish BEFORE UPDATE ON runs BEGIN SELECT RAISE(ABORT, 'history read-only'); END`)
	if err := s.FinishRequest(run, slot.Add(time.Second).Format(time.RFC3339)); err == nil {
		t.Fatal("reported success despite failed history commit")
	}
	st, err := s.GetState("a")
	if err != nil || !st.Running() || st.SlotOK != nil || st.LastSuccessSlot != "" {
		t.Fatalf("partial commit: %+v %v", st, err)
	}
	exec(`DROP TRIGGER deny_finish`)
	if err := s.SetAccountEnabled("a", false, now); err != nil {
		t.Fatal(err)
	}
	if err := s.RecoverRequests(); err != nil {
		t.Fatal(err)
	}
	if err := s.RecoverRequests(); err != nil {
		t.Fatal(err)
	}
	st, err = s.GetState("a")
	if err != nil || st.Running() || st.LastError != RunInterrupted || st.LastSlot != run.Slot {
		t.Fatalf("lost interrupted claim: %+v %v", st, err)
	}
	runs, err = s.ListRuns("a", 10)
	if err != nil || len(runs) != 1 || runs[0].ID != run.ID || runs[0].Error != RunInterrupted || runs[0].OK {
		t.Fatalf("wrong recovered history: %+v %v", runs, err)
	}
}
