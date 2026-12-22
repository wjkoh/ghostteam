package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/scout"
	"github.com/wjkoh/ghostteam/internal/store"
)

type SupervisorResult struct {
	GoalsWorked       int
	PromptedForGoal   bool
	QueuedApprovals   int
	CompiledPatches   int
	BookCommits       int
	PromotedGoals     int
	GroupDigests      int
	GitHubIssues      int
	AutonomousPRs     int
	DecisionProposals int
}

// RunSupervisorTick executes one 24/7 autonomous goal-seeking cycle across bounded parallel role workers
// (Book Guardian, Scout, HIGH-thinking Compiler, and approval-gated Coordinator). Global /pause halts all work fail-closed.
func (o *Orchestrator) RunSupervisorTick(ctx context.Context, now time.Time) (SupervisorResult, error) {
	var res SupervisorResult
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return res, err
	} else if paused {
		return res, policy.ErrSystemPaused
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	tickStart := time.Now()

	// Step 0: Change-triggered Master Book Guardian checks for new human commits (zero LLM spend when idle),
	// resolves newly answered gaps, catches contradictions, and promotes fresh ideas into sub-agent goals.
	if gRes, gErr := o.RunBookGuardian(ctx); gErr == nil {
		res.BookCommits = gRes.CommitsInspected
		res.PromotedGoals = gRes.PromotedGoals
		res.CompiledPatches += gRes.SyncedPatches
	} else if !errors.Is(gErr, policy.ErrSystemPaused) {
		o.log.Warn("book guardian check error", "err", gErr)
	}

	// Step 0a: Refresh cached live Telegram group rosters every 6h so group routing matches real members.
	rosterRooms := o.RefreshGroupRosters(ctx, now)
	if rosterRooms > 0 && o.telemetry != nil {
		o.telemetry.RecordEvent("roster_refresh", true)
	}

	// Step 0b: Passive Group Digest Sweep batches new substantive human messages across both silent_observer_only
	// and approval_gated_post rooms into private working memory and the Knowledge Compiler (strictly zero group replies).
	if digested, compiled, dErr := o.RunPassiveGroupDigestSweep(ctx, now); dErr == nil {
		res.GroupDigests = digested
		res.CompiledPatches += compiled
		if digested > 0 && o.telemetry != nil {
			o.telemetry.RecordEvent("group_digest", true)
		}
	} else if !errors.Is(dErr, policy.ErrSystemPaused) {
		o.log.Warn("passive group digest sweep error", "err", dErr)
	}

	// Step 0b2: Self-heal any completed team meeting whose initial webhook compilation timed out or failed.
	if recovered := o.ReconcileUncompiledMeetings(ctx, now); recovered > 0 {
		res.CompiledPatches += recovered
	}

	// Step 0b3: Passive GitHub Issue Ingest Sweep polls allowlisted repositories for new or updated issues,
	// stores them in private working memory, and compiles substantive open issues into the Master Book.
	if ghIngested, ghCompiled, ghErr := o.RunGitHubIssueIngestSweep(ctx, now); ghErr == nil {
		res.GitHubIssues = ghIngested
		res.CompiledPatches += ghCompiled
		if ghIngested > 0 && o.telemetry != nil {
			o.telemetry.RecordEvent("github_issue_ingest", true)
		}
	} else if !errors.Is(ghErr, policy.ErrSystemPaused) {
		o.log.Warn("github issue ingest sweep error", "err", ghErr)
	}

	// Step 0b4: Daily GitHub Issue Hygiene Sweep auto-closes stale or superseded agent-proposals as not_planned
	// and flags stale or potentially obsolete human issues without auto-closing them.
	if closedIssues, flaggedIssues, hErr := o.RunGitHubIssueHygieneSweep(ctx, now); hErr == nil {
		if (closedIssues > 0 || flaggedIssues > 0) && o.telemetry != nil {
			o.telemetry.RecordEvent("github_issue_hygiene", true)
		}
	} else if !errors.Is(hErr, policy.ErrSystemPaused) {
		o.log.Warn("github issue hygiene sweep error", "err", hErr)
	}

	// Step 0b5: Multi-service observability sweep probes companion daemon health, /api/telemetry,
	// optional Cloud Logging errors, and failed GitHub Actions CI runs across all monitored repos.
	if _, svcIssues, oErr := o.RunServiceObservabilitySweep(ctx, now); oErr == nil {
		if svcIssues > 0 && o.telemetry != nil {
			o.telemetry.RecordEvent("service_observability_issue", true)
		}
	} else if !errors.Is(oErr, policy.ErrSystemPaused) {
		o.log.Warn("service observability sweep error", "err", oErr)
	}

	// Step 0b6: Commit-gated weekly codebase audit inspects repos whose default branch HEAD changed,
	// filing high-ROI findings as deduplicated agent-proposal GitHub issues.
	if auditedRepos, auditIssues, aErr := o.RunWeeklyCodebaseAudit(ctx, now); aErr == nil {
		res.DecisionProposals += auditIssues
		if auditedRepos > 0 && o.telemetry != nil {
			o.telemetry.RecordEvent("weekly_codebase_audit", true)
		}
	} else if !errors.Is(aErr, policy.ErrSystemPaused) {
		o.log.Warn("weekly codebase audit error", "err", aErr)
	}

	// Step 0b7: Daily official Model Radar queries authenticated provider model registries (Tier 1 ground truth),
	// smoke-tests newly GA flagship models, and queues deduplicated Inbox upgrade evaluations.
	if radarQueued, mrErr := o.RunModelRadarSweep(ctx, now); mrErr == nil {
		if radarQueued > 0 && o.telemetry != nil {
			o.telemetry.RecordEvent("model_radar_verified", true)
		}
	} else if !errors.Is(mrErr, policy.ErrSystemPaused) {
		o.log.Warn("model radar sweep error", "err", mrErr)
	}

	// Step 0b8: Read-only Release Readiness Watcher monitors shadow telemetry & scrubbed logs in GCS
	// and prod /healthz endpoints, alerting on shadow anomalies or clean 24h+ promotion readiness.
	if relAlerts, relErr := o.RunReleaseReadinessSweep(ctx, now); relErr == nil {
		if relAlerts > 0 && o.telemetry != nil {
			o.telemetry.RecordEvent("release_readiness_alert", true)
		}
	} else if !errors.Is(relErr, policy.ErrSystemPaused) {
		o.log.Warn("release readiness sweep error", "err", relErr)
	}

	// Step 0b9: Weekly change-triggered Memory-Hygiene Red-Team Auditor evaluates aged team-visible
	// working-memory notes against Master Book chapters and AuditBookHealth ($0.00 idle spend),
	// queueing one bundled memory_prune card in the Approval Inbox.
	if mhRes, mhErr := o.RunMemoryHygienePass(ctx, now); mhErr == nil {
		if mhRes.QueuedApproval {
			res.QueuedApprovals++
			if o.telemetry != nil {
				o.telemetry.RecordEvent("memory_hygiene_queued", true)
			}
		}
	} else if !errors.Is(mhErr, policy.ErrSystemPaused) {
		o.log.Warn("memory hygiene pass error", "err", mhErr)
	}

	// Step 0c: Reconcile finished Cloud Run PR worker results (non-blocking GCS check) and run the
	// change-triggered Autonomous Multi-Persona Self-Improvement Loop (default 4h cadence, max 2 PRs/day).
	prDone := o.ReconcileCloudRunPRJobs(ctx, now)
	if prDone > 0 && o.telemetry != nil {
		o.telemetry.RecordEvent("cloudrun_completed", true)
	}
	prReviewed := o.ReconcileOpenPRReviews(ctx, now)
	if prReviewed > 0 {
		prDone += prReviewed
	}
	if sRes, sErr := o.RunAutonomousSelfImprovement(ctx, now); sErr == nil {
		res.AutonomousPRs = sRes.DispatchedPRs
		res.DecisionProposals = sRes.DecisionCards
		res.QueuedApprovals += sRes.DecisionCards
		if o.telemetry != nil {
			if sRes.SkippedIdle {
				o.telemetry.RecordEvent("self_improve_idle_skip", true)
			} else if sRes.ProposalsEvaluated > 0 || sRes.DispatchedPRs > 0 || sRes.DecisionCards > 0 {
				o.telemetry.RecordEvent("self_improve_run", true)
			}
		}
	} else if !errors.Is(sErr, policy.ErrSystemPaused) {
		o.log.Warn("autonomous self-improvement loop error", "err", sErr)
	}

	// Step 0d: Daily online SQLite hot backup (VACUUM INTO -> gzip -> private GCS bucket, once per UTC day).
	backupURI, bErr := o.MaybeBackupDatabaseToGCS(ctx, now)
	if bErr != nil {
		o.log.Warn("daily sqlite gcs backup error", "err", bErr)
	} else if backupURI != "" && o.telemetry != nil {
		o.telemetry.RecordEvent("sqlite_backup", true)
	}

	// Step 0e: Raw media TTL auto-purge sweeper removes expired MP3 files and scrubs expired uploader_only transcripts.
	if purgedMedia := o.PurgeExpiredRawMeetingMedia(ctx, now); purgedMedia > 0 {
		o.log.Info("purged expired raw meeting media", "count", purgedMedia)
	}

	defer func() {
		o.log.Info("supervisor tick finished",
			"duration_ms", time.Since(tickStart).Milliseconds(),
			"book_commits", res.BookCommits,
			"roster_rooms", rosterRooms,
			"group_digests", res.GroupDigests,
			"github_issues", res.GitHubIssues,
			"pr_reconciled", prDone,
			"goals_worked", res.GoalsWorked,
			"compiled_patches", res.CompiledPatches,
			"queued_approvals", res.QueuedApprovals,
			"autonomous_prs", res.AutonomousPRs,
			"backup_uploaded", backupURI != "",
		)
	}()

	// Ensure open /board gap tickets are represented in the persistent goal queue.
	tickets, _ := o.store.ListAllTickets(ctx)
	existingGoals, err := o.store.ListGoals(ctx, "")
	if err != nil {
		return res, err
	}
	goalByTicket := make(map[string]store.Goal)
	for _, g := range existingGoals {
		if g.TicketID != "" {
			goalByTicket[g.TicketID] = g
		}
	}
	for _, t := range tickets {
		g, exists := goalByTicket[t.ID]
		if t.Status == "resolved" {
			if exists && g.Status != "completed" {
				_ = o.store.UpdateGoalProgress(ctx, g.ID, "completed", "ticket resolved", now)
			}
			continue
		}
		if !exists {
			var owner int64
			if len(t.Owners) > 0 {
				owner = t.Owners[0]
			}
			_, _ = o.store.UpsertGoal(ctx, store.Goal{
				ID:          "goal_" + strings.ToLower(t.ID),
				Title:       t.Title,
				Description: t.Question,
				TicketID:    t.ID,
				Priority:    50,
				Status:      "active",
				OwnerUserID: owner,
			})
		}
	}

	autonomousLoopsEnabled := o.wl != nil && o.wl.EnableAutonomousGoalLoops

	const dailyAgentTurnBudgetUSD = 100.00
	if spend, sErr := o.store.GetDailyLLMOpSpendUSD(ctx, now.UTC().Format("2006-01-02"), "agent_turn"); sErr == nil && spend >= dailyAgentTurnBudgetUSD {
		o.log.Info("skipping background goal loops: daily agent_turn spend cap reached", "spend_usd", spend, "cap_usd", dailyAgentTurnBudgetUSD)
		return res, nil
	}

	activeGoals, err := o.store.ListGoals(ctx, "active")
	if err != nil {
		return res, err
	}

	// If no active goals exist, proactively ask pilot_admin for the next priority goal (at most once per 24h in daytime)
	// only when generic autonomous goal loops are enabled.
	if len(activeGoals) == 0 {
		if autonomousLoopsEnabled {
			res.PromptedForGoal = o.maybePromptAdminForGoal(ctx, now)
		}
		return res, nil
	}

	// Select up to 2 goals eligible to run: explicit [inbox] time/condition-gated tasks run whenever their
	// schedule and readiness predicates pass, even if generic autonomous ticket loops are disabled.
	// Waiting goals cost $0.00 in LLM spend.
	freshSignals := res.BookCommits > 0 || res.GroupDigests > 0 || res.GitHubIssues > 0
	readinessCache := &inboxReadinessCache{}
	var batch []store.Goal
	for _, g := range activeGoals {
		if !autonomousLoopsEnabled && !isInboxGoal(g) {
			continue
		}
		if isSkippedNonTicketGoal(g) {
			continue
		}
		if ready, waitReason := o.evaluateGoalReadiness(ctx, g, now, readinessCache); !ready {
			o.log.Info("inbox goal waiting on schedule or condition", "goal_id", g.ID, "title", g.Title, "reason", waitReason)
			continue
		}
		if !g.LastWorkedAt.IsZero() {
			cooldown := o.goalCooldown(ctx, g.ID, freshSignals)
			if now.Sub(g.LastWorkedAt) < cooldown {
				continue
			}
		}
		batch = append(batch, g)
		if len(batch) >= 2 {
			break
		}
	}
	if len(batch) == 0 {
		return res, nil
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, g := range batch {
		goal := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			worked, queued, compiled := o.workSingleGoal(ctx, goal, now)
			o.updateGoalIdleStreak(ctx, goal.ID, queued > 0 || compiled > 0)
			mu.Lock()
			if worked {
				res.GoalsWorked++
			}
			res.QueuedApprovals += queued
			res.CompiledPatches += compiled
			mu.Unlock()
		}()
	}
	wg.Wait()
	return res, nil
}

