package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

const (
	githubIssueAnalyzedPrefix       = "github_issue_analyzed:"
	githubIssueStaleFlaggedPrefix   = "github_issue_stale_flagged:"
	githubIssueHygieneLastRunKey    = "github_issue_hygiene_last_run_at"
	githubIssueHygieneSignalFPKey   = "github_issue_hygiene_signal_fp"
	githubIssueHygieneInterval      = 24 * time.Hour
	githubIssueScopingFreshWindow   = 24 * time.Hour
	githubIssueDailyAgentTurnCapUSD = 2.00
	githubIssueNoCommentSentinel    = "NO_COMMENT_NEEDED"
)

func (o *Orchestrator) repoContentGitHub() GitHubRepoContentReader {
	if o == nil || o.prGitHub == nil {
		return nil
	}
	rc, ok := o.prGitHub.(GitHubRepoContentReader)
	if !ok {
		return nil
	}
	return rc
}

func isBotGitHubLogin(login string) bool {
	low := strings.ToLower(strings.TrimSpace(login))
	return low == "" || strings.HasSuffix(low, "[bot]") || strings.Contains(low, "ghostteam")
}

func hasPlanMarkerComment(comments []builder.PRComment) bool {
	for _, c := range comments {
		if strings.Contains(c.Body, githubIssuePlanMarker) {
			return true
		}
	}
	return false
}

