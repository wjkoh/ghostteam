# GhostTeam

Created: Wednesday, December 16, 2026 at 2:30 PM PST

GhostTeam is a single-binary, pure-Go autonomous AI agent team built to pair with its sibling project [GhostBook](https://github.com/wjkoh/ghostbook). Teammates interact through one Telegram bot, one dedicated email address, and an optional web Approval Inbox, while isolated blind personas guard documentation quality, architectural invariants, and autonomous pull requests.

![GhostTeam Control Plane and Approval Inbox showing the Autonomous Pipeline & Spend ops strip and live Telegram HTML preview](docs/screenshots/approval-inbox-hero.png)

## Companion Project: GhostBook

GhostTeam is the execution half of a two-repository open-source stack paired with [GhostBook](https://github.com/wjkoh/ghostbook).

| Layer | Repository | Responsibility |
| --- | --- | --- |
| **Context Layer** | [wjkoh/ghostbook](https://github.com/wjkoh/ghostbook) | Git-canonical Master Book, versioned Markdown chapters, entity Knowledge Graph in `ONTOLOGY.json`, and Streamable HTTP MCP server. |
| **Execution Layer** | [wjkoh/ghostteam](https://github.com/wjkoh/ghostteam) | Team-facing Telegram, email, calendar, meeting audio, GitHub issue triage, blind multi-persona review, and Approval Inbox daemon. |

When paired over MCP, GhostTeam observes meetings, group discussions, and GitHub activity, compiles verified decisions into GhostBook chapters and `ONTOLOGY.json` with attributed Git commits, and cites exact GhostBook section links in every reply. GhostTeam also runs standalone with its embedded SQLite memory when no GhostBook URL is configured.

## Core Architecture and Guardrails

- **Zero-CGO Single Binary:** Compiles to one static Go binary using `modernc.org/sqlite` in WAL mode with zero external runtime dependencies and runs cleanly inside a 512 MiB memory ceiling.
- **Fail-Closed Policy Engine:** Every outbound Telegram message, email, and GitHub write routes through `internal/policy.Engine` and repository visibility guards. Silent observer groups, `never_dm_observer_only` users, daily rate caps, snooze windows, per-user meeting ACLs, and `/pause` hold deterministically at the server layer.
- **Autonomous Video Call Attendance:** Joins invited Google Meet, Zoom, and Microsoft Teams calls automatically from `.ics` calendar invites or `/join` via Recall.ai, captures speaker-attributed audio and in-meeting chat, compiles verified decisions into GhostBook, and drafts debriefs under strict per-user ACLs.
- **Audio File Ingestion and Private Quarantine:** Ingests local `.m4a`, `.mp3`, `.wav`, and `.ogg` recordings via `ghostteam upload-audio`, the read-only `ghostteam watch-audio` folder daemon, or Telegram voice notes. Transcribes audio multimodally, slices long recordings automatically, compiles approved team takeaways into GhostBook, and keeps personal or unscheduled recordings isolated under `uploader_only` ACLs with MCP export and automatic raw audio purge.
- **Messaging Channels and Roadmap:** Supports Telegram and Email out of the box today, with Slack and Google Chat for Google Workspace planned next on top of the same `internal/policy.Engine`.
- **Three-Lane Interactive DM Router:** Handles bare greetings in under 50 ms without an LLM call, gates message complexity with a decision model, serves everyday Q&A on a low-latency interactive model configured via `GEMINI_HELIUM_MODEL`, and routes deep multi-turn audits to `GEMINI_NEON_MODEL` with per-turn timeouts and automatic fallback.
- **Blind Multi-Persona Reviews:** Documentation updates pass through two blind editorial auditors, and autonomous pull requests pass through three blind code reviewers with deterministic Go quorum aggregation, hard-veto safety, and per-persona spend telemetry.
- **Autonomous Pull Requests and Sandbox Workers:** Supports pure-Go RS256 GitHub App bot identity, isolated Cloud Run or local Docker sandbox workers, per-PR Cloud Run tagged UI previews, and a fail-closed `.git/hooks/pre-push` leak guard.
- **Standards-Native MCP and A2A v1.0:** Serves a scoped, data-only Streamable HTTP `/mcp` endpoint alongside an official A2A v1.0 `/a2a` agent endpoint with per-user isolated task storage.
- **Configurable Domain Invariants:** Teams define their own architectural, security, or operational guardrails in `whitelist.json` under `domain_invariants` with zero domain rules hardcoded in Go.
- **Cloud-Agnostic Secret Contract:** Every secret resolves from direct environment variables, `<KEY>_FILE` secret mounts, or `$CREDENTIALS_DIRECTORY/<KEY>`.

## Web Approval Inbox and Control Plane

GhostTeam serves a token-gated HTML Control Plane and Approval Inbox at `/` when `DASHBOARD_TOKEN` is configured. When `DASHBOARD_TOKEN` is unset, all dashboard routes fail closed with `404`. Signing in via `POST /login` or a one-click `/?token=<DASHBOARD_TOKEN>` magic link sets an `HttpOnly`, HMAC-derived session cookie (`ghostteam_admin`) without exposing the raw token in cookies or form URLs.

- **Pending Approval Cards:** Review queued Telegram group posts, proactive DMs, opinion reconciliations, and autonomous PR summaries with a live Telegram HTML preview, inline HTMX editing, AI redrafting, approve or reject actions with feedback, and a top-bar `Pause Outbound` toggle.
- **Autonomous Pipeline and Spend:** Displays live SQLite-backed daily and 7-day LLM spend, active PR review gate count alongside peak per-PR spend against the `$25.00` cap, daily external issue cap usage, and recorded golden evaluation tasks.

![Opinion Reconciliation and Autonomous PR Review cards in GhostTeam Approval Inbox](docs/screenshots/approval-inbox-reconcile-pr.png)

<details>
<summary>Full desktop and mobile screenshots (synthetic Acme fixtures)</summary>

![Full desktop Approval Inbox](docs/screenshots/approval-inbox-desktop.png)

![Mobile viewport Approval Inbox](docs/screenshots/approval-inbox-mobile.png)

</details>

Contributors can reproduce the headless Chromium visual QA audit and regenerate screenshots locally against synthetic fixtures:

```bash
VISUAL_QA_OUT=./tmp-visual-qa go test -v ./internal/web -run TestDashboardVisualQAHeadlessChrome
```

## Two-Minute Quick Start

### Option 1: Precompiled Release Binary or Local Build

Download a static `CGO_ENABLED=0` binary for Linux, macOS, or Windows from [GitHub Releases](https://github.com/wjkoh/ghostteam/releases) and verify `SHA256SUMS`, or build locally:

```bash
cp deploy/env.example .env
# Add GEMINI_API_KEY and TELEGRAM_BOT_TOKEN to .env
go test -race -count=1 ./...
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

## CLI Subcommands

| Command | Purpose |
| --- | --- |
| `ghostteam serve` | Run the HTTP server, Approval Inbox, webhooks, MCP/A2A endpoints, Telegram poller, and autonomous supervisor loops. |
| `ghostteam validate-config` | Validate a `whitelist.json` file against all fail-closed schema and uniqueness rules. |
| `ghostteam token mint\|revoke\|list` | Provision or revoke scoped per-user bearer tokens for MCP, A2A, and local audio ingest. |
| `ghostteam watch-audio` | Run a read-only local directory watcher that uploads approved meeting audio to GhostTeam. |
| `ghostteam upload-audio` | Upload one local audio recording directly with SHA-256 verification. |
| `ghostteam export-evals` | Export anonymized golden evaluation tasks recorded from merged pull requests. |
| `ghostteam seed-gaps` | Seed initial alignment gaps from `whitelist.json` into SQLite. |

## Production Secret Management and Privacy

Keep your production `whitelist.json` and encrypted secrets in a **separate private ops repository**, never in a public GhostTeam fork.

- **Self-Hosted Linux or NixOS:** Encrypt production env keys with `SOPS` plus `age` and launch via `sops exec-env --same-process /etc/ghostteam/secrets.enc.yaml "exec /usr/local/bin/ghostteam serve ..."` so zero plaintext tokens sit on disk.
- **Managed Cloud or Kubernetes:** Mount secrets from GCP Secret Manager, AWS Secrets Manager, or External Secrets Operator into standard environment variables or `<KEY>_FILE` paths.
- **Worker Leak Guard:** Set `PUBLIC_REPO_DENY_PATTERNS` in private ops so [deploy/worker/agent_runner.py](deploy/worker/agent_runner.py) blocks internal organization terms, private keys, and API tokens in `.git/hooks/pre-push` before any branch pushes.

## Testing and Verification

Every package runs deterministically offline with zero network calls and `$0.00` API spend:

```bash
task fmt
task lint
task test
task test:fuzz
PYTHONPATH=deploy/worker python3 -m unittest -v deploy/worker/test_agent_runner.py
task build:linux
```

## Documentation

- [docs/DESIGN.md](docs/DESIGN.md) for system architecture and policy invariants.
- [docs/PERSONA_FOUNDATION_DESIGN.md](docs/PERSONA_FOUNDATION_DESIGN.md) for blind multi-persona review design.
- [docs/PERSONAL_TEAM_AUDIO_SEPARATION_DESIGN.md](docs/PERSONAL_TEAM_AUDIO_SEPARATION_DESIGN.md) for per-user audio privacy and MCP export isolation.
- [CONTRIBUTING.md](CONTRIBUTING.md) for contributor guidelines and PR verification gates.
- [SECURITY.md](SECURITY.md) for security boundaries and vulnerability reporting.
- [LICENSE](LICENSE) for Apache 2.0 terms.