const goalIdleStreakPrefix = "goal_idle_streak:"

func (o *Orchestrator) goalCooldown(ctx context.Context, goalID string, freshSignals bool) time.Duration {
	if freshSignals {
		return 30 * time.Minute
	}
	raw, ok, err := o.store.GetRuntimeValue(ctx, goalIdleStreakPrefix+goalID)
	if err != nil || !ok {
		return 30 * time.Minute
	}
	streak, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || streak <= 0 {
		return 30 * time.Minute
	}
	if streak == 1 {
		return 2 * time.Hour
	}
	return 6 * time.Hour
}

func (o *Orchestrator) updateGoalIdleStreak(ctx context.Context, goalID string, madeProgress bool) {
	key := goalIdleStreakPrefix + goalID
	if madeProgress {
		_ = o.store.SetRuntimeValue(ctx, key, "0")
		return
	}
	streak := 0
	if raw, ok, err := o.store.GetRuntimeValue(ctx, key); err == nil && ok {
		streak, _ = strconv.Atoi(strings.TrimSpace(raw))
	}
	if streak < 5 {
		streak++
	}
	_ = o.store.SetRuntimeValue(ctx, key, strconv.Itoa(streak))
}

const passiveGroupDigestCursorKey = "passive_group_digest_rowid"

