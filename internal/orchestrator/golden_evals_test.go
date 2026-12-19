package orchestrator

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

func TestGoldenEvalCaptureOnMergedPRAndModelRadarSummary(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "golden_orch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	queue := []trackedPRReview{{
		Repo:       "acme/ghostteam",
		Owner:      "acme",
		RepoName:   "ghostteam",
		PRNumber:   77,
		PRURL:      "https://github.com/acme/ghostteam/pull/77",
		Title:      "Add golden eval exporter",
		Summary:    "Requested by dev@example.com with token " + "ghp_" + "1234567890abcdefghij123456",
		EnqueuedAt: t0.Add(-5 * time.Second),
		Stage:      "awaiting_human",
	}}
	rawQueue, err := json.Marshal(queue)
	if err != nil {
		t.Fatalf("marshal queue: %v", err)
	}
	ctx := context.Background()
	if err := st.SetRuntimeValue(ctx, prReviewGateQueueKey, string(rawQueue)); err != nil {
		t.Fatalf("SetRuntimeValue: %v", err)
	}

	gh := &fakePRGitHub{
		snap: builder.PRSnapshot{
			Number: 77,
			State:  "closed",
			Merged: true,
			Title:  "Add golden eval exporter",
			Body:   "Contact dev@example.com for details.",
		},
	}
	catalog := &fakeModelCatalog{
		active: "gemini-4-neon",
		models: []PublisherModel{
			{ID: "gemini-4-neon", LaunchStage: "GA"},
		},
		smokeResults: map[string]ModelSmokeTestResult{
			"gemini-helium": {ModelID: "gemini-helium", OK: true, ThinkingOK: true, LatencyMS: 250},
		},
	}
	pol := policy.New(wl, st)
	orch := New(Dependencies{
		Whitelist:    wl,
		Store:        st,
		Policy:       pol,
		Telegram:     &fakeTG{pol: pol, store: st},
		PRGitHub:     gh,
		PRReviewer:   &fakePRReviewPanel{},
		ModelCatalog: catalog,
	})

	// 1. Reconcile merged PR -> captures scrubbed golden eval task.
	if n := orch.ReconcileOpenPRReviews(ctx, t0); n != 1 {
		t.Fatalf("expected 1 merged PR processed, got %d", n)
	}
	tasks, err := st.ListGoldenEvalTasks(ctx, 10)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 golden eval task after PR merge, got len=%d err=%v", len(tasks), err)
	}
	if tasks[0].TaskID != "pr:acme/ghostteam:77" || tasks[0].Category != "autonomous_pr" || tasks[0].BaselineModel != "gemini-4-neon" || tasks[0].BaselineLatencyMS != 5000 {
		t.Fatalf("unexpected captured golden eval task: %+v", tasks[0])
	}
	if strings.Contains(tasks[0].Instruction, "dev@example.com") || strings.Contains(tasks[0].Instruction, "ghp_") {
		t.Fatalf("expected zero PII/secrets in captured instruction, got %q", tasks[0].Instruction)
	}

	// 2. Seed ModelRadar baseline and then detect a newly GA flagship model.
	if _, err := orch.RunModelRadarSweep(ctx, t0); err != nil {
		t.Fatalf("ModelRadar seed: %v", err)
	}
	catalog.models = append(catalog.models, PublisherModel{ID: "gemini-helium", LaunchStage: "GA"})
	if n, err := orch.RunModelRadarSweep(ctx, t0.Add(25*time.Hour)); err != nil || n != 1 {
		t.Fatalf("ModelRadar sweep: got n=%d err=%v, want 1", n, err)
	}
	goal, found, err := st.FindGoalBySourceRef(ctx, "model_radar:gemini-helium")
	if err != nil || !found {
		t.Fatalf("expected ModelRadar inbox goal, found=%v err=%v", found, err)
	}
	if !strings.Contains(goal.Description, "Available golden eval tasks: 1") || !strings.Contains(goal.Description, "ghostteam export-evals") {
		t.Fatalf("expected golden eval summary and export-evals recommendation in ModelRadar goal:\n%s", goal.Description)
	}
}
