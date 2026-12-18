# Autonomous Engineering, Cloud Portability, and MCP/A2A Upgrade Plan

Created: Thursday, December 17, 2026 at 5:05 PM PST

This document covers the architecture, deterministic test plan, live rollout procedure, and rollback steps for the GhostTeam net-positive upgrade bundle.

## 1. Delivered Capabilities

| Capability | Primary Files | Behavior |
| :--- | :--- | :--- |
| **Human PR Review-Reply and Auto-Rebase** | `internal/builder/pr_review.go`, `internal/orchestrator/pr_review_gate.go` | Transitions blind-approved PRs into `awaiting_human`, watches configured reviewers for new comments or `CHANGES_REQUESTED`, auto-dispatches Cloud Run or Docker fix workers, auto-rebases on `dirty` merge conflicts, enforces a \$2.00 per-PR spend cap, and auto-closes untouched PRs after 7 days. |
| **GhostBook Friction Signal Intake** | `internal/orchestrator/self_improve.go` | Feeds recent `editorial_gate_halted`, `surgical_patch_failed`, and `patch_chapter` friction trajectories into autonomous discovery so book tooling pain drives targeted `ghostbook` PRs. |
| **Scoped User Tokens and Private Export ACL** | `internal/store/store.go`, `internal/store/user_tokens.go`, `internal/store/audio_ingests.go`, `internal/store/meetings.go`, `cmd/ghostteam/main.go` | Adds SHA-256 hashed `user_api_tokens` (`ghostteam token mint` and `revoke`), additive `owner_user_id` and `visibility` columns (`user_version = 16`), immutable uploader ownership, deterministic attendee/owner ACL checks, and owner-triggered raw transcript scrubbing. |
| **Unified MCP and A2A TaskService** | `internal/app/mcp_a2a.go` | Exposes Streamable HTTP MCP at `POST /mcp` (`list_my_meetings`, `get_my_meeting_bundle`, `list_my_private_notes`, `ack_private_export`, `submit_dev_task`, `get_dev_task_status`, `reply_dev_task`, `cancel_dev_task`, `list_dev_tasks`) alongside A2A Discovery (`GET /.well-known/agent.json`) and JSON-RPC (`POST /a2a` for `tasks/send`, `tasks/get`, `tasks/cancel`) backed by SQLite `dev_tasks`. |
| **Cloud-Agnostic Non-GCP Fallbacks** | `internal/cloudrun/docker_runner.go`, `internal/vertex/client.go`, `internal/vertex/synthesizer.go` | Adds `DockerJobRunner` implementing `cloudrun.JobRunner` via `docker run --rm` with `GHOSTTEAM_DOCKER_WORKER_IMAGE`, plus Gemini Developer Files API upload fallback for files over 12 MiB when `MEDIA_GCS_BUCKET` is unset. |
| **Worker Pre-Push Leak Guard (`:v10`)** | `deploy/worker/agent_runner.py`, `deploy/worker/test_agent_runner.py` | Installs a fail-closed `.git/hooks/pre-push` hook blocking hardcoded secrets and operator-configured `PUBLIC_REPO_DENY_PATTERNS` before `git push`. |

## 2. Complete Offline Test Plan

Run all offline deterministic checks at \$0.00 API spend before every push:

```bash
# 1. Worker pre-push secret and PII leak-guard unit tests (including real git push rejection)
PYTHONPATH=deploy/worker python3 -m unittest -v deploy/worker/test_agent_runner.py

# 2. Go formatting, vet, race-detector suite across every package, config validation, and static Linux build
direnv exec . task lint
direnv exec . task test
direnv exec . task validate WHITELIST=examples/whitelist.example.json
direnv exec . task build:linux

# 3. CI secret firewall regex scan
git grep -En '(whsec_[A-Za-z0-9+/]{16,}|github_pat_[A-Za-z0-9_]{20,}|ghp_[A-Za-z0-9]{20,}|AIza[0-9A-Za-z_-]{30,}|re_[A-Za-z0-9_]{20,}|BEGIN (RSA|OPENSSH|EC) PRIVATE KEY)' -- ':!.github/workflows/ci.yml'
```

### Key Regression Suites Verified

- **PR Human Collaboration, Rebase, Spend Cap, and Sweeper:** `TestPRReviewGateHumanFeedbackAutoRebaseAndStaleSweeper`, `TestPRReviewGatePerPRSpendCapHaltsFurtherAutoDispatches`.
- **SQLite Additive Migrations, Token Scopes, and Private ACL:** `TestStoreMigrationsMetricsGoalsApprovalsAndEmails` (`user_version = 16`), `TestUserAPITokensACLAndDevTasks`.
- **MCP Private Export and A2A Dev Tasks:** `TestMCPPrivateExportAndA2ADevTaskEndpoints` (verifies `401` fail-closed auth, cross-user `uploader_only` denial, `dev_task` scope enforcement, repo allowlist enforcement, and Agent Card zero-PII output).
- **Cloud-Agnostic Fallbacks:** `TestDockerJobRunnerDispatchAndResultRead`, `TestUploadMediaToGeminiFilesFallback`.
- **Worker Leak Guard:** `TestPrePushLeakGuard` (built-in secret regexes, case-insensitive operator deny list, deletion non-trigger, and live bare-repo `git push` hook block).

## 3. Production Deployment Plan

### Step A: Cloud Run Worker `:v10` and Private Deny-List Secret

1. Store the operator-specific comma-separated deny-list in GCP Secret Manager as `ghostteam-public-repo-deny-patterns` and grant `roles/secretmanager.secretAccessor` to the worker service account.
2. Update the Cloud Run Job to `:v10` and mount `PUBLIC_REPO_DENY_PATTERNS=ghostteam-public-repo-deny-patterns:latest`.

### Step B: Rolling Daemon Release via Option B Pull Updater

1. Push verified commit to `main` on `wjkoh/ghostteam`.
2. Confirm GitHub Actions `CI` passes and publishes `ghostteam-linux-amd64` plus `.sha256` to tag `main-latest`.
3. Within two minutes, `ghostteam-update.timer` on the production VM pulls `main-latest`, verifies SHA-256, backs up the prior binary to `.prev`, restarts `ghostteam.service` gracefully under `TimeoutStopSec=95s`, runs idempotent additive migrations v6 through v16, and validates `http://127.0.0.1:8090/readyz` returns `ready`.

### Step C: Live Smoke Verification

1. Confirm `GET https://<public-host>/readyz` returns `ready`.
2. Confirm `GET https://<public-host>/.well-known/agent.json` returns valid Agent Card JSON with zero PII.
3. Confirm unauthenticated `POST https://<public-host>/mcp` and `POST https://<public-host>/a2a` return HTTP `401`.
4. Confirm `ghostteam.service` and `ghostteam-update.timer` show `active` with zero error spikes in `journalctl`.

## 4. Rollback Plan

- **Binary Rollback (Automatic or Manual):** If `/readyz` fails after restart, `ghostteam-pull-update.sh` automatically restores `/usr/local/bin/ghostteam.prev`, restarts `ghostteam.service`, and tombstones the bad SHA. Because SQLite migrations v6 through v16 are strictly additive, rolling back to the previous binary requires zero schema teardown.
- **Cloud Run Worker Rollback:** Run `gcloud run jobs update ghostteam-worker --image=...:v9` to revert immediately to the previous worker image.
- **Token Emergency Kill Switch:** Run `ghostteam token revoke --db /var/lib/ghostteam/ghostteam.db --hash <prefix>` or issue `/pause` in Telegram to halt all autonomous dispatch fail-closed.
