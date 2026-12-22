package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

const (
	selfImproveLastRunKey         = "self_improve_last_run_at"
	selfImproveLastFingerprintKey = "self_improve_last_fingerprint"
	selfImproveDailyCountPrefix   = "self_improve_prs_day:"
	selfImprovePendingJobsKey     = "cloudrun_pending_pr_jobs"
)

var githubPRURLRe = regexp.MustCompile(`https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/pull/[0-9]+`)

// SelfImproveResult summarizes one autonomous multi-persona self-improvement evaluation cycle.
type SelfImproveResult struct {
	SkippedIdle        bool
	ProposalsEvaluated int
	DispatchedPRs      int
	DecisionCards      int
	DroppedSilent      int
}

func (o *Orchestrator) selfImprovePanel() SelfImprovementPanel {
	if o.selfImprove != nil {
		return o.selfImprove
	}
	if p, ok := o.compiler.(SelfImprovementPanel); ok {
		return p
	}
	return nil
}

// RunAutonomousSelfImprovement runs on a bounded cadence (default 4h) inside the 24/7 supervisor.
// It is strictly change-triggered: if no new Master Book commits, no new runtime errors, and no new
// substantive meeting/group updates occurred since the last cycle, it exits immediately with $0 LLM spend
// and zero PRs (even for multiple days). Candidate proposals are critiqued by four personas and routed
// strictly by calibrated threshold (autonomous PR, team decision card, or silent drop).
func (o *Orchestrator) RunAutonomousSelfImprovement(ctx context.Context, now time.Time) (SelfImproveResult, error) {
	var res SelfImproveResult
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return res, err
	} else if paused {
		return res, policy.ErrSystemPaused
	}
	if len(o.wl.SelfImproveRepos) == 0 {
		return res, nil
	}
	panel := o.selfImprovePanel()
	if panel == nil {
		return res, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	intervalHours := o.wl.SelfImproveIntervalHours
	if intervalHours <= 0 {
		intervalHours = 4
	}
	if rawLast, ok, err := o.store.GetRuntimeValue(ctx, selfImproveLastRunKey); err == nil && ok && rawLast != "" {
		if lastRun, pErr := time.Parse(time.RFC3339, rawLast); pErr == nil {
			if now.Sub(lastRun) < time.Duration(intervalHours)*time.Hour {
				res.SkippedIdle = true
				return res, nil
			}
		}
	}

	// Build deterministic change-triggered signal fingerprint BEFORE making any LLM calls.
	fingerprint, recentBookDiffs, bookTOC, recentErrors, recentNotes, openTickets := o.collectSelfImproveSignals(ctx)
	if prevFP, ok, err := o.store.GetRuntimeValue(ctx, selfImproveLastFingerprintKey); err == nil && ok && prevFP == fingerprint {
		_ = o.store.SetRuntimeValue(ctx, selfImproveLastRunKey, now.UTC().Format(time.RFC3339))
		res.SkippedIdle = true
		return res, nil
	}

	// Mark run timestamp and fingerprint once we actually inspect fresh signals so we never loop on stale state.
	_ = o.store.SetRuntimeValue(ctx, selfImproveLastRunKey, now.UTC().Format(time.RFC3339))
	_ = o.store.SetRuntimeValue(ctx, selfImproveLastFingerprintKey, fingerprint)

	// Require at least one concrete fresh signal (Master Book update, runtime error, or recent working-memory note).
	if strings.TrimSpace(recentBookDiffs) == "" && strings.TrimSpace(recentErrors) == "" && strings.TrimSpace(recentNotes) == "" {
		res.SkippedIdle = true
		return res, nil
	}

	previousProposals := o.recentSelfImproveHistory(ctx)
	proposals, err := panel.DiscoverImprovements(ctx, SelfImproveDiscoveryRequest{
		AllowedRepos:     append([]string(nil), o.wl.SelfImproveRepos...),
		RecentBookDiffs:  recentBookDiffs,
		BookTOC:          bookTOC,
		RecentErrors:     recentErrors,
		RecentNotes:      recentNotes,
		OpenTickets:      openTickets,
		PreviousProposal: previousProposals,
	})
	if err != nil {
		return res, err
	}
	if len(proposals) == 0 {
		return res, nil
	}

	minScore := o.wl.SelfImproveMinScore
	if minScore <= 0 || minScore > 1 {
		minScore = 0.85
	}
	maxPRsPerDay := o.wl.SelfImproveMaxPRsPerDay
	if maxPRsPerDay <= 0 {
		maxPRsPerDay = 2
	}
	dayKey := selfImproveDailyCountPrefix + now.UTC().Format("2006-01-02")
	prsToday := 0
	if rawCount, ok, _ := o.store.GetRuntimeValue(ctx, dayKey); ok {
		prsToday, _ = strconv.Atoi(strings.TrimSpace(rawCount))
	}

	var primaryAdminID int64
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		primaryAdminID = admins[0].TelegramID
	}

	for _, prop := range proposals {
		if res.ProposalsEvaluated >= 3 {
			break
		}
		repo := strings.TrimSpace(prop.Repo)
		title := strings.TrimSpace(prop.Title)
		if repo == "" || title == "" || !o.isAllowedSelfImproveRepo(repo) {
			continue
		}
		propHash := selfImproveProposalKey(repo, title)
		if seen, ok, _ := o.store.GetRuntimeValue(ctx, propHash); ok && seen != "" {
			continue
		}
		// Per-repo deduplication before LLM scoring: skip duplicate proposals when an approval card or
		// Cloud Run Draft PR job for the same repository is already pending or in flight ($0 LLM cost).
		if o.hasActiveSelfImproveForRepo(ctx, repo) {
			o.log.Info("self-improve proposal skipped; repo already has active proposal or in-flight draft PR",
				"repo", repo, "title", title)
			continue
		}

		eval, eErr := panel.EvaluateProposal(ctx, prop, bookTOC)
		if eErr != nil {
			o.log.Warn("self-improve persona evaluation failed", "repo", repo, "title", title, "err", eErr)
			continue
		}
		eval = normalizePersonaEvaluation(eval, prop)
		res.ProposalsEvaluated++
		scorecard := formatPersonaScorecard(eval)

		// 1. Vetoed or below-bar proposal -> drop silently into private working memory so it is never repeated.
		productScore := personaScore(eval.Reviews, "product_value", eval.AvgScore)
		minFloor := minScore - 0.07
		if minFloor < 0.75 {
			minFloor = 0.75
		}
		if eval.Vetoed || (eval.MinScore < minFloor && !(productScore >= minScore && eval.NeedsHumanDecision)) || (!eval.NeedsHumanDecision && eval.AvgScore < minScore) {
			_ = o.store.SetRuntimeValue(ctx, propHash, "dropped:"+now.UTC().Format(time.RFC3339))
			if _, nErr := o.store.CreatePrivateNote(ctx, store.PrivateNote{
				OwnerUserID: primaryAdminID,
				SourceKind:  "self_improve_rejected",
				SourceRef:   repo + ":" + truncateRunes(title, 60),
				Sensitivity: "working_draft",
				Content:     fmt.Sprintf("[Dropped %s] %s (min=%.2f avg=%.2f veto=%v %s)\n%s", repo, title, eval.MinScore, eval.AvgScore, eval.Vetoed, eval.VetoReason, scorecard),
			}); nErr != nil {
				o.log.Warn("failed to save rejected self-improve note", "err", nErr)
			}
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				ActorID:    primaryAdminID,
				EventType:  "self_improve_dropped",
				BeforeText: fmt.Sprintf("%s: %s", repo, title),
				AfterText:  scorecard,
				Decision:   fmt.Sprintf("dropped:min=%.2f,veto=%v", eval.MinScore, eval.Vetoed),
			})
			res.DroppedSilent++
			continue
		}

		// 2. Genuine human product/UX direction call (needs_human_decision=true) -> ask team BEFORE coding.
		if eval.NeedsHumanDecision {
			question := strings.TrimSpace(eval.DecisionQuestion)
			if question == "" {
				question = fmt.Sprintf("[%s] %s 제안을 진행할지 방향 확인이 필요합니다.\n\n배경: %s\n\n검토 요약: %s", repo, title, truncateRunes(prop.ProblemEvidence, 160), truncateRunes(eval.Summary, 160))
			}
			opts := sanitizeOptions(eval.DecisionOptions)
			if len(opts) < 2 {
				opts = []string{"Draft PR 진행", "보류 후 추후 논의", "진행하지 않음"}
			}
			metaBytes, _ := json.Marshal(ProactiveDMMeta{
				Options:        opts,
				Rationale:      fmt.Sprintf("Strategic product direction call on %s (min=%.2f avg=%.2f). %s", repo, eval.MinScore, eval.AvgScore, truncateRunes(eval.Summary, 180)),
				RelevanceScore: eval.AvgScore,
				SourceKind:     "self_improve_decision",
				ShareTitle:     fmt.Sprintf("[%s] %s", repo, title),
			})
			aprID, aErr := o.store.CreateApproval(ctx, store.Approval{
				Kind:         "proactive_dm",
				TargetUserID: primaryAdminID,
				TicketID:     "improve:" + repo,
				Body:         question,
				MetadataJSON: string(metaBytes),
			})
			if aErr == nil {
				_ = o.store.SetRuntimeValue(ctx, propHash, "decision:"+aprID)
				o.notifyAdminsApproval(ctx, aprID, fmt.Sprintf("Self-Improve Decision (%s)", repo), truncateRunes(title, 100))
				_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
					ActorID:    primaryAdminID,
					EventType:  "self_improve_decision_queued",
					BeforeText: fmt.Sprintf("%s: %s", repo, title),
					AfterText:  scorecard,
					Decision:   "queued:" + aprID,
				})
				res.DecisionCards++
			}
			continue
		}

		// 3. Technical fix with zero vetoes and strong panel consensus (avg >= minScore, min >= minFloor):
		// In Draft-PR-First mode (self_improve_require_approval: false), dispatch Cloud Run to open a GitHub Draft PR
		// on a feature branch (never pushing to main) and link the PR back once ready.
		if prsToday >= maxPRsPerDay || o.cloudrun == nil {
			o.log.Info("self-improve PR deferred by daily cap or worker availability",
				"repo", repo, "title", title, "prs_today", prsToday, "cap", maxPRsPerDay)
			continue
		}
		if o.wl.SelfImproveRequireApproval {
			if o.issueGitHub() != nil {
				issueSnap, created, iErr := o.proposeGitHubIssue(ctx, repo, prop, eval, scorecard, primaryAdminID, now)
				if iErr == nil {
					if created {
						_ = o.store.SetRuntimeValue(ctx, propHash, fmt.Sprintf("issue:%s#%d", repo, issueSnap.Number))
						res.DecisionCards++
					} else {
						// Deduplicated against an existing open issue or daily cap reached.
						_ = o.store.SetRuntimeValue(ctx, propHash, "issue_dedup_or_capped:"+now.UTC().Format(time.RFC3339))
					}
					continue
				}
				o.log.Warn("github issue proposal failed; falling back to approval inbox", "repo", repo, "title", title, "err", iErr)
			}
			prMeta, _ := json.Marshal(selfImprovePRMeta{
				Repo:          repo,
				Title:         title,
				TriggerSource: prop.TriggerSource,
				MinScore:      eval.MinScore,
				AvgScore:      eval.AvgScore,
				Scorecard:     scorecard,
				Rationale:     fmt.Sprintf("4-persona consensus (min %.2f, avg %.2f) on %s triggered by %s.\n%s", eval.MinScore, eval.AvgScore, repo, prop.TriggerSource, scorecard),
			})
			draftSpec := fmt.Sprintf("Repo: %s\nTitle: %s\nTrigger: %s\n\nEvidence:\n%s\n\nProposed Change:\n%s\n\n4-Persona Scorecard (min %.2f, avg %.2f):\n%s",
				repo, title, prop.TriggerSource, prop.ProblemEvidence, prop.ProposedChange, eval.MinScore, eval.AvgScore, scorecard)
			aprID, aErr := o.store.CreateApproval(ctx, store.Approval{
				Kind:         "self_improve_pr",
				TargetUserID: primaryAdminID,
				TicketID:     "improve:" + repo,
				Body:         draftSpec,
				MetadataJSON: string(prMeta),
			})
			if aErr == nil {
				_ = o.store.SetRuntimeValue(ctx, propHash, "queued_pr:"+aprID)
				o.notifyAdminsApproval(ctx, aprID, fmt.Sprintf("PR Proposal (%s)", repo), truncateRunes(title, 100))
				_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
					ActorID:    primaryAdminID,
					EventType:  "self_improve_pr_queued",
					BeforeText: fmt.Sprintf("%s: %s", repo, title),
					AfterText:  scorecard,
					Decision:   "queued:" + aprID,
				})
				res.DecisionCards++
			}
			continue
		}
		exec, branchName, dErr := o.dispatchAutonomousImprovePR(ctx, repo, prop, eval, scorecard)
		if dErr != nil {
			o.log.Warn("autonomous self-improve cloudrun dispatch failed", "repo", repo, "title", title, "err", dErr)
			continue
		}
		linkedIssues := builder.ExtractIssueNumbers(repo, prop.Title+"\n"+prop.TriggerSource+"\n"+prop.ProblemEvidence+"\n"+prop.ProposedChange)
		o.trackCloudRunPRJobWithDevTask(ctx, exec, repo, title, branchName, "", now, linkedIssues...)
		o.notifyIssuesDevStarted(ctx, repo, linkedIssues, exec.TaskID, branchName)
		prsToday++
		_ = o.store.SetRuntimeValue(ctx, dayKey, strconv.Itoa(prsToday))
		_ = o.store.SetRuntimeValue(ctx, propHash, "dispatched:"+exec.TaskID)
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			ActorID:    primaryAdminID,
			EventType:  "self_improve_pr_dispatched",
			BeforeText: fmt.Sprintf("%s: %s", repo, title),
			AfterText:  fmt.Sprintf("task=%s branch=%s exec=%s\n%s", exec.TaskID, branchName, exec.Name, scorecard),
			Decision:   fmt.Sprintf("draft_pr_dispatched:min=%.2f,avg=%.2f", eval.MinScore, eval.AvgScore),
		})
		o.notifyAdminsHTML(ctx, fmt.Sprintf(
			"<b>PR Worker Dispatched</b>\n<i>Trigger: %s</i>\n\n<code>%s</code>\n• <b>%s</b>\n• Branch: <code>%s</code>\n• Panel consensus: min %.2f, avg %.2f\n• Mode: Ready-for-Review PR (1-round 3-persona diff review before merge)\n• Worker execution: <code>%s</code>",
			html.EscapeString(prop.TriggerSource),
			html.EscapeString(repo),
			html.EscapeString(title),
			html.EscapeString(branchName),
			eval.MinScore,
			eval.AvgScore,
			html.EscapeString(exec.TaskID),
		))
		res.DispatchedPRs++
	}

	return res, nil
}

