package orchestrator

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

func TestGitHubIssueAutoDispatchAllTrustedAndExternalDailyCapWithComment(t *testing.T) {
	ctx := context.Background()
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/app"}
	wl.PRReviewers = []string{"alice"}
	wl.GitHubIssueAutoDispatchAll = true
	wl.GitHubIssueExternalMaxPerDay = 2
	wl.GitHubIssuePollMinutes = 1
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "autodispatch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	gh := newFakeGitHubIssueClient()
	gh.respectSince = true
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	addIssue := func(num int, author, title string, labels []string, updated time.Time) {
		gh.issues[num] = builder.IssueSnapshot{
			Owner:     "acme",
			Repo:      "app",
			Number:    num,
			URL:       "https://github.com/acme/app/issues/" + strings.ReplaceAll(strings.ToLower(title), " ", "-"),
			Title:     title,
			Body:      "Reproducible bug description with steps to fix cleanly.",
			State:     "open",
			Author:    author,
			Labels:    labels,
			CreatedAt: updated,
			UpdatedAt: updated,
		}
	}

	// #1: Trusted maintainer unlabeled -> dispatches immediately without consuming external cap.
	addIssue(1, "alice", "Trusted unlabeled fix", nil, t0)
	// #2: Bot proposal unlabeled -> MUST NOT auto-dispatch.
	addIssue(2, "acme-bot[bot]", "Bot proposal", []string{"agent-proposal"}, t0.Add(time.Second))
	// #3: External author with wontfix -> MUST NOT auto-dispatch.
	addIssue(3, "ext-a", "Skipped wontfix issue", []string{"wontfix"}, t0.Add(2*time.Second))
	// #4, #5, #6: Three unlabeled external issues on the same UTC day (cap = 2/day).
	addIssue(4, "ext-1", "External bug one", nil, t0.Add(3*time.Second))
	addIssue(5, "ext-2", "External bug two", nil, t0.Add(4*time.Second))
	addIssue(6, "ext-3", "External bug three", nil, t0.Add(5*time.Second))

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	cr := &fakeDevTaskCloudRun{results: make(map[string][]byte)}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		PRGitHub:  gh,
		CloudRun:  cr,
	})

	if _, _, err := orch.RunGitHubIssueIngestSweep(ctx, t0.Add(time.Minute)); err != nil {
		t.Fatalf("sweep 1: %v", err)
	}

	// Verify #1 (trusted) + 2 of {#4,#5,#6} (external) dispatched; #2 (bot), #3 (wontfix), and 1 capped external did not.
	if len(cr.dispatched) != 3 {
		t.Fatalf("expected 3 dispatched worker jobs (1 trusted + 2 external), got %d", len(cr.dispatched))
	}
	if len(gh.addedLabels[1]) == 0 {
		t.Fatalf("expected trusted issue #1 dispatched with in-progress label")
	}
	if len(gh.addedLabels[2]) != 0 || len(gh.addedLabels[3]) != 0 {
		t.Fatalf("expected bot/wontfix issues untouched, got #2=%v #3=%v", gh.addedLabels[2], gh.addedLabels[3])
	}

	cappedIssue := 0
	for _, num := range []int{4, 5, 6} {
		if len(gh.addedLabels[num]) == 0 {
			cappedIssue = num
		}
	}
	if cappedIssue == 0 {
		t.Fatalf("expected exactly one of {#4,#5,#6} to be held at the 2/day external cap")
	}
	if len(gh.issueComments[cappedIssue]) != 1 || !strings.Contains(gh.issueComments[cappedIssue][0], "daily limit (2/day UTC)") {
		t.Fatalf("expected transparent daily-cap comment on issue #%d, got %+v", cappedIssue, gh.issueComments[cappedIssue])
	}

	// Second sweep on same UTC day must deduplicate the cap comment (still 1 comment, still 3 jobs).
	if _, _, err := orch.RunGitHubIssueIngestSweep(ctx, t0.Add(15*time.Minute)); err != nil {
		t.Fatalf("sweep 2: %v", err)
	}
	if len(gh.issueComments[cappedIssue]) != 1 {
		t.Fatalf("expected cap comment deduplicated on same UTC day, got %d comments", len(gh.issueComments[cappedIssue]))
	}
	if len(cr.dispatched) != 3 {
		t.Fatalf("expected still 3 jobs on same UTC day, got %d", len(cr.dispatched))
	}

	// Next UTC day: queued external issue automatically dispatches via recheckBlockedIssuesForRepo!
	if _, _, err := orch.RunGitHubIssueIngestSweep(ctx, t0.Add(25*time.Hour)); err != nil {
		t.Fatalf("sweep 3 (next UTC day): %v", err)
	}
	if len(cr.dispatched) != 4 {
		t.Fatalf("expected queued external issue #%d to auto-dispatch next UTC day (total 4 jobs), got %d", cappedIssue, len(cr.dispatched))
	}
}
