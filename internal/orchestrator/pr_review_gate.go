package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/store"
)

const (
	prReviewGateQueueKey   = "pr_review_gate_queue"
	prReviewCIWaitMax      = 20 * time.Minute
	prReviewCIRegisterWait = 90 * time.Second
	prReviewGeminiNudgeAt  = 1 * time.Minute
	prReviewGeminiWaitMax  = 4 * time.Minute
	prReviewFixWaitMax     = 25 * time.Minute
	prReviewMaxFixRounds   = 2
	prReviewMinPassScore   = 0.80
	prReviewMildDissentMin = 0.65
)

type trackedPRReview struct {
	Repo            string    `json:"repo"`
	Owner           string    `json:"owner"`
	RepoName        string    `json:"repo_name"`
	PRNumber        int       `json:"pr_number"`
	PRURL           string    `json:"pr_url"`
	Title           string    `json:"title"`
	Branch          string    `json:"branch"`
	TaskID          string    `json:"task_id"`
	Summary         string    `json:"summary"`
	EnqueuedAt      time.Time `json:"enqueued_at"`
	GeminiNudged    bool      `json:"gemini_nudged,omitempty"`
	FixRounds       int       `json:"fix_rounds,omitempty"`
	LastReviewedSHA string    `json:"last_reviewed_sha,omitempty"`
	LastSeenSHA     string    `json:"last_seen_sha,omitempty"`
	LastSHASeenAt   time.Time `json:"last_sha_seen_at,omitempty"`
	FixDispatchedAt time.Time `json:"fix_dispatched_at,omitempty"`
}

func (o *Orchestrator) prReviewPanel() PRReviewPanel {
	if o.prReviewer != nil {
		return o.prReviewer
	}
	if p, ok := o.compiler.(PRReviewPanel); ok {
		return p
	}
	return nil
}

// EnqueuePRForReview registers a newly opened Ready-for-Review PR into the 1-round multi-persona GitHub PR review gate,
// requests configured human reviewers (skipping self-author safely), and records the handoff trajectory.
func (o *Orchestrator) EnqueuePRForReview(ctx context.Context, repo, title, branch, prURL, taskID, summary string, now time.Time) bool {
	owner, repoName, number, ok := builder.ParsePRURL(prURL)
	if !ok {
		return false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	canonicalRepo := owner + "/" + repoName
	if strings.TrimSpace(repo) == "" {
		repo = canonicalRepo
	}

	var queue []trackedPRReview
	if raw, exists, _ := o.store.GetRuntimeValue(ctx, prReviewGateQueueKey); exists && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &queue)
	}
	for _, item := range queue {
		if strings.EqualFold(item.Owner, owner) && strings.EqualFold(item.RepoName, repoName) && item.PRNumber == number {
			return true
		}
	}

	// Best-effort reviewer assignment when configured (skips PR author automatically so PAT-authored PRs never 422).
	if o.prGitHub != nil && len(o.wl.PRReviewers) > 0 {
		author := ""
		if snap, err := o.prGitHub.GetPullRequest(ctx, owner, repoName, number); err == nil {
			author = snap.Author
			if strings.TrimSpace(branch) == "" {
				branch = snap.HeadRef
			}
			if strings.TrimSpace(title) == "" {
				title = snap.Title
			}
		}
		if requested, err := o.prGitHub.RequestReviewers(ctx, owner, repoName, number, author, o.wl.PRReviewers); err != nil {
			o.log.Warn("github request reviewers warning", "repo", canonicalRepo, "pr", number, "err", err)
		} else if len(requested) > 0 {
			o.log.Info("requested github PR reviewers", "repo", canonicalRepo, "pr", number, "reviewers", requested)
		}
	}

	queue = append(queue, trackedPRReview{
		Repo:       canonicalRepo,
		Owner:      owner,
		RepoName:   repoName,
		PRNumber:   number,
		PRURL:      strings.TrimSpace(prURL),
		Title:      strings.TrimSpace(title),
		Branch:     strings.TrimSpace(branch),
		TaskID:     strings.TrimSpace(taskID),
		Summary:    truncateRunes(strings.TrimSpace(summary), 900),
		EnqueuedAt: now.UTC(),
	})
	if b, err := json.Marshal(queue); err == nil {
		_ = o.store.SetRuntimeValue(ctx, prReviewGateQueueKey, string(b))
	}

	var primaryAdminID int64
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		primaryAdminID = admins[0].TelegramID
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:    primaryAdminID,
		EventType:  "pr_opened_awaiting_review",
		BeforeText: fmt.Sprintf("%s #%d: %s", canonicalRepo, number, truncateRunes(title, 80)),
		AfterText:  fmt.Sprintf("Waiting for CI + Gemini Code Assist + 3-Persona Diff Review on %s", prURL),
		Decision:   "awaiting_pr_review_gate",
	})
	return true
}

