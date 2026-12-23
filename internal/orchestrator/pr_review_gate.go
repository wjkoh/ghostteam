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
	"github.com/wjkoh/ghostteam/internal/persona"
	"github.com/wjkoh/ghostteam/internal/store"
)

const (
	prReviewGateQueueKey         = "pr_review_gate_queue"
	prReviewCIWaitMax            = 20 * time.Minute
	prReviewCIRegisterWait       = 90 * time.Second
	prReviewGeminiNudgeAt        = 1 * time.Minute
	prReviewGeminiWaitMax        = 4 * time.Minute
	prReviewFixWaitMax           = 25 * time.Minute
	prReviewMaxFixRounds         = 2
	prReviewMaxHumanFixRounds    = 8
	prReviewMaxRebaseRetries     = 1
	prReviewMaxSpendUSD          = 25.00
	prReviewBlindRoundEstUSD     = 0.15
	prReviewWorkerDispatchEstUSD = 0.45
	prReviewStaleAfter           = 7 * 24 * time.Hour
	prReviewMinPassScore         = 0.80
	prReviewMildDissentMin       = 0.65
	prStatusBlockStart           = "<!-- ghostteam-pr-status:start -->"
	prStatusBlockEnd             = "<!-- ghostteam-pr-status:end -->"
	prStatusLabelReviewing       = "ai-reviewing"
	prStatusLabelFixing          = "ai-fixing"
	prStatusLabelReady           = "ready-to-merge"
)

var allPRWorkflowLabels = []string{
	prStatusLabelReviewing,
	prStatusLabelFixing,
	prStatusLabelReady,
}

type trackedPRReview struct {
	Repo                string    `json:"repo"`
	Owner               string    `json:"owner"`
	RepoName            string    `json:"repo_name"`
	PRNumber            int       `json:"pr_number"`
	PRURL               string    `json:"pr_url"`
	Title               string    `json:"title"`
	Branch              string    `json:"branch"`
	TaskID              string    `json:"task_id"`
	Summary             string    `json:"summary"`
	LinkedIssues        []int     `json:"linked_issues,omitempty"`
	EnqueuedAt          time.Time `json:"enqueued_at"`
	Stage               string    `json:"stage,omitempty"` // "" (blind_review) | "awaiting_human"
	ReadyForHumanAt     time.Time `json:"ready_for_human_at,omitempty"`
	GeminiNudged        bool      `json:"gemini_nudged,omitempty"`
	FixRounds           int       `json:"fix_rounds,omitempty"`
	HumanFixRounds      int       `json:"human_fix_rounds,omitempty"`
	LastHumanFeedbackAt time.Time `json:"last_human_feedback_at,omitempty"`
	LastRebasedSHA      string    `json:"last_rebased_sha,omitempty"`
	RebaseRetries       int       `json:"rebase_retries,omitempty"`
	EstimatedSpendUSD   float64   `json:"estimated_spend_usd,omitempty"`
	SpendCapNotified    bool      `json:"spend_cap_notified,omitempty"`
	LastReviewedSHA     string    `json:"last_reviewed_sha,omitempty"`
	LastSeenSHA         string    `json:"last_seen_sha,omitempty"`
	LastSHASeenAt       time.Time `json:"last_sha_seen_at,omitempty"`
	FixDispatchedAt     time.Time `json:"fix_dispatched_at,omitempty"`
	PreviewURL          string    `json:"preview_url,omitempty"`
	LastScores          string    `json:"last_scores,omitempty"`
}

// PRMergeStatus captures the live GhostTeam review, CI, preview, and commit state rendered at the top of a PR description.
type PRMergeStatus struct {
	Verdict    string
	HeadSHA    string
	CIStatus   string
	CISummary  string
	Scores     string
	PreviewURL string
	UpdatedAt  time.Time
}

func formatPersonaScoresSummary(review PRDiffReviewResult) string {
	if len(review.Reviews) == 0 {
		return ""
	}
	parts := make([]string, 0, len(review.Reviews))
	for _, r := range review.Reviews {
		emoji, _ := verdictParts(r.Verdict)
		parts = append(parts, fmt.Sprintf("%s: %s %.2f", personaDisplayTitle(r.Persona), emoji, r.Score))
	}
	summary := strings.Join(parts, ", ")
	if quorum := strings.TrimSpace(review.QuorumLabel); quorum != "" {
		summary = fmt.Sprintf("%s (%s, min %.2f, avg %.2f)", summary, quorum, review.MinScore, review.AvgScore)
	}
	return summary
}

func sanitizeMarkdownTableCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.TrimSpace(s)
}

func findStandaloneMarkerLine(s, marker string, from int) (lineStart, lineEnd int, ok bool) {
	if from < 0 {
		from = 0
	}
	i := from
	for i < len(s) {
		nl := strings.IndexByte(s[i:], '\n')
		var end int
		if nl < 0 {
			end = len(s)
		} else {
			end = i + nl
		}
		line := strings.TrimRight(s[i:end], "\r")
		if strings.TrimSpace(line) == marker {
			if nl >= 0 {
				return i, end + 1, true
			}
			return i, end, true
		}
		if nl < 0 {
			break
		}
		i = end + 1
	}
	return 0, 0, false
}