func (o *Orchestrator) collectSelfImproveSignals(ctx context.Context) (fingerprint, recentBookDiffs, bookTOC, recentErrors, recentNotes, openTickets string) {
	var fpParts []string

	// 1. Master Book latest commit SHA and recent diffs.
	if book := o.bookForScout(); book != nil {
		if toc, err := book.TableOfContents(ctx); err == nil {
			bookTOC = truncateRunes(extractCompactTOC(toc), 5000)
		}
		if watcher, ok := book.(ghostbook.BookWatcher); ok {
			if commits, err := watcher.ListRecentChanges(ctx, 5); err == nil && len(commits) > 0 {
				fpParts = append(fpParts, "book:"+commits[0].CommitSHA)
				var b strings.Builder
				for i, c := range commits {
					if i >= 3 {
						break
					}
					fmt.Fprintf(&b, "- [%s] %s (%s)\n", c.CommitSHA, c.CommitMessage, strings.Join(c.FilesChanged, ", "))
				}
				recentBookDiffs = b.String()
			}
		}
	}

	// 2. Runtime telemetry errors since startup.
	if o.telemetry != nil {
		snap := o.telemetry.Snapshot()
		totalErrs := snap.Counters.LLMErrors + snap.Counters.ToolErrors + snap.Counters.HTTPErrors
		if totalErrs > 0 || len(snap.RecentErrors) > 0 {
			lastErrTS := ""
			if len(snap.RecentErrors) > 0 {
				lastErrTS = snap.RecentErrors[0].Time
			}
			fpParts = append(fpParts, fmt.Sprintf("err:%d:%s", totalErrs, lastErrTS))
			var eb strings.Builder
			for i, e := range snap.RecentErrors {
				if i >= 8 {
					break
				}
				fmt.Fprintf(&eb, "- [%s] %s: %s\n", e.Level, e.Time, truncateRunes(e.Msg, 180))
			}
			recentErrors = eb.String()
		}
	}

	// 3. Recent substantive working notes (group digests, meeting notes, rejection feedback).
	var adminID int64
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		adminID = admins[0].TelegramID
	}
	if notes, err := o.store.ListPrivateNotesForUser(ctx, adminID, true, 8); err == nil && len(notes) > 0 {
		var nb strings.Builder
		var latestNoteTS string
		for _, n := range notes {
			if n.SourceKind == "self_improve_rejected" {
				continue
			}
			if latestNoteTS == "" {
				latestNoteTS = n.UpdatedAt.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(&nb, "- [%s] %s\n", n.SourceKind, truncateRunes(n.Content, 240))
		}
		if latestNoteTS != "" {
			fpParts = append(fpParts, "note:"+latestNoteTS)
		}
		recentNotes = nb.String()
	}

	// 4. Open /board gap tickets.
	if tickets, err := o.store.ListAllTickets(ctx); err == nil {
		var tb strings.Builder
		for _, t := range tickets {
			if t.Status == "resolved" {
				continue
			}
			fmt.Fprintf(&tb, "- [%s] (%s): %s\n", t.ID, t.Chapter, t.Title)
		}
		openTickets = tb.String()
	}

	// 5. Cross-service observability signals (companion daemons health, /api/telemetry, Cloud Logging, and CI failures).
	if obsFP, obsText := o.formatObservabilitySignals(ctx); obsFP != "" && obsText != "" {
		fpParts = append(fpParts, obsFP)
		if recentErrors != "" {
			recentErrors += "\n"
		}
		recentErrors += obsText
	}

	// 6. Recent GhostBook friction and editorial halt trajectories so book tooling pain drives targeted PRs.
	if trajs, err := o.store.ListRecentTrajectories(ctx, 25); err == nil && len(trajs) > 0 {
		var fb strings.Builder
		frictionCount := 0
		for _, tr := range trajs {
			et := strings.ToLower(strings.TrimSpace(tr.EventType))
			if strings.Contains(et, "editorial_gate_halted") ||
				strings.Contains(et, "surgical_patch_failed") ||
				strings.Contains(et, "ghostbook") ||
				strings.Contains(strings.ToLower(tr.AfterText), "patch_chapter") {
				fmt.Fprintf(&fb, "- [book_friction:%s] %s -> %s\n", tr.EventType, truncateRunes(tr.BeforeText, 90), truncateRunes(tr.AfterText, 160))
				frictionCount++
				if frictionCount >= 5 {
					break
				}
			}
		}
		if frictionCount > 0 {
			fpParts = append(fpParts, fmt.Sprintf("book_friction:%d", frictionCount))
			if recentErrors != "" {
				recentErrors += "\n"
			}
			recentErrors += fb.String()
		}
	}

	if len(fpParts) == 0 {
		fingerprint = "idle:empty"
	} else {
		sum := sha256.Sum256([]byte(strings.Join(fpParts, "|")))
		fingerprint = hex.EncodeToString(sum[:12])
	}
	return fingerprint, recentBookDiffs, bookTOC, recentErrors, recentNotes, openTickets
}