// RunPassiveGroupDigestSweep reads newly observed inbound Telegram group messages past the stored rowid cursor,
// filters out service events and trivial acknowledgments, batches substantive discussions per room into private

func isSkippedNonTicketGoal(g store.Goal) bool {
	if strings.TrimSpace(g.TicketID) != "" {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(g.Title))
	return strings.HasPrefix(low, "[builder]") || strings.HasPrefix(low, "[coordinator]")
}

func (o *Orchestrator) workSingleGoal(ctx context.Context, goal store.Goal, now time.Time) (worked bool, queuedApprovals int, compiledPatches int) {
	notes := goal.Notes
	var scoutText strings.Builder
	inboxTask := isInboxGoal(goal)

	maxTurns := 8
	if inboxTask {
		maxTurns = 16
	} else if strings.TrimSpace(goal.TicketID) == "" {
		maxTurns = 3
	}

	// 1. Multi-turn Research & Execution Agent (gemini-4-neon HIGH + native/MCP tools), falling back to fixed Scout pass offline.
	cycleStart := time.Now()
	directActionExecuted := false
	loopTurns := 0
	loopCalls := 0
	var loopTools []string
	if findings, turns, calls, usedLoop := o.runGoalWithAgentLoop(ctx, goal, now, maxTurns); usedLoop {
		loopTurns = turns
		loopCalls = len(calls)
		loopTools = calls
		if findings != "" {
			scoutText.WriteString(findings)
			scoutText.WriteByte('\n')
		}
		for _, c := range calls {
			if c == "update_ontology" || c == "schedule_inbox_task" {
				directActionExecuted = true
			}
		}
		notes = fmt.Sprintf("agent_loop turns=%d tools=%d", turns, len(calls))
	} else if o.scout != nil {
		query := strings.TrimSpace(goal.Title + " " + goal.Description)
		var providers []string
		if o.scout.BrightDataEnabled() {
			providers = []string{scout.ProviderBrightData}
		}
		dossier, err := o.scout.PrecheckAndEnrich(ctx, query, providers)
		if err == nil {
			for _, f := range dossier.Findings {
				fmt.Fprintf(&scoutText, "[%s] %s: %s\n", f.Provider, f.SourceURL, truncateRunes(f.Summary, 400))
			}
			notes = fmt.Sprintf("scout_findings=%d spend=$%.2f budget_exhausted=%v", len(dossier.Findings), dossier.DailySpendUSD, dossier.BudgetExhausted)
		}
	}

	// 2. Compiler sub-agent (gemini-4-neon HIGH): store working notes and apply hybrid Master Book updates.
	// Skip redundant chapter compilation when an inbox task directly mutated the ontology or scheduled follow-ups.
	if scoutText.Len() > 0 && o.compiler != nil && !(inboxTask && directActionExecuted) {
		if cRes, err := o.CompileAndApply(ctx, "scout_research", goal.ID, 0, goal.Title, scoutText.String()); err == nil {
			compiledPatches += cRes.AutoPatched + cRes.QueuedPatches
		}
	}

	// 3. Coordinator sub-agent (approval-gated per pilot_admin preference):
	// Non-ticket promoted goals auto-complete after one bounded pass so they never spin indefinitely.
	// Ticket-linked goals stay active until resolved or awaiting a human reply.
	// Inbox tasks that hit the agent turn cap without executing their requested write retry once automatically.
	nextStatus := "completed"
	hitTurnCapWithoutWrite := inboxTask && !directActionExecuted && loopTurns >= 12 && !strings.Contains(goal.Notes, "retry=1")
	if hitTurnCapWithoutWrite {
		nextStatus = "active"
		notes = strings.TrimSpace(notes + " retry=1")
	}
	if inboxTask && (directActionExecuted || scoutText.Len() > 0) {
		heading := "Inbox Task Completed"
		if nextStatus == "active" {
			heading = "Inbox Task Continuing Next Tick"
		}
		cleanTitle := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(goal.Title), "[inbox]"))
		if cleanTitle == "" {
			cleanTitle = strings.TrimSpace(goal.Title)
		}
		cleanBody := cleanTelegramSnippet(scoutText.String(), 320)
		var msg strings.Builder
		fmt.Fprintf(&msg, "<b>%s</b>\n• <b>%s</b>", heading, html.EscapeString(truncateRunes(cleanTitle, 120)))
		if loopTurns > 0 {
			fmt.Fprintf(&msg, "\n• Turns: <code>%d</code> | Tools: <code>%d</code>", loopTurns, loopCalls)
		}
		if cleanBody != "" {
			fmt.Fprintf(&msg, "\n• %s", html.EscapeString(cleanBody))
		}
		o.notifyAdminsHTML(ctx, msg.String())
		if strings.TrimSpace(goal.TicketID) == "" && nextStatus == "completed" {
			o.recordGoldenInboxEval(ctx, goal, scoutText.String(), loopTools, time.Since(cycleStart).Milliseconds(), now)
		}
	}
	if goal.TicketID != "" {
		nextStatus = "active"
		t, err := o.store.GetTicket(ctx, goal.TicketID)
		if err == nil && t.Status == "resolved" {
			nextStatus = "completed"
		} else if err == nil && t.Status == "open" && len(t.Owners) > 0 {
			targetID := t.Owners[0]
			if user, ok := o.wl.LookupUser(targetID); ok && user.Tier != config.TierNeverDM && user.Tier != config.TierPilotAdmin {
				if o.hasUpcomingMatchingMeeting(ctx, t.Title, now) {
					notes = strings.TrimSpace(notes + " deferred: matching meeting still upcoming")
				} else {
					hasPending, _ := o.store.HasPendingApprovalForTicket(ctx, "proactive_dm", t.ID)
					if !hasPending {
						impScore, impOK := o.checkOutreachImportance(ctx, "gap_dm", user.DisplayName, formatUserRoleProfile(user), t.Title, t.Question+"\n"+scoutText.String())
						if !impOK {
							notes = strings.TrimSpace(fmt.Sprintf("%s skipped_low_importance(p=%.2f<%.2f)", notes, impScore, o.outreachThreshold()))
							_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
								TicketID:   t.ID,
								ActorID:    targetID,
								EventType:  "outreach_skipped_low_importance",
								BeforeText: t.Title,
								AfterText:  fmt.Sprintf("p=%.2f threshold=%.2f", impScore, o.outreachThreshold()),
								Decision:   "skipped",
							})
						} else {
							draft := o.draftGapOutreach(ctx, user, t, scoutText.String(), "")
							if o.canAutoSendProactiveDM(user) && o.tg != nil {
								markup := buildOutreachMarkup("auto_"+t.ID, draft.Options)
								if dec, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
									ChatID:          targetID,
									Kind:            policy.KindProactiveQuestion,
									Text:            draft.Message,
									AdminPreApprove: true,
								}, markup); sErr == nil && dec.Allow {
									_ = o.store.UpdateTicketStatus(ctx, t.ID, "awaiting_reply", "")
									o.notifyAdminsInfo(ctx, fmt.Sprintf("[Auto-Sent Working-Level DM p=%.2f -> %s] %s", impScore, user.DisplayName, truncateRunes(draft.Message, 160)))
									nextStatus = "blocked_human"
									notes = strings.TrimSpace(notes + " auto_sent_working_level_dm")
								}
							} else {
								metaBytes, _ := json.Marshal(ProactiveDMMeta{
									Options:        draft.Options,
									RelevanceScore: impScore,
									Rationale:      fmt.Sprintf("High-importance core blocker (decision score p=%.2f >= %.2f).", impScore, o.outreachThreshold()),
								})
								if aprID, aErr := o.store.CreateApproval(ctx, store.Approval{
									Kind:         "proactive_dm",
									TargetUserID: targetID,
									TicketID:     t.ID,
									Body:         draft.Message,
									MetadataJSON: string(metaBytes),
								}); aErr == nil {
									o.notifyAdminsApproval(ctx, aprID, fmt.Sprintf("Outreach Draft (p=%.2f) -> %s", impScore, user.DisplayName), draft.Message)
									queuedApprovals++
									nextStatus = "blocked_human"
								}
							}
						}
					}
				}
			}
		}
	}

	_ = o.store.UpdateGoalProgress(ctx, goal.ID, nextStatus, notes, now)
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		TicketID:  goal.TicketID,
		EventType: "supervisor_goal_cycle",
		AfterText: fmt.Sprintf("goal=%s status=%s %s", goal.ID, nextStatus, notes),
		Decision:  nextStatus,
	})
	return true, queuedApprovals, compiledPatches
}

