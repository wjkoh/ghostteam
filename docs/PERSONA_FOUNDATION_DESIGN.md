# Isolated Persona Foundation Design

Created: Thursday, December 17, 2026 at 12:53 PM PST

## 1. Goal and Core Thesis

GhostTeam runs two high-stakes autonomous loops: engineering self-improvement and Master Book gardening. Single-prompt roleplay suffers from self-confirmation and score anchoring when one model call drafts an artifact and critiques its own work inside a single JSON payload.

This design introduces a small, pure-Go foundation in `internal/persona` that runs genuinely isolated, parallel blind reviewers with scoped evidence slices and deterministic Go quorum math.

### Design Principles

- **Artifact-Mediated Handoffs Only:** Writers produce concrete diffs, proposals, or chapter drafts. Blind auditors evaluate those artifacts in isolation. Pure Go routes outcomes without free-form inter-agent chat.
- **Strict Context Isolation:** Every auditor runs as a separate Vertex AI request with its own system prompt, thinking budget, and tailored evidence slice. No auditor sees peer votes or peer reasoning.
- **Deterministic Go Quorum and Veto Math:** Hard vetoes, blocking roles, majority thresholds, and bounded revision caps live strictly in Go code. No harmonizing LLM call overrides or softens dissenting votes.
- **Selective Gating Over Universal Fan-Out:** Isolated panels guard high-leverage mutations only. Trivial triage, routing, and low-risk date or typo updates remain single-call fast paths.
- **Zero-Migration Per-Persona Accounting:** Context-propagated operation tags record per-persona calls, errors, tokens, and estimated USD spend in the existing `llm_usage_daily` SQLite table.

### Explicit Non-Goals

- **No Multi-Agent Framework Dependencies:** Keep `CGO_ENABLED=0` and zero third-party orchestration libraries.
- **No Unstructured Agent Debates:** Personas never exchange open-ended messages. Revision rounds remain strictly bounded at one to two iterations.
- **No Per-Persona Databases:** Shared SQLite WAL storage and scoped in-memory evidence projections preserve deterministic offline testing.

## 2. Architecture and Data Flow

```mermaid
flowchart LR
    W["Writer Artifact: Proposal, PR Diff, or Chapter Draft"] --> R["internal/persona Runner"]
    R --> P1["Blind Persona 1: HIGH Thinking + Slice A"]
    R --> P2["Blind Persona 2: MEDIUM Thinking + Slice B"]
    R --> P3["Blind Persona 3: MEDIUM Thinking + Slice C"]
    P1 --> Q["Deterministic Go Quorum Engine"]
    P2 --> Q
    P3 --> Q
    Q -->|"Pass"| Ship["Auto-Ship or Ready for Human Merge"]
    Q -->|"Fixable within Round Cap"| Fix["Bounded Writer Fix Round"]
    Fix --> R
    Q -->|"Hard Veto or Cap Exhausted"| Halt["Close PR or Escalate to Approval Inbox"]
```

### Current State vs. Target State

| Pipeline Stage | Current Implementation | Target Implementation |
| :--- | :--- | :--- |
| **Pre-Code Dev Proposals** | Single prompt roleplaying four personas in `internal/vertex/self_improve.go` | Four blind parallel calls via `internal/persona.Runner` with Go quorum |
| **Post-PR Diff Review** | Custom parallel goroutines in `internal/vertex/pr_review.go` | Migrated onto shared `internal/persona.Runner` with identical GitHub UX |
| **Book New Chapters and High-Risk Patches** | Single-pass `CompileKnowledge` plus `DraftChapterMarkdown` without blind audit | Writer draft gated by two blind parallel editorial auditors and one bounded fix round |
| **Book Low-Risk Patches and Triage** | Single fast call | Unchanged single fast call to preserve latency and spend |
| **Per-Persona Spend Attribution** | All calls collapsed under `op = "generate"` in `llm_usage_daily` | Distinct `op` tag per persona via `vertex.WithOperation` |

## 3. Core Package Design

Create package `internal/persona` with three focused files totaling roughly 220 lines of production Go plus exhaustive offline tests.

