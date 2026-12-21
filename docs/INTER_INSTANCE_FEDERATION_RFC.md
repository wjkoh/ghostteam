# RFC: Inter-GhostBook and Inter-GhostTeam Federation

Updated: Monday, December 21, 2026 at 12:12 PM PST
Originally drafted: Saturday, December 19, 2026

Status: Proposed architecture contract. Do not write runtime federation code until a second live GhostBook and GhostTeam deployment exists to validate end-to-end traffic.

## 1. Motivation and Core Principles

Single-team deployments pair one GhostBook with one GhostTeam. As independent teams, regional offices, or external partners operate separate instances, humans and agents need verified cross-team context without merging ownership, sharing private databases, or copying chapters that drift out of date.

Five non-negotiable rules govern the entire design:

1. **Single-Owner Authority:** Every GhostBook and GhostTeam remains independently owned and operated. Never build two-way Git mirroring, CRDT sync, or cross-book automatic writes.
2. **Private by Default with Named Audiences:** Nothing leaves a team perimeter unless explicitly assigned to a named audience. A single global share flag fails as soon as Team Alpha trusts Team Beta differently from Team Gamma.
3. **Separate Peer Identity:** External peer instances authenticate as non-human peer principals. Peer calls never impersonate a local human user ID and never read raw team chats or private personal notes.
4. **Deterministic Discovery Before LLM Negotiation:** Cheap, zero-LLM signed manifests let local agents discover which peer owns an answer in milliseconds. Expensive Agent-to-Agent calls run only on demand.
5. **Fail-Closed Policy Routing:** Every outbound and inbound peer flow passes through `internal/policy.Engine` using static allowlists in `whitelist.json`. Global `/pause` immediately halts all peer traffic.

```mermaid
flowchart LR
    subgraph Alpha["Team Alpha Perimeter"]
        ABook["GhostBook\nPrivate Core + Audience Slices"]
        ATeam["GhostTeam\nPolicy Engine + A2A v1.0"]
    end

    subgraph Beta["Team Beta Perimeter"]
        BBook["GhostBook\nPrivate Core + Audience Slices"]
        BTeam["GhostTeam\nPolicy Engine + A2A v1.0"]
    end

    subgraph Gamma["Team Gamma Outbound-Only VPC"]
        GBook["GhostBook\nPrivate Core + Audience Slices"]
        GTeam["GhostTeam\nOutbound Poller + A2A Client"]
    end

    Relay["Zero-PII Signed Relay\nGlimpse Manifests + Task Envelopes"]

    ABook <-->|"Profile A: Direct HTTPS Glimpse"| BBook
    ATeam <-->|"Profile A: Direct A2A v1.0 Negotiate"| BTeam
    ATeam -->|"Signed Manifest + Task Push"| Relay
    Relay -->|"Profile B: Outbound Poll"| GTeam
    GTeam -->|"Profile B: Outbound Push"| Relay
    Relay -->|"Signed Response Pull"| ATeam
```

## 2. Trust Boundaries, Audiences, and Identity

Existing authorization primitives in both repositories are designed for single-team members and must not be reused directly for external peers.

### GhostBook Read Boundary

Today `internal/store/scopes.go` in `wjkoh/ghostbook` defines `ScopeRead`, `ScopeWriteChapters`, and `ScopeWriteOntology`, while `AllowedChapterPrefixes` restricts only `CanWriteChapter`. Issuing a `ScopeRead` token to a peer today would expose every private chapter in the book.

Federation requires three additions in `wjkoh/ghostbook` before any peer token is minted:

1. **Named Audience Policies:** Chapters opt into sharing via frontmatter metadata such as `audiences: [affiliate-core]` or via explicit `allowed_read_prefixes` configured per peer token. Chapters without an explicit audience remain strictly private.
2. **Read-Enforced Token Filtering:** Every read surface, including HTTP Markdown, `/llms.txt`, `/feed.xml`, SQLite FTS5 search, ontology queries, and MCP tools, enforces the caller's authorized audiences or read prefixes fail-closed.
3. **Token Introspection Endpoint:** Add a lightweight `GET /api/whoami` endpoint returning the token's granted scopes and allowed audiences so a connecting GhostTeam can fail closed at startup if a peer token accidentally holds write scopes.

### GhostTeam Peer Principal

Today `internal/app/a2a_server.go` in `wjkoh/ghostteam` maps every `/a2a` Bearer token to a local human `UserID` via `VerifyUserAPIToken`, and `AnswerExternalAgentQuery` queries the Master Book alongside team chats and caller-accessible notes.

Federation requires a distinct `peer_principals` identity class in `wjkoh/ghostteam`:

- **No Human Impersonation:** Peer tokens bind to a static `peer_id` from `whitelist.json` with `UserID = 0`. Handlers that read personal notes, private audio transcripts, or silent-observer chats reject peer principals unconditionally.
- **Explicit Audience Binding:** Each `peer_id` maps to exactly one GhostBook read audience and a strict list of permitted A2A skills.
- **Independent Audit Log:** Record every inbound and outbound peer call with `peer_id`, `trace_id`, `hop_count`, skill name, token cost, and policy verdict in SQLite.

## 3. Inter-GhostBook Layer: Glimpse

The Inter-GhostBook layer stays strictly read-only, deterministic, and zero-LLM. It replaces blind cross-book search fan-out with compact signed manifests that local agents cache and inspect locally.

| Surface | Contract | Guardrail |
| :--- | :--- | :--- |
| **Glimpse Manifest** | `GET /federation/<audience>/manifest.json` signed with the owning node's Ed25519 key. Lists `node_id`, `audience`, `book_revision`, `generated_at`, per-chapter digests with slug, title, one-line summary, topic tags, revision SHA, and SHA-256 hash, plus read-only ontology entity labels. | Hard size cap of 50 KB per audience manifest. Local Scout checks cached manifests in milliseconds without querying remote servers on every turn. |
| **Static Feed and Index** | Audience-filtered `/federation/<audience>/llms.txt` and `/federation/<audience>/feed.xml` mirroring GhostBook's native static exports. | Standard RSS polling lets both GhostBook and non-GhostBook tools detect updates with minimal bandwidth. |
| **Immutable Chapter Twins** | Audience-filtered `/federation/<audience>/chapters/<slug>.md` and revision-pinned `/federation/<audience>/chapters/<slug>/rev/<sha>.md`. | Cross-book citations reference pinned permalinks such as `team-beta:04-rails@a1b2c3d` rather than duplicating prose. |
| **Scoped Read-Only MCP** | Optional `/federation/<audience>/mcp` exposing `get_table_of_contents`, `list_recent_changes`, `search_book`, `read_chapter`, and `query_graph`. | Enforces `read` scope and audience filtering server-side. Response size and per-turn timeouts fail closed. |
| **Ontology Cross-References** | Local chapters and graphs may cite remote entities using read-only identifiers such as `peer:team-beta:acme`. | Remote `ONTOLOGY.json` is never mutated and local schema stays decoupled. |

### Local Discovery Workflow

Each team's local GhostTeam polls peer `feed.xml` or `manifest.json` on a low-frequency schedule, verifies the Ed25519 signature, and caches the digest locally. When a user or Scout agent asks a question that matches a peer manifest entry, the agent either fetches the pinned Markdown chapter directly for already-cleared public slices or escalates to the Inter-GhostTeam Negotiate layer.

## 4. Inter-GhostTeam Layer: Negotiate

GhostTeam already implements official A2A v1.0 via `github.com/a2aproject/a2a-go/v2` with discovery at `GET /.well-known/agent-card.json` and JSON-RPC execution at `POST /a2a`. Inter-GhostTeam communication adds a thin outbound A2A v1.0 client and a peer-scoped server path governed by four hard controls.

### Three Separately Scoped Peer Skills

Peer principals never receive blanket access to internal agent tools. Each `peer_teams` allowlist entry grants an explicit subset of three skills:

1. **Skill `peer_query`:** Executes grounded read-only Q&A strictly over chapters cleared for that peer's bound audience. Every answer cites pinned revision permalinks. If answering accurately requires uncleared internal context, the server returns A2A state `input_required` with a sanitized notice and queues a `peer_query_escalation` card in the receiving team's Approval Inbox so a human can approve a tailored response.
2. **Skill `peer_propose`:** Accepts structured proposals such as a suggested book correction, a cross-team meeting request, or a shared decision review. It never edits GhostBook, never sends Telegram messages, and never dispatches code workers directly. Every valid call creates a `peer_team_request` card in the receiving Approval Inbox.
3. **Skill `dev_intake`:** Optional skill strictly for shared open-source repository bug reports or feature requests. Inbound requests undergo deduplication and prompt-injection checks, then run inside the isolated sandbox with zero access to private team repositories or production secrets. Output stays limited to a Ready-for-Review pull request gated by human merge.

### Runtime Guardrails in `internal/policy.Engine`

