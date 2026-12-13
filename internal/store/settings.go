package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
)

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

// SettingsPatch replaces only fields with non-nil values.
type SettingsPatch struct {
	Times       *string
	TZ          *string
	CatchUp     *int
	Timeout     *int
	Concurrency *int
	Jitter      *int
	Prompt      *string
	Effort      *string
	Webhook     *string
}

const activeSettingsKey = "scheduler_active_snapshot"

var settingsKeys = [...]string{"times", "tz", "catch_up", "timeout", "concurrency", "jitter", "prompt", "effort", "webhook"}

func settingsValues(s Settings) [len(settingsKeys)]string {
	return [...]string{s.Times, s.TZ, strconv.Itoa(s.CatchUp), strconv.Itoa(s.Timeout), strconv.Itoa(s.Concurrency), strconv.Itoa(s.Jitter), s.Prompt, s.Effort, s.Webhook}
}

func replaceSetting[T any](dst, value *T) bool {
	if value == nil {
		return false
	}
	*dst = *value
	return true
}

func (p SettingsPatch) apply(s *Settings) [len(settingsKeys)]bool {
	return [...]bool{
		replaceSetting(&s.Times, p.Times),
		replaceSetting(&s.TZ, p.TZ),
		replaceSetting(&s.CatchUp, p.CatchUp),
		replaceSetting(&s.Timeout, p.Timeout),
		replaceSetting(&s.Concurrency, p.Concurrency),
		replaceSetting(&s.Jitter, p.Jitter),
		replaceSetting(&s.Prompt, p.Prompt),
		replaceSetting(&s.Effort, p.Effort),
		replaceSetting(&s.Webhook, p.Webhook),
	}
}

type settingsReader interface {
	Query(string, ...any) (*sql.Rows, error)
}

func readSettings(db settingsReader, s Settings, active *ActiveSettings, replaced *[len(settingsKeys)]bool) (Settings, [len(settingsKeys)]bool, error) {
	var present [len(settingsKeys)]bool
	var foundActive bool
	rows, err := db.Query("SELECT key, value FROM settings")
	if err != nil {
		return Settings{}, present, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return Settings{}, present, err
		}
		if i := slices.Index(settingsKeys[:], key); i >= 0 {
			if replaced != nil && replaced[i] {
				continue
			}
			present[i] = true
		}
		var numeric *int
		switch key {
		case "times":
			s.Times = value
		case "tz":
			s.TZ = value
		case "catch_up":
			numeric = &s.CatchUp
		case "timeout":
			numeric = &s.Timeout
		case "concurrency":
			numeric = &s.Concurrency
		case "jitter":
			numeric = &s.Jitter
		case "prompt":
			s.Prompt = value
		case "effort":
			s.Effort = value
		case "webhook":
			s.Webhook = value
		case activeSettingsKey:
			if active != nil {
				if err := json.Unmarshal([]byte(value), active); err != nil {
					return Settings{}, present, fmt.Errorf("invalid active settings snapshot")
				}
				if active.Webhook != "" {
					active.WebhookFingerprint = fingerprint(active.Webhook)
					active.Webhook = ""
				}
				foundActive = true
			}
		}
		if numeric != nil {
			n, err := strconv.Atoi(value)
			if err != nil {
				return Settings{}, present, fmt.Errorf("invalid integer for stored setting %s", key)
			}
			*numeric = n
		}
	}
	if err := rows.Err(); err != nil {
		return Settings{}, present, err
	}
	if active != nil && !foundActive {
		return Settings{}, present, fmt.Errorf("active settings snapshot is missing")
	}
	return s, present, nil
}

const upsertSetting = "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value"

// LoadSettings returns stored settings, using defaults for missing keys.
func (s *Store) LoadSettings(defaults Settings) (Settings, error) {
	v, _, err := readSettings(s.db, defaults, nil, nil)
	return v, err
}

// SeedSettings validates the merged settings before seeding missing keys in the
// same transaction. The validator must not call back into the store.
func (s *Store) SeedSettings(defaults Settings, validate func(Settings) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	v, present, err := readSettings(tx, defaults, nil, nil)
	if err != nil {
		return err
	}
	if err := validate(v); err != nil {
		return err
	}
	for i := range present {
		present[i] = !present[i]
	}
	if err := writeSettings(tx, v, &present); err != nil {
		return err
	}
	return tx.Commit()
}

func writeSettings(tx *sql.Tx, v Settings, selected *[len(settingsKeys)]bool) error {
	values := settingsValues(v)
	for i, key := range settingsKeys {
		if selected != nil && !selected[i] {
			continue
		}
		if _, err := tx.Exec(upsertSetting, key, values[i]); err != nil {
			return err
		}
	}
	return nil
}

// SaveSettings stores every field.
func (s *Store) SaveSettings(v Settings) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := writeSettings(tx, v, nil); err != nil {
		return err
	}
	return tx.Commit()
}

// PatchSettings validates the merged settings and commits only the explicitly
// replaced fields in a single immediate transaction. The validator must not
// call back into the store.
func (s *Store) PatchSettings(defaults Settings, patch SettingsPatch, validate func(Settings) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	replaced := patch.apply(&defaults)
	v, _, err := readSettings(tx, defaults, nil, &replaced)
	if err != nil {
		return err
	}
	if err := validate(v); err != nil {
		return err
	}
	if err := writeSettings(tx, v, &replaced); err != nil {
		return err
	}
	return tx.Commit()
}

// ActiveSettings stores only a fingerprint for the webhook. A changed or
// cleared secret must not leave a second copy in the daemon snapshot.
type ActiveSettings struct {
	Settings
	WebhookFingerprint string `json:"webhook_fingerprint,omitempty"`
}

func fingerprint(value string) string {
	if value == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

func (a ActiveSettings) Matches(v Settings) bool {
	webhook := v.Webhook
	v.Webhook = ""
	return v == a.Settings && a.WebhookFingerprint == fingerprint(webhook)
}

// SaveActiveSettings publishes a snapshot; it does not indicate daemon liveness.
func (s *Store) SaveActiveSettings(v Settings) error {
	snapshot := ActiveSettings{Settings: v, WebhookFingerprint: fingerprint(v.Webhook)}
	snapshot.Webhook = ""
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(upsertSetting, activeSettingsKey, string(data))
	return err
}

// LoadSettingsWithActive reads both settings from a single SQLite snapshot.
// The caller must establish that a daemon is active and prevent republishing
// the active settings until this read completes.
func (s *Store) LoadSettingsWithActive(defaults Settings) (stored Settings, active ActiveSettings, err error) {
	stored, _, err = readSettings(s.db, defaults, &active, nil)
	return stored, active, err
}