### 3.1 File Layout

| File | Responsibility |
| :--- | :--- |
| `internal/persona/types.go` | Core domain structs: `Spec`, `InvokeRequest`, `Vote`, `QuorumPolicy`, `Outcome`, and `Decision` constants |
| `internal/persona/runner.go` | Concurrent blind fan-out, per-persona prompt and evidence assembly, strict JSON vote parsing, and fail-closed timeout handling |
| `internal/persona/quorum.go` | Pure-Go deterministic aggregation: clamping, pass-score enforcement, hard veto, blocking-role veto, severe vs. mild dissent, and quorum labels |
| `internal/persona/runner_test.go` | Hermetic concurrency, isolation, malformed-JSON, timeout, and quorum matrix tests |
| `internal/persona/fuzz_test.go` | Fuzz test for verdict JSON parsing and quorum normalization invariants |

### 3.2 Core Interfaces and Types

```go
package persona

import "context"

type Decision string

const (
	DecisionApprove    Decision = "approve"
	DecisionRequestFix Decision = "request_fix"
	DecisionReject     Decision = "reject"
	DecisionEscalate   Decision = "escalate"
)

// Caller abstracts the single-shot LLM backend so internal/persona stays decoupled from internal/vertex.
type Caller interface {
	InvokePersona(ctx context.Context, req InvokeRequest) (string, error)
}

type InvokeRequest struct {
	Operation     string // Logged to llm_usage_daily, e.g. "persona:pr:architect_security"
	Model         string // Optional model override; empty selects backend default
	ThinkingLevel string // "LOW", "MEDIUM", or "HIGH"
	SystemPrompt  string
	UserPrompt    string
	JSONMode      bool
}

// EvidenceBuilder constructs a persona-specific user prompt slice so each auditor sees only relevant context.
type EvidenceBuilder func(personaID string) string

type Spec struct {
	ID            string          // Stable snake_case key, e.g. "architect_security"
	DisplayName   string          // Human label, e.g. "Architect and Security"
	Operation     string          // Telemetry and spend ledger key
	Model         string          // Optional model override
	ThinkingLevel string          // "LOW", "MEDIUM", or "HIGH"
	SystemPrompt  string          // Isolated specialty prompt
	Blocking      bool            // True if non-approval blocks majority quorum
	HardVetoCap   bool            // True if verdict "reject" triggers immediate rejection
	BuildEvidence EvidenceBuilder // Optional per-persona slice; falls back to shared evidence
}

type Vote struct {
	PersonaID          string  `json:"persona_id"`
	DisplayName        string  `json:"display_name"`
	Score              float64 `json:"score"`
	Verdict            string  `json:"verdict"` // "approve", "request_changes", "reject"
	Findings           string  `json:"findings"`
	FixSuggestions     string  `json:"fix_suggestions"`
	NeedsHumanDecision bool    `json:"needs_human_decision,omitempty"`
	DecisionQuestion   string  `json:"decision_question,omitempty"`
	DecisionOptions    []string `json:"decision_options,omitempty"`
	Err                error   `json:"-"`
}

type QuorumPolicy struct {
	MinPassScore      float64 // Default 0.80; scores below force request_changes
	MinAvgScore       float64 // Optional average floor, e.g. 0.85 for dev proposals
	MildDissentMin    float64 // Default 0.65; non-blocking dissent >= threshold passes on majority
	MaxFixRounds      int     // Default 2 for PRs, 1 for book chapters, 0 for proposals
	AllowPartialVotes bool    // Default false (fail-closed): any persona transport or parse error aborts the panel
	ExternalBlocker   bool    // True when deterministic check failed, e.g. CI failure
	ExternalBlockName string  // Label when ExternalBlocker is true, e.g. "CI Failed"
}

type Outcome struct {
	Decision           Decision
	QuorumLabel        string
	Summary            string
	Votes              []Vote
	ApproveCount       int
	TotalCount         int
	MinScore           float64
	AvgScore           float64
	HardVetoed         bool
	BlockingFailed     bool
	NeedsHumanDecision bool
	DecisionQuestion   string
	DecisionOptions    []string
	DissentSummary     string
	FixInstructions    string
}
```

