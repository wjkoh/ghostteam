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

type fakePRGitHub struct {
	snap              builder.PRSnapshot
	requested         [][]string
	comments          []string
	closed            int
	getPullRequestsOK bool
}

func (f *fakePRGitHub) GetPullRequest(_ context.Context, _, _ string, _ int) (builder.PRSnapshot, error) {
	f.getPullRequestsOK = true
	return f.snap, nil
}

func (f *fakePRGitHub) RequestReviewers(_ context.Context, _, _ string, _ int, author string, reviewers []string) ([]string, error) {
	var out []string
	for _, r := range reviewers {
		c := strings.TrimPrefix(strings.TrimSpace(r), "@")
		if c != "" && !strings.EqualFold(c, author) {
			out = append(out, c)
		}
	}
	f.requested = append(f.requested, out)
	return out, nil
}

func (f *fakePRGitHub) PostIssueComment(_ context.Context, _, _ string, _ int, body string) error {
	f.comments = append(f.comments, body)
	return nil
}

func (f *fakePRGitHub) ClosePullRequest(_ context.Context, _, _ string, _ int) error {
	f.closed++
	f.snap.State = "closed"
	return nil
}

type fakePRReviewPanel struct {
	calls   int
	lastReq PRDiffReviewRequest
	results []PRDiffReviewResult
}

func (f *fakePRReviewPanel) ReviewPullRequestDiff(_ context.Context, req PRDiffReviewRequest) (PRDiffReviewResult, error) {
	f.lastReq = req
	idx := f.calls
	f.calls++
	if idx < len(f.results) {
		return f.results[idx], nil
	}
	return f.results[len(f.results)-1], nil
}

func TestPRReviewGateWaitForCIGeminiAndRecommendApprove(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.PRCoAuthor = "Acme GhostTeam <agent@example.com>"
	wl.PRReviewers = []string{"alice", "bob"}
	wl.PRGeminiCodeAssist = true
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "pr_gate_approve.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	cr := &fakeCloudRunFeedbackAndBackup{results: make(map[string][]byte)}
	gh := &fakePRGitHub{
		snap: builder.PRSnapshot{
			Owner:     "acme",
			Repo:      "ghostteam",
			Number:    11,
			URL:       "https://github.com/acme/ghostteam/pull/11",
			Title:     "Add telemetry counter",
			Body:      "## 1. Why\nClose telemetry blind spot.",
			State:     "open",
			Draft:     false,
			Author:    "alice",
			HeadRef:   "agent/pr-11",
			HeadSHA:   "sha_11",
			Diff:      "+o.telemetry.RecordEvent(\"cloudrun_dispatch\", true)",
			CIStatus:  "pending",
			CISummary: "test: in_progress",
		},
	}
	panel := &fakePRReviewPanel{
		results: []PRDiffReviewResult{{
			Reviews: []PRPersonaVerdict{
				{Persona: "architect_security", Score: 0.92, Verdict: "approve", Findings: "Fail-closed and race-safe."},
				{Persona: "simplicity_roi", Score: 0.90, Verdict: "approve", Findings: "12-line focused change."},
				{Persona: "product_operator", Score: 0.91, Verdict: "approve", Findings: "All 5 PR sections present."},
			},
			Decision: "recommend_approve",
			Summary:  "Clean, CI-green change verified against Gemini Code Assist feedback.",
		}},
	}

	orch := New(Dependencies{
		Whitelist:  wl,
		Store:      st,
		Policy:     pol,
		Telegram:   tg,
		CloudRun:   cr,
		PRGitHub:   gh,
		PRReviewer: panel,
	})
	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	// Reconcile finished Cloud Run worker -> enters PR review gate instead of creating an unvetted dashboard card.
	exec, branch, err := orch.dispatchAutonomousImprovePR(ctx, "acme/ghostteam", ImprovementProposal{
		Repo:            "acme/ghostteam",
		Title:           "Add telemetry counter",
		ProblemEvidence: "Missing counter",
		ProposedChange:  "Record cloudrun_dispatch",
		TriggerSource:   "Telemetry",
	}, PersonaPanelEvaluation{MinScore: 0.88, AvgScore: 0.90}, "- ok")
	if err != nil {
		t.Fatalf("dispatchAutonomousImprovePR: %v", err)
	}
	if !strings.Contains(cr.dispatched[0].PayloadJSON, `\"draft\": true`) {
		t.Fatalf("expected Draft-until-GO PR (draft: true), got %s", cr.dispatched[0].PayloadJSON)
	}
	orch.trackCloudRunPRJob(ctx, exec, "acme/ghostteam", "Add telemetry counter", branch, t0)
	cr.results[exec.ResultGCSURI], _ = json.Marshal(map[string]any{
		"status":  "ok",
		"pr_url":  "https://github.com/acme/ghostteam/pull/11",
		"summary": "Opened PR #11.",
	})
	if done := orch.ReconcileCloudRunPRJobs(ctx, t0); done != 1 {
		t.Fatalf("expected 1 Cloud Run PR job reconciled, got %d", done)
	}
	// Reviewer assignment skipped author "alice" and requested "bob".
	if len(gh.requested) != 1 || len(gh.requested[0]) != 1 || gh.requested[0][0] != "bob" {
		t.Fatalf("expected bob requested as reviewer (alice skipped), got %+v", gh.requested)
	}
	if pending, _ := st.ListApprovals(ctx, "pending", 10); len(pending) != 0 {
		t.Fatalf("expected 0 premature approval cards before PR review gate finishes, got %d", len(pending))
	}
	if !orch.hasActiveSelfImproveForRepo(ctx, "acme/ghostteam") {
		t.Fatalf("expected hasActiveSelfImproveForRepo=true while PR is queued in review gate")
	}

	// Tick 1: CI pending -> waits with $0 LLM spend.
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(30*time.Second)); n != 0 || panel.calls != 0 {
		t.Fatalf("expected wait while CI pending (0 processed, 0 LLM calls), got n=%d calls=%d", n, panel.calls)
	}

	// Tick 2: CI green at +90s, no Gemini comment yet -> posts /gemini review nudge once and waits.
	gh.snap.CIStatus = "success"
	gh.snap.CISummary = "test: success"
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(90*time.Second)); n != 0 || panel.calls != 0 {
		t.Fatalf("expected Gemini wait after nudge, got n=%d calls=%d", n, panel.calls)
	}
	if len(gh.comments) != 1 || gh.comments[0] != "/gemini review" {
		t.Fatalf("expected single /gemini review nudge comment, got %+v", gh.comments)
	}

	// Tick 3: Gemini Code Assist comments arrive -> 3-persona panel reviews diff, posts consolidated comment,
	// and creates the pre-vetted PR Ready for Review card on the dashboard!
	gh.snap.GeminiComments = []builder.PRComment{{
		Author: "gemini-code-assist[bot]",
		Path:   "agent_tools.go",
		Line:   492,
		Body:   "Looks clean; nil telemetry guard is properly checked.",
	}}
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(2*time.Minute)); n != 1 || panel.calls != 1 {
		t.Fatalf("expected 1 PR reviewed once Gemini arrived, got n=%d calls=%d", n, panel.calls)
	}
	if !strings.Contains(panel.lastReq.GeminiComments, "nil telemetry guard") {
		t.Fatalf("expected Gemini comment forwarded to 3-persona panel, got %q", panel.lastReq.GeminiComments)
	}
	if len(gh.comments) != 5 {
		t.Fatalf("expected /gemini review + 3 individual persona comments + 1 Master Coordinator comment (5 total), got %d: %+v", len(gh.comments), gh.comments)
	}
	if !strings.Contains(gh.comments[1], "### ✅ Architect and Security, Round 1: APPROVE 0.92") ||
		!strings.Contains(gh.comments[2], "### ✅ Simplicity and ROI, Round 1: APPROVE 0.90") ||
		!strings.Contains(gh.comments[3], "### ✅ Product and Operator, Round 1: APPROVE 0.91") ||
		!strings.Contains(gh.comments[4], "### ✅ Master Coordinator, Round 1: GO for Merge") {
		t.Fatalf("unexpected individual reviewer / coordinator comments: %+v", gh.comments)
	}
	for i := 1; i < len(gh.comments); i++ {
		if strings.Contains(gh.comments[i], "·") || strings.Contains(gh.comments[i], "—") {
			t.Fatalf("PR comment %d must not contain middots or em dashes: %s", i, gh.comments[i])
		}
	}
	pending, _ := st.ListApprovals(ctx, "pending", 10)
	if len(pending) != 1 || pending[0].Kind != "draft_pr_review" || !strings.Contains(pending[0].Body, "3-of-3 Unanimous Approve") {
		t.Fatalf("expected 1 pre-vetted PR review card on dashboard, got %+v", pending)
	}
	if gh.closed != 0 {
		t.Fatalf("expected approved PR to remain open, closed=%d", gh.closed)
	}
}