func (o *Orchestrator) hasQueuedPRReviewForRepo(ctx context.Context, repo string) bool {
	raw, exists, _ := o.store.GetRuntimeValue(ctx, prReviewGateQueueKey)
	if !exists || strings.TrimSpace(raw) == "" {
		return false
	}
	var queue []trackedPRReview
	if json.Unmarshal([]byte(raw), &queue) != nil {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(repo))
	for _, item := range queue {
		if strings.ToLower(strings.TrimSpace(item.Repo)) == target {
			return true
		}
	}
	return false
}

// ReconcileOpenPRReviews inspects open autonomous PRs in pr_review_gate_queue, waits cleanly for GitHub Actions CI
// and optional Gemini Code Assist feedback, runs the 3-persona diff review panel, posts one consolidated GitHub review
// comment, dispatches at most 1 fix-up round if needed, closes agent-rejected PRs, and escalates only pre-vetted
// CI-green PRs to the human dashboard and admin alert.
func (o *Orchestrator) ReconcileOpenPRReviews(ctx context.Context, now time.Time) int {
	o.prGateMu.Lock()
	defer o.prGateMu.Unlock()
	panel := o.prReviewPanel()
	if o.prGitHub == nil || panel == nil {
		return 0
	}
	raw, exists, err := o.store.GetRuntimeValue(ctx, prReviewGateQueueKey)
	if err != nil || !exists || strings.TrimSpace(raw) == "" {
		return 0
	}
	var queue []trackedPRReview
	if err := json.Unmarshal([]byte(raw), &queue); err != nil || len(queue) == 0 {
		return 0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var primaryAdminID int64
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		primaryAdminID = admins[0].TelegramID
	}

	var remaining []trackedPRReview
	processed := 0
	for _, item := range queue {
		snap, gErr := o.prGitHub.GetPullRequest(ctx, item.Owner, item.RepoName, item.PRNumber)
		if gErr != nil {
			o.log.Warn("pr review gate fetch error", "repo", item.Repo, "pr", item.PRNumber, "err", gErr)
			remaining = append(remaining, item)
			continue
		}
		if snap.State != "open" || snap.Merged {
			processed++
			continue
		}
		if strings.TrimSpace(item.Branch) == "" {
			item.Branch = snap.HeadRef
		}
		if strings.TrimSpace(item.Title) == "" {
			item.Title = snap.Title
		}

		// If a fix-up round was dispatched, wait for a new head commit SHA before re-reviewing.
		if item.LastReviewedSHA != "" && snap.HeadSHA == item.LastReviewedSHA {
			if !item.FixDispatchedAt.IsZero() && now.Sub(item.FixDispatchedAt) < prReviewFixWaitMax {
				remaining = append(remaining, item)
				continue
			}
			// Fix-up worker timed out without pushing a new commit -> self-reject cleanly.
			reason := fmt.Sprintf("Auto-fix worker did not push a new commit on branch %s within %d minutes.", item.Branch, int(prReviewFixWaitMax.Minutes()))
			o.rejectAndClosePR(ctx, item, snap, PRDiffReviewResult{
				Decision: "reject",
				Summary:  reason,
			}, primaryAdminID)
			processed++
			continue
		}

		// Track when we first observe a new HeadSHA so GitHub Actions has a short grace window (90s)
		// to register its workflow run before we conclude CI is absent ("none").
		if snap.HeadSHA != "" && snap.HeadSHA != item.LastSeenSHA {
			item.LastSeenSHA = snap.HeadSHA
			item.LastSHASeenAt = now.UTC()
		}

		// Wait for GitHub Actions CI checks while still pending (capped at 20m) or briefly after a fresh push
		// when GitHub Actions has not registered the workflow run yet (capped at 90s).
		ageRef := item.EnqueuedAt
		if !item.FixDispatchedAt.IsZero() && item.FixDispatchedAt.After(ageRef) {
			ageRef = item.FixDispatchedAt
		}
		if snap.CIStatus == "pending" && now.Sub(ageRef) < prReviewCIWaitMax {
			remaining = append(remaining, item)
			continue
		}
		if snap.CIStatus == "none" && !item.LastSHASeenAt.IsZero() && now.Sub(item.LastSHASeenAt) < prReviewCIRegisterWait {
			remaining = append(remaining, item)
			continue
		}

		// Optional Gemini Code Assist grace wait: nudge once at 1m if silent, never deadlock past 4m.
		if o.wl.PRGeminiCodeAssist && len(snap.GeminiComments) == 0 && now.Sub(ageRef) < prReviewGeminiWaitMax {
			if !item.GeminiNudged && now.Sub(ageRef) >= prReviewGeminiNudgeAt {
				if cErr := o.prGitHub.PostIssueComment(ctx, item.Owner, item.RepoName, item.PRNumber, "/gemini review"); cErr != nil {
					o.log.Warn("gemini review nudge comment failed", "repo", item.Repo, "pr", item.PRNumber, "err", cErr)
				} else {
					item.GeminiNudged = true
				}
			}
			remaining = append(remaining, item)
			continue
		}

		geminiText := formatGeminiComments(snap.GeminiComments)
		rawReview, rErr := panel.ReviewPullRequestDiff(ctx, PRDiffReviewRequest{
			Repo:           item.Repo,
			PRNumber:       item.PRNumber,
			PRURL:          snap.URL,
			Title:          snap.Title,
			Body:           snap.Body,
			Diff:           snap.Diff,
			CIStatus:       snap.CIStatus,
			CISummary:      snap.CISummary,
			GeminiComments: geminiText,
			PriorFixRound:  item.FixRounds,
		})
		if rErr != nil {
			o.log.Warn("3-persona pr diff review failed", "repo", item.Repo, "pr", item.PRNumber, "err", rErr)
			remaining = append(remaining, item)
			continue
		}
		review := NormalizePRDiffReview(rawReview, snap.CIStatus, item.FixRounds)
		reviewRound := item.FixRounds + 1
		// Post each blind reviewer's independent comment separately so the PR thread reflects real multi-persona review.
		for _, rv := range review.Reviews {
			personaComment := formatPersonaReviewComment(rv, reviewRound, snap.HeadSHA)
			if pErr := o.prGitHub.PostIssueComment(ctx, item.Owner, item.RepoName, item.PRNumber, personaComment); pErr != nil {
				o.log.Warn("failed posting persona PR review comment", "repo", item.Repo, "pr", item.PRNumber, "persona", rv.Persona, "err", pErr)
			}
		}
		// Post the Master Coordinator's deterministic GO / ITERATE / CLOSE verdict comment after all blind reviewers weigh in.
		coordComment := formatMasterCoordinatorComment(review, snap, reviewRound, item.FixRounds)
		if pErr := o.prGitHub.PostIssueComment(ctx, item.Owner, item.RepoName, item.PRNumber, coordComment); pErr != nil {
			o.log.Warn("failed posting master coordinator PR verdict comment", "repo", item.Repo, "pr", item.PRNumber, "err", pErr)
		}

		switch review.Decision {
		case "recommend_approve":
			o.escalateReviewedPRToHuman(ctx, item, snap, review, primaryAdminID)
			processed++
		case "request_fix":
			if item.FixRounds < prReviewMaxFixRounds && o.cloudrun != nil {
				if fErr := o.dispatchPRFixRound(ctx, item, snap, review, geminiText); fErr != nil {
					o.log.Warn("pr fix-up dispatch failed; closing PR", "repo", item.Repo, "pr", item.PRNumber, "err", fErr)
					o.rejectAndClosePR(ctx, item, snap, review, primaryAdminID)
					processed++
				} else {
					item.FixRounds++
					item.LastReviewedSHA = snap.HeadSHA
					item.FixDispatchedAt = now.UTC()
					item.GeminiNudged = false
					remaining = append(remaining, item)
					processed++
					_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
						ActorID:    primaryAdminID,
						EventType:  "pr_review_fix_dispatched",
						BeforeText: fmt.Sprintf("%s #%d: %s", item.Repo, item.PRNumber, truncateRunes(item.Title, 80)),
						AfterText:  fmt.Sprintf("Round %d auto-fix dispatched on %s (min=%.2f, ci=%s): %s", item.FixRounds, snap.URL, review.MinScore, snap.CIStatus, truncateRunes(review.Summary, 200)),
						Decision:   fmt.Sprintf("fix_round_%d", item.FixRounds),
					})
				}
			} else {
				o.rejectAndClosePR(ctx, item, snap, review, primaryAdminID)
				processed++
			}
		default:
			o.rejectAndClosePR(ctx, item, snap, review, primaryAdminID)
			processed++
		}
	}

	if b, err := json.Marshal(remaining); err == nil {
		_ = o.store.SetRuntimeValue(ctx, prReviewGateQueueKey, string(b))
	}
	return processed
}

