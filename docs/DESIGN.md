# GhostDesk Architecture and Phase 1 Design

Created: Wednesday, December 16, 2026 at 2:30 PM PST

## 1. Architecture Overview

GhostDesk pairs a Git-audited Ghostbook instance with a 24/7 single-binary Go worker pool behind one Telegram bot and one Resend email address.

1. **Ingress Layer:** Telegram Bot API polling or webhook plus Resend inbound email webhook at `POST /webhooks/resend`.
2. **Policy Gate (`internal/policy`):** Deterministic fail-closed evaluator checking `whitelist.json`, silent group locks, `never_dm_observer_only` blocks, natural-language snooze windows, daily proactive DM ceilings, length caps, and global `/pause`.
3. **State Store (`internal/store`):** Pure-Go SQLite WAL storing inbound events, open gap tickets, admin approval queue items, daily outbound rate limits, user snooze windows, runtime pause state, and human edit trajectories for future recursive self-improvement.
4. **Two-Tier Model Interfaces (`internal/orchestrator`):**
   - `DecisionGate` abstracts fast single-pass classification for intent, confidentiality tier, invariant conflict checks, and tone compliance.
   - `Synthesizer` abstracts multimodal extraction, voice-note transcription, 3-line summaries, cited chapter patches, and staging code drafts.
5. **Four Internal Workers (`internal/orchestrator`):**
   - **Scout:** Consumes silent group events, checks Ghostbook before asking humans, and enriches open gaps from public registries.
   - **Interviewer:** Picks open tickets and dispatches bounded 1:1 Telegram questions with inline buttons, respecting admin approval for flagged executives.
   - **Compiler:** Processes teammate replies and forwarded emails into Ghostbook diffs and 60-second summaries, halting on invariant contradictions.
   - **Builder:** Prepares staging branches for downstream repositories only after automated verification passes.

## 2. Safety Invariants Enforced in Code

- Sending any Telegram message to a chat listed in `silent_group_chats` fails with `ErrSilentGroupWriteBlocked`.
- Sending any Telegram DM to a `never_dm_observer_only` user fails with `ErrUserNeverDM`.
- Proactive outreach to `verified_inbound`, `sponsor_only`, or unknown users fails closed.
- Outbound emails to domains outside `allowed_email_domains` downgrade to `draft_only` inside the admin approval queue.
- Global `/pause` immediately rejects all outbound dispatches except `pilot_admin` control confirmations.
