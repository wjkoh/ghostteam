package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

const (
	githubIssueLastPollKey          = "github_issue_last_poll_at"
	githubIssueCursorPrefix         = "github_issue_cursor:"
	githubIssueDigestPrefix         = "github_issue_digest:"
	githubIssueCommentedPrefix      = "github_issue_commented:"
	githubIssueDispatchedPrefix     = "github_issue_dispatched:"
	githubIssueBlockedQueuePrefix   = "github_issue_blocked_queue:"
	githubIssueProposalsDayPrefix   = "github_issue_proposals_day:"
	githubIssueExternalDayPrefix    = "github_issue_external_day:"
	defaultGitHubIssuePollMins      = 3
	defaultGitHubIssueTriggerLabel  = "ghostteam"
	defaultGitHubIssueExternalMax   = 2
	defaultGitHubIssueProposalLbl   = "agent-proposal"
	defaultGitHubIssuePlanLabel     = "plan"
	defaultGitHubIssueInProgLabel   = "in-progress"
	defaultGitHubIssueStaleLabel    = "stale"
	defaultGitHubIssueMaxPropDay    = 2
	defaultGitHubIssuePropStaleDays = 14
	defaultGitHubIssueHumStaleDays  = 30
	githubIssueDispatchCooldown     = 10 * time.Minute
	githubIssueBotStatusMarker      = "<!-- ghostteam-issue-sync -->"
	githubIssuePlanMarker           = "<!-- ghostteam-issue-plan -->"
)

func (o *Orchestrator) issueGitHub() GitHubIssueClient {
	if o == nil || o.prGitHub == nil {
		return nil
	}
	ic, ok := o.prGitHub.(GitHubIssueClient)
	if !ok {
		return nil
	}
	return ic
}

func (o *Orchestrator) githubIssueTriggerLabel() string {
	if o != nil && o.wl != nil && strings.TrimSpace(o.wl.GitHubIssueTriggerLabel) != "" {
		return strings.TrimSpace(o.wl.GitHubIssueTriggerLabel)
	}
	return defaultGitHubIssueTriggerLabel
}

func (o *Orchestrator) githubIssueAutoDispatchAll() bool {
	return o != nil && o.wl != nil && o.wl.GitHubIssueAutoDispatchAll
}

func (o *Orchestrator) githubIssueExternalMaxPerDay() int {
	if o != nil && o.wl != nil && o.wl.GitHubIssueExternalMaxPerDay > 0 {
		return o.wl.GitHubIssueExternalMaxPerDay
	}
	return defaultGitHubIssueExternalMax
}

func (o *Orchestrator) isTrustedGitHubIssueAuthor(author string) bool {
	a := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(author, "@")))
	if a == "" || strings.HasSuffix(a, "[bot]") {
		return false
	}
	if o == nil || o.wl == nil {
		return false
	}
	trusted := o.wl.GitHubIssueTrustedAuthors
	if len(trusted) == 0 {
		trusted = o.wl.PRReviewers
	}
	for _, t := range trusted {
		if strings.EqualFold(strings.TrimSpace(strings.TrimPrefix(t, "@")), a) {
			return true
		}
	}
	return false
}

func (o *Orchestrator) hasAutoDispatchOptOutLabel(labels []string) bool {
	for _, optOut := range []string{
		o.githubIssueProposalLabel(),
		o.githubIssuePlanLabel(),
		defaultGitHubIssueInProgLabel,
		defaultGitHubIssueStaleLabel,
		"wontfix",
		"invalid",
		"duplicate",
		"question",
	} {
		if strings.TrimSpace(optOut) != "" && hasIssueLabel(labels, optOut) {
			return true
		}
	}
	return false
}

func (o *Orchestrator) isIssueDispatchCandidate(issue builder.IssueSnapshot) bool {
	if !strings.EqualFold(strings.TrimSpace(issue.State), "open") {
		return false
	}
	if hasIssueLabel(issue.Labels, defaultGitHubIssueInProgLabel) {
		return false
	}
	if hasIssueLabel(issue.Labels, o.githubIssueTriggerLabel()) {
		return true
	}
	if !o.githubIssueAutoDispatchAll() {
		return false
	}
	author := strings.ToLower(strings.TrimSpace(issue.Author))
	if author == "" || strings.HasSuffix(author, "[bot]") {
		return false
	}
	return !o.hasAutoDispatchOptOutLabel(issue.Labels)
}

func (o *Orchestrator) githubIssueProposalLabel() string {
	if o != nil && o.wl != nil && strings.TrimSpace(o.wl.GitHubIssueProposalLabel) != "" {
		return strings.TrimSpace(o.wl.GitHubIssueProposalLabel)
	}
	return defaultGitHubIssueProposalLbl
}

func (o *Orchestrator) githubIssuePlanLabel() string {
	if o != nil && o.wl != nil && strings.TrimSpace(o.wl.GitHubIssuePlanLabel) != "" {
		return strings.TrimSpace(o.wl.GitHubIssuePlanLabel)
	}
	return defaultGitHubIssuePlanLabel
}

func (o *Orchestrator) githubIssueProposalStaleDays() int {
	if o != nil && o.wl != nil && o.wl.GitHubIssueProposalStaleDays > 0 {
		return o.wl.GitHubIssueProposalStaleDays
	}
	return defaultGitHubIssuePropStaleDays
}

func (o *Orchestrator) githubIssueHumanStaleDays() int {
	if o != nil && o.wl != nil && o.wl.GitHubIssueHumanStaleDays > 0 {
		return o.wl.GitHubIssueHumanStaleDays
	}
	return defaultGitHubIssueHumStaleDays
}

func (o *Orchestrator) githubIssueMaxProposalsPerDay() int {
	if o != nil && o.wl != nil && o.wl.GitHubIssueMaxProposalsPerDay > 0 {
		return o.wl.GitHubIssueMaxProposalsPerDay
	}
	return defaultGitHubIssueMaxPropDay
}

// allowedGitHubIssueRepos returns the deduplicated list of owner/repo slugs eligible for
// GitHub issue ingestion and read-only issue lookup (GitHubIssueRepos union SelfImproveRepos).
func (o *Orchestrator) allowedGitHubIssueRepos() []string {
	if o == nil || o.wl == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(raw string) {
		slug := normalizeRepoSlug(raw)
		if slug == "" {
			return
		}
		key := strings.ToLower(slug)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, slug)
	}
	for _, r := range o.wl.GitHubIssueRepos {
		add(r)
	}
	for _, r := range o.wl.SelfImproveRepos {
		add(r)
	}
	return out
}