func (o *Orchestrator) recentSelfImproveHistory(ctx context.Context) string {
	var adminID int64
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		adminID = admins[0].TelegramID
	}
	notes, err := o.store.ListPrivateNotesForUser(ctx, adminID, true, 20)
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, n := range notes {
		if n.SourceKind == "self_improve_rejected" {
			fmt.Fprintf(&b, "- %s\n", truncateRunes(n.Content, 160))
		}
	}
	return b.String()
}

func (o *Orchestrator) isAllowedSelfImproveRepo(repo string) bool {
	if o.wl == nil {
		return false
	}
	for _, allowed := range o.wl.SelfImproveRepos {
		if strings.EqualFold(strings.TrimSpace(allowed), strings.TrimSpace(repo)) {
			return true
		}
	}
	return false
}

func selfImproveProposalKey(repo, title string) string {
	norm := strings.ToLower(strings.TrimSpace(repo) + "|" + strings.TrimSpace(title))
	sum := sha256.Sum256([]byte(norm))
	return "self_improve_seen:" + hex.EncodeToString(sum[:8])
}

func normalizePersonaEvaluation(eval PersonaPanelEvaluation, prop ImprovementProposal) PersonaPanelEvaluation {
	if len(eval.Reviews) == 0 {
		eval.Vetoed = true
		eval.VetoReason = "missing persona reviews"
		return eval
	}
	minS := 1.0
	var sum float64
	vetoed := eval.Vetoed
	vetoReason := strings.TrimSpace(eval.VetoReason)
	needsHuman := eval.NeedsHumanDecision || prop.NeedsHumanDecision
	for i := range eval.Reviews {
		r := &eval.Reviews[i]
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
		if r.Veto {
			vetoed = true
			if vetoReason == "" {
				vetoReason = fmt.Sprintf("%s vetoed: %s", r.Persona, truncateRunes(r.Critique, 120))
			}
		}
		if r.NeedsHumanDecision {
			needsHuman = true
		}
	}
	eval.MinScore = minS
	eval.AvgScore = sum / float64(len(eval.Reviews))
	eval.Vetoed = vetoed
	eval.VetoReason = vetoReason
	eval.NeedsHumanDecision = needsHuman
	return eval
}

