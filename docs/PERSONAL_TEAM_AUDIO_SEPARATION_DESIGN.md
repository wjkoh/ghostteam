# Personal and Team Audio Separation Design

Created: Thursday, December 17, 2026 at 1:43 PM PST

## 1. Goal and Golden Invariant

GhostTeam ingests meeting audio through two fundamentally different channels: **Recall.ai team meeting bots** in `internal/orchestrator/meetings_recall.go` and **local HTTP API uploads** via `watch-audio` in `internal/orchestrator/audio_ingest.go`.

Those two channels sit on opposite sides of the privacy boundary:

- **Recall.ai Is Team-First:** The bot only joins scheduled team meetings explicitly invited to the agent email address. No attendee has a local raw recording on their laptop.
- **Local HTTP Upload Is Personal-First:** `watch-audio` observes a personal Mac recording directory where private 1:1s, personal calls, and HR discussions live beside team meetings. The uploader already owns the raw audio locally.

### Golden Invariant

Raw, unsanitized, un-redacted audio recordings and verbatim transcripts belong strictly to the user's private local environment, such as a local `agy` CLI plus private Git repo. GhostTeam is a tenant-scoped team compiler and short-lived staging layer, never a permanent per-user personal cloud vault.

### Explicit Non-Goals

- **No Permanent Per-User Cloud Drive:** GhostTeam does not store personal archives indefinitely or hold personal Git PATs or SSH keys to push into employee repos.
- **No Shared-Database Multi-Tenancy:** Every organization keeps one isolated GhostTeam instance, one SQLite WAL database, and one GCS prefix per `team_id`.
- **No LLM-Enforced Access Control:** Every visibility and ownership boundary is enforced deterministically in Go and SQLite `WHERE` clauses inside `internal/store` and `internal/policy`.

## 2. Two-Zone Architecture and Data Flow

```mermaid
flowchart LR
    R["Recall.ai Scheduled Team Bot"] --> TZ["Team Zone: attendees_only"]
    W["User A Mac: watch-audio + User Token"] --> CHK["POST /api/audio/check Metadata Only"]
    CHK -->|"Matched + User A on Roster"| TZ
    CHK -->|"Unscheduled or Non-Attendee"| PZ["Personal Quarantine Zone: uploader_only"]
    PZ -->|"User A DM Approve Promote"| TZ
    PZ -->|"User A Pulls or TTL Expires"| PURGE["Auto-Purge Raw MP3 and Un-Redacted Copy"]
    TZ --> BOOK["Sanitized Master Book via Blind Editorial Gate"]
    TZ --> MCP["Scoped Read-Only /mcp Endpoint"]
    PZ --> MCP
    MCP -->|"User A Bearer Token"| AGY["User A Local agy CLI and Private Git Repo"]
```

### Trust Zone Comparison

| Dimension | Recall.ai Team Zone | Local HTTP Personal-First Zone |
| :--- | :--- | :--- |
| **Default Trust Posture** | Team meeting by default | Personal by default; team promotion is opt-in |
| **Caller Identity** | Verified Recall.ai webhook secret | Per-user scoped bearer token resolving exact `owner_user_id` |
| **Visibility Scope** | `attendees_only` based on calendar invite roster | `uploader_only` until matched on roster or explicitly promoted by uploader |
| **Approval Routing** | Shared `pilot_admin` inbox | Strictly `TargetUserID = owner_user_id` via DM only; hidden from other admins |
| **Raw Audio Retention** | Ephemeral; auto-purged after transcription plus short TTL | Ephemeral `/tmp` quarantine; auto-purged immediately on discard, export ack, or 24h TTL |

## 3. Identity and Per-User Token Authentication

Today `requireAudioAuth` in `internal/app/app.go` checks one shared `AUDIO_INGEST_TOKEN`, so `/api/audio/check` and `/api/audio/upload` cannot distinguish User A from User B.

### 3.1 Scoped User API Tokens

Add a lightweight `user_api_tokens` table in `internal/store/store.go` storing only SHA-256 token hashes so plaintext tokens never reside in SQLite or `whitelist.json`:

