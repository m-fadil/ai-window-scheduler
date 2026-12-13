package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"

	"awsched/internal/engine"
	"awsched/internal/provider"
	"awsched/internal/store"
)

func (c cli) accountList() error {
	path := dbPath(c.dataDir)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	st, err := store.Open(path, true)
	if err != nil {
		return err
	}
	defer st.Close()
	accounts, err := st.ListAccounts()
	if err != nil {
		return err
	}
	for _, a := range accounts {
		if _, err := fmt.Fprintln(c.out, a.ID); err != nil {
			return err
		}
	}
	return nil
}

func (c cli) accountAdd(args []string) error {
	id, err := accountID(args)
	if err != nil {
		return err
	}
	f := c.flags("account add")
	name := f.String("provider", "", "account provider")
	path := f.String("credentials", "", "read credential JSON from FILE or - for stdin")
	restart := f.Bool("restart-pending", false, "replace credentials for a matching pending account")
	var edits accountEdits
	edits.flags(f, false)
	if err := parseFlags(f, args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError("expected only flags after account ID")
	}
	if *name == "" || *path == "" {
		return usageError("--provider and --credentials are required")
	}
	spec, ok := provider.Get(*name)
	if !ok {
		return usageError("--provider must be codex, claude or custom")
	}
	a := store.Account{ID: id, Provider: spec.Name, Model: spec.DefaultModel}
	if err := edits.apply(f, &a); err != nil {
		return err
	}

	creds, err := c.readAccountCredentials(*path, spec.Name)
	if err != nil {
		return err
	}
	digest := creds.Digest()
	err = c.withAccount(id, false, func(st *store.Store, files *provider.LockedAccountCredentials) error {
		if spec.Name == "codex" && !edits.hasEffort {
			settings, err := st.LoadSettings(defaults())
			if err != nil {
				return err
			}
			if !engine.ValidCodexEffort(settings.Effort) {
				return errors.New("invalid default effort; set --effort explicitly or correct the scheduler settings")
			}
			a.Effort = settings.Effort
		}
		switch err := st.BeginOnboarding(a, digest, edits.hasModel, edits.hasEffort, *restart); {
		case errors.Is(err, store.ErrAccountExists):
			return fmt.Errorf("already registered; to change credentials use awsched account credentials replace %s --credentials FILE", id)
		case errors.Is(err, store.ErrNotFound):
			return errors.New("--restart-pending requires an existing pending account; omit it to add a new account")
		case errors.Is(err, store.ErrOnboardingMismatch):
			return errors.New("pending with different inputs; use the original provider and omit --label, --model and --effort or use their original values; use the exact original credentials or supply new credentials with --restart-pending")
		case err != nil:
			return err
		}
		if err := files.Write(creds); err != nil {
			return fmt.Errorf("pending: cannot store credentials: %w; fix the issue and retry the same add command", err)
		}
		if err := st.FinishOnboarding(id); err != nil {
			return fmt.Errorf("cannot activate after storing credentials: %w; retry the same add command", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(c.out, "Account %s added and enabled.\n", id)
	return err
}

func (c cli) accountReplace(args []string) error {
	id, err := accountID(args)
	if err != nil {
		return err
	}
	f := c.flags("account credentials replace")
	path := f.String("credentials", "", "read credential JSON from FILE or - for stdin")
	if err := parseFlags(f, args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError("expected only flags after account ID")
	}
	if *path == "" {
		return usageError("--credentials is required")
	}
	// Read and validate potentially interactive input before taking the
	// credential lock, which the scheduler also needs to refresh OAuth.
	st, err := store.Open(dbPath(c.dataDir), true)
	if err != nil {
		return err
	}
	a, err := registeredAccount(st, id)
	st.Close()
	if err != nil {
		return fmt.Errorf("account %q: %w", id, err)
	}
	if _, ok := provider.Get(a.Provider); !ok {
		return fmt.Errorf("account %q: provider is no longer supported; disable this account and add a new one with a supported provider", id)
	}
	creds, err := c.readAccountCredentials(*path, a.Provider)
	if err != nil {
		return err
	}
	err = c.withAccount(id, false, func(st *store.Store, files *provider.LockedAccountCredentials) error {
		current, err := registeredAccount(st, id)
		if err != nil {
			return err
		}
		if current.Provider != a.Provider {
			return errors.New("provider changed while reading credentials; retry with credentials for the current provider")
		}
		return files.Write(creds)
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(c.out, "Credentials replaced for account %s.\n", id)
	return err
}

func (c cli) accountEnable(args []string, enabled bool) error {
	id, err := accountID(args)
	if err != nil {
		return err
	}
	status := "disabled"
	command := "account disable"
	if enabled {
		status = "enabled"
		command = "account enable"
	}
	f := c.flags(command)
	if err := parseFlags(f, args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError("expected exactly one account ID")
	}
	err = c.withAccount(id, false, func(st *store.Store, files *provider.LockedAccountCredentials) error {
		a, err := registeredAccount(st, id)
		if err != nil {
			return err
		}
		if enabled {
			if _, ok := provider.Get(a.Provider); !ok {
				return errors.New("provider is no longer supported; add a new account with a supported provider")
			}
			if err := files.Check(a.Provider); err != nil {
				return fmt.Errorf("cannot enable: %w", err)
			}
		}
		if a.Enabled == enabled {
			return nil
		}
		return st.SetAccountEnabled(id, enabled, time.Now)
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(c.out, "Account %s %s.\n", id, status)
	return err
}

func (c cli) accountSet(args []string) error {
	id, err := accountID(args)
	if err != nil {
		return err
	}
	f := c.flags("account set")
	var edits accountEdits
	edits.flags(f, true)
	if err := parseFlags(f, args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError("expected only flags after account ID")
	}
	if f.NFlag() == 0 {
		return usageError("specify --label, --model, --effort or --prompt")
	}
	err = c.withAccount(id, false, func(st *store.Store, _ *provider.LockedAccountCredentials) error {
		a, err := registeredAccount(st, id)
		if err != nil {
			return err
		}
		if err := edits.apply(f, &a); err != nil {
			return err
		}
		return st.UpdateAccountSettings(a)
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(c.out, "Settings updated for account %s.\n", id)
	return err
}

type accountEdits struct {
	model, effort, prompt, label string
	hasModel, hasEffort          bool
}

func (o *accountEdits) flags(f *flag.FlagSet, allowPrompt bool) {
	f.StringVar(&o.label, "label", "", "display label for status (empty to clear)")
	f.StringVar(&o.model, "model", "", "model for Codex or Claude")
	f.StringVar(&o.effort, "effort", "", "reasoning effort for Codex")
	if allowPrompt {
		f.StringVar(&o.prompt, "prompt", "", "override the global prompt (empty to inherit)")
	}
}

func (o *accountEdits) apply(f *flag.FlagSet, a *store.Account) error {
	var hasPrompt, hasLabel bool
	f.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "model":
			o.hasModel = true
		case "effort":
			o.hasEffort = true
		case "prompt":
			hasPrompt = true
		case "label":
			hasLabel = true
		}
	})
	if hasLabel {
		if strings.ContainsFunc(o.label, unicode.IsControl) {
			return usageError("--label must be a single line without control characters")
		}
		a.Label = strings.TrimSpace(o.label)
	}
	if o.hasModel {
		switch a.Provider {
		case "custom":
			return usageError("set the custom model in the credentials JSON instead of --model")
		case "codex", "claude":
		default:
			return usageError("--model is only supported for Codex and Claude")
		}
		if o.model == "" || strings.ContainsFunc(o.model, unicode.IsSpace) {
			return usageError("--model must be non-empty and contain no whitespace")
		}
		a.Model = o.model
	}
	if o.hasEffort {
		if a.Provider != "codex" {
			return usageError("--effort is only supported for Codex")
		}
		if !engine.ValidCodexEffort(o.effort) {
			return usageError("--effort must be off, none, minimal, low, medium, high or xhigh")
		}
		a.Effort = o.effort
	}
	if hasPrompt {
		if o.prompt != "" && strings.TrimSpace(o.prompt) == "" {
			return usageError("--prompt cannot be whitespace only; use --prompt='' to inherit the global prompt")
		}
		a.Prompt = o.prompt
	}
	return nil
}

func (c cli) accountDelete(args []string) error {
	id, err := accountID(args)
	if err != nil {
		return err
	}
	f := c.flags("account delete")
	yes := f.Bool("yes", false, "confirm permanent deletion")
	if err := parseFlags(f, args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 || !*yes {
		return usageError("stop the scheduler and specify --yes to permanently delete this account, credentials and history")
	}
	err = c.withAccount(id, true, func(st *store.Store, files *provider.LockedAccountCredentials) error {
		a, err := st.GetAccount(id)
		if err != nil {
			return err
		}
		// Fail closed if removal stops between the file and SQLite commits.
		if a.Enabled {
			if err := st.SetAccountEnabled(id, false, time.Now); err != nil {
				return err
			}
		}
		if err := files.Remove(a.Provider); err != nil {
			return err
		}
		return st.DeleteAccount(id)
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(c.out, "Deleted account %s, credentials and history.\n", id)
	return err
}

func accountID(args []string) (string, error) {
	if len(args) == 0 || !store.ValidID(args[0]) {
		return "", usageError("first argument must be an account ID (1–64 lowercase letters, digits, '-' or '_', starting with a letter or digit)")
	}
	return args[0], nil
}

func (c cli) readAccountCredentials(path, name string) (provider.OperationalCredentials, error) {
	input := c.in
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return provider.OperationalCredentials{}, fmt.Errorf("open credentials file: %w", err)
		}
		defer f.Close()
		input = f
	}
	return provider.ReadOperationalCredentials(name, input)
}

func (c cli) withAccount(id string, exclusive bool, fn func(*store.Store, *provider.LockedAccountCredentials) error) error {
	volume, err := c.lockForWrite(exclusive)
	if err != nil {
		return err
	}
	defer volume.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// Acquire the account lock before opening SQLite so even first-run schema
	// creation is serialized for concurrent operations on the same account.
	err = provider.WithAccountCredentials(ctx, c.dataDir, id, func(files *provider.LockedAccountCredentials) error {
		st, err := c.openWrite()
		if err != nil {
			return err
		}
		defer st.Close()
		return fn(st, files)
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("account %q or credential store is busy; retry after the running refresh or account operation finishes: %w", id, err)
	}
	if err != nil {
		return fmt.Errorf("account %q: %w", id, err)
	}
	return nil
}

func registeredAccount(st *store.Store, id string) (store.Account, error) {
	a, err := st.GetAccount(id)
	if errors.Is(err, store.ErrNotFound) {
		return a, errors.New("not registered; use awsched account add")
	}
	if err != nil {
		return a, errors.New("cannot read account; run awsched doctor")
	}
	pending, err := st.AccountPending(id)
	if err != nil {
		return a, errors.New("cannot read onboarding state; run awsched doctor")
	}
	if pending {
		return a, errors.New("pending; retry the original awsched account add command or use --restart-pending with new credentials")
	}
	return a, nil
}