func personaScore(reviews []PersonaReview, name string, fallback float64) float64 {
	for _, r := range reviews {
		if strings.EqualFold(strings.TrimSpace(r.Persona), name) {
			return r.Score
		}
	}
	return fallback
}

func formatPersonaScorecard(eval PersonaPanelEvaluation) string {
	var b strings.Builder
	for _, r := range eval.Reviews {
		flag := ""
		if r.Veto {
			flag = " [VETO]"
		} else if r.NeedsHumanDecision {
			flag = " [NEEDS_HUMAN]"
		}
		fmt.Fprintf(&b, "- %s: %.2f%s — %s\n", r.Persona, r.Score, flag, truncateRunes(strings.TrimSpace(r.Critique), 140))
	}
	return strings.TrimSpace(b.String())
}

type selfImprovePRMeta struct {
	Repo          string  `json:"repo"`
	Title         string  `json:"title"`
	TriggerSource string  `json:"trigger_source"`
	MinScore      float64 `json:"min_score"`
	AvgScore      float64 `json:"avg_score"`
	Scorecard     string  `json:"scorecard"`
	Rationale     string  `json:"rationale"`
}

func parseNameEmail(spec string) (name, email string) {
	s := strings.TrimSpace(spec)
	if lt := strings.Index(s, "<"); lt >= 0 {
		if gt := strings.Index(s[lt:], ">"); gt > 1 {
			name = strings.TrimSpace(s[:lt])
			email = strings.TrimSpace(s[lt+1 : lt+gt])
			return name, email
		}
	}
	return s, ""
}