func TestPRReviewGateAutoFixRoundThenSelfReject(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.PRCommitAuthor = "Alice Smith <alice@example.com>"
	wl.PRCoAuthor = "Acme GhostTeam <agent@example.com>"
	wl.PRGeminiCodeAssist = true
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "pr_gate_reject.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	cr := &fakeCloudRunFeedbackAndBackup{results: make(map[string][]byte)}
	gh := &fakePRGitHub{
		snap: builder.PRSnapshot{
			Owner:     "acme",
			Repo:      "ghostteam",
			Number:    12,
			URL:       "https://github.com/acme/ghostteam/pull/12",
			Title:     "Broken change",
			State:     "open",
			Author:    "bot-user",
			HeadRef:   "agent/pr-12",
			HeadSHA:   "sha_bad_1",
			Diff:      "+broken()",
			CIStatus:  "failure",
			CISummary: "test: failure",
		},
	}
	// Even if LLM mistakenly says recommend_approve, server-side NormalizePRDiffReview MUST force request_fix on round 0
	// and reject on round 1 when CI is failure!
	panel := &fakePRReviewPanel{
		results: []PRDiffReviewResult{
			{
				Reviews: []PRPersonaVerdict{
					{Persona: "architect_security", Score: 0.85, Verdict: "approve", Findings: "Looks ok"},
					{Persona: "simplicity_roi", Score: 0.85, Verdict: "approve", Findings: "Small"},
					{Persona: "product_operator", Score: 0.85, Verdict: "approve", Findings: "Clear"},
				},
				Decision:        "recommend_approve",
				Summary:         "Needs CI fix.",
				FixInstructions: "Fix failing unit test in agent_tools_test.go.",
			},
			{
				Reviews: []PRPersonaVerdict{
					{Persona: "architect_security", Score: 0.60, Verdict: "request_changes", Findings: "CI still failing."},
					{Persona: "simplicity_roi", Score: 0.80, Verdict: "approve", Findings: "Small"},
					{Persona: "product_operator", Score: 0.70, Verdict: "request_changes", Findings: "Still red"},
				},
				Decision: "request_fix",
				Summary:  "Still failing after auto-fix round 1.",
			},
		},
	}

	orch := New(Dependencies{
		Whitelist:  wl,
		Store:      st,
		Policy:     pol,
		Telegram:   tg,
		CloudRun:   cr,
		PRGitHub:   gh,
		PRReviewer: panel,
	})
	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC)

	if !orch.EnqueuePRForReview(ctx, "acme/ghostteam", "Broken change", "agent/pr-12", gh.snap.URL, "task_12", "Opened", t0) {
		t.Fatalf("EnqueuePRForReview failed")
	}

	// Past 4m Gemini grace timeout (no Gemini installed on repo) -> proceeds cleanly without deadlock!
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(5*time.Minute)); n != 1 {
		t.Fatalf("expected round 1 review + auto-fix dispatch, got n=%d", n)
	}
	if len(cr.dispatched) != 1 ||
		!strings.Contains(cr.dispatched[0].PayloadJSON, "CODE WRITER AUTO-FIX ROUND 1 (of 2)") ||
		!strings.Contains(cr.dispatched[0].PayloadJSON, "### 🛠️ Code Writer, Fix Round 1") ||
		!strings.Contains(cr.dispatched[0].PayloadJSON, "alice@example.com") ||
		!strings.Contains(cr.dispatched[0].PayloadJSON, "Co-authored-by: Acme GhostTeam") {
		t.Fatalf("expected Fix Round 1 dispatch with Code Writer reply rule, distinct git author, and co-author trailer, got %+v", cr.dispatched)
	}
	if gh.closed != 0 {
		t.Fatalf("PR must remain open during fix round 1")
	}

	// While HeadSHA has not changed yet -> skips re-review with $0 LLM spend.
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(10*time.Minute)); n != 0 || panel.calls != 1 {
		t.Fatalf("expected skip while awaiting new commit SHA, got n=%d calls=%d", n, panel.calls)
	}

	// Worker pushes fix commit 1 (new SHA), still failing -> dispatches Fix Round 2 (of 2).
	gh.snap.HeadSHA = "sha_bad_2"
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(15*time.Minute)); n != 1 || panel.calls != 2 || len(cr.dispatched) != 2 {
		t.Fatalf("expected fix round 2 dispatch on still-failing sha_bad_2, got n=%d calls=%d dispatched=%d", n, panel.calls, len(cr.dispatched))
	}
	if gh.closed != 0 {
		t.Fatalf("PR must remain open during fix round 2")
	}

	// Worker pushes fix commit 2 (new SHA), still failing -> Master Coordinator issues CLOSE after exhausting 2 fix rounds!
	gh.snap.HeadSHA = "sha_bad_3"
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(20*time.Minute)); n != 1 || panel.calls != 3 {
		t.Fatalf("expected final CLOSE rejection after fix round 2, got n=%d calls=%d", n, panel.calls)
	}
	if gh.closed != 1 {
		t.Fatalf("expected agent-rejected PR to be closed automatically after max fix rounds, closed=%d", gh.closed)
	}
	if pending, _ := st.ListApprovals(ctx, "pending", 10); len(pending) != 0 {
		t.Fatalf("expected ZERO noisy dashboard approval cards for rejected PR, got %+v", pending)
	}
	notes, _ := st.ListPrivateNotesForUser(ctx, 10001, true, 10)
	foundNote := false
	for _, note := range notes {
		if note.SourceKind == "self_improve_rejected" && strings.Contains(note.Content, "acme/ghostteam#12") {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("expected self_improve_rejected private note saved for rejected PR, got %+v", notes)
	}
}

