package orchestrator

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type stubTokenSource struct{ tok string }

func (s stubTokenSource) Token(context.Context) (string, error) { return s.tok, nil }

func TestReleaseReadinessWatcherPromotionAndAnomalyAlerts(t *testing.T) {
	ctx := context.Background()
	var shadowPayload shadowTelemetryPayload
	shadowPayload.App = "aftershock"
	shadowPayload.Channel = "shadow"
	shadowPayload.Service = "acme-shadow.service"
	shadowPayload.CollectedAtUTC = "2026-12-19T07:00:00Z"
	shadowPayload.HealthReachable = true
	shadowPayload.GitRevision = "8a10260a"
	shadowPayload.Health = map[string]any{
		"status":            "ok",
		"hledger_strict_ok": true,
		"sqlite_wal_ok":     true,
		"within_one_cent":   true,
	}
	shadowPayload.Systemd.ActiveState = "active"
	shadowPayload.Systemd.UptimeSeconds = 26 * 3600
	shadowPayload.LogTail = []string{"line 1 cycle ok", "line 2 filings ok"}

	prodHealth := map[string]any{
		"status":         "ok",
		"git_revision":   "1111aaaa",
		"uptime_seconds": float64(72 * 3600),
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/storage/v1/b/test-bucket/o/"):
			if r.Header.Get("Authorization") != "Bearer test-gcp-token" {
				http.Error(w, "missing token", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(shadowPayload)
		case r.URL.Path == "/prod/healthz":
			_ = json.NewEncoder(w).Encode(prodHealth)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.ReleaseWatches = []config.ReleaseWatchConfig{
		{
			Name:            "Aftershock",
			Repo:            "acme/aftershock",
			TelemetryGCSURI: "gs://test-bucket/aftershock/telemetry/shadow-latest.json",
			ProdHealthURL:   srv.URL + "/prod/healthz",
			MinSoakHours:    24,
			MaxRecentErrors: 0,
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "release_watch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
	})
	orch.releaseWatchTokens = stubTokenSource{tok: "test-gcp-token"}
	orch.releaseWatchHTTP = srv.Client()
	orch.releaseWatchGCSBaseURL = srv.URL

	// 1. Clean 26h soak ahead of prod triggers exactly one promotion brief.
	t0 := time.Date(2026, 12, 19, 7, 0, 0, 0, time.UTC)
	n, err := orch.RunReleaseReadinessSweep(ctx, t0)
	if err != nil {
		t.Fatalf("RunReleaseReadinessSweep failed: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 promotion alert, got %d", n)
	}
	if len(tg.sent) == 0 || !strings.Contains(tg.sent[len(tg.sent)-1].Text, "Ready to Promote to Production") {
		t.Fatalf("expected Ready to Promote telegram alert, got %+v", tg.sent)
	}
	if !strings.Contains(tg.sent[len(tg.sent)-1].Text, "promote-prod.yml") {
		t.Fatalf("expected promote-prod.yml link in alert, got %q", tg.sent[len(tg.sent)-1].Text)
	}

	// 2. Second sweep after interval deduplicates the same soaked revision.
	n2, err := orch.RunReleaseReadinessSweep(ctx, t0.Add(time.Hour))
	if err != nil || n2 != 0 {
		t.Fatalf("expected deduplicated 0 alerts on same SHA, got n=%d err=%v", n2, err)
	}

	// 3. New revision with errors triggers an anomaly alert and blocks promotion.
	shadowPayload.GitRevision = "9b20371b"
	shadowPayload.LogSummary.ErrorLines = 2
	shadowPayload.LogSummary.RecentErrors = []string{"ERROR filing scraper HTTP 500"}
	n3, err := orch.RunReleaseReadinessSweep(ctx, t0.Add(2*time.Hour))
	if err != nil || n3 != 1 {
		t.Fatalf("expected 1 anomaly alert, got n=%d err=%v", n3, err)
	}
	if !strings.Contains(tg.sent[len(tg.sent)-1].Text, "Shadow Soak Alert") {
		t.Fatalf("expected Shadow Soak Alert, got %q", tg.sent[len(tg.sent)-1].Text)
	}

	// 4. Read-only agent tool check_release_readiness returns structured status + optional log_tail.
	toolRes, err := orch.executeAgentTool(ctx, true, config.User{TelegramID: 10001, Role: "admin"}, "check_release_readiness", map[string]any{
		"repo":         "aftershock",
		"include_logs": true,
	})
	if err != nil {
		t.Fatalf("check_release_readiness tool error: %v", err)
	}
	reports, ok := toolRes["reports"].([]ReleaseReadinessReport)
	if !ok || len(reports) != 1 {
		t.Fatalf("expected 1 report, got %+v", toolRes)
	}
	if reports[0].ReadyToPromote {
		t.Fatalf("expected ready_to_promote=false when errors exist")
	}
	if len(reports[0].LogTail) != 2 {
		t.Fatalf("expected 2 log_tail lines when include_logs=true, got %d", len(reports[0].LogTail))
	}
}