func (o *Orchestrator) prAuthorshipAndBodyRules() string {
	commitAuthor := strings.TrimSpace(o.wl.PRCommitAuthor)
	coAuthor := strings.TrimSpace(o.wl.PRCoAuthor)
	var b strings.Builder
	b.WriteString("MANDATORY PR BODY STRUCTURE (tight, scannable Strunk & White prose for a busy human reviewer; zero middots, em dashes, or filler):\n")
	b.WriteString("Start with a 5-row At-a-Glance table BEFORE Section 1:\n")
	b.WriteString("| Field | Summary |\n| :--- | :--- |\n| **Problem** | 1-sentence defect or trigger |\n| **Change** | 1-sentence before to after |\n| **Scope** | Exact files and `git diff --stat` LOC delta |\n| **Trade-Off** | Net-positive vs. net-negative verdict |\n| **Verification** | `go vet`, `CGO_ENABLED=1 go test -race`, and static build status |\n\n")
	b.WriteString("## 1. Why\n2-3 sentences stating the concrete defect, telemetry signal, or Master Book trigger.\n")
	b.WriteString("## 2. Before and After\nCrisp bullets contrasting previous behavior against new behavior.\n")
	b.WriteString("## 3. Impact and Trade-Offs\nTangible user or operator benefit plus an honest net-positive vs. net-negative check.\n")
	b.WriteString("## 4. Complexity Audit\nExact files touched, `git diff --stat` LOC delta, any new state or dependencies, and why payoff justifies complexity.\n")
	b.WriteString("## 5. Verification\nExact `go vet ./...`, `CGO_ENABLED=1 go test -race -count=1 ./...`, and static build pass output.\n")
	b.WriteString("\nGITHUB ISSUE LINKING: If this pull request resolves one or more GitHub issues, include `Closes #<number>` lines in the PR body so GitHub links and closes them on merge.\n")
	if name, email := parseNameEmail(commitAuthor); name != "" && email != "" {
		fmt.Fprintf(&b, "\nGIT COMMIT AUTHOR (REQUIRED before committing): Run `git config user.name %q && git config user.email %q` so the primary git author is distinct from the co-author trailer and GitHub displays both authors.", name, email)
	}
	if coAuthor != "" {
		fmt.Fprintf(&b, "\nCOMMIT CO-AUTHOR TRAILER (REQUIRED on every git commit): Append a blank line followed by `Co-authored-by: %s` at the end of every commit message.", coAuthor)
	}
	return b.String()
}