// maybePostIssueScopingAnalysis performs deep, read-only research across Master Book, Telegram chat
// history, recent meetings, related GitHub issues, and target repository files before posting ONE
// high-signal Implementation Plan and Open Questions comment on a newly opened human issue.
// It refuses to post if no research tools were called or if the model returns NO_COMMENT_NEEDED.
func (o *Orchestrator) maybePostIssueScopingAnalysis(
	ctx context.Context,
	repoSlug string,
	issue builder.IssueSnapshot,
	primaryAdminID int64,
	now time.Time,
	isBootstrapped bool,
) bool {
	gh := o.issueGitHub()
	if gh == nil || o.agentLoop == nil || !o.isAllowedDevRepo(repoSlug) {
		return false
	}
	if issue.State != "open" || isBotGitHubLogin(issue.Author) {
		return false
	}
	triggerLabel := o.githubIssueTriggerLabel()
	proposalLabel := o.githubIssueProposalLabel()
	planLabel := o.githubIssuePlanLabel()
	explicitPlan := hasIssueLabel(issue.Labels, planLabel)

	// Skip agent-filed proposals, already-triggered/in-progress work, and stale issues unless explicitly labeled "plan".
	if !explicitPlan {
		if hasIssueLabel(issue.Labels, proposalLabel) ||
			hasIssueLabel(issue.Labels, triggerLabel) ||
			hasIssueLabel(issue.Labels, defaultGitHubIssueInProgLabel) ||
			hasIssueLabel(issue.Labels, defaultGitHubIssueStaleLabel) {
			return false
		}
		// Bootstrap safety: never spam pre-existing older backlog issues on initial rollout.
		if !isBootstrapped && (issue.CreatedAt.IsZero() || now.Sub(issue.CreatedAt) > githubIssueScopingFreshWindow) {
			return false
		}
	}

	analyzedKey := fmt.Sprintf("%s%s#%d", githubIssueAnalyzedPrefix, strings.ToLower(repoSlug), issue.Number)
	if !explicitPlan {
		if seen, exists, _ := o.store.GetRuntimeValue(ctx, analyzedKey); exists && seen != "" {
			return false
		}
	}
	if hasPlanMarkerComment(issue.Comments) {
		_ = o.store.SetRuntimeValue(ctx, analyzedKey, now.UTC().Format(time.RFC3339))
		return false
	}

	// Respect the daily agent_turn budget cap.
	if spend, sErr := o.store.GetDailyLLMOpSpendUSD(ctx, now.UTC().Format("2006-01-02"), "agent_turn"); sErr == nil && spend >= githubIssueDailyAgentTurnCapUSD {
		o.log.Info("skipping github issue scoping analysis: daily agent_turn spend cap reached", "repo", repoSlug, "issue", issue.Number, "spend_usd", spend)
		return false
	}

	caller := config.User{
		TelegramID:  primaryAdminID,
		DisplayName: "Admin",
		Tier:        config.TierPilotAdmin,
	}
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		caller = admins[0]
	}

	issueContext, _ := formatIssueForMemory(repoSlug, issue)
	systemPrompt := fmt.Sprintf(
		"You are a senior staff engineer and product analyst for %s.\n"+
			"A human opened a GitHub issue on `%s`. Before leaving ANY comment, you MUST do thorough primary-source research using your read-only tools:\n"+
			"1) Search the Master Book (`search_book` and `read_chapter`) for requirements, business rules, guardrails, and related design decisions.\n"+
			"2) Search Telegram group chats, working notes, and recent meetings (`search_chat_history`, `list_recent_meetings`, `list_private_notes`) for relevant teammate messages, preferences, and constraints.\n"+
			"3) Study the target repository's actual structure and relevant source files (`read_github_repo_file`) so your plan cites REAL file paths, routes, and modules rather than guessing.\n"+
			"4) Check existing open issues (`list_github_issues`) for overlap or dependencies.\n\n"+
			"STRICT QUALITY BAR (anti-fluff rule):\n"+
			"- NEVER leave generic, obvious, or cheerleading comments (such as 'Great idea', 'Design cleanly', or 'Add unit tests').\n"+
			"- Every finding and plan step MUST cite concrete sources: exact Master Book chapter slugs, teammate message or meeting context, or actual file paths you read in `%s`.\n"+
			"- If after researching you cannot add concrete context, code references, or genuine architectural decisions beyond what the issue already says, respond with ONLY `%s`.\n\n"+
			"FORMAT WHEN COMMENTING (concise Strunk & White prose, zero filler):\n"+
			"### Research Context\n"+
			"- Concrete citations from Master Book, Telegram/meetings, and existing repo files.\n\n"+
			"### Proposed Implementation Plan\n"+
			"1. Concrete step referencing real files or modules in `%s`.\n\n"+
			"### Open Questions Before Coding\n"+
			"- At most 3 concrete product or architectural ambiguities that actually change the implementation (or write `None — ready to implement as scoped.`).\n\n"+
			"### Next Step\n"+
			"Reply here with any clarifications, then apply the `%s` label when ready for PR-first implementation.",
		o.wl.TeamID, repoSlug, repoSlug, githubIssueNoCommentSentinel, repoSlug, triggerLabel,
	)

	res, err := o.agentLoop.RunAgentLoop(ctx, AgentLoopRequest{
		ThinkingLevel: "HIGH",
		SystemPrompt:  systemPrompt,
		UserPrompt:    fmt.Sprintf("Research and scope this GitHub issue before implementation:\n\n%s", issueContext),
		MaxTurns:      8,
		Tools:         o.buildAgentTools(true),
		Execute: func(tctx context.Context, name string, args map[string]any) (map[string]any, error) {
			return o.executeAgentTool(tctx, true, caller, name, args)
		},
	})
	if err != nil {
		o.log.Warn("github issue scoping analysis failed", "repo", repoSlug, "issue", issue.Number, "err", err)
		return false
	}

	// Hard quality & research gate: never post a comment generated without calling at least one research tool.
	reply := strings.TrimSpace(res.Text)
	if len(res.ToolCalls) == 0 {
		o.log.Info("skipping github issue scoping comment: agent performed zero research tool calls", "repo", repoSlug, "issue", issue.Number)
		_ = o.store.SetRuntimeValue(ctx, analyzedKey, "skipped_no_research:"+now.UTC().Format(time.RFC3339))
		return false
	}
	if reply == "" || strings.EqualFold(reply, githubIssueNoCommentSentinel) || strings.Contains(reply, githubIssueNoCommentSentinel) || utf8.RuneCountInString(reply) < 120 {
		o.log.Info("skipping github issue scoping comment: no incremental value", "repo", repoSlug, "issue", issue.Number, "tools_used", len(res.ToolCalls))
		_ = o.store.SetRuntimeValue(ctx, analyzedKey, "no_comment_needed:"+now.UTC().Format(time.RFC3339))
		return false
	}

	owner, repoName, ok := splitRepoSlug(repoSlug)
	if !ok {
		return false
	}
	commentBody := fmt.Sprintf("%s\n\n%s\n%s", reply, githubIssuePlanMarker, githubIssueBotStatusMarker)
	if pErr := gh.PostIssueComment(ctx, owner, repoName, issue.Number, commentBody); pErr != nil {
		o.log.Warn("failed to post github issue scoping comment", "repo", repoSlug, "issue", issue.Number, "err", pErr)
		return false
	}
	if explicitPlan {
		_ = gh.RemoveIssueLabel(ctx, owner, repoName, issue.Number, planLabel)
	}
	_ = o.store.SetRuntimeValue(ctx, analyzedKey, now.UTC().Format(time.RFC3339))
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:    primaryAdminID,
		EventType:  "github_issue_scoped",
		BeforeText: fmt.Sprintf("%s#%d: %s", repoSlug, issue.Number, truncateRunes(issue.Title, 90)),
		AfterText:  fmt.Sprintf("turns=%d tools=%s", res.TurnsUsed, strings.Join(res.ToolCalls, ",")),
		Decision:   "commented_plan",
	})
	return true
}

