package engine

import (
	"fmt"
	"time"

	"awsched/internal/provider"
	"awsched/internal/store"
)

// Problem is one account's reason for being unhealthy.
type Problem struct{ ID, Reason string }

// AccountProblem returns why an enabled account is unhealthy, or "".
func AccountProblem(a store.Account, st store.State, c Config, dataDir string, now time.Time) string {
	spec, ok := provider.Get(a.Provider)
	if !ok {
		return fmt.Sprintf("unknown provider %q", a.Provider)
	}
	if p := provider.CredentialProblem(dataDir, a.ID, spec); p != "" {
		return p
	}
	return ScheduleProblem(st, c, now)
}

// ScheduleProblem checks recorded slot health independently of credentials.
func ScheduleProblem(st store.State, c Config, now time.Time) string {
	now = now.In(c.Loc)
	if st.Schedule != c.Label {
		return "Scheduler has not initialized this schedule"
	}
	if (st.SlotOK != nil && !*st.SlotOK) || (st.LastOK != nil && !*st.LastOK) {
		switch {
		case st.SlotError != "":
			return st.SlotError
		case st.LastError != "":
			return st.LastError
		}
		return "Last request failed"
	}
	timeout := time.Duration(c.Timeout) * time.Second
	if st.Running() && now.Sub(parseTime(st.RunningStarted)) > timeout+healthSlack {
		return "Request exceeded its completion deadline"
	}
	slot := expectedSlot(now, st, c)
	deadline := time.Duration(c.CatchUp)*time.Second + timeout + healthSlack
	if !slot.IsZero() && now.After(slot.Add(deadline)) {
		if success := parseTime(st.LastSuccessSlot); st.LastSuccessSlot == "" || success.Before(slot) {
			return fmt.Sprintf("Scheduled slot %s has no successful completion", iso(slot))
		}
	}
	return ""
}

// Health lists every enabled account that is unhealthy.
func Health(st *store.Store, dataDir string, c Config, now time.Time) ([]Problem, int, error) {
	accounts, err := st.ListAccounts()
	if err != nil {
		return nil, 0, err
	}
	states, err := st.ListStates()
	if err != nil {
		return nil, 0, err
	}
	byID := map[string]store.State{}
	for _, s := range states {
		byID[s.AccountID] = s
	}
	var problems []Problem
	enabled := 0
	for _, a := range accounts {
		if !a.Enabled {
			continue
		}
		enabled++
		if p := AccountProblem(a, byID[a.ID], c, dataDir, now); p != "" {
			problems = append(problems, Problem{a.ID, p})
		}
	}
	return problems, enabled, nil
}
