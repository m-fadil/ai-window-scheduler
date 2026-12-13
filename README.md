# AI Window Scheduler

`awsched` is a Linux command-line scheduler that sends a lightweight inference request per enabled account at configured daily times. It supports OpenAI Codex and Responses, Anthropic Claude Messages, and gateways that implement OpenAI Chat Completions.

Use it when you want several provider accounts to make scheduled requests without running separate jobs or installing vendor CLIs. The default schedule is **07:59 and 13:00 in `Asia/Jakarta`**. A successful request does not prove that a provider's quota window started or reset. Requests can use quota or incur API charges.

## Features

- Daily schedules with an IANA time zone, schedule preview, bounded concurrency, a configurable catch-up window, and staggered starts.
- Durable, per-account slot claims in SQLite. A claimed slot is not retried after failure or restart.
- Account onboarding, credential replacement, configuration, status, and run history through one CLI.
- Offline backup and restore, local diagnostics, JSON status and history, and optional failure webhooks.
- Explicit one-request provider tests, separate from scheduler claims and history.
- A minimal, non-root Docker image. There is no web UI, listening port, or inbound HTTP API.

## Installation and quick start

Clone the repository:

```sh
git clone https://github.com/m-fadil/ai-window-scheduler.git
cd ai-window-scheduler
```

