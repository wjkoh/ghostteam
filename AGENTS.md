# AGENTS.md

Created: Wednesday, December 16, 2026 at 2:30 PM PST

Operating rules for AI coding agents working inside `wjkoh/ghostdesk`.

## Hard Boundaries

1. **Zero Real PII or Organization Data:** Never commit real employee names, corporate emails, Telegram user IDs, Telegram group chat IDs, bot tokens, or private organization names anywhere in this repository. Use generic placeholders (`Alice Smith`, `example.com`, `acme`) in tests and examples.
2. **Fail-Closed Policy Invariants:** Every outbound Telegram or email path MUST pass through `internal/policy.Engine`. Never bypass silent-group locks, `never_dm_observer_only` blocks, rate limits, snooze windows, or `/pause`.
3. **Pure Go and Deterministic Tests:** Keep `CGO_ENABLED=0` clean. Every package under `internal/` must pass `go test -race -count=1 ./...` offline with zero network calls and \$0.00 API spend.
4. **Verification Before Completion:** Always run `direnv exec . task lint && direnv exec . task test && direnv exec . task build:linux` before finishing changes.
