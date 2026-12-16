# GhostDesk Architecture and Design

Created: Wednesday, December 16, 2026 at 2:30 PM PST · Updated: Wednesday, December 16, 2026 at 3:07 PM PST

## 1. Architecture Overview

GhostDesk pairs a Git-audited Ghostbook instance with a 24/7 single-binary Go worker pool behind one unified front door: a Telegram bot, a Resend email inbox, and a zero-OAuth iMIP calendar identity on that same email address.

1. **Ingress Layer:** Telegram Bot API polling or webhook including `getFile` voice-note download, Resend inbound email webhook at `POST /webhooks/resend`, and iMIP `.ics` calendar invites arriving on the same Resend route.
2. **Policy Gate:** Deterministic fail-closed evaluator in `internal/policy` checking `whitelist.json`, dynamic OTP-onboarded colleagues, silent group locks, `never_dm_observer_only` blocks, natural-language snooze windows, daily proactive DM ceilings, character caps, and global `/pause`.
3. **State Store:** Pure-Go SQLite WAL in `internal/store` storing inbound events, open gap tickets, admin approval queue items, daily outbound rate limits, user snooze windows, OTP onboarding requests, dynamic verified colleagues, persisted daily enrichment spend, runtime pause state, and human edit trajectories.
4. **Two-Tier Vertex AI Layer:** Keyless GCE workload-identity adapters in `internal/vertex` implementing `DecisionGate` on Gemini Decision 2 above deterministic guardrails and `Synthesizer` on Gemini 4 Neon for 3-line email summaries and multimodal voice transcription.
5. **Four Internal Workers:**
   - **Scout:** Observes silent group events, searches Ghostbook before asking humans, and enriches open gaps from SEC, MAS, ACRA, OFAC, and Bright Data behind an atomic daily USD budget ceiling in SQLite.
   - **Interviewer:** Dispatches bounded 1:1 Telegram questions with inline buttons, supports 20-second colleague onboarding via 6-digit corporate email OTP plus one-tap approver confirmation, and honors executive approval and holiday snooze rules.
   - **Compiler:** Transcribes voice notes, processes forwarded emails and meeting transcripts into 60-second 3-line summaries, syncs `/board`, and writes cited Ghostbook diffs while halting on invariant contradictions.
   - **Builder:** Delegates heavy CI verification, optional PR auto-approval via a separate reviewer token, staging-only rollout, and post-deploy live plus soak tests to GitHub Actions so the daemon stays within 512M RAM.

## 2. First-Class Integrations: Calendar-as-a-Service and Meetings

Calendar and meeting ingress carry the same operational importance as Telegram and email while keeping personal employee mailboxes air-gapped.

### 2.1 Zero-OAuth Calendar-as-a-Service via iMIP over Resend

Instead of requesting OAuth tokens into employees' personal Google Workspace or Microsoft Exchange calendars, GhostDesk treats its dedicated Resend address as a full iMIP calendar participant under RFC 5545 and RFC 6047:

- **Inbound Invites and Updates:** Teammates invite the agent email address from Google Calendar, Outlook, or Apple Calendar. Resend posts the `.ics` payload containing `UID`, `SEQUENCE`, `DTSTART`, `DTEND`, `ORGANIZER`, `ATTENDEE` list, and any Google Meet or Zoom URL to `/webhooks/resend`.
- **Automatic Green-Checkmark RSVPs:** GhostDesk persists the meeting in SQLite and sends an iMIP `METHOD:REPLY` email back to the `ORGANIZER` with `Content-Type: text/calendar; method=REPLY`, matching `UID` and `SEQUENCE`, and `PARTSTAT=ACCEPTED`, `TENTATIVE`, or `DECLINED`. Both Google Calendar and Microsoft Outlook process this reply automatically and update the host's attendee status.
- **Outbound Scheduling and Feed:** GhostDesk can propose or cancel meetings via `METHOD:REQUEST` and `METHOD:CANCEL` behind the policy and approval gate, and expose a tokenized read-only `/calendar.ics` feed for team subscription.
- **Boundary Enforcement:** Invites from non-allowlisted external domains downgrade to admin review rather than auto-accepting. Global `/pause` immediately halts outbound calendar replies.

### 2.2 Meeting Intelligence Integration

Meeting capture layers cleanly onto the same email and calendar pipeline without running headless browsers on the 512M VM:

- **Phase 1 and 2 Transcript Drop-In:** Forwarded Google Meet Gemini Notes, Zoom AI Companion recaps, or exported transcripts arrive at the Resend inbox, pass through `DecisionGate`, update `/board`, and write cited Ghostbook patches at \$0/hr with zero visible recording bot in executive calls.
- **Optional Live Silent Observer via Recall.ai:** When live joining is enabled, GhostDesk reads the Meet or Zoom URL from an accepted `.ics` invite or an explicit `/join` command and dispatches a silent Recall.ai bot over REST API. Recall.ai delivers speaker-attributed transcripts or post-call audio plus active-speaker timestamps via webhook for Gemini 4 Neon synthesis.
- **Meeting Governance Invariants:** Live meeting bots remain strictly opt-in per session, muted on audio, and gated by `pilot_admin` approval whenever external attendees or `never_dm_observer_only` executives appear on the invite roster.

## 3. Safety Invariants Enforced in Code

- Sending any Telegram message to a chat listed in `silent_group_chats` fails with `ErrSilentGroupWriteBlocked`.
- Sending any Telegram DM to a `never_dm_observer_only` user fails with `ErrUserNeverDM` and can never be overridden by dynamic onboarding records.
- Proactive outreach to `verified_inbound`, `sponsor_only`, or unknown users fails closed.
- Outbound emails to domains outside `allowed_email_domains` downgrade to `draft_only` inside the admin approval queue.
- Builder targets outside the configured `BUILDER_STAGING_TARGET` fail with `ErrStagingTargetMismatch`, and branch names must match `staging/*` or `agent/*`.
- Global `/pause` immediately rejects all outbound Telegram dispatches, outbound emails, and autonomous staging deploys except `pilot_admin` control confirmations.
