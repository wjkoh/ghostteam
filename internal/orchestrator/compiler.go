package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/store"
)

func formatCompilerTrigger(sourceKind, title, sourceRef string) string {
	kind := strings.ToLower(strings.TrimSpace(sourceKind))
	detail := strings.TrimSpace(title)
	detail = strings.TrimPrefix(detail, "Telegram Group Discussion: ")
	if detail == "" {
		detail = strings.TrimSpace(sourceRef)
	}
	var label string
	switch kind {
	case "telegram_group_digest":
		label = "Telegram Group Digest"
	case "telegram_group_reply":
		label = "Telegram Group Reply"
	case "telegram_option_reply":
		label = "Telegram Button Reply"
	case "telegram_dm":
		label = "Telegram DM"
	case "meeting_transcript", "recall_meeting", "meeting_audio":
		label = "Meeting Transcript"
	case "email", "inbound_email":
		label = "Inbound Email"
	case "goal_supervisor", "agent_loop":
		label = "Autonomous Goal Investigation"
	case "book_guardian":
		label = "Master Book Human Commit Sync"
	default:
		if kind == "" {
			label = "Knowledge Compiler"
		} else {
			label = strings.ReplaceAll(kind, "_", " ")
		}
	}
	if detail == "" {
		return label
	}
	return fmt.Sprintf("%s, %s", label, truncateRunes(detail, 100))
}

func formatEventDatePT(t time.Time) string {
	if t.IsZero() {
		t = time.Now().UTC()
	}
	if loc, err := time.LoadLocation("America/Los_Angeles"); err == nil {
		local := t.In(loc)
		return fmt.Sprintf("%s · slug date %s", local.Format("January 2, 2006 3:04 PM MST"), local.Format("2006-01-02"))
	}
	// Fallback when tzdata is absent in minimal images: fixed PST offset (-08:00).
	local := t.In(time.FixedZone("PST", -8*3600))
	return fmt.Sprintf("%s · slug date %s", local.Format("January 2, 2006 3:04 PM MST"), local.Format("2006-01-02"))
}

// CompileAndApply runs the HIGH-thinking Knowledge Compiler on raw content, stores private or immature notes
// strictly in GhostTeam SQLite, auto-patches low-risk cited facts to GhostBook, and queues 1-tap pilot_admin
// Telegram approval for high-risk or architectural Master Book edits.
func (o *Orchestrator) CompileAndApply(
	ctx context.Context,
	sourceKind, sourceRef string,
	ownerUserID int64,
	title, rawContent string,
) (CompileSummary, error) {
	return o.CompileAndApplyWithMeta(ctx, CompileMeta{
		SourceKind:  sourceKind,
		SourceRef:   sourceRef,
		OwnerUserID: ownerUserID,
		Title:       title,
		EventTime:   time.Now().UTC(),
		RawContent:  rawContent,
	})
}

