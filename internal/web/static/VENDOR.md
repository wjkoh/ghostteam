# Vendored Frontend Assets

Updated: Thursday, December 17, 2026 at 11:30 AM PST

All frontend assets under `internal/web/static/` are vendored and embedded into the Go binary via `//go:embed` so GhostTeam runs with zero external CDN requests and zero runtime internet dependencies.

| File | Upstream Package | Version | License | SHA-256 |
| :--- | :--- | :--- | :--- | :--- |
| `htmx.min.js` | `htmx.org` | `4.0.2` | BSD-2-Clause | `fd25ba3fe5e44768756f23862a6daa4f928192199a121e825e882e719bc8aabd` |
| `dashboard.css` | First-party GhostTeam stylesheet | local | Repo license | first-party |
