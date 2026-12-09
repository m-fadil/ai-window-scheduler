// Package store persists accounts, per-account slot state and run history in
// SQLite. Commits are synchronous=FULL so a slot claim survives a crash: the
// scheduler records the claim before it starts the CLI (at-most-once).
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	_ "modernc.org/sqlite"
)

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ValidID reports whether s is a legal account id (also its directory name).
func ValidID(s string) bool { return idPattern.MatchString(s) }

var ErrNotFound = errors.New("not found")

type Store struct{ db *sql.DB }

// Open opens (creating if needed) the database at path.
func Open(path string, readOnly bool) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	if readOnly {
		dsn += "&mode=ro"
	} else {
		dsn += "&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if !readOnly {
		if err := s.migrate(); err != nil {
			db.Close()
			return nil, err
		}
	}
	if _, err := db.Exec("SELECT 1 FROM accounts LIMIT 1"); err != nil {
		db.Close()
		return nil, fmt.Errorf("scheduler database unusable: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS accounts (
  id TEXT PRIMARY KEY,
  provider TEXT NOT NULL,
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
	return err
}

// ---- settings ----

// Settings are global scheduler settings.
type Settings struct {
	Times       string // "HH:MM,HH:MM"
	TZ          string
	CatchUp     int // seconds
	Timeout     int // seconds
	Concurrency int
	Jitter      int    // max seconds of random start stagger per account
	Prompt      string // default prompt
	Effort      string // default effort
	Webhook     string // optional failure notification URL
}

func (s *Store) setting(key string) (string, bool, error) {
	var v string
	err := s.db.QueryRow("SELECT value FROM settings WHERE key=?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

// LoadSettings returns stored settings, using defaults for missing keys. With
// persist, missing keys are written so later default changes do not alter an
// existing install; a read-only caller passes false.
func (s *Store) LoadSettings(defaults Settings, persist bool) (Settings, error) {
	fields := []struct{ key, def string }{
		{"times", defaults.Times},
		{"tz", defaults.TZ},
		{"catch_up", strconv.Itoa(defaults.CatchUp)},
		{"timeout", strconv.Itoa(defaults.Timeout)},
		{"concurrency", strconv.Itoa(defaults.Concurrency)},
		{"jitter", strconv.Itoa(defaults.Jitter)},
		{"prompt", defaults.Prompt},
		{"effort", defaults.Effort},
		{"webhook", defaults.Webhook},
	}
	values := map[string]string{}
	for _, f := range fields {
		v, ok, err := s.setting(f.key)
		if err != nil {
			return Settings{}, err
		}
		if !ok {
			v = f.def
			if persist {
				if _, err := s.db.Exec("INSERT INTO settings(key,value) VALUES(?,?)", f.key, v); err != nil {
					return Settings{}, err
				}
			}
		}
		values[f.key] = v
	}
	atoi := func(k string) int { n, _ := strconv.Atoi(values[k]); return n }
	return Settings{
		Times: values["times"], TZ: values["tz"], CatchUp: atoi("catch_up"),
		Timeout: atoi("timeout"), Concurrency: atoi("concurrency"), Jitter: atoi("jitter"),
		Prompt: values["prompt"], Effort: values["effort"], Webhook: values["webhook"],
	}, nil
}

// SaveSettings stores every field.
func (s *Store) SaveSettings(v Settings) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, val := range map[string]string{
		"times": v.Times, "tz": v.TZ, "catch_up": strconv.Itoa(v.CatchUp),
		"timeout": strconv.Itoa(v.Timeout), "concurrency": strconv.Itoa(v.Concurrency),
		"jitter": strconv.Itoa(v.Jitter), "prompt": v.Prompt, "effort": v.Effort,
		"webhook": v.Webhook,
	} {
		if _, err := tx.Exec("INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", k, val); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SecretGet / SecretSet keep small internal values (cookie signing key).
func (s *Store) SecretGet(name string) (string, bool, error) { return s.setting("secret:" + name) }

func (s *Store) SecretSet(name, value string) error {
	_, err := s.db.Exec("INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", "secret:"+name, value)
	return err
}

// ---- accounts ----

type Account struct {
	ID        string
	Provider  string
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
	if err := row.Scan(&a.ID, &a.Provider, &a.Model, &a.Effort, &a.Prompt, &enabled, &created); err != nil {
		return a, err
	}
	a.Enabled = enabled != 0
	a.CreatedAt, _ = time.Parse(time.RFC3339, created)
	return a, nil
}

const accountCols = "id,provider,model,effort,prompt,enabled,created_at"

func (s *Store) ListAccounts() ([]Account, error) {
	rows, err := s.db.Query("SELECT " + accountCols + " FROM accounts ORDER BY id")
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
	a, err := scanAccount(s.db.QueryRow("SELECT "+accountCols+" FROM accounts WHERE id=?", id))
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
	if _, err := tx.Exec("INSERT INTO accounts("+accountCols+") VALUES(?,?,?,?,?,?,?)",
		a.ID, a.Provider, a.Model, a.Effort, a.Prompt, b2i(a.Enabled), time.Now().UTC().Format(time.RFC3339)); err != nil {
		return fmt.Errorf("create account: %w", err)
	}
	if _, err := tx.Exec("INSERT INTO state(account_id) VALUES(?)", a.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) UpdateAccount(a Account) error {
	res, err := s.db.Exec("UPDATE accounts SET model=?, effort=?, prompt=?, enabled=? WHERE id=?",
		a.Model, a.Effort, a.Prompt, b2i(a.Enabled), a.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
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
	if _, err := tx.Exec(`INSERT INTO runs(account_id,slot,manual,started_at,duration_ms,ok,error,tokens,reply,tail)
VALUES(?,?,?,?,?,?,?,?,?,?)`, r.AccountID, r.Slot, b2i(r.Manual), r.StartedAt, r.DurationMS, b2i(r.OK),
		r.Error, r.Tokens, r.Reply, r.Tail); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM runs WHERE account_id=? AND id NOT IN
(SELECT id FROM runs WHERE account_id=? ORDER BY id DESC LIMIT ?)`, r.AccountID, r.AccountID, maxRunsPerAccount); err != nil {
		return err
	}
	return tx.Commit()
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
