package orchestrator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/email"
	"github.com/wjkoh/ghostteam/internal/persona"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeOntologyBook struct {
	mu            sync.Mutex
	toc           string
	tools         []string
	queryCalls    int
	updateCalls   int
	lastUpdateMsg string
}

func (f *fakeOntologyBook) Search(_ context.Context, _ string) (string, error) { return "", nil }
func (f *fakeOntologyBook) TableOfContents(_ context.Context) (string, error)  { return f.toc, nil }
func (f *fakeOntologyBook) ReadChapter(_ context.Context, slug string) (string, error) {
	return "# " + slug, nil
}
func (f *fakeOntologyBook) PatchChapter(_ context.Context, _, _, _ string) error { return nil }
func (f *fakeOntologyBook) PatchChapterSurgical(_ context.Context, _, _, _, _, _ string) error {
	return nil
}

func (f *fakeOntologyBook) ListMCPTools(_ context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tools...), nil
}

func (f *fakeOntologyBook) QueryGraph(_ context.Context, _ map[string]any) (string, error) {
	f.mu.Lock()
	f.queryCalls++
	f.mu.Unlock()
	return `{"nodes":[],"edges":[]}`, nil
}

func (f *fakeOntologyBook) UpdateOntology(_ context.Context, args map[string]any) (string, error) {
	f.mu.Lock()
	f.updateCalls++
	if m, ok := args["commit_message"].(string); ok {
		f.lastUpdateMsg = m
	}
	f.mu.Unlock()
	return `{"entity_count":4,"relation_count":3}`, nil
}

type fakeInboxAgentLoop struct {
	mu           sync.Mutex
	calls        int
	lastMaxTurns int
	runFn        func(ctx context.Context, req AgentLoopRequest) (AgentLoopResult, error)
}

func (f *fakeInboxAgentLoop) RunAgentLoop(ctx context.Context, req AgentLoopRequest) (AgentLoopResult, error) {
	f.mu.Lock()
	f.calls++
	f.lastMaxTurns = req.MaxTurns
	fn := f.runFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return AgentLoopResult{Text: "done", TurnsUsed: 1}, nil
}