### 3.3 Isolation and Fail-Closed Invariants

1. **Zero Peer Leakage:** `Runner.Evaluate` spawns one goroutine per `Spec`, builds that persona's prompt solely from its own `SystemPrompt` and `BuildEvidence(spec.ID)`, and never passes another persona's output into any request.
2. **Per-Call Timeout and Transient Retry:** Each goroutine derives a bounded 90-second child context and performs up to two attempts with brief jittered backoff on transient transport or HTTP 5xx errors so brief upstream blips do not stall ingestion.
3. **Fail-Closed Error Policy:** When `AllowPartialVotes` is false (the default), any persistent upstream error, timeout, or unparseable JSON from any persona aborts the panel and returns an error rather than approving on a reduced quorum. Async PR queue callers retain the item for the next 60-second tick. Synchronous book compilation callers in `"enforce"` mode never silently drop or blindly auto-write the chapter; they save the draft as a pending `book_patch` approval card noting that the editorial audit was unavailable.
4. **Score Overrides Label and Average Floor:** If a model emits `verdict: "approve"` with `score < MinPassScore`, `quorum.go` deterministically downgrades the verdict to `request_changes`. When `MinAvgScore` is positive and `AvgScore < MinAvgScore`, quorum blocks approval even if individual scores barely pass.
5. **Human Escalation Precedence:** If any persona emits `needs_human_decision: true` with a non-empty `decision_question` and no hard veto occurred, `quorum.go` returns `DecisionEscalate` so the caller routes to a human decision card instead of coding.
6. **Strict Blocking Role Enforcement:** A persona with `Blocking: true` can never be outvoted by a 2-of-3 or 3-of-4 majority.
7. **Zero Punctuation Drift in Labels:** Every `QuorumLabel` produced by `quorum.go` follows clean punctuation with no middots, em dashes, or parenthetical clutter.

### 3.4 Zero-Migration Spend Attribution in `internal/vertex/client.go`

Add two small helpers in `internal/vertex/client.go`:

- `WithOperation(ctx context.Context, op string) context.Context` stores a clean operation key in `ctx`.
- `operationFromContext(ctx context.Context, fallback string) string` reads the key inside `generateWithMedia` and passes it to `c.recordLLM`.

Existing callers that do not set an operation continue logging `"generate"`. Persona calls tag `persona:proposal:<id>`, `persona:pr:<id>`, and `persona:book:<id>`. The existing `llm_usage_daily` table and dashboard 7-day breakdown table display exact per-persona call counts, error counts, token totals, and USD spend immediately with zero SQLite schema changes.

## 4. Dev Track Integration

### 4.1 Pre-Code Proposal Panel

Upgrade `Compiler.EvaluateProposal` in `internal/vertex/self_improve.go` from one 4-persona prompt to four blind parallel calls through `internal/persona.Runner`.

| Persona ID | Thinking | Blocking | Hard Veto | Core Scope |
| :--- | :--- | :--- | :--- | :--- |
| `product_value` | `MEDIUM` | No | No | Concrete user or operator pain grounded in evidence; kills cosmetic churn |
| `architect_security` | `HIGH` | Yes | Yes | Design soundness, race safety, fail-closed invariants, zero PII, reversibility |
| `simplicity_roi` | `MEDIUM` | No | Yes | Operational payoff vs. added LOC and maintenance burden; rejects busywork |
| `strategic_alignment` | `MEDIUM` | No | No | Alignment with core invariants; flags `needs_human_decision` for product trade-offs |

Deterministic routing preserves the existing thresholds in `internal/orchestrator/self_improve.go`:

- **Hard Veto or Blocking Failure:** Drop proposal silently and record `self_improve_dropped` private note to prevent re-proposing.
- **Human Product Trade-Off:** If `strategic_alignment` sets `needs_human_decision: true` with a concrete question and three options, create a `decision_request` approval card instead of coding.
- **Auto-Dispatch or Approval-Gated PR:** Requires zero vetoes, `architect_security` approval, `MinScore >= 0.80`, and `AvgScore >= 0.85` before spending Cloud Run worker turns.