func (o *Orchestrator) isAllowedGitHubIssueRepo(repo string) bool {
	slug := normalizeRepoSlug(repo)
	if slug == "" {
		return false
	}
	for _, allowed := range o.allowedGitHubIssueRepos() {
		if strings.EqualFold(allowed, slug) {
			return true
		}
	}
	return false
}

func splitRepoSlug(slug string) (owner, repo string, ok bool) {
	norm := normalizeRepoSlug(slug)
	parts := strings.Split(norm, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func hasIssueLabel(labels []string, target string) bool {
	want := strings.ToLower(strings.TrimSpace(target))
	if want == "" {
		return false
	}
	for _, lb := range labels {
		if strings.ToLower(strings.TrimSpace(lb)) == want {
			return true
		}
	}
	return false
}

func isOwnIssueStatusComment(c builder.PRComment) bool {
	if strings.Contains(c.Body, githubIssueBotStatusMarker) {
		return true
	}
	lowAuthor := strings.ToLower(strings.TrimSpace(c.Author))
	return strings.HasSuffix(lowAuthor, "[bot]") && strings.Contains(lowAuthor, "ghostteam")
}

func computeIssueHumanDigest(issue builder.IssueSnapshot, workflowLabels ...string) string {
	skip := make(map[string]struct{}, len(workflowLabels))
	for _, wl := range workflowLabels {
		if norm := strings.ToLower(strings.TrimSpace(wl)); norm != "" {
			skip[norm] = struct{}{}
		}
	}
	var b strings.Builder
	b.WriteString(strings.ToLower(strings.TrimSpace(issue.State)))
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(issue.Title))
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(issue.Body))
	if len(issue.Labels) > 0 {
		var semantic []string
		for _, lb := range issue.Labels {
			norm := strings.ToLower(strings.TrimSpace(lb))
			if norm == "" {
				continue
			}
			if _, isWF := skip[norm]; isWF {
				continue
			}
			semantic = append(semantic, norm)
		}
		if len(semantic) > 0 {
			sort.Strings(semantic)
			b.WriteByte('|')
			b.WriteString(strings.Join(semantic, ","))
		}
	}
	for _, c := range issue.Comments {
		if isOwnIssueStatusComment(c) {
			continue
		}
		fmt.Fprintf(&b, "|c:%d:%s:%s", c.ID, strings.TrimSpace(c.Author), strings.TrimSpace(c.Body))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:12])
}

func formatIssueForMemory(repo string, issue builder.IssueSnapshot) (text string, participants []string) {
	seen := make(map[string]struct{})
	addSpeaker := func(login string) {
		clean := strings.TrimSpace(login)
		if clean == "" {
			return
		}
		key := strings.ToLower(clean)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		participants = append(participants, clean)
	}
	addSpeaker(issue.Author)

	var b strings.Builder
	fmt.Fprintf(&b, "GitHub Issue %s#%d [%s]: %s\n", repo, issue.Number, strings.ToUpper(strings.TrimSpace(issue.State)), issue.Title)
	if issue.URL != "" {
		fmt.Fprintf(&b, "URL: %s\n", issue.URL)
	}
	if issue.Author != "" {
		fmt.Fprintf(&b, "Author: %s\n", issue.Author)
	}
	if len(issue.Labels) > 0 {
		fmt.Fprintf(&b, "Labels: %s\n", strings.Join(issue.Labels, ", "))
	}
	if len(issue.Assignees) > 0 {
		fmt.Fprintf(&b, "Assignees: %s\n", strings.Join(issue.Assignees, ", "))
	}
	if strings.TrimSpace(issue.Body) != "" {
		fmt.Fprintf(&b, "\nDescription:\n%s\n", truncateRunes(strings.TrimSpace(issue.Body), 12000))
	}
	commentCount := 0
	for _, c := range issue.Comments {
		if isOwnIssueStatusComment(c) {
			continue
		}
		if commentCount == 0 {
			b.WriteString("\nDiscussion Comments:\n")
		}
		addSpeaker(c.Author)
		fmt.Fprintf(&b, "- [%s]: %s\n", c.Author, truncateRunes(strings.TrimSpace(c.Body), 2000))
		commentCount++
	}
	return strings.TrimSpace(b.String()), participants
}