func (o *Orchestrator) executeSelfImproveApproval(ctx context.Context, apr store.Approval, adminID int64) error {
	if o.cloudrun == nil {
		return fmt.Errorf("cloudrun worker not configured")
	}
	var meta selfImprovePRMeta
	_ = json.Unmarshal([]byte(apr.MetadataJSON), &meta)
	repo := strings.TrimSpace(meta.Repo)
	if repo == "" || !o.isAllowedSelfImproveRepo(repo) {
		return fmt.Errorf("repository %q is not in self_improve_repos", repo)
	}
	branchName := fmt.Sprintf("agent/approved-%d", time.Now().UTC().Unix())
	linkedIssues := builder.ExtractIssueNumbers(repo, apr.Body+"\n"+meta.Title+"\n"+meta.TriggerSource)
	issueCloseNote := ""
	if closes := formatClosesLines(linkedIssues); closes != "" {
		issueCloseNote = fmt.Sprintf("\n7) Include these exact closing lines in the Pull Request body so GitHub links and auto-closes the issue on merge:\n%s\n", closes)
	}
	taskPrompt := fmt.Sprintf(
		"Admin-approved self-improvement READY-FOR-REVIEW PR for repository https://github.com/%s.git.\n\n%s\n\n"+
			"STRICT RULES:\n"+
			"1) Shallow-clone https://x-access-token:${GITHUB_TOKEN}@github.com/%s.git into /workspace/repo.\n"+
			"2) Create feature branch %s (NEVER commit or push to main, NEVER merge).\n"+
			"3) Implement the approved change cleanly with full unit tests and zero real PII, emails, tokens, or organization names.\n"+
			"4) Run full repository verification and verify green.\n"+
			"5) Push branch %s and open a Draft GitHub Pull Request (\"draft\": true via GitHub REST API POST https://api.github.com/repos/%s/pulls using Authorization: Bearer ${GITHUB_TOKEN}) so GitHub Actions CI runs while GhostTeam completes blind review and auto-promotes to Ready for Review on GO.\n"+
			"6) Include the exact created GitHub Pull Request URL (https://github.com/%s/pull/<number>) verbatim in your final answer.%s\n\n%s",
		repo, strings.TrimSpace(apr.Body), repo, branchName, branchName, repo, repo, issueCloseNote, o.prAuthorshipAndBodyRules(),
	)
	authorName, authorEmail := parseNameEmail(o.wl.PRCommitAuthor)
	payloadMap := map[string]any{
		"repo":      repo,
		"branch":    branchName,
		"objective": taskPrompt,
		"mode":      "self_improve_pr",
		"max_turns": 36,
	}
	if authorName != "" && authorEmail != "" {
		payloadMap["git_author_name"] = authorName
		payloadMap["git_author_email"] = authorEmail
	}
	payload, _ := json.Marshal(payloadMap)
	exec, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		Kind:        "agent_task",
		PayloadJSON: string(payload),
	})
	if err != nil {
		if o.telemetry != nil {
			o.telemetry.RecordEvent("cloudrun_dispatch", false)
		}
		return err
	}
	if o.telemetry != nil {
		o.telemetry.RecordEvent("cloudrun_dispatch", true)
	}
	o.trackCloudRunPRJobWithDevTask(ctx, exec, repo, meta.Title, branchName, "", time.Now().UTC(), linkedIssues...)
	o.notifyIssuesDevStarted(ctx, repo, linkedIssues, exec.TaskID, branchName)
	dayKey := selfImproveDailyCountPrefix + time.Now().UTC().Format("2006-01-02")
	prsToday := 0
	if rawCount, ok, _ := o.store.GetRuntimeValue(ctx, dayKey); ok {
		prsToday, _ = strconv.Atoi(strings.TrimSpace(rawCount))
	}
	_ = o.store.SetRuntimeValue(ctx, dayKey, strconv.Itoa(prsToday+1))
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:    adminID,
		EventType:  "self_improve_pr_dispatched",
		BeforeText: fmt.Sprintf("%s: %s", repo, meta.Title),
		AfterText:  fmt.Sprintf("approved=%s task=%s exec=%s", apr.ID, exec.TaskID, exec.Name),
		Decision:   "approved_and_dispatched",
	})
	o.notifyAdminsHTML(ctx, fmt.Sprintf(
		"<b>Approved PR Worker Dispatched</b>\n<i>Trigger: %s</i>\n\n<code>%s</code>\n• <b>%s</b>\n• Worker execution: <code>%s</code>",
		html.EscapeString(meta.TriggerSource),
		html.EscapeString(repo),
		html.EscapeString(meta.Title),
		html.EscapeString(exec.TaskID),
	))
	return nil
}

func (o *Orchestrator) hasActiveSelfImproveForRepo(ctx context.Context, repo string) bool {
	ticketRef := "improve:" + strings.TrimSpace(repo)
	if ok, _ := o.store.HasPendingApprovalForTicket(ctx, "self_improve_pr", ticketRef); ok {
		return true
	}
	if ok, _ := o.store.HasPendingApprovalForTicket(ctx, "proactive_dm", ticketRef); ok {
		return true
	}
	if raw, exists, _ := o.store.GetRuntimeValue(ctx, selfImprovePendingJobsKey); exists && strings.TrimSpace(raw) != "" {
		var jobs []trackedWorkerJob
		if json.Unmarshal([]byte(raw), &jobs) == nil {
			for _, j := range jobs {
				if strings.EqualFold(strings.TrimSpace(j.Repo), strings.TrimSpace(repo)) {
					return true
				}
			}
		}
	}
	if o.hasQueuedPRReviewForRepo(ctx, repo) {
		return true
	}
	return false
}

func (o *Orchestrator) dispatchAutonomousImprovePR(ctx context.Context, repo string, prop ImprovementProposal, eval PersonaPanelEvaluation, scorecard string) (cloudrun.Execution, string, error) {
	branchName := fmt.Sprintf("agent/pr-%d", time.Now().UTC().Unix())
	linkedIssues := builder.ExtractIssueNumbers(repo, prop.Title+"\n"+prop.TriggerSource+"\n"+prop.ProblemEvidence+"\n"+prop.ProposedChange)
	issueCloseNote := ""
	if closes := formatClosesLines(linkedIssues); closes != "" {
		issueCloseNote = fmt.Sprintf("\n7) Include these exact closing lines in the Pull Request body so GitHub links and auto-closes the issue on merge:\n%s\n", closes)
	}
	taskPrompt := fmt.Sprintf(
		"Autonomous multi-persona self-improvement DRAFT PR for repository https://github.com/%s.git.\n"+
			"Title: %s\n"+
			"Trigger source: %s\n"+
			"Evidence: %s\n"+
			"Proposed change: %s\n\n"+
			"Multi-Persona Panel Scorecard (min=%.2f, avg=%.2f):\n%s\n\n"+
			"STRICT RULES:\n"+
			"1) Shallow-clone https://x-access-token:${GITHUB_TOKEN}@github.com/%s.git into /workspace/repo.\n"+
			"2) Create feature branch %s (NEVER commit or push to main, NEVER merge).\n"+
			"3) Implement the change cleanly with full unit tests and zero real PII, emails, tokens, or organization names.\n"+
			"4) Run full repository verification (go vet, go test -race, static build or repo verify scripts) and verify green.\n"+
			"5) Push branch %s and open a Draft GitHub Pull Request (\"draft\": true via GitHub REST API POST https://api.github.com/repos/%s/pulls using Bearer ${GITHUB_TOKEN}) so GitHub Actions CI runs while GhostTeam completes blind review and auto-promotes to Ready for Review on GO.\n"+
			"6) Include the exact created GitHub Pull Request URL (https://github.com/%s/pull/<number>) verbatim in your final answer.%s\n\n%s",
		repo, prop.Title, prop.TriggerSource, prop.ProblemEvidence, prop.ProposedChange,
		eval.MinScore, eval.AvgScore, scorecard, repo, branchName, branchName, repo, repo, issueCloseNote, o.prAuthorshipAndBodyRules(),
	)
	authorName, authorEmail := parseNameEmail(o.wl.PRCommitAuthor)
	payloadMap := map[string]any{
		"repo":      repo,
		"branch":    branchName,
		"objective": taskPrompt,
		"mode":      "self_improve_pr",
		"max_turns": 36,
	}
	if authorName != "" && authorEmail != "" {
		payloadMap["git_author_name"] = authorName
		payloadMap["git_author_email"] = authorEmail
	}
	payload, _ := json.Marshal(payloadMap)
	exec, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		Kind:        "agent_task",
		PayloadJSON: string(payload),
	})
	if o.telemetry != nil {
		o.telemetry.RecordEvent("cloudrun_dispatch", err == nil)
	}
	return exec, branchName, err
}

