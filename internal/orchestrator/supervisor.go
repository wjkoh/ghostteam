package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"strings"
	"sync"
	"time"

	"github.com/wjkoh/ghostdesk/internal/config"
	"github.com/wjkoh/ghostdesk/internal/policy"
	"github.com/wjkoh/ghostdesk/internal/store"
)

// CompileKnowledgeRequest supplies raw meeting, email, or Scout material to the high-thinking Knowledge Compiler.
type CompileKnowledgeRequest struct {
	SourceKind     string
	SourceRef      string
	Title          string
	RawContent     string
	BookTOC        string
	TicketsSummary string
	ExistingDrafts string
	GhostbookURL   string
}

// ChapterPatchProposal is a structured Master Book update emitted by the Knowledge Compiler.
type ChapterPatchProposal struct {
	Chapter  string `json:"chapter"`
	Risk     string `json:"risk"` // "low" | "high"
	Citation string `json:"citation"`
	OldText  string `json:"old_text,omitempty"`
	NewText  string `json:"new_text"`
	Summary  string `json:"summary"`
	TicketID string `json:"ticket_id,omitempty"`
}

// PrivateNoteProposal is a sensitive, early, or trivial insight routed strictly into GhostDesk private SQLite storage.
type PrivateNoteProposal struct {
	Sensitivity string `json:"sensitivity"` // "private_only" | "working_draft" | "candidate_for_book"
	ChapterHint string `json:"chapter_hint,omitempty"`
	Content     string `json:"content"`
}

// CompilationResult classifies newly extracted intelligence into Master Book patches, private working notes, and follow-up goals.
type CompilationResult struct {
	BookPatches  []ChapterPatchProposal `json:"book_patches"`
	PrivateNotes []PrivateNoteProposal  `json:"private_notes"`
	NewGoals     []string               `json:"new_goals,omitempty"`
}

// KnowledgeCompiler abstracts the gemini-4-neon HIGH reasoning pass for hermetic offline testing.
type KnowledgeCompiler interface {
	CompileKnowledge(ctx context.Context, req CompileKnowledgeRequest) (CompilationResult, error)
}

// NoopCompiler is the deterministic offline fallback when Vertex AI is unconfigured.
type NoopCompiler struct{}

func (NoopCompiler) CompileKnowledge(_ context.Context, _ CompileKnowledgeRequest) (CompilationResult, error) {
	return CompilationResult{}, nil
}

type bookPatchMeta struct {
	Chapter  string `json:"chapter"`
	Citation string `json:"citation"`
	OldText  string `json:"old_text,omitempty"`
	NewText  string `json:"new_text"`
	Summary  string `json:"summary"`
	TicketID string `json:"ticket_id,omitempty"`
}

// CompileSummary reports the outcome of a Knowledge Compiler pass.
type CompileSummary struct {
	AutoPatched   int
	QueuedPatches int
	HaltedPatches int
	PrivateNotes  int
	NewGoals      int
}