func renderPRVisualCue(verdict, ciStatus string) string {
	ciStep := "⬜ CI"
	switch strings.ToLower(strings.TrimSpace(ciStatus)) {
	case "success":
		ciStep = "✅ CI"
	case "failure":
		ciStep = "❌ CI"
	case "pending":
		ciStep = "⏳ CI"
	}

	v := strings.ToLower(strings.TrimSpace(verdict))
	switch {
	case strings.Contains(v, "closed") || strings.Contains(v, "rejected"):
		return fmt.Sprintf(
			"> [!CAUTION]\n"+
				"> **🔴 DO NOT MERGE: CLOSED**\n"+
				"> GhostTeam closed this pull request automatically. Do not merge.\n\n"+
				"`✅ Build → %s → 🛑 Closed`",
			ciStep,
		)
	case (strings.Contains(v, "go for merge") || strings.Contains(v, "follow-up push verified") || strings.Contains(v, "ready to merge")) && !strings.EqualFold(strings.TrimSpace(ciStatus), "failure"):
		return fmt.Sprintf(
			"> [!TIP]\n"+
				"> **🟢 GOLD: READY TO MERGE**\n"+
				"> All automated checks and 3-persona reviews passed. Safe for human merge.\n\n"+
				"`✅ Build → %s → ✅ 3-Persona Review → 🟢 Ready to Merge`",
			ciStep,
		)
	case strings.Contains(v, "fix") || strings.Contains(v, "rebase") || strings.Contains(v, "ci failed"):
		return fmt.Sprintf(
			"> [!WARNING]\n"+
				"> **🟡 DO NOT MERGE YET: AUTO-FIX IN PROGRESS**\n"+
				"> GhostTeam is applying fixes and re-running CI and review. Wait for the green GOLD banner.\n\n"+
				"`✅ Build → %s → 🔧 Auto-Fix Running → ⬜ Ready to Merge`",
			ciStep,
		)
	default:
		return fmt.Sprintf(
			"> [!WARNING]\n"+
				"> **🟡 DO NOT MERGE YET: REVIEW IN PROGRESS**\n"+
				"> Waiting for CI and 3-persona blind review. GhostTeam promotes this PR out of Draft once GOLD.\n\n"+
				"`✅ Build → %s → ⏳ 3-Persona Review → ⬜ Ready to Merge`",
			ciStep,
		)
	}
}

// RenderPRStatusBlock formats a deterministic, marker-delimited Merge Status summary block for the top of a PR description.
func RenderPRStatusBlock(st PRMergeStatus) string {
	verdict := sanitizeMarkdownTableCell(st.Verdict)
	if verdict == "" {
		verdict = "Pending Review"
	}
	shortSHA := sanitizeMarkdownTableCell(st.HeadSHA)
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}
	ciBadge := strings.TrimSpace(st.CIStatus)
	switch ciBadge {
	case "success":
		ciBadge = "✅ success"
	case "failure":
		ciBadge = "❌ failure"
	case "pending":
		ciBadge = "⏳ pending"
	case "":
		ciBadge = "none"
	}
	ciSummary := strings.TrimSpace(st.CISummary)
	if ciSummary != "" && !strings.EqualFold(ciSummary, strings.TrimSpace(st.CIStatus)) {
		ciBadge = fmt.Sprintf("%s (%s)", ciBadge, truncateRunes(ciSummary, 100))
	}
	ciBadge = sanitizeMarkdownTableCell(ciBadge)
	updatedAt := st.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s\n", prStatusBlockStart)
	fmt.Fprintf(&b, "### GhostTeam Merge Status\n\n")
	fmt.Fprintf(&b, "%s\n\n", renderPRVisualCue(verdict, st.CIStatus))
	fmt.Fprintf(&b, "| Field | Value |\n| :--- | :--- |\n")
	fmt.Fprintf(&b, "| **Verdict** | %s |\n", verdict)
	if shortSHA != "" {
		fmt.Fprintf(&b, "| **Commit** | `%s` |\n", shortSHA)
	}
	fmt.Fprintf(&b, "| **CI** | %s |\n", ciBadge)
	if scores := sanitizeMarkdownTableCell(st.Scores); scores != "" {
		fmt.Fprintf(&b, "| **3-Persona Scores** | %s |\n", scores)
	}
	if preview := sanitizeMarkdownTableCell(st.PreviewURL); preview != "" {
		fmt.Fprintf(&b, "| **Live Preview** | %s |\n", preview)
	}
	fmt.Fprintf(&b, "| **Updated** | %s |\n", updatedAt.UTC().Format("2006-01-02 15:04 UTC"))
	fmt.Fprintf(&b, "%s", prStatusBlockEnd)
	return b.String()
}

// UpsertPRStatusBlock idempotently prepends or replaces the marker-delimited GhostTeam status block
// at the top of a PR description while preserving all original author text below it untouched.
func UpsertPRStatusBlock(existingBody, statusBlock string) string {
	block := strings.TrimSpace(statusBlock)
	if block == "" {
		return existingBody
	}
	if strings.TrimSpace(existingBody) == "" {
		return block
	}
	startLineStart, startLineEnd, okStart := findStandaloneMarkerLine(existingBody, prStatusBlockStart, 0)
	if okStart {
		if _, endLineEnd, okEnd := findStandaloneMarkerLine(existingBody, prStatusBlockEnd, startLineEnd); okEnd {
			before := strings.TrimSpace(existingBody[:startLineStart])
			after := strings.TrimLeft(existingBody[endLineEnd:], "\r\n")
			switch {
			case before == "" && after == "":
				return block
			case before == "":
				return block + "\n\n" + after
			case after == "":
				return before + "\n\n" + block
			default:
				return before + "\n\n" + block + "\n\n" + after
			}
		}
	}
	return block + "\n\n" + strings.TrimLeft(existingBody, "\r\n")
}

func (o *Orchestrator) updatePRStatusBlock(ctx context.Context, item trackedPRReview, snap builder.PRSnapshot, status PRMergeStatus) string {
	updater, ok := o.prGitHub.(PRBodyUpdater)
	if !ok || updater == nil {
		return snap.Body
	}
	block := RenderPRStatusBlock(status)
	updatedBody := UpsertPRStatusBlock(snap.Body, block)
	if updatedBody == snap.Body {
		return snap.Body
	}
	if err := updater.UpdatePullRequestBody(ctx, item.Owner, item.RepoName, item.PRNumber, updatedBody); err != nil {
		o.log.Warn("failed updating PR status block", "repo", item.Repo, "pr", item.PRNumber, "err", err)
		return snap.Body
	}
	return updatedBody
}