type issueHygieneVerdict struct {
	Number int    `json:"number"`
	Status string `json:"status"` // "obsolete" | "superseded" | "keep"
	Reason string `json:"reason"`
}

func (o *Orchestrator) computeHygieneSignalFingerprint(ctx context.Context) (string, string) {
	var fpParts []string
	var summary strings.Builder

	if o.book != nil {
		if watcher, ok := o.book.(ghostbook.BookWatcher); ok {
			if commits, err := watcher.ListRecentChanges(ctx, 5); err == nil && len(commits) > 0 {
				fpParts = append(fpParts, "book:"+commits[0].CommitSHA)
				summary.WriteString("Recent Master Book commits:\n")
				for _, c := range commits {
					fmt.Fprintf(&summary, "- [%s] %s (%s)\n", c.CommitSHA, c.CommitMessage, strings.Join(c.FilesChanged, ", "))
				}
			}
		}
	}
	if trajs, err := o.store.ListRecentTrajectories(ctx, 20); err == nil {
		mergedCount := 0
		for _, tr := range trajs {
			if tr.EventType == "github_issue_closed_on_merge" || tr.EventType == "self_improve_pr_completed" {
				if mergedCount == 0 {
					summary.WriteString("\nRecent PR/issue milestones:\n")
				}
				fpParts = append(fpParts, tr.EventType+":"+tr.BeforeText)
				fmt.Fprintf(&summary, "- [%s] %s -> %s\n", tr.EventType, tr.BeforeText, truncateRunes(tr.AfterText, 160))
				mergedCount++
				if mergedCount >= 5 {
					break
				}
			}
		}
	}
	if len(fpParts) == 0 {
		return "", ""
	}
	sum := sha256.Sum256([]byte(strings.Join(fpParts, "|")))
	return hex.EncodeToString(sum[:12]), strings.TrimSpace(summary.String())
}

func parseIssueHygieneVerdicts(raw string) []issueHygieneVerdict {
	s := strings.TrimSpace(raw)
	start := strings.Index(s, "[")
	end := strings.LastIndex(s, "]")
	if start < 0 || end <= start {
		return nil
	}
	var out []issueHygieneVerdict
	if err := json.Unmarshal([]byte(s[start:end+1]), &out); err != nil {
		return nil
	}
	return out
}