func TestNormalizePRDiffReviewQuorumAndVetoMatrix(t *testing.T) {
	t.Parallel()

	// 1. 3-of-3 unanimous approval -> recommend_approve
	rUnanimous := NormalizePRDiffReview(PRDiffReviewResult{
		Reviews: []PRPersonaVerdict{
			{Persona: "architect_security", Score: 0.92, Verdict: "approve", Findings: "Clean"},
			{Persona: "simplicity_roi", Score: 0.88, Verdict: "approve", Findings: "Minimal"},
			{Persona: "product_operator", Score: 0.90, Verdict: "approve", Findings: "Accurate"},
		},
	}, "success", 0)
	if rUnanimous.Decision != "recommend_approve" || rUnanimous.ApproveCount != 3 || rUnanimous.QuorumLabel != "3-of-3 Unanimous Approve" {
		t.Fatalf("unexpected unanimous result: %+v", rUnanimous)
	}

	// 2. 2-of-3 approval with mild non-security dissent (>=0.65) -> recommend_approve with dissent note
	rMildSplit := NormalizePRDiffReview(PRDiffReviewResult{
		Reviews: []PRPersonaVerdict{
			{Persona: "architect_security", Score: 0.91, Verdict: "approve", Findings: "Safe"},
			{Persona: "simplicity_roi", Score: 0.72, Verdict: "request_changes", Findings: "Could inline helper"},
			{Persona: "product_operator", Score: 0.89, Verdict: "approve", Findings: "Clear"},
		},
	}, "success", 0)
	if rMildSplit.Decision != "recommend_approve" || rMildSplit.ApproveCount != 2 || rMildSplit.QuorumLabel != "2-of-3 Approved with Dissent" || !strings.Contains(rMildSplit.DissentSummary, "simplicity_roi") {
		t.Fatalf("unexpected 2-of-3 mild dissent result: %+v", rMildSplit)
	}

	// 3. 2-of-3 approval with severe non-security dissent (<0.65) on round 0 -> request_fix
	rSevereSplit := NormalizePRDiffReview(PRDiffReviewResult{
		Reviews: []PRPersonaVerdict{
			{Persona: "architect_security", Score: 0.90, Verdict: "approve", Findings: "Safe"},
			{Persona: "simplicity_roi", Score: 0.55, Verdict: "request_changes", Findings: "Way too bloated", FixSuggestions: "Cut 100 lines of dead code"},
			{Persona: "product_operator", Score: 0.88, Verdict: "approve", Findings: "Useful"},
		},
	}, "success", 0)
	if rSevereSplit.Decision != "request_fix" || !strings.Contains(rSevereSplit.FixInstructions, "Cut 100 lines") {
		t.Fatalf("expected severe dissent on round 0 to trigger request_fix, got %+v", rSevereSplit)
	}

	// 4. Security CANNOT be outvoted by 2-of-3!
	rSecBlocked := NormalizePRDiffReview(PRDiffReviewResult{
		Reviews: []PRPersonaVerdict{
			{Persona: "architect_security", Score: 0.70, Verdict: "request_changes", Findings: "Missing nil check"},
			{Persona: "simplicity_roi", Score: 0.95, Verdict: "approve", Findings: "Tiny"},
			{Persona: "product_operator", Score: 0.95, Verdict: "approve", Findings: "Helpful"},
		},
	}, "success", 0)
	if rSecBlocked.Decision != "request_fix" || !strings.Contains(rSecBlocked.QuorumLabel, "Security Blocked") {
		t.Fatalf("architect_security must NOT be outvoted by 2-of-3, got %+v", rSecBlocked)
	}

	// 5. 1-of-3 (below quorum) -> request_fix on rounds 0..1, reject on round 2 (max fix rounds exhausted)
	rOneOfThree := NormalizePRDiffReview(PRDiffReviewResult{
		Reviews: []PRPersonaVerdict{
			{Persona: "architect_security", Score: 0.88, Verdict: "approve", Findings: "Safe"},
			{Persona: "simplicity_roi", Score: 0.70, Verdict: "request_changes", Findings: "Complex"},
			{Persona: "product_operator", Score: 0.72, Verdict: "request_changes", Findings: "Missing Why section"},
		},
	}, "success", prReviewMaxFixRounds)
	if rOneOfThree.Decision != "reject" || rOneOfThree.ApproveCount != 1 {
		t.Fatalf("expected 1-of-3 after exhausting max fix rounds to reject, got %+v", rOneOfThree)
	}

	// 6. Hard veto ("reject") -> immediate reject even on round 0
	rHardVeto := NormalizePRDiffReview(PRDiffReviewResult{
		Reviews: []PRPersonaVerdict{
			{Persona: "architect_security", Score: 0.10, Verdict: "reject", Findings: "PII token leaked in test fixture"},
			{Persona: "simplicity_roi", Score: 0.95, Verdict: "approve", Findings: "Clean"},
			{Persona: "product_operator", Score: 0.95, Verdict: "approve", Findings: "Good"},
		},
	}, "success", 0)
	if rHardVeto.Decision != "reject" || !rHardVeto.HardVetoed {
		t.Fatalf("expected hard veto to reject immediately on round 0, got %+v", rHardVeto)
	}
}