// NormalizePRDiffReview computes deterministic server-side quorum and veto outcomes directly in Go from the three
// blind parallel reviewer votes (zero LLM harmonization):
//   - Any hard veto ("reject") -> immediate reject.
//   - Failed CI, architect_security non-approval, or <=1-of-3 approvals -> auto-fix round 1, then reject.
//   - 2-of-3 approvals (with architect_security approving & CI not failing):
//   - Severe non-security dissent (score < 0.65) on round 0 -> auto-fix round 1.
//   - Mild non-security dissent (score >= 0.65) or round 1 -> recommend_approve labeled "2-of-3 Approved with Dissent".
//   - 3-of-3 unanimous approvals with CI not failing -> recommend_approve labeled "3-of-3 Unanimous Approve".
func NormalizePRDiffReview(res PRDiffReviewResult, ciStatus string, priorFixRounds int) PRDiffReviewResult {
	total := len(res.Reviews)
	res.TotalReviewers = total
	if total == 0 {
		res.Decision = "reject"
		res.MinScore = 0
		res.AvgScore = 0
		res.ApproveCount = 0
		res.HardVetoed = true
		res.QuorumLabel = "0-of-0 Approved: Missing Reviews"
		if strings.TrimSpace(res.Summary) == "" {
			res.Summary = "Missing blind 3-persona diff review verdicts."
		}
		return res
	}

	minS := 1.0
	var sum float64
	approveCount := 0
	hardVeto := false
	securityBlocked := false
	minDissentScore := 1.0
	var dissentNotes []string
	var fixItems []string

	for i := range res.Reviews {
		r := &res.Reviews[i]
		if r.Score < 0 {
			r.Score = 0
		}
		if r.Score > 1 {
			r.Score = 1
		}
		if r.Score < minS {
			minS = r.Score
		}
		sum += r.Score
		r.Verdict = strings.ToLower(strings.TrimSpace(r.Verdict))
		switch r.Verdict {
		case "reject":
			hardVeto = true
		case "request_changes":
		case "approve":
			if r.Score < prReviewMinPassScore {
				// Score below approval bar overrides a casual "approve" label.
				r.Verdict = "request_changes"
			}
		default:
			r.Verdict = "request_changes"
		}

		isSec := strings.EqualFold(strings.TrimSpace(r.Persona), "architect_security")
		if r.Verdict == "approve" && r.Score >= prReviewMinPassScore {
			approveCount++
		} else {
			if isSec {
				securityBlocked = true
			}
			if r.Score < minDissentScore {
				minDissentScore = r.Score
			}
			dissentNotes = append(dissentNotes, fmt.Sprintf("%s (%.2f, %s): %s", r.Persona, r.Score, r.Verdict, truncateRunes(strings.TrimSpace(r.Findings), 180)))
			fixNote := strings.TrimSpace(r.FixSuggestions)
			if fixNote == "" {
				fixNote = strings.TrimSpace(r.Findings)
			}
			if fixNote != "" {
				fixItems = append(fixItems, fmt.Sprintf("- [%s] %s", r.Persona, fixNote))
			}
		}
	}

	res.MinScore = minS
	res.AvgScore = sum / float64(total)
	res.ApproveCount = approveCount
	res.HardVetoed = hardVeto
	res.DissentSummary = strings.Join(dissentNotes, "; ")
	if strings.TrimSpace(res.FixInstructions) == "" && len(fixItems) > 0 {
		res.FixInstructions = strings.Join(fixItems, "\n")
	}

	ciFailed := strings.EqualFold(strings.TrimSpace(ciStatus), "failure")
	if hardVeto {
		res.Decision = "reject"
		res.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Hard Veto", approveCount, total)
		if strings.TrimSpace(res.Summary) == "" {
			res.Summary = fmt.Sprintf("Hard veto triggered during blind review: %s", truncateRunes(res.DissentSummary, 220))
		}
		return res
	}

	majorityMin := (total / 2) + 1 // 2-of-3 for 3 reviewers
	if ciFailed || securityBlocked || approveCount < majorityMin {
		if priorFixRounds >= prReviewMaxFixRounds {
			res.Decision = "reject"
			res.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Rejected After Fix Rounds", approveCount, total)
		} else {
			res.Decision = "request_fix"
			if ciFailed {
				res.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: CI Failed, Auto-Fix", approveCount, total)
			} else if securityBlocked {
				res.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Security Blocked, Auto-Fix", approveCount, total)
			} else {
				res.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Below Quorum, Auto-Fix", approveCount, total)
			}
		}
		if strings.TrimSpace(res.Summary) == "" {
			if ciFailed {
				res.Summary = fmt.Sprintf("CI failed (%s) with %d-of-%d blind reviewer approvals.", ciStatus, approveCount, total)
			} else {
				res.Summary = fmt.Sprintf("%s: %s", res.QuorumLabel, truncateRunes(res.DissentSummary, 220))
			}
		}
		return res
	}

	// Majority (2-of-3) with architect_security approving and CI not failing:
	if approveCount < total {
		if minDissentScore < prReviewMildDissentMin && priorFixRounds < prReviewMaxFixRounds {
			res.Decision = "request_fix"
			res.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Severe Dissent, Auto-Fix", approveCount, total)
			if strings.TrimSpace(res.Summary) == "" {
				res.Summary = fmt.Sprintf("2-of-3 approved, but dissenting reviewer raised a severe concern (%.2f): %s", minDissentScore, truncateRunes(res.DissentSummary, 200))
			}
			return res
		}
		res.Decision = "recommend_approve"
		res.QuorumLabel = fmt.Sprintf("%d-of-%d Approved with Dissent", approveCount, total)
		if strings.TrimSpace(res.Summary) == "" {
			res.Summary = fmt.Sprintf("Security and majority approved (%d-of-%d) with one non-blocking dissent: %s", approveCount, total, truncateRunes(res.DissentSummary, 200))
		}
		return res
	}

	// Unanimous (3-of-3) approval with CI not failing.
	res.Decision = "recommend_approve"
	res.QuorumLabel = fmt.Sprintf("%d-of-%d Unanimous Approve", approveCount, total)
	if strings.TrimSpace(res.Summary) == "" {
		res.Summary = fmt.Sprintf("All %d blind reviewers approved independently with CI %s (min %.2f, avg %.2f).", total, ciStatus, res.MinScore, res.AvgScore)
	}
	return res
}

