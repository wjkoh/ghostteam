# RFC: Inter-GhostBook and Inter-GhostTeam Federation

Created: Saturday, December 19, 2026 at 9:10 PM PST

Status: Proposed design contract. Do not implement runtime federation wiring until a real second GhostBook and GhostTeam instance exist to validate against live traffic.

## 1. Motivation

Single-team deployments pair one GhostBook with one GhostTeam. As partner organizations or regional pilots launch separate instances, agents and humans need verified cross-team context without merging ownership, sharing private databases, or copying prose that goes stale.

## 2. Core Design Rules

1. **Single-Owner Authority:** Every GhostBook and GhostTeam remains independently owned and operated. Never build two-way Git mirroring, CRDT sync, or cross-book automatic writes.
2. **Fail-Closed Policy Routing:** Every outbound peer call routes through `internal/policy.Engine` using explicit static allowlists in `whitelist.json`. Never rely on automatic network discovery.
3. **Zero Unbounded Loops:** Every cross-team request carries a correlation trace ID and a strict hop counter capped at 2 so Team A and Team B can never enter a ping-pong spend loop.
4. **Human Gate for Cross-Team Mutations:** Read-only queries across trusted peers may run automatically, while any write, pull request, or book-patch proposal from a peer GhostTeam lands as a pending card in the receiving Approval Inbox.

## 3. Inter-GhostBook Contract

Inter-GhostBook federation stays strictly read-only and builds directly on GhostBook's scoped author permissions (`read` scope).

| Surface | Contract | Guardrail |
| :--- | :--- | :--- |
| **Peer Registry** | Named `peer_books` entries in `whitelist.json` storing `id`, `base_url`, and `<ENV_TOKEN>` resolved via `SecretEnv`. | Token must hold `read` scope only; write scopes fail closed at startup preflight. |
| **Federated Search** | Optional `peer_book` parameter on Scout read tools (`search_book`, `read_chapter`, `query_graph`). | Read-only calls capped by per-turn timeout and response byte limit. |
| **Immutable Citations** | Cross-book citations reference pinned revision permalinks (`peer_id:slug@rN`) rather than duplicating full chapters. | Preserves single-owner provenance and prevents stale copied prose. |
| **Ontology References** | Allow read-only external entity references (`peer:entity:acme`) without mutating the remote `ONTOLOGY.json`. | Zero cross-book schema coupling. |

## 4. Inter-GhostTeam Contract

GhostTeam already exposes Streamable HTTP MCP (`POST /mcp`) and A2A JSON-RPC (`POST /a2a` with `tasks/send`, `tasks/get`, and `tasks/cancel`). Inter-GhostTeam delegation adds a thin outbound A2A client governed by four hard boundaries:

1. **Explicit Peer Allowlist:** Configure `peer_teams` in `whitelist.json` with `id`, `a2a_url`, `token_env`, `allowed_modes` (`read_query` or `propose_task`), and `daily_budget_usd`.
2. **Loop Prevention Headers:** Attach `X-GhostTeam-Trace-ID` and `X-GhostTeam-Hop-Count` to every outbound A2A request. Reject any inbound peer call where `hop_count >= 2` or where the receiving team ID already appears in the trace chain.
3. **Outbound DLP Firewall:** Scrub every outbound peer prompt and context payload through `ScrubEvalText` and operator-configured `PUBLIC_REPO_DENY_PATTERNS` before transmitting over HTTP.
4. **Approval-Gated Peer Writes:** Inbound `read_query` calls execute in strict read-only tool mode. Inbound `propose_task` calls never dispatch sandbox workers or write to GhostBook directly; they create a `peer_team_request` card in the receiving team's Approval Inbox.

## 5. Non-Goals

- **No Multi-Team Autonomous Chat Rooms:** Unsupervised agent-to-agent conversations amplify prompt injection and token burn.
- **No Shared SQLite or Git Remotes:** Each team isolates its own storage, secrets, and audit logs.
- **No Premature Implementation:** Keep this contract as a design reference until a second production GhostBook and GhostTeam pair is live.