// CompileAndApply runs the HIGH-thinking Knowledge Compiler on raw content, stores private or immature notes
// strictly in GhostDesk SQLite, auto-patches low-risk cited facts to Ghostbook, and queues 1-tap pilot_admin
// Telegram approval for high-risk or architectural Master Book edits.
func (o *Orchestrator) CompileAndApply(
	ctx context.Context,
	sourceKind, sourceRef string,
	ownerUserID int64,
	title, rawContent string,
) (CompileSummary, error) {
	var out CompileSummary
	if o.compiler == nil || strings.TrimSpace(rawContent) == "" {
		return out, nil
	}

	var toc string
	if o.book != nil {
		if t, err := o.book.TableOfContents(ctx); err == nil {
			toc = truncateRunes(strings.TrimSpace(t), 3500)
		}
	}
	tickets, _ := o.store.ListAllTickets(ctx)
	var tb strings.Builder
	for _, t := range tickets {
		fmt.Fprintf(&tb, "- [%s] (%s, chapter %s): %s\n", t.ID, t.Status, t.Chapter, t.Title)
	}
	drafts, _ := o.store.ListPrivateNotesForUser(ctx, ownerUserID, ownerUserID == 0, 8)
	var db strings.Builder
	for _, d := range drafts {
		fmt.Fprintf(&db, "- (%s, %s): %s\n", d.Sensitivity, d.ChapterHint, truncateRunes(d.Content, 240))
	}

	res, err := o.compiler.CompileKnowledge(ctx, CompileKnowledgeRequest{
		SourceKind:     sourceKind,
		SourceRef:      sourceRef,
		Title:          title,
		RawContent:     rawContent,
		BookTOC:        toc,
		TicketsSummary: tb.String(),
		ExistingDrafts: db.String(),
		GhostbookURL:   o.wl.GhostbookURL,
	})
	if err != nil {
		return out, err
	}

	for _, pn := range res.PrivateNotes {
		content := strings.TrimSpace(pn.Content)
		if content == "" {
			continue
		}
		sens := strings.ToLower(strings.TrimSpace(pn.Sensitivity))
		switch sens {
		case "private_only", "working_draft", "candidate_for_book":
		default:
			sens = "working_draft"
		}
		if _, err := o.store.CreatePrivateNote(ctx, store.PrivateNote{
			OwnerUserID: ownerUserID,
			SourceKind:  sourceKind,
			SourceRef:   sourceRef,
			Sensitivity: sens,
			ChapterHint: strings.TrimSpace(pn.ChapterHint),
			Content:     content,
		}); err == nil {
			out.PrivateNotes++
		}
	}

	for _, gTitle := range res.NewGoals {
		gTitle = strings.TrimSpace(gTitle)
		if gTitle == "" {
			continue
		}
		if _, err := o.store.UpsertGoal(ctx, store.Goal{
			Title:       gTitle,
			Description: fmt.Sprintf("Extracted from %s (%s)", sourceKind, sourceRef),
			Priority:    100,
			Status:      "active",
			OwnerUserID: ownerUserID,
		}); err == nil {
			out.NewGoals++
		}
	}

	for _, patch := range res.BookPatches {
		chapter := strings.TrimSpace(patch.Chapter)
		newText := strings.TrimSpace(patch.NewText)
		if chapter == "" || newText == "" {
			continue
		}
		citation := strings.TrimSpace(patch.Citation)
		if citation == "" {
			citation = fmt.Sprintf("%s %s", sourceKind, sourceRef)
		}

		// Fail-closed contradiction check before any Master Book write or approval proposal.
		check, err := o.gate.CheckContradiction(ctx, chapter, newText)
		if err != nil {
			return out, err
		}
		if check.Conflict {
			_ = o.escalateConflict(ctx, config.User{DisplayName: "Compiler (" + sourceKind + ")"}, patch.TicketID, newText, check.Reason)
			out.HaltedPatches++
			continue
		}

		// Hybrid policy: only explicit risk="low" auto-patches; anything else queues 1-tap admin approval.
		if strings.EqualFold(strings.TrimSpace(patch.Risk), "low") {
			if err := o.applyPatchToGhostbook(ctx, patch, citation); err != nil {
				o.log.Warn("compiler auto-patch failed, queueing approval fallback", "chapter", chapter, "err", err)
				if qErr := o.queueBookPatchApproval(ctx, patch, citation); qErr == nil {
					out.QueuedPatches++
				}
				continue
			}
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				TicketID:   patch.TicketID,
				EventType:  "compiler_auto_patched",
				BeforeText: truncateRunes(patch.OldText, 300),
				AfterText:  truncateRunes(newText, 600),
				Decision:   "auto_patched:" + chapter,
			})
			out.AutoPatched++
			continue
		}

		if err := o.queueBookPatchApproval(ctx, patch, citation); err == nil {
			out.QueuedPatches++
		}
	}

	return out, nil
}

func (o *Orchestrator) applyPatchToGhostbook(ctx context.Context, patch ChapterPatchProposal, citation string) error {
	chapter := strings.TrimSpace(patch.Chapter)
	citedNew := fmt.Sprintf("%s\n\nSource: %s (%s)", strings.TrimSpace(patch.NewText), citation, time.Now().UTC().Format("2006-01-02"))
	commitMsg := fmt.Sprintf("ghostdesk(compiler): update %s", chapter)
	if strings.TrimSpace(patch.Summary) != "" {
		commitMsg = fmt.Sprintf("ghostdesk(compiler): %s", truncateRunes(strings.TrimSpace(patch.Summary), 72))
	}
	if o.book != nil {
		if strings.TrimSpace(patch.OldText) != "" {
			// Try surgical replacement when the chapter SHA can be read; otherwise fall back to PatchChapter.
			if rawChap, err := o.book.ReadChapter(ctx, chapter); err == nil {
				sha := extractRevisionSHA(rawChap)
				if sha != "" {
					if err := o.book.PatchChapterSurgical(ctx, chapter, commitMsg, sha, patch.OldText, citedNew); err == nil {
						return nil
					}
				}
			}
		}
		if err := o.book.PatchChapter(ctx, chapter, commitMsg, citedNew); err != nil {
			return err
		}
	}
	if strings.TrimSpace(patch.TicketID) != "" {
		_ = o.store.UpdateTicketStatus(ctx, patch.TicketID, "resolved", citation)
	}
	return nil
}