func (o *Orchestrator) escalateReviewedPRToHuman(ctx context.Context, item trackedPRReview, snap builder.PRSnapshot, review PRDiffReviewResult, primaryAdminID int64) {
	geminiLabel := "none"
	if len(snap.GeminiComments) > 0 {
		geminiLabel = fmt.Sprintf("%d comment(s) audited", len(snap.GeminiComments))
	}
	quorum := strings.TrimSpace(review.QuorumLabel)
	if quorum == "" {
		quorum = fmt.Sprintf("%d-of-%d Approved", review.ApproveCount, review.TotalReviewers)
	}
	rationale := fmt.Sprintf("Blind 3-Persona Quorum: %s on %s (CI: %s, Gemini Code Assist: %s, min %.2f / avg %.2f). %s",
		quorum, item.Repo, snap.CIStatus, geminiLabel, review.MinScore, review.AvgScore, truncateRunes(review.Summary, 220))
	reviewMeta, _ := json.Marshal(map[string]any{
		"repo":      item.Repo,
		"title":     item.Title,
		"branch":    item.Branch,
		"pr_url":    snap.URL,
		"status":    "recommend_approve",
		"quorum":    quorum,
		"dissent":   review.DissentSummary,
		"ci_status": snap.CIStatus,
		"min_score": review.MinScore,
		"avg_score": review.AvgScore,
		"rationale": rationale,
	})
	reviewTicket := fmt.Sprintf("pr:%s:%d", item.Repo, item.PRNumber)
	if hasPending, _ := o.store.HasPendingApprovalForTicket(ctx, "draft_pr_review", reviewTicket); !hasPending {
		var body strings.Builder
		fmt.Fprintf(&body, "Repo: %s\nTitle: %s\nBranch: %s\nPR: %s\nCI: %s (%s)\nGemini Code Assist: %s\nBlind 3-Persona Quorum: %s (min %.2f, avg %.2f)\n",
			item.Repo, item.Title, item.Branch, snap.URL, snap.CIStatus, snap.CISummary, geminiLabel, quorum, review.MinScore, review.AvgScore)
		if review.DissentSummary != "" {
			fmt.Fprintf(&body, "Dissenting Critique: %s\n", review.DissentSummary)
		}
		fmt.Fprintf(&body, "\n%s", review.Summary)
		for _, r := range review.Reviews {
			fmt.Fprintf(&body, "\n- %s (%.2f, %s): %s", r.Persona, r.Score, r.Verdict, truncateRunes(r.Findings, 180))
		}
		_, _ = o.store.CreateApproval(ctx, store.Approval{
			Kind:         "draft_pr_review",
			TargetUserID: primaryAdminID,
			TicketID:     reviewTicket,
			Body:         body.String(),
			MetadataJSON: string(reviewMeta),
		})
	}
	dissentLine := ""
	if review.DissentSummary != "" {
		dissentLine = fmt.Sprintf("\n• Dissent: %s", html.EscapeString(truncateRunes(review.DissentSummary, 180)))
	}
	o.notifyAdminsHTML(ctx, fmt.Sprintf(
		"<b>PR Ready for Human Merge</b>\n<code>%s #%d</code>\n• <b>%s</b>\n• Quorum: <code>%s</code>\n• CI: <code>%s</code> | min %.2f, avg %.2f\n• Gemini Code Assist: %s%s\n• %s\n\n<a href=\"%s\">Review and Merge on GitHub</a>",
		html.EscapeString(item.Repo),
		item.PRNumber,
		html.EscapeString(item.Title),
		html.EscapeString(quorum),
		html.EscapeString(snap.CIStatus),
		review.MinScore,
		review.AvgScore,
		html.EscapeString(geminiLabel),
		dissentLine,
		html.EscapeString(truncateRunes(review.Summary, 220)),
		html.EscapeString(snap.URL),
	))
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:    primaryAdminID,
		EventType:  "pr_review_recommended_approve",
		BeforeText: fmt.Sprintf("%s #%d: %s", item.Repo, item.PRNumber, truncateRunes(item.Title, 80)),
		AfterText:  fmt.Sprintf("%s (CI=%s, min=%.2f, avg=%.2f): %s\n%s", quorum, snap.CIStatus, review.MinScore, review.AvgScore, truncateRunes(review.Summary, 180), snap.URL),
		Decision:   fmt.Sprintf("recommend_approve:%d_of_%d", review.ApproveCount, review.TotalReviewers),
	})
}