func (o *Orchestrator) setPRWorkflowLabel(ctx context.Context, owner, repoName string, prNumber int, activeLabel string) {
	if o == nil || o.prGitHub == nil || prNumber <= 0 {
		return
	}
	lm, ok := o.prGitHub.(PRLabelManager)
	if !ok || lm == nil {
		return
	}
	for _, lbl := range allPRWorkflowLabels {
		if lbl == activeLabel {
			continue
		}
		_ = lm.RemoveIssueLabel(ctx, owner, repoName, prNumber, lbl)
	}
	if strings.TrimSpace(activeLabel) != "" {
		if err := lm.AddIssueLabels(ctx, owner, repoName, prNumber, []string{activeLabel}); err != nil {
			o.log.Warn("failed adding PR workflow label", "repo", owner+"/"+repoName, "pr", prNumber, "label", activeLabel, "err", err)
		}
	}
}

func (o *Orchestrator) markPRReadyForReview(ctx context.Context, item trackedPRReview, snap *builder.PRSnapshot) bool {
	if snap == nil || !snap.Draft || o == nil || o.prGitHub == nil {
		return false
	}
	marker, ok := o.prGitHub.(PRReadyMarker)
	if !ok || marker == nil {
		return false
	}
	if err := marker.MarkPullRequestReady(ctx, item.Owner, item.RepoName, item.PRNumber, snap.NodeID); err != nil {
		o.log.Warn("failed promoting draft PR to ready for review", "repo", item.Repo, "pr", item.PRNumber, "err", err)
		return false
	}
	snap.Draft = false
	o.log.Info("promoted draft PR to ready for review", "repo", item.Repo, "pr", item.PRNumber)
	return true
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
func (o *Orchestrator) EnqueuePRForReview(ctx context.Context, repo, title, branch, prURL, taskID, summary string, now time.Time, linkedIssues ...int) bool {
	o.prGateMu.Lock()
	defer o.prGateMu.Unlock()
	return o.enqueuePRForReviewLocked(ctx, repo, title, branch, prURL, taskID, summary, now, linkedIssues...)
}

func (o *Orchestrator) enqueuePRForReviewLocked(ctx context.Context, repo, title, branch, prURL, taskID, summary string, now time.Time, linkedIssues ...int) bool {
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

	var snap builder.PRSnapshot
	var hasSnap bool
	if o.prGitHub != nil {
		if s, err := o.prGitHub.GetPullRequest(ctx, owner, repoName, number); err == nil {
			snap = s
			hasSnap = true
			if strings.TrimSpace(branch) == "" {
				branch = snap.HeadRef
			}
			if strings.TrimSpace(title) == "" {
				title = snap.Title
			}
		}
		// Defer human reviewer notifications on Draft PRs until GhostTeam promotes the PR to Ready for Review on GO.
		if len(o.wl.PRReviewers) > 0 && (!hasSnap || !snap.Draft) {
			author := ""
			if hasSnap {
				author = snap.Author
			}
			if requested, err := o.prGitHub.RequestReviewers(ctx, owner, repoName, number, author, o.wl.PRReviewers); err != nil {
				o.log.Warn("github request reviewers warning", "repo", canonicalRepo, "pr", number, "err", err)
			} else if len(requested) > 0 {
				o.log.Info("requested github PR reviewers", "repo", canonicalRepo, "pr", number, "reviewers", requested)
			}
		}
	}

	newItem := trackedPRReview{
		Repo:         canonicalRepo,
		Owner:        owner,
		RepoName:     repoName,
		PRNumber:     number,
		PRURL:        strings.TrimSpace(prURL),
		Title:        strings.TrimSpace(title),
		Branch:       strings.TrimSpace(branch),
		TaskID:       strings.TrimSpace(taskID),
		Summary:      truncateRunes(strings.TrimSpace(summary), 900),
		LinkedIssues: mergeUniqueInts(linkedIssues),
		EnqueuedAt:   now.UTC(),
	}
	queue = append(queue, newItem)
	if b, err := json.Marshal(queue); err == nil {
		_ = o.store.SetRuntimeValue(ctx, prReviewGateQueueKey, string(b))
	}

	o.setPRWorkflowLabel(ctx, owner, repoName, number, prStatusLabelReviewing)
	if hasSnap {
		o.updatePRStatusBlock(ctx, newItem, snap, PRMergeStatus{
			Verdict:   "⏳ Pending CI and 3-Persona Review",
			HeadSHA:   snap.HeadSHA,
			CIStatus:  snap.CIStatus,
			CISummary: snap.CISummary,
			UpdatedAt: now,
		})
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
	type mergedPRUnblock struct {
		owner        string
		repoName     string
		prNumber     int
		prTitle      string
		prBody       string
		prDiff       string
		closedIssues []int
	}
	var mergedUnblocks []mergedPRUnblock
	var primaryAdminID int64

	processed := func() int {
		o.prGateMu.Lock()
		defer o.prGateMu.Unlock()
		if paused, _ := o.store.IsPaused(ctx); paused {
			return 0
		}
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
				reviewTicket := fmt.Sprintf("pr:%s:%d", strings.ToLower(item.Repo), item.PRNumber)
				closeReason := "auto-closed: PR closed on GitHub"
				if snap.Merged {
					closeReason = "auto-closed: PR merged on GitHub"
					closed := o.closeLinkedIssuesOnPRMerge(ctx, item.Owner, item.RepoName, item.PRURL, item.LinkedIssues, snap.Body, primaryAdminID)
					mergedUnblocks = append(mergedUnblocks, mergedPRUnblock{
						owner:        item.Owner,
						repoName:     item.RepoName,
						prNumber:     item.PRNumber,
						prTitle:      snap.Title,
						prBody:       snap.Body,
						prDiff:       snap.Diff,
						closedIssues: closed,
					})
				} else {
					o.releaseLinkedIssuesOnPRClosedWithoutMerge(ctx, item.Owner, item.RepoName, item.PRURL, item.LinkedIssues, snap.Body, "", "", "manual_close", false)
				}
				_ = o.store.CancelPendingApprovalsForTicket(ctx, reviewTicket, closeReason)
				o.setPRWorkflowLabel(ctx, item.Owner, item.RepoName, item.PRNumber, "")
				o.cleanupPRPreviewIfConfigured(ctx, item.Repo, item.PRNumber)
				processed++
				continue
			}
			if strings.TrimSpace(item.Branch) == "" {
				item.Branch = snap.HeadRef
			}
			if strings.TrimSpace(item.Title) == "" {
				item.Title = snap.Title
			}

			// Post-GO human collaboration loop: handle human review comments, auto-rebase on merge conflicts,
			// enforce the per-PR spend cap, and sweep untouched autonomous PRs after 7 days.
			if item.Stage == "awaiting_human" {
				keep, didWork := o.reconcileAwaitingHumanPR(ctx, &item, snap, now, primaryAdminID)
				if didWork {
					processed++
				}
				if keep {
					remaining = append(remaining, item)
				}
				continue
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
				}, primaryAdminID, now)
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

			scoresSummary := formatPersonaScoresSummary(review)
			if scoresSummary != "" {
				item.LastScores = scoresSummary
			}

			switch review.Decision {
			case "recommend_approve":
				item.EstimatedSpendUSD += prReviewBlindRoundEstUSD
				wasDraft := snap.Draft
				o.markPRReadyForReview(ctx, item, &snap)
				if wasDraft && len(o.wl.PRReviewers) > 0 {
					if requested, err := o.prGitHub.RequestReviewers(ctx, item.Owner, item.RepoName, item.PRNumber, snap.Author, o.wl.PRReviewers); err != nil {
						o.log.Warn("github request reviewers on GO warning", "repo", item.Repo, "pr", item.PRNumber, "err", err)
					} else if len(requested) > 0 {
						o.log.Info("requested github PR reviewers on GO", "repo", item.Repo, "pr", item.PRNumber, "reviewers", requested)
					}
				}
				o.setPRWorkflowLabel(ctx, item.Owner, item.RepoName, item.PRNumber, prStatusLabelReady)
				if previewURL, deployed := o.maybeDeployPRPreview(ctx, item, snap, snap.Diff); deployed && strings.TrimSpace(previewURL) != "" {
					item.PreviewURL = strings.TrimSpace(previewURL)
				}
				snap.Body = o.updatePRStatusBlock(ctx, item, snap, PRMergeStatus{
					Verdict:    fmt.Sprintf("🟢 GOLD: GO for Merge (Round %d)", reviewRound),
					HeadSHA:    snap.HeadSHA,
					CIStatus:   snap.CIStatus,
					CISummary:  snap.CISummary,
					Scores:     item.LastScores,
					PreviewURL: item.PreviewURL,
					UpdatedAt:  now,
				})
				o.escalateReviewedPRToHuman(ctx, item, snap, review, primaryAdminID)
				item.Stage = "awaiting_human"
				item.ReadyForHumanAt = now.UTC()
				item.LastReviewedSHA = snap.HeadSHA
				item.FixDispatchedAt = time.Time{}
				item.LastHumanFeedbackAt = o.latestHumanFeedbackTime(snap)
				if item.LastHumanFeedbackAt.IsZero() {
					item.LastHumanFeedbackAt = now.UTC()
				}
				remaining = append(remaining, item)
				processed++
			case "request_fix":
				item.EstimatedSpendUSD += prReviewBlindRoundEstUSD
				if item.FixRounds < prReviewMaxFixRounds && o.cloudrun != nil &&
					item.EstimatedSpendUSD+prReviewWorkerDispatchEstUSD <= prReviewMaxSpendUSD {
					if fErr := o.dispatchPRFixRound(ctx, item, snap, review, geminiText); fErr != nil {
						o.log.Warn("pr fix-up dispatch failed; closing PR", "repo", item.Repo, "pr", item.PRNumber, "err", fErr)
						o.rejectAndClosePR(ctx, item, snap, review, primaryAdminID, now)
						processed++
					} else {
						item.FixRounds++
						item.EstimatedSpendUSD += prReviewWorkerDispatchEstUSD
						item.LastReviewedSHA = snap.HeadSHA
						item.FixDispatchedAt = now.UTC()
						item.GeminiNudged = false
						o.setPRWorkflowLabel(ctx, item.Owner, item.RepoName, item.PRNumber, prStatusLabelFixing)
						snap.Body = o.updatePRStatusBlock(ctx, item, snap, PRMergeStatus{
							Verdict:    fmt.Sprintf("🟡 Fix Round %d of %d Dispatched", item.FixRounds, prReviewMaxFixRounds),
							HeadSHA:    snap.HeadSHA,
							CIStatus:   snap.CIStatus,
							CISummary:  snap.CISummary,
							Scores:     item.LastScores,
							PreviewURL: item.PreviewURL,
							UpdatedAt:  now,
						})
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
					o.rejectAndClosePR(ctx, item, snap, review, primaryAdminID, now)
					processed++
				}
			default:
				o.rejectAndClosePR(ctx, item, snap, review, primaryAdminID, now)
				processed++
			}
		}

		if b, err := json.Marshal(remaining); err == nil {
			_ = o.store.SetRuntimeValue(ctx, prReviewGateQueueKey, string(b))
		}
		return processed
	}()

	for _, ev := range mergedUnblocks {
		o.unblockDependentIssuesOnPRMerge(ctx, ev.owner, ev.repoName, ev.prNumber, ev.closedIssues, primaryAdminID, now)
		o.reconcileGoalsOnPRMerge(ctx, ev.owner, ev.repoName, ev.prNumber, ev.prTitle, ev.prBody, ev.prDiff, ev.closedIssues, primaryAdminID, now)
	}
	return processed
}

