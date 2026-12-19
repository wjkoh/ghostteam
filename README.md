# GhostTeam

Created: Wednesday, December 16, 2026 at 2:30 PM PST

GhostTeam is a single-binary, pure-Go autonomous AI agent team paired with [GhostBook](https://github.com/wjkoh/ghostbook). Teammates interact through one Telegram bot, one dedicated email address, and an optional web approval inbox, while isolated blind personas guard documentation quality, architectural invariants, and pull request reviews.

## Core Design Principles

- **Zero CGO Single Binary:** Uses `modernc.org/sqlite` in WAL mode with zero external runtime dependencies and runs cleanly within a 512M memory ceiling.
- **Fail-Closed Policy Guardrails:** Every outbound Telegram or email path routes through `internal/policy.Engine`. Silent observer groups, `never_dm_observer_only` users, rate limits, snooze windows, and `/pause` hold at the server layer.
- **Blind Multi-Persona Reviews:** Documentation updates pass through two blind editorial auditors and autonomous pull requests pass through three blind code reviewers with deterministic quorum rules and per-persona spend telemetry.
- **Configurable Domain Invariants:** Teams define their own architectural, security, or regulatory rules in `whitelist.json` under `domain_invariants` with zero domain logic hardcoded in Go.
- **Cloud-Agnostic Secret Contract:** Every secret resolves from direct environment variables, `<KEY>_FILE` secret mounts, or `$CREDENTIALS_DIRECTORY/<KEY>`.

## Two-Minute Quick Start

### Option 1: Local Static Binary

```bash
cp deploy/env.example .env
# Add GEMINI_API_KEY and TELEGRAM_BOT_TOKEN to .env
go test -race ./...
go build -o bin/ghostteam ./cmd/ghostteam
./bin/ghostteam validate-config --whitelist examples/whitelist.example.json
set -a && source .env && set +a
./bin/ghostteam serve \
  --whitelist examples/whitelist.example.json \
  --db ./ghostteam.db \
  --listen 127.0.0.1:8090
```

Nix users can build the package directly with `nix build` or enter the dev shell via `nix develop` and run [Taskfile.yml](Taskfile.yml) targets.

### Option 2: Docker Compose

```bash
cp deploy/env.example .env
docker compose up --build
```

Verify health at http://127.0.0.1:8090/healthz and readiness at http://127.0.0.1:8090/readyz.

## Production Secret Management

Keep your production `whitelist.json` and encrypted secrets in a **separate private ops repository**, never in a public GhostTeam fork.

- **Self-Hosted Linux or NixOS:** Encrypt production env keys with `SOPS` plus `age` and launch via `sops exec-env --same-process /etc/ghostteam/secrets.enc.yaml "exec /usr/local/bin/ghostteam serve ..."` so zero plaintext tokens sit on disk.
- **Managed Cloud or Kubernetes:** Mount secrets from GCP Secret Manager, AWS Secrets Manager, or External Secrets Operator into standard environment variables or `<KEY>_FILE` paths.

## Autonomous PRs and GitHub App Bot Identity

GhostTeam supports pure-Go RS256 GitHub App authentication (`GITHUB_APP_ID`, `GITHUB_APP_INSTALLATION_ID`, and `GITHUB_APP_PRIVATE_KEY` or `GITHUB_APP_PRIVATE_KEY_PATH`) so autonomous pull requests and blind reviews open under a dedicated bot account while requesting human reviewers cleanly.

The sandbox worker in [deploy/worker/agent_runner.py](deploy/worker/agent_runner.py) installs a fail-closed `.git/hooks/pre-push` leak guard that scans outgoing diffs for private keys, tokens, and operator-configured `PUBLIC_REPO_DENY_PATTERNS` before pushing.

## Documentation

- [docs/DESIGN.md](docs/DESIGN.md) for system architecture and policy invariants.
- [docs/PERSONA_FOUNDATION_DESIGN.md](docs/PERSONA_FOUNDATION_DESIGN.md) for blind multi-persona review design.
- [SECURITY.md](SECURITY.md) for security boundaries and reporting.
- [LICENSE](LICENSE) for Apache 2.0 terms.