func TestPRReviewGatePostPushCIRegisterGraceWait(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.PRGeminiCodeAssist = false
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "pr_gate_ci_grace.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	gh := &fakePRGitHub{
		snap: builder.PRSnapshot{
			Owner:     "acme",
			Repo:      "ghostteam",
			Number:    15,
			URL:       "https://github.com/acme/ghostteam/pull/15",
			Title:     "Tighten PR headings",
			State:     "open",
			Author:    "alice",
			HeadRef:   "agent/pr-15",
			HeadSHA:   "sha_fresh_push",
			Diff:      "+// clean diff",
			CIStatus:  "none",
			CISummary: "none",
		},
	}
	panel := &fakePRReviewPanel{
		results: []PRDiffReviewResult{{
			Reviews: []PRPersonaVerdict{
				{Persona: "architect_security", Score: 0.91, Verdict: "approve", Findings: "Safe."},
				{Persona: "simplicity_roi", Score: 0.90, Verdict: "approve", Findings: "Minimal."},
				{Persona: "product_operator", Score: 0.92, Verdict: "approve", Findings: "Clear."},
			},
			Decision: "recommend_approve",
		}},
	}
	orch := New(Dependencies{
		Whitelist:  wl,
		Store:      st,
		Policy:     pol,
		Telegram:   tg,
		PRGitHub:   gh,
		PRReviewer: panel,
	})
	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)

	if !orch.EnqueuePRForReview(ctx, "acme/ghostteam", "Tighten PR headings", "agent/pr-15", gh.snap.URL, "task_15", "Opened", t0) {
		t.Fatalf("EnqueuePRForReview failed")
	}

	// First observation of fresh HeadSHA with CIStatus=="none": waits within 90s grace window at $0 LLM spend.
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(10*time.Second)); n != 0 || panel.calls != 0 {
		t.Fatalf("expected wait during 90s post-push CI registration grace window, got n=%d calls=%d", n, panel.calls)
	}
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(75*time.Second)); n != 0 || panel.calls != 0 {
		t.Fatalf("expected continued wait at +65s since first observation, got n=%d calls=%d", n, panel.calls)
	}

	// Once GitHub Actions registers and completes green, review runs immediately.
	gh.snap.CIStatus = "success"
	gh.snap.CISummary = "CI: success"
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(85*time.Second)); n != 1 || panel.calls != 1 {
		t.Fatalf("expected review to proceed once CI succeeded, got n=%d calls=%d", n, panel.calls)
	}
}

func TestPRReviewGateHumanFeedbackAutoRebaseAndStaleSweeper(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.PRReviewers = []string{"reviewer_alice"}
	wl.PRCoAuthor = "Acme Agent Team <agent@example.com>"
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "pr_human_loop.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	cr := &fakeCloudRunFeedbackAndBackup{results: make(map[string][]byte)}
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	gh := &fakePRGitHub{
		snap: builder.PRSnapshot{
			Owner:          "acme",
			Repo:           "ghostteam",
			Number:         42,
			URL:            "https://github.com/acme/ghostteam/pull/42",
			Title:          "Add rate limit header",
			State:          "open",
			MergeableState: "clean",
			UpdatedAt:      t0,
			Author:         "acme-agent-team[bot]",
			HeadRef:        "agent/pr-42",
			HeadSHA:        "sha_initial",
			Diff:           "+w.Header().Set(\"X-RateLimit\", \"10\")",
			CIStatus:       "success",
		},
	}
	panel := &fakePRReviewPanel{
		results: []PRDiffReviewResult{{
			Reviews: []PRPersonaVerdict{
				{Persona: "architect_security", Score: 0.93, Verdict: "approve", Findings: "Clean."},
				{Persona: "simplicity_roi", Score: 0.92, Verdict: "approve", Findings: "Small diff."},
				{Persona: "product_operator", Score: 0.91, Verdict: "approve", Findings: "Clear PR."},
			},
			Decision: "recommend_approve",
			Summary:  "Ready for human merge.",
		}},
	}
	orch := New(Dependencies{
		Whitelist:  wl,
		Store:      st,
		Policy:     pol,
		Telegram:   tg,
		CloudRun:   cr,
		PRGitHub:   gh,
		PRReviewer: panel,
	})
	ctx := context.Background()

	if !orch.EnqueuePRForReview(ctx, "acme/ghostteam", "Add rate limit header", "agent/pr-42", gh.snap.URL, "t1", "summary", t0) {
		t.Fatal("EnqueuePRForReview failed")
	}
	// 1. Blind 3-persona GO transitions PR to awaiting_human instead of dropping it.
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(2*time.Minute)); n != 1 {
		t.Fatalf("expected 1 PR promoted to awaiting_human, got %d", n)
	}
	if !orch.hasQueuedPRReviewForRepo(ctx, "acme/ghostteam") {
		t.Fatal("expected PR to remain tracked in awaiting_human stage")
	}

	// 2. Human reviewer requests a change -> dispatches Cloud Run human-feedback fix worker.
	gh.snap.Comments = append(gh.snap.Comments, builder.PRComment{
		ID:        901,
		Author:    "reviewer_alice",
		State:     "CHANGES_REQUESTED",
		Path:      "internal/app/app.go",
		Line:      120,
		Body:      "Rename header to X-RateLimit-Remaining and add a unit test.",
		CreatedAt: t0.Add(10 * time.Minute),
	})
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(11*time.Minute)); n != 1 {
		t.Fatalf("expected human feedback fix dispatch, got n=%d", n)
	}
	if len(cr.dispatched) != 1 || !strings.Contains(cr.dispatched[0].PayloadJSON, `"submode":"human_feedback"`) {
		t.Fatalf("expected human_feedback dispatch, got %+v", cr.dispatched)
	}

	// 3. Worker pushes new SHA with green CI -> verifies push and resumes awaiting_human.
	gh.snap.HeadSHA = "sha_after_human_fix"
	gh.snap.CIStatus = "success"
	gh.snap.UpdatedAt = t0.Add(15 * time.Minute)
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(15*time.Minute)); n != 1 {
		t.Fatalf("expected follow-up push verification, got n=%d", n)
	}

	// 4. Base branch diverges causing merge conflict ("dirty") -> dispatches auto-rebase worker.
	gh.snap.MergeableState = "dirty"
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(20*time.Minute)); n != 1 {
		t.Fatalf("expected auto-rebase dispatch, got n=%d", n)
	}
	if len(cr.dispatched) != 2 || !strings.Contains(cr.dispatched[1].PayloadJSON, `"submode":"auto_rebase"`) {
		t.Fatalf("expected auto_rebase dispatch, got %+v", cr.dispatched)
	}

	// Complete rebase push.
	gh.snap.HeadSHA = "sha_after_rebase"
	gh.snap.MergeableState = "clean"
	gh.snap.UpdatedAt = t0.Add(25 * time.Minute)
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(25*time.Minute)); n != 1 {
		t.Fatalf("expected rebase push verification, got n=%d", n)
	}

	// 5. After 8 days untouched, stale PR sweeper auto-closes cleanly.
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(8*24*time.Hour)); n != 1 || gh.closed != 1 {
		t.Fatalf("expected stale PR auto-closed after 8 days, got n=%d closed=%d", n, gh.closed)
	}
	if orch.hasQueuedPRReviewForRepo(ctx, "acme/ghostteam") {
		t.Fatal("closed stale PR must be removed from queue")
	}
}