// NormalizePRDiffReview delegates deterministic server-side quorum and veto aggregation to
// internal/persona.EvaluateQuorum so PR diff review shares one single source of truth.
func NormalizePRDiffReview(res PRDiffReviewResult, ciStatus string, priorFixRounds int) PRDiffReviewResult {
	specs := []persona.Spec{
		{ID: "architect_security", DisplayName: "Architect and Security", Blocking: true, HardVetoCap: true},
		{ID: "simplicity_roi", DisplayName: "Simplicity and ROI", HardVetoCap: true},
		{ID: "product_operator", DisplayName: "Product and Operator", HardVetoCap: true},
	}
	votes := make([]persona.Vote, len(res.Reviews))
	for i, r := range res.Reviews {
		votes[i] = persona.Vote{
			PersonaID:      r.Persona,
			DisplayName:    personaDisplayTitle(r.Persona),
			Score:          r.Score,
			Verdict:        r.Verdict,
			Findings:       r.Findings,
			FixSuggestions: r.FixSuggestions,
		}
	}
	outcome := persona.EvaluateQuorum(specs, votes, persona.QuorumPolicy{
		MinPassScore:      prReviewMinPassScore,
		MildDissentMin:    prReviewMildDissentMin,
		MaxFixRounds:      prReviewMaxFixRounds,
		PriorFixRounds:    priorFixRounds,
		AllowMajorityPass: true,
		ExternalBlocker:   strings.EqualFold(strings.TrimSpace(ciStatus), "failure"),
		ExternalBlockName: "CI Failed",
	})

	for i, v := range outcome.Votes {
		if i < len(res.Reviews) {
			res.Reviews[i].Score = v.Score
			res.Reviews[i].Verdict = v.Verdict
		}
	}
	res.MinScore = outcome.MinScore
	res.AvgScore = outcome.AvgScore
	res.ApproveCount = outcome.ApproveCount
	res.TotalReviewers = outcome.TotalCount
	res.HardVetoed = outcome.HardVetoed
	res.QuorumLabel = outcome.QuorumLabel
	res.DissentSummary = outcome.DissentSummary
	if strings.TrimSpace(res.FixInstructions) == "" {
		res.FixInstructions = outcome.FixInstructions
	}
	if strings.TrimSpace(res.Summary) == "" {
		res.Summary = outcome.Summary
	}
	switch outcome.Decision {
	case persona.DecisionApprove:
		res.Decision = "recommend_approve"
	case persona.DecisionRequestFix:
		res.Decision = "request_fix"
	default:
		res.Decision = "reject"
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
		dissentLine = fmt.Sprintf("\n• Dissent: %s", html.EscapeString(cleanTelegramSnippet(review.DissentSummary, 180)))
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
		html.EscapeString(cleanTelegramSnippet(review.Summary, 220)),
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
	authorName, authorEmail := parseNameEmail(o.wl.PRCommitAuthor)
	payloadMap := map[string]any{
		"repo":      item.Repo,
		"branch":    item.Branch,
		"objective": taskPrompt,
		"mode":      "self_improve_pr_fix",
		"max_turns": 30,
	}
	if authorName != "" && authorEmail != "" {
		payloadMap["git_author_name"] = authorName
		payloadMap["git_author_email"] = authorEmail
	}
	payload, _ := json.Marshal(payloadMap)
	_, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		Kind:        "agent_task",
		PayloadJSON: string(payload),
	})
	if o.telemetry != nil {
		o.telemetry.RecordEvent("cloudrun_dispatch", err == nil)
	}
	return err
}

