package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"awsched/internal/engine"
	"awsched/internal/provider"
	"awsched/internal/schedule"
	"awsched/internal/store"
)

type statusReport struct {
	Daemon          string          `json:"daemon"`
	RestartRequired bool            `json:"restart_required"`
	NextSlot        *time.Time      `json:"next_slot"`
	Accounts        []accountReport `json:"accounts"`
}

type accountReport struct {
	ID            string `json:"id"`
	Label         string `json:"label,omitempty"`
	Provider      string `json:"provider"`
	Model         string `json:"model,omitempty"`
	Effort        string `json:"effort,omitempty"`
	State         string `json:"state"`
	Credentials   string `json:"credentials"`
	Action        string `json:"action,omitempty"`
	LastSlot      string `json:"last_slot,omitempty"`
	SlotResult    string `json:"last_slot_result"`
	LastRun       string `json:"last_run,omitempty"`
	RunResult     string `json:"last_run_result"`
	Problem       string `json:"problem,omitempty"`
	healthProblem string
}

func (c cli) status(args []string) error {
	flags := c.flags("status")
	asJSON := flags.Bool("json", false, "print JSON")
	id, args, supplied := splitID(args)
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	if !supplied && flags.NArg() == 1 {
		id, supplied = flags.Arg(0), true
	} else if flags.NArg() != 0 {
		return usageError("expected at most one account ID")
	}
	if supplied && !store.ValidID(id) {
		return usageError("invalid account ID %q", id)
	}
	report, err := c.readStatus(id, time.Now())
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(c.out).Encode(report)
	}
	return printStatus(c.out, report)
}

func splitID(args []string) (string, []string, bool) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:], true
	}
	return "", args, false
}

func (c cli) readStatus(id string, now time.Time) (statusReport, error) {
	r := statusReport{Daemon: "stopped", Accounts: []accountReport{}}
	if _, err := os.Stat(dbPath(c.dataDir)); errors.Is(err, fs.ErrNotExist) {
		if id != "" {
			return r, fmt.Errorf("account %q: %w", id, store.ErrNotFound)
		}
		return r, nil
	}
	st, err := store.Open(dbPath(c.dataDir), true)
	if err != nil {
		return r, err
	}
	defer st.Close()
	var view settingsView
	var accounts []store.AccountStatus
	if err := c.withSettingsView(st, func(v settingsView) error {
		view = v
		var err error
		accounts, err = st.InspectAccounts(id)
		return err
	}); err != nil {
		if id != "" && errors.Is(err, store.ErrNotFound) {
			return r, fmt.Errorf("account %q: %w", id, err)
		}
		return r, err
	}
	var active *engine.Config
	if view.Active != nil {
		cfg, err := validateSettings(*view.Active)
		if err != nil {
			return r, err
		}
		active = &cfg
		r.Daemon = "running"
		r.RestartRequired = view.RestartRequired
		if next := schedule.Next(now, cfg.Loc, cfg.Clock); !next.IsZero() {
			r.NextSlot = &next
		}
	}
	for _, record := range accounts {
		a, state := record.Account, record.State
		item := accountReport{ID: a.ID, Label: a.Label, Provider: a.Provider, Model: a.Model, Effort: a.Effort, State: "enabled", Credentials: "available",
			LastSlot: state.LastSlot, SlotResult: result(state.SlotOK), LastRun: state.LastRunAt, RunResult: result(state.LastOK)}
		if state.Running() {
			item.LastRun = state.RunningStarted
			if active == nil {
				item.RunResult = "interrupted"
			} else {
				item.RunResult = "running"
			}
		}
		switch {
		case strings.HasPrefix(state.SlotError, "Missed scheduled slot "):
			item.SlotResult = "missed"
		case state.LastSlot != "" && state.SlotOK == nil:
			item.SlotResult = "claimed"
		}
		if record.Pending {
			item.State, item.Credentials = "pending", "not_checked"
			item.Action = "Repeat awsched account add; use --restart-pending if the original credentials are unavailable."
		} else {
			if !a.Enabled {
				item.State = "disabled"
			}
			if spec, ok := provider.Get(a.Provider); !ok {
				item.Credentials = "unsupported"
				item.Action = "Register a supported provider; disable this account if it is no longer used."
			} else if model, problem := provider.InspectCredentials(c.dataDir, a.ID, spec); problem != "" {
				item.Credentials = "needs_attention"
				item.Action = credentialAdvice(a.ID, problem)
			} else if model != "" {
				item.Model = model
			}
		}
		item.Problem = safeRunProblem(state.SlotError)
		if item.Problem == "" {
			item.Problem = safeRunProblem(state.LastError)
		}
		if item.State == "enabled" && active != nil {
			switch item.Credentials {
			case "available":
				item.healthProblem = safeRunProblem(engine.ScheduleProblem(state, *active, now))
			default:
				item.healthProblem = item.Action
			}
			if item.Problem == "" && item.Credentials == "available" {
				item.Problem = item.healthProblem
			}
		}
		r.Accounts = append(r.Accounts, item)
	}
	return r, nil
}

