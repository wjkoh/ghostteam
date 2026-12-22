package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeGitHubIssueClient struct {
	fakePRGitHub
	issues        map[int]builder.IssueSnapshot
	prs           map[int]builder.PRSnapshot
	respectSince  bool
	nextIssueNum  int
	listCalls     int
	createdIssues []builder.IssueSnapshot
	addedLabels   map[int][]string
	removedLabels map[int][]string
	issueComments map[int][]string
	closedIssues  map[int]string
}

func newFakeGitHubIssueClient() *fakeGitHubIssueClient {
	return &fakeGitHubIssueClient{
		issues:        make(map[int]builder.IssueSnapshot),
		prs:           make(map[int]builder.PRSnapshot),
		nextIssueNum:  100,
		addedLabels:   make(map[int][]string),
		removedLabels: make(map[int][]string),
		issueComments: make(map[int][]string),
		closedIssues:  make(map[int]string),
	}
}

func (f *fakeGitHubIssueClient) GetPullRequest(ctx context.Context, owner, repo string, number int) (builder.PRSnapshot, error) {
	if len(f.prs) > 0 {
		pr, ok := f.prs[number]
		if !ok {
			return builder.PRSnapshot{}, fmt.Errorf("pr #%d not found", number)
		}
		return pr, nil
	}
	return f.fakePRGitHub.GetPullRequest(ctx, owner, repo, number)
}

func (f *fakeGitHubIssueClient) ListIssues(_ context.Context, owner, repo, state string, since time.Time, _ int) ([]builder.IssueSnapshot, error) {
	f.listCalls++
	var out []builder.IssueSnapshot
	for _, iss := range f.issues {
		if !strings.EqualFold(iss.Owner, owner) || !strings.EqualFold(iss.Repo, repo) {
			continue
		}
		if state != "all" && state != "" && !strings.EqualFold(iss.State, state) {
			continue
		}
		if f.respectSince && !since.IsZero() && !iss.UpdatedAt.After(since) {
			continue
		}
		out = append(out, iss)
	}
	return out, nil
}

func (f *fakeGitHubIssueClient) GetIssue(_ context.Context, _, _ string, number int) (builder.IssueSnapshot, error) {
	iss, ok := f.issues[number]
	if !ok {
		return builder.IssueSnapshot{}, fmt.Errorf("issue #%d not found", number)
	}
	return iss, nil
}

func (f *fakeGitHubIssueClient) PostIssueComment(_ context.Context, _, _ string, number int, body string) error {
	f.comments = append(f.comments, body)
	f.issueComments[number] = append(f.issueComments[number], body)
	return nil
}

func (f *fakeGitHubIssueClient) CloseIssue(_ context.Context, _, _ string, number int, reason string) error {
	f.closedIssues[number] = reason
	if iss, ok := f.issues[number]; ok {
		iss.State = "closed"
		f.issues[number] = iss
	}
	return nil
}

func (f *fakeGitHubIssueClient) CreateIssue(_ context.Context, owner, repo, title, body string, labels []string) (builder.IssueSnapshot, error) {
	f.nextIssueNum++
	num := f.nextIssueNum
	snap := builder.IssueSnapshot{
		Owner:     owner,
		Repo:      repo,
		Number:    num,
		URL:       fmt.Sprintf("https://github.com/%s/%s/issues/%d", owner, repo, num),
		Title:     title,
		Body:      body,
		State:     "open",
		Author:    "acme-ghostteam[bot]",
		Labels:    append([]string(nil), labels...),
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	f.issues[num] = snap
	f.createdIssues = append(f.createdIssues, snap)
	return snap, nil
}

func (f *fakeGitHubIssueClient) AddIssueLabels(_ context.Context, _, _ string, number int, labels []string) error {
	f.addedLabels[number] = append(f.addedLabels[number], labels...)
	if iss, ok := f.issues[number]; ok {
		for _, lb := range labels {
			if !hasIssueLabel(iss.Labels, lb) {
				iss.Labels = append(iss.Labels, lb)
			}
		}
		f.issues[number] = iss
	}
	return nil
}

func (f *fakeGitHubIssueClient) RemoveIssueLabel(_ context.Context, _, _ string, number int, label string) error {
	f.removedLabels[number] = append(f.removedLabels[number], label)
	if iss, ok := f.issues[number]; ok {
		var kept []string
		for _, lb := range iss.Labels {
			if !strings.EqualFold(lb, label) {
				kept = append(kept, lb)
			}
		}
		iss.Labels = kept
		f.issues[number] = iss
	}
	return nil
}

type fakeIssueCompiler struct {
	calls  int
	titles []string
}

func (f *fakeIssueCompiler) CompileKnowledge(_ context.Context, req CompileKnowledgeRequest) (CompilationResult, error) {
	f.calls++
	f.titles = append(f.titles, req.Title)
	return CompilationResult{}, nil
}

func TestGitHubIssueIngestSweepAndDedup(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.GitHubIssuePollMinutes = 5
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := newFakeGitHubIssueClient()
	t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	gh.issues[12] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "ghostteam",
		Number:    12,
		URL:       "https://github.com/acme/ghostteam/issues/12",
		Title:     "Ingest GitHub issues into working memory",
		Body:      "Track open engineering issues alongside Telegram and meeting notes.",
		State:     "open",
		Author:    "alice",
		Labels:    []string{"enhancement"},
		CreatedAt: t0,
		UpdatedAt: t0,
	}
	comp := &fakeIssueCompiler{}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		PRGitHub:  gh,
		Compiler:  comp,
	})

	// 1. Initial sweep ingests issue #12 into private_notes and invokes compiler.
	ingested, _, err := orch.RunGitHubIssueIngestSweep(context.Background(), t0.Add(time.Minute))
	if err != nil {
		t.Fatalf("RunGitHubIssueIngestSweep: %v", err)
	}
	if ingested != 1 || comp.calls != 1 {
		t.Fatalf("expected 1 ingested & 1 compile call, got ingested=%d compile=%d", ingested, comp.calls)
	}

	// Verify searchable via SearchHistory.
	adminID := wl.AdminUsers()[0].TelegramID
	hits, err := st.SearchHistory(context.Background(), store.HistorySearchRequest{
		Query:             "engineering issues",
		ViewerUserID:      adminID,
		IncludeTeamDrafts: true,
		Limit:             5,
	})
	if err != nil {
		t.Fatalf("SearchHistory: %v", err)
	}
	if len(hits) == 0 || hits[0].SourceKind != "private_note:github_issue" {
		t.Fatalf("expected private_note:github_issue search hit, got %+v", hits)
	}

	// 2. Within poll interval -> skipped cleanly without hitting GitHub API.
	prevListCalls := gh.listCalls
	ingested2, _, err := orch.RunGitHubIssueIngestSweep(context.Background(), t0.Add(3*time.Minute))
	if err != nil || ingested2 != 0 || gh.listCalls != prevListCalls {
		t.Fatalf("expected cadence gate skip, got ingested=%d listCalls=%d err=%v", ingested2, gh.listCalls, err)
	}

	// 3. Past poll interval, but ONLY a GhostTeam bot status comment was added -> digest unchanged, zero re-ingestion!
	iss := gh.issues[12]
	iss.UpdatedAt = t0.Add(7 * time.Minute)
	iss.Comments = append(iss.Comments, builder.PRComment{
		ID:     501,
		Author: "acme-agent-team[bot]",
		Body:   "Started working on this issue.\n\n" + githubIssueBotStatusMarker,
	})
	gh.issues[12] = iss

	ingested3, _, err := orch.RunGitHubIssueIngestSweep(context.Background(), t0.Add(8*time.Minute))
	if err != nil {
		t.Fatalf("sweep after bot comment: %v", err)
	}
	if ingested3 != 0 || comp.calls != 1 {
		t.Fatalf("bot status comment must not trigger re-ingestion; ingested=%d compile=%d", ingested3, comp.calls)
	}

	// 4. New human comment arrives -> digest changes and re-ingests cleanly.
	iss.UpdatedAt = t0.Add(14 * time.Minute)
	iss.Comments = append(iss.Comments, builder.PRComment{
		ID:     502,
		Author: "bob",
		Body:   "Please also close the issue automatically when the pull request merges.",
	})
	gh.issues[12] = iss

	ingested4, _, err := orch.RunGitHubIssueIngestSweep(context.Background(), t0.Add(15*time.Minute))
	if err != nil {
		t.Fatalf("sweep after human comment: %v", err)
	}
	if ingested4 != 1 || comp.calls != 2 {
		t.Fatalf("expected re-ingest on new human comment; ingested=%d compile=%d", ingested4, comp.calls)
	}

	// 5. Global /pause fails closed.
	_ = st.SetPaused(context.Background(), true, "test")
	if _, _, err := orch.RunGitHubIssueIngestSweep(context.Background(), t0.Add(30*time.Minute)); err != policy.ErrSystemPaused {
		t.Fatalf("expected ErrSystemPaused while paused, got %v", err)
	}
}

