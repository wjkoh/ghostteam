package orchestrator

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeSelfImprovePanel struct {
	discoverCalls int
	evalCalls     int
	proposals     []ImprovementProposal
	evalsByTitle  map[string]PersonaPanelEvaluation
}

func (f *fakeSelfImprovePanel) DiscoverImprovements(_ context.Context, _ SelfImproveDiscoveryRequest) ([]ImprovementProposal, error) {
	f.discoverCalls++
	return f.proposals, nil
}

func (f *fakeSelfImprovePanel) EvaluateProposal(_ context.Context, prop ImprovementProposal, _ string) (PersonaPanelEvaluation, error) {
	f.evalCalls++
	if e, ok := f.evalsByTitle[prop.Title]; ok {
		return e, nil
	}
	return PersonaPanelEvaluation{
		Reviews: []PersonaReview{
			{Persona: "product_value", Score: 0.92, Critique: "Direct user gain"},
			{Persona: "architect_security", Score: 0.90, Critique: "Clean fail-closed design"},
			{Persona: "simplicity_roi", Score: 0.88, Critique: "Small focused diff"},
			{Persona: "strategic_alignment", Score: 0.91, Critique: "Aligned with zero-custody"},
		},
		Summary: "Strong consensus across all four personas.",
	}, nil
}

type fakeSelfImproveCloudRun struct {
	dispatched []cloudrun.JobRequest
}

func (f *fakeSelfImproveCloudRun) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatched = append(f.dispatched, req)
	return cloudrun.Execution{
		TaskID: "task_auto_" + req.Kind,
		Name:   "projects/acme/locations/us-west1/jobs/worker/executions/exec-1",
	}, nil
}

type fakeBookWatcher struct {
	fakeBookClient
	latestSHA string
}

var _ ghostbook.BookWatcher = (*fakeBookWatcher)(nil)

func (f *fakeBookWatcher) ListRecentChanges(_ context.Context, _ int) ([]ghostbook.CommitSummary, error) {
	if f.latestSHA == "" {
		return nil, nil
	}
	return []ghostbook.CommitSummary{{
		CommitSHA:     f.latestSHA,
		CommitMessage: "Update chapter 04",
		FilesChanged:  []string{"04-rails.md"},
	}}, nil
}

func (f *fakeBookWatcher) GetCommitDiff(_ context.Context, _ string) (string, error) {
	return "+ Added direct PB wire confirmation", nil
}

