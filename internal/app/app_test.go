package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/store"
)

func TestCLIValidateAndSeedGaps(t *testing.T) {
	wlPath := filepath.Join("..", "..", "examples", "whitelist.example.json")
	if err := RunValidate([]string{"--whitelist", wlPath}); err != nil {
		t.Fatalf("RunValidate: %v", err)
	}
	if err := RunValidate(nil); err == nil {
		t.Fatal("expected error when --whitelist missing")
	}
	dbPath := filepath.Join(t.TempDir(), "seed.db")
	if err := RunSeedGaps([]string{"--whitelist", wlPath, "--db", dbPath}); err != nil {
		t.Fatalf("RunSeedGaps: %v", err)
	}
}

// TestHermeticEndToEndServerWebhookApprovalAndGracefulDrain boots the real GhostTeam HTTP server
// against local httptest.Server mocks for Telegram, Resend, and Recall, verifying /healthz, /readyz,
// /internal/metrics, /calendar.ics auth, Approval Inbox web approval -> Telegram sendMessage, and clean SIGTERM drain.
func TestHermeticEndToEndServerWebhookApprovalAndGracefulDrain(t *testing.T) {
	var tgMu sync.Mutex
	var tgMessages []map[string]any
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			// Mirror real Telegram long-polling by waiting until caller cancels or 200ms passes.
			select {
			case <-r.Context().Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			tgMu.Lock()
			tgMessages = append(tgMessages, payload)
			tgMu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":101}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer tgSrv.Close()

	resendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"em_e2e_1"}`))
	}))
	defer resendSrv.Close()

	t.Setenv("TELEGRAM_BOT_TOKEN", "e2e-bot-token")
	t.Setenv("RESEND_API_KEY", "re_e2e_key")
	t.Setenv("RESEND_WEBHOOK_SECRET", "whsec_e2e")
	t.Setenv("DASHBOARD_TOKEN", "e2e-admin-secret")
	t.Setenv("CALENDAR_FEED_TOKEN", "e2e-cal-token")
	t.Setenv("SUPERVISOR_INTERVAL_MINUTES", "0")
	t.Setenv("VERTEX_PROJECT", "")
	t.Setenv("GEMINI_API_KEY", "")

	dbPath := filepath.Join(t.TempDir(), "e2e.db")
	wlPath := filepath.Join("..", "..", "examples", "whitelist.example.json")

	// Pre-seed one pending approval so the dashboard E2E flow can approve it over live HTTP.
	stInit, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	aprID, err := stInit.CreateApproval(context.Background(), store.Approval{
		Kind:         "proactive_dm",
		TargetUserID: 10002,
		TicketID:     "T1-001",
		Body:         "Bob, quick E2E verification check?",
		MetadataJSON: `{"options":["Confirmed","Need check"]}`,
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	_ = stInit.Close()

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunServe(ctx, ServerConfig{
			WhitelistPath:   wlPath,
			DBPath:          dbPath,
			ListenAddr:      "127.0.0.1:0",
			BuildVersion:    "v-e2e",
			Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
			TelegramBaseURL: tgSrv.URL,
			ResendBaseURL:   resendSrv.URL,
			DrainTimeout:    5 * time.Second,
		}, func(addr string) {
			readyCh <- addr
		})
	}()

	var addr string
	select {
	case addr = <-readyCh:
	case err := <-errCh:
		t.Fatalf("server exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for E2E server")
	}
	baseURL := "http://" + addr
	hc := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. /healthz, /readyz, /internal/metrics
	for path, want := range map[string]string{"/healthz": "ok", "/readyz": "ready"} {
		resp, err := hc.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(raw) != want {
			t.Fatalf("GET %s: status=%d body=%q", path, resp.StatusCode, string(raw))
		}
	}
	mUnauth, err := hc.Get(baseURL + "/internal/metrics")
	if err != nil || mUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated GET /internal/metrics: err=%v resp=%v", err, mUnauth)
	}
	_ = mUnauth.Body.Close()
	mReq, _ := http.NewRequest(http.MethodGet, baseURL+"/internal/metrics", nil)
	mReq.Header.Set("Authorization", "Bearer e2e-admin-secret")
	mResp, err := hc.Do(mReq)
	if err != nil || mResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /internal/metrics with admin bearer: err=%v resp=%v", err, mResp)
	}
	_ = mResp.Body.Close()

	// 2. /calendar.ics rejects missing token and serves VCALENDAR with valid token.
	calUnauth, _ := hc.Get(baseURL + "/calendar.ics")
	if calUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /calendar.ics without token, got %d", calUnauth.StatusCode)
	}
	_ = calUnauth.Body.Close()
	calAuth, err := hc.Get(baseURL + "/calendar.ics?token=e2e-cal-token")
	if err != nil || calAuth.StatusCode != http.StatusOK {
		t.Fatalf("GET /calendar.ics authorized: err=%v status=%d", err, calAuth.StatusCode)
	}
	calBody, _ := io.ReadAll(calAuth.Body)
	_ = calAuth.Body.Close()
	if !strings.Contains(string(calBody), "BEGIN:VCALENDAR") {
		t.Fatalf("unexpected ICS body: %q", string(calBody))
	}

	// 3. Login to Approval Inbox -> fetch CSRF -> approve pending draft -> verify Telegram API received sendMessage.
	loginResp, err := hc.Get(baseURL + "/?token=e2e-admin-secret")
	if err != nil || loginResp.StatusCode != http.StatusSeeOther || len(loginResp.Cookies()) == 0 {
		t.Fatalf("dashboard login failed: err=%v status=%d", err, loginResp.StatusCode)
	}
	cookie := loginResp.Cookies()[0]
	_ = loginResp.Body.Close()

	idxReq, _ := http.NewRequest(http.MethodGet, baseURL+"/", nil)
	idxReq.AddCookie(cookie)
	idxResp, err := hc.Do(idxReq)
	if err != nil || idxResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /: err=%v status=%d", err, idxResp.StatusCode)
	}
	idxHTMLBytes, _ := io.ReadAll(idxResp.Body)
	_ = idxResp.Body.Close()
	idxHTML := string(idxHTMLBytes)
	if !strings.Contains(idxHTML, aprID) || !strings.Contains(idxHTML, "tg-preview") {
		t.Fatalf("expected pending approval %s and rendered preview bubble in dashboard HTML", aprID)
	}
	csrfMarker := `name="csrf" value="`
	csIdx := strings.Index(idxHTML, csrfMarker)
	if csIdx < 0 {
		t.Fatal("missing csrf hidden input")
	}
	rest := idxHTML[csIdx+len(csrfMarker):]
	csrf := rest[:strings.IndexByte(rest, '"')]

	form := url.Values{
		"csrf":   {csrf},
		"id":     {aprID},
		"action": {"approve"},
		"body":   {"Bob, quick E2E verification check?"},
	}
	decReq, _ := http.NewRequest(http.MethodPost, baseURL+"/approvals/decide", strings.NewReader(form.Encode()))
	decReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	decReq.AddCookie(cookie)
	decResp, err := hc.Do(decReq)
	if err != nil || decResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /approvals/decide failed: err=%v status=%d", err, decResp.StatusCode)
	}
	_ = decResp.Body.Close()

	tgMu.Lock()
	sentCount := len(tgMessages)
	tgMu.Unlock()
	if sentCount != 1 {
		t.Fatalf("expected 1 Telegram sendMessage dispatched end-to-end, got %d", sentCount)
	}

	// 3b. Verify /api/telemetry rejects unauthenticated requests and returns live HTTP + X-Request-ID telemetry when authenticated.
	unauthTel, _ := hc.Get(baseURL + "/api/telemetry")
	if unauthTel.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /api/telemetry without auth, got %d", unauthTel.StatusCode)
	}
	_ = unauthTel.Body.Close()

	telReq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/telemetry", nil)
	telReq.AddCookie(cookie)
	telResp, err := hc.Do(telReq)
	if err != nil || telResp.StatusCode != http.StatusOK || telResp.Header.Get("X-Request-ID") == "" {
		t.Fatalf("GET /api/telemetry failed: err=%v status=%d req_id=%q", err, telResp.StatusCode, telResp.Header.Get("X-Request-ID"))
	}
	telBody, _ := io.ReadAll(telResp.Body)
	_ = telResp.Body.Close()
	if !strings.Contains(string(telBody), `"http_requests"`) || !strings.Contains(string(telBody), `"goroutines"`) {
		t.Fatalf("unexpected /api/telemetry payload: %q", string(telBody))
	}

	// 4. Graceful shutdown drains cleanly with nil error.
	hc.CloseIdleConnections()
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("expected clean graceful shutdown, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for graceful drain")
	}
}