func TestPRReviewGatePerPRSpendCapHaltsFurtherAutoDispatches(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.PRReviewers = []string{"reviewer_alice"}
	st, err := store.Open(filepath.Join(t.TempDir(), "pr_spend_cap.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	queue := []trackedPRReview{{
		Repo:                "acme/ghostteam",
		Owner:               "acme",
		RepoName:            "ghostteam",
		PRNumber:            77,
		PRURL:               "https://github.com/acme/ghostteam/pull/77",
		Branch:              "agent/pr-77",
		Stage:               "awaiting_human",
		ReadyForHumanAt:     t0,
		LastReviewedSHA:     "sha_77",
		LastHumanFeedbackAt: t0,
		EstimatedSpendUSD:   24.90, // Next $0.45 worker dispatch exceeds $25.00 cap.
	}}
	b, _ := json.Marshal(queue)
	_ = st.SetRuntimeValue(context.Background(), prReviewGateQueueKey, string(b))

	gh := &fakePRGitHub{
		snap: builder.PRSnapshot{
			Owner:          "acme",
			Repo:           "ghostteam",
			Number:         77,
			URL:            "https://github.com/acme/ghostteam/pull/77",
			State:          "open",
			MergeableState: "dirty",
			UpdatedAt:      t0,
			Author:         "acme-agent-team[bot]",
			HeadRef:        "agent/pr-77",
			HeadSHA:        "sha_77",
			CIStatus:       "success",
		},
	}
	cr := &fakeCloudRunFeedbackAndBackup{results: make(map[string][]byte)}
	orch := New(Dependencies{
		Whitelist:  wl,
		Store:      st,
		Policy:     policy.New(wl, st),
		Telegram:   &fakeTG{pol: policy.New(wl, st), store: st},
		CloudRun:   cr,
		PRGitHub:   gh,
		PRReviewer: &fakePRReviewPanel{},
	})

	_ = orch.ReconcileOpenPRReviews(context.Background(), t0.Add(5*time.Minute))
	if len(cr.dispatched) != 0 {
		t.Fatalf("expected 0 worker dispatches over $25.00 per-PR spend cap, got %d", len(cr.dispatched))
	}
	if len(gh.comments) != 1 || !strings.Contains(gh.comments[0], "Per-PR Automation Cap Reached") {
		t.Fatalf("expected single spend-cap notice comment, got %+v", gh.comments)
	}
}

type fakePRGitHubWithBodyUpdater struct {
	*fakePRGitHub
	bodyUpdates   []string
	readyPromoted []string
	activeLabels  map[string]bool
	labelHistory  []string
}

func (f *fakePRGitHubWithBodyUpdater) UpdatePullRequestBody(_ context.Context, _, _ string, _ int, body string) error {
	f.bodyUpdates = append(f.bodyUpdates, body)
	f.snap.Body = body
	return nil
}

func (f *fakePRGitHubWithBodyUpdater) MarkPullRequestReady(_ context.Context, _, _ string, _ int, nodeID string) error {
	f.readyPromoted = append(f.readyPromoted, nodeID)
	f.snap.Draft = false
	return nil
}

func (f *fakePRGitHubWithBodyUpdater) AddIssueLabels(_ context.Context, _, _ string, _ int, labels []string) error {
	if f.activeLabels == nil {
		f.activeLabels = make(map[string]bool)
	}
	for _, l := range labels {
		f.activeLabels[l] = true
		f.labelHistory = append(f.labelHistory, "+"+l)
	}
	return nil
}

func (f *fakePRGitHubWithBodyUpdater) RemoveIssueLabel(_ context.Context, _, _ string, _ int, label string) error {
	if f.activeLabels != nil {
		delete(f.activeLabels, label)
	}
	return nil
}

func TestUpsertPRStatusBlockIdempotent(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(5 * time.Minute)
	authorBody := "## 1. Why\nFix race condition.\n\n## 2. Before and After\n- Clean locking.\n\nCloses #6"

	block1 := RenderPRStatusBlock(PRMergeStatus{
		Verdict:   "🔧 Fix Round 1 of 2 Dispatched",
		HeadSHA:   "1111111aaaaaaa",
		CIStatus:  "failure",
		CISummary: "test: failure",
		Scores:    "Architect and Security: 🔧 0.72",
		UpdatedAt: t0,
	})
	first := UpsertPRStatusBlock(authorBody, block1)
	if !strings.HasPrefix(first, prStatusBlockStart) {
		t.Fatalf("expected status block at top of PR body, got:\n%s", first)
	}
	if !strings.HasSuffix(first, authorBody) {
		t.Fatalf("expected original author body preserved verbatim, got:\n%s", first)
	}

	// Repeating the same block is strictly idempotent.
	if again := UpsertPRStatusBlock(first, block1); again != first {
		t.Fatalf("expected idempotent upsert:\ngot:  %q\nwant: %q", again, first)
	}

	// Replacing with Round 2 GO status updates the top block and keeps author body untouched.
	block2 := RenderPRStatusBlock(PRMergeStatus{
		Verdict:    "✅ GO for Merge (Round 2)",
		HeadSHA:    "2222222bbbbbbb",
		CIStatus:   "success",
		Scores:     "Architect and Security: ✅ 0.94",
		PreviewURL: "https://pr-42---svc.a.run.app",
		UpdatedAt:  t1,
	})
	second := UpsertPRStatusBlock(first, block2)
	if strings.Count(second, prStatusBlockStart) != 1 || strings.Count(second, prStatusBlockEnd) != 1 {
		t.Fatalf("expected exactly one status block marker pair, got:\n%s", second)
	}
	if !strings.Contains(second, "`2222222`") || !strings.Contains(second, "https://pr-42---svc.a.run.app") {
		t.Fatalf("expected updated commit SHA and preview URL, got:\n%s", second)
	}
	if strings.Contains(second, "`1111111`") {
		t.Fatalf("expected stale Round 1 SHA to be replaced, got:\n%s", second)
	}
	if !strings.HasSuffix(second, authorBody) {
		t.Fatalf("expected original author body preserved after replacement, got:\n%s", second)
	}
}