func (o *Orchestrator) maybePromptAdminForGoal(ctx context.Context, now time.Time) bool {
	if o.tg == nil {
		return false
	}
	if lastRaw, ok, _ := o.store.GetRuntimeValue(ctx, "last_goal_prompt_utc"); ok && lastRaw != "" {
		if lastTS, err := time.Parse(time.RFC3339, lastRaw); err == nil && now.Sub(lastTS) < 24*time.Hour {
			return false
		}
	}
	admins := o.wl.AdminUsers()
	if len(admins) == 0 {
		return false
	}
	sentAny := false
	var recentCtx strings.Builder
	if arts, err := o.store.ListRecentMeetingArtifacts(ctx, 2); err == nil {
		for _, a := range arts {
			if a.Title != "" {
				fmt.Fprintf(&recentCtx, "- %s\n", a.Title)
			}
		}
	}
	var bookTOC string
	if book := o.bookForScout(); book != nil {
		if toc, err := book.TableOfContents(ctx); err == nil {
			bookTOC = truncateRunes(extractCompactTOC(toc), 3500)
		}
	}
	for _, admin := range admins {
		if !inDaytimeWindow(now, admin.Timezone, 9, 20) {
			continue
		}
		if until, snoozed, _ := o.store.SnoozeUntil(ctx, admin.TelegramID); snoozed && now.Before(until) {
			continue
		}
		msg := o.composeNaturalGoalCheckIn(ctx, admin, recentCtx.String(), bookTOC)
		dec, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   msg,
		}, nil)
		if err == nil && dec.Allow {
			sentAny = true
		}
	}
	if sentAny {
		_ = o.store.SetRuntimeValue(ctx, "last_goal_prompt_utc", now.UTC().Format(time.RFC3339))
		_ = o.store.SetRuntimeValue(ctx, "awaiting_goal_reply_until", now.Add(12*time.Hour).UTC().Format(time.RFC3339))
	}
	return sentAny
}