// CompileAndApplyWithMeta runs the HIGH-thinking Knowledge Compiler with explicit event date and participant metadata.
func (o *Orchestrator) CompileAndApplyWithMeta(ctx context.Context, meta CompileMeta) (CompileSummary, error) {
	sourceKind := meta.SourceKind
	sourceRef := meta.SourceRef
	ownerUserID := meta.OwnerUserID
	title := meta.Title
	rawContent := meta.RawContent
	eventDate := formatEventDatePT(meta.EventTime)
	var out CompileSummary
	if o.compiler == nil || strings.TrimSpace(rawContent) == "" {
		return out, nil
	}

	var toc, styleGuide, recentBriefing, relatedBookContext string
	if book := o.bookForScout(); book != nil {
		var rawTOC string
		if t, err := book.TableOfContents(ctx); err == nil {
			rawTOC = t
			toc = truncateRunes(extractCompactTOC(t), 8000)
			if latestBrief := extractLatestBriefingSlug(t); latestBrief != "" {
				if rawB, bErr := book.ReadChapter(ctx, latestBrief); bErr == nil {
					recentBriefing = fmt.Sprintf("Latest briefing (%s):\n%s", latestBrief, truncateRunes(extractChapterMarkdown(rawB), 4500))
				}
			}
		}
		if rawSG, err := book.ReadChapter(ctx, "STYLE_GUIDE"); err == nil {
			styleGuide = truncateRunes(extractChapterMarkdown(rawSG), 6500)
		}
		var rb strings.Builder
		if dirSnippet := o.readDirectorySnippet(ctx, rawTOC, 4500); dirSnippet != "" {
			fmt.Fprintf(&rb, "Canonical Team & Partner Directory (match exact spellings and titles):\n%s\n", dirSnippet)
		}
		if q := strings.TrimSpace(title); q != "" {
			if hits, sErr := book.Search(ctx, q); sErr == nil {
				if trimmed := strings.TrimSpace(hits); trimmed != "" && trimmed != `{"matches":[]}` {
					if rb.Len() > 0 {
						rb.WriteString("\n")
					}
					fmt.Fprintf(&rb, "Existing Master Book Search Matches for %q:\n%s", truncateRunes(q, 80), truncateRunes(trimmed, 2500))
				}
			}
		}
		relatedBookContext = strings.TrimSpace(rb.String())
	}
	tickets, _ := o.store.ListAllTickets(ctx)
	var tb strings.Builder
	for _, t := range tickets {
		fmt.Fprintf(&tb, "- [%s] (%s, chapter %s): %s\n", t.ID, t.Status, t.Chapter, t.Title)
	}
	drafts, _ := o.store.ListPrivateNotesForUser(ctx, ownerUserID, true, 8)
	var db strings.Builder
	seenNoteIDs := make(map[string]struct{}, len(drafts))
	for _, d := range drafts {
		seenNoteIDs[d.ID] = struct{}{}
		fmt.Fprintf(&db, "- (%s, %s): %s\n", d.Sensitivity, d.ChapterHint, truncateRunes(d.Content, 240))
	}
	if histHits, hErr := o.store.SearchHistory(ctx, store.HistorySearchRequest{
		Query:             title,
		ViewerUserID:      ownerUserID,
		IncludeTeamDrafts: true,
		Limit:             6,
	}); hErr == nil && len(histHits) > 0 {
		for _, h := range histHits {
			if _, dup := seenNoteIDs[h.SourceRef]; dup {
				continue
			}
			fmt.Fprintf(&db, "- [history %s · %s]: %s\n", h.SourceKind, h.RoomOrTitle, truncateRunes(h.Snippet, 260))
		}
	}

	res, err := o.compiler.CompileKnowledge(ctx, CompileKnowledgeRequest{
		SourceKind:         sourceKind,
		SourceRef:          sourceRef,
		Title:              title,
		EventDate:          eventDate,
		Participants:       meta.Participants,
		RawContent:         rawContent,
		BookTOC:            toc,
		StyleGuide:         styleGuide,
		RecentBriefing:     recentBriefing,
		RelatedBookContext: relatedBookContext,
		TicketsSummary:     tb.String(),
		ExistingDrafts:     db.String(),
		GhostbookURL:       o.wl.GhostbookURL,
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

	for _, tid := range res.ResolvedTickets {
		tid = strings.TrimSpace(tid)
		if tid == "" {
			continue
		}
		if err := o.store.UpdateTicketStatus(ctx, tid, "resolved", fmt.Sprintf("Resolved via %s (%s)", sourceKind, sourceRef)); err == nil {
			out.ResolvedTickets++
			_ = o.store.CancelPendingApprovalsForTicket(ctx, tid, fmt.Sprintf("Auto-cancelled: answered in %s (%s)", sourceKind, sourceRef))
			_ = o.store.UpdateGoalProgress(ctx, "goal_"+strings.ToLower(tid), "completed", "resolved via "+sourceKind, time.Now().UTC())
		}
	}

	seenGoalTitles := make(map[string]bool)
	if existingGoals, gErr := o.store.ListGoals(ctx, ""); gErr == nil {
		for _, eg := range existingGoals {
			if eg.Status == "active" || eg.Status == "completed" {
				if norm := normalizeGoalTitleKey(eg.Title); norm != "" {
					seenGoalTitles[norm] = true
				}
			}
		}
	}

	for _, pt := range res.PromotedTasks {
		title := strings.TrimSpace(pt.Title)
		if title == "" {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(pt.Role))
		switch role {
		case "scout", "builder", "compiler", "coordinator":
		default:
			role = "scout"
		}
		fullTitle := fmt.Sprintf("[%s] %s", role, title)
		normKey := normalizeGoalTitleKey(fullTitle)
		if normKey != "" && seenGoalTitles[normKey] {
			continue
		}
		prio := pt.Priority
		if prio <= 0 {
			prio = 40
		}
		desc := strings.TrimSpace(pt.Description)
		if desc == "" {
			desc = fmt.Sprintf("Promoted from %s (%s)", sourceKind, sourceRef)
		}
		if _, err := o.store.UpsertGoal(ctx, store.Goal{
			Title:       fullTitle,
			Description: desc,
			Priority:    prio,
			Status:      "active",
			OwnerUserID: ownerUserID,
		}); err == nil {
			if normKey != "" {
				seenGoalTitles[normKey] = true
			}
			out.NewGoals++
		}
	}

	for _, gTitle := range res.NewGoals {
		gTitle = strings.TrimSpace(gTitle)
		if gTitle == "" {
			continue
		}
		normKey := normalizeGoalTitleKey(gTitle)
		if normKey != "" && seenGoalTitles[normKey] {
			continue
		}
		if _, err := o.store.UpsertGoal(ctx, store.Goal{
			Title:       gTitle,
			Description: fmt.Sprintf("Extracted from %s (%s)", sourceKind, sourceRef),
			Priority:    100,
			Status:      "active",
			OwnerUserID: ownerUserID,
		}); err == nil {
			if normKey != "" {
				seenGoalTitles[normKey] = true
			}
			out.NewGoals++
		}
	}

	writer, hasWriter := o.compiler.(EditorialWriter)
	surgicalWriter, hasSurgical := o.compiler.(SurgicalPatchWriter)
	var creator ghostbook.BookCreator
	var hasCreator bool
	if cb := o.bookForCompiler(); cb != nil {
		creator, hasCreator = cb.(ghostbook.BookCreator)
	}
	type createdBriefing struct {
		slug       string
		title      string
		parentSlug string
	}
	var createdBriefings []createdBriefing

	hasConflictOrSensitive := len(res.OpinionConflicts) > 0
	for _, pn := range res.PrivateNotes {
		if strings.EqualFold(strings.TrimSpace(pn.Sensitivity), "private_only") {
			hasConflictOrSensitive = true
			break
		}
	}

	// Pass 2A: Create standalone chapters (e.g. dedicated Appendix G meeting briefings) with native Markdown obeying STYLE_GUIDE.
	for _, nc := range res.NewChapters {
		slug := normalizeChapterSlug(nc.Slug)
		title := strings.TrimSpace(nc.Title)
		if slug == "" || title == "" {
			continue
		}
		mutCtx, mutCancel := context.WithTimeout(ctx, compilerMutationTimeout)
		citation := strings.TrimSpace(nc.Citation)
		if citation == "" {
			citation = fmt.Sprintf("%s %s", sourceKind, sourceRef)
		}
		body := strings.TrimSpace(nc.Content)
		draftSeed := body
		newChapterReq := EditorialDraftRequest{
			Mode:           "new_chapter",
			Slug:           slug,
			Title:          title,
			EventDate:      eventDate,
			Participants:   meta.Participants,
			Summary:        strings.TrimSpace(nc.Summary),
			Citation:       citation,
			BookTOC:        toc,
			StyleGuide:     styleGuide,
			RecentBriefing: recentBriefing,
			RawContent:     rawContent,
			DraftSeed:      draftSeed,
		}
		if hasWriter {
			if drafted, wErr := writer.DraftChapterMarkdown(mutCtx, newChapterReq); wErr == nil && strings.TrimSpace(drafted) != "" {
				body = strings.TrimSpace(drafted)
			}
		}
		body = sanitizeMasterBookMarkdown(body, true)
		if body == "" {
			mutCancel()
			continue
		}
		check, err := o.gate.CheckContradiction(mutCtx, slug, body)
		if err != nil {
			mutCancel()
			if ctx.Err() != nil {
				return out, err
			}
			o.log.Warn("compiler new_chapter contradiction check failed; continuing", "slug", slug, "err", err)
			out.HaltedPatches++
			continue
		}
		if check.Conflict {
			_ = o.escalateConflict(mutCtx, config.User{DisplayName: "Compiler (" + sourceKind + ")"}, nc.TicketID, truncateRunes(body, 900), check.Reason)
			out.HaltedPatches++
			mutCancel()
			continue
		}
		if shouldRunEditorialGate("new_chapter", nc.Risk, body, hasConflictOrSensitive) {
			var reviseFn editorialRevisionFunc
			if hasWriter {
				reviseFn = func(feedback string) (string, string, bool) {
					revReq := newChapterReq
					revReq.DraftSeed = body
					revReq.RevisionFeedback = feedback
					if drafted, wErr := writer.DraftChapterMarkdown(mutCtx, revReq); wErr == nil && strings.TrimSpace(drafted) != "" {
						clean := sanitizeMasterBookMarkdown(strings.TrimSpace(drafted), true)
						return clean, "", clean != ""
					}
					return "", "", false
				}
			}
			eg := o.runEditorialGate(mutCtx, BookAuditRequest{
				Mode:           "new_chapter",
				Slug:           slug,
				Title:          title,
				EventDate:      eventDate,
				Participants:   meta.Participants,
				Summary:        strings.TrimSpace(nc.Summary),
				Risk:           strings.TrimSpace(nc.Risk),
				DraftMarkdown:  body,
				RawContent:     rawContent,
				StyleGuide:     styleGuide,
				BookTOC:        toc,
				RecentBriefing: recentBriefing,
			}, citation, nc.TicketID, ownerUserID, reviseFn)
			if !eg.Proceed {
				if eg.Halted {
					out.HaltedPatches++
				}
				if eg.Queued {
					out.QueuedPatches++
				}
				mutCancel()
				continue
			}
			body = eg.DraftMarkdown
		}
		if hasCreator && (o.wl.AutoPatchMasterBook || strings.EqualFold(strings.TrimSpace(nc.Risk), "low")) {
			commitMsg := fmt.Sprintf("ghostteam(compiler): add %s", title)
			if strings.TrimSpace(nc.Summary) != "" {
				commitMsg = fmt.Sprintf("ghostteam(compiler): %s", truncateRunes(strings.TrimSpace(nc.Summary), 72))
			}
			if cErr := creator.CreateChapter(mutCtx, slug, title, strings.TrimSpace(nc.ParentSlug), strings.TrimSpace(nc.PartTitle), commitMsg, body); cErr != nil {
				o.log.Warn("compiler create_chapter failed", "slug", slug, "err", cErr)
				mutCancel()
				continue
			}
			createdBriefings = append(createdBriefings, createdBriefing{
				slug:       slug,
				title:      title,
				parentSlug: strings.TrimSpace(nc.ParentSlug),
			})
			if strings.TrimSpace(nc.TicketID) != "" {
				_ = o.store.UpdateTicketStatus(mutCtx, nc.TicketID, "resolved", citation)
			}
			_, _ = o.store.RecordTrajectory(mutCtx, store.Trajectory{
				TicketID:  nc.TicketID,
				EventType: "compiler_created_chapter",
				AfterText: fmt.Sprintf("%s: %s", slug, truncateRunes(nc.Summary, 400)),
				Decision:  "created:" + slug,
			})
			chapURL := o.chapterURL(slug)
			out.UpdatedChapters = appendUniqueSlug(out.UpdatedChapters, slug)
			out.UpdatedLinks = appendUniqueString(out.UpdatedLinks, chapURL)
			if o.wl.AutoPatchMasterBook {
				trigger := formatCompilerTrigger(sourceKind, meta.Title, sourceRef)
				msg := fmt.Sprintf("<b>Master Book Briefing Created</b>\n<i>Trigger: %s</i>\n\n<code>%s</code>\n• %s",
					html.EscapeString(trigger), html.EscapeString(title), html.EscapeString(truncateRunes(nc.Summary, 180)))
				if chapURL != "" {
					msg += fmt.Sprintf("\n\n<a href=\"%s\">Open %s</a>", html.EscapeString(chapURL), html.EscapeString(title))
				}
				o.notifyAdminsHTML(mutCtx, msg)
			}
			out.AutoPatched++
		}
		mutCancel()
	}

	var updatedThematic []string
	// Pass 2B: Apply surgical patches to existing thematic chapters (preferring in-place old_text -> new_text updates).
	for _, patch := range res.BookPatches {
		chapter := strings.TrimSpace(patch.Chapter)
		newText := strings.TrimSpace(patch.NewText)
		if chapter == "" || newText == "" {
			continue
		}
		mutCtx, mutCancel := context.WithTimeout(ctx, compilerMutationTimeout)
		citation := strings.TrimSpace(patch.Citation)
		if citation == "" {
			citation = fmt.Sprintf("%s %s", sourceKind, sourceRef)
		}

		var existingMD string
		var baseDraftReq EditorialDraftRequest
		usedSurgical := false
		if (hasSurgical || hasWriter) && strings.TrimSpace(patch.OldText) == "" {
			if book := o.bookForCompiler(); book != nil {
				if rawCh, rErr := book.ReadChapter(mutCtx, chapter); rErr == nil {
					existingMD = extractChapterMarkdown(rawCh)
				}
			}
			baseDraftReq = EditorialDraftRequest{
				Mode:            "surgical_patch",
				Slug:            chapter,
				Title:           title,
				EventDate:       eventDate,
				Participants:    meta.Participants,
				Summary:         strings.TrimSpace(patch.Summary),
				Citation:        citation,
				BookTOC:         toc,
				StyleGuide:      styleGuide,
				RecentBriefing:  recentBriefing,
				ExistingChapter: truncateRunes(existingMD, 36000),
				RawContent:      rawContent,
				DraftSeed:       newText,
				RelatedLinks:    out.UpdatedLinks,
			}
			if hasSurgical && existingMD != "" {
				if sp, sErr := surgicalWriter.DraftSurgicalPatch(mutCtx, baseDraftReq); sErr == nil && strings.TrimSpace(sp.NewText) != "" {
					cleanNew := sanitizeMasterBookMarkdown(sp.NewText, false)
					if oldTrim := strings.TrimSpace(sp.OldText); oldTrim != "" && strings.Contains(existingMD, oldTrim) {
						patch.OldText = oldTrim
						patch.NewText = cleanNew
						newText = cleanNew
						usedSurgical = true
					} else if cleanNew != "" {
						patch.NewText = cleanNew
						newText = cleanNew
						usedSurgical = true
					}
				}
			}
			if !usedSurgical && hasWriter {
				baseDraftReq.Mode = "chapter_patch"
				baseDraftReq.ExistingChapter = truncateRunes(existingMD, 9000)
				if drafted, wErr := writer.DraftChapterMarkdown(mutCtx, baseDraftReq); wErr == nil && strings.TrimSpace(drafted) != "" {
					newText = sanitizeMasterBookMarkdown(drafted, false)
					patch.NewText = newText
				}
			}
		} else {
			newText = sanitizeMasterBookMarkdown(newText, false)
			patch.NewText = newText
		}

		// Fail-closed contradiction check before any Master Book write or approval proposal.
		check, err := o.gate.CheckContradiction(mutCtx, chapter, newText)
		if err != nil {
			mutCancel()
			if ctx.Err() != nil {
				return out, err
			}
			o.log.Warn("compiler patch contradiction check failed; continuing", "chapter", chapter, "err", err)
			out.HaltedPatches++
			continue
		}
		if check.Conflict {
			_ = o.escalateConflict(mutCtx, config.User{DisplayName: "Compiler (" + sourceKind + ")"}, patch.TicketID, newText, check.Reason)
			out.HaltedPatches++
			mutCancel()
			continue
		}

		patchMode := "chapter_patch"
		if usedSurgical || strings.TrimSpace(patch.OldText) != "" {
			patchMode = "surgical_patch"
		}
		if shouldRunEditorialGate(patchMode, patch.Risk, newText, hasConflictOrSensitive) {
			var reviseFn editorialRevisionFunc
			if hasSurgical && existingMD != "" && patchMode == "surgical_patch" {
				reviseFn = func(feedback string) (string, string, bool) {
					revReq := baseDraftReq
					revReq.DraftSeed = newText
					revReq.RevisionFeedback = feedback
					if sp, sErr := surgicalWriter.DraftSurgicalPatch(mutCtx, revReq); sErr == nil && strings.TrimSpace(sp.NewText) != "" {
						cleanNew := sanitizeMasterBookMarkdown(sp.NewText, false)
						oldTrim := strings.TrimSpace(sp.OldText)
						if oldTrim != "" && !strings.Contains(existingMD, oldTrim) {
							oldTrim = patch.OldText
						}
						return cleanNew, oldTrim, cleanNew != ""
					}
					return "", "", false
				}
			} else if hasWriter {
				reviseFn = func(feedback string) (string, string, bool) {
					revReq := baseDraftReq
					if revReq.Slug == "" {
						revReq = EditorialDraftRequest{
							Mode:            "chapter_patch",
							Slug:            chapter,
							Title:           title,
							EventDate:       eventDate,
							Participants:    meta.Participants,
							Summary:         strings.TrimSpace(patch.Summary),
							Citation:        citation,
							BookTOC:         toc,
							StyleGuide:      styleGuide,
							RecentBriefing:  recentBriefing,
							ExistingChapter: truncateRunes(existingMD, 9000),
							RawContent:      rawContent,
							RelatedLinks:    out.UpdatedLinks,
						}
					}
					revReq.DraftSeed = newText
					revReq.RevisionFeedback = feedback
					if drafted, wErr := writer.DraftChapterMarkdown(mutCtx, revReq); wErr == nil && strings.TrimSpace(drafted) != "" {
						clean := sanitizeMasterBookMarkdown(drafted, false)
						return clean, patch.OldText, clean != ""
					}
					return "", "", false
				}
			}
			eg := o.runEditorialGate(mutCtx, BookAuditRequest{
				Mode:            patchMode,
				Slug:            chapter,
				Title:           title,
				EventDate:       eventDate,
				Participants:    meta.Participants,
				Summary:         strings.TrimSpace(patch.Summary),
				Risk:            strings.TrimSpace(patch.Risk),
				DraftMarkdown:   newText,
				OldText:         patch.OldText,
				RawContent:      rawContent,
				StyleGuide:      styleGuide,
				BookTOC:         toc,
				RecentBriefing:  recentBriefing,
				ExistingChapter: truncateRunes(existingMD, 9000),
			}, citation, patch.TicketID, ownerUserID, reviseFn)
			if !eg.Proceed {
				if eg.Halted {
					out.HaltedPatches++
				}
				if eg.Queued {
					out.QueuedPatches++
				}
				mutCancel()
				continue
			}
			newText = eg.DraftMarkdown
			patch.NewText = newText
			patch.OldText = eg.OldText
		}

		sectionURL := o.chapterSectionURL(chapter, newText)

		// Hybrid policy: explicit risk="low" always auto-patches; when AutoPatchMasterBook is enabled in the
		// team whitelist, non-contradictory patches write directly and notify pilot_admin without gating on approval.
		// Only unresolved contradictions or opinion conflicts escalate to the Approval Inbox.
		if o.wl.AutoPatchMasterBook || strings.EqualFold(strings.TrimSpace(patch.Risk), "low") {
			if err := o.applyPatchToGhostbook(mutCtx, patch, citation); err != nil {
				if errors.Is(err, ErrSurgicalPatchAlreadyApplied) {
					o.log.Info("skipping already-applied surgical patch", "chapter", chapter)
					mutCancel()
					continue
				}
				if o.wl.AutoPatchMasterBook {
					o.log.Warn("compiler auto-patch failed; skipping approval queue under auto_patch_master_book", "chapter", chapter, "err", err)
					_, _ = o.store.RecordTrajectory(mutCtx, store.Trajectory{
						TicketID:   patch.TicketID,
						EventType:  "compiler_auto_patch_failed",
						BeforeText: chapter,
						AfterText:  truncateRunes(err.Error(), 300),
						Decision:   "failed:" + chapter,
					})
					mutCancel()
					continue
				}
				o.log.Warn("compiler auto-patch failed, queueing approval fallback", "chapter", chapter, "err", err)
				if qErr := o.queueBookPatchApproval(ctx, patch, citation); qErr == nil {
					out.QueuedPatches++
				}
				mutCancel()
				continue
			}
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				TicketID:   patch.TicketID,
				EventType:  "compiler_auto_patched",
				BeforeText: truncateRunes(patch.OldText, 300),
				AfterText:  truncateRunes(newText, 600),
				Decision:   "auto_patched:" + chapter,
			})
			if o.wl.AutoPatchMasterBook {
				summaryLine := strings.TrimSpace(patch.Summary)
				if summaryLine == "" {
					summaryLine = truncateRunes(newText, 180)
				}
				trigger := formatCompilerTrigger(sourceKind, meta.Title, sourceRef)
				msg := fmt.Sprintf("<b>Master Book Updated</b>\n<i>Trigger: %s</i>\n\n<code>%s</code>\n• %s",
					html.EscapeString(trigger), html.EscapeString(chapter), html.EscapeString(summaryLine))
				if sectionURL != "" {
					msg += fmt.Sprintf("\n\n<a href=\"%s\">Open section in %s</a>", html.EscapeString(sectionURL), html.EscapeString(chapter))
				}
				o.notifyAdminsHTML(ctx, msg)
			}
			out.UpdatedChapters = appendUniqueSlug(out.UpdatedChapters, chapter)
			updatedThematic = appendUniqueSlug(updatedThematic, chapter)
			out.UpdatedLinks = appendUniqueString(out.UpdatedLinks, sectionURL)
			out.AutoPatched++
			mutCancel()
			continue
		}

		if err := o.queueBookPatchApproval(ctx, patch, citation); err == nil {
			out.UpdatedChapters = appendUniqueSlug(out.UpdatedChapters, chapter)
			out.UpdatedLinks = appendUniqueString(out.UpdatedLinks, sectionURL)
			out.QueuedPatches++
		}
		mutCancel()
	}

	// Pass 2C: Keep Appendix G active rolling briefing log table in sync whenever a new briefing chapter is created.
	for _, cb := range createdBriefings {
		if cb.parentSlug == "appendix-g-alignment-and-archive-log" {
			o.appendBriefingToArchiveLog(ctx, cb.slug, cb.title, meta.EventTime, meta.Participants, updatedThematic)
		}
	}

	for _, oc := range res.OpinionConflicts {
		topic := strings.TrimSpace(oc.Topic)
		if topic == "" || strings.TrimSpace(oc.PositionA) == "" || strings.TrimSpace(oc.PositionB) == "" {
			continue
		}
		refKey := "conflict:" + normalizeChapterSlug(topic)
		if hasPending, _ := o.store.HasPendingApprovalForTicket(ctx, "opinion_reconciliation", refKey); hasPending {
			continue
		}
		synth := strings.TrimSpace(oc.Synthesis)
		if synth == "" {
			synth = fmt.Sprintf("Reconcile %s between %s and %s.", topic, strings.TrimSpace(oc.SourceA), strings.TrimSpace(oc.SourceB))
		}
		metaBytes, _ := json.Marshal(OpinionReconciliationMeta{
			Topic:       topic,
			Chapter:     strings.TrimSpace(oc.Chapter),
			PositionA:   strings.TrimSpace(oc.PositionA),
			SourceA:     strings.TrimSpace(oc.SourceA),
			UserA:       strings.TrimSpace(oc.UserA),
			PositionB:   strings.TrimSpace(oc.PositionB),
			SourceB:     strings.TrimSpace(oc.SourceB),
			UserB:       strings.TrimSpace(oc.UserB),
			Synthesis:   synth,
			AskQuestion: strings.TrimSpace(oc.AskQuestion),
			SourceRef:   fmt.Sprintf("%s %s", sourceKind, sourceRef),
		})
		if aprID, aErr := o.store.CreateApproval(ctx, store.Approval{
			Kind:         "opinion_reconciliation",
			TicketID:     refKey,
			Body:         synth,
			MetadataJSON: string(metaBytes),
		}); aErr == nil {
			preview := fmt.Sprintf("Topic: %s\nA (%s): %s\nB (%s): %s",
				topic, strings.TrimSpace(oc.SourceA), truncateRunes(oc.PositionA, 140),
				strings.TrimSpace(oc.SourceB), truncateRunes(oc.PositionB, 140))
			o.notifyAdminsApproval(ctx, aprID, "Opinion Reconciliation -> "+topic, preview)
			out.OpinionConflicts++
		}
	}

	if len(out.UpdatedChapters) > 0 && res.OntologyUpdates != nil {
		out.OntologyUpdated = o.syncCompilerOntology(ctx, meta, out.UpdatedChapters, res.OntologyUpdates)
	}

	return out, nil
}

