// Package store persists accounts, per-account slot state and run history in
// SQLite. Commits are synchronous=FULL so a slot claim survives a crash: the
// scheduler records the claim before sending a request (at-most-once).
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"time"

	_ "modernc.org/sqlite"
)

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ValidID reports whether s is a legal account id (also its directory name).
func ValidID(s string) bool { return idPattern.MatchString(s) }

var ErrNotFound = errors.New("not found")

type Store struct {
	db             *sql.DB
	legacyAccounts bool
}

const hasLabelQuery = `SELECT EXISTS (SELECT 1 FROM pragma_table_info('accounts') WHERE name='label')`

// Read-only commands and backup inspection must work before the first writable open.
func (s *Store) detectAccountSchema() error {
	return s.db.QueryRow("SELECT NOT (" + hasLabelQuery + ")").Scan(&s.legacyAccounts)
}

func (s *Store) labelColumn() string {
	if s.legacyAccounts {
		return "''"
	}
	return "label"
}

// Open opens (creating if needed) the database at path.
func Open(path string, readOnly bool) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dsn := (&url.URL{Scheme: "file", Path: abs}).String() + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	if readOnly {
		dsn += "&mode=ro"
	} else {
		dsn += "&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_txlock=immediate"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if readOnly {
		err = s.detectAccountSchema()
	} else {
		err = s.migrate()
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec("SELECT 1 FROM accounts LIMIT 1"); err != nil {
		db.Close()
		return nil, fmt.Errorf("scheduler database unusable: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS accounts (
  id TEXT PRIMARY KEY,
  provider TEXT NOT NULL,
  label TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL,
  effort TEXT NOT NULL,
  prompt TEXT NOT NULL DEFAULT '',
  enabled INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS state (
  account_id TEXT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
  schedule TEXT NOT NULL DEFAULT '',
  tracking_since TEXT NOT NULL DEFAULT '',
  last_slot TEXT NOT NULL DEFAULT '',
  slot_ok INTEGER,
  slot_error TEXT NOT NULL DEFAULT '',
  last_success_slot TEXT NOT NULL DEFAULT '',
  running_started_at TEXT NOT NULL DEFAULT '',
  running_slot TEXT NOT NULL DEFAULT '',
  last_run_at TEXT NOT NULL DEFAULT '',
  last_ok INTEGER,
  last_error TEXT NOT NULL DEFAULT '',
  auth_error TEXT NOT NULL DEFAULT '',
  native_status TEXT NOT NULL DEFAULT '',
  native_checked_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  slot TEXT NOT NULL DEFAULT '',
  manual INTEGER NOT NULL,
  started_at TEXT NOT NULL,
  duration_ms INTEGER NOT NULL,
  ok INTEGER NOT NULL,
  error TEXT NOT NULL DEFAULT '',
  tokens TEXT NOT NULL DEFAULT '',
  reply TEXT NOT NULL DEFAULT '',
  tail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS runs_account ON runs(account_id, id DESC);`)
	if err != nil {
		return err
	}
	var hasLabel bool
	if err := tx.QueryRow(hasLabelQuery).Scan(&hasLabel); err != nil {
		return err
	}
	if !hasLabel {
		if _, err := tx.Exec("ALTER TABLE accounts ADD COLUMN label TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- accounts ----

type Account struct {
	ID        string
	Provider  string
	Label     string
	Model     string
	Effort    string
	Prompt    string // empty = use the global default
	Enabled   bool
	CreatedAt time.Time
}

func scanAccount(row interface{ Scan(...any) error }) (Account, error) {
	var a Account
	var created string
	var enabled int
	if err := row.Scan(&a.ID, &a.Provider, &a.Model, &a.Effort, &a.Prompt, &enabled, &created, &a.Label); err != nil {
		return a, err
	}
	a.Enabled = enabled != 0
	a.CreatedAt, _ = time.Parse(time.RFC3339, created)
	return a, nil
}

const accountCols = "id,provider,model,effort,prompt,enabled,created_at"

func (s *Store) ListAccounts() ([]Account, error) {
	rows, err := s.db.Query("SELECT " + accountCols + "," + s.labelColumn() + " FROM accounts ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) GetAccount(id string) (Account, error) {
	a, err := scanAccount(s.db.QueryRow("SELECT "+accountCols+","+s.labelColumn()+" FROM accounts WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

func (s *Store) CreateAccount(a Account) error {
	if !ValidID(a.ID) {
		return fmt.Errorf("invalid id %q: use lowercase letters, digits, '-' or '_' (max 64)", a.ID)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO accounts("+accountCols+",label) VALUES(?,?,?,?,?,?,?,?)",
		a.ID, a.Provider, a.Model, a.Effort, a.Prompt, b2i(a.Enabled), time.Now().UTC().Format(time.RFC3339), a.Label); err != nil {
		return fmt.Errorf("create account: %w", err)
	}
	if _, err := tx.Exec("INSERT INTO state(account_id) VALUES(?)", a.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) UpdateAccountSettings(a Account) error {
	res, err := s.db.Exec("UPDATE accounts SET model=?, effort=?, prompt=?, label=? WHERE id=?",
		a.Model, a.Effort, a.Prompt, a.Label, a.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAccountEnabled changes scheduling without modifying slot or run history.
// Resuming starts a new tracking interval; enabling an active account is a no-op.
func (s *Store) SetAccountEnabled(id string, enabled bool, now func() time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if enabled {
		_, err := tx.Exec(`UPDATE state SET tracking_since=?
WHERE account_id=? AND EXISTS (SELECT 1 FROM accounts WHERE id=state.account_id AND enabled=0)`,
			now().UTC().Format(time.RFC3339Nano), id)
		if err != nil {
			return err
		}
	}
	res, err := tx.Exec("UPDATE accounts SET enabled=? WHERE id=?", b2i(enabled), id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

func (s *Store) DeleteAccount(id string) error {
	res, err := s.db.Exec("DELETE FROM accounts WHERE id=?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- state ----

// State mirrors the per-slot bookkeeping of the original scheduler.
type State struct {
	AccountID       string
	Schedule        string
	TrackingSince   string
	LastSlot        string
	SlotOK          *bool
	SlotError       string
	LastSuccessSlot string
	RunningStarted  string
	RunningSlot     string
	LastRunAt       string
	LastOK          *bool
	LastError       string
	AuthError       string
	NativeStatus    string
	NativeCheckedAt string
}

func (st State) Running() bool { return st.RunningStarted != "" }

const stateCols = "account_id,schedule,tracking_since,last_slot,slot_ok,slot_error,last_success_slot,running_started_at,running_slot,last_run_at,last_ok,last_error,auth_error,native_status,native_checked_at"

func scanState(row interface{ Scan(...any) error }) (State, error) {
	var st State
	var slotOK, lastOK sql.NullBool
	err := row.Scan(&st.AccountID, &st.Schedule, &st.TrackingSince, &st.LastSlot, &slotOK, &st.SlotError,
		&st.LastSuccessSlot, &st.RunningStarted, &st.RunningSlot, &st.LastRunAt, &lastOK, &st.LastError,
		&st.AuthError, &st.NativeStatus, &st.NativeCheckedAt)
	if slotOK.Valid {
		st.SlotOK = &slotOK.Bool
	}
	if lastOK.Valid {
		st.LastOK = &lastOK.Bool
	}
	return st, err
}

func (s *Store) GetState(id string) (State, error) {
	st, err := scanState(s.db.QueryRow("SELECT "+stateCols+" FROM state WHERE account_id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return st, ErrNotFound
	}
	return st, err
}

func (s *Store) ListStates() ([]State, error) {
	rows, err := s.db.Query("SELECT " + stateCols + " FROM state")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []State
	for rows.Next() {
		st, err := scanState(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func nb(b *bool) any {
	if b == nil {
		return nil
	}
	return b2i(*b)
}

func (s *Store) SaveState(st State) error {
	_, err := s.db.Exec(`UPDATE state SET schedule=?,tracking_since=?,last_slot=?,slot_ok=?,slot_error=?,
last_success_slot=?,running_started_at=?,running_slot=?,last_run_at=?,last_ok=?,last_error=?,
auth_error=?,native_status=?,native_checked_at=? WHERE account_id=?`,
		st.Schedule, st.TrackingSince, st.LastSlot, nb(st.SlotOK), st.SlotError, st.LastSuccessSlot,
		st.RunningStarted, st.RunningSlot, st.LastRunAt, nb(st.LastOK), st.LastError, st.AuthError,
		st.NativeStatus, st.NativeCheckedAt, st.AccountID)
	return err
}

// SaveScheduleStep ignores stale decisions made before a pause or resume.
func (s *Store) SaveScheduleStep(st *State, previousTrackingSince string) (bool, error) {
	res, err := s.db.Exec(`UPDATE state SET schedule=?,tracking_since=?,last_slot=?,slot_ok=?,slot_error=?,auth_error=?
WHERE account_id=? AND tracking_since=? AND running_started_at=''
AND EXISTS (SELECT 1 FROM accounts WHERE id=state.account_id AND enabled=1)`,
		st.Schedule, st.TrackingSince, st.LastSlot, nb(st.SlotOK), st.SlotError, st.AuthError, st.AccountID, previousTrackingSince)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n != 0, err
}

const (
	RunInProgress  = "Request in progress"
	RunInterrupted = "Previous request interrupted; claimed slot will not be retried"
)

var ErrSlotExpired = errors.New("slot expired before claim")

// ClaimSlot checks the clock after obtaining SQLite's writer lock. A stale
// or disabled account returns a zero start time and never creates an attempt.
func (s *Store) ClaimSlot(st State, slot, deadline time.Time, now func() time.Time) (time.Time, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	start := now().In(slot.Location())
	if start.Before(slot) {
		return time.Time{}, nil
	}
	if start.After(deadline) {
		return time.Time{}, ErrSlotExpired
	}
	claimed, started := slot.Format(time.RFC3339), start.Format(time.RFC3339Nano)
	res, err := tx.Exec(`UPDATE state SET last_slot=?,slot_ok=NULL,slot_error='',running_started_at=?,running_slot=?
WHERE account_id=? AND tracking_since=? AND last_slot=? AND running_started_at=''
AND EXISTS (SELECT 1 FROM accounts WHERE id=state.account_id AND enabled=1)`,
		claimed, started, claimed, st.AccountID, st.TrackingSince, st.LastSlot)
	if err != nil {
		return time.Time{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return time.Time{}, err
	}
	if err := insertRun(tx, Run{AccountID: st.AccountID, Slot: claimed, StartedAt: started, Error: RunInProgress}); err != nil {
		return time.Time{}, err
	}
	return start, tx.Commit()
}

// FinishRequest commits the outcome and its history together, even if the
// account was paused or resumed during inference. Never replace tracking_since.
func (s *Store) FinishRequest(r Run, finishedAt string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE state SET
slot_ok=CASE WHEN running_slot='' THEN slot_ok ELSE ? END,
slot_error=CASE WHEN running_slot='' THEN slot_error ELSE ? END,
last_success_slot=CASE WHEN ? AND running_slot<>'' THEN running_slot ELSE last_success_slot END,
running_started_at='',running_slot='',last_run_at=?,last_ok=?,last_error=?
WHERE account_id=? AND running_started_at=? AND running_slot=?`,
		b2i(r.OK), r.Error, b2i(r.OK), finishedAt, b2i(r.OK), r.Error, r.AccountID, r.StartedAt, r.Slot)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errors.New("request claim no longer current")
	}
	res, err = tx.Exec(`UPDATE runs SET duration_ms=?,ok=?,error=?,tokens=?
WHERE account_id=? AND slot=? AND started_at=? AND error=?`,
		r.DurationMS, b2i(r.OK), r.Error, r.Tokens, r.AccountID, r.Slot, r.StartedAt, RunInProgress)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		// Pre-upgrade claims did not have a history row until completion.
		if err := insertRun(tx, r); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) InterruptRequest(st State) error {
	return s.FinishRequest(Run{AccountID: st.AccountID, Slot: st.RunningSlot, StartedAt: st.RunningStarted, Error: RunInterrupted}, st.RunningStarted)
}

// RecoverRequests runs under the daemon lock and also covers paused accounts.
func (s *Store) RecoverRequests() error {
	states, err := s.ListStates()
	if err != nil {
		return err
	}
	for _, st := range states {
		if st.Running() {
			if err := s.InterruptRequest(st); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---- runs ----

type Run struct {
	ID         int64
	AccountID  string
	Slot       string
	Manual     bool
	StartedAt  string
	DurationMS int64
	OK         bool
	Error      string
	Tokens     string
	Reply      string
	Tail       string
}

const maxRunsPerAccount = 200

func (s *Store) AddRun(r Run) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertRun(tx, r); err != nil {
		return err
	}
	return tx.Commit()
}

func insertRun(tx *sql.Tx, r Run) error {
	if _, err := tx.Exec(`INSERT INTO runs(account_id,slot,manual,started_at,duration_ms,ok,error,tokens,reply,tail)
VALUES(?,?,?,?,?,?,?,?,?,?)`, r.AccountID, r.Slot, b2i(r.Manual), r.StartedAt, r.DurationMS, b2i(r.OK),
		r.Error, r.Tokens, r.Reply, r.Tail); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM runs WHERE account_id=? AND id NOT IN
(SELECT id FROM runs WHERE account_id=? ORDER BY id DESC LIMIT ?)`, r.AccountID, r.AccountID, maxRunsPerAccount); err != nil {
		return err
	}
	return nil
}

// ListRuns returns the newest runs first; accountID "" means all accounts.
func (s *Store) ListRuns(accountID string, limit int) ([]Run, error) {
	q := "SELECT id,account_id,slot,manual,started_at,duration_ms,ok,error,tokens,reply,tail FROM runs"
	var args []any
	if accountID != "" {
		q += " WHERE account_id=?"
		args = append(args, accountID)
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		var manual, ok int
		if err := rows.Scan(&r.ID, &r.AccountID, &r.Slot, &manual, &r.StartedAt, &r.DurationMS, &ok,
			&r.Error, &r.Tokens, &r.Reply, &r.Tail); err != nil {
			return nil, err
		}
		r.Manual, r.OK = manual != 0, ok != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