// RunGitHubIssueHygieneSweep runs once every 24h across allowlisted dev repos:
//  1. Deterministic staleness ($0 LLM cost): auto-closes untouched agent-proposal issues past
//     github_issue_proposal_stale_days (default 14d) as not_planned; flags untouched human issues
//     past github_issue_human_stale_days (default 30d) with a "stale" label and comment (NEVER auto-closes human issues).
//  2. Change-triggered semantic obsolescence check: when fresh Master Book commits or PR completions
//     occurred since the last hygiene run, runs one research-backed read-only audit per repo to auto-close
//     obsolete/superseded agent-proposals and flag potentially obsolete human issues with concrete evidence.
func (o *Orchestrator) RunGitHubIssueHygieneSweep(ctx context.Context, now time.Time) (closedCount int, flaggedCount int, err error) {
	if paused, pErr := o.store.IsPaused(ctx); pErr != nil {
		return 0, 0, pErr
	} else if paused {
		return 0, 0, policy.ErrSystemPaused
	}
	gh := o.issueGitHub()
	if gh == nil {
		return 0, 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	if rawLast, ok, _ := o.store.GetRuntimeValue(ctx, githubIssueHygieneLastRunKey); ok && strings.TrimSpace(rawLast) != "" {
		if lastRun, pErr := time.Parse(time.RFC3339, strings.TrimSpace(rawLast)); pErr == nil && now.Sub(lastRun) < githubIssueHygieneInterval {
			return 0, 0, nil
		}
	}
	_ = o.store.SetRuntimeValue(ctx, githubIssueHygieneLastRunKey, now.UTC().Format(time.RFC3339))

	var primaryAdminID int64
	var adminUser config.User
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		adminUser = admins[0]
		primaryAdminID = adminUser.TelegramID
	}

	proposalLabel := o.githubIssueProposalLabel()
	triggerLabel := o.githubIssueTriggerLabel()
	propStaleDur := time.Duration(o.githubIssueProposalStaleDays()) * 24 * time.Hour
	humanStaleDur := time.Duration(o.githubIssueHumanStaleDays()) * 24 * time.Hour

	signalFP, signalSummary := o.computeHygieneSignalFingerprint(ctx)
	runSemantic := false
	if signalFP != "" && o.agentLoop != nil {
		prevFP, _, _ := o.store.GetRuntimeValue(ctx, githubIssueHygieneSignalFPKey)
		if prevFP != signalFP {
			if spend, sErr := o.store.GetDailyLLMOpSpendUSD(ctx, now.UTC().Format("2006-01-02"), "agent_turn"); sErr != nil || spend < githubIssueDailyAgentTurnCapUSD {
				runSemantic = true
			}
		}
	}

	for _, repoSlug := range o.allowedGitHubIssueRepos() {
		if !o.isAllowedDevRepo(repoSlug) {
			continue
		}
		owner, repoName, ok := splitRepoSlug(repoSlug)
		if !ok {
			continue
		}
		openIssues, lErr := gh.ListIssues(ctx, owner, repoName, "open", time.Time{}, 50)
		if lErr != nil {
			o.log.Warn("github issue hygiene list failed", "repo", repoSlug, "err", lErr)
			continue
		}
		if len(openIssues) == 0 {
			continue
		}

		handled := make(map[int]bool)
		var semanticCandidates []builder.IssueSnapshot

		for _, iss := range openIssues {
			// Never touch issues actively queued or being worked on.
			if hasIssueLabel(iss.Labels, defaultGitHubIssueInProgLabel) ||
				hasIssueLabel(iss.Labels, triggerLabel) ||
				o.hasActiveDevWorkForIssue(ctx, repoSlug, iss.Number) {
				continue
			}
			isProposal := hasIssueLabel(iss.Labels, proposalLabel)
			refTime := iss.UpdatedAt
			if refTime.IsZero() {
				refTime = iss.CreatedAt
			}

			if isProposal && !refTime.IsZero() && now.Sub(refTime) >= propStaleDur {
				reason := fmt.Sprintf("Closed automatically as not planned because this `%s` issue received no human go-ahead or activity for %d days. Reopen and apply `%s` if it becomes a priority again.", proposalLabel, o.githubIssueProposalStaleDays(), triggerLabel)
				if cErr := gh.CloseIssue(ctx, owner, repoName, iss.Number, "not_planned"); cErr == nil {
					_ = gh.PostIssueComment(ctx, owner, repoName, iss.Number, reason+"\n\n"+githubIssueBotStatusMarker)
					_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
						ActorID:    primaryAdminID,
						EventType:  "github_issue_hygiene_closed",
						BeforeText: fmt.Sprintf("%s#%d: %s", repoSlug, iss.Number, truncateRunes(iss.Title, 90)),
						AfterText:  "stale_agent_proposal",
						Decision:   "closed_not_planned",
					})
					closedCount++
					handled[iss.Number] = true
				}
				continue
			}

			if !isProposal && !hasIssueLabel(iss.Labels, defaultGitHubIssueStaleLabel) && !refTime.IsZero() && now.Sub(refTime) >= humanStaleDur {
				flagKey := fmt.Sprintf("%s%s#%d", githubIssueStaleFlaggedPrefix, strings.ToLower(repoSlug), iss.Number)
				if seen, exists, _ := o.store.GetRuntimeValue(ctx, flagKey); !exists || seen == "" {
					msg := fmt.Sprintf("This issue has had no activity for %d days. Please close it if it is no longer needed, or apply `%s` if you would like GhostTeam to implement it.\n\n%s", o.githubIssueHumanStaleDays(), triggerLabel, githubIssueBotStatusMarker)
					_ = gh.AddIssueLabels(ctx, owner, repoName, iss.Number, []string{defaultGitHubIssueStaleLabel})
					if pErr := gh.PostIssueComment(ctx, owner, repoName, iss.Number, msg); pErr == nil {
						_ = o.store.SetRuntimeValue(ctx, flagKey, now.UTC().Format(time.RFC3339))
						_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
							ActorID:    primaryAdminID,
							EventType:  "github_issue_hygiene_flagged",
							BeforeText: fmt.Sprintf("%s#%d: %s", repoSlug, iss.Number, truncateRunes(iss.Title, 90)),
							AfterText:  "stale_human_issue",
							Decision:   "flagged_stale",
						})
						flaggedCount++
						handled[iss.Number] = true
					}
					continue
				}
			}

			semanticCandidates = append(semanticCandidates, iss)
		}

		// Semantic obsolescence check (only when fresh Book commits or PR milestones arrived).
		if runSemantic && len(semanticCandidates) > 0 {
			verdicts := o.auditIssuesForObsolescence(ctx, repoSlug, semanticCandidates, signalSummary, adminUser)
			for _, v := range verdicts {
				if handled[v.Number] {
					continue
				}
				st := strings.ToLower(strings.TrimSpace(v.Status))
				reason := strings.TrimSpace(v.Reason)
				if (st != "obsolete" && st != "superseded") || reason == "" {
					continue
				}
				var target *builder.IssueSnapshot
				for i := range semanticCandidates {
					if semanticCandidates[i].Number == v.Number {
						target = &semanticCandidates[i]
						break
					}
				}
				if target == nil {
					continue
				}
				isProposal := hasIssueLabel(target.Labels, proposalLabel)
				if isProposal {
					if cErr := gh.CloseIssue(ctx, owner, repoName, target.Number, "not_planned"); cErr == nil {
						msg := fmt.Sprintf("Closed automatically as not planned because this `%s` issue appears %s:\n\n%s\n\nReopen and apply `%s` if you still want this implemented.\n\n%s", proposalLabel, st, reason, triggerLabel, githubIssueBotStatusMarker)
						_ = gh.PostIssueComment(ctx, owner, repoName, target.Number, msg)
						_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
							ActorID:    primaryAdminID,
							EventType:  "github_issue_hygiene_closed",
							BeforeText: fmt.Sprintf("%s#%d: %s", repoSlug, target.Number, truncateRunes(target.Title, 90)),
							AfterText:  truncateRunes(reason, 220),
							Decision:   "closed_" + st,
						})
						closedCount++
					}
				} else if !hasIssueLabel(target.Labels, defaultGitHubIssueStaleLabel) {
					flagKey := fmt.Sprintf("%s%s#%d", githubIssueStaleFlaggedPrefix, strings.ToLower(repoSlug), target.Number)
					if seen, exists, _ := o.store.GetRuntimeValue(ctx, flagKey); !exists || seen == "" {
						msg := fmt.Sprintf("Backlog hygiene check: this issue may now be %s based on recent updates:\n\n%s\n\nLeaving it open for your decision. Close it if obsolete, or remove `stale` and apply `%s` if still needed.\n\n%s", st, reason, triggerLabel, githubIssueBotStatusMarker)
						_ = gh.AddIssueLabels(ctx, owner, repoName, target.Number, []string{defaultGitHubIssueStaleLabel})
						if pErr := gh.PostIssueComment(ctx, owner, repoName, target.Number, msg); pErr == nil {
							_ = o.store.SetRuntimeValue(ctx, flagKey, now.UTC().Format(time.RFC3339))
							_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
								ActorID:    primaryAdminID,
								EventType:  "github_issue_hygiene_flagged",
								BeforeText: fmt.Sprintf("%s#%d: %s", repoSlug, target.Number, truncateRunes(target.Title, 90)),
								AfterText:  truncateRunes(reason, 220),
								Decision:   "flagged_" + st,
							})
							flaggedCount++
						}
					}
				}
			}
		}
	}

	if runSemantic && signalFP != "" {
		_ = o.store.SetRuntimeValue(ctx, githubIssueHygieneSignalFPKey, signalFP)
	}
	return closedCount, flaggedCount, nil
}