// RunGitHubIssueIngestSweep polls allowlisted GitHub repositories for new or updated issues,
// stores them in private working memory (searchable via search_chat_history and visible to
// self-improvement signals), compiles substantive open issues into the Master Book, and dispatches
// PR-first dev tasks when a human explicitly applies the trigger label (default "ghostteam").
func (o *Orchestrator) RunGitHubIssueIngestSweep(ctx context.Context, now time.Time) (int, int, error) {
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return 0, 0, err
	} else if paused {
		return 0, 0, policy.ErrSystemPaused
	}
	gh := o.issueGitHub()
	if gh == nil {
		return 0, 0, nil
	}
	repos := o.allowedGitHubIssueRepos()
	if len(repos) == 0 {
		return 0, 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	pollMins := defaultGitHubIssuePollMins
	if o.wl != nil && o.wl.GitHubIssuePollMinutes > 0 {
		pollMins = o.wl.GitHubIssuePollMinutes
	}
	if rawLast, ok, err := o.store.GetRuntimeValue(ctx, githubIssueLastPollKey); err == nil && ok && strings.TrimSpace(rawLast) != "" {
		if lastPoll, pErr := time.Parse(time.RFC3339, strings.TrimSpace(rawLast)); pErr == nil {
			if now.Sub(lastPoll) < time.Duration(pollMins)*time.Minute {
				return 0, 0, nil
			}
		}
	}
	_ = o.store.SetRuntimeValue(ctx, githubIssueLastPollKey, now.UTC().Format(time.RFC3339))

	var primaryAdminID int64
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		primaryAdminID = admins[0].TelegramID
	}
	triggerLabel := o.githubIssueTriggerLabel()

	ingested := 0
	compiledPatches := 0

	for _, repoSlug := range repos {
		owner, repoName, ok := splitRepoSlug(repoSlug)
		if !ok {
			continue
		}
		cursorKey := githubIssueCursorPrefix + strings.ToLower(repoSlug)
		var since time.Time
		if rawCur, exists, _ := o.store.GetRuntimeValue(ctx, cursorKey); exists && strings.TrimSpace(rawCur) != "" {
			if parsed, pErr := time.Parse(time.RFC3339, strings.TrimSpace(rawCur)); pErr == nil {
				since = parsed
			}
		}

		// On initial bootstrap with no cursor, fetch open issues so historical closed backlog is not re-ingested.
		// Once a cursor exists, fetch "all" updated since the cursor to observe status transitions and label triggers.
		listState := "open"
		if !since.IsZero() {
			listState = "all"
		}
		issues, err := gh.ListIssues(ctx, owner, repoName, listState, since, 20)
		if err != nil {
			o.log.Warn("github issue ingest list failed", "repo", repoSlug, "err", err)
			continue
		}

		maxUpdated := since
		seenInSweep := make(map[int]bool, len(issues))
		for _, brief := range issues {
			seenInSweep[brief.Number] = true
			if brief.UpdatedAt.After(maxUpdated) {
				maxUpdated = brief.UpdatedAt
			}
			full, gErr := gh.GetIssue(ctx, owner, repoName, brief.Number)
			if gErr != nil {
				o.log.Warn("github issue hydrate failed", "repo", repoSlug, "issue", brief.Number, "err", gErr)
				full = brief
			}

			// Always check explicit trigger label (default "ghostteam") or eligible unlabeled open issues
			// (when github_issue_auto_dispatch_all is enabled) even if the issue body was already ingested earlier.
			dispatchedNow := false
			if o.isIssueDispatchCandidate(full) {
				dispatchedNow = o.maybeDispatchTriggeredIssue(ctx, repoSlug, full, primaryAdminID, now)
			}

			// For newly opened human issues (or issues explicitly labeled "plan"), post one upfront
			// Implementation Plan and Open Questions comment grounded in Master Book and Telegram history.
			if full.State == "open" && !dispatchedNow {
				isBootstrapped := !since.IsZero()
				o.maybePostIssueScopingAnalysis(ctx, repoSlug, full, primaryAdminID, now, isBootstrapped)
			}

			digest := computeIssueHumanDigest(full, triggerLabel, defaultGitHubIssueInProgLabel, defaultGitHubIssueStaleLabel, o.githubIssuePlanLabel())
			digestKey := fmt.Sprintf("%s%s#%d", githubIssueDigestPrefix, strings.ToLower(repoSlug), full.Number)
			if prevDigest, seen, _ := o.store.GetRuntimeValue(ctx, digestKey); seen && prevDigest == digest {
				continue
			}

			content, participants := formatIssueForMemory(repoSlug, full)
			sourceRef := fmt.Sprintf("%s#%d", repoSlug, full.Number)
			if _, nErr := o.store.CreatePrivateNote(ctx, store.PrivateNote{
				OwnerUserID: primaryAdminID,
				SourceKind:  "github_issue",
				SourceRef:   sourceRef,
				Sensitivity: "working_draft",
				Content:     truncateRunes(content, 24000),
			}); nErr != nil {
				o.log.Warn("failed to save github issue note", "source_ref", sourceRef, "err", nErr)
			}

			eventTime := full.UpdatedAt
			if eventTime.IsZero() {
				eventTime = now
			}
			var summary CompileSummary
			if full.State == "open" && len([]rune(strings.TrimSpace(full.Title+" "+full.Body))) >= 20 {
				var cErr error
				summary, cErr = o.CompileAndApplyWithMeta(ctx, CompileMeta{
					SourceKind:   "github_issue",
					SourceRef:    sourceRef,
					OwnerUserID:  primaryAdminID,
					Title:        fmt.Sprintf("GitHub Issue %s: %s", sourceRef, full.Title),
					RawContent:   content,
					EventTime:    eventTime,
					Participants: participants,
				})
				if cErr != nil {
					o.log.Warn("github issue compile failed", "source_ref", sourceRef, "err", cErr)
				} else {
					compiledPatches += summary.AutoPatched + summary.QueuedPatches
				}
			}

			_ = o.store.SetRuntimeValue(ctx, digestKey, digest)
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				ActorID:    primaryAdminID,
				EventType:  "github_issue_ingested",
				BeforeText: fmt.Sprintf("%s [%s]: %s", sourceRef, full.State, truncateRunes(full.Title, 100)),
				AfterText:  fmt.Sprintf("comments=%d auto_patched=%d queued=%d", len(full.Comments), summary.AutoPatched, summary.QueuedPatches),
				Decision:   "ingested",
			})
			ingested++
		}

		if maxUpdated.After(since) {
			_ = o.store.SetRuntimeValue(ctx, cursorKey, maxUpdated.UTC().Format(time.RFC3339))
		} else if since.IsZero() {
			_ = o.store.SetRuntimeValue(ctx, cursorKey, now.UTC().Format(time.RFC3339))
		}

		// Re-check any previously dependency-blocked issues for this repo even when the
		// updated_at cursor has moved past them, so manual PR merges or issue closures
		// automatically unblock queued work on the next poll tick.
		o.recheckBlockedIssuesForRepo(ctx, repoSlug, seenInSweep, primaryAdminID, now)
	}

	return ingested, compiledPatches, nil
}

func (o *Orchestrator) hasActiveDevWorkForIssue(ctx context.Context, repo string, issueNum int) bool {
	targetRepo := strings.ToLower(strings.TrimSpace(repo))
	if raw, ok, _ := o.store.GetRuntimeValue(ctx, selfImprovePendingJobsKey); ok && strings.TrimSpace(raw) != "" {
		var jobs []trackedWorkerJob
		if json.Unmarshal([]byte(raw), &jobs) == nil {
			for _, j := range jobs {
				if !strings.EqualFold(strings.TrimSpace(j.Repo), targetRepo) {
					continue
				}
				for _, n := range j.LinkedIssues {
					if n == issueNum {
						return true
					}
				}
			}
		}
	}
	if raw, ok, _ := o.store.GetRuntimeValue(ctx, prReviewGateQueueKey); ok && strings.TrimSpace(raw) != "" {
		var queue []trackedPRReview
		if json.Unmarshal([]byte(raw), &queue) == nil {
			for _, item := range queue {
				if !strings.EqualFold(strings.TrimSpace(item.Repo), targetRepo) {
					continue
				}
				for _, n := range item.LinkedIssues {
					if n == issueNum {
						return true
					}
				}
			}
		}
	}
	return false
}