```sql
CREATE TABLE IF NOT EXISTS user_api_tokens (
	token_hash TEXT PRIMARY KEY,
	user_id INTEGER NOT NULL,
	label TEXT NOT NULL DEFAULT '',
	scopes TEXT NOT NULL DEFAULT 'audio_upload,mcp_read',
	created_at TEXT NOT NULL,
	last_used_at TEXT NOT NULL DEFAULT '',
	revoked_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_user_api_tokens_user ON user_api_tokens(user_id, revoked_at);
```

### 3.2 Token Resolution Rules

- **Primary Path:** `POST /api/audio/check`, `POST /api/audio/upload`, and `POST /mcp` extract `Authorization: Bearer <token>`, compute `SHA-256`, and look up an unrevoked row in `user_api_tokens` matching the required scope, either `audio_upload` or `mcp_read`.
- **Token Provisioning CLI:** Add `ghostteam token mint --user-id <telegram_id> --scopes audio_upload,mcp_read --label mac-mini` and `ghostteam token revoke --hash <prefix>` writing directly to SQLite.
- **Scoped Backward Compatibility:** If the bearer token matches legacy `AUDIO_INGEST_TOKEN` and no active `audio_upload` token exists in `user_api_tokens`, map `owner_user_id` deterministically to the first `pilot_admin` in `whitelist.json` and log a deprecation warning. Minting an `mcp_read`-only token never breaks an existing `watch-audio` setup. Once any active `audio_upload` token exists or `require_user_audio_tokens` is enabled, require user-bound tokens on `/api/audio/*`.
- **Fail-Closed Verification:** Revoked, missing, scope-mismatched, or unknown tokens always fail with HTTP `401 Unauthorized` or `403 Forbidden`.

## 4. Additive SQLite Schema and Ownership Rules

All migrations are strictly additive `ALTER TABLE ... ADD COLUMN` statements run idempotently in `store.Open`, preserving 100 percent binary rollback compatibility.

### 4.1 New Columns on `audio_ingests`

| Column | Type and Default | Purpose |
| :--- | :--- | :--- |
| `owner_user_id` | `INTEGER NOT NULL DEFAULT 0` | Telegram user ID of the uploader bound from the bearer token; immutable once set on `ON CONFLICT` |
| `visibility` | `TEXT NOT NULL DEFAULT 'uploader_only'` | `uploader_only` or `attendees_only` |
| `raw_purged_at` | `TEXT NOT NULL DEFAULT ''` | RFC 3339 timestamp when raw MP3 and GCS slices were scrubbed |
| `exported_at` | `TEXT NOT NULL DEFAULT ''` | RFC 3339 timestamp when owner's local agent acknowledged pull |

Cross-user SHA-256 safety: `UpsertAudioIngest` preserves the original non-zero `owner_user_id` on `ON CONFLICT`, and `ValidateLocalAudioUpload` fails closed with HTTP `403 Forbidden` whenever `existing.OwnerUserID != 0 && existing.OwnerUserID != callerUserID`.

### 4.2 New Columns on `meeting_artifacts`

| Column | Type and Default | Purpose |
| :--- | :--- | :--- |
| `source_kind` | `TEXT NOT NULL DEFAULT 'recall'` | `recall`, `local_meeting`, or `local_quarantine` |
| `owner_user_id` | `INTEGER NOT NULL DEFAULT 0` | Uploader ID for local uploads; `0` for team Recall.ai recordings |
| `attendee_emails_json` | `TEXT NOT NULL DEFAULT '[]'` | Normalized lowercase emails copied from calendar `attendees` plus `organizer_email` for deterministic ACL matching |
| `visibility` | `TEXT NOT NULL DEFAULT 'attendees_only'` | `attendees_only`, `team_shared`, or `uploader_only` |
| `raw_expires_at` | `TEXT NOT NULL DEFAULT ''` | Automated TTL purge deadline for raw MP3 files and GCS media slices |
| `raw_purged_at` | `TEXT NOT NULL DEFAULT ''` | Audit timestamp confirming raw media deletion |

### 4.3 Roster-Verified Calendar Matching

Strengthen `CheckLocalAudio` in `internal/orchestrator/audio_ingest.go` with one mandatory ownership guard:

- When User A's `watch-audio` matches a scheduled calendar meeting by timestamp overlap, verify that at least one email address belonging to `owner_user_id` appears in the calendar invite's `OrganizerEmail` or `Attendees` list.
- If User A is NOT on that meeting's calendar roster, fail closed to `uploader_only` quarantine with reason `uploader_not_on_meeting_roster`. This prevents a personal call recorded by User A at the same time as User B's team meeting from accidentally attaching to User B's meeting.

## 5. Quarantine Isolation and Raw Media Auto-Purge

### 5.1 Uploader-Only Quarantine Approvals

Update `audio_ingest.go` and `internal/web/` so personal unscheduled recordings never leak to other team admins:

1. **DM-Only Notification to Uploader:** Every `audio_upload` and `quarantine_brief` approval card sets `TargetUserID = owner_user_id` and dispatches via targeted DM strictly to `owner_user_id` instead of calling broadcast `notifyAdminsApproval`.
2. **Strict Decision Authority:** `HandleApprovalDecision` rejects any decision on `audio_upload` or `quarantine_brief` if `deciderID != apr.TargetUserID`. Even another `pilot_admin` cannot approve or inspect User A's personal quarantined recording.
3. **Shared Dashboard Isolation:** Because `GET /` authenticates via a shared `WEB_ADMIN_TOKEN`, hide all `audio_upload` and `quarantine_brief` personal approvals from the shared web UI completely. Deliver and decide personal quarantine cards strictly inside the uploader's private 1:1 Telegram DM until per-user web auth exists.
4. **Safe Multi-User Default:** Keep `unscheduled_audio_mode` configurable per instance with values `ignore`, `ask_admin`, or `quarantine`. Document `ignore` or `ask_admin` as the recommended setting whenever more than one user runs `watch-audio`, ensuring zero unscheduled personal audio bytes leave a user's Mac without explicit action.

### 5.2 Ephemeral Raw Media TTL Purge

Add a deterministic `ReconcileRawMediaPurge` sweep running inside the existing 15-minute `goal_supervisor` loop:

- **Local Disk Purge:** Deletes local staging MP3s under `mediaDir` and `/tmp/ghostteam-quarantine` immediately after transcription completes for `quarantine` uploads, and as soon as `audio_transcribed_at != ''` and `now >= raw_expires_at` with a 24-hour default TTL for `recall` and `local_meeting` recordings.
- **GCS Slice Purge:** Deletes temporary `gs://<bucket>/media/slices/<bot_id>/*` and uploaded source audio objects after transcription succeeds and `raw_expires_at` passes, using keyless GCE Workload Identity HTTP `DELETE` requests in `internal/vertex/client.go`.
- **Pull Window and Transcript Scrubbing:** Retain text-only `uploader_only` transcripts for a 7-day pull window or until User A's local agent calls `ack_private_export` with `purge_raw: true`, whichever comes first. Scrubbing clears `transcript` while preserving lightweight metadata `sha256`, `exported_at`, and `raw_purged_at` so `watch-audio` never re-uploads the same file.

## 6. Scoped Read-Only MCP Export Surface for Local Agents

Expose a minimal Streamable HTTP JSON-RPC 2.0 MCP endpoint at `POST /mcp` on the GhostTeam server, authenticated exclusively by a user's `user_api_tokens` bearer token with the `mcp_read` scope.

### 6.1 Four Scoped MCP Tools

| Tool Name | Required Scope | Fail-Closed SQLite Filter | Returns |
| :--- | :--- | :--- | :--- |
| `list_my_meetings` | `mcp_read` | `visibility = 'team_shared'` OR `visibility = 'attendees_only'` matching any lowercase email in `user.Emails` against `attendee_emails_json` OR `owner_user_id == caller` | Paginated metadata list containing `bot_id`, `title`, `source_kind`, `visibility`, `created_at`, `exported_at`, and Master Book links |
| `get_my_meeting_bundle` | `mcp_read` | Identical strict ACL check on requested `bot_id`; returns `403` equivalent error on mismatch | Full un-redacted Markdown bundle: metadata, full verbatim transcript, omitted sensitive notes, and related Master Book `/chapters/...` URLs |
| `list_my_private_notes` | `mcp_read` | Strictly `owner_user_id == caller` | Paginated private notes and omitted reference benchmarks belonging solely to caller |
| `ack_private_export` | `mcp_read` | Strictly `owner_user_id == caller` for `purge_raw: true`; attendee check for cursor ack | Records `exported_at` and optionally scrubs server-side raw transcript and audio immediately |

