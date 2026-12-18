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
	listCalls     int
	issueComments map[int][]string
	closedIssues  map[int]string
}

func newFakeGitHubIssueClient() *fakeGitHubIssueClient {
	return &fakeGitHubIssueClient{
		issues:        make(map[int]builder.IssueSnapshot),
		issueComments: make(map[int][]string),
		closedIssues:  make(map[int]string),
	}
}

func (f *fakeGitHubIssueClient) ListIssues(_ context.Context, owner, repo, state string, _ time.Time, _ int) ([]builder.IssueSnapshot, error) {
	f.listCalls++
	var out []builder.IssueSnapshot
	for _, iss := range f.issues {
		if !strings.EqualFold(iss.Owner, owner) || !strings.EqualFold(iss.Repo, repo) {
			continue
		}
		if state != "all" && state != "" && !strings.EqualFold(iss.State, state) {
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
}

var _ cloudrun.JobRunner = (*fakeDevTaskCloudRun)(nil)
