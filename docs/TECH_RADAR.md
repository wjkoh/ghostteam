# Technology Radar & Revisit Notes

Created: Sunday, December 20, 2026 at 10:59 AM PST

Tracks emerging tools evaluated for the GhostBook, GhostTeam, and companion stacks that are deliberately deferred until maturity or licensing prerequisites are met.

## 1. `goccy/go-linux` (In-Process Pure-Go Linux Machine)

- **Reference:** https://github.com/goccy/go-linux
- **Evaluated On:** December 20, 2026 at `v0.2.0` (created November 30, 2026; 16 commits on `main`, 717 stars).
- **Verdict:** **Defer and revisit in Q2 2027 (`v0.5+` or `v1.0`).** Do not import into `wjkoh/ghostbook` or `wjkoh/ghostteam`.
- **Why Deferred:**
  1. **License Constraint:** The embedded translated kernel (`goccy/linuxwasm2go`) is `GPL-2.0-only`, which is incompatible with Apache 2.0 distributed binaries. Any future adoption must run strictly as an internal server-side binary or external `golinux` subprocess (`exec.Command`), never linked into Apache 2.0 repos.
  2. **Early Maturity:** Single-core only (`#27`), 4 GiB Wasm32 memory ceiling (`#31`), version-locked snapshot formats, and zero third-party security audits of the Wasm-translated kernel or custom JIT.
  3. **Compute Speed on `amd64`:** Emulated `arm64` execution runs roughly 7× to 38× slower than native, and the opt-in JIT supports `arm64` hosts only. Unsuitable for heavy Cloud Run coding workers (`go test -race`, `tailwindcss`, Playwright Chromium).
- **Best Future Fit Once Mature:**
  - Daemonless `postgres:17-alpine` snapshot restores at 46 ms inside `go test` on macOS and Linux CI when downstream services add multi-tenant PostgreSQL.
  - Lightweight 23 ms zero-network micro-sandboxes invoked out-of-process via `golinux` CLI for short untrusted math or file-conversion scripts.
- **Revisit Criteria:** Stable `v0.5+` or `v1.0` release, SMP multi-core support, `wasm64` memory support, stable snapshot format, and independent security review.