func (o *Orchestrator) applyPatchToGhostbook(ctx context.Context, patch ChapterPatchProposal, citation string) error {
	chapter := strings.TrimSpace(patch.Chapter)
	citedNew := sanitizeMasterBookMarkdown(patch.NewText, false)
	lowerNew := strings.ToLower(citedNew)
	alreadyCited := strings.TrimSpace(patch.OldText) != "" || strings.Contains(lowerNew, "source:") || strings.Contains(lowerNew, "/chapters/briefing-") || strings.Contains(lowerNew, "meeting ")
	if !alreadyCited && strings.TrimSpace(citation) != "" {
		citedNew = fmt.Sprintf("%s\n\nSource: %s · %s", citedNew, citation, time.Now().UTC().Format("2006-01-02"))
	}
	commitMsg := fmt.Sprintf("ghostteam(compiler): update %s", chapter)
	if strings.TrimSpace(patch.Summary) != "" {
		commitMsg = fmt.Sprintf("ghostteam(compiler): %s", truncateRunes(strings.TrimSpace(patch.Summary), 72))
	}
	if book := o.bookForCompiler(); book != nil {
		var rawChap string
		var readErr error
		if rc, err := book.ReadChapter(ctx, chapter); err == nil {
			rawChap = rc
			if moved := extractMovedToSlug(rawChap); moved != "" && moved != chapter {
				o.log.Info("following moved ghostbook chapter slug", "role", string(config.RoleCompiler), "from", chapter, "to", moved)
				chapter = moved
				if rc2, err2 := book.ReadChapter(ctx, chapter); err2 == nil {
					rawChap = rc2
				} else {
					readErr = err2
					rawChap = ""
				}
			}
		} else {
			readErr = err
		}
		if oldText := strings.TrimSpace(patch.OldText); oldText != "" {
			// Fail closed for surgical replacements: never fall back to PatchChapter append when OldText is set.
			if readErr != nil || strings.TrimSpace(rawChap) == "" {
				if readErr != nil {
					return fmt.Errorf("surgical patch aborted for %s: failed reading chapter: %w", chapter, readErr)
				}
				return fmt.Errorf("surgical patch aborted for %s: empty chapter content", chapter)
			}
			curMD := extractChapterMarkdown(rawChap)
			if !strings.Contains(curMD, oldText) {
				if strings.Contains(curMD, citedNew) {
					return ErrSurgicalPatchAlreadyApplied
				}
				return fmt.Errorf("surgical patch aborted for %s: old_text not found in current chapter", chapter)
			}
			sha := extractRevisionSHA(rawChap)
			if err := book.PatchChapterSurgical(ctx, chapter, commitMsg, sha, oldText, citedNew); err != nil {
				return fmt.Errorf("surgical patch failed for %s: %w", chapter, err)
			}
		} else {
			if err := book.PatchChapter(ctx, chapter, commitMsg, citedNew); err != nil {
				return err
			}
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

func extractMovedToSlug(raw string) string {
	var parsed struct {
		LifecycleStatus string `json:"lifecycle_status"`
		MovedToSlug     string `json:"moved_to_slug"`
	}
	if json.Unmarshal([]byte(raw), &parsed) == nil {
		if strings.EqualFold(strings.TrimSpace(parsed.LifecycleStatus), "moved") {
			return strings.TrimSpace(parsed.MovedToSlug)
		}
	}
	return ""
}

// ReconcileCompletedBots polls Recall.ai for scheduled meetings with a bot_id whose start time has passed

func (o *Orchestrator) chapterURL(slugOrFile string) string {
	base := strings.TrimRight(strings.TrimSpace(o.wl.GhostbookURL), "/")
	if base == "" {
		return ""
	}
	slug := normalizeChapterSlug(slugOrFile)
	if slug == "" {
		return base
	}
	return base + "/chapters/" + slug
}

// chapterSectionURL builds a direct GhostBook section deep link (<base>/chapters/<slug>#<heading-anchor>)
// using the first Markdown heading found in md, falling back to chapterURL when no heading is present.
func (o *Orchestrator) chapterSectionURL(slugOrFile, md string) string {
	u := o.chapterURL(slugOrFile)
	if u == "" || u == strings.TrimRight(strings.TrimSpace(o.wl.GhostbookURL), "/") {
		return u
	}
	if anchor := markdownHeadingAnchor(md); anchor != "" {
		return u + "#" + anchor
	}
	return u
}

func markdownHeadingAnchor(md string) string {
	for _, rawLine := range strings.Split(md, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "#") {
			continue
		}
		heading := strings.TrimSpace(strings.TrimLeft(line, "#"))
		if heading == "" {
			continue
		}
		var b strings.Builder
		lastHyphen := false
		for _, r := range strings.ToLower(heading) {
			switch {
			case unicode.IsLetter(r) || unicode.IsDigit(r):
				b.WriteRune(r)
				lastHyphen = false
			case r == ' ' || r == '-':
				if b.Len() > 0 && !lastHyphen {
					b.WriteByte('-')
					lastHyphen = true
				}
			}
		}
		return strings.Trim(b.String(), "-")
	}
	return ""
}

func extractChapterMarkdown(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") {
		var parsed struct {
			ContentMarkdown string `json:"content_markdown"`
			Markdown        string `json:"markdown"`
		}
		if json.Unmarshal([]byte(trimmed), &parsed) == nil {
			if strings.TrimSpace(parsed.ContentMarkdown) != "" {
				return strings.TrimSpace(parsed.ContentMarkdown)
			}
			if strings.TrimSpace(parsed.Markdown) != "" {
				return strings.TrimSpace(parsed.Markdown)
			}
		}
	}
	return trimmed
}

func appendUniqueString(list []string, val string) []string {
	val = strings.TrimSpace(val)
	if val == "" {
		return list
	}
	for _, existing := range list {
		if existing == val {
			return list
		}
	}
	return append(list, val)
}

func normalizeChapterSlug(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimPrefix(s, "/")
	s = strings.TrimPrefix(s, "src/")
	s = strings.TrimPrefix(s, "chapters/")
	s = strings.TrimSuffix(s, ".md")
	s = strings.Trim(s, "/")
	if s == "" || strings.EqualFold(s, "summary") || strings.ContainsAny(s, " \t\n\r") {
		return ""
	}
	return s
}

func firstChapterSlug(files []string) string {
	for _, f := range files {
		if slug := normalizeChapterSlug(f); slug != "" {
			return slug
		}
	}
	return ""
}

func appendUniqueSlug(list []string, raw string) []string {
	slug := normalizeChapterSlug(raw)
	if slug == "" {
		return list
	}
	for _, existing := range list {
		if existing == slug {
			return list
		}
	}
	return append(list, slug)
}

// QueueGroupRecapApproval routes a completed meeting recap or staging release to the single most appropriate
// approval_gated_post Telegram group (per meeting/release context) and queues a 1-tap approval card on the

var (
	ErrMissingCompiler             = errors.New("orchestrator: knowledge compiler not configured")
	ErrSurgicalPatchAlreadyApplied = errors.New("orchestrator: surgical patch already applied")
)

var briefingSlugRE = regexp.MustCompile(`briefing-\d{4}-\d{2}-\d{2}-[a-z0-9-]+`)
var mdLinkSlugRE = regexp.MustCompile(`\(([a-z0-9-]+)\.md\)`)

// extractCompactTOC parses GhostBook's get_table_of_contents JSON and returns its compact summary_markdown
// (or a synthesized Markdown list of chapter slugs) so callers see 100% of the book instead of truncating
// raw 30KB+ JSON metadata mid-way through early chapters. Falls back to raw text for plain Markdown inputs.
func extractCompactTOC(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return trimmed
	}
	var parsed struct {
		SummaryMarkdown string `json:"summary_markdown"`
		Chapters        []struct {
			Slug      string `json:"slug"`
			Title     string `json:"title"`
			PartTitle string `json:"part_title"`
			Depth     int    `json:"depth"`
		} `json:"chapters"`
	}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return trimmed
	}
	if sm := strings.TrimSpace(parsed.SummaryMarkdown); sm != "" {
		return sm
	}
	if len(parsed.Chapters) == 0 {
		return trimmed
	}
	var b strings.Builder
	lastPart := ""
	for _, ch := range parsed.Chapters {
		slug := strings.TrimSpace(ch.Slug)
		if slug == "" {
			continue
		}
		if pt := strings.TrimSpace(ch.PartTitle); pt != "" && pt != lastPart {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "# %s\n", pt)
			lastPart = pt
		}
		title := strings.TrimSpace(ch.Title)
		if title == "" {
			title = slug
		}
		indent := ""
		if ch.Depth > 0 {
			indent = "  "
		}
		fmt.Fprintf(&b, "%s- [%s](%s.md)\n", indent, title, slug)
	}
	if out := strings.TrimSpace(b.String()); out != "" {
		return out
	}
	return trimmed
}

