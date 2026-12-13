package store

import (
	"context"
	"database/sql"
)

// AccountStatus contains the fields needed by local diagnostics.
type AccountStatus struct {
	Account Account
	State   State
	Pending bool
}

// InspectAccounts reads account, onboarding, and slot state in one SQLite
// snapshot. An empty ID selects all accounts, including disabled accounts.
func (s *Store) InspectAccounts(id string) ([]AccountStatus, error) {
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Volumes created before the onboarding CLI have no pending table.
	var hasPending bool
	if err := tx.QueryRow(pendingTableQuery).Scan(&hasPending); err != nil {
		return nil, err
	}
	pending := "0"
	if hasPending {
		pending = "EXISTS (SELECT 1 FROM pending_accounts p WHERE p.account_id=a.id)"
	}
	query := `SELECT a.id,a.provider,a.model,a.effort,a.enabled<>0,` + s.labelColumn() + `,
COALESCE(s.schedule,''),COALESCE(s.tracking_since,''),COALESCE(s.last_slot,''),s.slot_ok,COALESCE(s.slot_error,''),
COALESCE(s.last_success_slot,''),COALESCE(s.running_started_at,''),COALESCE(s.running_slot,''),
COALESCE(s.last_run_at,''),s.last_ok,COALESCE(s.last_error,''),` + pending + `
FROM accounts a LEFT JOIN state s ON s.account_id=a.id`
	var args []any
	if id != "" {
		query += " WHERE a.id=?"
		args = append(args, id)
	}
	rows, err := tx.Query(query+" ORDER BY a.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountStatus
	for rows.Next() {
		var item AccountStatus
		a, st := &item.Account, &item.State
		var slotOK, lastOK sql.NullBool
		if err := rows.Scan(&a.ID, &a.Provider, &a.Model, &a.Effort, &a.Enabled, &a.Label,
			&st.Schedule, &st.TrackingSince, &st.LastSlot, &slotOK, &st.SlotError,
			&st.LastSuccessSlot, &st.RunningStarted, &st.RunningSlot, &st.LastRunAt,
			&lastOK, &st.LastError, &item.Pending); err != nil {
			return nil, err
		}
		st.AccountID = a.ID
		if slotOK.Valid {
			st.SlotOK = &slotOK.Bool
		}
		if lastOK.Valid {
			st.LastOK = &lastOK.Bool
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if id != "" && len(out) == 0 {
		return nil, ErrNotFound
	}
	return out, nil
}
