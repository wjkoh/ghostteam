# Event-Driven Knowledge and Human-Triggered Development Plan

Created: Thursday, December 17, 2026 at 5:30 PM PST

This plan transitions GhostTeam from clock-driven background goal spinning to a strictly event-driven knowledge system with human-triggered autonomous software development.

## 1. Problem Statement and Production Evidence

Live production telemetry on `2026-12-17` and `2026-12-18` revealed that background `goal_supervisor` `agent_turn` loops consumed roughly 85 to 90 percent of total LLM spend while producing zero deliverables:

- **Cost Concentration:** `agent_turn` spent \$15.47 across 242 calls and 10.43M prompt tokens on `2026-12-17`, followed by \$5.70 across 97 calls and 3.80M prompt tokens during the first 83 minutes of `2026-12-18`. All event-driven knowledge work and blind editorial reviews combined cost \$2.42.
- **Root Cause:** 51 promoted goals accumulated in SQLite with zero deduplication. Because `goal_supervisor.go` keeps `nextStatus = "active"` whenever `goal.TicketID == ""`, promoted `[builder]`, `[coordinator]`, `[compiler]`, and `[scout]` goals never completed and ran 6 to 8 read-only `search_book` turns per cooldown cycle indefinitely.

## 2. Target Operating Model

| Pipeline | Trigger | Output | Cost When Idle |
| :--- | :--- | :--- | :--- |
| **Knowledge Upkeep** | Recall.ai meeting end, Telegram group messages and PDFs, Resend emails, human Master Book commits, DM questions | Verified Master Book briefings, surgical patches under blind `enforce` editorial gate, private working notes, and DM answers | **\$0.00** |
| **Backlog and Codebase Triage** | Change-triggered `RunAutonomousSelfImprovement` when new errors, book friction, or open tickets appear | Product milestones and TODOs stay in Master Book chapters via event-driven compilation, while vetted engineering PR proposals land as 1-tap `self_improve_pr` cards in the Approval Inbox with zero unprompted PRs | **\$0.00** |
| **Full-Auto Code Development** | Explicit human trigger only: 1-tap Approval Inbox click, Telegram admin request, `/mcp` `submit_dev_task`, or `/a2a` `tasks/send` | Cloud Run `:v10` coding and tests, pre-push leak guard, bot-authored Ready-for-Review PR, blind 3-persona diff review, human comment fixes, and auto-rebase | **\$0.00** |

## 3. Exact Code and Configuration Changes

### 3.1 `wjkoh/ghostteam` Codebase

1. **Add Opt-In Flag in `internal/config/config.go`:** Add `EnableAutonomousGoalLoops bool` serialized as `enable_autonomous_goal_loops`, defaulting to `false`.
2. **Add Daily Op Spend Query in `internal/store/usage.go`:** Add `GetDailyLLMOpSpendUSD(ctx, dayUTC, op)` reading `estimated_usd` from `llm_usage_daily` so background `agent_turn` loops enforce a deterministic \$2.00/day ceiling.
3. **Deduplicate Promoted Goals on Insert in `internal/orchestrator/compiler.go`:** Before calling `store.UpsertGoal` for a `promoted_tasks` item, normalize the title and skip insertion if an active or recently completed goal already matches the same normalized title.
4. **Stop Clock-Driven Goal Spinning in `internal/orchestrator/goal_supervisor.go` and `internal/orchestrator/agent_tools.go`:**
   - Keep Steps 0 through 0d unchanged on the 15-minute supervisor tick: Book Guardian commit watch, Telegram group roster refresh, Passive Group Digest sweep, Cloud Run and PR Review Gate reconciliation, Signal-Gated Self-Improvement, and Daily SQLite Backup.
   - Return immediately after `/board` ticket sync whenever `!o.wl.EnableAutonomousGoalLoops`, skipping both promoted goals and `/board` ticket `agent_turn` loops so idle spend stays \$0.00.
   - Guard the opt-in path (`EnableAutonomousGoalLoops == true`): skip `[builder]` and `[coordinator]` non-ticket goals, pass `maxTurns = 3` instead of hardcoded `8` in `agent_tools.go` for non-ticket promoted goals, auto-complete non-ticket goals after one pass, and halt background loops once `GetDailyLLMOpSpendUSD(ctx, dayUTC, "agent_turn") >= 2.00`.
5. **Safe Open-Source Defaults in `examples/whitelist.example.json`:** Set `"enable_autonomous_goal_loops": false` and `"self_improve_require_approval": true`.
6. **Update Two Legacy Goal-Loop Tests in `internal/orchestrator/orchestrator_test.go`:** Explicitly set `wl.EnableAutonomousGoalLoops = true` in the two legacy tests exercising opt-in supervisor goal loops at lines 1167 and 1629 while adding new tests asserting the default event-driven path.

### 3.2 Private Ops Repository Configuration

1. Update your private ops `whitelist.json` with:
   - `"enable_autonomous_goal_loops": false`
   - `"self_improve_require_approval": true`