// extractDirectorySlug dynamically locates a tenant's team/partner directory chapter slug from TOC JSON or Markdown
// without hardcoding organization-specific chapter slugs.
func extractDirectorySlug(toc string) string {
	var parsed struct {
		Chapters []struct {
			Slug string `json:"slug"`
		} `json:"chapters"`
	}
	var candidates []string
	if strings.HasPrefix(strings.TrimSpace(toc), "{") && json.Unmarshal([]byte(toc), &parsed) == nil {
		for _, ch := range parsed.Chapters {
			if s := strings.TrimSpace(ch.Slug); s != "" {
				candidates = append(candidates, s)
			}
		}
	}
	if len(candidates) == 0 {
		for _, m := range mdLinkSlugRE.FindAllStringSubmatch(toc, -1) {
			if len(m) == 2 {
				candidates = append(candidates, m[1])
			}
		}
	}
	fallback := ""
	for _, s := range candidates {
		low := strings.ToLower(s)
		if strings.Contains(low, "team-directory") {
			return s
		}
		if fallback == "" && strings.Contains(low, "directory") && !strings.Contains(low, "market") {
			fallback = s
		}
	}
	return fallback
}

func (o *Orchestrator) readDirectorySnippet(ctx context.Context, rawTOC string, maxRunes int) string {
	book := o.bookForScout()
	if book == nil || strings.TrimSpace(rawTOC) == "" || maxRunes <= 0 {
		return ""
	}
	dirSlug := extractDirectorySlug(rawTOC)
	if dirSlug == "" {
		return ""
	}
	raw, err := book.ReadChapter(ctx, dirSlug)
	if err != nil {
		return ""
	}
	return truncateRunes(extractChapterMarkdown(raw), maxRunes)
}

