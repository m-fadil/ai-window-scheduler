package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"awsched/internal/provider"
	"awsched/internal/store"
)

func (c cli) doctor(args []string) error {
	if len(args) != 0 {
		return usageError("doctor takes no arguments")
	}
	info, err := os.Lstat(c.dataDir)
	if err != nil || !info.IsDir() {
		return errors.New("DATA_DIR missing or inaccessible; mount or create a private directory (0700) owned by the scheduler user")
	}
	failed := false
	problem := func(message string) {
		failed = true
		fmt.Fprintln(c.errOut, message)
	}
	if info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm() != 0o700 {
		problem("DATA_DIR: set ownership to the scheduler user and permissions to 0700")
	} else {
		fmt.Fprintln(c.out, "DATA_DIR: OK")
	}
	path := dbPath(c.dataDir)
	if file, err := os.Lstat(path); err != nil || !file.Mode().IsRegular() {
		return errors.New("database: state.db missing or inaccessible; check DATA_DIR and initialize with awsched serve")
	}
	st, err := store.Open(path, true)
	if err != nil {
		return errors.New("database: cannot open state.db; check permissions and schema or restore a backup")
	}
	defer st.Close()
	if err := st.QuickCheck(); err != nil {
		return errors.New("database: SQLite quick_check failed; check storage and restore a known-good backup")
	}
	fmt.Fprintln(c.out, "database: SQLite quick_check OK")
	err = c.withSettingsView(st, func(v settingsView) error {
		if _, err := validateSettings(v.Stored); err != nil {
			problem("config: invalid stored settings; check environment defaults and awsched config set --help")
		} else {
			fmt.Fprintln(c.out, "config: stored settings OK")
		}
		if v.Active == nil {
			fmt.Fprintln(c.out, "daemon: stopped (local checks only)")
		} else if _, err := validateSettings(*v.Active); err != nil {
			problem("config: invalid active settings; correct stored settings and restart the daemon")
		} else {
			fmt.Fprintln(c.out, "daemon: running; active settings OK")
		}
		return nil
	})
	if err != nil {
		problem("config: cannot read settings; check permissions and awsched config show")
	}
	accounts, err := st.ListAccounts()
	if err != nil {
		return errors.New("database: cannot read accounts; check state.db schema")
	}
	if len(accounts) == 0 {
		fmt.Fprintln(c.out, "No accounts registered; use awsched account add")
	}
	for _, a := range accounts {
		if !store.ValidID(a.ID) {
			problem("database: invalid account ID; check state.db")
			continue
		}
		pending, err := st.AccountPending(a.ID)
		spec, ok := provider.Get(a.Provider)
		switch {
		case err != nil:
			problem(a.ID + ": cannot read registration status; check state.db")
		case pending:
			problem(a.ID + ": pending; retry the original awsched account add command")
		case !ok:
			problem(a.ID + ": unknown provider; check account registration")
		default:
			if reason := provider.CredentialProblem(c.dataDir, a.ID, spec); reason != "" {
				problem(a.ID + ": " + credentialAdvice(a.ID, reason))
			} else {
				fmt.Fprintf(c.out, "%s: local credentials OK\n", a.ID)
			}
		}
	}
	if failed {
		return errors.New("local checks failed")
	}
	return nil
}

func (c cli) accountTest(args []string) error {
	id, err := accountID(args)
	if err != nil {
		return err
	}
	f := c.flags("account test")
	noRefresh := f.Bool("no-refresh", false, "skip token refresh")
	if err := parseFlags(f, args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError("expected only flags after account ID")
	}
	st, err := store.Open(dbPath(c.dataDir), true)
	if err != nil {
		return errors.New("cannot open state.db; check DATA_DIR and account registration")
	}
	defer st.Close()
	a, err := registeredAccount(st, id)
	if err != nil {
		return err
	}
	var settings store.Settings
	err = c.withSettingsView(st, func(v settingsView) error {
		settings = v.Stored
		if v.Active != nil {
			settings = *v.Active
		}
		_, err := validateSettings(settings)
		return err
	})
	if err != nil {
		return errors.New("cannot load valid scheduler settings; run awsched doctor")
	}
	prompt := a.Prompt
	if prompt == "" {
		prompt = settings.Prompt
	}
	params := provider.Params{Model: a.Model, Effort: a.Effort, Prompt: prompt, NoRefresh: *noRefresh}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(settings.Timeout)*time.Second)
	defer cancel()
	start := time.Now()
	_, tokens, err := provider.RunNative(ctx, provider.NewHTTPClient(), c.dataDir, id, a.Provider, params)
	if err != nil {
		reason := safeRunProblem(err.Error())
		if reason == "" || reason == "Request failed; see scheduler logs for details." {
			return fmt.Errorf("%s: test failed; run awsched doctor and check provider access", id)
		}
		return fmt.Errorf("%s: %s", id, reason)
	}
	if tokens == "" {
		tokens = "unknown"
	}
	_, err = fmt.Fprintf(c.out, "%s: OK tokens=%s duration=%s\n", id, tokens, time.Since(start))
	return err
}
