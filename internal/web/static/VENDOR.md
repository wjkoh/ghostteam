# Vendored Frontend Assets

Updated: Tuesday, December 22, 2026 at 2:42 AM PST

All frontend assets under `internal/web/static/` are vendored and embedded into the Go binary via `//go:embed` so GhostTeam runs with zero external CDN requests and zero runtime internet dependencies.

| File | Upstream Package | Version | License | SHA-256 |
| :--- | :--- | :--- | :--- | :--- |
| `htmx.min.js` | `htmx.org` | `4.0.2` | BSD-2-Clause | `fd25ba3fe5e44768756f23862a6daa4f928192199a121e825e882e719bc8aabd` |
| `css/monograph-console.css` | `wjkoh/monograph-ui` | `v0.1.0` | MIT | `046f8b03781801ca5cd94c47f16a52ce4f551179652168953f98d701260852d5` |
| `fonts/source-sans-3-normal.woff2` | `wjkoh/monograph-ui` (`adobe-fonts/source-sans`) | `v0.1.0` | SIL OFL-1.1 | `587435ca9d90732b8c1ce4958222c6ad3ade2b875500188e1d318efbcb61f4c5` |
| `fonts/jetbrains-mono-normal.woff2` | `wjkoh/monograph-ui` (`JetBrains/JetBrainsMono`) | `v0.1.0` | SIL OFL-1.1 | `2c32b9b3ee358c119e210f6f5195f9bd34894d78a785ff2e95d60e718e400af4` |
| `fonts/jetbrains-mono-italic.woff2` | `wjkoh/monograph-ui` (`JetBrains/JetBrainsMono`) | `v0.1.0` | SIL OFL-1.1 | `00ba27973ba2965d3e7e03ee0f2c66491956cda2ecf8cc6066c969696577f47b` |
| `dashboard.css` | First-party GhostTeam stylesheet | local | Repo license | first-party |