func (o *Orchestrator) rejectAndClosePR(ctx context.Context, item trackedPRReview, snap builder.PRSnapshot, review PRDiffReviewResult, primaryAdminID int64, now time.Time) {
	scores := formatPersonaScoresSummary(review)
	if scores == "" {
		scores = item.LastScores
	}
	o.setPRWorkflowLabel(ctx, item.Owner, item.RepoName, item.PRNumber, "")
	snap.Body = o.updatePRStatusBlock(ctx, item, snap, PRMergeStatus{
		Verdict:    "🔴 Closed (Agent-Rejected)",
		HeadSHA:    snap.HeadSHA,
		CIStatus:   snap.CIStatus,
		CISummary:  snap.CISummary,
		Scores:     scores,
		PreviewURL: item.PreviewURL,
		UpdatedAt:  now,
	})
	if cErr := o.prGitHub.ClosePullRequest(ctx, item.Owner, item.RepoName, item.PRNumber); cErr != nil {
		o.log.Warn("failed closing agent-rejected PR", "repo", item.Repo, "pr", item.PRNumber, "err", cErr)
	}
	o.releaseLinkedIssuesOnPRClosedWithoutMerge(ctx, item.Owner, item.RepoName, snap.URL, item.LinkedIssues, snap.Body, review.Summary, formatPRReviewFeedbackForRetry(review), "automated_review", true)
	reviewTicket := fmt.Sprintf("pr:%s:%d", strings.ToLower(item.Repo), item.PRNumber)
	_ = o.store.CancelPendingApprovalsForTicket(ctx, reviewTicket, "auto-closed: PR rejected by review gate")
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
		html.EscapeString(cleanTelegramSnippet(review.Summary, 220)),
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
	var heading, cueVerdict string
	switch review.Decision {
	case "recommend_approve":
		heading = fmt.Sprintf("### ✅ Master Coordinator, Round %d: GO for Merge", round)
		cueVerdict = "GO for Merge"
	case "request_fix":
		heading = fmt.Sprintf("### 🔧 Master Coordinator, Round %d: Fix Round %d of %d", round, priorFixRounds+1, prReviewMaxFixRounds)
		cueVerdict = "Fix Round"
	default:
		heading = fmt.Sprintf("### 🛑 Master Coordinator, Round %d: Closed", round)
		cueVerdict = "Closed"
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
	fmt.Fprintf(&b, "%s\n\n", renderPRVisualCue(cueVerdict, snap.CIStatus))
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

func (o *Orchestrator) isHumanReviewerLogin(login, prAuthor string) bool {
	clean := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(login), "@"))
	if clean == "" || strings.HasSuffix(clean, "[bot]") || strings.Contains(clean, "gemini-code-assist") {
		return false
	}
	if len(o.wl.PRReviewers) > 0 {
		for _, r := range o.wl.PRReviewers {
			if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(r), "@"), clean) {
				return true
			}
		}
		return false
	}
	return !strings.EqualFold(clean, strings.TrimSpace(prAuthor))
}

func (o *Orchestrator) latestHumanFeedbackTime(snap builder.PRSnapshot) time.Time {
	var latest time.Time
	for _, c := range snap.Comments {
		if !o.isHumanReviewerLogin(c.Author, snap.Author) {
			continue
		}
		if c.CreatedAt.After(latest) {
			latest = c.CreatedAt
		}
	}
	return latest
}