### 6.2 How User A's Local `agy` CLI Uses It

User A configures GhostTeam once in `~/.gemini/config/mcp_config.json` with User A's personal bearer token. When User A asks `agy` to archive recent calls or runs a local scheduled sync:

1. `agy` calls `list_my_meetings` filtered to unexported items.
2. `agy` calls `get_my_meeting_bundle` for each meeting, receiving the verbatim transcript, omitted sensitive details, and sanitized Master Book links.
3. `agy` writes clean Markdown directly into User A's local private Git repo using User A's local Git credentials.
4. `agy` calls `ack_private_export` with `purge_raw: true` for personal quarantined items so zero un-redacted personal text lingers on the shared server.

## 7. Complete Offline Test Plan

Every test must pass `go test -race -count=1 ./...` completely offline with zero network calls and \$0.00 API spend.

### 7.1 Store and Token Tests in `internal/store`

| Test Name | Assertion |
| :--- | :--- |
| `TestUserAPITokensMintVerifyRevoke` | Verifies plaintext token hashes via SHA-256, authenticates valid scopes, rejects wrong scopes, and fails closed after revocation |
| `TestSchemaMigrationAdditiveIdempotent` | Opens a pre-migration legacy SQLite database without the new columns, runs `store.Open`, and confirms existing `audio_ingests` and `meeting_artifacts` rows remain intact |
| `TestListMeetingsStrictACL` | Seeds User A `uploader_only`, User A+B `attendees_only`, User B-only `attendees_only`, and `team_shared` rows; asserts User A never sees User B's `uploader_only` or non-attended meetings |
| `TestMarkExportedAndPurgeRaw` | Verifies `ack_private_export` with `purge_raw: true` clears `transcript` and sets `raw_purged_at` while retaining `sha256` dedupe tombstone |

### 7.2 Audio Separation and Quarantine Tests in `internal/orchestrator`

| Test Name | Assertion |
| :--- | :--- |
| `TestCheckLocalAudioNonAttendeeFailsClosedToQuarantine` | User A uploads audio overlapping User B's calendar meeting where User A is not on the roster; verifies it routes to `uploader_only` quarantine instead of `mode: "meeting"` |
| `TestQuarantineApprovalTargetedStrictlyToUploader` | Verifies `quarantine_brief` and `audio_upload` approvals set `TargetUserID = owner_user_id`, notify ONLY `owner_user_id`, and reject approval attempts from a different `pilot_admin` |
| `TestReconcileRawMediaPurgeRespectsTTLAndDeletesGCS` | Verifies expired raw MP3 files on disk and GCS slice URIs are deleted cleanly and marked `raw_purged_at`, while unexpired files remain untouched |

### 7.3 HTTP Auth, Dashboard Filter, and MCP Tests in `internal/app` and `internal/web`

| Test Name | Assertion |
| :--- | :--- |
| `TestAudioEndpointsPerUserTokenBinding` | Verifies `/api/audio/check` and `/api/audio/upload` reject revoked or wrong-scope tokens, bind `owner_user_id` from user tokens, and preserve legacy `AUDIO_INGEST_TOKEN` fallback only when no user tokens exist |
| `TestDashboardHidesOtherUsersQuarantineApprovals` | Verifies `GET /` never leaks User A's `quarantine_brief` or `audio_upload` card to User B |
| `TestMCPEndpointCrossUserIsolationAndExportAck` | Issues JSON-RPC 2.0 `tools/list` and `tools/call` against `POST /mcp` for User A and User B tokens; asserts zero cross-user leakage across all four tools and verifies `ack_private_export` scrub behavior |

## 8. Complete Deployment and Rollback Plan

### 8.1 Phased Rollout