func TestInboxGoal_TimeAndConditionGatingAndPostMergeBackfill(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	// Keep generic autonomous goal loops OFF to verify explicit [inbox] tasks still execute when ready.
	wl.EnableAutonomousGoalLoops = false
	wl.SelfImproveRepos = []string{"acme/ghostbook"}

	var graphReady atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graph" && graphReady.Load() {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	wl.GhostbookURL = srv.URL

	st, err := store.Open(filepath.Join(t.TempDir(), "inbox.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	book := &fakeOntologyBook{
		toc:   "01-overview: Overview\n02-architecture: Architecture",
		tools: []string{"read_chapter", "patch_chapter"}, // update_ontology not live yet
	}
	loop := &fakeInboxAgentLoop{
		runFn: func(ctx context.Context, req AgentLoopRequest) (AgentLoopResult, error) {
			if _, err := req.Execute(ctx, "get_table_of_contents", map[string]any{}); err != nil {
				return AgentLoopResult{}, err
			}
			if _, err := req.Execute(ctx, "query_graph", map[string]any{"query": "acme"}); err != nil {
				return AgentLoopResult{}, err
			}
			if _, err := req.Execute(ctx, "update_ontology", map[string]any{
				"commit_message":   "seed initial knowledge graph",
				"add_entity_types": []any{"organization", "system"},
			}); err != nil {
				return AgentLoopResult{}, err
			}
			return AgentLoopResult{
				Text:      "Seeded 4 entities and 3 relations into src/ONTOLOGY.json.",
				TurnsUsed: 3,
				ToolCalls: []string{"get_table_of_contents", "query_graph", "update_ontology"},
			}, nil
		},
	}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		GhostBook: book,
		AgentLoop: loop,
	})

	ctx := context.Background()
	t0 := time.Date(2026, 12, 18, 22, 0, 0, 0, time.UTC)

	// 1. Seed a stale goal referencing acme/ghostbook#1 and run post-merge reconciliation for PR #2.
	staleID, err := st.UpsertGoal(ctx, store.Goal{
		Title:       "[builder] Implement GhostBook ontology graph (acme/ghostbook#1)",
		Description: "Track acme/ghostbook#1 until merged.",
		Status:      "active",
		Priority:    30,
	})
	if err != nil {
		t.Fatalf("UpsertGoal stale: %v", err)
	}

	orch.reconcileGoalsOnPRMerge(ctx, "acme", "ghostbook", 2, "Add native ontology graph and update_ontology MCP tool", "Closes #1", "", []int{1}, 10001, t0)

	// Verify stale goal was auto-completed and condition-gated backfill inbox goal was enqueued.
	allGoals, err := st.ListGoals(ctx, "")
	if err != nil {
		t.Fatalf("ListGoals: %v", err)
	}
	foundStaleCompleted := false
	foundBackfill := false
	for _, g := range allGoals {
		if g.ID == staleID && g.Status == "completed" {
			foundStaleCompleted = true
		}
		if g.SourceRef == "pr_merged:acme/ghostbook#2:backfill_graph" && g.Status == "active" {
			foundBackfill = true
			if !strings.Contains(g.WaitCondition, "http_200:"+srv.URL+"/graph") || !strings.Contains(g.WaitCondition, "mcp_tool:update_ontology") {
				t.Fatalf("unexpected backfill wait_condition: %q", g.WaitCondition)
			}
		}
	}
	if !foundStaleCompleted || !foundBackfill {
		t.Fatalf("expected stale completed (%v) and backfill queued (%v); goals=%+v", foundStaleCompleted, foundBackfill, allGoals)
	}

	// 2. Also schedule a future time-gated task via the schedule_inbox_task agent tool (before the 2h docs debounce).
	futureTS := t0.Add(1 * time.Hour)
	if res, err := orch.executeAgentTool(ctx, true, config.User{Tier: config.TierProactivePilot}, "schedule_inbox_task", map[string]any{
		"title":        "Blocked for non-admin in read-only",
		"instructions": "Must fail",
	}); err != nil || res["error"] == nil {
		t.Fatalf("expected schedule_inbox_task blocked for non-admin in read-only mode, got %+v err=%v", res, err)
	}
	schedRes, err := orch.executeAgentTool(ctx, false, config.User{Tier: config.TierPilotAdmin, TelegramID: 10001}, "schedule_inbox_task", map[string]any{
		"title":             "Follow up on Dec 21 checklist",
		"instructions":      "Review alignment matrix after target date.",
		"run_after_rfc3339": futureTS.Format(time.RFC3339),
		"source_ref":        "future:dec21",
	})
	if err != nil || schedRes["created"] != true {
		t.Fatalf("schedule_inbox_task failed: %+v err=%v", schedRes, err)
	}

	// 3. Supervisor tick while /graph is 404 and update_ontology is absent -> ZERO LLM calls!
	res1, err := orch.RunSupervisorTick(ctx, t0.Add(5*time.Minute))
	if err != nil {
		t.Fatalf("RunSupervisorTick #1: %v", err)
	}
	if res1.GoalsWorked != 0 || loop.calls != 0 {
		t.Fatalf("expected 0 goals worked while conditions/time unsatisfied, got worked=%d loopCalls=%d", res1.GoalsWorked, loop.calls)
	}

	// 4. Flip /graph -> 200 AND advertise update_ontology -> backfill task wakes immediately with 16 turns!
	graphReady.Store(true)
	book.tools = append(book.tools, "update_ontology")

	res2, err := orch.RunSupervisorTick(ctx, t0.Add(10*time.Minute))
	if err != nil {
		t.Fatalf("RunSupervisorTick #2: %v", err)
	}
	if res2.GoalsWorked != 1 || loop.calls != 1 || loop.lastMaxTurns != 16 {
		t.Fatalf("expected backfill goal executed with 16 maxTurns, got worked=%d calls=%d maxTurns=%d", res2.GoalsWorked, loop.calls, loop.lastMaxTurns)
	}
	if book.queryCalls != 1 || book.updateCalls != 1 || book.lastUpdateMsg != "seed initial knowledge graph" {
		t.Fatalf("expected query_graph and update_ontology invoked, got query=%d update=%d msg=%q", book.queryCalls, book.updateCalls, book.lastUpdateMsg)
	}

	// Future task must STILL be parked because now < futureTS.
	futGoal, found, err := st.FindGoalBySourceRef(ctx, "future:dec21")
	if err != nil || !found || futGoal.Status != "active" {
		t.Fatalf("expected future goal still active/waiting before run_after, got %+v found=%v err=%v", futGoal, found, err)
	}

	// 5. Advance clock past futureTS -> future task wakes and completes!
	res3, err := orch.RunSupervisorTick(ctx, futureTS.Add(time.Minute))
	if err != nil {
		t.Fatalf("RunSupervisorTick #3: %v", err)
	}
	if res3.GoalsWorked != 1 || loop.calls != 2 {
		t.Fatalf("expected future goal executed after run_after, got worked=%d calls=%d", res3.GoalsWorked, loop.calls)
	}
	futGoalAfter, _, _ := st.FindGoalBySourceRef(ctx, "future:dec21")
	if futGoalAfter.Status != "completed" {
		t.Fatalf("expected future goal completed, got %+v", futGoalAfter)
	}
}