func TestGitHubIssueAgentToolsAllowlistAndRead(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := newFakeGitHubIssueClient()
	gh.issues[7] = builder.IssueSnapshot{
		Owner:  "acme",
		Repo:   "ghostteam",
		Number: 7,
		URL:    "https://github.com/acme/ghostteam/issues/7",
		Title:  "Expose read-only issue lookup",
		Body:   "Allow read-only Q&A on allowlisted repos.",
		State:  "open",
		Author: "alice",
		Comments: []builder.PRComment{
			{ID: 1, Author: "bob", Body: "Ensure non-allowlisted repos fail closed."},
		},
	}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		PRGitHub:  gh,
	})

	// Verify both tools are declared in read-only mode.
	specs := orch.buildAgentTools(true)
	foundList, foundGet := false, false
	for _, s := range specs {
		if s.Name == "list_github_issues" {
			foundList = true
		}
		if s.Name == "get_github_issue" {
			foundGet = true
		}
	}
	if !foundList || !foundGet {
		t.Fatalf("expected list_github_issues and get_github_issue in read-only tools")
	}

	caller := wl.AdminUsers()[0]
	res, err := orch.executeAgentTool(context.Background(), true, caller, "list_github_issues", map[string]any{})
	if err != nil {
		t.Fatalf("list_github_issues: %v", err)
	}
	if res["count"] != 1 {
		t.Fatalf("expected 1 issue, got %+v", res)
	}

	got, err := orch.executeAgentTool(context.Background(), true, caller, "get_github_issue", map[string]any{
		"repo":   "acme/ghostteam",
		"number": 7,
	})
	if err != nil {
		t.Fatalf("get_github_issue: %v", err)
	}
	if got["title"] != "Expose read-only issue lookup" {
		t.Fatalf("unexpected get_github_issue result: %+v", got)
	}

	// Non-allowlisted repo fails closed.
	denied, err := orch.executeAgentTool(context.Background(), true, caller, "get_github_issue", map[string]any{
		"repo":   "evil/private-repo",
		"number": 1,
	})
	if err != nil {
		t.Fatalf("expected structured error map, got err: %v", err)
	}
	if errMsg, _ := denied["error"].(string); !strings.Contains(errMsg, "not allowlisted") {
		t.Fatalf("expected fail-closed allowlist denial, got %+v", denied)
	}
}