2. Sync the updated `whitelist.json` to `/etc/ghostteam/whitelist.json` on your production VM.

### 3.3 One-Time Production SQLite Hygiene

1. Archive existing active non-ticket promoted goals (`WHERE status = 'active' AND ticket_id = ''`) to `status = 'completed'` with note `archived: switched to event-driven mode`.
2. Mark any stale approval cards for already-merged PRs as `approved`.

## 4. Complete Offline Test Plan

All offline verification runs deterministically with zero network calls and \$0.00 API spend:

| Test Case | File | Assertion |
| :--- | :--- | :--- |
| **`TestSupervisorDefaultEventDrivenSkipsGoalSpinning`** | `internal/orchestrator/corner_cases_test.go` | With default `EnableAutonomousGoalLoops == false` and active promoted goals present, `RunSupervisorTick` still runs Book Guardian, Group Digest, and PR Reconciler while reporting `GoalsWorked == 0` and zero `agent_turn` calls. |
| **`TestSelfImproveRequireApprovalBlocksAutoDispatchUntilHumanApproves`** | `internal/orchestrator/self_improve_test.go` | With `SelfImproveRequireApproval == true`, `RunAutonomousSelfImprovement` queues a `self_improve_pr` approval card with zero Cloud Run dispatches; approving the card dispatches the worker cleanly. |
| **`TestOptInGoalLoopAutoCompletesSinglePassSkipsBuilderAndEnforcesBudget`** | `internal/orchestrator/corner_cases_test.go` | Even when `EnableAutonomousGoalLoops == true`, a non-ticket `[builder]` goal is skipped, a non-ticket `[scout]` goal transitions to `completed` after one bounded 3-turn pass, and a \$2.00+ `llm_usage_daily` `agent_turn` total halts further background loops. |
| **`TestCompilerDeduplicatesPromotedGoals`** | `internal/orchestrator/corner_cases_test.go` | Compiling two sources that propose the same normalized `promoted_tasks` title creates only one goal row instead of duplicates. |
| **Full Regression Suite** | Entire repo | `PYTHONPATH=deploy/worker python3 -m unittest -v deploy/worker/test_agent_runner.py`, `direnv exec . task lint`, `direnv exec . task test` (`go test -race -count=1 ./...`), `direnv exec . task validate WHITELIST=examples/whitelist.example.json`, `direnv exec . task build:linux`, and the CI secret firewall grep. |

## 5. Complete Deployment and Live Verification Plan

### Phase 1: Code Rollout First via Option B

1. Commit and push verified code and tests to `main` on `wjkoh/ghostteam`.
2. Confirm GitHub Actions `CI` passes and publishes the new commit to rolling release tag `main-latest`.
3. Update `whitelist.json` in your private ops repository (`self_improve_require_approval: true`, `enable_autonomous_goal_loops: false`), commit, push, and install to `/etc/ghostteam/whitelist.json` on the production VM.

### Phase 2: Atomic VM Pull and SQLite Hygiene

1. Trigger or wait for `ghostteam-update.timer` on the production VM to pull the new `main-latest` binary (which honors `enable_autonomous_goal_loops: false`), verify SHA-256, and restart cleanly.
2. Run the idempotent SQLite cleanup on `/var/lib/ghostteam/ghostteam.db` archiving all active non-ticket goals (`WHERE status = 'active' AND ticket_id = ''`) and clearing stale merged-PR approval cards.
3. Confirm `ghostteam.service` is `active` and `/readyz` returns `ready`. Deploying the new binary before clearing goals ensures neither the 3 open `/board` tickets nor any new meeting triggers another `agent_turn` spin on the old binary.

### Phase 3: Live Verification and 24-Hour Soak Checks

1. **Immediate Check:** Verify `CURRENT_SHA` matches `main`, `ghostteam.service` is `active`, `/readyz` returns `ready`, and `SELECT COUNT(*) FROM goals WHERE status='active' AND ticket_id=''` returns `0`.
2. **30-Minute Idle Soak:** Inspect two consecutive 15-minute `supervisor tick finished` logs in `journalctl` and confirm `goals_worked=0` and zero new `agent_turn` rows during idle windows.
3. **24-Hour Spend Check:** Verify `llm_usage_daily` shows `agent_turn` idle spend near \$0.00 while event-driven meeting transcriptions, group digests, and Master Book updates continue firing normally.
4. **Human-Triggered Dev Check:** Confirm the next `self_improve_pr` proposal lands as a pending card on the admin dashboard with zero unrequested GitHub PRs until a human clicks Approve.

## 6. Rollback Plan

- **Instant Config Rollback:** Flip `enable_autonomous_goal_loops` to `true` or `self_improve_require_approval` to `false` in `/etc/ghostteam/whitelist.json` and run `sudo systemctl restart ghostteam.service`.
- **Automatic Binary Rollback:** If the new binary fails `/readyz`, `ghostteam-pull-update.sh` automatically restores `/usr/local/bin/ghostteam.prev`, restarts `ghostteam.service`, and tombstones the failing SHA. Zero schema changes are introduced by this rollout.