func TestApprovalNoiseReductionFixes(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.GhostbookURL = "https://acme-book.example.com"
	wl.EmailAddress = "agent@acme.example.com"

	st, err := store.Open(filepath.Join(t.TempDir(), "approvals.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := newFakeGitHubIssueClient()
	gh.prs[42] = builder.PRSnapshot{
		Owner:  "acme",
		Repo:   "ghostbook",
		Number: 42,
		URL:    "https://github.com/acme/ghostbook/pull/42",
		State:  "closed",
		Merged: true,
	}

	orch := New(Dependencies{
		Whitelist:  wl,
		Store:      st,
		Policy:     policy.New(wl, st),
		PRGitHub:   gh,
		PRReviewer: &fakePRReviewPanel{},
	})
	ctx := context.Background()

	// 1. Persona default per-call timeout must be 180s for long transcripts.
	if got := persona.NewRunner(nil).PerCallTimeout; got != 180*time.Second {
		t.Fatalf("expected persona PerCallTimeout=180s, got %v", got)
	}

	// 2. Companion automated email filter suppresses GhostBook invites and self-loops, keeps human emails.
	for _, msg := range []email.InboundEmail{
		{From: "acme-book@example.com", Subject: "Status update"},
		{From: "ghostbook@example.com", Subject: "Hello"},
		{From: "agent@acme.example.com", Subject: "Self loop"},
		{From: "team@example.com", Subject: "Acme Master Book — Connect Your AI Agent"},
	} {
		if !orch.isAutomatedOrCompanionEmail(msg) {
			t.Fatalf("expected automated/companion email filtered: %+v", msg)
		}
	}
	if orch.isAutomatedOrCompanionEmail(email.InboundEmail{From: "alice@example.com", Subject: "Question on Q4 plan"}) {
		t.Fatal("normal human email must not be filtered as automated")
	}

	// 3. list_pending_approvals returns pending items for admin and fails closed for non-admin.
	aprID, err := st.CreateApproval(ctx, store.Approval{
		Kind:     "draft_pr_review",
		TicketID: "pr:acme/ghostbook:42",
		Body:     "Review PR #42",
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	if res, err := orch.executeAgentTool(ctx, true, config.User{Tier: config.TierProactivePilot}, "list_pending_approvals", map[string]any{}); err != nil || res["error"] == nil {
		t.Fatalf("expected non-admin denied list_pending_approvals, got %+v err=%v", res, err)
	}
	adminRes, err := orch.executeAgentTool(ctx, true, config.User{Tier: config.TierPilotAdmin}, "list_pending_approvals", map[string]any{})
	if err != nil || adminRes["pending_count"] != 1 {
		t.Fatalf("expected 1 pending approval for admin, got %+v err=%v", adminRes, err)
	}

	// 4. Merging PR #42 auto-closes its pending draft_pr_review approval card.
	orch.EnqueuePRForReview(ctx, "acme/ghostbook", "Add feature", "agent/dev-42", "https://github.com/acme/ghostbook/pull/42", "dev_42", "Summary", time.Now().UTC())
	if n := orch.ReconcileOpenPRReviews(ctx, time.Now().UTC()); n != 1 {
		t.Fatalf("expected 1 reconciled merged PR, got %d", n)
	}
	aprAfter, err := st.GetApproval(ctx, aprID)
	if err != nil || aprAfter.Status == "pending" || !strings.Contains(aprAfter.DecisionReason, "PR merged") {
		t.Fatalf("expected stale draft_pr_review approval auto-closed on merge, got %+v err=%v", aprAfter, err)
	}
}

func TestPostMergeDocsDemoRefreshDebounceAndFiltering(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "docs_refresh.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
	})
	ctx := context.Background()
	t0 := time.Date(2026, 12, 18, 21, 0, 0, 0, time.UTC)

	// 1. Internal backend refactor PR -> triggers ZERO docs/demo refresh tasks.
	internalDiff := "diff --git a/internal/store/graph.go b/internal/store/graph.go\n--- a/internal/store/graph.go\n+++ b/internal/store/graph.go\n@@ -1 +1 @@\n+order\n"
	orch.reconcileGoalsOnPRMerge(ctx, "acme", "ghostbook", 10, "Fix SQL ordering in graph store", "", internalDiff, nil, 10001, t0)
	if _, found, _ := st.FindGoalBySourceRef(ctx, "docs_demo_refresh:acme/ghostbook:2026-12-18"); found {
		t.Fatal("expected internal store PR not to schedule docs/demo refresh")
	}

	// 2. Docs/README/screenshots PR -> skipped by anti-recursion guard.
	docsDiff := "diff --git a/internal/renderer/assets/graph.js b/internal/renderer/assets/graph.js\n"
	orch.reconcileGoalsOnPRMerge(ctx, "acme", "ghostbook", 11, "docs: refresh README, demo mode, and screenshots", "", docsDiff, nil, 10001, t0)
	if _, found, _ := st.FindGoalBySourceRef(ctx, "docs_demo_refresh:acme/ghostbook:2026-12-18"); found {
		t.Fatal("expected docs/README refresh PR not to recursively schedule another docs refresh")
	}

	// 3. User-facing UI PR -> schedules exactly 1 debounced (+2h) refresh task for the UTC day.
	uiDiff := "diff --git a/internal/renderer/assets/graph.js b/internal/renderer/assets/graph.js\ndiff --git a/internal/renderer/templates/graph.html b/internal/renderer/templates/graph.html\n"
	orch.reconcileGoalsOnPRMerge(ctx, "acme", "ghostbook", 12, "Upgrade /graph renderer to Cytoscape.js", "", uiDiff, nil, 10001, t0)
	goal, found, err := st.FindGoalBySourceRef(ctx, "docs_demo_refresh:acme/ghostbook:2026-12-18")
	if err != nil || !found {
		t.Fatalf("expected debounced docs/demo refresh goal queued, found=%v err=%v", found, err)
	}
	if !goal.RunAfter.Equal(t0.Add(docsDemoRefreshDebounce)) {
		t.Fatalf("expected RunAfter=%v, got %v", t0.Add(docsDemoRefreshDebounce), goal.RunAfter)
	}
	if !strings.Contains(goal.Description, "internal/renderer/assets/graph.js") {
		t.Fatalf("expected touched UI paths in description, got: %s", goal.Description)
	}

	// 4. Second user-facing PR on the same UTC day deduplicates cleanly (no duplicate task).
	orch.reconcileGoalsOnPRMerge(ctx, "acme", "ghostbook", 13, "Add hover highlight on /graph", "", uiDiff, nil, 10001, t0.Add(15*time.Minute))
	all, _ := st.ListGoals(ctx, "")
	refreshCount := 0
	for _, g := range all {
		if strings.HasPrefix(g.SourceRef, "docs_demo_refresh:") {
			refreshCount++
		}
	}
	if refreshCount != 1 {
		t.Fatalf("expected strictly 1 deduplicated docs/demo refresh task per repo per UTC day, got %d", refreshCount)
	}
}