func TestDevTaskIssueMentionLinkAndCloseOnMerge(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := newFakeGitHubIssueClient()
	gh.issues[12] = builder.IssueSnapshot{
		Owner:  "acme",
		Repo:   "ghostteam",
		Number: 12,
		URL:    "https://github.com/acme/ghostteam/issues/12",
		Title:  "Fix issue lifecycle sync",
		State:  "open",
		Author: "alice",
	}
	gh.issues[15] = builder.IssueSnapshot{
		Owner:  "acme",
		Repo:   "ghostteam",
		Number: 15,
		URL:    "https://github.com/acme/ghostteam/issues/15",
		Title:  "Already auto-closed by GitHub",
		State:  "closed",
		Author: "bob",
	}

	cr := &fakeDevTaskCloudRun{
		results: make(map[string][]byte),
	}
	panel := &fakePRReviewPanel{
		results: []PRDiffReviewResult{{Decision: "recommend_approve", MinScore: 0.9, AvgScore: 0.9}},
	}
	orch := New(Dependencies{
		Whitelist:  wl,
		Store:      st,
		Policy:     policy.New(wl, st),
		CloudRun:   cr,
		PRGitHub:   gh,
		PRReviewer: panel,
	})

	adminID := wl.AdminUsers()[0].TelegramID
	task, err := orch.SubmitDevTask(context.Background(), adminID, "acme/ghostteam", "Implement fix for #12")
	if err != nil {
		t.Fatalf("SubmitDevTask: %v", err)
	}
	if task.Status != "working" {
		t.Fatalf("expected working status, got %s", task.Status)
	}

	// Verify worker prompt includes Closes #12 instruction.
	if len(cr.dispatched) != 1 {
		t.Fatalf("expected 1 dispatched job, got %d", len(cr.dispatched))
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(cr.dispatched[0].PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if obj, _ := payload["objective"].(string); !strings.Contains(obj, "Closes #12") {
		t.Fatalf("expected worker prompt to instruct Closes #12, got: %s", obj)
	}

	// Verify work-started comment was posted on issue #12.
	if len(gh.issueComments[12]) != 1 || !strings.Contains(gh.issueComments[12][0], "Started working on this issue") {
		t.Fatalf("expected work-started comment on issue #12, got %+v", gh.issueComments[12])
	}

	// Simulate Cloud Run worker completing and opening PR #44.
	resultURI := fmt.Sprintf("gs://test-bucket/results/%s.json", task.ID)
	cr.results[resultURI] = []byte(`{
		"status": "completed",
		"pr_url": "https://github.com/acme/ghostteam/pull/44",
		"summary": "Implemented fix for #12."
	}`)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if done := orch.ReconcileCloudRunPRJobs(context.Background(), now); done != 1 {
		t.Fatalf("expected 1 reconciled job, got %d", done)
	}

	// Verify PR-opened comment was posted on issue #12.
	if len(gh.issueComments[12]) != 2 || !strings.Contains(gh.issueComments[12][1], "https://github.com/acme/ghostteam/pull/44") {
		t.Fatalf("expected PR-opened comment on issue #12, got %+v", gh.issueComments[12])
	}

	// Simulate PR #44 being merged (body also mentions Closes #15 which is already closed).
	gh.snap = builder.PRSnapshot{
		Owner:  "acme",
		Repo:   "ghostteam",
		Number: 44,
		URL:    "https://github.com/acme/ghostteam/pull/44",
		Title:  "Fix #12",
		Body:   "Closes #12\nCloses #15",
		State:  "closed",
		Merged: true,
	}
	if reconciled := orch.ReconcileOpenPRReviews(context.Background(), now.Add(time.Minute)); reconciled != 1 {
		t.Fatalf("expected 1 merged PR reconciled, got %d", reconciled)
	}

	// Issue #12 was still open -> closed as completed and commented!
	if gh.closedIssues[12] != "completed" {
		t.Fatalf("expected issue #12 closed as completed on merge, got %+v", gh.closedIssues)
	}
	if len(gh.issueComments[12]) != 3 || !strings.Contains(gh.issueComments[12][2], "Closed automatically after merged pull request") {
		t.Fatalf("expected closing comment on issue #12, got %+v", gh.issueComments[12])
	}
	// Issue #15 was already closed -> NOT re-closed or spammed!
	if _, reclosed := gh.closedIssues[15]; reclosed {
		t.Fatalf("expected already-closed issue #15 not to be re-closed")
	}
	if len(gh.issueComments[15]) != 0 {
		t.Fatalf("expected zero comments on already-closed issue #15, got %+v", gh.issueComments[15])
	}
}

func TestClosedUnmergedPRDoesNotCloseIssue(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := newFakeGitHubIssueClient()
	gh.issues[21] = builder.IssueSnapshot{
		Owner:  "acme",
		Repo:   "ghostteam",
		Number: 21,
		Title:  "Keep open when PR closed without merge",
		State:  "open",
		Labels: []string{"in-progress"},
	}
	gh.snap = builder.PRSnapshot{
		Owner:  "acme",
		Repo:   "ghostteam",
		Number: 55,
		URL:    "https://github.com/acme/ghostteam/pull/55",
		Body:   "Closes #21",
		State:  "closed",
		Merged: false,
	}

	orch := New(Dependencies{
		Whitelist:  wl,
		Store:      st,
		Policy:     policy.New(wl, st),
		PRGitHub:   gh,
		PRReviewer: &fakePRReviewPanel{results: []PRDiffReviewResult{{Decision: "recommend_approve"}}},
	})
	now := time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC)
	if !orch.EnqueuePRForReview(context.Background(), "acme/ghostteam", "Closed draft", "agent/dev-1", gh.snap.URL, "task_1", "", now, 21) {
		t.Fatalf("EnqueuePRForReview failed")
	}
	if reconciled := orch.ReconcileOpenPRReviews(context.Background(), now.Add(time.Minute)); reconciled != 1 {
		t.Fatalf("expected 1 closed PR reconciled, got %d", reconciled)
	}
	if len(gh.closedIssues) != 0 {
		t.Fatalf("unmerged closed PR must NOT close linked issues, got %+v", gh.closedIssues)
	}
	if hasIssueLabel(gh.issues[21].Labels, "in-progress") {
		t.Fatalf("unmerged closed PR must remove stale in-progress label, got %v", gh.issues[21].Labels)
	}
	if len(gh.issueComments[21]) != 0 {
		t.Fatalf("human-closed unmerged PR should not spam comments on issue #21, got %+v", gh.issueComments[21])
	}
}

func TestAgentRejectedPRReleasesInProgressLabelAndCommentsIssue(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := newFakeGitHubIssueClient()
	gh.issues[12] = builder.IssueSnapshot{
		Owner:  "acme",
		Repo:   "ghostteam",
		Number: 12,
		Title:  "Add golden trajectory exporter",
		State:  "open",
		Labels: []string{"enhancement", "in-progress"},
	}
	snap := builder.PRSnapshot{
		Owner:    "acme",
		Repo:     "ghostteam",
		Number:   15,
		URL:      "https://github.com/acme/ghostteam/pull/15",
		Body:     "Closes #12",
		State:    "open",
		CIStatus: "success",
		HeadSHA:  "abc123",
	}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		PRGitHub:  gh,
	})
	item := trackedPRReview{
		Repo:         "acme/ghostteam",
		Owner:        "acme",
		RepoName:     "ghostteam",
		PRNumber:     15,
		PRURL:        snap.URL,
		Title:        "Add golden trajectory exporter",
		LinkedIssues: []int{12},
	}
	now := time.Date(2026, 12, 19, 6, 35, 0, 0, time.UTC)
	orch.rejectAndClosePR(context.Background(), item, snap, PRDiffReviewResult{
		Decision: "reject",
		MinScore: 0.40,
		Summary:  "Hard veto triggered: architect_security flagged secret sanitization gap.",
	}, wl.AdminUsers()[0].TelegramID, now)

	if len(gh.closedIssues) != 0 {
		t.Fatalf("rejected PR must NOT close issue #12, got %+v", gh.closedIssues)
	}
	if hasIssueLabel(gh.issues[12].Labels, "in-progress") {
		t.Fatalf("rejected PR must remove in-progress label from issue #12, got %v", gh.issues[12].Labels)
	}
	if len(gh.issueComments[12]) != 1 || !strings.Contains(gh.issueComments[12][0], "Closed pull request https://github.com/acme/ghostteam/pull/15") || !strings.Contains(gh.issueComments[12][0], "Removed `in-progress`") {
		t.Fatalf("expected clear rejection & retry comment on issue #12, got %+v", gh.issueComments[12])
	}
}

var _ cloudrun.JobRunner = (*fakeDevTaskCloudRun)(nil)

