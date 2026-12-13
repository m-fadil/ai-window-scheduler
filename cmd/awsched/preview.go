package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"awsched/internal/schedule"
	"awsched/internal/store"
)

// readSettingsView leaves an uninitialized data directory untouched.
func (c cli) readSettingsView() (settingsView, error) {
	path := dbPath(c.dataDir)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return settingsView{Stored: defaults()}, nil
	} else if err != nil {
		return settingsView{}, err
	}
	st, err := store.Open(path, true)
	if err != nil {
		return settingsView{}, err
	}
	defer st.Close()
	var view settingsView
	err = c.withSettingsView(st, func(v settingsView) error {
		view = v
		return nil
	})
	return view, err
}

func (c cli) schedulePreview(args []string) error {
	fs := c.flags("schedule preview")
	count := fs.Int("count", 5, "number of upcoming slots (1–100)")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return usageError("schedule preview takes no positional arguments")
	}
	if *count < 1 || *count > 100 {
		return usageError("--count must be between 1 and 100")
	}
	view, err := c.readSettingsView()
	if err != nil {
		return err
	}
	settings := view.Stored
	if view.Active != nil {
		settings = *view.Active
	}
	cfg, err := validateSettings(settings)
	if err != nil {
		return err
	}
	cursor := time.Now()
	var slots []time.Time
	if *asJSON {
		slots = make([]time.Time, *count)
	} else if _, err := fmt.Fprintf(c.out, "Upcoming slots (%s):\n", cfg.TZ); err != nil {
		return err
	}
	for i := range *count {
		cursor = schedule.Next(cursor, cfg.Loc, cfg.Clock)
		if *asJSON {
			slots[i] = cursor
		} else if _, err := fmt.Fprintln(c.out, cursor.Format(time.RFC3339)); err != nil {
			return err
		}
	}
	if *asJSON {
		return json.NewEncoder(c.out).Encode(struct {
			TZ    string      `json:"tz"`
			Slots []time.Time `json:"slots"`
		}{cfg.TZ, slots})
	}
	return nil
}
