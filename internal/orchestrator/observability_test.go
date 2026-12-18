package orchestrator

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/observability"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeServiceObserver struct {
	reports map[string]observability.ServiceReport
	calls   int
}

func (f *fakeServiceObserver) ProbeService(_ context.Context, svc config.MonitoredService, now time.Time) observability.ServiceReport {
	f.calls++
	if rep, ok := f.reports[strings.ToLower(svc.Repo)]; ok {
		rep.CheckedAt = now.UTC()
		return rep
	}
	return observability.ServiceReport{
		Name:         svc.Name,
		Repo:         svc.Repo,
		CheckedAt:    now.UTC(),
		HealthStatus: "ok",
	}
}

type fakeAuditGitHubClient struct {
	*fakeRepoGitHubClient
	headSHAs map[string]string
}

func (f *fakeAuditGitHubClient) GetDefaultBranchHeadSHA(_ context.Context, owner, repo string) (string, string, error) {
	return "main", f.headSHAs[strings.ToLower(owner+"/"+repo)], nil
}

func (f *fakeAuditGitHubClient) ListFailedWorkflowRuns(_ context.Context, _, _, _ string, _ int) ([]builder.WorkflowRunSummary, error) {
	return nil, nil
}

func TestServiceObservabilitySweepFeedsSignalsAndTools(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam", "acme/ghostbook", "acme/demo-v0"}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	obs := &fakeServiceObserver{
		reports: map[string]observability.ServiceReport{
			"acme/ghostbook": {
				Name:            "ghostbook",
				Repo:            "acme/ghostbook",
				HealthStatus:    "degraded",
				TelemetryErrors: []string{"[ERROR] sqlite busy on chapter patch"},
			},
			"acme/demo-v0": {
				Name:         "demo-v0",
				Repo:         "acme/demo-v0",
				HealthStatus: "down",
				HealthError:  "HTTP 503: service unavailable",
				FailedCIRuns: []builder.WorkflowRunSummary{
					{ID: 501, Name: "Build", Branch: "main", Conclusion: "failure", URL: "https://github.com/acme/demo-v0/actions/runs/501"},
				},
			},
		},
	}

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		Observer:  obs,
	})

	now := time.Date(2026, 12, 17, 20, 0, 0, 0, time.UTC)
	checked, issuesFound, err := orch.RunServiceObservabilitySweep(context.Background(), now)
	if err != nil {
		t.Fatalf("RunServiceObservabilitySweep: %v", err)
	}
	if checked != 3 || issuesFound != 2 {
		t.Fatalf("expected 3 checked services & 2 with issues, got checked=%d issues=%d", checked, issuesFound)
	}

	// Verify signals propagate into collectSelfImproveSignals across all repos.
	_, _, _, recentErrors, _, _ := orch.collectSelfImproveSignals(context.Background())
	if !strings.Contains(recentErrors, "acme/ghostbook") || !strings.Contains(recentErrors, "acme/demo-v0") || !strings.Contains(recentErrors, "HTTP 503") {
		t.Fatalf("expected cross-service errors in self-improve signals, got: %s", recentErrors)
	}

	// Verify read-only get_service_observability tool returns all 3 reports.
	res, err := orch.executeAgentTool(context.Background(), true, wl.AdminUsers()[0], "get_service_observability", map[string]any{})
	if err != nil {
		t.Fatalf("get_service_observability: %v", err)
	}
	if res["count"] != 3 {
		t.Fatalf("expected 3 services in get_service_observability, got %+v", res)
	}

	// Verify cadence gate prevents redundant polling within 15m.
	prevCalls := obs.calls
	checked2, _, err := orch.RunServiceObservabilitySweep(context.Background(), now.Add(5*time.Minute))
	if err != nil || checked2 != 0 || obs.calls != prevCalls {
		t.Fatalf("expected 15m cadence skip, got checked=%d calls=%d err=%v", checked2, obs.calls, err)
	}
}