func (o *Orchestrator) dispatchPRFixRound(ctx context.Context, item trackedPRReview, snap builder.PRSnapshot, review PRDiffReviewResult, geminiText string) error {
	nextFixRound := item.FixRounds + 1
	var findings strings.Builder
	for _, r := range review.Reviews {
		fmt.Fprintf(&findings, "- %s (%.2f, %s): %s\n", r.Persona, r.Score, r.Verdict, r.Findings)
		if strings.TrimSpace(r.FixSuggestions) != "" {
			fmt.Fprintf(&findings, "  Fix suggestion: %s\n", strings.TrimSpace(r.FixSuggestions))
		}
	}
	fixInstr := strings.TrimSpace(review.FixInstructions)
	if fixInstr == "" {
		fixInstr = review.Summary
	}
	taskPrompt := fmt.Sprintf(
		"CODE WRITER AUTO-FIX ROUND %d (of %d) for Pull Request #%d (%s) on repository https://github.com/%s.git.\n"+
			"Existing branch: %s\n"+
			"CI status: %s (%s)\n\n"+
			"Independent Blind Reviewer Comments:\n%s\n"+
			"Required Fixes to Integrate:\n%s\n\n"+
			"External Automated Reviewer Comments:\n%s\n\n"+
			"STRICT RULES:\n"+
			"1) Shallow-clone https://x-access-token:${GITHUB_TOKEN}@github.com/%s.git into /workspace/repo and checkout existing branch %s (NEVER commit or push to main, NEVER merge).\n"+
			"2) Address every security, correctness, CI, or valid reviewer finding cleanly with deterministic offline unit tests and zero real PII.\n"+
			"3) Run full repository verification (go vet, go test, static build) and confirm 100%% green.\n"+
			"4) Push one clean fix-up commit to branch %s.\n"+
			"5) Post a tight Code Writer reply comment on PR #%d via POST https://api.github.com/repos/%s/issues/%d/comments using Authorization: Bearer ${GITHUB_TOKEN} with exact heading `### 🛠️ Code Writer, Fix Round %d`, followed by `Commit \\`<short_sha>\\``, `**Fixes Applied:**` with 1 crisp bullet per addressed finding, and `**Verification:**` with exact command pass results.\n"+
			"6) If the PR description LOC counts or 5 mandatory sections are now out of date, update the PR body via PATCH https://api.github.com/repos/%s/pulls/%d using Bearer ${GITHUB_TOKEN}.\n"+
			"7) Include %s verbatim in your final answer.\n\n%s",
		nextFixRound, prReviewMaxFixRounds, item.PRNumber, snap.URL, item.Repo, item.Branch, snap.CIStatus, snap.CISummary,
		findings.String(), fixInstr, truncateRunes(geminiText, 2000),
		item.Repo, item.Branch, item.Branch,
		item.PRNumber, item.Repo, item.PRNumber, nextFixRound,
		item.Repo, item.PRNumber, snap.URL, o.prAuthorshipAndBodyRules(),
	)
	payload, _ := json.Marshal(map[string]any{
		"repo":      item.Repo,
		"objective": taskPrompt,
		"mode":      "self_improve_pr_fix",
		"max_turns": 30,
	})
	_, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		Kind:        "agent_task",
		PayloadJSON: string(payload),
	})
	if o.telemetry != nil {
		o.telemetry.RecordEvent("cloudrun_dispatch", err == nil)
	}
	return err
}