func (o *Orchestrator) queueBookPatchApproval(ctx context.Context, patch ChapterPatchProposal, citation string) error {
	metaBytes, _ := json.Marshal(bookPatchMeta{
		Chapter:  strings.TrimSpace(patch.Chapter),
		Citation: citation,
		OldText:  strings.TrimSpace(patch.OldText),
		NewText:  strings.TrimSpace(patch.NewText),
		Summary:  strings.TrimSpace(patch.Summary),
		TicketID: strings.TrimSpace(patch.TicketID),
	})
	preview := strings.TrimSpace(patch.Summary)
	if preview == "" {
		preview = truncateRunes(strings.TrimSpace(patch.NewText), 240)
	}
	aprID, err := o.store.CreateApproval(ctx, store.Approval{
		Kind:         "book_patch",
		TicketID:     strings.TrimSpace(patch.TicketID),
		Body:         fmt.Sprintf("Chapter %s: %s (Source: %s)", patch.Chapter, preview, citation),
		MetadataJSON: string(metaBytes),
	})
	if err != nil {
		return err
	}
	o.notifyAdminsApproval(ctx, aprID, "Master Book Patch ("+patch.Chapter+")", fmt.Sprintf("%s\nSource: %s", preview, citation))
	return nil
}

func (o *Orchestrator) executeBookPatchApproval(ctx context.Context, apr store.Approval, adminID int64) error {
	var meta bookPatchMeta
	if err := json.Unmarshal([]byte(apr.MetadataJSON), &meta); err != nil {
		return err
	}
	patch := ChapterPatchProposal{
		Chapter:  meta.Chapter,
		Citation: meta.Citation,
		OldText:  meta.OldText,
		NewText:  meta.NewText,
		Summary:  meta.Summary,
		TicketID: meta.TicketID,
	}
	if err := o.applyPatchToGhostbook(ctx, patch, meta.Citation); err != nil {
		return err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		TicketID:  meta.TicketID,
		ActorID:   adminID,
		EventType: "compiler_approved_patch",
		AfterText: truncateRunes(meta.NewText, 600),
		Decision:  "patched:" + meta.Chapter,
	})
	return nil
}

func extractRevisionSHA(raw string) string {
	var parsed struct {
		RevisionSHA string `json:"revision_sha"`
		SHA         string `json:"sha"`
	}
	if json.Unmarshal([]byte(raw), &parsed) == nil {
		if strings.TrimSpace(parsed.RevisionSHA) != "" {
			return strings.TrimSpace(parsed.RevisionSHA)
		}
		if strings.TrimSpace(parsed.SHA) != "" {
			return strings.TrimSpace(parsed.SHA)
		}
	}
	return ""
}