func TestBuildRuntimeWiresAdaptersAndEnvHelpers(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-gemini-key")
	t.Setenv("VERTEX_PROJECT", "acme-proj")
	t.Setenv("CLOUDRUN_JOB_NAME", "ghostteam-worker")
	t.Setenv("MEDIA_GCS_BUCKET", "acme-backups")
	t.Setenv("BUILDER_GITHUB_OWNER", "acme")
	t.Setenv("BUILDER_GITHUB_REPO", "demo-v0")
	t.Setenv("BUILDER_GITHUB_TOKEN", "ghp_test")
	t.Setenv("RECALL_API_KEY", "rc_test")
	t.Setenv("DASHBOARD_TOKEN", "dash_tok")
	t.Setenv("TEST_INT_VAR", "42")
	t.Setenv("TEST_BOOL_ON", "true")
	t.Setenv("TEST_BOOL_OFF", "off")

	if envInt("TEST_INT_VAR", 7) != 42 || envInt("TEST_INT_MISSING", 7) != 7 {
		t.Fatal("envInt parsing failed")
	}
	if !envBool("TEST_BOOL_ON", false) || envBool("TEST_BOOL_OFF", true) || !envBool("TEST_BOOL_MISSING", true) {
		t.Fatal("envBool parsing failed")
	}

	wlPath := filepath.Join("..", "..", "examples", "whitelist.example.json")
	dbPath := filepath.Join(t.TempDir(), "rt.db")
	rt, err := BuildRuntime(ServerConfig{
		WhitelistPath: wlPath,
		DBPath:        dbPath,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, context.Background(), nil)
	if err != nil {
		t.Fatalf("BuildRuntime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Store.Close() })

	if rt.Orchestrator == nil || rt.Recall == nil || rt.Telemetry == nil {
		t.Fatalf("expected all runtime adapters wired, got %+v", rt)
	}
}

func TestLoopbackPprofGuardAndIsolation(t *testing.T) {
	for _, allowed := range []string{"127.0.0.1:6060", "127.0.0.1:0", "localhost:6060", "[::1]:6060"} {
		if !isLoopbackListenAddr(allowed) {
			t.Fatalf("expected loopback addr %q allowed", allowed)
		}
	}
	for _, blocked := range []string{"", ":6060", "0.0.0.0:6060", "[::]:6060", "192.168.1.5:6060", "example.com:6060"} {
		if isLoopbackListenAddr(blocked) {
			t.Fatalf("expected non-loopback addr %q rejected fail-closed", blocked)
		}
	}

	pprofSrv := httptest.NewServer(newPprofMux())
	defer pprofSrv.Close()
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/goroutine?debug=1"} {
		resp, err := pprofSrv.Client().Get(pprofSrv.URL + path)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s failed: status=%v err=%v", path, resp, err)
		}
		_ = resp.Body.Close()
	}

	// Main public runtime mux MUST NOT expose /debug/pprof/.
	wlPath := filepath.Join("..", "..", "examples", "whitelist.example.json")
	rt, err := BuildRuntime(ServerConfig{
		WhitelistPath: wlPath,
		DBPath:        filepath.Join(t.TempDir(), "pprof_iso.db"),
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, context.Background(), nil)
	if err != nil {
		t.Fatalf("BuildRuntime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Store.Close() })
	rec := httptest.NewRecorder()
	rt.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil))
	if rec.Code == http.StatusOK {
		t.Fatalf("public runtime mux must never expose /debug/pprof/, got status %d", rec.Code)
	}
}

func TestRunRoleScopePreflight(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		var req struct {
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch auth {
		case "Bearer scout-ro":
			if req.Params.Name == "patch_chapter" {
				http.Error(w, "permission denied: read-only token", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"[]"}]}}`))
		case "Bearer scout-rw":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"ok"}]}}`))
		case "Bearer scout-503":
			if req.Params.Name == "patch_chapter" {
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"[]"}]}}`))
		case "Bearer compiler-ok":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"[]"}]}}`))
		default:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	// 1. Unset distinct tokens -> no-op.
	if res := runRoleScopePreflight(context.Background(), nil, false, nil, false, nil); res != nil {
		t.Fatalf("expected nil results when no distinct role tokens are configured, got %+v", res)
	}

	// 2. Read-only Scout + valid Compiler -> passes cleanly.
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	res := runRoleScopePreflight(
		context.Background(),
		ghostbook.NewClient(srv.URL, "scout-ro"), true,
		ghostbook.NewClient(srv.URL, "compiler-ok"), true,
		logger,
	)
	if len(res) != 2 || !res[0].ReadOnlyEnforced || !res[1].ReadOK {
		t.Fatalf("unexpected preflight results: %+v", res)
	}
	if !strings.Contains(buf.String(), "scout role preflight passed") || !strings.Contains(buf.String(), "compiler role preflight passed") {
		t.Fatalf("expected pass logs, got %s", buf.String())
	}

	// 3. Overly-privileged Scout -> logs high-severity warning.
	buf.Reset()
	res = runRoleScopePreflight(
		context.Background(),
		ghostbook.NewClient(srv.URL, "scout-rw"), true,
		nil, false,
		logger,
	)
	if len(res) != 1 || !res[0].Overprivileged {
		t.Fatalf("expected overly-privileged scout result, got %+v", res)
	}
	if !strings.Contains(buf.String(), "SECURITY: distinct GHOSTBOOK_SCOUT_TOKEN unexpectedly holds write scope") {
		t.Fatalf("expected high-severity security warning log, got %s", buf.String())
	}

	// 4. Auth failure -> logs error.
	buf.Reset()
	res = runRoleScopePreflight(
		context.Background(),
		ghostbook.NewClient(srv.URL, "bad-token"), true,
		nil, false,
		logger,
	)
	if len(res) != 1 || res[0].ReadOK || res[0].Err == nil {
		t.Fatalf("expected auth failure result, got %+v", res)
	}
	if !strings.Contains(buf.String(), "failed authentication/read check") {
		t.Fatalf("expected auth failure log, got %s", buf.String())
	}

	// 5. Transient 503 during write probe -> logs probe error, NOT SECURITY overprivileged warning.
	buf.Reset()
	res = runRoleScopePreflight(
		context.Background(),
		ghostbook.NewClient(srv.URL, "scout-503"), true,
		nil, false,
		logger,
	)
	if len(res) != 1 || !res[0].ReadOK || res[0].Overprivileged || res[0].Err == nil {
		t.Fatalf("expected transient probe error result, got %+v", res)
	}
	if !strings.Contains(buf.String(), "write probe failed") || strings.Contains(buf.String(), "SECURITY:") {
		t.Fatalf("expected write probe error log without SECURITY warning, got %s", buf.String())
	}
}