### 4.2 Post-PR Diff Review Panel

Migrate `Compiler.ReviewPullRequestDiff` in `internal/vertex/pr_review.go` and `NormalizePRDiffReview` in `internal/orchestrator/pr_review_gate.go` to delegate directly to `internal/persona.Runner` and `persona.EvaluateQuorum`.

| Persona ID | Thinking | Blocking | Hard Veto | Evidence Slice |
| :--- | :--- | :--- | :--- | :--- |
| `architect_security` | `HIGH` | Yes | Yes | Diff, CI status, external reviewer feedback, security and PII rules |
| `simplicity_roi` | `MEDIUM` | No | Yes | Diff, file count, LOC delta, complexity audit rules |
| `product_operator` | `MEDIUM` | No | Yes | PR title, 5-section PR description, diff, stated trigger verification |

All existing PR comment formatting, badge-first headings, 90-second post-push CI grace waits, and 2-round Code Writer auto-fix loops stay unchanged. Removing the duplicated fan-out and quorum logic cuts net code across `internal/vertex/pr_review.go` and `internal/orchestrator/pr_review_gate.go`.

## 5. Book Gardening Track Integration

### 5.1 Selective Gating Scope

Do not fan out blind auditors on every trivial book touch. Apply the Blind Editorial Gate strictly when one of three triggers holds:

1. **New Standalone Chapter:** Every `new_chapters` creation in Pass 2A of `internal/orchestrator/compiler.go`.
2. **High-Risk Thematic Patch:** Any `book_patches` item tagged `risk: "high"` or replacing more than 600 runes in Pass 2B.
3. **Conflict or Sensitive Source Signal:** Any patch drafted from a transcript or PDF flagged with third-party confidential data or near an existing `opinion_conflicts` topic.

Low-risk patches under 600 runes without sensitivity flags bypass the editorial panel and continue using the existing fast contradiction gate.

### 5.2 Two Isolated Editorial Personas

| Persona ID | Thinking | Blocking | Hard Veto | Scoped Evidence Slice |
| :--- | :--- | :--- | :--- | :--- |
| `fact_confidentiality` | `HIGH` | Yes | Yes | Raw source transcript or note, drafted Markdown, event date, participant list, zero-confidentiality and Reference Stub rules |
| `editor_continuity` | `MEDIUM` | Yes | No | Master Book `STYLE_GUIDE`, Table of Contents, latest briefing excerpt, target chapter excerpt, drafted Markdown |

Notice why splitting the evidence slice matters:

- `fact_confidentiality` never gets distracted by `STYLE_GUIDE` prose nitpicks. It checks every figure, percentage, date, attribution, and confidentiality boundary strictly against the raw source. It triggers a hard veto on invented numbers, leaked third-party client balance sheets, or silently overwritten teammate disagreements.
- `editor_continuity` never sees 100 KB of raw transcript noise. It focuses strictly on `STYLE_GUIDE` compliance, Strunk & White syntax hygiene, table discipline, cross-chapter placement, and preventing duplicate call addenda.

### 5.3 Bounded 1-Round Editorial Revision Loop and Interfaces

Add two narrow orchestrator contract extensions in `internal/orchestrator/interfaces.go`:

- `EditorialReviewPanel` interface with `AuditBookDraft(ctx context.Context, req BookAuditRequest) (persona.Outcome, error)`, wired via `Dependencies.EditorialReviewer` with fallback type assertion on `o.compiler`, matching the existing `PRReviewPanel` pattern.
- `RevisionFeedback string` field on `EditorialDraftRequest`, injected into `DraftChapterMarkdown` and `DraftSurgicalPatch` in `internal/vertex/compiler.go` strictly during Round 1 revision passes.

Wire the editorial gate into `internal/orchestrator/compiler.go` right after `DraftChapterMarkdown` or `DraftSurgicalPatch` and before `CreateChapter` or `applyPatchToGhostbook`:

1. **Round 1 Audit:** Run both blind editorial personas concurrently via `EditorialReviewPanel.AuditBookDraft`.
2. **Decision `approve`:** Both personas score at least 0.80 with zero hard vetoes. Proceed directly to GhostBook write and admin notification.
3. **Decision `request_fix`:** One or both personas flag fixable issues such as style violations, missing cross-links, or an unverified date. Run at most ONE bounded revision pass of `DraftChapterMarkdown` or `DraftSurgicalPatch` setting `RevisionFeedback` to the structured `FixInstructions`, then re-run the blind pair on Round 2.
4. **Decision `reject`, Round 2 Still Blocked, or Persistent Audit Error:** Halt the GhostBook write cleanly without losing the drafted content. Record a structured trajectory entry, save the drafted content plus auditor findings into `private_notes`, and create a `book_patch` approval card in the Approval Inbox showing exact auditor critiques so a human decides whether to override, edit, or discard.

### 5.4 Rollout Feature Flag in `internal/config/config.go`

Add one optional field to `Whitelist`:

- `editorial_persona_gate_mode`: `"off"`, `"shadow"`, or `"enforce"`.
- Default when omitted: `"off"` for backward compatibility with existing deployments and tests.
- In `"shadow"` mode, GhostTeam runs both blind editorial personas after drafting, logs their verdicts, scores, catch reasons, and USD spend to `trajectories` and `llm_usage_daily`, and never blocks or rewrites the live GhostBook commit.
- In `"enforce"` mode, GhostTeam activates the 1-round revision loop and fail-closed escalation.

## 6. Telemetry, Spend Accounting, and Dashboard Visibility

### 6.1 Operation Keys in `llm_usage_daily`

| Operation Key | Track | Expected Cost per Run |
| :--- | :--- | :--- |
| `persona:proposal:product_value` | Dev Proposal | \~\$0.004 |
| `persona:proposal:architect_security` | Dev Proposal | \~\$0.008 |
| `persona:proposal:simplicity_roi` | Dev Proposal | \~\$0.004 |
| `persona:proposal:strategic_alignment` | Dev Proposal | \~\$0.004 |
| `persona:pr:architect_security` | Dev PR Diff | \~\$0.012 |
| `persona:pr:simplicity_roi` | Dev PR Diff | \~\$0.006 |
| `persona:pr:product_operator` | Dev PR Diff | \~\$0.006 |
| `persona:book:fact_confidentiality` | Book Gardening | \~\$0.015 |
| `persona:book:editor_continuity` | Book Gardening | \~\$0.007 |

Estimated incremental spend stays around \$0.02 per high-risk book chapter and \$0.02 per candidate dev proposal, with \$0.00 spend during idle cycles.

### 6.2 Trajectory Events

Record concise trajectory events so the web dashboard Activity feed shows every handoff transparently:

- `editorial_gate_shadow`: Shadow verdict, min and avg score, and whether enforce mode would have revised or blocked.
- `editorial_gate_passed`: Clean Round 1 or Round 2 approval before GhostBook write.
- `editorial_gate_revised`: Round 1 findings fixed in bounded revision pass.
- `editorial_gate_halted`: Hard veto or Round 2 failure escalated to Approval Inbox.

## 7. Complete Test Plan

Every package under `internal/` must pass `go test -race -count=1 ./...` completely offline with zero network calls and \$0.00 API spend.

### 7.1 Unit Tests in `internal/persona`

