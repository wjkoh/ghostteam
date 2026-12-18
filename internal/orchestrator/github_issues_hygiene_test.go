package orchestrator

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeRepoGitHubClient struct {
	*fakeGitHubIssueClient
	repoFiles map[string]builder.RepoContent
}

func (f *fakeRepoGitHubClient) GetRepoContent(_ context.Context, owner, repo, filePath string) (builder.RepoContent, error) {
	key := strings.ToLower(owner+"/"+repo) + ":" + strings.Trim(strings.TrimSpace(filePath), "/")
	if rc, ok := f.repoFiles[key]; ok {
		return rc, nil
	}
	return builder.RepoContent{}, fmt.Errorf("path %q not found", filePath)
}

type fakeResearchAgentLoop struct {
	runFn func(ctx context.Context, req AgentLoopRequest) (AgentLoopResult, error)
	calls int
}

func (f *fakeResearchAgentLoop) RunAgentLoop(ctx context.Context, req AgentLoopRequest) (AgentLoopResult, error) {
	f.calls++
	return f.runFn(ctx, req)
}

func TestIssueScopingRequiresResearchAndRejectsDumbComments(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/demo-v0"}
	wl.GitHubIssuePollMinutes = 1
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := &fakeRepoGitHubClient{
		fakeGitHubIssueClient: newFakeGitHubIssueClient(),
		repoFiles: map[string]builder.RepoContent{
			"acme/demo-v0:": {
				Path:    "",
				Kind:    "dir",
				Entries: []string{"README.md", "src/"},
			},
			"acme/demo-v0:README.md": {
				Path:    "README.md",
				Kind:    "file",
				Content: "# Demo v0\nNext.js onboarding prototype.",
			},
		},
	}

	now := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)

	// Issue #1: old backlog issue (5 days old) -> must NOT be spammed on initial bootstrap!
	gh.issues[1] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "demo-v0",
		Number:    1,
		URL:       "https://github.com/acme/demo-v0/issues/1",
		Title:     "Old backlog issue before rollout",
		Body:      "Created days ago.",
		State:     "open",
		Author:    "alice",
		CreatedAt: now.Add(-5 * 24 * time.Hour),
		UpdatedAt: now.Add(-5 * 24 * time.Hour),
	}
	// Issue #2: brand new human issue, but agent tries to comment WITHOUT calling any research tools -> rejected!
	gh.issues[2] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "demo-v0",
		Number:    2,
		URL:       "https://github.com/acme/demo-v0/issues/2",
		Title:     "Add onboarding checklist to demo-v0",
		Body:      "Build onboarding flow from Master Book.",
		State:     "open",
		Author:    "alice",
		CreatedAt: now.Add(-10 * time.Minute),
		UpdatedAt: now.Add(-10 * time.Minute),
	}
	// Issue #3: brand new human issue, agent researches and returns NO_COMMENT_NEEDED -> stays silent!
	gh.issues[3] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "demo-v0",
		Number:    3,
		URL:       "https://github.com/acme/demo-v0/issues/3",
		Title:     "Fix typo in footer",
		Body:      "Change recieve to receive in src/footer.tsx.",
		State:     "open",
		Author:    "alice",
		CreatedAt: now.Add(-5 * time.Minute),
		UpdatedAt: now.Add(-5 * time.Minute),
	}
	// Issue #4: brand new human issue, agent reads repo files + history and posts a real grounded plan!
	gh.issues[4] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "demo-v0",
		Number:    4,
		URL:       "https://github.com/acme/demo-v0/issues/4",
		Title:     "Add client onboarding flow based on Master Book and teammate feedback",
		Body:      "Implement the 3-step onboarding flow described in recent discussions.",
		State:     "open",
		Author:    "alice",
		CreatedAt: now.Add(-2 * time.Minute),
		UpdatedAt: now.Add(-2 * time.Minute),
	}

	loop := &fakeResearchAgentLoop{
		runFn: func(ctx context.Context, req AgentLoopRequest) (AgentLoopResult, error) {
			switch {
			case strings.Contains(req.UserPrompt, "acme/demo-v0#2"):
				// Zero tool calls -> hard-rejected by Go research gate!
				return AgentLoopResult{
					Text:      "### Proposed Implementation Plan\nGreat idea! We should build a clean onboarding flow with unit tests and documentation.",
					TurnsUsed: 1,
					ToolCalls: nil,
				}, nil
			case strings.Contains(req.UserPrompt, "acme/demo-v0#3"):
				_, _ = req.Execute(ctx, "read_github_repo_file", map[string]any{"repo": "acme/demo-v0", "path": ""})
				return AgentLoopResult{
					Text:      githubIssueNoCommentSentinel,
					TurnsUsed: 2,
					ToolCalls: []string{"read_github_repo_file"},
				}, nil
			case strings.Contains(req.UserPrompt, "acme/demo-v0#4"):
				out, err := req.Execute(ctx, "read_github_repo_file", map[string]any{"repo": "acme/demo-v0", "path": "README.md"})
				if err != nil || !strings.Contains(fmt.Sprint(out["content"]), "Next.js onboarding prototype") {
					t.Errorf("read_github_repo_file failed inside scoping loop: out=%+v err=%v", out, err)
				}
				return AgentLoopResult{
					Text:      "### Research Context\n- Read `README.md` in `acme/demo-v0` confirming Next.js onboarding prototype.\n- Cross-checked Master Book constraints and recent chat history.\n\n### Proposed Implementation Plan\n1. Add onboarding step state machine under `src/onboarding/`.\n2. Wire verification checks before final submission.\n\n### Open Questions Before Coding\n- Should step 2 allow saving a partial draft before KYC review?\n\n### Next Step\nReply here with any clarifications, then apply the `ghostteam` label when ready for PR-first implementation.",
					TurnsUsed: 3,
					ToolCalls: []string{"read_github_repo_file", "search_chat_history"},
				}, nil
			default:
				return AgentLoopResult{Text: githubIssueNoCommentSentinel, TurnsUsed: 1}, nil
			}
		},
	}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		PRGitHub:  gh,
		AgentLoop: loop,
	})

	if _, _, err := orch.RunGitHubIssueIngestSweep(context.Background(), now); err != nil {
		t.Fatalf("RunGitHubIssueIngestSweep: %v", err)
	}

	// #1 old backlog -> 0 comments (bootstrap safety).
	if len(gh.issueComments[1]) != 0 {
		t.Fatalf("old backlog issue #1 must not receive scoping comment on bootstrap, got %+v", gh.issueComments[1])
	}
	// #2 zero research tool calls -> 0 comments (hard gate against dumb comments).
	if len(gh.issueComments[2]) != 0 {
		t.Fatalf("issue #2 with zero research tool calls must not post comment, got %+v", gh.issueComments[2])
	}
	// #3 NO_COMMENT_NEEDED -> 0 comments.
	if len(gh.issueComments[3]) != 0 {
		t.Fatalf("issue #3 returning NO_COMMENT_NEEDED must stay silent, got %+v", gh.issueComments[3])
	}
	// #4 researched -> 1 grounded plan comment with markers.
	if len(gh.issueComments[4]) != 1 || !strings.Contains(gh.issueComments[4][0], githubIssuePlanMarker) || !strings.Contains(gh.issueComments[4][0], "src/onboarding/") {
		t.Fatalf("expected 1 grounded scoping comment on issue #4, got %+v", gh.issueComments[4])
	}

	// Verify read_github_repo_file fails closed on non-allowlisted repo.
	denied, err := orch.executeAgentTool(context.Background(), true, wl.AdminUsers()[0], "read_github_repo_file", map[string]any{
		"repo": "evil/secret-repo",
		"path": "README.md",
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if msg, _ := denied["error"].(string); !strings.Contains(msg, "not allowlisted") {
		t.Fatalf("expected allowlist denial for read_github_repo_file, got %+v", denied)
	}
}

func TestGitHubIssueHygieneSweepStaleAndSemantic(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.GitHubIssueProposalStaleDays = 14
	wl.GitHubIssueHumanStaleDays = 30
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Seed a recent merged-PR trajectory so semantic obsolescence check has a fresh signal.
	_, _ = st.RecordTrajectory(context.Background(), store.Trajectory{
		ActorID:    wl.AdminUsers()[0].TelegramID,
		EventType:  "github_issue_closed_on_merge",
		BeforeText: "acme/ghostteam#99",
		AfterText:  "Merged PR #120 replacing legacy poller",
		Decision:   "closed_completed",
	})

	now := time.Date(2026, 12, 17, 18, 0, 0, 0, time.UTC)
	gh := &fakeRepoGitHubClient{fakeGitHubIssueClient: newFakeGitHubIssueClient()}

	// #10: stale agent-proposal (16d old) -> auto-closed as not_planned.
	gh.issues[10] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "ghostteam",
		Number:    10,
		Title:     "Old agent proposal",
		State:     "open",
		Author:    "acme-ghostteam[bot]",
		Labels:    []string{"agent-proposal"},
		UpdatedAt: now.Add(-16 * 24 * time.Hour),
	}
	// #11: stale human issue (35d old) -> flagged stale, NEVER auto-closed.
	gh.issues[11] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "ghostteam",
		Number:    11,
		Title:     "Old human idea",
		State:     "open",
		Author:    "alice",
		UpdatedAt: now.Add(-35 * 24 * time.Hour),
	}
	// #12: active in-progress agent-proposal (20d old) -> untouched!
	gh.issues[12] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "ghostteam",
		Number:    12,
		Title:     "In-progress proposal",
		State:     "open",
		Author:    "acme-ghostteam[bot]",
		Labels:    []string{"agent-proposal", "in-progress"},
		UpdatedAt: now.Add(-20 * 24 * time.Hour),
	}
	// #13: fresh agent-proposal (2d old) superseded by PR #120 -> semantic auto-close as not_planned!
	gh.issues[13] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "ghostteam",
		Number:    13,
		Title:     "Optimize legacy poller retry loop",
		State:     "open",
		Author:    "acme-ghostteam[bot]",
		Labels:    []string{"agent-proposal"},
		UpdatedAt: now.Add(-2 * 24 * time.Hour),
	}
	// #14: fresh human issue (2d old) superseded by PR #120 -> semantic flag stale, NEVER auto-closed!
	gh.issues[14] = builder.IssueSnapshot{
		Owner:     "acme",
		Repo:      "ghostteam",
		Number:    14,
		Title:     "Tune legacy poller interval",
		State:     "open",
		Author:    "alice",
		UpdatedAt: now.Add(-2 * 24 * time.Hour),
	}

	loop := &fakeResearchAgentLoop{
		runFn: func(_ context.Context, _ AgentLoopRequest) (AgentLoopResult, error) {
			return AgentLoopResult{
				Text: `[
					{"number": 13, "status": "superseded", "reason": "Legacy poller was replaced in merged PR #120."},
					{"number": 14, "status": "obsolete", "reason": "Legacy poller was removed in merged PR #120."}
				]`,
				TurnsUsed: 2,
				ToolCalls: []string{"search_book", "read_github_repo_file"},
			}, nil
		},
	}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		PRGitHub:  gh,
		AgentLoop: loop,
	})

	closed, flagged, err := orch.RunGitHubIssueHygieneSweep(context.Background(), now)
	if err != nil {
		t.Fatalf("RunGitHubIssueHygieneSweep: %v", err)
	}
	if closed != 2 || flagged != 2 {
		t.Fatalf("expected 2 closed (agent-proposals #10,#13) & 2 flagged (human #11,#14), got closed=%d flagged=%d", closed, flagged)
	}

	// #10 and #13 (agent-proposals) closed as not_planned.
	if gh.closedIssues[10] != "not_planned" || gh.closedIssues[13] != "not_planned" {
		t.Fatalf("expected agent-proposals #10 and #13 closed as not_planned, got %+v", gh.closedIssues)
	}
	// #11 and #14 (human issues) NEVER closed, labeled stale with comments.
	if _, closed11 := gh.closedIssues[11]; closed11 {
		t.Fatalf("human issue #11 must NEVER be auto-closed")
	}
	if _, closed14 := gh.closedIssues[14]; closed14 {
		t.Fatalf("human issue #14 must NEVER be auto-closed")
	}
	if !hasIssueLabel(gh.issues[11].Labels, "stale") || !hasIssueLabel(gh.issues[14].Labels, "stale") {
		t.Fatalf("expected human issues #11 and #14 labeled stale")
	}
	// #12 in-progress untouched.
	if _, closed12 := gh.closedIssues[12]; closed12 || len(gh.issueComments[12]) != 0 {
		t.Fatalf("in-progress issue #12 must remain untouched")
	}

	// Within 24h cadence -> second sweep is a $0 no-op.
	closed2, flagged2, err := orch.RunGitHubIssueHygieneSweep(context.Background(), now.Add(2*time.Hour))
	if err != nil || closed2 != 0 || flagged2 != 0 || loop.calls != 1 {
		t.Fatalf("expected 24h cadence skip, got closed=%d flagged=%d loopCalls=%d err=%v", closed2, flagged2, loop.calls, err)
	}
}