func TestRunValidateCheckRoles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		var req struct {
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if auth == "Bearer scout-ro" && req.Params.Name == "patch_chapter" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if auth == "Bearer scout-503" && req.Params.Name == "patch_chapter" {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"[]"}]}}`))
	}))
	defer srv.Close()

	baseWL, err := os.ReadFile(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("read example whitelist: %v", err)
	}
	var wlMap map[string]any
	if err := json.Unmarshal(baseWL, &wlMap); err != nil {
		t.Fatalf("unmarshal whitelist: %v", err)
	}
	wlMap["ghostbook_url"] = srv.URL
	rawWL, _ := json.Marshal(wlMap)
	wlPath := filepath.Join(t.TempDir(), "whitelist.json")
	if err := os.WriteFile(wlPath, rawWL, 0o600); err != nil {
		t.Fatalf("write temp whitelist: %v", err)
	}

	t.Setenv("GHOSTBOOK_BEARER_TOKEN", "shared-fallback")
	t.Setenv("GHOSTBOOK_SCOUT_TOKEN", "")
	t.Setenv("GHOSTBOOK_COMPILER_TOKEN", "")
	if err := RunValidate([]string{"--whitelist", wlPath, "--check-roles"}); err != nil {
		t.Fatalf("RunValidate --check-roles should succeed when no distinct tokens configured: %v", err)
	}

	t.Setenv("GHOSTBOOK_SCOUT_TOKEN", "scout-ro")
	t.Setenv("GHOSTBOOK_COMPILER_TOKEN", "compiler-ok")
	if err := RunValidate([]string{"--whitelist", wlPath, "--check-roles"}); err != nil {
		t.Fatalf("RunValidate --check-roles should pass for read-only scout: %v", err)
	}

	t.Setenv("GHOSTBOOK_SCOUT_TOKEN", "scout-overprivileged")
	if err := RunValidate([]string{"--whitelist", wlPath, "--check-roles"}); err == nil {
		t.Fatalf("RunValidate --check-roles should fail when scout token holds write scope")
	}

	t.Setenv("GHOSTBOOK_SCOUT_TOKEN", "scout-503")
	if err := RunValidate([]string{"--whitelist", wlPath, "--check-roles"}); err == nil {
		t.Fatalf("RunValidate --check-roles should fail closed on transient 503 write probe error")
	}
}
