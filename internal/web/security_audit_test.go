package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/store"
)

func TestSecurityAuditDashboardLoginCookieCSRFHeadersAndRender(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "web_sec.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const rawToken = "super-secret-dashboard-token"
	dash := NewDashboard(rawToken, wl, st, nil)
	mux := http.NewServeMux()
	dash.Register(mux)

	// 1. Login page uses POST /login (not GET /?token=...) and sets security headers.
	unauthRec := httptest.NewRecorder()
	mux.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated GET /, got %d", unauthRec.Code)
	}
	if !strings.Contains(unauthRec.Body.String(), `method="POST" action="/login"`) {
		t.Fatalf("login form must use POST /login, got %s", unauthRec.Body.String())
	}
	if unauthRec.Header().Get("X-Frame-Options") != "DENY" || unauthRec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing security headers: %+v", unauthRec.Header())
	}

	// 2. POST /login sets derived HMAC cookie (never raw token).
	form := url.Values{"token": {rawToken}}
	loginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRec := httptest.NewRecorder()
	mux.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusSeeOther || len(loginRec.Result().Cookies()) == 0 {
		t.Fatalf("POST /login failed: code=%d cookies=%v", loginRec.Code, loginRec.Result().Cookies())
	}
	cookie := loginRec.Result().Cookies()[0]
	if cookie.Value == rawToken {
		t.Fatal("session cookie must store HMAC-derived value, never raw DASHBOARD_TOKEN")
	}

	// 3. GET /api/telemetry with nil telemetry collector returns 503 cleanly (no nil-pointer panic).
	telReq := httptest.NewRequest(http.MethodGet, "/api/telemetry", nil)
	telReq.AddCookie(cookie)
	telRec := httptest.NewRecorder()
	mux.ServeHTTP(telRec, telReq)
	if telRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when telemetry is nil, got %d", telRec.Code)
	}

	// 4. POST /api/meetings/debrief rejects cookie-auth without CSRF token (403).
	debReq := httptest.NewRequest(http.MethodPost, "/api/meetings/debrief", strings.NewReader(`{"bot_id":"b1"}`))
	debReq.AddCookie(cookie)
	debRec := httptest.NewRecorder()
	mux.ServeHTTP(debRec, debReq)
	if debRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF rejection on cookie-auth POST /api/meetings/debrief, got %d", debRec.Code)
	}

	// 5. renderMarkdownInline resolves inline code inside link label without leaking MDTOK placeholders.
	md := renderMarkdownInline("[`config.go`](https://example.com/config)", "")
	if strings.Contains(md, "MDTOK") || !strings.Contains(md, "<code>config.go</code>") {
		t.Fatalf("renderMarkdownInline leaked placeholder or dropped code span: %q", md)
	}

	// 6. renderTelegramPreviewHTML balances unclosed <b> and drops stray </a>.
	bal := string(renderTelegramPreviewHTML("<b>Unclosed heading</a>"))
	if !strings.HasSuffix(bal, "</b>") || strings.Contains(bal, "</a>") {
		t.Fatalf("renderTelegramPreviewHTML failed to balance tags: %q", bal)
	}
}