type trackedWorkerJob struct {
	TaskID       string    `json:"task_id"`
	DevTaskID    string    `json:"dev_task_id,omitempty"`
	Repo         string    `json:"repo"`
	Title        string    `json:"title"`
	Branch       string    `json:"branch"`
	ResultGCSURI string    `json:"result_gcs_uri"`
	LinkedIssues []int     `json:"linked_issues,omitempty"`
	DispatchedAt time.Time `json:"dispatched_at"`
}

func (o *Orchestrator) trackCloudRunPRJob(ctx context.Context, exec cloudrun.Execution, repo, title, branch string, now time.Time) {
	o.trackCloudRunPRJobWithDevTask(ctx, exec, repo, title, branch, "", now)
}

func (o *Orchestrator) trackCloudRunPRJobWithDevTask(ctx context.Context, exec cloudrun.Execution, repo, title, branch, devTaskID string, now time.Time, linkedIssues ...int) {
	if strings.TrimSpace(exec.ResultGCSURI) == "" || strings.TrimSpace(exec.TaskID) == "" {
		return
	}
	o.prGateMu.Lock()
	defer o.prGateMu.Unlock()
	var jobs []trackedWorkerJob
	if raw, ok, _ := o.store.GetRuntimeValue(ctx, selfImprovePendingJobsKey); ok && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &jobs)
	}
	for _, j := range jobs {
		if j.TaskID == exec.TaskID {
			return
		}
	}
	jobs = append(jobs, trackedWorkerJob{
		TaskID:       exec.TaskID,
		DevTaskID:    strings.TrimSpace(devTaskID),
		Repo:         strings.TrimSpace(repo),
		Title:        strings.TrimSpace(title),
		Branch:       strings.TrimSpace(branch),
		ResultGCSURI: strings.TrimSpace(exec.ResultGCSURI),
		LinkedIssues: mergeUniqueInts(linkedIssues),
		DispatchedAt: now.UTC(),
	})
	if b, err := json.Marshal(jobs); err == nil {
		_ = o.store.SetRuntimeValue(ctx, selfImprovePendingJobsKey, string(b))
	}
}