func (o *Orchestrator) rejectAndClosePR(ctx context.Context, item trackedPRReview, snap builder.PRSnapshot, review PRDiffReviewResult, primaryAdminID int64) {
	if cErr := o.prGitHub.ClosePullRequest(ctx, item.Owner, item.RepoName, item.PRNumber); cErr != nil {
		o.log.Warn("failed closing agent-rejected PR", "repo", item.Repo, "pr", item.PRNumber, "err", cErr)
	}
	_, _ = o.store.CreatePrivateNote(ctx, store.PrivateNote{
		OwnerUserID: primaryAdminID,
		SourceKind:  "self_improve_rejected",
		SourceRef:   fmt.Sprintf("%s#%d", item.Repo, item.PRNumber),
		Sensitivity: "working_draft",
		Content:     fmt.Sprintf("[Agent-Rejected PR %s#%d] %s (CI=%s, min=%.2f, fix_rounds=%d): %s", item.Repo, item.PRNumber, item.Title, snap.CIStatus, review.MinScore, item.FixRounds, review.Summary),
	})
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:    primaryAdminID,
		EventType:  "pr_review_rejected",
		BeforeText: fmt.Sprintf("%s #%d: %s", item.Repo, item.PRNumber, truncateRunes(item.Title, 80)),
		AfterText:  fmt.Sprintf("Closed as Agent-Rejected (CI=%s, min=%.2f): %s\n%s", snap.CIStatus, review.MinScore, truncateRunes(review.Summary, 200), snap.URL),
		Decision:   fmt.Sprintf("agent_rejected:min=%.2f", review.MinScore),
	})
	o.notifyAdminsHTML(ctx, fmt.Sprintf(
		"<b>PR Auto-Closed by Agent Reviewers</b>\n<code>%s #%d</code>\n• <b>%s</b>\n• CI: <code>%s</code> | 3-Persona min %.2f\n• Reason: %s\n• Closed automatically so you do not spend review time on it.\n\n<a href=\"%s\">Inspect Closed PR</a>",
		html.EscapeString(item.Repo),
		item.PRNumber,
		html.EscapeString(item.Title),
		html.EscapeString(snap.CIStatus),
		review.MinScore,
		html.EscapeString(truncateRunes(review.Summary, 220)),
		html.EscapeString(snap.URL),
	))
}