func TestWeeklyCodebaseAuditCommitGatedAndFilesIssue(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/demo-v0"}
	wl.CodebaseAuditIntervalDays = 7
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := &fakeAuditGitHubClient{
		fakeRepoGitHubClient: &fakeRepoGitHubClient{
			fakeGitHubIssueClient: newFakeGitHubIssueClient(),
			repoFiles: map[string]builder.RepoContent{
				"acme/demo-v0:": {Path: "", Kind: "dir", Entries: []string{"src/auth.ts"}},
			},
		},
		headSHAs: map[string]string{
			"acme/demo-v0": "sha_commit_1",
		},
	}
	loop := &fakeResearchAgentLoop{
		runFn: func(ctx context.Context, req AgentLoopRequest) (AgentLoopResult, error) {
			_, _ = req.Execute(ctx, "read_github_repo_file", map[string]any{"repo": "acme/demo-v0", "path": ""})
			return AgentLoopResult{
				Text:      `[{"title":"Add unit tests for token expiry validation in src/auth.ts","problem_evidence":"src/auth.ts has no test coverage for expired bearer tokens.","proposed_change":"Add expired-token unit tests in src/auth.test.ts.","risk":"low"}]`,
				TurnsUsed: 2,
				ToolCalls: []string{"read_github_repo_file"},
			}, nil
		},
	}

	orch := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Policy:      policy.New(wl, st),
		PRGitHub:    gh,
		AgentLoop:   loop,
		SelfImprove: &fakeIssueSelfImprovePanel{},
	})

	t0 := time.Date(2026, 12, 17, 21, 0, 0, 0, time.UTC)

	// 1. Initial audit sees new HEAD SHA -> audits repo and files 1 agent-proposal GitHub issue.
	audited, proposed, err := orch.RunWeeklyCodebaseAudit(context.Background(), t0)
	if err != nil {
		t.Fatalf("RunWeeklyCodebaseAudit: %v", err)
	}
	if audited != 1 || proposed != 1 || len(gh.createdIssues) != 1 {
		t.Fatalf("expected 1 audited & 1 proposed issue, got audited=%d proposed=%d created=%d", audited, proposed, len(gh.createdIssues))
	}

	// 2. 8 days later with SAME HEAD SHA -> commit-gated skip ($0 LLM spend!).
	audited2, proposed2, err := orch.RunWeeklyCodebaseAudit(context.Background(), t0.Add(8*24*time.Hour))
	if err != nil {
		t.Fatalf("RunWeeklyCodebaseAudit unchanged SHA: %v", err)
	}
	if audited2 != 0 || proposed2 != 0 || loop.calls != 1 {
		t.Fatalf("expected commit-gated skip on unchanged SHA, got audited=%d proposed=%d loopCalls=%d", audited2, proposed2, loop.calls)
	}

	// 3. 16 days later after a NEW commit lands -> runs audit again (dedup blocks re-filing identical open issue).
	gh.headSHAs["acme/demo-v0"] = "sha_commit_2"
	audited3, proposed3, err := orch.RunWeeklyCodebaseAudit(context.Background(), t0.Add(16*24*time.Hour))
	if err != nil {
		t.Fatalf("RunWeeklyCodebaseAudit new SHA: %v", err)
	}
	if audited3 != 1 || proposed3 != 0 || loop.calls != 2 {
		t.Fatalf("expected re-audit on new SHA with duplicate suppressed, got audited=%d proposed=%d loopCalls=%d", audited3, proposed3, loop.calls)
	}

	// 4. Global /pause fails closed.
	_ = st.SetPaused(context.Background(), true, "test")
	if _, _, err := orch.RunWeeklyCodebaseAudit(context.Background(), t0.Add(30*24*time.Hour)); err != policy.ErrSystemPaused {
		t.Fatalf("expected ErrSystemPaused while paused, got %v", err)
	}
}

func TestWeeklyCodebaseAuditFailureBacksOffWithoutPoisoningSHA(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/demo-v0"}
	wl.CodebaseAuditIntervalDays = 7
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := &fakeAuditGitHubClient{
		fakeRepoGitHubClient: &fakeRepoGitHubClient{
			fakeGitHubIssueClient: newFakeGitHubIssueClient(),
			repoFiles:             map[string]builder.RepoContent{"acme/demo-v0:": {Path: "", Kind: "dir", Entries: []string{"README.md"}}},
		},
		headSHAs: map[string]string{"acme/demo-v0": "sha_transient_1"},
	}

	failNext := true
	loop := &fakeResearchAgentLoop{
		runFn: func(_ context.Context, _ AgentLoopRequest) (AgentLoopResult, error) {
			if failNext {
				return AgentLoopResult{}, context.DeadlineExceeded
			}
			return AgentLoopResult{Text: `[]`, TurnsUsed: 2, ToolCalls: []string{"read_github_repo_file"}}, nil
		},
	}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		PRGitHub:  gh,
		AgentLoop: loop,
	})

	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	// 1. Transient error fails without poisoning lastSHAKey.
	audited1, _, err := orch.RunWeeklyCodebaseAudit(context.Background(), t0)
	if err != nil || audited1 != 0 {
		t.Fatalf("expected 0 audited on transient error, got audited=%d err=%v", audited1, err)
	}
	if sha, exists, _ := st.GetRuntimeValue(context.Background(), codebaseAuditLastSHAPrefix+"acme/demo-v0"); exists && sha != "" {
		t.Fatalf("transient failure must NOT poison lastSHAKey, got %q", sha)
	}

	// 2. 15 minutes later -> still within 1h backoff window (no tight-loop spinning).
	failNext = false
	audited2, _, err := orch.RunWeeklyCodebaseAudit(context.Background(), t0.Add(15*time.Minute))
	if err != nil || audited2 != 0 || loop.calls != 1 {
		t.Fatalf("expected 1h backoff skip, got audited=%d calls=%d err=%v", audited2, loop.calls, err)
	}

	// 3. 65 minutes later -> retries cleanly and succeeds for the exact same SHA!
	audited3, _, err := orch.RunWeeklyCodebaseAudit(context.Background(), t0.Add(65*time.Minute))
	if err != nil || audited3 != 1 || loop.calls != 2 {
		t.Fatalf("expected successful retry after 1h backoff, got audited=%d calls=%d err=%v", audited3, loop.calls, err)
	}
	if sha, exists, _ := st.GetRuntimeValue(context.Background(), codebaseAuditLastSHAPrefix+"acme/demo-v0"); !exists || sha != "sha_transient_1" {
		t.Fatalf("expected lastSHAKey recorded after successful audit, got %q", sha)
	}
}
