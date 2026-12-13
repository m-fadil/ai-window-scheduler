package store

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"errors"
	"time"
)

var (
	ErrAccountExists      = errors.New("account already exists")
	ErrOnboardingMismatch = errors.New("pending account does not match")
)

const pendingSchema = `CREATE TABLE IF NOT EXISTS pending_accounts (
  account_id TEXT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
  credential_digest BLOB NOT NULL
);`

// BeginOnboarding creates an inactive account and its pending marker in one
// transaction. An exact retry leaves the original row and its defaults intact.
// Restart only replaces the credential digest on a matching pending account.
// Callers must serialize this and FinishOnboarding with credential operations.
func (s *Store) BeginOnboarding(a Account, digest [sha256.Size]byte, explicitModel, explicitEffort, restart bool) error {
	if !ValidID(a.ID) {
		return errors.New("invalid account ID")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(pendingSchema); err != nil {
		return err
	}
	if !restart {
		res, err := tx.Exec("INSERT INTO accounts("+accountCols+",label) VALUES(?,?,?,?,?,0,?,?) ON CONFLICT(id) DO NOTHING",
			a.ID, a.Provider, a.Model, a.Effort, a.Prompt, time.Now().UTC().Format(time.RFC3339), a.Label)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 0 {
			if _, err := tx.Exec("INSERT INTO state(account_id) VALUES(?)", a.ID); err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO pending_accounts(account_id, credential_digest) VALUES(?,?)", a.ID, digest[:]); err != nil {
				return err
			}
			return tx.Commit()
		}
	}
	var name, model, effort, label string
	var original []byte
	err = tx.QueryRow(`SELECT a.provider,a.model,a.effort,a.label,p.credential_digest
FROM accounts a LEFT JOIN pending_accounts p ON a.id=p.account_id WHERE a.id=?`, a.ID).
		Scan(&name, &model, &effort, &label, &original)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if original == nil {
		return ErrAccountExists
	}
	if name != a.Provider || (explicitModel && model != a.Model) || (explicitEffort && effort != a.Effort) || (a.Label != "" && a.Label != label) {
		return ErrOnboardingMismatch
	}
	if bytes.Equal(original, digest[:]) {
		return nil
	}
	if !restart {
		return ErrOnboardingMismatch
	}
	if _, err := tx.Exec("UPDATE pending_accounts SET credential_digest=? WHERE account_id=?", digest[:], a.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// FinishOnboarding activates an account after its credentials have been stored.
func (s *Store) FinishOnboarding(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec("DELETE FROM pending_accounts WHERE account_id=?", id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec("UPDATE accounts SET enabled=1 WHERE id=?", id); err != nil {
		return err
	}
	return tx.Commit()
}

const pendingTableQuery = "SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type='table' AND name='pending_accounts')"

// AccountPending reports whether id still needs to finish onboarding.
func (s *Store) AccountPending(id string) (bool, error) {
	var exists bool
	if err := s.db.QueryRow(pendingTableQuery).Scan(&exists); err != nil || !exists {
		return false, err
	}
	var pending bool
	err := s.db.QueryRow("SELECT EXISTS (SELECT 1 FROM pending_accounts WHERE account_id=?)", id).Scan(&pending)
	return pending, err
}
