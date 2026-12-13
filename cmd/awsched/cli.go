package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"
)

type cli struct {
	dataDir string
	in      io.Reader
	out     io.Writer
	errOut  io.Writer
}

type usageFailure string

func (e usageFailure) Error() string { return string(e) }

func usageError(format string, args ...any) error {
	return usageFailure(fmt.Sprintf(format, args...))
}

type commandHelp struct{ name, summary, syntax, details string }

var commands = [...]commandHelp{
	{"status", "Show scheduler and account status", "[ID] [--json]", "Local diagnostics only; does not contact providers. An unhealthy account does not make the report fail."},
	{"account", "Manage provider accounts", "COMMAND", ""},
	{"account add", "Register an account and import its credentials", "ID --provider NAME --credentials FILE|- [--model MODEL] [--effort EFFORT] [--restart-pending]", "Providers: codex, claude, custom. Claude needs a Console API key. Set Codex effort to off to omit reasoning. Use --restart-pending to replace lost credentials for an unfinished registration.\n\nExamples:\n  awsched account add codex-1 --provider codex --credentials ./auth.json\n  docker compose exec -T scheduler awsched account add codex-1 --provider codex --credentials - < ./auth.json"},
	{"account set", "Change a registered account's request settings", "ID [--model MODEL] [--effort EFFORT] [--prompt TEXT]", "Model overrides are for Codex and Claude. Effort is for Codex only. Pass --prompt='' to inherit the scheduler default."},
	{"account credentials", "Manage stored credentials", "COMMAND", ""},
	{"account credentials replace", "Replace credentials for an existing account", "ID --credentials FILE|-", "Use '-' to read credentials from stdin. The registered provider and run history do not change."},
	{"account enable", "Enable a registered account", "ID", "Requires usable local credentials. Does not make a provider request."},
	{"account disable", "Pause a registered account", "ID", "Keeps credentials and history. A request already in flight may finish."},
	{"account test", "Send one real diagnostic request", "ID [--no-refresh]", "Uses the account even if disabled. May consume quota or incur charges. Does not change scheduled slots or history. --no-refresh uses existing credentials without rotating OAuth tokens."},
	{"account delete", "Permanently remove a stopped scheduler's account", "ID --yes", "Stop the daemon first. Deletes local credentials, settings and history for this ID, not provider-side access or backups."},
	{"schedule", "Inspect the schedule", "COMMAND", ""},
	{"schedule preview", "Show upcoming slots without sending requests", "[--count N] [--json]", "Shows 5 slots by default (1–100), using the active schedule or stored settings when stopped."},
	{"doctor", "Check the volume, SQLite, settings and local credentials", "", "Local checks only. Does not require a running daemon or call providers."},
	{"backup", "Back up a stopped scheduler to a new private directory", "DIR", "Stop the scheduler first. Backup includes credentials. Choose a new directory outside DATA_DIR."},
	{"restore", "Restore a backup into an empty DATA_DIR", "DIR", "Stop the scheduler first. Specify the source backup directory. Existing data is never overwritten."},
	{"config", "View or change scheduler settings", "COMMAND", ""},
	{"config show", "Show stored and active settings", "[--json]", "Sensitive settings are not printed. The active settings are absent when the scheduler is stopped."},
	{"config set", "Validate and save scheduler settings", "[OPTIONS]", "Options:\n  --times HH:MM,HH:MM   Daily slot times (default 07:59,13:00)\n  --tz ZONE             IANA time zone (default Asia/Jakarta)\n  --catch-up SECONDS    Late-start window (default 60)\n  --timeout SECONDS     Provider request timeout (default 90)\n  --concurrency N       Parallel accounts (default 6)\n  --jitter SECONDS      Maximum start stagger (default 3)\n  --prompt TEXT         Default prompt\n  --effort EFFORT       Default effort for new Codex accounts\n  --webhook-file FILE|- Read the webhook URL from a file or stdin\n  --clear-webhook       Remove the webhook\n\nRestart a running scheduler to apply changes."},
	{"history", "Show recent attempts for an account", "ID [--limit N] [--json]", "Shows the 20 latest attempts by default (limit: 1–200). Provider reply bodies are not displayed."},
	{"serve", "Run the scheduler in the foreground", "[--json] [--log-replies]", "Press Ctrl+C to stop. --json selects structured logs. --log-replies includes private response excerpts in logs; disabled by default."},
	{"healthcheck", "Check running scheduler health for automation", "", "Exit 0 if healthy and 1 if unhealthy. Does not contact providers."},
}

// version may be set at build time; local VCS builds can report their revision.
var version string

func binaryVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if info.Main.Version != "" && info.Main.Version != "(devel)" {
			return info.Main.Version
		}
		var revision, modified string
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				revision = s.Value
			case "vcs.modified":
				modified = s.Value
			}
		}
		if revision != "" {
			if modified == "true" {
				revision += "-dirty"
			}
			return revision
		}
	}
	return "dev"
}

