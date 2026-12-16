# GhostDesk

Created: Wednesday, December 16, 2026 at 2:30 PM PST

GhostDesk is a single-binary, pure-Go internal AI agent workforce paired with Ghostbook. Humans communicate through one unified Telegram bot and one dedicated email address, while four internal workers handle passive context gathering, bounded 1:1 follow-ups, cited documentation updates, and staging code proposals.

## Core Design Principles

- **Zero CGO Single Binary:** Uses `modernc.org/sqlite` in WAL mode and runs cleanly under `systemd` within a `512M` memory ceiling.
- **Strict Tenant Isolation:** Every deployment runs its own config, static `whitelist.json`, SQLite database, Telegram bot token, and Ghostbook URL. No employee lists, chat IDs, or private org data ever enter this repository.
- **Fail-Closed Policy Guardrails:** Group chats marked `silent_observer_only` are hard-blocked from outbound posts at the server layer. `never_dm_observer_only` users are unconditionally blocked from DMs. External email recipients remain draft-only.
- **Admin Approval and Kill Switch:** Executive messages, spec contradictions, and staging deployments pause in an admin approval queue. `/pause` halts all outbound traffic immediately.

## Quick Start

```bash
direnv allow
task test
task validate WHITELIST=examples/whitelist.example.json
task build
```

Run the daemon locally in dry-run HTTP mode:

```bash
./bin/ghostdesk serve \
  --whitelist examples/whitelist.example.json \
  --db ./ghostdesk.db \
  --listen 127.0.0.1:8090
```

See [docs/DESIGN.md](docs/DESIGN.md) for architecture details and [deploy/provision_vm.sh](deploy/provision_vm.sh) for GCE provisioning.