// ReconcileCloudRunPRJobs checks tracked self-improvement Cloud Run executions via non-blocking GCS result reads,
// notifies pilot_admin with clickable GitHub PR links and summaries once finished, and expires stale runs after 2h.
func (o *Orchestrator) ReconcileCloudRunPRJobs(ctx context.Context, now time.Time) int {
	o.prGateMu.Lock()
	defer o.prGateMu.Unlock()
	if paused, _ := o.store.IsPaused(ctx); paused {
		return 0
	}
	if o.cloudrun == nil {
		return 0
	}
	reader, ok := o.cloudrun.(CloudRunResultReader)
	if !ok {
		return 0
	}
	raw, exists, err := o.store.GetRuntimeValue(ctx, selfImprovePendingJobsKey)
	if err != nil || !exists || strings.TrimSpace(raw) == "" {
		return 0
	}
	var jobs []trackedWorkerJob
	if err := json.Unmarshal([]byte(raw), &jobs); err != nil || len(jobs) == 0 {
		return 0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var primaryAdminID int64
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		primaryAdminID = admins[0].TelegramID
	}

	var remaining []trackedWorkerJob
	completed := 0
	for _, job := range jobs {
		data, rErr := reader.ReadGCSResult(ctx, job.ResultGCSURI)
		if rErr != nil {
			if errors.Is(rErr, os.ErrNotExist) {
				if !job.DispatchedAt.IsZero() && now.Sub(job.DispatchedAt) > 2*time.Hour {
					if job.DevTaskID != "" {
						_, _ = o.store.UpdateDevTask(ctx, store.DevTask{
							ID:      job.DevTaskID,
							Status:  "failed",
							Summary: "Worker timed out after 2 hours without publishing a result.",
						})
					}
					o.notifyAdminsHTML(ctx, fmt.Sprintf(
						"<b>PR Worker Timed Out</b>\n\n<code>%s</code>\n• <b>%s</b>\n• Task <code>%s</code> did not publish a GCS result within 2 hours.",
						html.EscapeString(job.Repo), html.EscapeString(job.Title), html.EscapeString(job.TaskID),
					))
					_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
						ActorID:    primaryAdminID,
						EventType:  "self_improve_pr_timeout",
						BeforeText: fmt.Sprintf("%s: %s", job.Repo, job.Title),
						AfterText:  job.TaskID,
						Decision:   "timeout",
					})
					completed++
					continue
				}
				remaining = append(remaining, job)
				continue
			}
			o.log.Warn("cloudrun pr result read error", "task_id", job.TaskID, "err", rErr)
			remaining = append(remaining, job)
			continue
		}

		var parsed struct {
			Status      string `json:"status"`
			PRURL       string `json:"pr_url"`
			Summary     string `json:"summary"`
			FinalAnswer string `json:"final_answer"`
			Answer      string `json:"answer"`
			Error       string `json:"error"`
		}
		_ = json.Unmarshal(data, &parsed)
		status := strings.TrimSpace(parsed.Status)
		if status == "" {
			status = "completed"
		}
		summary := strings.TrimSpace(parsed.Summary)
		if summary == "" {
			summary = strings.TrimSpace(parsed.FinalAnswer)
		}
		if summary == "" {
			summary = strings.TrimSpace(parsed.Answer)
		}
		if summary == "" {
			summary = strings.TrimSpace(parsed.Error)
		}
		prURL := strings.TrimSpace(parsed.PRURL)
		if prURL == "" {
			prURL = githubPRURLRe.FindString(string(data))
		}

		isIncompleteOrFailed := strings.EqualFold(status, "error") ||
			strings.EqualFold(status, "failed") ||
			strings.EqualFold(status, "incomplete") ||
			prURL == ""

		var msg strings.Builder
		if strings.EqualFold(status, "error") || strings.EqualFold(status, "failed") {
			fmt.Fprintf(&msg, "<b>PR Worker Failed</b>\n\n<code>%s</code>\n• <b>%s</b>",
				html.EscapeString(job.Repo), html.EscapeString(job.Title))
		} else if prURL == "" || strings.EqualFold(status, "incomplete") {
			fmt.Fprintf(&msg, "<b>PR Worker Incomplete (No PR Opened)</b>\n\n<code>%s</code>\n• <b>%s</b>",
				html.EscapeString(job.Repo), html.EscapeString(job.Title))
		} else {
			fmt.Fprintf(&msg, "<b>PR Worker Finished</b>\n\n<code>%s</code>\n• <b>%s</b>",
				html.EscapeString(job.Repo), html.EscapeString(job.Title))
		}
		if job.Branch != "" {
			fmt.Fprintf(&msg, "\n• Branch: <code>%s</code>", html.EscapeString(job.Branch))
		}
		if summary != "" {
			if cleanSummary := cleanTelegramSnippet(summary, 280); cleanSummary != "" {
				fmt.Fprintf(&msg, "\n• %s", html.EscapeString(cleanSummary))
			}
		}
		if prURL != "" {
			linkedIssues := mergeUniqueInts(job.LinkedIssues, builder.ExtractClosingIssueNumbers(job.Repo, summary))
			o.notifyIssuesPROpened(ctx, job.Repo, linkedIssues, prURL)
			if o.prGitHub != nil && o.prReviewPanel() != nil && o.enqueuePRForReviewLocked(ctx, job.Repo, job.Title, job.Branch, prURL, job.TaskID, summary, now, linkedIssues...) {
				fmt.Fprintf(&msg, "\n• Entered Draft PR review gate; waiting for CI and 3-persona blind review before promoting to Ready for Merge")
				fmt.Fprintf(&msg, "\n\n<a href=\"%s\">View Pull Request on GitHub</a>", html.EscapeString(prURL))
			} else {
				fmt.Fprintf(&msg, "\n\n<a href=\"%s\">Open Pull Request on GitHub</a>", html.EscapeString(prURL))
				reviewMeta, _ := json.Marshal(map[string]any{
					"repo":      job.Repo,
					"title":     job.Title,
					"branch":    job.Branch,
					"pr_url":    prURL,
					"status":    status,
					"rationale": fmt.Sprintf("Autonomous Ready-for-Review PR opened on %s (branch %s). Inspect diff, CI status, and net-positive trade-offs on GitHub before merging.", job.Repo, job.Branch),
				})
				reviewTicket := "pr:" + job.Repo + ":" + job.TaskID
				if hasPending, _ := o.store.HasPendingApprovalForTicket(ctx, "draft_pr_review", reviewTicket); !hasPending {
					_, _ = o.store.CreateApproval(ctx, store.Approval{
						Kind:         "draft_pr_review",
						TargetUserID: primaryAdminID,
						TicketID:     reviewTicket,
						Body:         fmt.Sprintf("Repo: %s\nTitle: %s\nBranch: %s\nPR: %s\n\n%s", job.Repo, job.Title, job.Branch, prURL, truncateRunes(summary, 900)),
						MetadataJSON: string(reviewMeta),
					})
				}
			}
		} else if len(job.LinkedIssues) > 0 {
			o.notifyIssuesDevIncomplete(ctx, job.Repo, job.LinkedIssues, job.TaskID, job.Branch, summary)
		}
		if job.DevTaskID != "" {
			devStatus := "completed"
			if isIncompleteOrFailed {
				devStatus = "failed"
			}
			_, _ = o.store.UpdateDevTask(ctx, store.DevTask{
				ID:      job.DevTaskID,
				Status:  devStatus,
				PRURL:   prURL,
				Summary: truncateRunes(summary, 900),
			})
		}
		o.notifyAdminsHTML(ctx, msg.String())
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			ActorID:    primaryAdminID,
			EventType:  "self_improve_pr_completed",
			BeforeText: fmt.Sprintf("%s: %s", job.Repo, job.Title),
			AfterText:  strings.TrimSpace(prURL + " " + truncateRunes(summary, 300)),
			Decision:   status,
		})
		completed++
	}

	if len(remaining) == 0 {
		_ = o.store.SetRuntimeValue(ctx, selfImprovePendingJobsKey, "[]")
	} else if b, err := json.Marshal(remaining); err == nil {
		_ = o.store.SetRuntimeValue(ctx, selfImprovePendingJobsKey, string(b))
	}
	return completed
}