func (o *Orchestrator) maybeDispatchTriggeredIssue(ctx context.Context, repoSlug string, issue builder.IssueSnapshot, primaryAdminID int64, now time.Time) bool {
	if !o.isAllowedDevRepo(repoSlug) {
		return false
	}
	triggerLabel := o.githubIssueTriggerLabel()
	hasExplicitTrigger := hasIssueLabel(issue.Labels, triggerLabel)
	if !o.isIssueDispatchCandidate(issue) {
		return false
	}
	if o.hasActiveDevWorkForIssue(ctx, repoSlug, issue.Number) {
		return false
	}
	cooldownKey := fmt.Sprintf("%s%s#%d", githubIssueDispatchedPrefix, strings.ToLower(repoSlug), issue.Number)
	if rawTS, exists, _ := o.store.GetRuntimeValue(ctx, cooldownKey); exists && strings.TrimSpace(rawTS) != "" {
		if prev, err := time.Parse(time.RFC3339, strings.TrimSpace(rawTS)); err == nil && now.Sub(prev) < githubIssueDispatchCooldown {
			return false
		}
	}

	if openBlockers := o.findOpenDependencyBlockers(ctx, repoSlug, issue); len(openBlockers) > 0 {
		o.holdBlockedIssueDispatch(ctx, repoSlug, issue, openBlockers, triggerLabel, primaryAdminID, now)
		return false
	}

	// Enforce daily cap on unlabeled external-author issues (explicit trigger label or trusted authors bypass cap).
	externalAuto := !hasExplicitTrigger && !o.isTrustedGitHubIssueAuthor(issue.Author)
	externalDayKey := githubIssueExternalDayPrefix + now.UTC().Format("2006-01-02")
	externalCountToday := 0
	if externalAuto {
		if raw, exists, _ := o.store.GetRuntimeValue(ctx, externalDayKey); exists {
			externalCountToday, _ = strconv.Atoi(strings.TrimSpace(raw))
		}
		maxExternal := o.githubIssueExternalMaxPerDay()
		if externalCountToday >= maxExternal {
			o.holdCappedExternalIssue(ctx, repoSlug, issue, maxExternal, triggerLabel, primaryAdminID, now)
			return false
		}
	}

	var obj strings.Builder
	fmt.Fprintf(&obj, "Resolve GitHub issue %s#%d: %s\n", repoSlug, issue.Number, strings.TrimSpace(issue.Title))
	if issue.URL != "" {
		fmt.Fprintf(&obj, "Issue URL: %s\n", issue.URL)
	}
	if strings.TrimSpace(issue.Body) != "" {
		fmt.Fprintf(&obj, "\nIssue Description:\n%s\n", truncateRunes(strings.TrimSpace(issue.Body), 6000))
	}
	humanComments := 0
	for _, c := range issue.Comments {
		if isOwnIssueStatusComment(c) {
			continue
		}
		if humanComments == 0 {
			obj.WriteString("\nDiscussion Comments:\n")
		}
		fmt.Fprintf(&obj, "- [%s]: %s\n", c.Author, truncateRunes(strings.TrimSpace(c.Body), 1200))
		humanComments++
		if humanComments >= 10 {
			break
		}
	}

	task, err := o.submitDevTask(ctx, primaryAdminID, repoSlug, strings.TrimSpace(obj.String()), issue.Number)
	if err != nil {
		o.log.Warn("label-triggered dev task dispatch failed", "repo", repoSlug, "issue", issue.Number, "err", err)
		return false
	}

	o.removeBlockedIssueFromQueue(ctx, repoSlug, issue.Number)
	_ = o.store.SetRuntimeValue(ctx, cooldownKey, now.UTC().Format(time.RFC3339))
	if externalAuto {
		_ = o.store.SetRuntimeValue(ctx, externalDayKey, strconv.Itoa(externalCountToday+1))
	}
	if gh := o.issueGitHub(); gh != nil {
		if owner, repoName, ok := splitRepoSlug(repoSlug); ok {
			if lErr := gh.AddIssueLabels(ctx, owner, repoName, issue.Number, []string{defaultGitHubIssueInProgLabel}); lErr != nil {
				o.log.Warn("failed adding in-progress label", "repo", repoSlug, "issue", issue.Number, "err", lErr)
			}
			if hasExplicitTrigger {
				if rErr := gh.RemoveIssueLabel(ctx, owner, repoName, issue.Number, triggerLabel); rErr != nil {
					o.log.Warn("failed removing trigger label", "repo", repoSlug, "issue", issue.Number, "label", triggerLabel, "err", rErr)
				}
			}
		}
	}

	triggerReason := fmt.Sprintf("label %s", triggerLabel)
	if !hasExplicitTrigger {
		if externalAuto {
			triggerReason = fmt.Sprintf("auto-dispatch external (@%s, %d/%d today)", strings.TrimSpace(issue.Author), externalCountToday+1, o.githubIssueExternalMaxPerDay())
		} else {
			triggerReason = fmt.Sprintf("auto-dispatch trusted (@%s)", strings.TrimSpace(issue.Author))
		}
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:    primaryAdminID,
		TicketID:   task.ID,
		EventType:  "github_issue_label_dispatched",
		BeforeText: fmt.Sprintf("%s#%d: %s", repoSlug, issue.Number, truncateRunes(issue.Title, 90)),
		AfterText:  fmt.Sprintf("Trigger %s dispatched dev task %s (%s)", triggerReason, task.ID, task.Status),
		Decision:   "dispatched",
	})
	o.notifyAdminsHTML(ctx, fmt.Sprintf(
		"<b>GitHub Issue Picked Up</b>\n<code>%s#%d</code>\n• <b>%s</b>\n• Trigger: <code>%s</code>\n• Dev task: <code>%s</code> (%s)\n\n<a href=\"%s\">Open Issue on GitHub</a>",
		html.EscapeString(repoSlug),
		issue.Number,
		html.EscapeString(truncateRunes(issue.Title, 120)),
		html.EscapeString(triggerReason),
		html.EscapeString(task.ID),
		html.EscapeString(task.Status),
		html.EscapeString(issue.URL),
	))
	return true
}

func issueTitleTokens(title string) map[string]struct{} {
	norm := strings.ToLower(strings.TrimSpace(title))
	fields := strings.FieldsFunc(norm, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	out := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		if len(f) < 3 {
			continue
		}
		out[f] = struct{}{}
	}
	return out
}

func isDuplicateIssueTitle(candidate, existing string) bool {
	cNorm := strings.ToLower(strings.TrimSpace(candidate))
	eNorm := strings.ToLower(strings.TrimSpace(existing))
	if cNorm == "" || eNorm == "" {
		return false
	}
	if cNorm == eNorm || strings.Contains(eNorm, cNorm) || strings.Contains(cNorm, eNorm) {
		return true
	}
	cToks := issueTitleTokens(cNorm)
	eToks := issueTitleTokens(eNorm)
	if len(cToks) == 0 || len(eToks) == 0 {
		return false
	}
	overlap := 0
	for t := range cToks {
		if _, ok := eToks[t]; ok {
			overlap++
		}
	}
	minLen := len(cToks)
	if len(eToks) < minLen {
		minLen = len(eToks)
	}
	return float64(overlap)/float64(minLen) >= 0.70
}