You need credentials for a [supported provider](#providers-and-credentials) and outbound network access to that provider. Choose a native binary or Docker.

### Build and run on Linux

Install **Go 1.27.5 or later** (see [`go.mod`](go.mod)) and make sure the host has a CA certificate bundle for HTTPS. No C compiler, external SQLite installation, or vendor CLI is required to build or run `awsched`.

```sh
go mod download
CGO_ENABLED=0 go build -trimpath -o awsched ./cmd/awsched
export DATA_DIR="$HOME/.local/share/awsched"
./awsched --help
```

Create a private `auth.json` using an [OpenAI API key or an existing supported Codex credential](#providers-and-credentials). This example explicitly selects a non-reasoning model; use a model available to your credentials.

```sh
./awsched account add codex-1 --provider codex --credentials ./auth.json \
  --model gpt-4.1 --effort off
./awsched serve
```

`serve` runs in the foreground. In another terminal, use the same `DATA_DIR` and run `./awsched status`. Running `awsched` without arguments prints help, not a background service.

### Deploy with Docker Compose

Install Docker Engine and the Docker Compose plugin. Go is included in the build stage of the [Dockerfile](Dockerfile). Build the image locally:

```sh
docker build -t ai-window-scheduler:local .
```

Use the included [`compose.yaml`](compose.yaml) from the checkout. It uses a persistent named volume and the image's built-in health check.

```sh
docker compose up -d
docker compose exec -T scheduler awsched account add codex-1 \
  --provider codex --credentials - --model gpt-4.1 --effort off < ./auth.json
docker compose exec scheduler awsched status
```

The example reads `auth.json` on the **host** and passes it through stdin. Do not add it to the image. The `scratch` image starts `awsched serve`, runs as UID/GID `1000:1000`, and contains no shell. If you use a bind mount instead of the named volume, make sure that UID can write to `/data`. Use persistent local storage that supports SQLite WAL and file locks. Keep the volume when recreating the container; `docker compose down -v` deletes it, including credentials and history.

To label a build, pass `--build-arg VERSION=YOUR_VERSION` and inspect it with `docker compose exec scheduler awsched --version`. Without a build argument the image reports `dev`. Docker health status alone does not restart an unhealthy container.

## Providers and credentials

| Provider | Credential JSON | Request destination |
| --- | --- | --- |
| `codex` | `api_key` or `OPENAI_API_KEY` in a JSON object | OpenAI Responses API; API billing applies. |
| `codex` | A Codex `auth.json` with ChatGPT access and refresh tokens and an account ID | ChatGPT Codex backend. This is not a public API and may change. |
| `codex` | An existing [Sign in with ChatGPT](https://developers.openai.com/siwc/token-sharing-open-source/sign-in) grant with the plan-use scope `chatgpt.tokens.use.direct` | OpenAI Responses API using the ChatGPT grant. |
| `claude` | Claude Code `~/.claude/.credentials.json` (`claudeAiOauth` with `user:inference`) or a Claude Console key as `api_key` or `ANTHROPIC_API_KEY` | Anthropic Messages API. An explicit Console key takes precedence and uses separate API billing. OAuth access depends on provider policy and account permissions. |
| `custom` | `base_url`, `model`, and `api_key` | An OpenAI-compatible Chat Completions gateway. |

The scheduler does not issue credentials or run an interactive login. For an OpenAI API key, an example `auth.json` is `{"api_key":"sk-REPLACE_ME"}`. Replace placeholders only in a private local file. Provider credential field names in the table are **JSON keys**, not environment variables read by the scheduler. The built-in models for new `codex` and `claude` accounts are `gpt-6.2-sol` and `claude-haiku-4-5`, respectively. Override the model if it is unavailable to your account. For models that do not accept a reasoning parameter, set `--effort off` when adding or editing the Codex account.

For a custom gateway, save a private `custom-credentials.json`:

```json
{
  "base_url": "https://gateway.example/v1",
  "model": "your-gateway-model",
  "api_key": "REPLACE_ME"
}
```

```sh
./awsched account add gateway-1 --provider custom --credentials ./custom-credentials.json
```

The scheduler appends `/chat/completions` to `base_url` and sends the key as a bearer token. Use HTTPS unless you operate a trusted private endpoint. Do not include userinfo, a query, or a fragment in `base_url`. Provider redirects are not followed. To change a custom model or key, replace the credential file for that account through the CLI.

Import a dedicated Claude Code session from the host into a running container:

```sh
podman exec -i awsched awsched account add claude-1 --provider claude \
  --credentials - < ~/.claude/.credentials.json
podman exec awsched awsched status claude-1
```

Keep `DATA_DIR`, source files and backups private. The scheduler creates account directories with mode `0700` and writes credentials atomically with mode `0600`. For Codex and Claude OAuth, refreshed tokens are saved to the scheduler's account file, not to the host file you originally imported. Do not share the same rotating session with another account ID or CLI. If a refresh token is permanently rejected, reauthenticate with the provider and replace the account's credentials.

New scheduled requests store outcome metadata, not reply text. Existing history and backups can still contain old reply bodies. Only `serve --log-replies` logs excerpts (up to 1,000 characters); keep debug logs private. Stored prompts and webhook URLs are sensitive data in SQLite. Store your data directory outside the checkout.

Public Responses requests use a 1,024-token output limit. Claude and most custom gateways use 256. Custom gateways using recognized reasoning models use `max_completion_tokens` with a 1,024-token limit instead of `max_tokens`. The private ChatGPT Codex backend does not support the public API's output limit. These limits do not cap input costs or guarantee a completed response.

## CLI reference

The examples below use `awsched` on `PATH`; use `./awsched` for a binary built in the checkout. Run `awsched COMMAND --help` for command-specific options.

| Command | Purpose |
| --- | --- |
| `awsched serve [--json] [--log-replies]` | Run in the foreground. Use structured JSON logs or explicitly opt in to private reply excerpts. |
| `awsched doctor` | Check local permissions, database integrity, settings and credentials without sending requests. Works when stopped. |
| `awsched schedule preview [--count N] [--json]` | Show 1–100 upcoming slots (default 5). Uses the active schedule, otherwise stored settings or defaults. |
| `awsched status [ID] [--json]` | Show daemon state, next active slot, and each account's label, model, effort, local credential status and recent outcomes. A report can succeed even if an account is unhealthy. |
| `awsched account list` | Print all account IDs in sorted order, one per line, including disabled and pending accounts. |
| `awsched account add ID --provider NAME --credentials FILE [--label TEXT]` | Register and enable an account after storing validated credentials. Accepts `-` for stdin. Use `--label "Work account"` to set a local display name. |
| `awsched account credentials replace ID --credentials FILE` | Replace credentials without changing provider, account settings, or history. Accepts `-` for stdin. |
| `awsched account set ID [--label TEXT] [--model MODEL] [--effort EFFORT] [--prompt TEXT]` | Edit the display label or request settings. Use `--label=''` to clear the label. Model overrides apply to Codex and Claude; effort applies only to Codex. Use `--prompt=''` to inherit the scheduler prompt. |
| `awsched account enable ID` / `awsched account disable ID` | Enable or pause scheduling without deleting account data. An already-claimed request may finish. Re-enabling does not catch up slots from the pause. |
| `awsched config show [--json]` / `awsched config set [OPTIONS]` | Inspect or update scheduler settings. |
| `awsched account test ID [--no-refresh]` | Send one **billable** diagnostic request, even for a disabled account. Does not claim a slot or change history. Use `--no-refresh` to avoid exchanging or rotating OAuth tokens. |
| `awsched account delete ID --yes` | With the scheduler stopped, permanently remove the account, history and local credentials. Does not revoke provider access or erase backups. |
| `awsched history ID [--limit N] [--json]` | Show up to 200 recent attempts (20 by default) without dumping reply bodies. |
| `awsched backup DIR` / `awsched restore DIR` | Copy a stopped scheduler to a new private directory, or restore it into an empty volume. |
| `awsched healthcheck` | Exit `0` when healthy or `1` if the daemon is inactive or an enabled account has a health issue. |
| `awsched --version` | Print the binary version or build revision. |

Account IDs are 1–64 lowercase ASCII letters, digits, hyphens, or underscores and must start with a letter or digit. `account add` never replaces a registered account. If an interrupted addition appears as `pending`, fix the underlying error and retry with the same provider, original credential file contents, and any explicit model or effort overrides. If the original file is no longer available, add `--restart-pending` to retry the unfinished registration with fresh credentials for the same provider. Pending accounts are not scheduled. An `available` credential status only means the local check passed; it does not confirm provider access.

## Configuration

`DATA_DIR` selects the directory containing `state.db`, the credential index, and per-account files. It defaults to `/data`; use the same path for the daemon and CLI. The remaining environment variables supply initial values for settings that are not already stored in SQLite. If a value is already stored, changing its environment variable does not override it.

| Environment variable | Built-in default | Setting or meaning |
| --- | --- | --- |
| `DATA_DIR` | `/data` | Writable data directory shared by the daemon and CLI. |
| `SCHEDULE_TIMES` | `07:59,13:00` | `--times`: comma-separated daily times in 24-hour `HH:MM` format. |
| `TZ` | `Asia/Jakarta` | `--tz`: explicit schedule time zone, such as `UTC` or `Europe/London`. `Local` is not supported. |
| `CATCH_UP_SECONDS` | `60` | `--catch-up`: nonnegative window for starting a late slot, in seconds. Zero disables restart catch-up; a running daemon still has up to five seconds to dispatch a new slot. |
| `REQUEST_TIMEOUT` | `90` | `--timeout`: positive request deadline in seconds, including OAuth refresh when needed. |
| `CONCURRENCY` | `6` | `--concurrency`: maximum parallel accounts, at least `1`. |
| `START_STAGGER_SECONDS` | `3` | `--jitter`: nonnegative start delay ceiling in seconds, capped at half the remaining window and disabled with zero catch-up. |
| `PROMPT` | `Reply only OK. Do not use tools.` | `--prompt`: nonempty default prompt for accounts without an override. |
| `EFFORT` | `low` | `--effort`: default for new Codex accounts. `off` omits the reasoning parameter. |

Optional `.env` example for a local shell. The binary does not load `.env`
itself. To use a trusted local file, run `set -a; . ./.env; set +a` before
starting the scheduler.

```dotenv
DATA_DIR="$HOME/.local/share/awsched"
SCHEDULE_TIMES=07:59,13:00
TZ=Asia/Jakarta
CATCH_UP_SECONDS=60
REQUEST_TIMEOUT=90
CONCURRENCY=6
START_STAGGER_SECONDS=3
PROMPT="Reply only OK. Do not use tools."
EFFORT=low
```

Update persisted settings through the CLI. For Codex, the CLI accepts `off`, `none`, `minimal`, `low`, `medium`, `high`, or `xhigh`; the selected provider model determines which values it supports.

```sh
awsched config set --times 08:00,14:00 --tz UTC --timeout 60
awsched config show --json
```

Changes are validated together and take effect when `serve` is restarted (`docker compose restart scheduler` for the example deployment). `config show --json` distinguishes `stored` from `active`; `active` is `null` when the daemon is stopped. Status and health checks continue to use the active schedule until restart.

To receive failure notifications, put an HTTPS webhook URL in a private file and run `awsched config set --webhook-file ./webhook-url.txt`. HTTP is accepted only for loopback destinations. Userinfo, fragments and redirects are not supported. If upgrading from a non-loopback HTTP webhook, replace it or use `--clear-webhook` before restarting. Use `--webhook-file -` for stdin. The scheduler makes a best-effort JSON `POST` with `account`, `event` (`failed` or `missed`), `message`, and `text`. It does not retry delivery. `config show` reports whether a webhook is configured without exposing the URL.

## Backup and recovery

Stop the daemon (including standbys) and wait for other commands to finish. Use a new destination outside `DATA_DIR`. To restore, choose an empty or absent data directory; never merge a backup into live storage.

```sh
awsched backup /private/backups/scheduler-01
DATA_DIR=/private/restored-scheduler awsched restore /private/backups/scheduler-01
DATA_DIR=/private/restored-scheduler awsched doctor
```

Backups include the database, committed WAL changes, credential index and account files. They are **not encrypted**. Restore only trusted snapshots: checksums detect damage, not malicious changes. If a restore is interrupted, keep the original backup and retry into an empty directory. Restoring an old claim history can replay a newer slot, and a restored OAuth grant may be stale. Do not run both copies.

## Scheduling and upgrades

- A slot and its history entry are claimed together before inference. There is **at most one scheduler attempt per account per slot**, not a guarantee of provider delivery or completion. Restarting or moving the clock backward does not replay a claimed slot. An interrupted attempt stays visible in history.
- Use exactly two digits for both hours and minutes. During daylight-saving changes nonexistent wall times are skipped and repeated times run only on the first occurrence.
- The scheduler can pick up a recent unclaimed slot after restart within the catch-up window. It does not replay a backlog. Older tracked slots can be recorded as missed; limited concurrency can make later accounts miss the window.
- Changing the slot times or time zone restarts schedule tracking without deleting history. A data-directory lock allows only one active scheduler per volume.
- Provider response reads are capped at 1 MiB. An HTTP success status without a
  completed text response is not a successful run.

When upgrading from an older deployment, stop the old daemon, back up its data volume, and reuse that volume. On startup, `serve` moves inline credentials for supported providers out of the legacy `credentials.json` index. It preserves entries for removed providers and stops rather than overwriting a conflicting destination file. Disable obsolete accounts with `awsched account disable ID` to keep their history without scheduling them.

If credentials exist only in the older `/data/acc/<id>/` layout, copy them from
the stopped container **before replacing it**. Run the following in a private
directory, with the old Compose deployment selected:

```sh
umask 077
docker compose cp scheduler:/data/acc/codex-1/auth.json ./auth.json
```

After pointing Compose at the new image and the existing data volume, import the
file for the existing account:

```sh
docker compose run --rm --no-deps -T scheduler account credentials replace codex-1 \
  --credentials - < ./auth.json
```

Replace any old no-argument daemon invocations with `awsched serve`.

## Development and testing

The application uses Go's standard library for HTTP, CLI parsing, and scheduling, and [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite) for pure-Go SQLite access. Tests use the standard Go test tools, temporary databases, and local or stub HTTP transports; they do not require real provider credentials.

```text
cmd/awsched/       CLI, daemon startup, account and settings commands
internal/engine/   Scheduling loop, slot claims, health checks, and webhooks
internal/provider/ Provider requests, credential storage, and OAuth refresh
internal/schedule/ Daily time parsing and slot calculations
internal/store/    SQLite settings, accounts, slot state, and run history
Dockerfile         Multi-stage build and minimal runtime image
```

```sh
go test ./...
go vet ./...
go test -cover ./...
go test -race ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
docker build -t ai-window-scheduler:local .
bash scripts/docker-smoke.sh
```

The Docker smoke test requires Compose v2 and `jq`. It recreates an isolated, network-disabled deployment and checks persistence. Version tags such as `v1.0.0` trigger a GitHub release with `awsched-linux-amd64`, `awsched-linux-arm64` and `SHA256SUMS`. Verify downloads with `sha256sum -c SHA256SUMS` in the release directory.

The same workflow publishes a `linux/amd64` image, for example `ghcr.io/m-fadil/ai-window-scheduler:v1.0.0`. Docker image tags replace `+` in a version with `_`. The `ghcr.io/m-fadil/ai-window-scheduler:latest` tag points to the same manifest as the highest stable `vX.Y.Z` release. Pin a version for reproducible deployments. Retries reuse an image already published for the same revision. The workflow does not publish a registry build cache or separate attestation manifests. To pull without credentials, make the package public in GitHub package settings.

Create annotated release tags using the corresponding entry from [CHANGELOG.md](CHANGELOG.md) and `git tag --cleanup=verbatim` to preserve Markdown headings. The tag annotation becomes the GitHub Release description. Push the branch and release tag separately. If a tag push does not trigger the workflow, run `gh workflow run release.yml --ref main -f tag=vX.Y.Z` to publish that existing tag.

## Contributing

Fork the repository, create a branch, and open a pull request that explains the
change and how it was tested. Run `gofmt` on changed Go files and include
regression coverage for changes to scheduling, credentials, or the CLI. Use
synthetic credentials in examples and tests.

## License

[MIT](LICENSE)