// extractLatestBriefingSlug parses the Master Book TOC JSON or Markdown and returns the lexicographically
// newest briefing-YYYY-MM-DD-* slug so Pass 1 can maintain continuity with the most recent session briefing.
func extractLatestBriefingSlug(toc string) string {
	var parsed struct {
		Chapters []struct {
			Slug string `json:"slug"`
		} `json:"chapters"`
	}
	var slugs []string
	if err := json.Unmarshal([]byte(toc), &parsed); err == nil && len(parsed.Chapters) > 0 {
		for _, ch := range parsed.Chapters {
			s := strings.TrimSpace(ch.Slug)
			if briefingSlugRE.MatchString(s) {
				slugs = append(slugs, s)
			}
		}
	}
	if len(slugs) == 0 {
		slugs = briefingSlugRE.FindAllString(toc, -1)
	}
	if len(slugs) == 0 {
		return ""
	}
	sort.Strings(slugs)
	return slugs[len(slugs)-1]
}

// escapeLiteralDollars deterministically escapes bare currency dollar signs ($2M, $0.01) as \$ so KaTeX math
// rendering never triggers on prose or Markdown tables, while leaving already-escaped \$ and code spans intact.
func escapeLiteralDollars(md string) string {
	if !strings.Contains(md, "$") {
		return md
	}
	lines := strings.Split(md, "\n")
	inFence := false
	for li, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence || !strings.Contains(line, "$") {
			continue
		}
		var out strings.Builder
		out.Grow(len(line) + 4)
		inCode := false
		for i := 0; i < len(line); i++ {
			ch := line[i]
			if ch == '`' {
				inCode = !inCode
				out.WriteByte(ch)
				continue
			}
			if !inCode && ch == '$' && i+1 < len(line) && line[i+1] >= '0' && line[i+1] <= '9' {
				if i == 0 || line[i-1] != '\\' {
					out.WriteByte('\\')
				}
			}
			out.WriteByte(ch)
		}
		lines[li] = out.String()
	}
	return strings.Join(lines, "\n")
}