func TestUpsertPRStatusBlockMarkerEdgeCasesAndTableEscaping(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	// 1. Markdown table cells escape pipes and replace newlines with spaces.
	rendered := RenderPRStatusBlock(PRMergeStatus{
		Verdict:    "Fix | Round 1\nof 2",
		HeadSHA:    "abc1234deadbeef",
		CIStatus:   "failure",
		CISummary:  "lint | test\r\nfailed",
		Scores:     "Arch: 0.74 | Simp: 0.85\nProd: 0.94",
		PreviewURL: "https://example.com/pr?a=1|b=2\n",
		UpdatedAt:  t0,
	})
	if !strings.Contains(rendered, `| **Verdict** | Fix \| Round 1 of 2 |`) {
		t.Fatalf("expected escaped verdict cell, got:\n%s", rendered)
	}
	if !strings.Contains(rendered, `| **CI** | ❌ failure (lint \| test failed) |`) {
		t.Fatalf("expected escaped CI cell, got:\n%s", rendered)
	}
	if !strings.Contains(rendered, `| **3-Persona Scores** | Arch: 0.74 \| Simp: 0.85 Prod: 0.94 |`) {
		t.Fatalf("expected escaped scores cell, got:\n%s", rendered)
	}
	if !strings.Contains(rendered, `| **Live Preview** | https://example.com/pr?a=1\|b=2 |`) {
		t.Fatalf("expected escaped preview URL cell, got:\n%s", rendered)
	}

	// 2. Inline marker mentions in author prose are never clobbered.
	proseBody := "## 1. Why\nUse " + prStatusBlockStart + " and " + prStatusBlockEnd + " markers inline.\n"
	block1 := RenderPRStatusBlock(PRMergeStatus{Verdict: "Round 1", HeadSHA: "1111111", CIStatus: "pending", UpdatedAt: t0})
	block2 := RenderPRStatusBlock(PRMergeStatus{Verdict: "Round 2", HeadSHA: "2222222", CIStatus: "success", UpdatedAt: t0.Add(time.Minute)})

	upserted1 := UpsertPRStatusBlock(proseBody, block1)
	if !strings.HasSuffix(upserted1, proseBody) {
		t.Fatalf("expected inline marker prose preserved on initial upsert, got:\n%s", upserted1)
	}
	upserted2 := UpsertPRStatusBlock(upserted1, block2)
	if !strings.HasSuffix(upserted2, proseBody) {
		t.Fatalf("expected inline marker prose preserved on replacement, got:\n%s", upserted2)
	}
	if strings.Contains(upserted2, "Round 1") || !strings.Contains(upserted2, "Round 2") {
		t.Fatalf("expected top block replaced cleanly, got:\n%s", upserted2)
	}

	// 3. Out-of-order stray end marker before a valid block does not duplicate blocks.
	strayEndBody := prStatusBlockEnd + "\n\n" + block1 + "\n\n## Author\nKeep me."
	replaced := UpsertPRStatusBlock(strayEndBody, block2)
	if strings.Contains(replaced, "Round 1") || !strings.Contains(replaced, "Round 2") {
		t.Fatalf("expected valid block after stray end marker to be replaced, got:\n%s", replaced)
	}
	if strings.Count(replaced, prStatusBlockStart) != 1 {
		t.Fatalf("expected exactly one start marker after replacement, got:\n%s", replaced)
	}
	if !strings.HasSuffix(replaced, "## Author\nKeep me.") {
		t.Fatalf("expected author text preserved after stray-end replacement, got:\n%s", replaced)
	}
}

func TestPRReviewGateMaintainsLiveStatusBlockAcrossLifecycle(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.PRReviewers = []string{"alice"}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "pr_status_lifecycle.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	authorBody := "## 1. Why\nOriginal author description.\n\nCloses #6"
	gh := &fakePRGitHubWithBodyUpdater{
		fakePRGitHub: &fakePRGitHub{
			snap: builder.PRSnapshot{
				Owner:     "acme",
				Repo:      "ghostteam",
				Number:    42,
				URL:       "https://github.com/acme/ghostteam/pull/42",
				Title:     "Maintain live Merge Status block",
				Body:      authorBody,
				State:     "open",
				Author:    "acme-agent-team[bot]",
				HeadRef:   "agent/pr-42",
				HeadSHA:   "aaaaaaa1111111",
				CIStatus:  "success",
				CISummary: "test: success",
			},
		},
	}
	panel := &fakePRReviewPanel{
		results: []PRDiffReviewResult{
			{
				Reviews: []PRPersonaVerdict{
					{Persona: "architect_security", Score: 0.72, Verdict: "request_changes", Findings: "Add nil guard."},
					{Persona: "simplicity_roi", Score: 0.88, Verdict: "approve", Findings: "Clean."},
					{Persona: "product_operator", Score: 0.85, Verdict: "approve", Findings: "Clear."},
				},
				Decision:        "request_fix",
				Summary:         "Add nil guard before merge.",
				FixInstructions: "Add nil guard.",
			},
			{
				Reviews: []PRPersonaVerdict{
					{Persona: "architect_security", Score: 0.94, Verdict: "approve", Findings: "Nil guard verified."},
					{Persona: "simplicity_roi", Score: 0.91, Verdict: "approve", Findings: "Minimal diff."},
					{Persona: "product_operator", Score: 0.92, Verdict: "approve", Findings: "Ready."},
				},
				Decision: "recommend_approve",
				Summary:  "All checks green.",
			},
		},
	}
	cr := &fakeCloudRunFeedbackAndBackup{results: make(map[string][]byte)}
	orch := New(Dependencies{
		Whitelist:  wl,
		Store:      st,
		Policy:     policy.New(wl, st),
		Telegram:   &fakeTG{pol: policy.New(wl, st), store: st},
		CloudRun:   cr,
		PRGitHub:   gh,
		PRReviewer: panel,
	})
	ctx := context.Background()

	if !orch.EnqueuePRForReview(ctx, "acme/ghostteam", gh.snap.Title, gh.snap.HeadRef, gh.snap.URL, "task-42", "summary", t0) {
		t.Fatalf("EnqueuePRForReview failed")
	}
	if len(gh.bodyUpdates) != 1 || !strings.Contains(gh.snap.Body, "> [!WARNING]") || !strings.Contains(gh.snap.Body, "Pending CI and 3-Persona Review") {
		t.Fatalf("expected initial enqueue status block with WARNING banner, got updates=%d body:\n%s", len(gh.bodyUpdates), gh.snap.Body)
	}

	// Round 1: request_fix -> status block updated with Fix Round 1 and commit aaaaaaa.
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(2*time.Minute)); n != 1 {
		t.Fatalf("expected 1 processed PR in round 1, got %d", n)
	}
	if len(gh.bodyUpdates) != 2 {
		t.Fatalf("expected 2 PR body updates after round 1, got %d", len(gh.bodyUpdates))
	}
	if !strings.Contains(gh.snap.Body, "Fix Round 1 of 2 Dispatched") || !strings.Contains(gh.snap.Body, "`aaaaaaa`") || !strings.Contains(gh.snap.Body, "AUTO-FIX IN PROGRESS") {
		t.Fatalf("unexpected round 1 status block:\n%s", gh.snap.Body)
	}
	if !strings.HasSuffix(gh.snap.Body, authorBody) {
		t.Fatalf("expected author body preserved after round 1:\n%s", gh.snap.Body)
	}

	// Round 2: new commit bbbbbbb -> recommend_approve replaces status block cleanly with green GOLD banner.
	gh.snap.HeadSHA = "bbbbbbb2222222"
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(6*time.Minute)); n != 1 {
		t.Fatalf("expected 1 processed PR in round 2, got %d", n)
	}
	if len(gh.bodyUpdates) != 3 {
		t.Fatalf("expected 3 PR body updates after round 2, got %d", len(gh.bodyUpdates))
	}
	if !strings.Contains(gh.snap.Body, "GO for Merge (Round 2)") || !strings.Contains(gh.snap.Body, "`bbbbbbb`") || !strings.Contains(gh.snap.Body, "> [!TIP]") || !strings.Contains(gh.snap.Body, "GOLD: READY TO MERGE") {
		t.Fatalf("unexpected round 2 status block:\n%s", gh.snap.Body)
	}
	if strings.Count(gh.snap.Body, prStatusBlockStart) != 1 || !strings.HasSuffix(gh.snap.Body, authorBody) {
		t.Fatalf("expected single status block and preserved author body:\n%s", gh.snap.Body)
	}

	// Stale close after 7 days updates status block to Closed (Stale after 7d) with red CAUTION banner.
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(8*24*time.Hour)); n != 1 {
		t.Fatalf("expected 1 processed PR on stale close, got %d", n)
	}
	if len(gh.bodyUpdates) != 4 || !strings.Contains(gh.snap.Body, "Closed (Stale after 7d)") || !strings.Contains(gh.snap.Body, "> [!CAUTION]") {
		t.Fatalf("expected stale-closed status block update with CAUTION banner, got updates=%d body:\n%s", len(gh.bodyUpdates), gh.snap.Body)
	}
}