func (o *Orchestrator) collectNewHumanFeedback(snap builder.PRSnapshot, after time.Time) ([]builder.PRComment, time.Time) {
	var out []builder.PRComment
	latest := after
	for _, c := range snap.Comments {
		if !o.isHumanReviewerLogin(c.Author, snap.Author) {
			continue
		}
		if !after.IsZero() && !c.CreatedAt.After(after) {
			continue
		}
		if strings.EqualFold(c.State, "APPROVED") && strings.TrimSpace(c.Body) == "" {
			continue
		}
		if strings.Contains(c.Body, prPreviewCommentMarker) || strings.Contains(c.Body, githubIssueBotStatusMarker) {
			continue
		}
		if c.CreatedAt.After(latest) {
			latest = c.CreatedAt
		}
		out = append(out, c)
	}
	return out, latest
}

func (o *Orchestrator) reconcileAwaitingHumanPR(ctx context.Context, item *trackedPRReview, snap builder.PRSnapshot, now time.Time, primaryAdminID int64) (keep bool, didWork bool) {
	// 1. If a worker is in flight OR a manual/late follow-up push landed while awaiting human merge,
	// wait for CI completion, then refresh preview, status banner, and ready-to-merge label.
	hasNewFollowUpSHA := snap.HeadSHA != "" && item.LastReviewedSHA != "" && snap.HeadSHA != item.LastReviewedSHA
	if !item.FixDispatchedAt.IsZero() || hasNewFollowUpSHA {
		if snap.HeadSHA == item.LastReviewedSHA {
			if now.Sub(item.FixDispatchedAt) < prReviewFixWaitMax {
				return true, false
			}
			// Clear timed-out worker marker without closing a human-reviewed PR.
			item.FixDispatchedAt = time.Time{}
			if strings.EqualFold(snap.MergeableState, "dirty") && item.LastRebasedSHA == snap.HeadSHA {
				if item.RebaseRetries < prReviewMaxRebaseRetries {
					item.RebaseRetries++
					item.LastRebasedSHA = ""
					return true, true
				}
				snap.Body = o.updatePRStatusBlock(ctx, *item, snap, PRMergeStatus{
					Verdict:    "🟡 Auto-Rebase Needs Human Attention",
					HeadSHA:    snap.HeadSHA,
					CIStatus:   snap.CIStatus,
					CISummary:  snap.CISummary,
					Scores:     item.LastScores,
					PreviewURL: item.PreviewURL,
					UpdatedAt:  now,
				})
				return true, true
			}
			return true, false
		}
		if snap.HeadSHA != item.LastSeenSHA {
			item.LastSeenSHA = snap.HeadSHA
			item.LastSHASeenAt = now.UTC()
		}
		waitSince := item.FixDispatchedAt
		if waitSince.IsZero() {
			waitSince = item.LastSHASeenAt
		}
		if snap.CIStatus == "pending" && !waitSince.IsZero() && now.Sub(waitSince) < prReviewCIWaitMax {
			return true, false
		}
		if snap.CIStatus == "none" && !item.LastSHASeenAt.IsZero() && now.Sub(item.LastSHASeenAt) < prReviewCIRegisterWait {
			return true, false
		}
		item.LastReviewedSHA = snap.HeadSHA
		item.FixDispatchedAt = time.Time{}
		item.RebaseRetries = 0
		item.ReadyForHumanAt = now.UTC()
		shortSHA := snap.HeadSHA
		if len(shortSHA) > 7 {
			shortSHA = shortSHA[:7]
		}
		followUpVerdict := "🟢 GOLD: Follow-Up Push Verified"
		followUpComment := fmt.Sprintf("### ✅ Follow-Up Push Verified\n\n%s\n\nCommit `%s` finished CI with status `%s`. Safe to merge.", renderPRVisualCue(followUpVerdict, snap.CIStatus), shortSHA, snap.CIStatus)
		if strings.EqualFold(strings.TrimSpace(snap.CIStatus), "failure") {
			followUpVerdict = "🟡 Follow-Up Push CI Failed"
			followUpComment = fmt.Sprintf("### ⚠️ Follow-Up Push Needs CI Fix\n\n%s\n\nCommit `%s` finished CI with status `%s`. Do not merge yet.", renderPRVisualCue(followUpVerdict, snap.CIStatus), shortSHA, snap.CIStatus)
			o.setPRWorkflowLabel(ctx, item.Owner, item.RepoName, item.PRNumber, prStatusLabelFixing)
		} else {
			o.setPRWorkflowLabel(ctx, item.Owner, item.RepoName, item.PRNumber, prStatusLabelReady)
		}
		_ = o.prGitHub.PostIssueComment(ctx, item.Owner, item.RepoName, item.PRNumber, followUpComment)
		if previewURL, deployed := o.maybeDeployPRPreview(ctx, *item, snap, snap.Diff); deployed && strings.TrimSpace(previewURL) != "" {
			item.PreviewURL = strings.TrimSpace(previewURL)
		}
		snap.Body = o.updatePRStatusBlock(ctx, *item, snap, PRMergeStatus{
			Verdict:    followUpVerdict,
			HeadSHA:    snap.HeadSHA,
			CIStatus:   snap.CIStatus,
			CISummary:  snap.CISummary,
			Scores:     item.LastScores,
			PreviewURL: item.PreviewURL,
			UpdatedAt:  now,
		})
		return true, true
	}

	// 2. Auto-rebase when base branch moved and created a merge conflict ("dirty").
	if strings.EqualFold(snap.MergeableState, "dirty") && item.LastRebasedSHA != snap.HeadSHA && o.cloudrun != nil {
		if item.EstimatedSpendUSD+prReviewWorkerDispatchEstUSD > prReviewMaxSpendUSD {
			o.notifyPRSpendCapOnce(ctx, item, snap, primaryAdminID)
			return true, false
		}
		if err := o.dispatchPRRebase(ctx, *item, snap); err != nil {
			o.log.Warn("pr auto-rebase dispatch failed", "repo", item.Repo, "pr", item.PRNumber, "err", err)
		} else {
			item.LastRebasedSHA = snap.HeadSHA
			item.LastReviewedSHA = snap.HeadSHA
			item.FixDispatchedAt = now.UTC()
			item.EstimatedSpendUSD += prReviewWorkerDispatchEstUSD
			o.setPRWorkflowLabel(ctx, item.Owner, item.RepoName, item.PRNumber, prStatusLabelFixing)
			snap.Body = o.updatePRStatusBlock(ctx, *item, snap, PRMergeStatus{
				Verdict:    "🟡 Auto-Rebase Dispatched",
				HeadSHA:    snap.HeadSHA,
				CIStatus:   snap.CIStatus,
				CISummary:  snap.CISummary,
				Scores:     item.LastScores,
				PreviewURL: item.PreviewURL,
				UpdatedAt:  now,
			})
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				ActorID:    primaryAdminID,
				EventType:  "pr_auto_rebase_dispatched",
				BeforeText: fmt.Sprintf("%s #%d: merge conflict", item.Repo, item.PRNumber),
				AfterText:  fmt.Sprintf("Auto-rebase dispatched on branch %s (%s)", item.Branch, snap.URL),
				Decision:   "auto_rebase",
			})
			return true, true
		}
	}

	// 3. Respond automatically to new human reviewer comments or CHANGES_REQUESTED reviews.
	if feedback, latestAt := o.collectNewHumanFeedback(snap, item.LastHumanFeedbackAt); len(feedback) > 0 && o.cloudrun != nil {
		if item.HumanFixRounds >= prReviewMaxHumanFixRounds || item.EstimatedSpendUSD+prReviewWorkerDispatchEstUSD > prReviewMaxSpendUSD {
			item.LastHumanFeedbackAt = latestAt
			o.notifyPRSpendCapOnce(ctx, item, snap, primaryAdminID)
			return true, false
		}
		if err := o.dispatchHumanFeedbackFix(ctx, *item, snap, feedback); err != nil {
			o.log.Warn("human feedback fix dispatch failed", "repo", item.Repo, "pr", item.PRNumber, "err", err)
		} else {
			item.HumanFixRounds++
			item.LastHumanFeedbackAt = latestAt
			item.LastReviewedSHA = snap.HeadSHA
			item.FixDispatchedAt = now.UTC()
			item.EstimatedSpendUSD += prReviewWorkerDispatchEstUSD
			o.setPRWorkflowLabel(ctx, item.Owner, item.RepoName, item.PRNumber, prStatusLabelFixing)
			snap.Body = o.updatePRStatusBlock(ctx, *item, snap, PRMergeStatus{
				Verdict:    fmt.Sprintf("🟡 Human Feedback Fix Round %d Dispatched", item.HumanFixRounds),
				HeadSHA:    snap.HeadSHA,
				CIStatus:   snap.CIStatus,
				CISummary:  snap.CISummary,
				Scores:     item.LastScores,
				PreviewURL: item.PreviewURL,
				UpdatedAt:  now,
			})
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				ActorID:    primaryAdminID,
				EventType:  "pr_human_feedback_dispatched",
				BeforeText: fmt.Sprintf("%s #%d: %d human comment(s)", item.Repo, item.PRNumber, len(feedback)),
				AfterText:  fmt.Sprintf("Human feedback round %d dispatched on %s", item.HumanFixRounds, snap.URL),
				Decision:   fmt.Sprintf("human_fix_%d", item.HumanFixRounds),
			})
			return true, true
		}
	}

	// 4. Stale autonomous PR sweeper: close untouched PRs cleanly after 7 days.
	lastActivity := item.ReadyForHumanAt
	if snap.UpdatedAt.After(lastActivity) {
		lastActivity = snap.UpdatedAt
	}
	if item.LastHumanFeedbackAt.After(lastActivity) {
		lastActivity = item.LastHumanFeedbackAt
	}
	if !lastActivity.IsZero() && now.Sub(lastActivity) >= prReviewStaleAfter {
		o.setPRWorkflowLabel(ctx, item.Owner, item.RepoName, item.PRNumber, "")
		snap.Body = o.updatePRStatusBlock(ctx, *item, snap, PRMergeStatus{
			Verdict:    "🔴 Closed (Stale after 7d)",
			HeadSHA:    snap.HeadSHA,
			CIStatus:   snap.CIStatus,
			CISummary:  snap.CISummary,
			Scores:     item.LastScores,
			PreviewURL: item.PreviewURL,
			UpdatedAt:  now,
		})
		_ = o.prGitHub.PostIssueComment(ctx, item.Owner, item.RepoName, item.PRNumber,
			"### 🧹 Auto-Closed Stale Autonomous PR\n\nClosing this autonomous pull request after 7 days with no merge or reviewer activity to keep the repository clean. Reopen or trigger a fresh run anytime.")
		if cErr := o.prGitHub.ClosePullRequest(ctx, item.Owner, item.RepoName, item.PRNumber); cErr != nil {
			o.log.Warn("failed closing stale autonomous PR", "repo", item.Repo, "pr", item.PRNumber, "err", cErr)
			return true, false
		}
		o.releaseLinkedIssuesOnPRClosedWithoutMerge(ctx, item.Owner, item.RepoName, snap.URL, item.LinkedIssues, snap.Body, "Auto-closed after 7 days with no merge or reviewer activity.", "", "stale_close", false)
		reviewTicket := fmt.Sprintf("pr:%s:%d", strings.ToLower(item.Repo), item.PRNumber)
		_ = o.store.CancelPendingApprovalsForTicket(ctx, reviewTicket, "auto-closed: PR stale after 7 days")
		o.cleanupPRPreviewIfConfigured(ctx, item.Repo, item.PRNumber)
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			ActorID:    primaryAdminID,
			EventType:  "pr_stale_closed",
			BeforeText: fmt.Sprintf("%s #%d: %s", item.Repo, item.PRNumber, truncateRunes(item.Title, 80)),
			AfterText:  fmt.Sprintf("Auto-closed stale PR after 7 days: %s", snap.URL),
			Decision:   "stale_closed",
		})
		return false, true
	}

	return true, false
}