func (o *Orchestrator) composeNaturalGoalCheckIn(ctx context.Context, admin config.User, recentMeetings, bookTOC string) string {
	greeting := strings.TrimSpace(admin.Honorific)
	if greeting == "" {
		greeting = strings.TrimSpace(admin.DisplayName)
	}
	fallback := fmt.Sprintf("안녕하세요, %s. 현재 잡혀 있던 우선 과제는 모두 정리되었습니다. 지금 가장 먼저 파고들고 싶은 핵심 이슈나 검증할 가설이 있으신가요? 편하게 텍스트나 음성으로 말씀 주시면 바로 움직이겠습니다.", greeting)
	if o.synth == nil {
		return fallback
	}
	// Offline TemplateSynthesizer returns "Recorded. Full context log: ..." — keep warm natural fallback instead.
	if _, isTpl := o.synth.(TemplateSynthesizer); isTpl {
		return fallback
	}
	draft, err := o.synth.DraftOutreach(ctx, OutreachDraftRequest{
		RecipientName:    admin.DisplayName,
		Honorific:        admin.Honorific,
		SeniorityNote:    "project lead / admin",
		TicketTitle:      "Next Core Priority Check-In",
		TicketQuestion:   "All current active goals are wrapped up. Naturally and briefly ask what core blocker, hypothesis, or goal they have in mind next so the team can start researching right away. Do NOT mention slash commands or /goal or technical queue jargon.",
		GhostbookContext: bookTOC,
		RecentMeetings:   recentMeetings,
	}, 260)
	if err != nil || strings.TrimSpace(draft.Message) == "" {
		return fallback
	}
	return strings.TrimSpace(draft.Message)
}

