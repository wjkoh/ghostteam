# GhostTeam

Created: Wednesday, December 16, 2026 at 2:30 PM PST

GhostTeam is a 24/7, single-binary pure-Go AI agent team paired with [GhostBook](https://github.com/wjkoh/ghostbook). Behind one Telegram bot, one email address, and an optional web Approval Inbox, five specialist agents run around the clock under fail-closed Go guardrails:

- **Scout** joins your Google Meet, Zoom, and Teams calls, ingests audio recordings, reads group chats and emails, and tracks GitHub issues.
- **Compiler** gardens your [GhostBook](https://github.com/wjkoh/ghostbook) Context Layer autonomously, committing verified decisions and knowledge graph updates through **two blind Editorial Auditors**.
- **Builder and Visual QA Agent** writes backend code, web apps, and slide decks across your repositories inside isolated sandboxes, verifies desktop, mobile, and dark-mode layouts with headless Playwright and multimodal Vision QA screenshots, deploys live PR previews, and opens Draft pull requests.
- **Blind Code Reviewers** audit every pull request independently across security, simplicity, and product impact, fixing or rejecting weak diffs and marking only CI-green PRs Ready for Human Merge.
- **Coordinator** answers teammates across three latency lanes, reconciles conflicting opinions, and routes every sensitive action through deterministic policy gates and your Approval Inbox.

![GhostTeam Control Plane and Approval Inbox showing the Autonomous Pipeline & Spend ops strip and live Telegram HTML preview](docs/screenshots/approval-inbox-hero.png)

## Companion Project: GhostBook

GhostTeam is the execution half of a two-repository open-source stack paired with [GhostBook](https://github.com/wjkoh/ghostbook).

| Layer | Repository | Responsibility |
| --- | --- | --- |
| **Context Layer** | [wjkoh/ghostbook](https://github.com/wjkoh/ghostbook) | Git-canonical Master Book, versioned Markdown chapters, entity Knowledge Graph in `ONTOLOGY.json`, and Streamable HTTP MCP server. |
| **Execution Layer** | [wjkoh/ghostteam](https://github.com/wjkoh/ghostteam) | Team-facing Telegram, email, calendar, meeting audio, GitHub issue triage, blind multi-persona review, and Approval Inbox daemon. |

When paired over MCP, GhostTeam observes meetings, group discussions, and GitHub activity, compiles verified decisions into GhostBook chapters and `ONTOLOGY.json` with attributed Git commits, and cites exact GhostBook section links in every reply. GhostTeam also runs standalone with its embedded SQLite memory when no GhostBook URL is configured.

## What GhostTeam Does for Your Team

- **Autonomously Gardens Your Context Layer:** Continuously absorbs video calls, audio files, Telegram group discussions, inbound emails, and GitHub issues, compiles verified decisions into GhostBook chapters and `ONTOLOGY.json` with attributed Git commits, retires stale notes, and surfaces conflicting teammate opinions side by side in the Approval Inbox.
- **Writes and Tests Code Across Your Codebases:** Turns GhostBook spec updates, runtime errors, teammate product requests, and labeled GitHub issues into real code and deterministic tests inside isolated Cloud Run or Docker sandboxes, verifying builds, visual QA screenshots, and pre-push secret scans before opening Draft PRs under a dedicated GitHub App bot identity.
- **Joins Video Calls Automatically:** Attends invited Google Meet, Zoom, and Microsoft Teams calls from `.ics` calendar invites or `/join` via Recall.ai, captures speaker-attributed audio and in-meeting chat, feeds takeaways straight into GhostBook gardening, and drafts participant debriefs.
- **Ingests Local Audio Recordings:** Accepts `.m4a`, `.mp3`, `.wav`, and `.ogg` files via `ghostteam upload-audio`, the read-only `ghostteam watch-audio` folder daemon, or Telegram voice notes, slices long recordings automatically, transcribes multimodally, and isolates personal audio under `uploader_only` ACLs.
- **Answers Team Questions in Three Lanes:** Replies to bare greetings in under 50 ms at zero LLM spend, serves everyday grounded Q&A on `GEMINI_HELIUM_MODEL`, and routes deep multi-document audits to `GEMINI_NEON_MODEL` with per-turn timeouts and automatic fallback.
- **Creates, Ingests, and Scopes GitHub Issues:** Proposes evidence-backed issues from GhostBook changes, runtime telemetry, and teammate feedback, ingests human-opened issues into memory, posts codebase-grounded scoping scorecards, and flags or closes obsolete backlog items.
- **Reviews, Fixes, Rejects, or Marks PRs Ready for Human Merge:** Deploys per-PR Cloud Run UI previews, waits for GitHub Actions CI, runs three isolated blind code reviewers, dispatches automatic fix rounds on actionable findings, auto-closes rejected or stale pull requests, and marks only CI-green, vetted PRs Ready for Review in your Approval Inbox for final human merge.
- **Meets Teams Across Channels:** Connects through Telegram and Email today, with native Slack and Google Chat support for Google Workspace planned next on the same policy layer.

## Architecture and Guardrails

- **Zero-CGO Single Binary:** Compiles to one static Go binary using `modernc.org/sqlite` in WAL mode with zero external runtime dependencies and runs cleanly inside a 512 MiB memory ceiling.
- **Fail-Closed Policy Engine:** Routes every outbound Telegram message, email, webhook, and GitHub write through `internal/policy.Engine` and visibility guards. Silent observer groups, `never_dm_observer_only` users, daily rate caps, snooze windows, per-user meeting ACLs, and `/pause` hold deterministically at the server layer.
- **Blind Multi-Persona Reviews:** Gates GhostBook updates through two blind editorial auditors and autonomous pull requests through three blind code reviewers with deterministic Go quorum aggregation, hard-veto safety, and per-persona spend telemetry.
- **Standards-Native MCP and A2A v1.0:** Serves a scoped, data-only Streamable HTTP `/mcp` endpoint for private meeting export and approvals alongside an official A2A v1.0 `/a2a` endpoint with per-user isolated task storage.
- **Configurable Domain Invariants:** Lets teams declare their own architectural, security, or operational guardrails in `whitelist.json` under `domain_invariants` with zero domain rules hardcoded in Go.
- **Cloud-Agnostic Secret Contract:** Resolves every secret from direct environment variables, `<KEY>_FILE` secret mounts, or `$CREDENTIALS_DIRECTORY/<KEY>`, and enforces a fail-closed `.git/hooks/pre-push` secret and deny-list scanner inside coding workers.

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