func TestAutonomousSelfImprovementIdleGateApprovalGateAndAutonomousModes(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam", "acme/ghostbook", "acme/demo-v0"}
	wl.SelfImproveIntervalHours = 4
	wl.SelfImproveMaxPRsPerDay = 2
	wl.SelfImproveMinScore = 0.85
	wl.SelfImproveRequireApproval = true
	wl.PRCoAuthor = "Acme GhostTeam <agent@example.com>"
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "self_improve.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	cr := &fakeSelfImproveCloudRun{}
	book := &fakeBookWatcher{latestSHA: "sha_v1"}
	panel := &fakeSelfImprovePanel{
		proposals: []ImprovementProposal{
			{
				Repo:            "acme/demo-v0",
				Title:           "Add PB wire validation banner",
				ProblemEvidence: "Master Book commit sha_v1 updated Chapter 4 PB wire rule.",
				ProposedChange:  "Display non-custodial direct PB wire banner on deal ticket.",
				TriggerSource:   "Master Book commit sha_v1",
				Risk:            "low",
			},
			{
				Repo:            "acme/demo-v0",
				Title:           "Duplicate reworded wire banner for same repo",
				ProblemEvidence: "Same commit sha_v1",
				ProposedChange:  "Should be deduplicated because acme/demo-v0 already has pending card.",
				TriggerSource:   "Master Book commit sha_v1",
				Risk:            "low",
			},
			{
				Repo:            "acme/ghostteam",
				Title:           "Risky unauthenticated endpoint",
				ProblemEvidence: "Speculative shortcut",
				ProposedChange:  "Expose unauthenticated admin API",
				TriggerSource:   "Telemetry",
				Risk:            "high",
			},
			{
				Repo:               "acme/ghostbook",
				Title:              "Switch onboarding flow to multi-step wizard",
				ProblemEvidence:    "Mixed team feedback on onboarding UX",
				ProposedChange:     "Split onboarding into 4 pages",
				TriggerSource:      "Group digest",
				Risk:               "medium",
				NeedsHumanDecision: true,
			},
			{
				Repo:            "outside/unlisted-repo",
				Title:           "Should be blocked fail-closed",
				ProblemEvidence: "n/a",
				ProposedChange:  "n/a",
				TriggerSource:   "n/a",
			},
		},
		evalsByTitle: map[string]PersonaPanelEvaluation{
			"Risky unauthenticated endpoint": {
				Reviews: []PersonaReview{
					{Persona: "product_value", Score: 0.40, Critique: "Low value"},
					{Persona: "architect_security", Score: 0.10, Veto: true, Critique: "Violates fail-closed auth"},
					{Persona: "simplicity_roi", Score: 0.50, Critique: "Unneeded"},
					{Persona: "strategic_alignment", Score: 0.30, Critique: "Unsafe"},
				},
			},
			"Switch onboarding flow to multi-step wizard": {
				Reviews: []PersonaReview{
					{Persona: "product_value", Score: 0.90, Critique: "Could reduce drop-off"},
					{Persona: "architect_security", Score: 0.90, Critique: "Safe"},
					{Persona: "simplicity_roi", Score: 0.78, Critique: "Adds UI surface"},
					{Persona: "strategic_alignment", Score: 0.80, NeedsHumanDecision: true, Critique: "Design direction needs team call"},
				},
				NeedsHumanDecision: true,
				DecisionQuestion:   "온보딩 화면을 4단계 위자드로 나눌지 결정이 필요합니다.",
				DecisionOptions:    []string{"4단계로 진행", "현행 1페이지 유지", "미팅에서 논의"},
				Summary:            "High UX upside, needs human product direction.",
			},
		},
	}

	orch := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Policy:      pol,
		Telegram:    tg,
		CloudRun:    cr,
		GhostBook:   book,
		SelfImprove: panel,
	})
	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	// 1. First tick in approval-gated mode:
	// - Unanimous PR proposal queues a `self_improve_pr` approval card (ZERO auto Cloud Run dispatch!).
	// - Security-vetoed proposal drops silently into private_notes.
	// - Strategic ambiguity proposal queues a decision card.
	// - Unlisted repo proposal is ignored fail-closed.
	r1, err := orch.RunAutonomousSelfImprovement(ctx, t0)
	if err != nil {
		t.Fatalf("RunAutonomousSelfImprovement t0: %v", err)
	}
	if r1.SkippedIdle || r1.ProposalsEvaluated != 3 || r1.DispatchedPRs != 0 || r1.DecisionCards != 2 || r1.DroppedSilent != 1 {
		t.Fatalf("unexpected approval-gated result (expected 3 evaluated, 1 deduped before eval, 2 queued, 1 dropped): %+v", r1)
	}
	if len(cr.dispatched) != 0 {
		t.Fatalf("approval-gated mode must NOT auto-dispatch Cloud Run before admin approval, got %d", len(cr.dispatched))
	}

	// Approving the queued `self_improve_pr` card dispatches Cloud Run worker cleanly.
	pending, err := st.ListApprovals(ctx, "pending", 10)
	if err != nil {
		t.Fatalf("ListApprovals: %v", err)
	}
	var prAprID string
	for _, a := range pending {
		if a.Kind == "self_improve_pr" {
			prAprID = a.ID
		}
	}
	if prAprID == "" {
		t.Fatalf("expected queued self_improve_pr approval card, got %+v", pending)
	}
	if _, err := orch.ReviewApproval(ctx, prAprID, "approve", "", "", 10001); err != nil {
		t.Fatalf("approve self_improve_pr: %v", err)
	}
	if len(cr.dispatched) != 1 || !strings.Contains(cr.dispatched[0].PayloadJSON, "acme/demo-v0") {
		t.Fatalf("expected 1 Cloud Run dispatch after approval, got %+v", cr.dispatched)
	}

	// 2. Idle / Zero-Busywork Gate: 5 days later with NO Master Book commit change and NO new errors/notes ->
	// MUST skip immediately with ZERO LLM calls and ZERO PRs!
	discoverBeforeIdle := panel.discoverCalls
	tIdle := t0.Add(5 * 24 * time.Hour)
	rIdle, err := orch.RunAutonomousSelfImprovement(ctx, tIdle)
	if err != nil {
		t.Fatalf("RunAutonomousSelfImprovement idle: %v", err)
	}
	if !rIdle.SkippedIdle || panel.discoverCalls != discoverBeforeIdle {
		t.Fatalf("expected idle gate to skip with 0 LLM calls when nothing changed, got res=%+v calls=%d->%d", rIdle, discoverBeforeIdle, panel.discoverCalls)
	}

	// 3. Autonomous mode (SelfImproveRequireApproval = false) with a NEW Master Book commit SHA ->
	// unanimous proposal dispatches Cloud Run directly without waiting for approval, obeying 2-PR/day cap.
	wl.SelfImproveRequireApproval = false
	book.latestSHA = "sha_v2"
	panel.proposals = []ImprovementProposal{
		{
			Repo:            "acme/ghostteam",
			Title:           "Add chapter anchor check",
			ProblemEvidence: "Master Book commit sha_v2 added section anchors.",
			ProposedChange:  "Validate anchor slugs in compiler.",
			TriggerSource:   "Master Book commit sha_v2",
			Risk:            "low",
		},
		{
			Repo:            "acme/demo-v0",
			Title:           "Update fee table from Chapter 5",
			ProblemEvidence: "Master Book commit sha_v2 updated fee range.",
			ProposedChange:  "Sync fee labels in UI.",
			TriggerSource:   "Master Book commit sha_v2",
			Risk:            "low",
		},
		{
			Repo:            "acme/ghostbook",
			Title:           "Third proposal exceeding 2/day cap",
			ProblemEvidence: "Master Book commit sha_v2",
			ProposedChange:  "Should wait until next day.",
			TriggerSource:   "Master Book commit sha_v2",
			Risk:            "low",
		},
	}
	tAuto := tIdle.Add(5 * time.Hour)
	rAuto, err := orch.RunAutonomousSelfImprovement(ctx, tAuto)
	if err != nil {
		t.Fatalf("RunAutonomousSelfImprovement auto: %v", err)
	}
	if rAuto.DispatchedPRs != 2 || len(cr.dispatched) != 3 {
		t.Fatalf("expected exactly 2 autonomous PRs capped per day (3 total dispatched), got rAuto=%+v total=%d", rAuto, len(cr.dispatched))
	}
	// Regression: Cloud Run worker agent_runner.py strictly requires payload.objective (never payload.task),
	// 5-section PR template, and configured Co-authored-by trailer.
	for i, job := range cr.dispatched {
		if !strings.Contains(job.PayloadJSON, `"objective":`) || strings.Contains(job.PayloadJSON, `"task":`) {
			t.Fatalf("dispatched job %d missing required payload.objective contract: %s", i, job.PayloadJSON)
		}
		if !strings.Contains(job.PayloadJSON, "Complexity Audit") || !strings.Contains(job.PayloadJSON, "Net Positive vs. Net Negative") || !strings.Contains(job.PayloadJSON, "Co-authored-by: Acme GhostTeam") {
			t.Fatalf("dispatched job %d missing 5-section PR template or Co-authored-by trailer: %s", i, job.PayloadJSON)
		}
	}
}