func (o *Orchestrator) maybeCaptureNaturalGoalReply(ctx context.Context, user config.User, text string) (bool, error) {
	if user.Tier != config.TierPilotAdmin || strings.TrimSpace(text) == "" || strings.HasPrefix(strings.TrimSpace(text), "/") {
		return false, nil
	}
	rawUntil, ok, err := o.store.GetRuntimeValue(ctx, "awaiting_goal_reply_until")
	if err != nil || !ok || strings.TrimSpace(rawUntil) == "" {
		return false, nil
	}
	until, pErr := time.Parse(time.RFC3339, strings.TrimSpace(rawUntil))
	if pErr != nil || time.Now().UTC().After(until) {
		return false, nil
	}
	// Clear the awaiting window and capture their natural-language priority as an active goal.
	_ = o.store.SetRuntimeValue(ctx, "awaiting_goal_reply_until", "")
	clean := strings.TrimSpace(text)
	id, err := o.store.UpsertGoal(ctx, store.Goal{
		Title:       truncateRunes(clean, 200),
		Description: clean,
		Priority:    20,
		Status:      "active",
		OwnerUserID: user.TelegramID,
	})
	if err != nil {
		return false, err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   user.TelegramID,
		EventType: "natural_goal_captured",
		AfterText: fmt.Sprintf("%s: %s", id, clean),
		Decision:  "captured",
	})
	reply := fmt.Sprintf("알겠습니다. 말씀하신 방향을 새 핵심 목표(<code>%s</code>)로 잡았습니다.\n• %s\n\nScout와 Compiler가 바로 관련 자료 리서치와 정리를 시작하겠습니다.",
		html.EscapeString(id), html.EscapeString(truncateRunes(clean, 240)))
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID:    user.TelegramID,
		Kind:      policy.KindDirectReply,
		Text:      truncateTelegramHTML(reply, o.directReplyLimit()),
		ParseMode: "HTML",
	}, nil)
	return true, err
}