type fakeIssueSelfImprovePanel struct {
	proposals []ImprovementProposal
}

func (f *fakeIssueSelfImprovePanel) DiscoverImprovements(_ context.Context, _ SelfImproveDiscoveryRequest) ([]ImprovementProposal, error) {
	return f.proposals, nil
}

func (f *fakeIssueSelfImprovePanel) EvaluateProposal(_ context.Context, _ ImprovementProposal, _ string) (PersonaPanelEvaluation, error) {
	return PersonaPanelEvaluation{
		Reviews: []PersonaReview{
			{Persona: "architect", Score: 0.92, Critique: "Clean design"},
			{Persona: "product_value", Score: 0.90, Critique: "High operator value"},
			{Persona: "security", Score: 0.95, Critique: "Fail-closed"},
			{Persona: "simplicity", Score: 0.89, Critique: "Small diff"},
		},
		MinScore: 0.89,
		AvgScore: 0.915,
		Summary:  "Strong consensus across all four personas.",
	}, nil
}

func TestProposeGitHubIssueDedupAndDailyCap(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.GitHubIssueMaxProposalsPerDay = 2
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := newFakeGitHubIssueClient()
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		PRGitHub:  gh,
	})

	now := time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC)
	adminID := wl.AdminUsers()[0].TelegramID
	eval := PersonaPanelEvaluation{MinScore: 0.88, AvgScore: 0.91}

	// 1. First proposal creates an agent-proposal GitHub issue.
	iss1, created1, err := orch.proposeGitHubIssue(context.Background(), "acme/ghostteam", ImprovementProposal{
		Repo:            "acme/ghostteam",
		Title:           "Harden webhook retry backoff on transient errors",
		ProblemEvidence: "Saw 3 transient 502 responses.",
		ProposedChange:  "Add bounded exponential backoff.",
		TriggerSource:   "telemetry",
	}, eval, "- architect: 0.90", adminID, now)
	if err != nil || !created1 || !hasIssueLabel(iss1.Labels, "agent-proposal") {
		t.Fatalf("expected created agent-proposal issue, got created=%v iss=%+v err=%v", created1, iss1, err)
	}

	// 2. Reworded duplicate against open issue #101 is deduplicated cleanly.
	_, createdDup, err := orch.proposeGitHubIssue(context.Background(), "acme/ghostteam", ImprovementProposal{
		Repo:  "acme/ghostteam",
		Title: "Harden webhook retry backoff on transient HTTP errors",
	}, eval, "- architect: 0.90", adminID, now)
	if err != nil || createdDup {
		t.Fatalf("expected duplicate proposal skipped, got created=%v err=%v", createdDup, err)
	}

	// 3. Second distinct proposal succeeds (hits daily cap = 2).
	_, created2, err := orch.proposeGitHubIssue(context.Background(), "acme/ghostteam", ImprovementProposal{
		Repo:  "acme/ghostteam",
		Title: "Add SQLite WAL checkpoint metric to readiness endpoint",
	}, eval, "- architect: 0.91", adminID, now)
	if err != nil || !created2 {
		t.Fatalf("expected 2nd distinct proposal created, got created=%v err=%v", created2, err)
	}

	// 4. Third distinct proposal on same UTC day is blocked by daily cap (2/day).
	_, created3, err := orch.proposeGitHubIssue(context.Background(), "acme/ghostteam", ImprovementProposal{
		Repo:  "acme/ghostteam",
		Title: "Trim verbose SSE heartbeat debug logs",
	}, eval, "- architect: 0.90", adminID, now)
	if err != nil || created3 {
		t.Fatalf("expected 3rd proposal blocked by daily cap, got created=%v err=%v", created3, err)
	}
	if len(gh.createdIssues) != 2 {
		t.Fatalf("expected exactly 2 created issues, got %d", len(gh.createdIssues))
	}
}