// ReconcileCompletedBots polls Recall.ai for scheduled meetings with a bot_id whose start time has passed
// within the last 24 hours and whose artifacts have not yet been captured via webhook.
func (o *Orchestrator) ReconcileCompletedBots(ctx context.Context, now time.Time) (int, error) {
	if o.recall == nil {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	meetings, err := o.store.ListMeetings(ctx, "scheduled")
	if err != nil {
		return 0, err
	}
	reconciled := 0
	cutoffOld := now.Add(-24 * time.Hour)
	for _, m := range meetings {
		if strings.TrimSpace(m.BotID) == "" || m.StartUTC.IsZero() {
			continue
		}
		if m.StartUTC.After(now) || m.StartUTC.Before(cutoffOld) {
			continue
		}
		art, artErr := o.store.GetMeetingArtifact(ctx, m.BotID)
		if artErr == nil && art.NotifiedAt != "" && (art.AudioPath != "" || art.AudioURL == "") {
			continue
		}
		ev, err := o.recall.FetchArtifacts(ctx, m.BotID)
		if err != nil {
			o.log.Warn("recall fallback reconcile fetch failed", "bot_id", m.BotID, "err", err)
			continue
		}
		hasPayload := strings.TrimSpace(ev.Transcript) != "" ||
			ev.AudioURL != "" ||
			len(ev.ChatMessages) > 0 ||
			ev.StatusCode == "done"
		if !hasPayload {
			continue
		}
		if ev.Metadata == nil {
			ev.Metadata = map[string]string{"meeting_uid": m.UID}
		} else if ev.Metadata["meeting_uid"] == "" {
			ev.Metadata["meeting_uid"] = m.UID
		}
		if ev.StatusCode == "done" {
			ev.Event = "recording.done"
		}
		if err := o.HandleRecallWebhook(ctx, ev); err != nil {
			o.log.Warn("recall fallback reconcile process failed", "bot_id", m.BotID, "err", err)
			continue
		}
		reconciled++
	}
	return reconciled, nil
}

// SupervisorResult summarizes one bounded 24/7 autonomous supervisor cycle.
type SupervisorResult struct {
	GoalsWorked     int
	PromptedForGoal bool
	QueuedApprovals int
	CompiledPatches int
}

// RunSupervisorTick executes one 24/7 autonomous goal-seeking cycle across bounded parallel role workers
// (Scout, HIGH-thinking Compiler, and approval-gated Coordinator). Global /pause halts all work fail-closed.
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

	activeGoals, err := o.store.ListGoals(ctx, "active")
	if err != nil {
		return res, err
	}

	// If no active goals exist, proactively ask pilot_admin for the next priority goal (at most once per 24h in daytime).
	if len(activeGoals) == 0 {
		prompted := o.maybePromptAdminForGoal(ctx, now)
		res.PromptedForGoal = prompted
		return res, nil
	}

	// Select up to 2 goals not worked in the last 30 minutes and run Scout + Compiler + Coordinator in parallel.
	var batch []store.Goal
	for _, g := range activeGoals {
		if !g.LastWorkedAt.IsZero() && now.Sub(g.LastWorkedAt) < 30*time.Minute {
			continue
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

func (o *Orchestrator) workSingleGoal(ctx context.Context, goal store.Goal, now time.Time) (worked bool, queuedApprovals int, compiledPatches int) {
	notes := goal.Notes
	var scoutText strings.Builder

	// 1. Scout sub-agent: research Ghostbook and public registries under the daily USD cap.
	if o.scout != nil {
		query := strings.TrimSpace(goal.Title + " " + goal.Description)
		dossier, err := o.scout.PrecheckAndEnrich(ctx, query, nil)
		if err == nil {
			for _, f := range dossier.Findings {
				fmt.Fprintf(&scoutText, "[%s] %s: %s\n", f.Provider, f.SourceURL, truncateRunes(f.Summary, 400))
			}
			notes = fmt.Sprintf("scout_findings=%d spend=$%.2f budget_exhausted=%v", len(dossier.Findings), dossier.DailySpendUSD, dossier.BudgetExhausted)
		}
	}

	// 2. Compiler sub-agent (gemini-4-neon HIGH): store working notes and apply hybrid Master Book updates.
	if scoutText.Len() > 0 && o.compiler != nil {
		if cRes, err := o.CompileAndApply(ctx, "scout_research", goal.ID, 0, goal.Title, scoutText.String()); err == nil {
			compiledPatches += cRes.AutoPatched + cRes.QueuedPatches
		}
	}

	// 3. Coordinator sub-agent (approval-gated per pilot_admin preference):
	// if linked to an open ticket with an owner and no pending approval yet, queue a 1-tap approval to pilot_admin.
	nextStatus := "active"
	if goal.TicketID != "" {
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
						draft := o.draftGapOutreach(ctx, user, t, scoutText.String(), "")
						metaBytes, _ := json.Marshal(ProactiveDMMeta{Options: draft.Options})
						if aprID, aErr := o.store.CreateApproval(ctx, store.Approval{
							Kind:         "proactive_dm",
							TargetUserID: targetID,
							TicketID:     t.ID,
							Body:         draft.Message,
							MetadataJSON: string(metaBytes),
						}); aErr == nil {
							o.notifyAdminsApproval(ctx, aprID, "Outreach Draft -> "+user.DisplayName, draft.Message)
							queuedApprovals++
							nextStatus = "blocked_human"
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
	for _, admin := range admins {
		if !inDaytimeWindow(now, admin.Timezone, 9, 20) {
			continue
		}
		if until, snoozed, _ := o.store.SnoozeUntil(ctx, admin.TelegramID); snoozed && now.Before(until) {
			continue
		}
		msg := "<b>Goal Queue Empty</b>\nAll tracked goals and /board gaps are resolved. Reply with <code>/goal &lt;objective&gt;</code> to assign the next priority for the agent team."
		dec, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID:    admin.TelegramID,
			Kind:      policy.KindAdminControl,
			Text:      msg,
			ParseMode: "HTML",
		}, nil)
		if err == nil && dec.Allow {
			sentAny = true
		}
	}
	if sentAny {
		_ = o.store.SetRuntimeValue(ctx, "last_goal_prompt_utc", now.UTC().Format(time.RFC3339))
	}
	return sentAny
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
		Text:      truncateRunes(strings.TrimSpace(b.String()), o.directReplyLimit()),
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

func inDaytimeWindow(now time.Time, timezone string, startHour, endHour int) bool {
	loc := time.UTC
	if strings.TrimSpace(timezone) != "" {
		if loaded, err := time.LoadLocation(timezone); err == nil {
			loc = loaded
		}
	}
	h := now.In(loc).Hour()
	return h >= startHour && h < endHour
}

var ErrMissingCompiler = errors.New("orchestrator: knowledge compiler not configured")