func (o *Orchestrator) handleGoalCommand(ctx context.Context, admin config.User, text string) error {
	rest := strings.TrimSpace(strings.TrimPrefix(text, "/goal"))
	if rest == "" || strings.HasPrefix(text, "/goals") {
		return o.handleListGoalsCommand(ctx, admin)
	}
	id, err := o.store.UpsertGoal(ctx, store.Goal{
		Title:       truncateRunes(rest, 200),
		Description: rest,
		Priority:    25,
		Status:      "active",
		OwnerUserID: admin.TelegramID,
	})
	if err != nil {
		return err
	}
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID:    admin.TelegramID,
		Kind:      policy.KindAdminControl,
		Text:      fmt.Sprintf("<b>Goal Added</b> · <code>%s</code>\n• %s", html.EscapeString(id), html.EscapeString(rest)),
		ParseMode: "HTML",
	}, nil)
	return err
}

func (o *Orchestrator) handleListGoalsCommand(ctx context.Context, admin config.User) error {
	goals, err := o.store.ListGoals(ctx, "")
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("<b>Active Team Goals</b>\n\n")
	if len(goals) == 0 {
		b.WriteString("No goals queued yet. Use <code>/goal &lt;objective&gt;</code> to add one.")
	} else {
		for _, g := range goals {
			fmt.Fprintf(&b, "• <code>%s</code> [%s] %s\n", html.EscapeString(g.ID), html.EscapeString(g.Status), html.EscapeString(g.Title))
		}
	}
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID:    admin.TelegramID,
		Kind:      policy.KindAdminControl,
		Text:      truncateTelegramHTML(strings.TrimSpace(b.String()), o.directReplyLimit()),
		ParseMode: "HTML",
	}, nil)
	return err
}