// proposeGitHubIssue files a deduplicated, rate-capped GitHub issue labeled "agent-proposal"
// when the self-improvement panel identifies a high-confidence engineering improvement.
// It never triggers code execution automatically; a human must apply the trigger label (default "ghostteam").
func (o *Orchestrator) proposeGitHubIssue(
	ctx context.Context,
	repo string,
	prop ImprovementProposal,
	eval PersonaPanelEvaluation,
	scorecard string,
	primaryAdminID int64,
	now time.Time,
) (builder.IssueSnapshot, bool, error) {
	var zero builder.IssueSnapshot
	gh := o.issueGitHub()
	if gh == nil {
		return zero, false, fmt.Errorf("github issue client not configured")
	}
	owner, repoName, ok := splitRepoSlug(repo)
	if !ok {
		return zero, false, fmt.Errorf("invalid repo slug %q", repo)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	// 1. Strict per-repo daily cap prevents backlog spam.
	dayKey := fmt.Sprintf("%s%s:%s", githubIssueProposalsDayPrefix, strings.ToLower(repo), now.UTC().Format("2006-01-02"))
	countToday := 0
	if raw, exists, _ := o.store.GetRuntimeValue(ctx, dayKey); exists {
		countToday, _ = strconv.Atoi(strings.TrimSpace(raw))
	}
	maxPerDay := o.githubIssueMaxProposalsPerDay()
	if countToday >= maxPerDay {
		o.log.Info("github issue proposal skipped; daily per-repo cap reached", "repo", repo, "count", countToday, "cap", maxPerDay)
		return zero, false, nil
	}

	// 2. Duplicate check against all open issues before creating a new one.
	openIssues, err := gh.ListIssues(ctx, owner, repoName, "open", time.Time{}, 50)
	if err != nil {
		return zero, false, err
	}
	for _, existing := range openIssues {
		if isDuplicateIssueTitle(prop.Title, existing.Title) {
			o.log.Info("github issue proposal deduplicated against existing open issue",
				"repo", repo, "title", prop.Title, "existing_issue", existing.Number, "existing_title", existing.Title)
			return existing, false, nil
		}
	}

	proposalLabel := o.githubIssueProposalLabel()
	triggerLabel := o.githubIssueTriggerLabel()

	body := fmt.Sprintf(
		"### Problem Evidence\n%s\n\n### Proposed Change\n%s\n\n### Trigger Source\n%s\n\n### 4-Persona Evaluation\nMin score: %.2f, Avg score: %.2f\n\n%s\n\n### Next Step\nApply the `%s` label to start PR-first implementation, or close this issue to reject.\n\n%s",
		strings.TrimSpace(prop.ProblemEvidence),
		strings.TrimSpace(prop.ProposedChange),
		strings.TrimSpace(prop.TriggerSource),
		eval.MinScore,
		eval.AvgScore,
		strings.TrimSpace(scorecard),
		triggerLabel,
		githubIssueBotStatusMarker,
	)

	if !o.isGitHubRepoPrivate(ctx, owner, repoName) {
		if leakCat, safe := scanPublicGitHubComment(strings.TrimSpace(prop.Title)+"\n"+body, owner, o.wl, os.Getenv("PUBLIC_REPO_DENY_PATTERNS")); !safe {
			o.log.Warn("blocked public github issue proposal due to privacy leak guard",
				"repo", repo, "title", prop.Title, "category", leakCat)
			return zero, false, nil
		}
	}

	created, err := gh.CreateIssue(ctx, owner, repoName, strings.TrimSpace(prop.Title), body, []string{proposalLabel})
	if err != nil {
		return zero, false, err
	}

	_ = o.store.SetRuntimeValue(ctx, dayKey, strconv.Itoa(countToday+1))
	// Pre-seed digest so our newly created proposal does not immediately trigger redundant compilation.
	digest := computeIssueHumanDigest(created, triggerLabel, defaultGitHubIssueInProgLabel)
	digestKey := fmt.Sprintf("%s%s#%d", githubIssueDigestPrefix, strings.ToLower(repo), created.Number)
	_ = o.store.SetRuntimeValue(ctx, digestKey, digest)

	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:    primaryAdminID,
		EventType:  "github_issue_proposed",
		BeforeText: fmt.Sprintf("%s: %s", repo, truncateRunes(prop.Title, 100)),
		AfterText:  fmt.Sprintf("%s (min=%.2f avg=%.2f)", created.URL, eval.MinScore, eval.AvgScore),
		Decision:   fmt.Sprintf("issue:%s#%d", repo, created.Number),
	})
	o.notifyAdminsHTML(ctx, fmt.Sprintf(
		"<b>New Engineering Proposal on GitHub</b>\n<code>%s#%d</code>\n• <b>%s</b>\n• Panel: min %.2f, avg %.2f\n• Add label <code>%s</code> on GitHub to start PR implementation, or close to reject.\n\n<a href=\"%s\">Review Issue on GitHub</a>",
		html.EscapeString(repo),
		created.Number,
		html.EscapeString(truncateRunes(created.Title, 120)),
		eval.MinScore,
		eval.AvgScore,
		html.EscapeString(triggerLabel),
		html.EscapeString(created.URL),
	))
	return created, true, nil
}

func subtractInts(nums, exclude []int) []int {
	if len(nums) == 0 || len(exclude) == 0 {
		return nums
	}
	skip := make(map[int]struct{}, len(exclude))
	for _, n := range exclude {
		skip[n] = struct{}{}
	}
	var out []int
	for _, n := range nums {
		if _, blocked := skip[n]; !blocked {
			out = append(out, n)
		}
	}
	return out
}

func formatIssueNumberRefs(nums []int) string {
	switch len(nums) {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("#%d", nums[0])
	case 2:
		return fmt.Sprintf("#%d and #%d", nums[0], nums[1])
	default:
		parts := make([]string, len(nums))
		for i, n := range nums {
			parts[i] = fmt.Sprintf("#%d", n)
		}
		return strings.Join(parts[:len(parts)-1], ", ") + ", and " + parts[len(parts)-1]
	}
}

func (o *Orchestrator) blockedIssueQueueKey(repoSlug string) string {
	return githubIssueBlockedQueuePrefix + strings.ToLower(strings.TrimSpace(repoSlug))
}

func (o *Orchestrator) loadBlockedIssueQueue(ctx context.Context, repoSlug string) []int {
	raw, exists, err := o.store.GetRuntimeValue(ctx, o.blockedIssueQueueKey(repoSlug))
	if err != nil || !exists || strings.TrimSpace(raw) == "" {
		return nil
	}
	var nums []int
	if json.Unmarshal([]byte(raw), &nums) != nil {
		return nil
	}
	return mergeUniqueInts(nums)
}

func (o *Orchestrator) saveBlockedIssueQueue(ctx context.Context, repoSlug string, nums []int) {
	clean := mergeUniqueInts(nums)
	if len(clean) == 0 {
		_ = o.store.SetRuntimeValue(ctx, o.blockedIssueQueueKey(repoSlug), "[]")
		return
	}
	if b, err := json.Marshal(clean); err == nil {
		_ = o.store.SetRuntimeValue(ctx, o.blockedIssueQueueKey(repoSlug), string(b))
	}
}