func (o *Orchestrator) notifyPRSpendCapOnce(ctx context.Context, item *trackedPRReview, snap builder.PRSnapshot, primaryAdminID int64) {
	if item.SpendCapNotified {
		return
	}
	item.SpendCapNotified = true
	_ = o.prGitHub.PostIssueComment(ctx, item.Owner, item.RepoName, item.PRNumber,
		fmt.Sprintf("### 💰 Per-PR Automation Cap Reached\n\nThis autonomous PR reached its per-PR automation cap ($%.2f / %d human fix rounds). Pausing automatic pushes so a human reviewer can take over cleanly.", prReviewMaxSpendUSD, prReviewMaxHumanFixRounds))
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:    primaryAdminID,
		EventType:  "pr_spend_cap_reached",
		BeforeText: fmt.Sprintf("%s #%d", item.Repo, item.PRNumber),
		AfterText:  fmt.Sprintf("Paused further auto-fixes at est $%.2f on %s", item.EstimatedSpendUSD, snap.URL),
		Decision:   "spend_cap_paused",
	})
}

func (o *Orchestrator) dispatchHumanFeedbackFix(ctx context.Context, item trackedPRReview, snap builder.PRSnapshot, feedback []builder.PRComment) error {
	if o.cloudrun == nil {
		return fmt.Errorf("cloudrun runner unavailable")
	}
	var fb strings.Builder
	for _, c := range feedback {
		loc := ""
		if c.Path != "" {
			loc = fmt.Sprintf(" (%s:%d)", c.Path, c.Line)
		}
		state := ""
		if c.State != "" {
			state = " [" + c.State + "]"
		}
		fmt.Fprintf(&fb, "- @%s%s%s: %s\n", c.Author, state, loc, truncateRunes(c.Body, 600))
	}
	authorName, authorEmail := parseNameEmail(o.wl.PRCommitAuthor)
	if authorName == "" || authorEmail == "" {
		authorName, authorEmail = parseNameEmail(o.wl.PRCoAuthor)
	}
	objective := fmt.Sprintf(
		"Address human reviewer feedback on open GitHub Pull Request #%d (%s) in repository %s on branch %s.\n"+
			"Human Reviewer Feedback:\n%s\n"+
			"Steps:\n"+
			"1) Work directly in pre-cloned /workspace/repo on branch %s.\n"+
			"2) Implement every requested change cleanly and add or update regression tests.\n"+
			"3) Run gofmt, go vet ./..., and go test -race -count=1 ./... (or the repo's native test suite) until every check passes.\n"+
			"4) Commit and push to origin %s.\n"+
			"5) Use native github_pr (action='comment') on PR #%d to post a crisp summary of each human comment addressed and the exact verification commands passed.\n\n%s",
		item.PRNumber, snap.URL, item.Repo, item.Branch, fb.String(), item.Branch, item.Branch, item.PRNumber, o.prAuthorshipAndBodyRules(),
	)
	payloadMap := map[string]any{
		"objective": objective,
		"repo":      item.Repo,
		"branch":    item.Branch,
		"pr_number": item.PRNumber,
		"mode":      "self_improve_pr_fix",
		"submode":   "human_feedback",
		"max_turns": 40,
	}
	if authorName != "" && authorEmail != "" {
		payloadMap["git_author_name"] = authorName
		payloadMap["git_author_email"] = authorEmail
	}
	payload, _ := json.Marshal(payloadMap)
	_, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		Kind:        "agent_task",
		PayloadJSON: string(payload),
	})
	if o.telemetry != nil {
		o.telemetry.RecordEvent("cloudrun_dispatch", err == nil)
	}
	return err
}

