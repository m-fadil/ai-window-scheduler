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

const (
	registeredIDHelp = `Arguments:
  ID                    Registered account ID (see awsched account list).`

	credentialHelp = `  --credentials FILE|-  Read private credential JSON from a file or - for stdin.`

	credentialFormats = `Credential JSON by provider:
  codex    Codex auth.json, an OpenAI key (api_key or OPENAI_API_KEY),
           or a Sign in with ChatGPT plan-use grant.
  claude   Claude Code OAuth (~/.claude/.credentials.json with user:inference)
           or a Claude Console API key (api_key or ANTHROPIC_API_KEY).
  custom   An OpenAI-compatible gateway's base_url, model and api_key.`

	effortHelp = `off, none, minimal, low, medium, high or xhigh.
                        Use off to omit the reasoning parameter.`

	jsonHelp = `  --json                Print JSON instead of text.`
)

var commands = [...]commandHelp{
	{"status", "Show scheduler and account status", "[ID] [--json]",
		`Arguments:
  ID                    Limit the report to one account (default: all accounts).

Optional flags:
` + jsonHelp + `

Shows label, local state, model, effort and recent results without contacting providers.
An unhealthy account does not make the report fail; use healthcheck for automation.

Examples:
  awsched status
  awsched status codex-1 --json`},

	{"account", "Manage provider accounts", "COMMAND",
		`Examples:
  awsched account list
  awsched account add --help
  awsched account disable codex-1`},

	{"account list", "Print account IDs, one per line", "",
		`Takes no arguments. Includes enabled, disabled and pending accounts.
Prints nothing if there are no accounts. Use awsched status for details.

Examples:
  awsched account list`},

	{"account add", "Register and enable an account", "ID --provider NAME --credentials FILE|- [--label TEXT] [--model MODEL] [--effort EFFORT] [--restart-pending]",
		`Arguments:
  ID                    Choose 1–64 lowercase ASCII letters, digits, '-' or '_'.
                        Start with a letter or digit. Put the ID before flags.

Required flags:
  --provider NAME       codex, claude or custom.
` + credentialHelp + `

Optional flags:
  --label TEXT          Single-line display name for status (default: unset).
  --model MODEL         Model name without spaces. Defaults: gpt-6.2-sol (Codex)
                        or claude-haiku-4-5 (Claude). For custom, set it in JSON.
  --effort EFFORT       Codex only: ` + effortHelp + `
                        Defaults to the scheduler setting (initially low).
  --restart-pending     Use fresh credentials for a pending registration only.
                        Keep the original provider, label, model and effort.

` + credentialFormats + `

To resume a failed import, retry with the same inputs. For an account already
registered, use awsched account credentials replace instead.

Examples:
  awsched account add codex-1 --provider codex --credentials ./auth.json --label "Work"
  awsched account add claude-1 --provider claude --credentials ~/.claude/.credentials.json
  awsched account add gateway-1 --provider custom --credentials ./gateway.json
  docker compose exec -T scheduler awsched account add codex-1 --provider codex --credentials - < ./auth.json`},

	{"account set", "Change a registered account's label or request settings", "ID [--label TEXT] [--model MODEL] [--effort EFFORT] [--prompt TEXT]",
		registeredIDHelp + `

Flags (specify at least one; omitted settings stay unchanged):
  --label TEXT          Single-line name shown in status. Use --label='' to clear.
  --model MODEL         Model name without spaces, for Codex or Claude.
                        For custom, replace the credentials JSON instead.
  --effort EFFORT       Codex only: ` + effortHelp + `
  --prompt TEXT         Override the scheduler prompt with nonblank text.
                        Use --prompt='' to inherit the scheduler prompt again.

Examples:
  awsched account set codex-1 --label "Work account"
  awsched account set codex-1 --model gpt-4.1 --effort off
  awsched account set claude-1 --prompt "Reply only OK."
  awsched account set claude-1 --prompt=''`},

	{"account credentials", "Manage stored credentials", "COMMAND",
		`Examples:
  awsched account credentials replace --help
  awsched account credentials replace codex-1 --credentials ./auth.json`},

	{"account credentials replace", "Replace credentials for an existing account", "ID --credentials FILE|-",
		registeredIDHelp + `

Required flags:
` + credentialHelp + `

` + credentialFormats + `

Use credentials for the registered provider. Settings and run history are kept.

Examples:
  awsched account credentials replace codex-1 --credentials ./auth.json
  awsched account credentials replace claude-1 --credentials - < ~/.claude/.credentials.json`},

	{"account enable", "Resume scheduled requests for an account", "ID",
		registeredIDHelp + `

Checks local credentials without sending a provider request.

Examples:
  awsched account enable codex-1`},

	{"account disable", "Pause scheduled requests for an account", "ID",
		registeredIDHelp + `

Keeps credentials and history. A request already in flight may finish.

Examples:
  awsched account disable codex-1`},

	{"account test", "Send one real diagnostic request", "ID [--no-refresh]",
		registeredIDHelp + `

Optional flags:
  --no-refresh          Use existing OAuth tokens without refreshing them.
                        By default the scheduler can refresh tokens as needed.

Works even if the account is disabled. May consume quota or incur charges.
Does not change scheduled slots or run history.

Examples:
  awsched account test codex-1
  awsched account test claude-1 --no-refresh`},

	{"account delete", "Permanently remove an account", "ID --yes",
		`Arguments:
  ID                    Account to remove, including a pending registration.

Required flags:
  --yes                 Confirm deletion of local credentials, settings and history.

Stop the scheduler first. This does not revoke provider access or erase backups.

Examples:
  awsched account delete codex-1 --yes`},

	{"schedule", "Inspect the schedule", "COMMAND",
		`Use awsched config set to change slot times and the time zone.

Examples:
  awsched schedule preview --count 3`},

	{"schedule preview", "Show upcoming slots without sending requests", "[--count N] [--json]",
		`Optional flags:
  --count N             Number of upcoming slots, 1–100 (default: 5).
` + jsonHelp + `

Uses the active schedule while running and the stored settings when stopped.

Examples:
  awsched schedule preview
  awsched schedule preview --count 10 --json`},

	{"doctor", "Check the volume, SQLite, settings and local credentials", "",
		`Takes no arguments. Runs local checks even when the scheduler is stopped.
Does not contact providers. Exits 1 if a check fails.

Examples:
  awsched doctor`},

	{"backup", "Back up a stopped scheduler to a new private directory", "DIR",
		`Arguments:
  DIR                   New destination directory outside DATA_DIR.
                        It must not already exist. Do not use symlinks.

Stop the scheduler first. Keep the backup private; it includes credentials.

Examples:
  awsched backup ./scheduler-backup`},

	{"restore", "Restore a backup into an empty DATA_DIR", "DIR",
		`Arguments:
  DIR                   Source directory created by awsched backup.
                        Keep it separate from DATA_DIR. Do not use symlinks.

Stop the scheduler first. DATA_DIR must be empty or absent (default: /data).
Existing data is never overwritten.

Examples:
  DATA_DIR=./restored-data awsched restore ./scheduler-backup`},

	{"config", "View or change scheduler settings", "COMMAND",
		`Examples:
  awsched config show
  awsched config set --times 08:00,14:00 --tz UTC`},

	{"config show", "Show stored and active settings", "[--json]",
		`Optional flags:
` + jsonHelp + `

Shows whether a restart is required. Active settings are absent when stopped.
The prompt is visible; the webhook URL is not.

Examples:
  awsched config show
  awsched config show --json`},

	{"config set", "Validate and save scheduler settings", "OPTION [OPTION ...]",
		`Flags (specify at least one; omitted settings stay unchanged):
  --times HH:MM,...     Comma-separated daily times in 24-hour format
                        (default: 07:59,13:00).
  --tz ZONE             IANA time zone such as UTC (default: Asia/Jakarta).
  --catch-up SECONDS    Late-start window, 0 or more (default: 60).
                        Set 0 to disable catch-up on restart.
  --timeout SECONDS     Request deadline, at least 1 (default: 90).
  --concurrency N       Maximum parallel accounts, at least 1 (default: 6).
  --jitter SECONDS      Maximum start stagger, 0 or more (default: 3).
  --prompt TEXT         Nonblank default prompt for accounts without an override
                        (default: "Reply only OK. Do not use tools.").
  --effort EFFORT       New Codex accounts only (default: low).
                        Values: ` + effortHelp + `
  --webhook-file FILE|- Read a failure notification URL from a file or - for stdin.
                        Use HTTPS (HTTP only for loopback), no userinfo or fragment.
  --clear-webhook       Remove the webhook (initially unset). Cannot be combined
                        with --webhook-file.

Environment variables can override the initial defaults. Use awsched config show
to see current values. Restart a running scheduler to apply changes.

Examples:
  awsched config set --times 08:00,14:00 --tz UTC
  awsched config set --timeout 60 --concurrency 4 --jitter 0
  awsched config set --webhook-file - < ./webhook-url.txt`},

	{"history", "Show recent attempts for an account", "ID [--limit N] [--json]",
		`Arguments:
  ID                    Account whose attempts to show (see awsched account list).

Optional flags:
  --limit N             Maximum number of recent attempts, 1–200 (default: 20).
` + jsonHelp + `

Provider reply bodies are not displayed.

Examples:
  awsched history codex-1
  awsched history codex-1 --limit 5 --json`},

	{"serve", "Run the scheduler in the foreground", "[--json] [--log-replies]",
		`Optional flags:
  --json                Write structured JSON logs instead of text to stderr.
  --log-replies         Include private response excerpts in logs (default: off).

Uses DATA_DIR (default: /data). Press Ctrl+C to stop.

Examples:
  awsched serve
  DATA_DIR=./data awsched serve --json`},

	{"healthcheck", "Check running scheduler health for automation", "",
		`Takes no arguments. Exits 0 if healthy and 1 if stopped or unhealthy.
Does not contact providers. Use awsched doctor for offline checks.

Examples:
  awsched healthcheck`},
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

func (d commandHelp) help(w io.Writer) {
	prefix := ""
	if d.name == "" {
		fmt.Fprintln(w, "awsched schedules one lightweight request per account per slot.\n\nUsage: awsched COMMAND [ARGUMENTS] [OPTIONS]")
	} else {
		fmt.Fprintf(w, "%s\n\nUsage: awsched %s", d.summary, d.name)
		if d.syntax != "" {
			fmt.Fprintf(w, " %s", d.syntax)
		}
		fmt.Fprintln(w)
		if d.syntax != "COMMAND" {
			fmt.Fprintf(w, "\n%s\n", d.details)
			return
		}
		prefix = d.name + " "
	}
	fmt.Fprintln(w, "\nCommands:")
	for _, sub := range commands {
		if name, ok := strings.CutPrefix(sub.name, prefix); ok && !strings.ContainsRune(name, ' ') {
			fmt.Fprintf(w, "  %-13s %s\n", name, sub.summary)
		}
	}
	if d.name == "" {
		fmt.Fprintln(w, `
Options:
  -h, --help    Show help for the current command.
  --version     Print the version.

DATA_DIR selects the data directory (default: /data). Use the same directory
for the scheduler and the CLI.

Examples:
  awsched account add --help
  awsched help config set
  awsched account list
  awsched status --json`)
	} else {
		fmt.Fprintf(w, "\n%s\n", d.details)
	}
	fmt.Fprintf(w, "\nUse awsched %sCOMMAND --help for arguments, options and examples.\n", prefix)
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
		commandHelp{}.help(c.out)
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
			commandHelp{}.help(c.out)
			return 0
		}
	}
	cmd, rest, ok := resolveCommand(args)
	if !ok {
		fmt.Fprintf(c.errOut, "awsched: unknown command %q; see awsched --help\n", args[0])
		return 2
	}
	if (help && len(rest) == 0) || (!help && (helpOnly(rest) || (cmd.syntax == "COMMAND" && len(rest) == 0))) {
		cmd.help(c.out)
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
		case "account list":
			err = c.accountList()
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
		cmd.help(c.out)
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
