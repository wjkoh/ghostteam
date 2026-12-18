# Security Policy

Created: Thursday, December 17, 2026 at 4:24 PM PST

GhostTeam is designed fail-closed for teams running autonomous AI documentation and engineering agents on private infrastructure.

## Built-In Guardrails

- **Outbound Policy Engine:** Every Telegram message and email passes through `internal/policy.Engine`. Silent observer groups, `never_dm_observer_only` users, rate limits, snooze windows, and `/pause` cannot be bypassed by prompts.
- **Configurable Domain Invariants:** Organization-specific guardrails live in `whitelist.json` under `domain_invariants` and run monotonically across deterministic phrase matching, semantic gating, and blind multi-persona review.
- **Pre-Push Secret and PII Leak Guard:** The sandbox worker installs a `.git/hooks/pre-push` hook that scans outgoing diffs for private keys, API tokens, and operator-configured `PUBLIC_REPO_DENY_PATTERNS` before `git push`.
- **Cloud-Agnostic Secret Injection:** Every secret supports direct environment variables, `<KEY>_FILE` mounted secret files, and systemd `$CREDENTIALS_DIRECTORY/<KEY>` without bundling cloud SDKs or committing ciphertext into code repositories.

## Reporting a Vulnerability

Please do not open public issues for security vulnerabilities. Report vulnerabilities privately via GitHub Security Advisories on this repository with reproduction steps and impact details.