func (o *Orchestrator) dispatchPRRebase(ctx context.Context, item trackedPRReview, snap builder.PRSnapshot) error {
	if o.cloudrun == nil {
		return fmt.Errorf("cloudrun runner unavailable")
	}
	authorName, authorEmail := parseNameEmail(o.wl.PRCommitAuthor)
	if authorName == "" || authorEmail == "" {
		authorName, authorEmail = parseNameEmail(o.wl.PRCoAuthor)
	}
	objective := fmt.Sprintf(
		"Rebase open GitHub Pull Request #%d (%s) in repository %s on branch %s onto latest origin/main to resolve merge conflicts.\n"+
			"Steps:\n"+
			"1) Inside /workspace/repo on branch %s, if git rev-parse --is-shallow-repository is true run git fetch --unshallow origin; then run git fetch origin main and git rebase origin/main, resolving any conflicts cleanly without dropping PR behavior.\n"+
			"2) Run gofmt, go vet ./..., and targeted fast verification (e.g. go test -race -count=1 on touched packages or go test -race -short -count=1 ./...; avoid redundant slow full-repo browser E2E suites because GitHub CI runs the full matrix) until checks pass.\n"+
			"3) Push cleanly with git push --force-with-lease origin %s.\n"+
			"4) Use native github_pr (action='comment') on PR #%d with heading `### 🔀 Auto-Rebase Complete` summarizing conflict resolution and passing verification.\n\n%s",
		item.PRNumber, snap.URL, item.Repo, item.Branch, item.Branch, item.Branch, item.PRNumber, o.prAuthorshipAndBodyRules(),
	)
	payloadMap := map[string]any{
		"objective": objective,
		"repo":      item.Repo,
		"branch":    item.Branch,
		"pr_number": item.PRNumber,
		"mode":      "self_improve_pr_fix",
		"submode":   "auto_rebase",
		"max_turns": 25,
	}
	if authorName != "" && authorEmail != "" {
		payloadMap["git_author_name"] = authorName
		payloadMap["git_author_email"] = authorEmail
	}
	payload, _ := json.Marshal(payloadMap)
	_, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		Kind:        "agent_task",
		PayloadJSON: string(payload),
	})
	if o.telemetry != nil {
		o.telemetry.RecordEvent("cloudrun_dispatch", err == nil)
	}
	return err
}
