# Contributing to GhostTeam

Created: Monday, December 21, 2026 at 12:30 PM PST

Thank you for contributing to GhostTeam. Every change must preserve our fail-closed security invariants, zero-CGO portability, and open-source privacy hygiene.

## Hard Rules

1. **Zero Real PII or Organization Data:** Never commit real names, private company names, corporate emails, Telegram user or group IDs, GCP project IDs, or credentials. Use synthetic placeholders such as `Alice Smith`, `Bob Jones`, `example.com`, and `acme` in all tests and examples.
2. **Fail-Closed Policy Invariants:** Every outbound Telegram, email, webhook, and public GitHub path must enforce `internal/policy.Engine`, strict signature verification, and repository visibility checks. Never bypass silent-group locks, `never_dm_observer_only` blocks, `/pause`, or per-user meeting ACLs.
3. **Pure Go and Offline Deterministic Tests:** Keep `CGO_ENABLED=0` clean. All packages under `internal/` must pass `go test -race -count=1 ./...` offline with zero live network calls.

## Local Verification Checklist

Run the full verification gate before opening a pull request:

```bash
task fmt
task lint
task test
task test:fuzz
PYTHONPATH=deploy/worker python3 -m unittest -v deploy/worker/test_agent_runner.py
task build:linux
```

If you modify templates, CSS, or dashboard views under `internal/web/`, also run the headless Chromium visual QA test:

```bash
task test:visual
```
