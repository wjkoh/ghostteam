# GhostTeam A2UI v0.9 Extension Design

Created: Monday, December 21, 2026 at 5:58 PM PST

## 1. Objective

Extend GhostTeam's official A2A v1.0 endpoint at `/a2a` with optional A2UI v0.9 support so any A2UI-capable host can render interactive dev task status cards, pending approval cards, and opinion reconciliation surfaces while plain-text A2A clients keep working unchanged.

## 2. Scope and Non-Goals

- **In scope:** Pure-Go `internal/a2ui` message builder and validator, Agent Card extension advertisement, A2UI v0.9 capability negotiation, read-only and interactive surfaces for `tasks`, `status`, `approvals`, and `approval <id>`, and typed client-to-server A2UI `action` dispatch.
- **Out of scope:** Replacing the token-gated HTML/HTMX Control Plane in `internal/web`, shipping a Node.js frontend bundle, or accepting untrusted `inlineCatalogs` from remote clients.

## 3. Protocol Contract

### 3.1 Agent Card Advertisement

`/.well-known/agent-card.json` advertises the optional A2UI v0.9 extension under `capabilities.extensions`:

- **Extension URI:** `https://a2ui.org/a2a-extension/a2ui/v0.9`
- **Required:** `false`
- **Parameters:** `supportedCatalogIds` containing `https://a2ui.org/specification/v0_9/catalogs/basic/catalog.json` and `acceptsInlineCatalogs: false`
- **Output MIME types:** `text/plain`, `application/json`, and `application/a2ui+json`

### 3.2 Capability Negotiation and Fallback

A request activates A2UI output when either condition holds and the client accepts the Basic Catalog:

1. **Extension header:** The client requests `https://a2ui.org/a2a-extension/a2ui/v0.9` via the A2A v1.0 `A2A-Extensions` service parameter or legacy `X-A2A-Extensions` header.
2. **Client capabilities metadata:** Request or message metadata includes `a2uiClientCapabilities.v0.9.supportedCatalogIds` containing `https://a2ui.org/specification/v0_9/catalogs/basic/catalog.json`.

If `supportedCatalogIds` is supplied without the Basic Catalog URI, GhostTeam declines A2UI activation and returns plain text and JSON only. Whenever A2UI activates, GhostTeam calls `Extensions.Activate` so the transport echoes the active extension URI, and still emits the human-readable `TextPart` alongside every `application/a2ui+json` `DataPart`.

### 3.3 Server-to-Client Surfaces

Every emitted surface consists of ordered A2UI v0.9 messages validated before serialization:

1. `createSurface` initializing a deterministic `surfaceId` bound to the Basic Catalog with `sendDataModel: false`.
2. `updateDataModel` seeding the surface state at `/` using structured JSON values.
3. `updateComponents` transmitting a flat adjacency list rooted at `root` using only Basic Catalog components: `Column`, `Row`, `Card`, `Text`, `TextField`, `Button`, and `Divider`.

| Surface | Trigger | Components and Data |
| :--- | :--- | :--- |
| **Dev Task List** | `tasks` or `list tasks` | Task summary cards with status, repository, PR link, and refresh action |
| **Dev Task Detail** | `status <task_id>` or `dev <repo> <obj>` | Status header, objective, execution name, PR URL, summary, and `dev_task_refresh` button |
| **Approval Inbox** | `approvals` or `list approvals` | Pending approval cards showing ID, kind, draft excerpt, and `approval_open` plus `approval_list_refresh` buttons |
| **Approval Review Card** | `approval <apr_id>` or `approval_open` | Editable draft `TextField`, feedback `TextField`, metadata summary, and kind-specific action buttons |
| **Approval Result Card** | `approval_decide` | Updated status confirmation after fail-closed policy execution plus `approval_list_refresh` button |

### 3.4 Client-to-Server Actions

Interactive button clicks arrive as an A2A `DataPart` conforming to A2UI v0.9 `client_to_server.json` with `version: "v0.9"` and an `action` object carrying `name`, `surfaceId`, `sourceComponentId`, `timestamp`, and `context`.

| Action Name | Required Tier and Scope | Behavior |
| :--- | :--- | :--- |
| **dev_task_refresh** | `dev_task` scope and task owner match | Reloads the caller's dev task and streams updated A2UI state |
| **approval_list_refresh** | `pilot_admin` tier | Reloads pending approvals and refreshes the inbox surface |
| **approval_open** | `pilot_admin` tier | Opens one approval review surface with editable draft and allowed actions |
| **approval_decide** | `pilot_admin` tier and write scope | Routes `approve`, `reject`, or opinion reconciliation actions strictly through `mcpApprovalReviewer` and `internal/policy.Engine` |
| **approval_redraft** | `pilot_admin` tier and write scope | Calls `RedraftApproval` with optional `extraGuidance` and updates the review surface |

## 4. Security and Fail-Closed Invariants

1. **Zero policy bypass:** `a2a_server.go` never writes outbound Telegram messages, emails, or approval decisions directly to SQLite. Every approval mutation delegates to `mcpApprovalReviewer`, which enforces `internal/policy.Engine`, silent-group locks, `never_dm_observer_only`, rate caps, and `/pause`.
2. **Strict authorization:** All approval reads and writes require `pilot_admin` tier from `whitelist.json`. Mutating actions additionally require write scope (`*`, `mcp_write`, `admin_write`, or `dev_task`). Dev task refreshes enforce `OwnerUserID == caller.UserID`.
3. **Closed catalog:** Only Basic Catalog components are emitted. Unknown client action names, missing IDs, or invalid decision verbs fail closed with `TaskStateFailed`.
4. **Pure Go and deterministic tests:** `internal/a2ui` uses only the Go standard library with zero CGO, zero network calls, and deterministic offline `-race` unit and integration tests.