func formatGeminiComments(comments []builder.PRComment) string {
	if len(comments) == 0 {
		return ""
	}
	var b strings.Builder
	for i, c := range comments {
		if i >= 12 {
			break
		}
		if c.Path != "" {
			fmt.Fprintf(&b, "- [%s:%d] %s: %s\n", c.Path, c.Line, c.Author, truncateRunes(c.Body, 450))
		} else {
			fmt.Fprintf(&b, "- %s: %s\n", c.Author, truncateRunes(c.Body, 600))
		}
	}
	return strings.TrimSpace(b.String())
}

func personaDisplayTitle(persona string) string {
	switch strings.ToLower(strings.TrimSpace(persona)) {
	case "architect_security":
		return "Architect and Security"
	case "simplicity_roi":
		return "Simplicity and ROI"
	case "product_operator":
		return "Product and Operator"
	default:
		return strings.TrimSpace(persona)
	}
}

func verdictParts(verdict string) (emoji, label string) {
	switch strings.ToLower(strings.TrimSpace(verdict)) {
	case "approve":
		return "✅", "APPROVE"
	case "reject":
		return "🛑", "REJECT"
	default:
		return "🔧", "REQUEST CHANGES"
	}
}

func verdictBadge(verdict string) string {
	emoji, label := verdictParts(verdict)
	return emoji + " " + label
}