// sanitizeMasterBookMarkdown applies deterministic STYLE_GUIDE post-draft hygiene before committing to GhostBook.
func sanitizeMasterBookMarkdown(md string, isBriefing bool) string {
	s := strings.ReplaceAll(strings.TrimSpace(md), "\r\n", "\n")
	if strings.HasPrefix(s, "```") {
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = s[idx+1:]
		}
		if idx := strings.LastIndex(s, "```"); idx >= 0 {
			s = s[:idx]
		}
		s = strings.TrimSpace(s)
	}
	s = escapeLiteralDollars(s)
	if !isBriefing && strings.Contains(strings.ToLower(s), "/chapters/briefing-") {
		// Strip redundant trailing "Source: ..." footer line when prose already links the briefing chapter.
		lines := strings.Split(s, "\n")
		for len(lines) > 0 {
			last := strings.TrimSpace(lines[len(lines)-1])
			if last == "" {
				lines = lines[:len(lines)-1]
				continue
			}
			if strings.HasPrefix(strings.ToLower(last), "source:") {
				lines = lines[:len(lines)-1]
				continue
			}
			break
		}
		s = strings.TrimSpace(strings.Join(lines, "\n"))
	}
	return s
}

func (o *Orchestrator) appendBriefingToArchiveLog(ctx context.Context, slug, title string, eventTime time.Time, participants, updatedChapters []string) {
	book := o.bookForCompiler()
	if book == nil || strings.TrimSpace(slug) == "" {
		return
	}
	const archiveSlug = "appendix-g-alignment-and-archive-log"
	raw, err := book.ReadChapter(ctx, archiveSlug)
	if err != nil {
		return
	}
	md := extractChapterMarkdown(raw)
	if md == "" || strings.Contains(md, "/chapters/"+slug) {
		return
	}
	sha := extractRevisionSHA(raw)

	dateStr := time.Now().UTC().Format("2006-01-02")
	if !eventTime.IsZero() {
		if loc, err := time.LoadLocation("America/Los_Angeles"); err == nil {
			dateStr = eventTime.In(loc).Format("2006-01-02")
		} else {
			dateStr = eventTime.In(time.FixedZone("PST", -8*3600)).Format("2006-01-02")
		}
	}
	cleanTitle := strings.TrimPrefix(strings.TrimSpace(title), "Briefing:")
	cleanTitle = strings.TrimSpace(cleanTitle)
	if cleanTitle == "" {
		cleanTitle = slug
	}
	partStr := "Team"
	if len(participants) > 0 {
		var cleanParts []string
		for _, p := range participants {
			p = strings.TrimSpace(p)
			if p == "" || strings.Contains(strings.ToLower(p), "notetaker") {
				continue
			}
			cleanParts = append(cleanParts, p)
		}
		if len(cleanParts) > 0 {
			partStr = strings.Join(cleanParts, ", ")
		}
	}
	chapStr := "Active briefing log"
	if len(updatedChapters) > 0 {
		var links []string
		for _, ch := range updatedChapters {
			links = append(links, fmt.Sprintf("[%s](/chapters/%s)", ch, ch))
		}
		chapStr = strings.Join(links, ", ")
	}
	newRow := fmt.Sprintf("| **%s** | [%s](/chapters/%s) | %s | %s |", dateStr, cleanTitle, slug, partStr, chapStr)

	// Locate the last table row inside Section 2 (Active Rolling Briefings) right before "## 3."
	idxSec2 := strings.Index(md, "## 2.")
	idxSec3 := strings.Index(md, "## 3.")
	if idxSec2 >= 0 && idxSec3 > idxSec2 {
		sec2 := md[idxSec2:idxSec3]
		lines := strings.Split(sec2, "\n")
		lastRow := ""
		for i := len(lines) - 1; i >= 0; i-- {
			t := strings.TrimSpace(lines[i])
			if strings.HasPrefix(t, "|") && strings.HasSuffix(t, "|") && !strings.Contains(t, ":---") {
				lastRow = lines[i]
				break
			}
		}
		if lastRow != "" && sha != "" {
			commitMsg := fmt.Sprintf("ghostteam(compiler): index %s in Appendix G log", slug)
			if err := book.PatchChapterSurgical(ctx, archiveSlug, commitMsg, sha, lastRow, lastRow+"\n"+newRow); err == nil {
				return
			}
		}
	}
	_ = book.PatchChapter(ctx, archiveSlug, fmt.Sprintf("ghostteam(compiler): index %s in Appendix G log", slug), newRow)
}

const compilerMutationTimeout = 6 * time.Minute

func normalizeGoalTitleKey(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "[") {
		if idx := strings.Index(s, "]"); idx > 0 && idx < 20 {
			s = strings.TrimSpace(s[idx+1:])
		}
	}
	var b strings.Builder
	prevSpace := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || (r >= 0xAC00 && r <= 0xD7A3) {
			b.WriteRune(r)
			prevSpace = false
		} else if !prevSpace && b.Len() > 0 {
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}