1. **Static Peer Allowlist:** Configure `peer_teams` in `whitelist.json` with `id`, `transport_profile`, `a2a_url`, `relay_url`, `token_env` resolved via `config.SecretEnv`, `public_key_ed25519`, `audience`, `allowed_skills`, `daily_budget_usd`, and `max_requests_per_day`. Never enable automatic peer discovery.
2. **Loop Prevention Headers:** Attach `X-GhostTeam-Trace-ID`, `X-GhostTeam-Trace-Chain`, and `X-GhostTeam-Hop-Count` to every outbound A2A call and relay envelope. Reject any inbound call where `hop_count >= 2` or where the receiving `node_id` already appears in `X-GhostTeam-Trace-Chain`.
3. **Two-Way Egress DLP:** Run `store.ScrubEvalText` strictly before any length truncation, combined with `PUBLIC_REPO_DENY_PATTERNS` and optional per-peer deny lists, on both outbound prompts and outbound `peer_query` answers. If a response triggers a high-severity secret or restricted-pattern hit, drop the response fail-closed and log an audit alert.
4. **Inbound Prompt-Injection Isolation:** Wrap every fetched peer Glimpse chapter and every inbound A2A message inside strict untrusted-data delimiters. Execute `peer_query` with write tools removed from the tool registry so prompt injection cannot mutate state even if a model is misled.
5. **Kill Switch and Spend Caps:** Enforce per-peer daily dollar budgets and request caps in SQLite before invoking any model. When global `/pause` is active, reject outbound peer calls and hold inbound `peer_propose` cards without model execution.

## 5. Transport Profiles

Separating signed payloads from network delivery lets one protocol serve cloud deployments, corporate firewalls, and air-gapped desks without weakening security.

| Profile | Network Reality | Glimpse Delivery | Negotiate Delivery |
| :--- | :--- | :--- | :--- |
| **Profile A: Direct HTTPS** | Both nodes allow authenticated inbound and outbound TLS. | Peer pulls `/federation/<audience>/manifest.json`, `feed.xml`, and `.md` twins directly with scoped Bearer token or mTLS. | Direct A2A v1.0 `POST /a2a` over TLS with streaming or polling `GetTask`. |
| **Profile B: Outbound-Only Relay** | Corporate firewall blocks all inbound connections to the node. | Node pushes signed Glimpse bundles outbound to an authenticated zero-PII relay or Git/object store and polls peer bundles outbound. | Node pushes signed A2A task envelopes outbound and polls for signed results. No inbound firewall port is required. |
| **Profile C: Offline Signed Bundle** | Regulated desk requires physical or logical air-gap. | Human exports and imports signed Glimpse archive bundles through security review. | Disabled. Offline nodes consume Glimpse context and checksum-verified static binaries only. |

When Profile B is used, the relay stores only encrypted or already-cleared zero-PII payloads and cannot forge messages because every manifest and task envelope carries an Ed25519 signature checked against the peer's pinned key in `whitelist.json`.

## 6. Codebase Prerequisites Before Implementation

When a second live deployment triggers implementation, ship changes in four verifiable stages:

1. **Stage 1, GhostBook Audience Read Scoping:** Extend `wjkoh/ghostbook` `internal/store/scopes.go` and HTTP/MCP handlers to enforce chapter audience visibility and `allowed_read_prefixes` on all read paths, plus `GET /api/whoami`. Verify offline with `go test -race ./...`.
2. **Stage 2, GhostBook Glimpse Export:** Add signed `manifest.json` under 50 KB and audience-filtered `/federation/<audience>/` routes in `wjkoh/ghostbook`, preserving `CGO_ENABLED=0` and zero internal LLM calls.
3. **Stage 3, GhostTeam Peer Principal and Policy:** Add `peer_teams` schema validation to `internal/config`, peer routing and loop-cap enforcement to `internal/policy`, and isolated `peer_id` auth to `internal/app/a2a_server.go` so peer requests cannot touch human `UserID` data.
4. **Stage 4, Outbound Client and Relay Adapter:** Implement the outbound A2A v1.0 client for Profile A first, followed by the Profile B outbound relay adapter once a firewalled peer node is ready to test end-to-end.

## 7. Readiness Trigger and Non-Goals

Do not write runtime federation code until two independent GhostBook and GhostTeam deployments are running with real operators ready to test cross-team traffic.

Explicit non-goals:

- **No Autonomous Multi-Team Chat Rooms:** Unsupervised agent-to-agent conversations amplify prompt injection, drift, and token burn.
- **No Shared SQLite, Shared Secrets, or Two-Way Git Remotes:** Every team isolates its own storage, credentials, encryption keys, and audit logs.
- **No Open Mesh Discovery:** Peer relationships remain static, human-approved entries in `whitelist.json`.
- **No Unreviewed Cross-Team Writes:** External peers never mutate a team's GhostBook, chat channels, or production branches without human approval.