| Test Name | Assertion |
| :--- | :--- |
| `TestRunnerBlindParallelIsolation` | Spawns N goroutines concurrently, verifies N distinct `InvokePersona` calls, verifies each persona receives only its own `SystemPrompt` and `BuildEvidence` slice, and verifies zero cross-persona contamination |
| `TestRunnerFailClosedOnSinglePersonaError` | Simulates one persona returning HTTP 500 or context deadline exceeded; verifies `Runner.Evaluate` fails closed and never emits an approval on partial votes |
| `TestRunnerMalformedJSONFailsClosed` | Simulates truncated or non-JSON model output; verifies strict error return with persona ID attribution |
| `TestRunnerCodeFenceStripping` | Verifies markdown-fenced JSON responses parse cleanly while preserving raw error reporting on invalid JSON |
| `TestQuorumMatrixUnanimousAndSplit` | Table-driven matrix covering 3-of-3 unanimous, 4-of-4 unanimous, 2-of-3 mild dissent ≥ 0.65, 2-of-3 severe dissent < 0.65, `MinAvgScore` floor enforcement, `DecisionEscalate` precedence, 1-of-3 below quorum, and 0 votes |
| `TestQuorumBlockingRoleCannotBeOutvoted` | Verifies a blocking persona scoring 0.70 or voting `request_changes` blocks approval even when all other personas score 0.99 |
| `TestQuorumHardVetoImmediateReject` | Verifies a `reject` verdict from a hard-veto persona immediately returns `DecisionReject` on Round 0 regardless of peer scores |
| `TestQuorumScoreBelowBarOverridesApprove` | Verifies `verdict: "approve"` with `score: 0.72` is deterministically downgraded to `request_changes` |
| `TestQuorumExternalBlockerForcesFixThenReject` | Verifies `ExternalBlocker: true` triggers `DecisionRequestFix` before `MaxFixRounds` and `DecisionReject` once exhausted |
| `TestQuorumLabelsCleanPunctuation` | Asserts zero middots, em dashes, or parentheses in every generated `QuorumLabel` |
| `FuzzParseVoteJSON` | Fuzzes arbitrary byte inputs to confirm zero panics and strict score clamping in `[0, 1]` |

### 7.2 Adapter Tests in `internal/vertex`

| Test Name | Assertion |
| :--- | :--- |
| `TestClientOperationContextAttribution` | Calls `GenerateWithThinking` with `vertex.WithOperation(ctx, "persona:book:fact_confidentiality")` against `httptest.Server` and verifies `UsageRecorder.RecordLLMUsage` receives that exact `op` string while untagged calls default to `"generate"` |
| `TestEvaluateProposalBlindFourCalls` | Upgrades `vertex_test.go` to verify `EvaluateProposal` issues four distinct concurrent HTTP requests with `HIGH` thinking on `architect_security` and `MEDIUM` on peers, returning authentic split votes without single-prompt anchoring |
| `TestReviewPullRequestDiffViaSharedRunner` | Confirms existing `TestBlindParallelPRReviewersIndependentCallsAndSplitVote` passes unchanged through `internal/persona.Runner` with exact `persona:pr:*` usage ops |
| `TestAuditBookDraftTailoredEvidenceSlices` | Verifies `fact_confidentiality` receives the raw transcript and NOT `STYLE_GUIDE`, while `editor_continuity` receives `STYLE_GUIDE` and TOC and NOT the raw transcript |

### 7.3 Orchestrator Integration Tests in `internal/orchestrator`

| Test Name | Assertion |
| :--- | :--- |
| `TestEditorialGateSkippedForLowRiskSmallPatch` | Confirms a low-risk 150-rune thematic patch makes zero editorial persona calls |
| `TestEditorialGateShadowModeLogsWithoutBlocking` | Runs a simulated hard-veto draft under `editorial_persona_gate_mode: "shadow"`; verifies trajectory `editorial_gate_shadow` is logged while the GhostBook write proceeds |
| `TestEditorialGateEnforceBoundedRevisionPass` | Round 1 `editor_continuity` flags a style violation; verifies Writer runs exactly one revision pass with `FixInstructions`, Round 2 approves, and the revised Markdown writes to GhostBook |
| `TestEditorialGateEnforceHardVetoEscalatesToInbox` | `fact_confidentiality` vetoes an invented metric or leaked third-party balance sheet; verifies zero GhostBook write, sanitized note in `private_notes`, and one pending `book_patch` approval card containing exact auditor findings |
| `TestEditorialGateEnforceRoundTwoStillBlockedEscalates` | Verifies Round 1 fix attempt followed by Round 2 persistent failure halts cleanly without an infinite loop and escalates to Approval Inbox |
| `TestEditorialGateEnforceAuditErrorPreservesDraft` | Verifies persistent upstream audit failure under `"enforce"` mode never silently drops or blindly writes the chapter and instead preserves it as a pending `book_patch` approval card |
| `TestConfigWhitelistEditorialGateModeValidation` | Validates `"off"`, `"shadow"`, `"enforce"`, empty default to `"off"`, and fail-closed rejection of unknown strings |