func (o *Orchestrator) addBlockedIssueToQueue(ctx context.Context, repoSlug string, issueNum int) {
	if issueNum <= 0 {
		return
	}
	cur := o.loadBlockedIssueQueue(ctx, repoSlug)
	next := mergeUniqueInts(cur, []int{issueNum})
	if len(next) != len(cur) {
		o.saveBlockedIssueQueue(ctx, repoSlug, next)
	}
}

func (o *Orchestrator) removeBlockedIssueFromQueue(ctx context.Context, repoSlug string, issueNum int) {
	if issueNum <= 0 {
		return
	}
	cur := o.loadBlockedIssueQueue(ctx, repoSlug)
	if len(cur) == 0 {
		return
	}
	next := subtractInts(cur, []int{issueNum})
	if len(next) != len(cur) {
		o.saveBlockedIssueQueue(ctx, repoSlug, next)
	}
}

// isDependencyBlockerOpen checks whether a prerequisite GitHub issue or pull request is still open.
// It fails closed (returns true) on API errors so GhostTeam never branches prematurely off an unmerged PR.
func (o *Orchestrator) isDependencyBlockerOpen(ctx context.Context, owner, repoName string, depNum int) bool {
	if depNum <= 0 {
		return false
	}
	if gh := o.issueGitHub(); gh != nil {
		if iss, err := gh.GetIssue(ctx, owner, repoName, depNum); err == nil {
			st := strings.ToLower(strings.TrimSpace(iss.State))
			if st != "" {
				return st != "closed"
			}
		}
	}
	if o.prGitHub != nil {
		if pr, err := o.prGitHub.GetPullRequest(ctx, owner, repoName, depNum); err == nil {
			st := strings.ToLower(strings.TrimSpace(pr.State))
			if pr.Merged {
				return false
			}
			if st != "" {
				return st == "open"
			}
		}
	}
	o.log.Warn("unable to verify dependency blocker state; failing closed", "repo", owner+"/"+repoName, "blocker", depNum)
	return true
}

func (o *Orchestrator) findOpenDependencyBlockers(ctx context.Context, repoSlug string, issue builder.IssueSnapshot) []int {
	deps := builder.ExtractDependencyIssueNumbers(repoSlug, issue.Body)
	if len(deps) == 0 {
		return nil
	}
	owner, repoName, ok := splitRepoSlug(repoSlug)
	if !ok {
		return nil
	}
	var open []int
	for _, dep := range deps {
		if dep == issue.Number {
			continue
		}
		if o.isDependencyBlockerOpen(ctx, owner, repoName, dep) {
			open = append(open, dep)
		}
	}
	return open
}

func (o *Orchestrator) holdBlockedIssueDispatch(ctx context.Context, repoSlug string, issue builder.IssueSnapshot, openBlockers []int, triggerLabel string, primaryAdminID int64, now time.Time) {
	o.addBlockedIssueToQueue(ctx, repoSlug, issue.Number)
	blockerNums := make([]string, len(openBlockers))
	for i, n := range openBlockers {
		blockerNums[i] = strconv.Itoa(n)
	}
	blockerKey := strings.Join(blockerNums, ",")
	dedupKey := fmt.Sprintf("%sblocked:%s#%d:%s", githubIssueCommentedPrefix, strings.ToLower(repoSlug), issue.Number, blockerKey)
	if seen, exists, _ := o.store.GetRuntimeValue(ctx, dedupKey); exists && strings.TrimSpace(seen) != "" {
		return
	}

	refs := formatIssueNumberRefs(openBlockers)
	if gh := o.issueGitHub(); gh != nil {
		if owner, repoName, ok := splitRepoSlug(repoSlug); ok {
			body := fmt.Sprintf(
				"Queued for implementation once %s is closed or merged. Keeping `%s` in place so work starts automatically on the updated default branch once unblocked.\n\n%s",
				refs, triggerLabel, githubIssueBotStatusMarker,
			)
			if err := gh.PostIssueComment(ctx, owner, repoName, issue.Number, body); err != nil {
				o.log.Warn("failed posting dependency-blocked comment on github issue", "repo", repoSlug, "issue", issue.Number, "err", err)
				return
			}
		}
	}
	_ = o.store.SetRuntimeValue(ctx, dedupKey, now.UTC().Format(time.RFC3339))
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:    primaryAdminID,
		EventType:  "github_issue_dependency_blocked",
		BeforeText: fmt.Sprintf("%s#%d: %s", repoSlug, issue.Number, truncateRunes(issue.Title, 90)),
		AfterText:  fmt.Sprintf("Holding dispatch until %s closes or merges", refs),
		Decision:   "queued_blocked:" + blockerKey,
	})
}

func (o *Orchestrator) holdCappedExternalIssue(ctx context.Context, repoSlug string, issue builder.IssueSnapshot, maxPerDay int, triggerLabel string, primaryAdminID int64, now time.Time) {
	o.addBlockedIssueToQueue(ctx, repoSlug, issue.Number)
	day := now.UTC().Format("2006-01-02")
	dedupKey := fmt.Sprintf("%sexternal_cap:%s#%d:%s", githubIssueCommentedPrefix, strings.ToLower(repoSlug), issue.Number, day)
	if seen, exists, _ := o.store.GetRuntimeValue(ctx, dedupKey); exists && strings.TrimSpace(seen) != "" {
		return
	}

	if gh := o.issueGitHub(); gh != nil {
		if owner, repoName, ok := splitRepoSlug(repoSlug); ok {
			body := fmt.Sprintf(
				"Thanks for opening this issue. GhostTeam has received it and reached today's automated external-issue daily limit (%d/day UTC). "+
					"Your issue is queued and will be picked up automatically once the daily UTC window resets, or immediately if a maintainer applies the `%s` label.\n\n%s",
				maxPerDay, triggerLabel, githubIssueBotStatusMarker,
			)
			if err := gh.PostIssueComment(ctx, owner, repoName, issue.Number, body); err != nil {
				o.log.Warn("failed posting external daily cap comment on github issue", "repo", repoSlug, "issue", issue.Number, "err", err)
				return
			}
		}
	}
	_ = o.store.SetRuntimeValue(ctx, dedupKey, now.UTC().Format(time.RFC3339))
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:    primaryAdminID,
		EventType:  "github_issue_external_daily_cap",
		BeforeText: fmt.Sprintf("%s#%d (@%s): %s", repoSlug, issue.Number, strings.TrimSpace(issue.Author), truncateRunes(issue.Title, 90)),
		AfterText:  fmt.Sprintf("Queued for next UTC day after hitting %d/day external auto-dispatch cap", maxPerDay),
		Decision:   "queued_external_cap:" + day,
	})
}