func TestSelfImproveFilesGitHubIssueAndHumanLabelTriggersPR(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.SelfImproveRequireApproval = true
	wl.GitHubIssuePollMinutes = 2
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Seed a fresh working note so RunAutonomousSelfImprovement has a real signal.
	adminID := wl.AdminUsers()[0].TelegramID
	_, _ = st.CreatePrivateNote(context.Background(), store.PrivateNote{
		OwnerUserID: adminID,
		SourceKind:  "telegram_group_digest",
		SourceRef:   "chat:1:rowid:1",
		Sensitivity: "working_draft",
		Content:     "Webhook retries dropped one event during transient 502 outage.",
	})

	gh := newFakeGitHubIssueClient()
	cr := &fakeDevTaskCloudRun{results: make(map[string][]byte)}
	comp := &fakeIssueCompiler{}
	panel := &fakeIssueSelfImprovePanel{
		proposals: []ImprovementProposal{
			{
				Repo:            "acme/ghostteam",
				Title:           "Add exponential retry backoff for webhook delivery",
				ProblemEvidence: "Group digest reported dropped event during 502.",
				ProposedChange:  "Retry transient 5xx responses up to 3 times.",
				TriggerSource:   "telegram_group_digest",
			},
		},
	}

	orch := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Policy:      policy.New(wl, st),
		CloudRun:    cr,
		PRGitHub:    gh,
		Compiler:    comp,
		SelfImprove: panel,
		PRReviewer:  &fakePRReviewPanel{results: []PRDiffReviewResult{{Decision: "recommend_approve", MinScore: 0.9, AvgScore: 0.9}}},
	})

	t0 := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)

	// Step 1: Self-improvement files a GitHub Issue labeled "agent-proposal" instead of dispatching Cloud Run or creating an SQLite PR card.
	sRes, err := orch.RunAutonomousSelfImprovement(context.Background(), t0)
	if err != nil {
		t.Fatalf("RunAutonomousSelfImprovement: %v", err)
	}
	if sRes.DispatchedPRs != 0 || len(cr.dispatched) != 0 {
		t.Fatalf("agent-proposal must NOT auto-dispatch Cloud Run worker; dispatched=%d", len(cr.dispatched))
	}
	if len(gh.createdIssues) != 1 {
		t.Fatalf("expected 1 GitHub agent-proposal issue created, got %d", len(gh.createdIssues))
	}
	issueNum := gh.createdIssues[0].Number
	if hasPending, _ := st.HasPendingApprovalForTicket(context.Background(), "self_improve_pr", "improve:acme/ghostteam"); hasPending {
		t.Fatalf("expected GitHub issue workflow instead of SQLite self_improve_pr approval card")
	}

	// Step 2: Sweep runs BEFORE human adds "ghostteam" label -> zero dispatch, zero redundant compilation.
	ingested0, _, err := orch.RunGitHubIssueIngestSweep(context.Background(), t0.Add(time.Minute))
	if err != nil {
		t.Fatalf("initial sweep: %v", err)
	}
	if ingested0 != 0 || comp.calls != 0 || len(cr.dispatched) != 0 {
		t.Fatalf("expected newly proposed issue pre-seeded and untouched until human label; ingested=%d comp=%d dispatched=%d", ingested0, comp.calls, len(cr.dispatched))
	}

	// Step 3: Human approves on GitHub by applying the "ghostteam" label.
	iss := gh.issues[issueNum]
	iss.Labels = append(iss.Labels, "ghostteam")
	iss.UpdatedAt = t0.Add(4 * time.Minute)
	gh.issues[issueNum] = iss

	_, _, err = orch.RunGitHubIssueIngestSweep(context.Background(), t0.Add(5*time.Minute))
	if err != nil {
		t.Fatalf("sweep after ghostteam label: %v", err)
	}
	if len(cr.dispatched) != 1 {
		t.Fatalf("expected 1 Cloud Run dev task dispatched by ghostteam label, got %d", len(cr.dispatched))
	}
	if comp.calls != 0 {
		t.Fatalf("workflow label swap must not waste LLM compilation calls, got %d", comp.calls)
	}
	if !hasIssueLabel(gh.issues[issueNum].Labels, "in-progress") || hasIssueLabel(gh.issues[issueNum].Labels, "ghostteam") {
		t.Fatalf("expected label swap ghostteam -> in-progress, got labels=%v", gh.issues[issueNum].Labels)
	}
	if len(gh.issueComments[issueNum]) != 1 || !strings.Contains(gh.issueComments[issueNum][0], "Started working on this issue") {
		t.Fatalf("expected work-started comment on issue #%d, got %+v", issueNum, gh.issueComments[issueNum])
	}

	// Step 4: Subsequent sweep does NOT double-dispatch even if issue updates again.
	iss = gh.issues[issueNum]
	iss.UpdatedAt = t0.Add(9 * time.Minute)
	gh.issues[issueNum] = iss
	_, _, err = orch.RunGitHubIssueIngestSweep(context.Background(), t0.Add(10*time.Minute))
	if err != nil {
		t.Fatalf("repeat sweep: %v", err)
	}
	if len(cr.dispatched) != 1 {
		t.Fatalf("expected zero duplicate dispatch, got %d", len(cr.dispatched))
	}

	// Step 5: Worker opens PR #77 -> human merges -> GhostTeam removes in-progress and closes issue #101.
	tasks, _ := st.ListDevTasks(context.Background(), adminID, 5)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 persisted dev task, got %d", len(tasks))
	}
	cr.results["gs://test-bucket/results/"+tasks[0].ID+".json"] = []byte(`{
		"status": "completed",
		"pr_url": "https://github.com/acme/ghostteam/pull/77",
		"summary": "Implemented exponential retry backoff."
	}`)
	if done := orch.ReconcileCloudRunPRJobs(context.Background(), t0.Add(12*time.Minute)); done != 1 {
		t.Fatalf("expected 1 reconciled PR job, got %d", done)
	}
	gh.snap = builder.PRSnapshot{
		Owner:  "acme",
		Repo:   "ghostteam",
		Number: 77,
		URL:    "https://github.com/acme/ghostteam/pull/77",
		Body:   fmt.Sprintf("Closes #%d", issueNum),
		State:  "closed",
		Merged: true,
	}
	if merged := orch.ReconcileOpenPRReviews(context.Background(), t0.Add(15*time.Minute)); merged != 1 {
		t.Fatalf("expected 1 merged PR reconciled, got %d", merged)
	}
	if gh.closedIssues[issueNum] != "completed" {
		t.Fatalf("expected issue #%d closed as completed on PR merge, got %+v", issueNum, gh.closedIssues)
	}
	if hasIssueLabel(gh.issues[issueNum].Labels, "in-progress") {
		t.Fatalf("expected in-progress label removed on merge, got %v", gh.issues[issueNum].Labels)
	}
}

func TestDevWorkerIncompleteRemovesInProgressAndNotifiesIssue(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostbook"}
	wl.GitHubIssuePollMinutes = 1
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := newFakeGitHubIssueClient()
	cr := &fakeDevTaskCloudRun{results: make(map[string][]byte)}
	t0 := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)

	gh.issues[1] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "ghostbook",
		Number:    1,
		URL:       "https://github.com/acme/ghostbook/issues/1",
		Title:     "Add ontology graph",
		Body:      "Build native graph index.",
		State:     "open",
		Author:    "alice",
		Labels:    []string{"enhancement", "ghostteam"},
		CreatedAt: t0.Add(-5 * time.Minute),
		UpdatedAt: t0.Add(-1 * time.Minute),
	}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		PRGitHub:  gh,
		CloudRun:  cr,
	})

	if _, _, err := orch.RunGitHubIssueIngestSweep(context.Background(), t0); err != nil {
		t.Fatalf("RunGitHubIssueIngestSweep: %v", err)
	}
	if !hasIssueLabel(gh.issues[1].Labels, "in-progress") {
		t.Fatalf("expected in-progress label after dispatch, got %v", gh.issues[1].Labels)
	}

	adminID := wl.AdminUsers()[0].TelegramID
	tasks, _ := st.ListDevTasks(context.Background(), adminID, 5)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 dev task, got %d", len(tasks))
	}
	// Worker hits max_turns and exits with status "incomplete" and no PR URL.
	cr.results["gs://test-bucket/results/"+tasks[0].ID+".json"] = []byte(`{
		"status": "incomplete",
		"summary": "Worker reached max_turns (75) before opening a PR (modified 13 files)."
	}`)
	if done := orch.ReconcileCloudRunPRJobs(context.Background(), t0.Add(10*time.Minute)); done != 1 {
		t.Fatalf("expected 1 reconciled job, got %d", done)
	}
	if hasIssueLabel(gh.issues[1].Labels, "in-progress") {
		t.Fatalf("expected stuck in-progress label removed on incomplete worker exit, got %v", gh.issues[1].Labels)
	}
	if len(gh.issueComments[1]) < 2 || !strings.Contains(gh.issueComments[1][len(gh.issueComments[1])-1], "stopped before opening a pull request") {
		t.Fatalf("expected incomplete status comment on issue #1, got %+v", gh.issueComments[1])
	}
	updatedTasks, _ := st.ListDevTasks(context.Background(), adminID, 5)
	if len(updatedTasks) != 1 || updatedTasks[0].Status != "failed" {
		t.Fatalf("expected dev task marked failed when no PR opened, got %+v", updatedTasks)
	}
}