func (o *Orchestrator) auditIssuesForObsolescence(
	ctx context.Context,
	repoSlug string,
	issues []builder.IssueSnapshot,
	signalSummary string,
	caller config.User,
) []issueHygieneVerdict {
	if o.agentLoop == nil || len(issues) == 0 {
		return nil
	}
	var list strings.Builder
	for i, iss := range issues {
		if i >= 20 {
			break
		}
		fmt.Fprintf(&list, "- #%d [%s] (labels: %s): %s — %s\n",
			iss.Number, iss.State, strings.Join(iss.Labels, ","), iss.Title, truncateRunes(iss.Body, 260))
	}

	systemPrompt := fmt.Sprintf(
		"You are auditing open GitHub issues on `%s` for obsolescence or superseding decisions.\n"+
			"Before marking ANY issue as `obsolete` or `superseded`, you MUST verify using your read-only tools (`search_book`, `read_chapter`, `read_github_repo_file`, `search_chat_history`).\n"+
			"Be conservative: only mark an issue `obsolete` or `superseded` when concrete verified evidence proves it is already implemented in code or explicitly superseded by a newer Master Book decision.\n"+
			"Return ONLY a JSON array of objects: `[{\"number\": 12, \"status\": \"obsolete\"|\"superseded\"|\"keep\", \"reason\": \"Concrete citation\"}]`. Return `[]` if all issues remain valid.",
		repoSlug,
	)
	userPrompt := fmt.Sprintf("Recent signals:\n%s\n\nOpen issues on %s:\n%s", signalSummary, repoSlug, list.String())

	res, err := o.agentLoop.RunAgentLoop(ctx, AgentLoopRequest{
		ThinkingLevel: "HIGH",
		SystemPrompt:  systemPrompt,
		UserPrompt:    userPrompt,
		MaxTurns:      6,
		Tools:         o.buildAgentTools(true),
		Execute: func(tctx context.Context, name string, args map[string]any) (map[string]any, error) {
			return o.executeAgentTool(tctx, true, caller, name, args)
		},
	})
	if err != nil || len(res.ToolCalls) == 0 {
		return nil
	}
	return parseIssueHygieneVerdicts(res.Text)
}