func (o *Orchestrator) recheckBlockedIssuesForRepo(ctx context.Context, repoSlug string, alreadyChecked map[int]bool, primaryAdminID int64, now time.Time) int {
	queued := o.loadBlockedIssueQueue(ctx, repoSlug)
	if len(queued) == 0 {
		return 0
	}
	gh := o.issueGitHub()
	owner, repoName, ok := splitRepoSlug(repoSlug)
	if gh == nil || !ok {
		return 0
	}
	dispatched := 0
	for _, num := range queued {
		if alreadyChecked[num] {
			continue
		}
		full, err := gh.GetIssue(ctx, owner, repoName, num)
		if err != nil {
			o.log.Warn("failed re-checking blocked github issue", "repo", repoSlug, "issue", num, "err", err)
			continue
		}
		if !o.isIssueDispatchCandidate(full) {
			o.removeBlockedIssueFromQueue(ctx, repoSlug, num)
			continue
		}
		if o.maybeDispatchTriggeredIssue(ctx, repoSlug, full, primaryAdminID, now) {
			dispatched++
		}
	}
	return dispatched
}

func (o *Orchestrator) unblockDependentIssuesOnPRMerge(ctx context.Context, owner, repoName string, mergedPRNum int, closedIssueNums []int, primaryAdminID int64, now time.Time) int {
	gh := o.issueGitHub()
	if gh == nil {
		return 0
	}
	repoSlug := owner + "/" + repoName
	if !o.isAllowedDevRepo(repoSlug) {
		return 0
	}
	triggerLabel := o.githubIssueTriggerLabel()
	resolvedRefs := make(map[int]struct{}, len(closedIssueNums)+1)
	if mergedPRNum > 0 {
		resolvedRefs[mergedPRNum] = struct{}{}
	}
	for _, n := range closedIssueNums {
		if n > 0 {
			resolvedRefs[n] = struct{}{}
		}
	}
	queuedSet := make(map[int]struct{})
	for _, n := range o.loadBlockedIssueQueue(ctx, repoSlug) {
		queuedSet[n] = struct{}{}
	}

	openIssues, err := gh.ListIssues(ctx, owner, repoName, "open", time.Time{}, 50)
	if err != nil {
		o.log.Warn("failed listing open issues to unblock dependents after PR merge", "repo", repoSlug, "pr", mergedPRNum, "err", err)
		return 0
	}

	dispatched := 0
	for _, brief := range openIssues {
		if !hasIssueLabel(brief.Labels, triggerLabel) || hasIssueLabel(brief.Labels, defaultGitHubIssueInProgLabel) {
			continue
		}
		_, wasQueued := queuedSet[brief.Number]
		depMatch := false
		for _, dep := range builder.ExtractDependencyIssueNumbers(repoSlug, brief.Body) {
			if _, ok := resolvedRefs[dep]; ok {
				depMatch = true
				break
			}
		}
		if !wasQueued && !depMatch {
			continue
		}
		full, gErr := gh.GetIssue(ctx, owner, repoName, brief.Number)
		if gErr != nil {
			full = brief
		}
		if o.maybeDispatchTriggeredIssue(ctx, repoSlug, full, primaryAdminID, now) {
			dispatched++
		}
	}
	return dispatched
}