func TestIssueDependencyHoldAndAutoDispatchAfterBlockerCloses(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostbook"}
	wl.GitHubIssuePollMinutes = 1
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := newFakeGitHubIssueClient()
	gh.respectSince = true
	cr := &fakeDevTaskCloudRun{results: make(map[string][]byte)}
	t0 := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

	// Issue #1 is already in-progress via open PR #2.
	gh.issues[1] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "ghostbook",
		Number:    1,
		URL:       "https://github.com/acme/ghostbook/issues/1",
		Title:     "Native ontology graph",
		Body:      "Initial graph support.",
		State:     "open",
		Author:    "alice",
		Labels:    []string{"enhancement", "in-progress"},
		CreatedAt: t0.Add(-30 * time.Minute),
		UpdatedAt: t0.Add(-20 * time.Minute),
	}
	gh.prs[2] = builder.PRSnapshot{
		Owner:   "acme",
		Repo:    "ghostbook",
		Number:  2,
		URL:     "https://github.com/acme/ghostbook/pull/2",
		Title:   "Add native ontology graph",
		Body:    "Closes #1",
		State:   "open",
		Merged:  false,
		HeadRef: "agent/dev-pr2",
		HeadSHA: "abc1234",
	}
	// Follow-up Issue #3 is labeled "ghostteam" right away, but explicitly depends on PR #2.
	gh.issues[3] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "ghostbook",
		Number:    3,
		URL:       "https://github.com/acme/ghostbook/issues/3",
		Title:     "Upgrade graph visual styling",
		Body:      "Depends on #2\n\nAdd node clustering and curved edges on top of the initial graph.",
		State:     "open",
		Author:    "alice",
		Labels:    []string{"enhancement", "ghostteam"},
		CreatedAt: t0.Add(-10 * time.Minute),
		UpdatedAt: t0.Add(-5 * time.Minute),
	}
	// Issue #4 is an open standalone prerequisite issue, and Issue #5 is blocked by #4.
	gh.issues[4] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "ghostbook",
		Number:    4,
		URL:       "https://github.com/acme/ghostbook/issues/4",
		Title:     "Expose graph filter API",
		Body:      "Add backend filter query parameter.",
		State:     "open",
		Author:    "alice",
		Labels:    []string{"enhancement"},
		CreatedAt: t0.Add(-10 * time.Minute),
		UpdatedAt: t0.Add(-4 * time.Minute),
	}
	gh.issues[5] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "ghostbook",
		Number:    5,
		URL:       "https://github.com/acme/ghostbook/issues/5",
		Title:     "Add graph filter controls in UI",
		Body:      "Blocked by issue #4\n\nWire tag filter pills in the graph toolbar.",
		State:     "open",
		Author:    "alice",
		Labels:    []string{"enhancement", "ghostteam"},
		CreatedAt: t0.Add(-9 * time.Minute),
		UpdatedAt: t0.Add(-3 * time.Minute),
	}

	orch := New(Dependencies{
		Whitelist:  wl,
		Store:      st,
		Policy:     policy.New(wl, st),
		PRGitHub:   gh,
		CloudRun:   cr,
		PRReviewer: &fakePRReviewPanel{},
	})

	// Track PR #2 in the review gate queue so merge reconciliation unblocks dependents immediately.
	orch.EnqueuePRForReview(context.Background(), "acme/ghostbook", "Add native ontology graph", "agent/dev-pr2", "https://github.com/acme/ghostbook/pull/2", "dev_pr2", "Initial graph", t0.Add(-15*time.Minute), 1)

	// Step 1: Initial sweep holds BOTH Issue #3 (blocked by open PR #2) and Issue #5 (blocked by open Issue #4).
	if _, _, err := orch.RunGitHubIssueIngestSweep(context.Background(), t0); err != nil {
		t.Fatalf("RunGitHubIssueIngestSweep #1: %v", err)
	}
	if len(cr.dispatched) != 0 {
		t.Fatalf("expected 0 dispatches while blockers are open, got %d", len(cr.dispatched))
	}
	if !hasIssueLabel(gh.issues[3].Labels, "ghostteam") || hasIssueLabel(gh.issues[3].Labels, "in-progress") {
		t.Fatalf("expected issue #3 to keep ghostteam label while blocked, got %v", gh.issues[3].Labels)
	}
	if len(gh.issueComments[3]) != 1 || !strings.Contains(gh.issueComments[3][0], "Queued for implementation once #2") {
		t.Fatalf("expected 1 queued status comment on issue #3, got %+v", gh.issueComments[3])
	}
	if len(gh.issueComments[5]) != 1 || !strings.Contains(gh.issueComments[5][0], "Queued for implementation once #4") {
		t.Fatalf("expected 1 queued status comment on issue #5, got %+v", gh.issueComments[5])
	}

	// Step 2: Second sweep while blockers are still open posts zero duplicate comments and dispatches nothing.
	if _, _, err := orch.RunGitHubIssueIngestSweep(context.Background(), t0.Add(2*time.Minute)); err != nil {
		t.Fatalf("RunGitHubIssueIngestSweep #2: %v", err)
	}
	if len(cr.dispatched) != 0 {
		t.Fatalf("expected still 0 dispatches while blockers open, got %d", len(cr.dispatched))
	}
	if len(gh.issueComments[3]) != 1 || len(gh.issueComments[5]) != 1 {
		t.Fatalf("expected deduped queued comments, got #3=%d #5=%d", len(gh.issueComments[3]), len(gh.issueComments[5]))
	}

	// Step 3: PR #2 merges -> ReconcileOpenPRReviews closes Issue #1 and IMMEDIATELY dispatches Issue #3!
	pr2 := gh.prs[2]
	pr2.State = "closed"
	pr2.Merged = true
	gh.prs[2] = pr2

	if reconciled := orch.ReconcileOpenPRReviews(context.Background(), t0.Add(3*time.Minute)); reconciled != 1 {
		t.Fatalf("expected 1 merged PR reconciled, got %d", reconciled)
	}
	if gh.closedIssues[1] != "completed" {
		t.Fatalf("expected issue #1 closed on PR #2 merge, got %+v", gh.closedIssues)
	}
	if len(cr.dispatched) != 1 {
		t.Fatalf("expected issue #3 immediately dispatched after PR #2 merge, got %d dispatches", len(cr.dispatched))
	}
	if !hasIssueLabel(gh.issues[3].Labels, "in-progress") || hasIssueLabel(gh.issues[3].Labels, "ghostteam") {
		t.Fatalf("expected issue #3 labels swapped to in-progress, got %v", gh.issues[3].Labels)
	}
	// Verify dispatched task for Issue #3 ONLY links and closes #3, never the prerequisite #2!
	if !strings.Contains(cr.dispatched[0].PayloadJSON, "Closes #3") || strings.Contains(cr.dispatched[0].PayloadJSON, "Closes #2") {
		t.Fatalf("expected payload for #3 to include Closes #3 and NOT Closes #2: %s", cr.dispatched[0].PayloadJSON)
	}
	// Issue #5 must still be held because #4 is still open.
	if !hasIssueLabel(gh.issues[5].Labels, "ghostteam") || hasIssueLabel(gh.issues[5].Labels, "in-progress") {
		t.Fatalf("expected issue #5 still queued while #4 is open, got %v", gh.issues[5].Labels)
	}

	// Step 4: Issue #4 is closed manually (outside PR review gate), and Issue #5's UpdatedAt does NOT change
	// (so ListIssues with since cursor returns nothing for #5). Next sweep must still unblock #5 via blocked queue!
	iss4 := gh.issues[4]
	iss4.State = "closed"
	iss4.UpdatedAt = t0.Add(4 * time.Minute)
	gh.issues[4] = iss4

	if _, _, err := orch.RunGitHubIssueIngestSweep(context.Background(), t0.Add(5*time.Minute)); err != nil {
		t.Fatalf("RunGitHubIssueIngestSweep #3: %v", err)
	}
	if len(cr.dispatched) != 2 {
		t.Fatalf("expected issue #5 auto-dispatched once #4 closed manually, got %d dispatches", len(cr.dispatched))
	}
	if !hasIssueLabel(gh.issues[5].Labels, "in-progress") || hasIssueLabel(gh.issues[5].Labels, "ghostteam") {
		t.Fatalf("expected issue #5 labels swapped to in-progress, got %v", gh.issues[5].Labels)
	}
	if !strings.Contains(cr.dispatched[1].PayloadJSON, "Closes #5") || strings.Contains(cr.dispatched[1].PayloadJSON, "Closes #4") {
		t.Fatalf("expected payload for #5 to include Closes #5 and NOT Closes #4: %s", cr.dispatched[1].PayloadJSON)
	}
}