func (o *Orchestrator) hasUpcomingMatchingMeeting(ctx context.Context, topic string, now time.Time) bool {
	meetings, err := o.store.ListMeetings(ctx, "scheduled")
	if err != nil {
		return false
	}
	stopWords := map[string]bool{
		"project": true, "group": true, "call": true, "meeting": true, "sync": true,
		"weekly": true, "discovery": true, "review": true, "team": true, "singapore": true,
		"takeaways": true, "answers": true, "rules": true, "onboarding": true, "steps": true,
	}
	var keywords []string
	for _, f := range strings.Fields(strings.ToLower(topic)) {
		clean := strings.Trim(f, ".,:;()[]{}<>\"'/-")
		if len(clean) >= 5 && !stopWords[clean] {
			keywords = append(keywords, clean)
		}
	}
	if len(keywords) == 0 {
		return false
	}
	for _, m := range resolveVisibleUpcomingMeetings(meetings, now, 7*24*time.Hour) {
		summary := strings.ToLower(m.Summary)
		for _, kw := range keywords {
			if strings.Contains(summary, kw) {
				return true
			}
		}
	}
	return false
}

// NotifyInterestedTeammates scores a Master Book update, completed meeting, or staging release against
// each teammate's configured interests (via gemini-decision-2 when enabled, >= 0.85 threshold, never DMing