func formatPersonaReviewComment(r PRPersonaVerdict, round int, headSHA string) string {
	shortSHA := strings.TrimSpace(headSHA)
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}
	emoji, label := verdictParts(r.Verdict)
	var b strings.Builder
	fmt.Fprintf(&b, "### %s %s, Round %d: %s %.2f\n\n", emoji, personaDisplayTitle(r.Persona), round, label, r.Score)
	if shortSHA != "" {
		fmt.Fprintf(&b, "Commit `%s`\n\n", shortSHA)
	}
	fmt.Fprintf(&b, "%s\n", strings.TrimSpace(r.Findings))
	if fix := strings.TrimSpace(r.FixSuggestions); fix != "" {
		fmt.Fprintf(&b, "\n**Required Fix:** %s\n", fix)
	}
	return strings.TrimSpace(b.String())
}

func formatMasterCoordinatorComment(review PRDiffReviewResult, snap builder.PRSnapshot, round, priorFixRounds int) string {
	var heading string
	switch review.Decision {
	case "recommend_approve":
		heading = fmt.Sprintf("### ✅ Master Coordinator, Round %d: GO for Merge", round)
	case "request_fix":
		heading = fmt.Sprintf("### 🔧 Master Coordinator, Round %d: Fix Round %d of %d", round, priorFixRounds+1, prReviewMaxFixRounds)
	default:
		heading = fmt.Sprintf("### 🛑 Master Coordinator, Round %d: Closed", round)
	}
	shortSHA := strings.TrimSpace(snap.HeadSHA)
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}
	ciBadge := snap.CIStatus
	switch snap.CIStatus {
	case "success":
		ciBadge = "✅ success"
	case "failure":
		ciBadge = "❌ failure"
	case "pending":
		ciBadge = "⏳ pending"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", heading)
	fmt.Fprintf(&b, "| Check | Result |\n| :--- | :--- |\n")
	if strings.TrimSpace(review.QuorumLabel) != "" {
		fmt.Fprintf(&b, "| **Quorum** | %s, min %.2f, avg %.2f |\n", review.QuorumLabel, review.MinScore, review.AvgScore)
	}
	ciSummary := strings.TrimSpace(snap.CISummary)
	if ciSummary != "" && !strings.EqualFold(ciSummary, snap.CIStatus) {
		fmt.Fprintf(&b, "| **CI** | %s, %s |\n", ciBadge, ciSummary)
	} else {
		fmt.Fprintf(&b, "| **CI** | %s |\n", ciBadge)
	}
	if shortSHA != "" {
		fmt.Fprintf(&b, "| **Commit** | `%s` |\n", shortSHA)
	}
	for _, r := range review.Reviews {
		fmt.Fprintf(&b, "| **%s** | %s, %.2f |\n", personaDisplayTitle(r.Persona), verdictBadge(r.Verdict), r.Score)
	}
	if len(snap.GeminiComments) > 0 {
		noun := "comments"
		if len(snap.GeminiComments) == 1 {
			noun = "comment"
		}
		fmt.Fprintf(&b, "| **External Reviews** | %d %s audited |\n", len(snap.GeminiComments), noun)
	}
	if review.DissentSummary != "" && review.Decision == "recommend_approve" {
		fmt.Fprintf(&b, "\n> **Dissent Note:** %s\n", review.DissentSummary)
	}
	if review.Decision == "request_fix" && strings.TrimSpace(review.FixInstructions) != "" {
		fmt.Fprintf(&b, "\n**Fix Checklist:**\n%s\n", strings.TrimSpace(review.FixInstructions))
	}
	return strings.TrimSpace(b.String())
}