func TestRejectedPRFeedbackInjectedAndAutoRetryLoopCapped(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.GitHubIssueAutoDispatchAll = true
	wl.GitHubIssueTrustedAuthors = []string{"alice"}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "retry_loop.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := newFakeGitHubIssueClient()
	cr := &fakeDevTaskCloudRun{}
	t0 := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	gh.issues[23] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "ghostteam",
		Number:    23,
		Title:     "Add opt-in video keyframe extraction",
		Body:      "Extract scene-change keyframes safely in Cloud Run.",
		Author:    "alice",
		State:     "open",
		Labels:    []string{"enhancement"},
		URL:       "https://github.com/acme/ghostteam/issues/23",
		CreatedAt: t0,
		UpdatedAt: t0,
	}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		PRGitHub:  gh,
		CloudRun:  cr,
	})
	ctx := context.Background()
	adminID := wl.AdminUsers()[0].TelegramID

	// 1. Initial auto-dispatch succeeds.
	if _, _, err := orch.RunGitHubIssueIngestSweep(ctx, t0.Add(time.Minute)); err != nil {
		t.Fatalf("sweep #1: %v", err)
	}
	if len(cr.dispatched) != 1 {
		t.Fatalf("expected 1 initial dispatch, got %d", len(cr.dispatched))
	}
	// Clear pending worker job queue so subsequent polls simulate completed worker -> rejected PR.
	_ = st.SetRuntimeValue(ctx, selfImprovePendingJobsKey, "[]")

	// 2. First PR is vetoed and closed by blind review.
	snap1 := builder.PRSnapshot{
		Owner:    "acme",
		Repo:     "ghostteam",
		Number:   24,
		URL:      "https://github.com/acme/ghostteam/pull/24",
		Body:     "Closes #23",
		State:    "open",
		CIStatus: "success",
		HeadSHA:  "sha111",
	}
	orch.rejectAndClosePR(ctx, trackedPRReview{
		Repo:         "acme/ghostteam",
		Owner:        "acme",
		RepoName:     "ghostteam",
		PRNumber:     24,
		PRURL:        snap1.URL,
		Title:        "Attempt 1",
		LinkedIssues: []int{23},
	}, snap1, PRDiffReviewResult{
		Decision:   "reject",
		HardVetoed: true,
		MinScore:   0.40,
		Summary:    "Hard veto triggered during blind review: architect_security rejected SSRF gap.",
		Reviews: []PRPersonaVerdict{
			{
				Persona:        "architect_security",
				Score:          0.40,
				Verdict:        "reject",
				Findings:       "Trailing-dot host bypasses SSRF check and curl follows redirects.",
				FixSuggestions: "Strip trailing dots and disable HTTP redirects in curl.",
			},
		},
	}, adminID, t0.Add(5*time.Minute))

	// Bump issue UpdatedAt as GitHub does when a comment is posted.
	iss := gh.issues[23]
	iss.UpdatedAt = t0.Add(6 * time.Minute)
	gh.issues[23] = iss

	// 3. Exactly 1 automatic retry runs, and its worker objective MUST contain PR #24's full review feedback!
	if _, _, err := orch.RunGitHubIssueIngestSweep(ctx, t0.Add(7*time.Minute)); err != nil {
		t.Fatalf("sweep #2: %v", err)
	}
	if len(cr.dispatched) != 2 {
		t.Fatalf("expected 1 automatic retry dispatch (total 2), got %d", len(cr.dispatched))
	}
	retryPayload := cr.dispatched[1].PayloadJSON
	if !strings.Contains(retryPayload, "Previous Rejected PR Attempts") ||
		!strings.Contains(retryPayload, "https://github.com/acme/ghostteam/pull/24") ||
		!strings.Contains(retryPayload, "Strip trailing dots and disable HTTP redirects in curl.") {
		t.Fatalf("expected retry payload to inject prior rejected PR #24 findings and fix, got: %s", retryPayload)
	}
	_ = st.SetRuntimeValue(ctx, selfImprovePendingJobsKey, "[]")

	// 4. Second PR is also rejected -> auto-dispatch MUST now be held fail-closed (no infinite loop!).
	snap2 := builder.PRSnapshot{
		Owner:    "acme",
		Repo:     "ghostteam",
		Number:   25,
		URL:      "https://github.com/acme/ghostteam/pull/25",
		Body:     "Closes #23",
		State:    "open",
		CIStatus: "success",
		HeadSHA:  "sha222",
	}
	orch.rejectAndClosePR(ctx, trackedPRReview{
		Repo:         "acme/ghostteam",
		Owner:        "acme",
		RepoName:     "ghostteam",
		PRNumber:     25,
		PRURL:        snap2.URL,
		Title:        "Attempt 2",
		LinkedIssues: []int{23},
	}, snap2, PRDiffReviewResult{
		Decision:   "reject",
		HardVetoed: true,
		MinScore:   0.45,
		Summary:    "Hard veto triggered during blind review: ffmpeg division by zero.",
		Reviews: []PRPersonaVerdict{
			{
				Persona:        "architect_security",
				Score:          0.45,
				Verdict:        "reject",
				Findings:       "Division by zero when max_keyframes=1.",
				FixSuggestions: "Guard max_keyframes == 1 before dividing.",
			},
		},
	}, adminID, t0.Add(15*time.Minute))

	iss = gh.issues[23]
	iss.UpdatedAt = t0.Add(16 * time.Minute)
	gh.issues[23] = iss

	// Next poll MUST NOT auto-dispatch a 3rd attempt even with github_issue_auto_dispatch_all=true!
	if _, _, err := orch.RunGitHubIssueIngestSweep(ctx, t0.Add(20*time.Minute)); err != nil {
		t.Fatalf("sweep #3: %v", err)
	}
	if len(cr.dispatched) != 2 {
		t.Fatalf("expected auto-dispatch held fail-closed after retry cap (still 2 dispatches), got %d", len(cr.dispatched))
	}

	// 5. Explicit human re-application of the ghostteam trigger label overrides the hold
	// AND injects BOTH prior rejected PR attempts (#24 and #25)!
	iss = gh.issues[23]
	iss.Labels = append(iss.Labels, "ghostteam")
	iss.UpdatedAt = t0.Add(25 * time.Minute)
	gh.issues[23] = iss

	if _, _, err := orch.RunGitHubIssueIngestSweep(ctx, t0.Add(26*time.Minute)); err != nil {
		t.Fatalf("sweep #4: %v", err)
	}
	if len(cr.dispatched) != 3 {
		t.Fatalf("expected explicit ghostteam trigger label to dispatch retry #3, got %d", len(cr.dispatched))
	}
	humanRetryPayload := cr.dispatched[2].PayloadJSON
	if !strings.Contains(humanRetryPayload, "https://github.com/acme/ghostteam/pull/24") ||
		!strings.Contains(humanRetryPayload, "https://github.com/acme/ghostteam/pull/25") ||
		!strings.Contains(humanRetryPayload, "Guard max_keyframes == 1 before dividing.") {
		t.Fatalf("expected human-triggered retry to include both prior rejected PRs, got: %s", humanRetryPayload)
	}
}

