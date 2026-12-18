package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

const (
	githubIssueLastPollKey     = "github_issue_last_poll_at"
	githubIssueCursorPrefix    = "github_issue_cursor:"
	githubIssueDigestPrefix    = "github_issue_digest:"
	githubIssueCommentedPrefix = "github_issue_commented:"
	defaultGitHubIssuePollMins = 10
	githubIssueBotStatusMarker = "<!-- ghostteam-issue-sync -->"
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

func isOwnIssueStatusComment(c builder.PRComment) bool {
	if strings.Contains(c.Body, githubIssueBotStatusMarker) {
		return true
	}
	lowAuthor := strings.ToLower(strings.TrimSpace(c.Author))
	return strings.HasSuffix(lowAuthor, "[bot]") && strings.Contains(lowAuthor, "ghostteam")
}

func computeIssueHumanDigest(issue builder.IssueSnapshot) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(strings.TrimSpace(issue.State)))
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(issue.Title))
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(issue.Body))
	if len(issue.Labels) > 0 {
		labels := append([]string(nil), issue.Labels...)
		sort.Strings(labels)
		b.WriteByte('|')
		b.WriteString(strings.Join(labels, ","))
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
// self-improvement signals), and compiles substantive open issues into the Master Book.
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
		// Once a cursor exists, fetch "all" updated since the cursor to observe status transitions as well.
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
		for _, brief := range issues {
			if brief.UpdatedAt.After(maxUpdated) {
				maxUpdated = brief.UpdatedAt
			}
			full, gErr := gh.GetIssue(ctx, owner, repoName, brief.Number)
			if gErr != nil {
				o.log.Warn("github issue hydrate failed", "repo", repoSlug, "issue", brief.Number, "err", gErr)
				full = brief
			}

			digest := computeIssueHumanDigest(full)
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
	}

	return ingested, compiledPatches, nil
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

func (o *Orchestrator) closeLinkedIssuesOnPRMerge(ctx context.Context, owner, repoName string, prURL string, trackedIssues []int, prBody string, primaryAdminID int64) {
	gh := o.issueGitHub()
	if gh == nil {
		return
	}
	repoSlug := owner + "/" + repoName
	allIssues := mergeUniqueInts(trackedIssues, builder.ExtractClosingIssueNumbers(repoSlug, prBody))
	if len(allIssues) == 0 {
		return
	}
	for _, num := range allIssues {
		issue, err := gh.GetIssue(ctx, owner, repoName, num)
		if err != nil {
			o.log.Warn("failed to inspect linked github issue on PR merge", "repo", repoSlug, "issue", num, "err", err)
			continue
		}
		if strings.EqualFold(issue.State, "closed") {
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
}
