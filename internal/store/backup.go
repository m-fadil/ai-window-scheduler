package store

import (
	"database/sql"
	"errors"
	"net/url"
)

// Snapshot connections never run schema migrations. Only the private working
// copy is writable; SQLite can rebuild its WAL index without touching live data.
func snapshotStore(path, options string) (*Store, error) {
	u := url.URL{Scheme: "file", Path: path, RawQuery: options + "&_pragma=trusted_schema(OFF)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.QuickCheck(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// CompactBackup recovers the private copy of a stopped database and its WAL
// into a standalone database, omitting deleted data from free pages.
func CompactBackup(work, dest string) error {
	s, err := snapshotStore(work, "mode=rw")
	if err != nil {
		return err
	}
	defer s.Close()
	if _, err := s.db.Exec("VACUUM INTO ?", dest); err != nil {
		return errors.New("cannot create standalone SQLite backup")
	}
	return nil
}

// OpenBackup validates a standalone scheduler snapshot without creating any
// sidecars. The caller must close it before publishing the snapshot.
func OpenBackup(path string) (*Store, error) {
	s, err := snapshotStore(path, "mode=ro&immutable=1")
	if err != nil {
		return nil, err
	}
	for _, q := range []string{
		"SELECT " + accountCols + " FROM accounts LIMIT 0",
		"SELECT " + stateCols + " FROM state LIMIT 0",
		"SELECT key,value FROM settings LIMIT 0",
		"SELECT id,account_id,slot,manual,started_at,duration_ms,ok,error,tokens,reply,tail FROM runs LIMIT 0",
	} {
		if _, err := s.db.Exec(q); err != nil {
			s.Close()
			return nil, errors.New("incompatible scheduler database in backup")
		}
	}
	if err := s.detectAccountSchema(); err != nil {
		s.Close()
		return nil, err
	}
	var broken bool
	if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&broken); err != nil || broken {
		s.Close()
		return nil, errors.New("SQLite foreign key check failed")
	}
	return s, nil
}
