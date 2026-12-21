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

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type stubTokenSource struct{ tok string }

func (s stubTokenSource) Token(context.Context) (string, error) { return s.tok, nil }

func TestReleaseReadinessWatcherPromotionAndAnomalyAlerts(t *testing.T) {
	ctx := context.Background()
	var shadowPayload shadowTelemetryPayload
	shadowPayload.App = "service-alpha"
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
			Name:            "Service Alpha",
			Repo:            "acme/service-alpha",
			TelemetryGCSURI: "gs://test-bucket/service-alpha/telemetry/shadow-latest.json",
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

	// 4. Read-only agent tool check_release_readiness returns structured status + optional log_tail for admin, and denies non-admin.
	toolRes, err := orch.executeAgentTool(ctx, true, config.User{TelegramID: 10001, Tier: config.TierPilotAdmin, Role: "admin"}, "check_release_readiness", map[string]any{
		"repo":         "service-alpha",
		"include_logs": true,
	})
	if err != nil {
		t.Fatalf("check_release_readiness tool error: %v", err)
	}
	nonAdminRes, err := orch.executeAgentTool(ctx, true, config.User{TelegramID: 10002, Tier: config.TierProactivePilot}, "check_release_readiness", map[string]any{
		"repo": "service-alpha",
	})
	if err != nil {
		t.Fatalf("non-admin check_release_readiness unexpected err: %v", err)
	}
	if _, hasErr := nonAdminRes["error"]; !hasErr {
		t.Fatalf("expected non-admin check_release_readiness to be denied, got %+v", nonAdminRes)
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

type stubWorkflowDispatcher struct {
	PRGitHubClient
	compareResp builder.CommitCompareSnapshot
	compareErr  error
	calls       []struct {
		owner, repo, workflow, ref string
		inputs                     map[string]string
	}
}

func (s *stubWorkflowDispatcher) DispatchWorkflow(_ context.Context, owner, repo, workflowFile, ref string, inputs map[string]string) error {
	s.calls = append(s.calls, struct {
		owner, repo, workflow, ref string
		inputs                     map[string]string
	}{owner, repo, workflowFile, ref, inputs})
	return nil
}

func (s *stubWorkflowDispatcher) CompareCommits(_ context.Context, _, _, _, _ string) (builder.CommitCompareSnapshot, error) {
	if s.compareErr != nil {
		return builder.CommitCompareSnapshot{}, s.compareErr
	}
	return s.compareResp, nil
}

func TestReleaseWatchApprovalPromoteAndFailClosed(t *testing.T) {
	ctx := context.Background()
	var shadowPayload shadowTelemetryPayload
	shadowPayload.App = "acme-web"
	shadowPayload.Channel = "dev"
	shadowPayload.Service = "acme-web-dev.service"
	shadowPayload.CollectedAtUTC = "2026-12-20T19:00:00Z"
	shadowPayload.HealthReachable = true
	shadowPayload.GitRevision = "da7c8f13"
	shadowPayload.DeployedRelease.SHA = "da7c8f13658d6e6b08bd7bfabf4fec89fe7b0a4d"
	shadowPayload.Health = map[string]any{
		"status":        "ready",
		"sqlite_wal_ok": true,
	}
	shadowPayload.Systemd.ActiveState = "active"
	shadowPayload.Systemd.UptimeSeconds = 3 * 3600

	prodHealth := map[string]any{
		"status":        "ready",
		"build_version": "v0.1.0",
		"git_revision":  "1a7d95f",
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/storage/v1/b/test-bucket/o/"):
			_ = json.NewEncoder(w).Encode(shadowPayload)
		case r.URL.Path == "/prod/readyz":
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
			Name:                 "Acme Web",
			Repo:                 "acme/web",
			TelemetryGCSURI:      "gs://test-bucket/acme-web/telemetry/dev-latest.json",
			ProdHealthURL:        srv.URL + "/prod/readyz",
			MinSoakHours:         2,
			MaxRecentErrors:      0,
			AllowApprovalPromote: true,
		},
		{
			Name:                 "Acme Trading",
			Repo:                 "acme/trading",
			TelemetryGCSURI:      "gs://test-bucket/acme-trading/telemetry/shadow-latest.json",
			ProdHealthURL:        srv.URL + "/prod/readyz",
			MinSoakHours:         24,
			MaxRecentErrors:      0,
			AllowApprovalPromote: false,
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "promote.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	disp := &stubWorkflowDispatcher{}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		PRGitHub:  disp,
	})
	orch.releaseWatchTokens = stubTokenSource{tok: "test-gcp-token"}
	orch.releaseWatchHTTP = srv.Client()
	orch.releaseWatchGCSBaseURL = srv.URL

	t0 := time.Date(2026, 12, 20, 19, 0, 0, 0, time.UTC)
	n, err := orch.RunReleaseReadinessSweep(ctx, t0)
	if err != nil || n != 1 {
		t.Fatalf("expected 1 promote_release card queued, got n=%d err=%v", n, err)
	}
	pending, err := st.ListApprovals(ctx, "pending", 10)
	if err != nil || len(pending) != 1 || pending[0].Kind != "promote_release" {
		t.Fatalf("expected 1 pending promote_release approval, got %+v err=%v", pending, err)
	}

	// Approving the allowlisted opt-in repo dispatches promote-prod.yml with bumped tag + exact source_sha.
	admins := wl.AdminUsers()
	if _, err := orch.ReviewApproval(ctx, pending[0].ID, "approve", "", "", admins[0].TelegramID); err != nil {
		t.Fatalf("approve promote_release: %v", err)
	}
	if len(disp.calls) != 1 {
		t.Fatalf("expected 1 workflow dispatch, got %d", len(disp.calls))
	}
	got := disp.calls[0]
	if got.owner != "acme" || got.repo != "web" || got.workflow != "promote-prod.yml" || got.ref != "main" {
		t.Fatalf("unexpected dispatch target: %+v", got)
	}
	if got.inputs["version_tag"] != "v0.1.1" || got.inputs["source_sha"] != "da7c8f13658d6e6b08bd7bfabf4fec89fe7b0a4d" {
		t.Fatalf("unexpected dispatch inputs: %+v", got.inputs)
	}

	// Fail-closed: a repo without allow_approval_promote must NEVER dispatch even if an approval row exists.
	badMeta, _ := json.Marshal(PromoteReleaseMeta{
		Name:           "Acme Trading",
		Repo:           "acme/trading",
		ShadowRevision: "da7c8f13",
		VersionTag:     "v0.1.1",
	})
	badID, err := st.CreateApproval(ctx, store.Approval{
		Kind:         "promote_release",
		TargetUserID: admins[0].TelegramID,
		TicketID:     "acme/trading@da7c8f13",
		Body:         "forged promote",
		MetadataJSON: string(badMeta),
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	if _, err := orch.ReviewApproval(ctx, badID, "approve", "", "", admins[0].TelegramID); err == nil {
		t.Fatalf("expected fail-closed error for repo with allow_approval_promote=false")
	}
	if len(disp.calls) != 1 {
		t.Fatalf("expected no additional workflow dispatch on forbidden repo, got %d", len(disp.calls))
	}

	// Prefix SHA match check: 7-char vs 8-char matching prefix reports AheadOfProd=false.
	prodHealth["git_revision"] = "da7c8f1"
	rep := orch.inspectReleaseWatch(ctx, wl.ReleaseWatches[0], false)
	if rep.AheadOfProd {
		t.Fatalf("expected AheadOfProd=false when prod 7-char rev matches shadow 8-char rev")
	}

	// Zero-touch AutoPromote:
	// 1) Schema migration diff MUST fail closed and queue a manual promote_release approval card.
	wl.ReleaseWatches[0].AutoPromote = true
	prodHealth["build_version"] = "main-da7c8f13"
	prodHealth["git_revision"] = "da7c8f13"
	shadowPayload.GitRevision = "f9999999"
	shadowPayload.DeployedRelease.SHA = "f999999900000000000000000000000000000000"
	disp.compareResp = builder.CommitCompareSnapshot{
		BaseSHA: "da7c8f13658d6e6b08bd7bfabf4fec89fe7b0a4d",
		HeadSHA: shadowPayload.DeployedRelease.SHA,
		Files: []builder.CommitCompareFile{
			{Filename: "internal/store/migrations.go", Status: "modified", Patch: "+ALTER TABLE deals ADD COLUMN tier TEXT;"},
		},
	}
	nBlocked, err := orch.RunReleaseReadinessSweep(ctx, t0.Add(time.Hour))
	if err != nil || nBlocked != 1 {
		t.Fatalf("expected 1 manual fallback approval for schema migration, got n=%d err=%v", nBlocked, err)
	}
	if len(disp.calls) != 1 {
		t.Fatalf("expected zero auto-promote dispatch on schema migration, got %d total calls", len(disp.calls))
	}
	pendingAfterSchema, _ := st.ListApprovals(ctx, "pending", 10)
	foundSchemaCard := false
	for _, a := range pendingAfterSchema {
		if a.Kind == "promote_release" && strings.Contains(a.Body, "Auto-promote blocked") && strings.Contains(a.Body, "migrations.go") {
			foundSchemaCard = true
		}
	}
	if !foundSchemaCard {
		t.Fatalf("expected rollback-risk manual promote_release card, got %+v", pendingAfterSchema)
	}

	// 2) Clean UI-only diff auto-promotes with monotonic semver v0.1.3 and arms the 15m watchdog.
	shadowPayload.GitRevision = "e1234567"
	shadowPayload.DeployedRelease.SHA = "e1234567890abcdef1234567890abcdef1234567"
	disp.compareResp = builder.CommitCompareSnapshot{
		BaseSHA: "da7c8f13658d6e6b08bd7bfabf4fec89fe7b0a4d",
		HeadSHA: shadowPayload.DeployedRelease.SHA,
		Files: []builder.CommitCompareFile{
			{Filename: "internal/web/views/sfo_onboarding.templ", Status: "modified", Patch: "+<p>Updated copy</p>"},
		},
	}
	nAuto, err := orch.RunReleaseReadinessSweep(ctx, t0.Add(2*time.Hour))
	if err != nil || nAuto != 1 {
		t.Fatalf("expected 1 auto-promote dispatch, got n=%d err=%v", nAuto, err)
	}
	if len(disp.calls) != 2 {
		t.Fatalf("expected 2 total workflow dispatches, got %d", len(disp.calls))
	}
	if disp.calls[1].inputs["version_tag"] != "v0.1.3" {
		t.Fatalf("expected sequential v0.1.3, got %q", disp.calls[1].inputs["version_tag"])
	}
	if disp.calls[1].inputs["source_sha"] != "e1234567890abcdef1234567890abcdef1234567" {
		t.Fatalf("expected exact source_sha on auto-promote, got %q", disp.calls[1].inputs["source_sha"])
	}

	// 3) Post-promotion watchdog observes prod flip to new rev, then fail sqlite -> triggers auto-rollback!
	prodHealth["git_revision"] = "e1234567"
	prodHealth["status"] = "ready"
	prodHealth["sqlite"] = "ok"
	if _, err := orch.RunReleaseReadinessSweep(ctx, t0.Add(2*time.Hour+3*time.Minute)); err != nil {
		t.Fatalf("watchdog healthy probe: %v", err)
	}
	prodHealth["status"] = "degraded"
	prodHealth["sqlite"] = "error"
	nRB, err := orch.RunReleaseReadinessSweep(ctx, t0.Add(2*time.Hour+6*time.Minute))
	if err != nil || nRB < 1 {
		t.Fatalf("expected watchdog rollback alert, got n=%d err=%v", nRB, err)
	}
	if len(disp.calls) != 3 {
		t.Fatalf("expected 3rd workflow dispatch for automatic rollback, got %d", len(disp.calls))
	}
	if disp.calls[2].inputs["source_sha"] != "da7c8f13658d6e6b08bd7bfabf4fec89fe7b0a4d" {
		t.Fatalf("expected rollback to previous prod SHA, got %+v", disp.calls[2].inputs)
	}
	if disp.calls[2].inputs["version_tag"] != "v0.1.3-rb" {
		t.Fatalf("expected rollback tag v0.1.3-rb, got %q", disp.calls[2].inputs["version_tag"])
	}
}