### 7.4 Pre-Merge Verification Gate

Run before every commit and release:

```bash
direnv exec . task fmt
direnv exec . task lint
direnv exec . task test
direnv exec . task build:linux
```

Plus zero-PII audit confirming zero real names, emails, tokens, or private organization identifiers anywhere in `cmd/`, `internal/`, `docs/`, `scripts/`, or `Taskfile.yml`.

### 7.5 Live Verification and 48-Hour Shadow Soak Plan

1. **Canary Deployment in Shadow Mode:** Set `editorial_persona_gate_mode: "shadow"` in the private instance `whitelist.json`.
2. **Synthetic Dry-Run Check:** Verify `systemctl is-active ghostteam.service`, `/healthz` returns `ok`, `/readyz` returns `ready`, and the web dashboard `/` renders the `llm_usage_daily` spend table cleanly with zero startup errors.
3. **48-Hour Shadow Audit Criteria:** Inspect `llm_usage_daily` and `editorial_gate_shadow` trajectories across real meeting briefings and book patches:
   - Zero persona timeout or JSON parse error rate above 2 percent.
   - Zero false-positive hard vetoes on valid Style Guide chapters.
   - Incremental daily LLM spend under \$0.50 per day.
   - At least one confirmed catch or accurate clean pass logged on real chapter traffic.
4. **Promote to Enforce:** Flip `editorial_persona_gate_mode` to `"enforce"` only after all four shadow criteria pass.

## 8. Complete Deployment and Rollback Plan

### 8.1 Phased Rollout Schedule

| Phase | Scope | Risk | Verification Gate |
| :--- | :--- | :--- | :--- |
| **Phase 1** | Add `internal/persona`, `vertex.WithOperation`, and migrate `ReviewPullRequestDiff` onto shared runner | Low; preserves exact PR gate behavior | All unit, race, and fuzz tests green; live PR smoke test confirms per-persona `llm_usage_daily` rows |
| **Phase 2** | Migrate `EvaluateProposal` to 4 blind parallel calls via `internal/persona.Runner` | Low; strictly pre-code gating | Offline tests verify 4 concurrent calls and zero anchoring; live self-improve cycle logs `persona:proposal:*` ops |
| **Phase 3** | Wire 2-persona Editorial Gate in `compiler.go` with `editorial_persona_gate_mode: "shadow"` | Very low; observe-only on book writes | 48-hour live shadow soak on production VM verifying latency, JSON reliability, and spend |
| **Phase 4** | Switch private config `editorial_persona_gate_mode` from `"shadow"` to `"enforce"` | Medium; can halt or revise book writes | First 2 real chapter writes audited end-to-end on GhostBook and dashboard Activity feed |

### 8.2 Exact Production Deployment Steps

Build from a clean committed revision so local uncommitted work never leaks into the production binary:

1. **Tag Previous Binary Backup on VM:**
   Copy `/usr/local/bin/ghostteam` to `/usr/local/bin/ghostteam.prev` before installing the new binary.
2. **Build Clean Static Linux Binary:**
   Run `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath` from a detached worktree of the verified commit SHA.
3. **Upload and Atomic Install:**
   Transfer binary via IAP `gcloud compute scp` to `/tmp/ghostteam-new`, install with `sudo install -m 0755 /tmp/ghostteam-new /usr/local/bin/ghostteam`, and remove `/tmp/ghostteam-new`.
4. **Restart and Health Check:**
   Run `sudo systemctl restart ghostteam.service`, confirm `systemctl is-active ghostteam.service` equals `active`, and verify loopback `http://127.0.0.1:8090/healthz` returns `ok` and `/readyz` returns `ready`.
5. **Log and Dashboard Verification:**
   Inspect `journalctl -u ghostteam.service -n 25 --no-pager` for clean startup and verify the web dashboard renders per-persona `llm_usage_daily` rows after the first gated run.

### 8.3 Instant Rollback Procedures