func TestPRReviewGateDraftUntilGOAndWorkflowLabels(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.PRReviewers = []string{"alice"}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "pr_draft_until_go.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	t0 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	gh := &fakePRGitHubWithBodyUpdater{
		fakePRGitHub: &fakePRGitHub{
			snap: builder.PRSnapshot{
				NodeID:    "PR_kwDOdraft99",
				Owner:     "acme",
				Repo:      "ghostteam",
				Number:    99,
				URL:       "https://github.com/acme/ghostteam/pull/99",
				Title:     "Promote Draft PR only on GO",
				Body:      "## 1. Why\nReduce premature merge risk.",
				State:     "open",
				Draft:     true,
				Author:    "acme-agent-team[bot]",
				HeadRef:   "agent/pr-99",
				HeadSHA:   "1111111aaaa",
				CIStatus:  "success",
				CISummary: "test: success",
			},
		},
	}
	panel := &fakePRReviewPanel{
		results: []PRDiffReviewResult{
			{
				Reviews: []PRPersonaVerdict{
					{Persona: "architect_security", Score: 0.70, Verdict: "request_changes", Findings: "Missing bounds check."},
					{Persona: "simplicity_roi", Score: 0.88, Verdict: "approve", Findings: "Clean."},
					{Persona: "product_operator", Score: 0.86, Verdict: "approve", Findings: "Clear."},
				},
				Decision:        "request_fix",
				Summary:         "Add bounds check.",
				FixInstructions: "Add bounds check.",
			},
			{
				Reviews: []PRPersonaVerdict{
					{Persona: "architect_security", Score: 0.94, Verdict: "approve", Findings: "Bounds check verified."},
					{Persona: "simplicity_roi", Score: 0.92, Verdict: "approve", Findings: "Focused."},
					{Persona: "product_operator", Score: 0.93, Verdict: "approve", Findings: "Ready."},
				},
				Decision: "recommend_approve",
				Summary:  "All checks passed.",
			},
		},
	}
	cr := &fakeCloudRunFeedbackAndBackup{results: make(map[string][]byte)}
	orch := New(Dependencies{
		Whitelist:  wl,
		Store:      st,
		Policy:     policy.New(wl, st),
		Telegram:   &fakeTG{pol: policy.New(wl, st), store: st},
		CloudRun:   cr,
		PRGitHub:   gh,
		PRReviewer: panel,
	})
	ctx := context.Background()

	// 1. Enqueue Draft PR -> ai-reviewing label applied, human reviewer notification deferred while Draft.
	if !orch.EnqueuePRForReview(ctx, "acme/ghostteam", gh.snap.Title, gh.snap.HeadRef, gh.snap.URL, "task-99", "summary", t0) {
		t.Fatalf("EnqueuePRForReview failed")
	}
	if len(gh.requested) != 0 {
		t.Fatalf("expected human reviewer request deferred while PR is Draft, got %+v", gh.requested)
	}
	if !gh.activeLabels[prStatusLabelReviewing] || gh.activeLabels[prStatusLabelReady] {
		t.Fatalf("expected only ai-reviewing label on enqueue, got %+v", gh.activeLabels)
	}

	// 2. Round 1 request_fix -> stays Draft, swaps label to ai-fixing, Coordinator comment shows amber WARNING cue.
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(2*time.Minute)); n != 1 {
		t.Fatalf("expected round 1 processed, got %d", n)
	}
	if !gh.snap.Draft || len(gh.readyPromoted) != 0 || len(gh.requested) != 0 {
		t.Fatalf("expected PR to stay Draft with no reviewer ping during fix round, draft=%v promoted=%v req=%v", gh.snap.Draft, gh.readyPromoted, gh.requested)
	}
	if !gh.activeLabels[prStatusLabelFixing] || gh.activeLabels[prStatusLabelReviewing] || gh.activeLabels[prStatusLabelReady] {
		t.Fatalf("expected only ai-fixing label during fix round, got %+v", gh.activeLabels)
	}
	lastCoordR1 := gh.comments[len(gh.comments)-1]
	if !strings.Contains(lastCoordR1, "> [!WARNING]") || !strings.Contains(lastCoordR1, "DO NOT MERGE YET: AUTO-FIX IN PROGRESS") {
		t.Fatalf("expected amber WARNING visual cue in Round 1 coordinator comment, got:\n%s", lastCoordR1)
	}

	// 3. Round 2 GO -> promotes Draft PR to Ready for Review, requests alice, swaps label to ready-to-merge, posts green TIP cue.
	gh.snap.HeadSHA = "2222222bbbb"
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(6*time.Minute)); n != 1 {
		t.Fatalf("expected round 2 GO processed, got %d", n)
	}
	if gh.snap.Draft || len(gh.readyPromoted) != 1 || gh.readyPromoted[0] != "PR_kwDOdraft99" {
		t.Fatalf("expected Draft PR promoted via GraphQL on GO, draft=%v promoted=%v", gh.snap.Draft, gh.readyPromoted)
	}
	if len(gh.requested) != 1 || len(gh.requested[0]) != 1 || gh.requested[0][0] != "alice" {
		t.Fatalf("expected alice requested as reviewer on GO promotion, got %+v", gh.requested)
	}
	if !gh.activeLabels[prStatusLabelReady] || gh.activeLabels[prStatusLabelFixing] || gh.activeLabels[prStatusLabelReviewing] {
		t.Fatalf("expected only ready-to-merge label on GO, got %+v", gh.activeLabels)
	}
	lastCoordR2 := gh.comments[len(gh.comments)-1]
	if !strings.Contains(lastCoordR2, "> [!TIP]") || !strings.Contains(lastCoordR2, "GOLD: READY TO MERGE") {
		t.Fatalf("expected green TIP GOLD visual cue in Round 2 coordinator comment, got:\n%s", lastCoordR2)
	}

	// 4. Merging the PR clears all GhostTeam workflow labels cleanly.
	gh.snap.State = "closed"
	gh.snap.Merged = true
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(10*time.Minute)); n != 1 {
		t.Fatalf("expected merged PR reconciliation, got %d", n)
	}
	if len(gh.activeLabels) != 0 {
		t.Fatalf("expected all PR workflow labels cleared on merge, got %+v", gh.activeLabels)
	}
}

