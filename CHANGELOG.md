# Changelog

## v0.3.0

### Account labels

- Add an optional `--label` to `awsched account add` and `awsched account set` for any provider. Clear it with `awsched account set ID --label=''`.
- See labels next to account IDs in `awsched status` and in `status --json`. `account list` still prints only IDs.
- Labels stay local and are not sent to providers. Existing accounts start without labels. The database upgrades automatically on the first writable open.

### Downloads

- Linux `amd64` and `arm64` binaries with `SHA256SUMS`.
- Versioned `linux/amd64` image: `ghcr.io/m-fadil/ai-window-scheduler:v0.3.0`. The `latest` tag follows the highest stable release.

## v0.2.0

### Claude OAuth

- Import Claude Code `~/.claude/.credentials.json` with the `user:inference` scope. Claude Console API keys remain supported.
- Refresh expiring OAuth tokens before scheduled requests and save rotated credentials in the account directory. Use a dedicated session to avoid competing with the host CLI for the same refresh token.
- Use `awsched account test ID --no-refresh` to test inference without rotating tokens.

### CLI

- Show model and effort on each `status` row, including the configured model for custom gateways.
- List account IDs in sorted order, one per line, with `awsched account list`.
- Expand command help with arguments, flag values, defaults and examples.

### Downloads

- Linux `amd64` and `arm64` binaries with `SHA256SUMS`.
- Versioned `linux/amd64` image: `ghcr.io/m-fadil/ai-window-scheduler:v0.2.0`.

## v0.1.0

### Scheduler and providers

- Schedule lightweight requests for multiple accounts via OpenAI Codex and Responses, Anthropic Messages, and OpenAI-compatible gateways.
- Claim each slot durably in SQLite. Record the claim and outcome in run history, including interrupted attempts, without replaying claimed slots.
- Bound dispatch concurrency, enforce catch-up and jitter deadlines, and handle daylight-saving gaps and repeated times explicitly.
- Reject known wrong-provider credentials, block provider and webhook redirects, and omit reply bodies from newly stored history and default logs.

### Operations

- Add local diagnostics, a one-request account test, schedule preview, account deletion, offline backup and restore, JSON history, and structured logs.
- Add Docker Compose deployment and CI for Go, race detection, vulnerability scanning, and Docker smoke tests.
- Replace the legacy web UI with a Linux CLI. Reuse the existing data volume after backing it up; start the daemon with `awsched serve`.

### Downloads

- Linux `amd64` and `arm64` binaries with `SHA256SUMS`.
- Versioned `linux/amd64` image: `ghcr.io/m-fadil/ai-window-scheduler:v0.1.0`.
- MIT license.