func TestManualPRCloseHoldsAutoDispatchAndLegacyCommentsBackfill(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.GitHubIssueAutoDispatchAll = true
	wl.GitHubIssueTrustedAuthors = []string{"alice"}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "manual_close.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := newFakeGitHubIssueClient()
	cr := &fakeDevTaskCloudRun{}
	t0 := time.Date(2026, 12, 22, 2, 0, 0, 0, time.UTC)

	gh.issues[30] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "ghostteam",
		Number:    30,
		Title:     "Manual close should hold auto-dispatch",
		Author:    "alice",
		State:     "open",
		Labels:    []string{"in-progress"},
		URL:       "https://github.com/acme/ghostteam/issues/30",
		CreatedAt: t0,
		UpdatedAt: t0,
		Comments: []builder.PRComment{
			{
				ID:     1,
				Author: "barbell-agent-team",
				Body:   "Closed pull request https://github.com/acme/ghostteam/pull/19 during automated review: Hard veto triggered: missing bounds check.\n\nRemoved `in-progress`.\n\n<!-- ghostteam-issue-sync -->",
			},
		},
	}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		PRGitHub:  gh,
		CloudRun:  cr,
	})
	ctx := context.Background()

	// Manual PR close immediately holds auto-dispatch.
	orch.releaseLinkedIssuesOnPRClosedWithoutMerge(ctx, "acme", "ghostteam", "https://github.com/acme/ghostteam/pull/20", []int{30}, "Closes #30", "", "", "manual_close", false)
	iss := gh.issues[30]
	iss.UpdatedAt = t0.Add(2 * time.Minute)
	gh.issues[30] = iss

	if _, _, err := orch.RunGitHubIssueIngestSweep(ctx, t0.Add(3*time.Minute)); err != nil {
		t.Fatalf("sweep after manual close: %v", err)
	}
	if len(cr.dispatched) != 0 {
		t.Fatalf("expected manual PR close to hold auto-dispatch, got %d dispatches", len(cr.dispatched))
	}

	// Re-applying ghostteam dispatches and includes legacy closed-PR comment backfill (#19).
	iss = gh.issues[30]
	iss.Labels = append(iss.Labels, "ghostteam")
	iss.UpdatedAt = t0.Add(5 * time.Minute)
	gh.issues[30] = iss

	if _, _, err := orch.RunGitHubIssueIngestSweep(ctx, t0.Add(6*time.Minute)); err != nil {
		t.Fatalf("sweep after explicit ghostteam label: %v", err)
	}
	if len(cr.dispatched) != 1 {
		t.Fatalf("expected 1 dispatch after explicit ghostteam label, got %d", len(cr.dispatched))
	}
	if !strings.Contains(cr.dispatched[0].PayloadJSON, "https://github.com/acme/ghostteam/pull/19") ||
		!strings.Contains(cr.dispatched[0].PayloadJSON, "missing bounds check") {
		t.Fatalf("expected legacy rejected-PR comment backfilled into objective, got: %s", cr.dispatched[0].PayloadJSON)
	}

	// Verify stored recent feedback is NEVER evicted by >5 older legacy comments and appears first.
	var manyLegacy []builder.PRComment
	for i := 1; i <= 7; i++ {
		manyLegacy = append(manyLegacy, builder.PRComment{
			ID:     int64(i),
			Author: "barbell-agent-team",
			Body:   fmt.Sprintf("Closed pull request https://github.com/acme/ghostteam/pull/%d during automated review: old failure %d.\n\n<!-- ghostteam-issue-sync -->", 100+i, i),
		})
	}
	stored := []rejectedPRAttempt{
		{
			PRURL:    "https://github.com/acme/ghostteam/pull/200",
			Source:   "automated_review",
			Summary:  "Latest veto",
			Feedback: "Required Fix: Pin verified IP with custom HTTPSConnection.",
		},
	}
	section := formatPriorRejectedAttemptsSection(stored, manyLegacy)
	if !strings.Contains(section, "https://github.com/acme/ghostteam/pull/200") ||
		!strings.Contains(section, "Pin verified IP with custom HTTPSConnection.") {
		t.Fatalf("expected newest stored feedback preserved ahead of legacy comments, got: %s", section)
	}
	if strings.Index(section, "pull/200") > strings.Index(section, "pull/107") {
		t.Fatalf("expected newest attempt pull/200 rendered before older pull/107, got: %s", section)
	}
}
