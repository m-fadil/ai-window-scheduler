package store

import "errors"

// QuickCheck checks SQLite integrity without exposing database contents.
func (s *Store) QuickCheck() error {
	var result string
	if err := s.db.QueryRow("PRAGMA quick_check(1)").Scan(&result); err != nil || result != "ok" {
		return errors.New("SQLite quick_check failed")
	}
	return nil
}
