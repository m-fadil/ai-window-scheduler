# Changelog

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