func (c cli) help(w io.Writer, cmd string) {
	prefix := ""
	if cmd == "" {
		fmt.Fprintln(w, "awsched schedules one lightweight request per account per slot.\n\nUsage: awsched COMMAND [OPTIONS]\n\nCommands:")
	} else {
		for _, d := range commands {
			if d.name != cmd {
				continue
			}
			fmt.Fprintf(w, "%s\n\nUsage: awsched %s", d.summary, d.name)
			if d.syntax != "" {
				fmt.Fprintf(w, " %s", d.syntax)
			}
			fmt.Fprintln(w)
			if d.details != "" {
				fmt.Fprintf(w, "\n%s\n", d.details)
			}
			if d.syntax != "COMMAND" {
				return
			}
			fmt.Fprintln(w, "\nCommands:")
			prefix = cmd + " "
			break
		}
	}
	for _, d := range commands {
		if name, ok := strings.CutPrefix(d.name, prefix); ok && !strings.ContainsRune(name, ' ') {
			fmt.Fprintf(w, "  %-13s %s\n", name, d.summary)
		}
	}
	if cmd == "" {
		fmt.Fprintln(w, "  --version     Print the version")
		fmt.Fprintln(w, "\nUse awsched COMMAND --help for examples. DATA_DIR selects the data directory (default /data).")
	}
}

func (c cli) flags(name string) *flag.FlagSet {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	return f
}

func parseFlags(f *flag.FlagSet, args []string) error {
	err := f.Parse(args)
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return err
	}
	return usageError("%v", err)
}

func resolveCommand(args []string) (commandHelp, []string, bool) {
	for i := len(commands) - 1; i >= 0; i-- {
		d := commands[i]
		rest := args
		matches := true
		for word := range strings.SplitSeq(d.name, " ") {
			if len(rest) == 0 || rest[0] != word {
				matches = false
				break
			}
			rest = rest[1:]
		}
		if matches {
			return d, rest, true
		}
	}
	return commandHelp{}, args, false
}

func helpOnly(args []string) bool {
	if len(args) != 1 {
		return false
	}
	switch args[0] {
	case "--help", "-help", "-h":
		return true
	}
	return false
}

func (c cli) commandLock(command string) (*os.File, error) {
	switch command {
	case "backup", "restore", "serve", "config set", "account add", "account set", "account enable", "account disable", "account delete":
		return nil, nil // Writers lock only after parsing and validating inputs.
	}
	lock, err := c.lockDataDir(false)
	if errors.Is(err, os.ErrNotExist) {
		// Read-only commands on an uninitialized volume must not create it.
		return nil, nil
	}
	return lock, err
}

func (c cli) run(args []string) int {
	if len(args) == 0 || helpOnly(args) {
		c.help(c.out, "")
		return 0
	}
	if len(args) == 1 && args[0] == "--version" {
		fmt.Fprintln(c.out, "awsched", binaryVersion())
		return 0
	}
	help := args[0] == "help"
	if help {
		args = args[1:]
		if len(args) == 0 {
			c.help(c.out, "")
			return 0
		}
	}
	cmd, rest, ok := resolveCommand(args)
	if !ok {
		fmt.Fprintf(c.errOut, "awsched: unknown command %q; see awsched --help\n", args[0])
		return 2
	}
	if (help && len(rest) == 0) || (!help && (helpOnly(rest) || (cmd.syntax == "COMMAND" && len(rest) == 0))) {
		c.help(c.out, cmd.name)
		return 0
	}
	var err error
	if help || cmd.syntax == "COMMAND" || (cmd.syntax == "" && len(rest) != 0) {
		err = usageError("unexpected argument %q", rest[0])
	} else {
		lock, lockErr := c.commandLock(cmd.name)
		if lockErr != nil {
			fmt.Fprintf(c.errOut, "awsched %s: %v\n", cmd.name, lockErr)
			return 1
		}
		if lock != nil {
			defer lock.Close()
		}
		switch cmd.name {
		case "status":
			err = c.status(rest)
		case "account add":
			err = c.accountAdd(rest)
		case "account set":
			err = c.accountSet(rest)
		case "account credentials replace":
			err = c.accountReplace(rest)
		case "account enable":
			err = c.accountEnable(rest, true)
		case "account disable":
			err = c.accountEnable(rest, false)
		case "account test":
			err = c.accountTest(rest)
		case "account delete":
			err = c.accountDelete(rest)
		case "doctor":
			err = c.doctor(rest)
		case "schedule preview":
			err = c.schedulePreview(rest)
		case "backup":
			err = c.backup(rest)
		case "restore":
			err = c.restore(rest)
		case "config show":
			err = c.configShow(rest)
		case "config set":
			err = c.configSet(rest)
		case "history":
			err = c.history(rest)
		case "serve":
			f := c.flags("serve")
			asJSON := f.Bool("json", false, "structured logging")
			logReplies := f.Bool("log-replies", false, "log reply excerpts")
			if err = parseFlags(f, rest); err == nil {
				if f.NArg() != 0 {
					err = usageError("serve takes no positional arguments")
				} else {
					return c.serve(*asJSON, *logReplies)
				}
			}
		case "healthcheck":
			return c.healthcheck()
		}
	}
	if err == nil {
		return 0
	}
	if errors.Is(err, flag.ErrHelp) {
		c.help(c.out, cmd.name)
		return 0
	}
	fmt.Fprintf(c.errOut, "awsched %s: %v\n", cmd.name, err)
	var badUsage usageFailure
	if errors.As(err, &badUsage) {
		fmt.Fprintf(c.errOut, "See awsched %s --help.\n", cmd.name)
		return 2
	}
	return 1
}