func printStatus(w io.Writer, r statusReport) error {
	fmt.Fprintf(w, "Scheduler: %s\n", r.Daemon)
	if r.NextSlot != nil {
		fmt.Fprintln(w, "Next slot:", r.NextSlot.Format(time.RFC3339))
	}
	if r.RestartRequired {
		fmt.Fprintln(w, "Settings changed: restart the scheduler to apply them.")
	}
	if len(r.Accounts) == 0 {
		_, err := fmt.Fprintln(w, "No accounts registered. Start with awsched account add --help.")
		return err
	}
	fmt.Fprintln(w)
	out := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(out, "ACCOUNT\tLABEL\tPROVIDER\tMODEL\tEFFORT\tSTATE\tCREDENTIALS\tLAST SLOT\tLAST RUN")
	for _, a := range r.Accounts {
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", a.ID, statusCell(a.Label), a.Provider,
			statusCell(a.Model), statusCell(a.Effort), a.State, a.Credentials,
			withTime(a.SlotResult, a.LastSlot), withTime(a.RunResult, a.LastRun))
	}
	if err := out.Flush(); err != nil {
		return err
	}
	for _, a := range r.Accounts {
		for _, note := range []string{a.Problem, a.Action} {
			if note != "" {
				if _, err := fmt.Fprintf(w, "%s: %s\n", a.ID, note); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func statusCell(value string) string {
	if value == "" {
		return "-"
	}
	for _, r := range value {
		if !strconv.IsPrint(r) {
			return strconv.Quote(value)
		}
	}
	return value
}

func withTime(result, at string) string {
	if at != "" {
		return result + " @ " + at
	}
	return result
}

func result(ok *bool) string {
	if ok == nil {
		return "never"
	}
	if *ok {
		return "ok"
	}
	return "failed"
}

func credentialAdvice(id, problem string) string {
	if strings.Contains(problem, "Claude Console API key") {
		return fmt.Sprintf("Supply Claude Code OAuth or a Claude Console API key: awsched account credentials replace %s --credentials FILE", id)
	}
	if strings.Contains(problem, "private regular file") || strings.Contains(problem, "private directory") || strings.Contains(problem, "permission denied") {
		return "Check data directory ownership and permissions (credentials 0600, account directory 0700)."
	}
	if strings.Contains(problem, "migrate a legacy index") || strings.Contains(problem, "read credentials.json:") {
		return "Check the private credential index and scheduler startup logs."
	}
	if strings.Contains(problem, "rejected the refresh token") {
		return fmt.Sprintf("Refresh token rejected; reauthenticate and run awsched account credentials replace %s --credentials FILE", id)
	}
	return fmt.Sprintf("Check or replace local credentials: awsched account credentials replace %s --credentials FILE", id)
}

// Pre-HTTP versions stored arbitrary subprocess errors and output. Publish only
// recognized diagnostics (or a generic failure), never historical raw text.
func safeRunProblem(raw string) string {
	for _, prefix := range []string{"Codex token refresh: ", "ChatGPT token refresh: ", "Claude token refresh: "} {
		if tail, ok := strings.CutPrefix(raw, prefix); ok {
			return prefix + runProblemDetail(tail)
		}
	}
	return runProblemDetail(raw)
}

func runProblemDetail(raw string) string {
	switch raw {
	case "":
		return ""
	case "context deadline exceeded":
		return "Provider request timed out."
	case "context canceled":
		return "Provider request canceled."
	case store.RunInterrupted,
		"Scheduler has not initialized this schedule", "Request exceeded its completion deadline",
		"provider request transport failed", "OpenAI response failed or was incomplete",
		"OpenAI stream ended without a completed response", "OpenAI returned no reply text",
		"Claude returned an invalid or incomplete message", "Claude returned no reply text",
		"custom provider returned an invalid chat completion", "custom provider returned no completed text reply":
		return raw
	}
	if status, ok := strings.CutPrefix(raw, "provider returned HTTP "); ok {
		if code, err := strconv.Atoi(status); err == nil && len(status) == 3 && code >= 100 && code <= 599 {
			return fmt.Sprintf("Provider returned HTTP %d.", code)
		}
	}
	if strings.HasPrefix(raw, "Missed scheduled slot ") {
		return "Scheduled slot missed; outside catch-up window."
	}
	if strings.HasPrefix(raw, "Scheduled slot ") && strings.HasSuffix(raw, " has no successful completion") {
		return "Scheduled slot has no successful completion."
	}
	if strings.HasPrefix(raw, "Anthropic rejected the refresh token;") {
		return "Anthropic rejected the refresh token; reauthenticate and replace credentials."
	}
	if strings.HasPrefix(raw, "OpenAI rejected the refresh token;") {
		return "OpenAI rejected the refresh token; reauthenticate and replace credentials."
	}
	return "Request failed; see scheduler logs for details."
}

func (c cli) history(args []string) error {
	id, args, supplied := splitID(args)
	flags := c.flags("history")
	limit := flags.Int("limit", 20, "number of recent attempts")
	asJSON := flags.Bool("json", false, "print JSON")
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	if !supplied && flags.NArg() == 1 {
		id = flags.Arg(0)
	} else if flags.NArg() != 0 {
		return usageError("expected one account ID")
	}
	if !store.ValidID(id) {
		return usageError("a valid account ID is required")
	}
	if *limit < 1 || *limit > 200 {
		return usageError("--limit must be between 1 and 200")
	}
	st, err := store.Open(dbPath(c.dataDir), true)
	if err != nil {
		return err
	}
	defer st.Close()
	if _, err := st.GetAccount(id); err != nil {
		return fmt.Errorf("account %q: %w", id, err)
	}
	runs, err := st.ListRuns(id, *limit)
	if err != nil {
		return err
	}
	type attempt struct {
		StartedAt  string `json:"started_at"`
		Slot       string `json:"slot"`
		Result     string `json:"result"`
		DurationMS int64  `json:"duration_ms"`
		Details    string `json:"details,omitempty"`
	}
	records := make([]attempt, 0, len(runs))
	for _, run := range runs {
		item := attempt{run.StartedAt, run.Slot, result(&run.OK), run.DurationMS, safeRunProblem(run.Error)}
		if run.Error == store.RunInProgress {
			if err := c.withSettingsView(st, func(v settingsView) error {
				item.Result, item.Details = "running", ""
				if v.Active == nil {
					item.Result, item.Details = "interrupted", store.RunInterrupted
				}
				return nil
			}); err != nil {
				return err
			}
		}
		records = append(records, item)
	}
	if *asJSON {
		return json.NewEncoder(c.out).Encode(records)
	}
	if len(records) == 0 {
		_, err := fmt.Fprintf(c.out, "%s has no request history yet.\n", id)
		return err
	}
	out := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(out, "STARTED\tSLOT\tRESULT\tDURATION\tDETAILS")
	for _, item := range records {
		fmt.Fprintf(out, "%s\t%s\t%s\t%dms\t%s\n", item.StartedAt, item.Slot, item.Result, item.DurationMS, item.Details)
	}
	return out.Flush()
}

func (c cli) healthcheck() int {
	if err := c.checkHealth(); err != nil {
		fmt.Fprintln(c.out, "unhealthy:", err)
		return 1
	}
	return 0
}

func (c cli) checkHealth() error {
	report, err := c.readStatus("", time.Now())
	if err != nil {
		return err
	}
	if report.Daemon != "running" {
		return errors.New("scheduler is not running; use awsched serve")
	}
	enabled := 0
	var parts []string
	for _, a := range report.Accounts {
		if a.State == "enabled" {
			enabled++
		}
		if a.healthProblem != "" {
			parts = append(parts, a.ID+": "+a.healthProblem)
		}
	}
	if len(parts) != 0 {
		return errors.New(strings.Join(parts, "; "))
	}
	_, err = fmt.Fprintf(c.out, "healthy: %d enabled account(s)\n", enabled)
	return err
}