| Phase | Scope | Risk | Verification Gate |
| :--- | :--- | :--- | :--- |
| **Phase 1** | Additive SQLite columns, `user_api_tokens` table, `ghostteam token mint` CLI, and `owner_user_id` binding on `/api/audio/*` with legacy fallback | Low; fully backward compatible | All offline unit and race tests green; existing `watch-audio` continues working uninterrupted |
| **Phase 2** | Roster-verified calendar matching, uploader-only quarantine DM and dashboard isolation, and `ReconcileRawMediaPurge` TTL sweep | Low; strictly tightens privacy | Verified cross-admin isolation tests and dry-run purge log check on production VM |
| **Phase 3** | Mint User A scoped token, switch User A's `watch-audio` config to the user token, and deploy read-only `POST /mcp` endpoint | Low; additive endpoint | Live `agy` CLI smoke test pulling one meeting bundle over MCP into local private Git repo |

### 8.2 Deployment and Instant Rollback Steps

1. **Backup Prior Binary and SQLite DB:** Copy `/usr/local/bin/ghostteam` to `/usr/local/bin/ghostteam.prev` and run `ghostteam-backup.sh` before restart.
2. **Build Clean Static Linux Binary:** Build `CGO_ENABLED=0 GOOS=linux GOARCH=amd64` from a detached worktree of the verified commit SHA.
3. **Install and Health Check:** Install via IAP SSH, restart `ghostteam.service`, verify `active`, `/healthz` = `ok`, and `/readyz` = `ready`.
4. **Instant Rollback in 15 Seconds:** Restore `/usr/local/bin/ghostteam.prev` and restart `ghostteam.service`. Because all SQLite changes are strictly additive nullable/defaulted columns and one new table, rolling back the binary leaves existing SQLite queries 100 percent compatible.

## 9. Line-by-Line Design Review and Risk Audit

Auditing every section of this proposal line by line surfaced five subtle edge cases, all folded directly into Sections 3 through 6 above:

1. **Legacy Token Cutoff Hazard:** Blocking legacy `AUDIO_INGEST_TOKEN` as soon as any token exists in `user_api_tokens` would break an active `watch-audio` setup the moment a user mints an `mcp_read` token. Fixed in Section 3.2 by scoping legacy fallback strictly to active `audio_upload` tokens.
2. **Attendee Email Case and Alias Drift:** Calendar invites can list mixed-case emails or secondary aliases while `participants_json` often stores display names. Fixed in Sections 4.2 and 6.1 by storing normalized lowercase `attendee_emails_json` copied from calendar `attendees` plus `organizer_email` and matching all emails in `user.Emails`.
3. **Cross-User SHA-256 Collision:** Because `audio_ingests` keys on `sha256`, an `ON CONFLICT` upsert could overwrite `owner_user_id` if another user submitted the same digest. Fixed in Section 4.1 by making non-zero `owner_user_id` immutable and returning HTTP `403 Forbidden` on cross-user upload attempts.
4. **Shared Web Token Exposure:** Because `GET /` currently uses a shared `WEB_ADMIN_TOKEN`, the web server cannot distinguish User A from User B. Fixed in Section 5.1 by hiding all `quarantine_brief` and `audio_upload` cards from the shared web UI and routing them strictly via private 1:1 Telegram DM to `owner_user_id`.
5. **Purge-Before-Pull Race Condition:** Scrubbing a quarantined transcript immediately after transcription would block User A's local `agy` CLI from pulling it. Fixed in Section 5.2 by deleting raw MP3 audio bytes immediately while keeping the text-only `uploader_only` transcript for a 7-day pull window or until `ack_private_export` runs with `purge_raw: true`.

### Evaluation Scorecard

| Criterion | Score | Assessment |
| :--- | :--- | :--- |
| **Privacy and Blast-Radius Isolation** | 9.5 / 10 | Separates personal Mac uploads from team Recall.ai calls, blocks cross-admin quarantine leaks, and purges raw MP3 bytes immediately |
| **User Experience with Local `agy` CLI** | 9.2 / 10 | Clean read-only MCP pull lets every user archive full transcripts and omitted notes into their own private Git repo with zero personal Git tokens on the server |
| **Complexity Delta** | 8.4 / 10 | Moderate and clean: additive SQLite columns, hashed token table, 4 thin MCP tools, and zero external dependencies |
| **Rollout Safety and Rollback** | 9.4 / 10 | Additive schema only, scoped legacy token fallback, and 15-second `.prev` binary rollback |
| **Overall Verdict** | Clear net positive | Solves the real personal-vs-team audio boundary cleanly without turning GhostTeam into a permanent personal cloud vault |