- **Editorial Gate Config Rollback in 10 Seconds:** Set `editorial_persona_gate_mode` back to `"off"` or `"shadow"` in the private `whitelist.json` and restart `ghostteam.service`. No code revert or rebuild is required.
- **Full Binary Rollback in 15 Seconds:** Run `sudo install -m 0755 /usr/local/bin/ghostteam.prev /usr/local/bin/ghostteam && sudo systemctl restart ghostteam.service` and confirm `/healthz` and `/readyz` return green. Because `llm_usage_daily` requires zero schema migration, rolling back the binary leaves SQLite 100 percent compatible.

## 9. Line-by-Line Design Review and Risk Audit

Every section of this design was audited line by line before implementation. Seven concrete edge cases surfaced during review and were resolved directly in the specification above:

1. **Single-Persona Timeout Handling:** Early drafts allowed a 2-of-3 quorum to pass if one persona timed out on HTTP 503. That violates fail-closed security if the timed-out persona is `architect_security` or `fact_confidentiality`. Fixed by setting `AllowPartialVotes: false` as the default (and always failing closed on `Blocking: true` personas) with a 2-attempt transient retry so upstream blips recover cleanly without downgrading security.
2. **Synchronous Book Compilation Failure Recovery:** Unlike the async 60-second PR review queue, book compilation runs synchronously during meeting ingestion. If an editorial audit still errors after retry under `"enforce"` mode, dropping the draft loses meeting knowledge while auto-writing bypasses the gate. Fixed by escalating unavailable-audit drafts into the Approval Inbox as pending `book_patch` cards.
3. **Missing Revision Feedback Plumbing:** `EditorialDraftRequest` currently has no field to feed Round 1 auditor critiques back to the Writer. Fixed by adding `RevisionFeedback string` to `EditorialDraftRequest` and defining the narrow `EditorialReviewPanel` interface in `internal/orchestrator/interfaces.go`.
4. **Proposal Average Floor and Escalation Parity:** `EvaluateProposal` requires `AvgScore ≥ 0.85` plus `DecisionEscalate` routing for product trade-offs. Fixed by adding `MinAvgScore` and `DecisionEscalate` precedence directly into `persona.QuorumPolicy` so all three tracks share one clean quorum engine without special cases.
5. **Evidence Bloat on `editor_continuity`:** Passing the entire 120 KB raw transcript to both editorial personas would double prompt token spend and distract the style critic with raw transcript phrasing. Fixed via `EvidenceBuilder` so `fact_confidentiality` inspects raw source truth while `editor_continuity` inspects `STYLE_GUIDE`, TOC, and existing chapter text.
6. **Silent Infinite Revision Loop on Stubborn Drafts:** Letting the editorial gate loop until clean could burn tokens on an inherently conflicting transcript. Fixed by capping editorial revisions strictly at `MaxFixRounds = 1` and escalating Round 2 blocks to the human Approval Inbox with `private_notes` preservation.
7. **Schema Coupling on Rollback:** Adding a dedicated `persona_runs` SQLite table would complicate binary rollback and duplicate `llm_usage_daily`. Fixed by tagging per-persona operations through `vertex.WithOperation` into the existing `llm_usage_daily` table, guaranteeing zero-migration forward rollout and instant rollback.

### Final Net-Positive vs. Net-Negative Scorecard

| Criterion | Verdict | Rationale |
| :--- | :--- | :--- |
| **Quality and Safety Gain** | Strong positive | Eliminates single-prompt anchoring on dev proposals and catches hallucinated figures or confidentiality leaks before Master Book writes |
| **Operational Cost** | Small negative, well bounded | Adds roughly \$0.02 per high-risk chapter or candidate PR while skipping idle ticks and low-risk patches |
| **Codebase Complexity** | Neutral to slight positive | Adds \~220 lines in `internal/persona` while removing duplicated parallel fan-out and quorum logic across `pr_review.go` and `self_improve.go` |
| **Rollout Risk** | Very low | Zero schema migration, `"shadow"` mode validation for 48 hours, and 10-second config rollback |
| **Overall Decision** | Net positive | Ready for phased implementation starting with Phase 1 |