func TestCleanTelegramSnippetStripsRawMarkdown(t *testing.T) {
	t.Parallel()

	raw := "Resolved issue `acme/ghostteam#9` by enforcing the no-orphan rule.\n\n### Summary of Changes\n- **`internal/vertex/compiler.go`**: Updated `CompileKnowledge` prompt.\n- See [docs](https://example.com/docs)."
	got := cleanTelegramSnippet(raw, 280)
	if strings.Contains(got, "`") || strings.Contains(got, "###") || strings.Contains(got, "**") {
		t.Fatalf("raw Markdown leaked into Telegram snippet: %q", got)
	}
	want := "Resolved issue acme/ghostteam#9 by enforcing the no-orphan rule."
	if got != want {
		t.Fatalf("unexpected cleaned snippet:\ngot:  %q\nwant: %q", got, want)
	}

	rawNoLead := "### Summary\n- **`a.go`**: Fixed [bug](https://example.com) in `run()`."
	got2 := cleanTelegramSnippet(rawNoLead, 280)
	if strings.Contains(got2, "`") || strings.Contains(got2, "###") || strings.Contains(got2, "**") || strings.Contains(got2, "https://example.com") {
		t.Fatalf("raw Markdown leaked in heading-first snippet: %q", got2)
	}
	if !strings.Contains(got2, "Fixed bug in run().") {
		t.Fatalf("expected clean prose preserved, got %q", got2)
	}
}

func TestPRReviewGateAutoRebaseBudgetAndTimeoutRetry(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	wl.PRReviewers = []string{"reviewer_alice"}
	st, err := store.Open(filepath.Join(t.TempDir(), "pr_rebase_retry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	queue := []trackedPRReview{{
		Repo:            "acme/ghostteam",
		Owner:           "acme",
		RepoName:        "ghostteam",
		PRNumber:        34,
		PRURL:           "https://github.com/acme/ghostteam/pull/34",
		Branch:          "agent/dev-34",
		Stage:           "awaiting_human",
		ReadyForHumanAt: t0,
		LastReviewedSHA: "sha_dirty_1",
	}}
	b, _ := json.Marshal(queue)
	_ = st.SetRuntimeValue(context.Background(), prReviewGateQueueKey, string(b))

	gh := &fakePRGitHubWithBodyUpdater{
		fakePRGitHub: &fakePRGitHub{
			snap: builder.PRSnapshot{
				Owner:          "acme",
				Repo:           "ghostteam",
				Number:         34,
				URL:            "https://github.com/acme/ghostteam/pull/34",
				State:          "open",
				MergeableState: "dirty",
				UpdatedAt:      t0,
				Author:         "acme-agent-team[bot]",
				HeadRef:        "agent/dev-34",
				HeadSHA:        "sha_dirty_1",
				CIStatus:       "success",
			},
		},
	}
	cr := &fakeCloudRunFeedbackAndBackup{results: make(map[string][]byte)}
	orch := New(Dependencies{
		Whitelist:  wl,
		Store:      st,
		Policy:     policy.New(wl, st),
		Telegram:   &fakeTG{pol: policy.New(wl, st), store: st},
		CloudRun:   cr,
		PRGitHub:   gh,
		PRReviewer: &fakePRReviewPanel{},
	})

	ctx := context.Background()
	// 1. Initial dirty state dispatches auto_rebase with max_turns=25.
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(1*time.Minute)); n != 1 {
		t.Fatalf("expected initial auto-rebase dispatch, got %d", n)
	}
	if len(cr.dispatched) != 1 || !strings.Contains(cr.dispatched[0].PayloadJSON, `"max_turns":25`) {
		t.Fatalf("expected auto_rebase dispatch with max_turns=25, got %+v", cr.dispatched)
	}

	// 2. Worker times out after prReviewFixWaitMax without pushing -> clears LastRebasedSHA for one retry.
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(30*time.Minute)); n != 1 {
		t.Fatalf("expected timeout recovery work item, got %d", n)
	}
	// Next tick dispatches the retry.
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(31*time.Minute)); n != 1 {
		t.Fatalf("expected retry auto-rebase dispatch, got %d", n)
	}
	if len(cr.dispatched) != 2 {
		t.Fatalf("expected 2 total auto-rebase dispatches after retry, got %d", len(cr.dispatched))
	}

	// 3. Second worker also times out -> surfaces Auto-Rebase Needs Human Attention and stops retrying.
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(60*time.Minute)); n != 1 {
		t.Fatalf("expected exhausted retry status update, got %d", n)
	}
	if !strings.Contains(gh.snap.Body, "Auto-Rebase Needs Human Attention") {
		t.Fatalf("expected human attention verdict in PR body, got:\n%s", gh.snap.Body)
	}
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(65*time.Minute)); n != 0 || len(cr.dispatched) != 2 {
		t.Fatalf("expected no further auto-rebase retries after cap, got n=%d dispatched=%d", n, len(cr.dispatched))
	}

	// 4. Manual rebase push lands after FixDispatchedAt cleared -> waits for pending CI, then restores green GOLD banner.
	gh.snap.HeadSHA = "sha_manual_rebased"
	gh.snap.MergeableState = "clean"
	gh.snap.CIStatus = "pending"
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(70*time.Minute)); n != 0 {
		t.Fatalf("expected reconciliation to wait while manual push CI is pending, got %d", n)
	}
	gh.snap.CIStatus = "success"
	if n := orch.ReconcileOpenPRReviews(ctx, t0.Add(75*time.Minute)); n != 1 {
		t.Fatalf("expected manual follow-up push verified once CI passed, got %d", n)
	}
	if !strings.Contains(gh.snap.Body, "GOLD: Follow-Up Push Verified") {
		t.Fatalf("expected green GOLD follow-up banner in PR body, got:\n%s", gh.snap.Body)
	}
}