func mergeUniqueInts(groups ...[]int) []int {
	seen := make(map[int]struct{})
	for _, g := range groups {
		for _, n := range g {
			if n > 0 {
				seen[n] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

func formatClosesLines(issues []int) string {
	if len(issues) == 0 {
		return ""
	}
	var lines []string
	for _, n := range issues {
		lines = append(lines, fmt.Sprintf("Closes #%d", n))
	}
	return strings.Join(lines, "\n")
}

func (o *Orchestrator) notifyIssuesDevStarted(ctx context.Context, repo string, issueNums []int, taskID, branch string) {
	gh := o.issueGitHub()
	if gh == nil || len(issueNums) == 0 {
		return
	}
	owner, repoName, ok := splitRepoSlug(repo)
	if !ok {
		return
	}
	for _, num := range issueNums {
		dedupKey := fmt.Sprintf("%sstart:%s#%d:%s", githubIssueCommentedPrefix, strings.ToLower(repo), num, taskID)
		if seen, exists, _ := o.store.GetRuntimeValue(ctx, dedupKey); exists && seen != "" {
			continue
		}
		body := fmt.Sprintf(
			"Started working on this issue on branch `%s` for task `%s`. I will link the pull request here once opened.\n\n%s",
			branch, taskID, githubIssueBotStatusMarker,
		)
		if err := gh.PostIssueComment(ctx, owner, repoName, num, body); err != nil {
			o.log.Warn("failed to post work-started comment on github issue", "repo", repo, "issue", num, "err", err)
			continue
		}
		_ = o.store.SetRuntimeValue(ctx, dedupKey, time.Now().UTC().Format(time.RFC3339))
	}
}

func (o *Orchestrator) notifyIssuesPROpened(ctx context.Context, repo string, issueNums []int, prURL string) {
	gh := o.issueGitHub()
	if gh == nil || len(issueNums) == 0 || strings.TrimSpace(prURL) == "" {
		return
	}
	owner, repoName, ok := splitRepoSlug(repo)
	if !ok {
		return
	}
	for _, num := range issueNums {
		dedupKey := fmt.Sprintf("%spr:%s#%d:%s", githubIssueCommentedPrefix, strings.ToLower(repo), num, strings.TrimSpace(prURL))
		if seen, exists, _ := o.store.GetRuntimeValue(ctx, dedupKey); exists && seen != "" {
			continue
		}
		body := fmt.Sprintf(
			"Opened pull request %s to address this issue. It is entering automated CI and 3-persona diff review.\n\n%s",
			strings.TrimSpace(prURL), githubIssueBotStatusMarker,
		)
		if err := gh.PostIssueComment(ctx, owner, repoName, num, body); err != nil {
			o.log.Warn("failed to post PR-opened comment on github issue", "repo", repo, "issue", num, "err", err)
			continue
		}
		_ = o.store.SetRuntimeValue(ctx, dedupKey, time.Now().UTC().Format(time.RFC3339))
	}
}

func (o *Orchestrator) notifyIssuesDevIncomplete(ctx context.Context, repo string, issueNums []int, taskID, branch, reason string) {
	gh := o.issueGitHub()
	if gh == nil || len(issueNums) == 0 {
		return
	}
	owner, repoName, ok := splitRepoSlug(repo)
	if !ok {
		return
	}
	triggerLabel := o.githubIssueTriggerLabel()
	cleanReason := strings.TrimSpace(reason)
	if cleanReason == "" {
		cleanReason = "The sandbox worker exited before opening a pull request."
	}
	if !o.isGitHubRepoPrivate(ctx, owner, repoName) {
		if _, safe := scanPublicGitHubComment(cleanReason, owner, o.wl, ""); !safe {
			cleanReason = "The sandbox worker exited before opening a pull request."
		}
	}
	for _, num := range issueNums {
		_ = gh.RemoveIssueLabel(ctx, owner, repoName, num, defaultGitHubIssueInProgLabel)
		dedupKey := fmt.Sprintf("%sincomplete:%s#%d:%s", githubIssueCommentedPrefix, strings.ToLower(repo), num, taskID)
		if seen, exists, _ := o.store.GetRuntimeValue(ctx, dedupKey); exists && seen != "" {
			continue
		}
		body := fmt.Sprintf(
			"Task `%s` on branch `%s` stopped before opening a pull request: %s\n\nRemoved `%s` so this issue is not stuck. Re-apply `%s` when ready to retry.\n\n%s",
			taskID, branch, truncateRunes(cleanReason, 280), defaultGitHubIssueInProgLabel, triggerLabel, githubIssueBotStatusMarker,
		)
		if err := gh.PostIssueComment(ctx, owner, repoName, num, body); err != nil {
			o.log.Warn("failed to post dev-incomplete comment on github issue", "repo", repo, "issue", num, "err", err)
			continue
		}
		_ = o.store.SetRuntimeValue(ctx, dedupKey, time.Now().UTC().Format(time.RFC3339))
	}
}

func (o *Orchestrator) closeLinkedIssuesOnPRMerge(ctx context.Context, owner, repoName string, prURL string, trackedIssues []int, prBody string, primaryAdminID int64) []int {
	gh := o.issueGitHub()
	if gh == nil {
		return nil
	}
	repoSlug := owner + "/" + repoName
	allIssues := mergeUniqueInts(trackedIssues, builder.ExtractClosingIssueNumbers(repoSlug, prBody))
	if len(allIssues) == 0 {
		return nil
	}
	var closed []int
	for _, num := range allIssues {
		issue, err := gh.GetIssue(ctx, owner, repoName, num)
		if err != nil {
			o.log.Warn("failed to inspect linked github issue on PR merge", "repo", repoSlug, "issue", num, "err", err)
			continue
		}
		if hasIssueLabel(issue.Labels, defaultGitHubIssueInProgLabel) {
			_ = gh.RemoveIssueLabel(ctx, owner, repoName, num, defaultGitHubIssueInProgLabel)
		}
		if strings.EqualFold(issue.State, "closed") {
			closed = append(closed, num)
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				ActorID:    primaryAdminID,
				EventType:  "github_issue_closed_on_merge",
				BeforeText: fmt.Sprintf("%s#%d", repoSlug, num),
				AfterText:  fmt.Sprintf("Already auto-closed by GitHub on merge of %s", prURL),
				Decision:   "already_closed",
			})
			continue
		}
		if cErr := gh.CloseIssue(ctx, owner, repoName, num, "completed"); cErr != nil {
			o.log.Warn("failed to close linked github issue after PR merge", "repo", repoSlug, "issue", num, "err", cErr)
			continue
		}
		closed = append(closed, num)
		closeMsg := fmt.Sprintf("Closed automatically after merged pull request %s.\n\n%s", strings.TrimSpace(prURL), githubIssueBotStatusMarker)
		if pErr := gh.PostIssueComment(ctx, owner, repoName, num, closeMsg); pErr != nil {
			o.log.Warn("failed to post closing comment on github issue", "repo", repoSlug, "issue", num, "err", pErr)
		}
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			ActorID:    primaryAdminID,
			EventType:  "github_issue_closed_on_merge",
			BeforeText: fmt.Sprintf("%s#%d", repoSlug, num),
			AfterText:  fmt.Sprintf("Closed as completed after merge of %s", prURL),
			Decision:   "closed_completed",
		})
	}
	return closed
}

// releaseLinkedIssuesOnPRClosedWithoutMerge removes stale in-progress labels from linked open issues
// when an associated PR is closed without merging (either agent-rejected or closed manually).
// When postComment is true, it posts one deduplicated explanation comment telling the human how to retry.
func (o *Orchestrator) releaseLinkedIssuesOnPRClosedWithoutMerge(ctx context.Context, owner, repoName, prURL string, trackedIssues []int, prBody, reason string, postComment bool) {
	gh := o.issueGitHub()
	if gh == nil {
		return
	}
	repoSlug := owner + "/" + repoName
	allIssues := mergeUniqueInts(trackedIssues, builder.ExtractClosingIssueNumbers(repoSlug, prBody))
	if len(allIssues) == 0 {
		return
	}
	triggerLabel := o.githubIssueTriggerLabel()
	cleanReason := strings.TrimSpace(reason)
	if cleanReason == "" {
		cleanReason = "pull request was closed by automated review"
	}
	for _, num := range allIssues {
		if err := gh.RemoveIssueLabel(ctx, owner, repoName, num, defaultGitHubIssueInProgLabel); err != nil {
			o.log.Warn("failed removing in-progress label after unmerged PR close", "repo", repoSlug, "issue", num, "err", err)
		}
		// Clear short dispatch cooldown so re-applying the trigger label works immediately.
		cooldownKey := fmt.Sprintf("%s%s#%d", githubIssueDispatchedPrefix, strings.ToLower(repoSlug), num)
		_ = o.store.SetRuntimeValue(ctx, cooldownKey, "")
		if !postComment {
			continue
		}
		dedupKey := fmt.Sprintf("%srejected:%s#%d:%s", githubIssueCommentedPrefix, strings.ToLower(repoSlug), num, strings.TrimSpace(prURL))
		if seen, exists, _ := o.store.GetRuntimeValue(ctx, dedupKey); exists && seen != "" {
			continue
		}
		body := fmt.Sprintf(
			"Closed pull request %s during automated review: %s\n\nRemoved `%s` so this issue is not stuck. Add any guidance and re-apply `%s` when ready to retry.\n\n%s",
			strings.TrimSpace(prURL), truncateRunes(cleanReason, 280), defaultGitHubIssueInProgLabel, triggerLabel, githubIssueBotStatusMarker,
		)
		if err := gh.PostIssueComment(ctx, owner, repoName, num, body); err != nil {
			o.log.Warn("failed posting rejected-PR comment on github issue", "repo", repoSlug, "issue", num, "err", err)
			continue
		}
		_ = o.store.SetRuntimeValue(ctx, dedupKey, time.Now().UTC().Format(time.RFC3339))
	}
}
