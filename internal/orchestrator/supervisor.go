package orchestrator

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/scout"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

// CompileKnowledgeRequest supplies raw meeting, email, or Scout material to the high-thinking Knowledge Compiler.
type CompileKnowledgeRequest struct {
	SourceKind     string
	SourceRef      string
	Title          string
	EventDate      string
	Participants   []string
	RawContent     string
	BookTOC        string
	StyleGuide     string
	RecentBriefing string
	TicketsSummary string
	ExistingDrafts string
	GhostbookURL   string
}

// ChapterCreateProposal creates a new standalone chapter (for example a dedicated Appendix G meeting briefing).
type ChapterCreateProposal struct {
	Slug       string `json:"slug"`
	Title      string `json:"title"`
	ParentSlug string `json:"parent_slug,omitempty"`
	PartTitle  string `json:"part_title,omitempty"`
	Risk       string `json:"risk"` // "low" | "high"
	Citation   string `json:"citation"`
	Summary    string `json:"summary"`
	Content    string `json:"content"`
	TicketID   string `json:"ticket_id,omitempty"`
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

// PrivateNoteProposal is a sensitive, early, or trivial insight routed strictly into GhostTeam private SQLite storage.
type PrivateNoteProposal struct {
	Sensitivity string `json:"sensitivity"` // "private_only" | "working_draft" | "candidate_for_book"
	ChapterHint string `json:"chapter_hint,omitempty"`
	Content     string `json:"content"`
}

// PromotedTask is a concrete, high-leverage next task routed to a specific sub-agent role.
type PromotedTask struct {
	Role        string `json:"role"` // "scout" | "builder" | "compiler" | "coordinator"
	Title       string `json:"title"`
	Description string `json:"description"`
	Priority    int    `json:"priority,omitempty"`
}

// OpinionConflictProposal captures a strategic disagreement between two stakeholders across meetings,
// DMs, or Master Book chapters that needs human mediation rather than silent overwriting.
type OpinionConflictProposal struct {
	Topic       string `json:"topic"`
	Chapter     string `json:"chapter"`
	PositionA   string `json:"position_a"`
	SourceA     string `json:"source_a"`
	UserA       string `json:"user_a,omitempty"`
	PositionB   string `json:"position_b"`
	SourceB     string `json:"source_b"`
	UserB       string `json:"user_b,omitempty"`
	Synthesis   string `json:"synthesis"`
	AskQuestion string `json:"ask_question,omitempty"`
}

// OpinionReconciliationMeta is persisted in Approval.MetadataJSON for opinion_reconciliation cards.
type OpinionReconciliationMeta struct {
	Topic       string `json:"topic"`
	Chapter     string `json:"chapter"`
	PositionA   string `json:"position_a"`
	SourceA     string `json:"source_a"`
	UserA       string `json:"user_a,omitempty"`
	PositionB   string `json:"position_b"`
	SourceB     string `json:"source_b"`
	UserB       string `json:"user_b,omitempty"`
	Synthesis   string `json:"synthesis"`
	AskQuestion string `json:"ask_question,omitempty"`
	SourceRef   string `json:"source_ref,omitempty"`
}

// CompilationResult classifies newly extracted intelligence into Master Book new chapters, chapter patches,
// private working notes, opinion conflicts, newly resolved tickets, and promoted next tasks for sub-agents.
type CompilationResult struct {
	NewChapters      []ChapterCreateProposal   `json:"new_chapters,omitempty"`
	BookPatches      []ChapterPatchProposal    `json:"book_patches"`
	PrivateNotes     []PrivateNoteProposal     `json:"private_notes"`
	OpinionConflicts []OpinionConflictProposal `json:"opinion_conflicts,omitempty"`
	ResolvedTickets  []string                  `json:"resolved_tickets,omitempty"`
	PromotedTasks    []PromotedTask            `json:"promoted_tasks,omitempty"`
	NewGoals         []string                  `json:"new_goals,omitempty"`
}

// EditorialDraftRequest asks Pass 2 of the editorial Compiler to write pure native Markdown (never JSON-escaped)
// obeying STYLE_GUIDE and grounded in the full source material plus the live target chapter.
type EditorialDraftRequest struct {
	Mode            string // "new_chapter" | "chapter_patch" | "surgical_patch"
	Slug            string
	Title           string
	EventDate       string
	Participants    []string
	Summary         string
	Citation        string
	BookTOC         string
	StyleGuide      string
	RecentBriefing  string
	ExistingChapter string
	RawContent      string
	DraftSeed       string
	RelatedLinks    []string
}

// SurgicalPatchResult carries an in-place old_text -> new_text replacement grounded in a live chapter.
type SurgicalPatchResult struct {
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
}

// SurgicalPatchWriter is an optional extension of EditorialWriter that integrates new facts directly into
// existing tables or prose via exact old_text -> new_text replacements rather than stacking bottom subsections.
type SurgicalPatchWriter interface {
	DraftSurgicalPatch(ctx context.Context, req EditorialDraftRequest) (SurgicalPatchResult, error)
}

// EditorialWriter is an optional extension of KnowledgeCompiler that writes native Markdown in Pass 2
// after reading STYLE_GUIDE and the live target chapter.
type EditorialWriter interface {
	DraftChapterMarkdown(ctx context.Context, req EditorialDraftRequest) (string, error)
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
	AutoPatched      int
	QueuedPatches    int
	HaltedPatches    int
	PrivateNotes     int
	OpinionConflicts int
	ResolvedTickets  int
	NewGoals         int
	UpdatedChapters  []string
	UpdatedLinks     []string
}

// CompileMeta bundles source metadata (including real event date and participant roster) for CompileAndApplyWithMeta.
type CompileMeta struct {
	SourceKind   string
	SourceRef    string
	OwnerUserID  int64
	Title        string
	EventTime    time.Time
	Participants []string
	RawContent   string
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

	var toc, styleGuide, recentBriefing string
	if o.book != nil {
		if t, err := o.book.TableOfContents(ctx); err == nil {
			toc = truncateRunes(strings.TrimSpace(t), 4500)
			if latestBrief := extractLatestBriefingSlug(t); latestBrief != "" {
				if rawB, bErr := o.book.ReadChapter(ctx, latestBrief); bErr == nil {
					recentBriefing = fmt.Sprintf("Latest briefing (%s):\n%s", latestBrief, truncateRunes(extractChapterMarkdown(rawB), 4500))
				}
			}
		}
		if rawSG, err := o.book.ReadChapter(ctx, "STYLE_GUIDE"); err == nil {
			styleGuide = truncateRunes(extractChapterMarkdown(rawSG), 6500)
		}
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
		SourceKind:     sourceKind,
		SourceRef:      sourceRef,
		Title:          title,
		EventDate:      eventDate,
		Participants:   meta.Participants,
		RawContent:     rawContent,
		BookTOC:        toc,
		StyleGuide:     styleGuide,
		RecentBriefing: recentBriefing,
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
		prio := pt.Priority
		if prio <= 0 {
			prio = 40
		}
		desc := strings.TrimSpace(pt.Description)
		if desc == "" {
			desc = fmt.Sprintf("Promoted from %s (%s)", sourceKind, sourceRef)
		}
		if _, err := o.store.UpsertGoal(ctx, store.Goal{
			Title:       fmt.Sprintf("[%s] %s", role, title),
			Description: desc,
			Priority:    prio,
			Status:      "active",
			OwnerUserID: ownerUserID,
		}); err == nil {
			out.NewGoals++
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

	writer, hasWriter := o.compiler.(EditorialWriter)
	surgicalWriter, hasSurgical := o.compiler.(SurgicalPatchWriter)
	creator, hasCreator := o.book.(ghostbook.BookCreator)
	type createdBriefing struct {
		slug       string
		title      string
		parentSlug string
	}
	var createdBriefings []createdBriefing

	// Pass 2A: Create standalone chapters (e.g. dedicated Appendix G meeting briefings) with native Markdown obeying STYLE_GUIDE.
	for _, nc := range res.NewChapters {
		slug := normalizeChapterSlug(nc.Slug)
		title := strings.TrimSpace(nc.Title)
		if slug == "" || title == "" {
			continue
		}
		citation := strings.TrimSpace(nc.Citation)
		if citation == "" {
			citation = fmt.Sprintf("%s %s", sourceKind, sourceRef)
		}
		body := strings.TrimSpace(nc.Content)
		if hasWriter {
			if drafted, wErr := writer.DraftChapterMarkdown(ctx, EditorialDraftRequest{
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
				DraftSeed:      body,
			}); wErr == nil && strings.TrimSpace(drafted) != "" {
				body = strings.TrimSpace(drafted)
			}
		}
		body = sanitizeMasterBookMarkdown(body, true)
		if body == "" {
			continue
		}
		check, err := o.gate.CheckContradiction(ctx, slug, body)
		if err != nil {
			return out, err
		}
		if check.Conflict {
			_ = o.escalateConflict(ctx, config.User{DisplayName: "Compiler (" + sourceKind + ")"}, nc.TicketID, truncateRunes(body, 900), check.Reason)
			out.HaltedPatches++
			continue
		}
		if hasCreator && (o.wl.AutoPatchMasterBook || strings.EqualFold(strings.TrimSpace(nc.Risk), "low")) {
			commitMsg := fmt.Sprintf("ghostteam(compiler): add %s", title)
			if strings.TrimSpace(nc.Summary) != "" {
				commitMsg = fmt.Sprintf("ghostteam(compiler): %s", truncateRunes(strings.TrimSpace(nc.Summary), 72))
			}
			if cErr := creator.CreateChapter(ctx, slug, title, strings.TrimSpace(nc.ParentSlug), strings.TrimSpace(nc.PartTitle), commitMsg, body); cErr != nil {
				o.log.Warn("compiler create_chapter failed", "slug", slug, "err", cErr)
				continue
			}
			createdBriefings = append(createdBriefings, createdBriefing{
				slug:       slug,
				title:      title,
				parentSlug: strings.TrimSpace(nc.ParentSlug),
			})
			if strings.TrimSpace(nc.TicketID) != "" {
				_ = o.store.UpdateTicketStatus(ctx, nc.TicketID, "resolved", citation)
			}
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				TicketID:  nc.TicketID,
				EventType: "compiler_created_chapter",
				AfterText: fmt.Sprintf("%s: %s", slug, truncateRunes(nc.Summary, 400)),
				Decision:  "created:" + slug,
			})
			chapURL := o.chapterURL(slug)
			out.UpdatedChapters = appendUniqueSlug(out.UpdatedChapters, slug)
			out.UpdatedLinks = appendUniqueString(out.UpdatedLinks, chapURL)
			if o.wl.AutoPatchMasterBook {
				msg := fmt.Sprintf("<b>Master Book Briefing Created</b> · <code>%s</code>\n• %s", html.EscapeString(title), html.EscapeString(truncateRunes(nc.Summary, 180)))
				if chapURL != "" {
					msg += fmt.Sprintf("\n<a href=\"%s\">Open %s</a>", html.EscapeString(chapURL), html.EscapeString(title))
				}
				o.notifyAdminsHTML(ctx, msg)
			}
			out.AutoPatched++
		}
	}

	var updatedThematic []string
	// Pass 2B: Apply surgical patches to existing thematic chapters (preferring in-place old_text -> new_text updates).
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

		if (hasSurgical || hasWriter) && strings.TrimSpace(patch.OldText) == "" {
			var existingMD string
			if o.book != nil {
				if rawCh, rErr := o.book.ReadChapter(ctx, chapter); rErr == nil {
					existingMD = extractChapterMarkdown(rawCh)
				}
			}
			draftReq := EditorialDraftRequest{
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
				ExistingChapter: truncateRunes(existingMD, 18000),
				RawContent:      rawContent,
				DraftSeed:       newText,
				RelatedLinks:    out.UpdatedLinks,
			}
			usedSurgical := false
			if hasSurgical && existingMD != "" {
				if sp, sErr := surgicalWriter.DraftSurgicalPatch(ctx, draftReq); sErr == nil && strings.TrimSpace(sp.NewText) != "" {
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
				draftReq.Mode = "chapter_patch"
				draftReq.ExistingChapter = truncateRunes(existingMD, 9000)
				if drafted, wErr := writer.DraftChapterMarkdown(ctx, draftReq); wErr == nil && strings.TrimSpace(drafted) != "" {
					newText = sanitizeMasterBookMarkdown(drafted, false)
					patch.NewText = newText
				}
			}
		} else {
			newText = sanitizeMasterBookMarkdown(newText, false)
			patch.NewText = newText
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

		sectionURL := o.chapterSectionURL(chapter, newText)

		// Hybrid policy: explicit risk="low" always auto-patches; when AutoPatchMasterBook is enabled in the
		// team whitelist, non-contradictory high-risk patches also write directly and notify pilot_admin.
		if o.wl.AutoPatchMasterBook || strings.EqualFold(strings.TrimSpace(patch.Risk), "low") {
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
			if o.wl.AutoPatchMasterBook {
				summaryLine := strings.TrimSpace(patch.Summary)
				if summaryLine == "" {
					summaryLine = truncateRunes(newText, 180)
				}
				msg := fmt.Sprintf("<b>Master Book Updated</b> · <code>%s</code>\n• %s", html.EscapeString(chapter), html.EscapeString(summaryLine))
				if sectionURL != "" {
					msg += fmt.Sprintf("\n<a href=\"%s\">Open section in %s</a>", html.EscapeString(sectionURL), html.EscapeString(chapter))
				}
				o.notifyAdminsHTML(ctx, msg)
			}
			out.UpdatedChapters = appendUniqueSlug(out.UpdatedChapters, chapter)
			updatedThematic = appendUniqueSlug(updatedThematic, chapter)
			out.UpdatedLinks = appendUniqueString(out.UpdatedLinks, sectionURL)
			out.AutoPatched++
			continue
		}

		if err := o.queueBookPatchApproval(ctx, patch, citation); err == nil {
			out.UpdatedChapters = appendUniqueSlug(out.UpdatedChapters, chapter)
			out.UpdatedLinks = appendUniqueString(out.UpdatedLinks, sectionURL)
			out.QueuedPatches++
		}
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

	return out, nil
}

// ResolveOpinionReconciliation executes an admin reconciliation choice (adopt_a, adopt_b, adopt_synthesis, ask_both, or reject).
func (o *Orchestrator) ResolveOpinionReconciliation(ctx context.Context, aprID, choice, editedBody, reason string, actorID int64) (store.Approval, error) {
	apr, err := o.store.GetApproval(ctx, aprID)
	if err != nil {
		return store.Approval{}, err
	}
	if apr.Kind != "opinion_reconciliation" {
		return apr, fmt.Errorf("approval %s is not an opinion_reconciliation", aprID)
	}
	var meta OpinionReconciliationMeta
	_ = json.Unmarshal([]byte(apr.MetadataJSON), &meta)

	choice = strings.ToLower(strings.TrimSpace(choice))
	if choice == "reject" {
		return o.ReviewApproval(ctx, aprID, "reject", editedBody, reason, actorID)
	}

	decisionNote := strings.TrimSpace(reason)
	if decisionNote == "" {
		decisionNote = "choice=" + choice
	} else {
		decisionNote = fmt.Sprintf("choice=%s | %s", choice, decisionNote)
	}

	switch choice {
	case "adopt_a", "adopt_b", "adopt_synthesis":
		resolved := strings.TrimSpace(editedBody)
		if resolved == "" {
			switch choice {
			case "adopt_a":
				resolved = fmt.Sprintf("### Reconciled Decision: %s\n\nAdopted position from %s: %s", meta.Topic, meta.SourceA, meta.PositionA)
			case "adopt_b":
				resolved = fmt.Sprintf("### Reconciled Decision: %s\n\nAdopted position from %s: %s", meta.Topic, meta.SourceB, meta.PositionB)
			default:
				resolved = fmt.Sprintf("### Reconciled Decision: %s\n\n%s", meta.Topic, meta.Synthesis)
			}
		} else if !strings.HasPrefix(resolved, "#") {
			resolved = fmt.Sprintf("### Reconciled Decision: %s\n\n%s", meta.Topic, resolved)
		}

		chapter := strings.TrimSpace(meta.Chapter)
		if chapter != "" && o.book != nil {
			check, gErr := o.gate.CheckContradiction(ctx, chapter, resolved)
			if gErr != nil {
				return apr, gErr
			}
			if check.Conflict {
				return apr, fmt.Errorf("reconciled decision blocked by policy invariant: %s", check.Reason)
			}
			patch := ChapterPatchProposal{
				Chapter: chapter,
				Risk:    "high",
				Summary: "Reconcile team alignment on " + meta.Topic,
				NewText: resolved,
			}
			if err := o.applyPatchToGhostbook(ctx, patch, meta.SourceRef); err != nil {
				return apr, err
			}
		}
		if err := o.store.DecideApprovalFull(ctx, aprID, "approved", actorID, resolved, "", decisionNote); err != nil {
			return apr, err
		}
		apr.Status = "approved"
		apr.Body = resolved
		apr.DecisionReason = decisionNote
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			TicketID:   apr.TicketID,
			ActorID:    actorID,
			EventType:  "opinion_reconciled",
			BeforeText: meta.Topic,
			AfterText:  truncateRunes(resolved, 500),
			Decision:   choice,
		})
		return apr, nil

	case "ask_both":
		question := strings.TrimSpace(editedBody)
		if question == "" {
			question = strings.TrimSpace(meta.AskQuestion)
		}
		if question == "" {
			question = fmt.Sprintf("%s 건에 대해 두 관점(%s vs %s)이 확인되어 정렬이 필요합니다. 선호하시는 방향을 알려주실 수 있을까요?",
				meta.Topic, truncateRunes(meta.PositionA, 60), truncateRunes(meta.PositionB, 60))
		}
		targets := o.matchStakeholdersByName(meta.UserA, meta.UserB, meta.SourceA, meta.SourceB)
		queued := 0
		for _, u := range targets {
			if u.Tier == config.TierNeverDM || u.Tier == config.TierPilotAdmin {
				continue
			}
			opts := []string{"A안 지지", "B안 지지", "절충안 동의"}
			dmMeta, _ := json.Marshal(ProactiveDMMeta{
				Options:   opts,
				Rationale: fmt.Sprintf("Clarifying team alignment conflict on %s", meta.Topic),
			})
			msg := truncateRunes(question, o.wl.MaxTelegramChars)
			if o.canAutoSendProactiveDM(u) {
				if _, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
					ChatID:          u.TelegramID,
					Kind:            policy.KindProactiveQuestion,
					Text:            msg,
					AdminPreApprove: true,
				}, buildOutreachMarkup(aprID, opts)); sErr == nil {
					queued++
				}
			} else if _, cErr := o.store.CreateApproval(ctx, store.Approval{
				Kind:         "proactive_dm",
				TargetUserID: u.TelegramID,
				TicketID:     fmt.Sprintf("%s:u%d", apr.TicketID, u.TelegramID),
				Body:         msg,
				MetadataJSON: string(dmMeta),
			}); cErr == nil {
				queued++
			}
		}
		note := fmt.Sprintf("%s (stakeholders_contacted=%d)", decisionNote, queued)
		if err := o.store.DecideApprovalFull(ctx, aprID, "approved", actorID, question, "", note); err != nil {
			return apr, err
		}
		apr.Status = "approved"
		apr.Body = question
		apr.DecisionReason = note
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			TicketID:   apr.TicketID,
			ActorID:    actorID,
			EventType:  "opinion_reconciliation_ask_both",
			BeforeText: meta.Topic,
			AfterText:  note,
			Decision:   "ask_both",
		})
		return apr, nil

	default:
		return apr, fmt.Errorf("unsupported reconciliation choice: %q", choice)
	}
}

func (o *Orchestrator) matchStakeholdersByName(hints ...string) []config.User {
	seen := make(map[int64]bool)
	var out []config.User
	for _, raw := range hints {
		h := strings.ToLower(strings.TrimSpace(raw))
		if h == "" {
			continue
		}
		for _, u := range o.wl.Users {
			if seen[u.TelegramID] {
				continue
			}
			dn := strings.ToLower(strings.TrimSpace(u.DisplayName))
			hn := strings.ToLower(strings.TrimSpace(u.Honorific))
			handle := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(u.Handle), "@"))
			if (dn != "" && (strings.Contains(h, dn) || strings.Contains(dn, h))) ||
				(hn != "" && strings.Contains(h, hn)) ||
				(handle != "" && strings.Contains(h, handle)) {
				seen[u.TelegramID] = true
				out = append(out, u)
			}
		}
	}
	return out
}

func (o *Orchestrator) canAutoSendProactiveDM(user config.User) bool {
	return o.wl != nil && o.wl.AutoSendWorkingLevelDMs &&
		user.Tier == config.TierProactivePilot && !user.RequireAdminApproval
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
	if o.book != nil {
		patched := false
		if strings.TrimSpace(patch.OldText) != "" {
			// Try surgical replacement when the chapter SHA can be read; otherwise fall back to PatchChapter.
			if rawChap, err := o.book.ReadChapter(ctx, chapter); err == nil {
				sha := extractRevisionSHA(rawChap)
				if sha != "" {
					if err := o.book.PatchChapterSurgical(ctx, chapter, commitMsg, sha, patch.OldText, citedNew); err == nil {
						patched = true
					}
				}
			}
		}
		if !patched {
			if err := o.book.PatchChapter(ctx, chapter, commitMsg, citedNew); err != nil {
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

// GuardianResult summarizes one change-triggered Master Book Guardian check.
type GuardianResult struct {
	CommitsInspected int
	ConflictsHalted  int
	ResolvedTickets  int
	PromotedGoals    int
	SyncedPatches    int
}

// RunBookGuardian polls GhostBook list_recent_changes (zero LLM cost when idle) and inspects any new human commits
// to catch invariant contradictions, auto-close answered /board gaps, propose cross-chapter syncs, and promote
// high-leverage ideas into concrete next tasks for Scout, Builder, Compiler, and Coordinator sub-agents.
func (o *Orchestrator) RunBookGuardian(ctx context.Context) (GuardianResult, error) {
	var res GuardianResult
	if o.book == nil {
		return res, nil
	}
	watcher, ok := o.book.(ghostbook.BookWatcher)
	if !ok {
		return res, nil
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return res, err
	} else if paused {
		return res, policy.ErrSystemPaused
	}

	commits, err := watcher.ListRecentChanges(ctx, 10)
	if err != nil || len(commits) == 0 {
		return res, err
	}
	latestSHA := strings.TrimSpace(commits[0].FullSHA)
	if latestSHA == "" {
		latestSHA = strings.TrimSpace(commits[0].CommitSHA)
	}
	if latestSHA == "" {
		return res, nil
	}

	lastSeen, seenExists, err := o.store.GetRuntimeValue(ctx, "last_seen_book_sha")
	if err != nil {
		return res, err
	}
	// First bootstrap records the head SHA without replaying historical commits.
	if !seenExists || strings.TrimSpace(lastSeen) == "" {
		_ = o.store.SetRuntimeValue(ctx, "last_seen_book_sha", latestSHA)
		return res, nil
	}
	if strings.EqualFold(strings.TrimSpace(lastSeen), latestSHA) {
		return res, nil
	}

	// Collect unseen commits oldest-first (capped at 5 per tick).
	var unseen []ghostbook.CommitSummary
	for _, c := range commits {
		sha := strings.TrimSpace(c.FullSHA)
		if sha == "" {
			sha = strings.TrimSpace(c.CommitSHA)
		}
		if strings.EqualFold(sha, strings.TrimSpace(lastSeen)) {
			break
		}
		unseen = append(unseen, c)
		if len(unseen) >= 5 {
			break
		}
	}
	// Reverse to process chronologically.
	for i, j := 0, len(unseen)-1; i < j; i, j = i+1, j-1 {
		unseen[i], unseen[j] = unseen[j], unseen[i]
	}

	for _, c := range unseen {
		// Prevent self-editing loops: skip commits authored by this agent.
		if strings.EqualFold(strings.TrimSpace(c.AuthorEmail), strings.TrimSpace(o.wl.EmailAddress)) ||
			strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.CommitMessage)), "ghostteam") {
			continue
		}
		sha := strings.TrimSpace(c.CommitSHA)
		if sha == "" {
			sha = strings.TrimSpace(c.FullSHA)
		}
		diff, dErr := watcher.GetCommitDiff(ctx, sha)
		if dErr != nil || strings.TrimSpace(diff) == "" {
			continue
		}
		res.CommitsInspected++

		chapters := strings.Join(c.FilesChanged, ", ")
		check, gErr := o.gate.CheckContradiction(ctx, chapters, diff)
		if gErr == nil && check.Conflict {
			_ = o.escalateConflict(ctx, config.User{DisplayName: "Master Book Guardian (" + c.AuthorName + ")"}, "", truncateRunes(diff, 800), check.Reason)
			res.ConflictsHalted++
			continue
		}

		rawContent := fmt.Sprintf("Author: %s <%s>\nCommit: %s (%s)\nFiles: %s\n\nUnified Diff:\n%s",
			c.AuthorName, c.AuthorEmail, sha, c.CommitMessage, chapters, truncateRunes(diff, 14000))
		cRes, cErr := o.CompileAndApply(ctx, "master_book_change", sha, 0, c.CommitMessage, rawContent)
		if cErr != nil {
			o.log.Warn("book guardian compile failed", "commit", sha, "err", cErr)
			continue
		}
		res.ResolvedTickets += cRes.ResolvedTickets
		res.PromotedGoals += cRes.NewGoals
		res.SyncedPatches += cRes.AutoPatched + cRes.QueuedPatches

		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			EventType:  "book_guardian_commit",
			BeforeText: fmt.Sprintf("%s by %s (%s)", sha, c.AuthorName, chapters),
			AfterText:  fmt.Sprintf("resolved=%d promoted_goals=%d synced_patches=%d", cRes.ResolvedTickets, cRes.NewGoals, cRes.AutoPatched+cRes.QueuedPatches),
			Decision:   "audited",
		})
		shareLink := o.chapterURL(firstChapterSlug(c.FilesChanged))
		if len(c.FilesChanged) > 1 {
			var extraLinks []string
			for _, f := range c.FilesChanged {
				if u := o.chapterURL(f); u != "" && u != o.wl.GhostbookURL {
					extraLinks = append(extraLinks, u)
				}
			}
			if len(extraLinks) > 0 {
				chapters += "\nRelated chapter URLs: " + strings.Join(extraLinks, ", ")
			}
		}
		o.NotifyInterestedTeammates(ctx, "master_book_change", "book:"+sha,
			fmt.Sprintf("Master Book updated: %s", c.CommitMessage),
			fmt.Sprintf("Author: %s <%s>\nFiles: %s\nChanges:\n%s", c.AuthorName, c.AuthorEmail, chapters, truncateRunes(diff, 1400)),
			shareLink)
	}

	_ = o.store.SetRuntimeValue(ctx, "last_seen_book_sha", latestSHA)
	return res, nil
}

// SupervisorResult summarizes one bounded 24/7 autonomous supervisor cycle.
type SupervisorResult struct {
	GoalsWorked     int
	PromptedForGoal bool
	QueuedApprovals int
	CompiledPatches int
	BookCommits     int
	PromotedGoals   int
	GroupDigests    int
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

	// Step 0: Change-triggered Master Book Guardian checks for new human commits (zero LLM spend when idle),
	// resolves newly answered gaps, catches contradictions, and promotes fresh ideas into sub-agent goals.
	if gRes, gErr := o.RunBookGuardian(ctx); gErr == nil {
		res.BookCommits = gRes.CommitsInspected
		res.PromotedGoals = gRes.PromotedGoals
		res.CompiledPatches += gRes.SyncedPatches
	} else if !errors.Is(gErr, policy.ErrSystemPaused) {
		o.log.Warn("book guardian check error", "err", gErr)
	}

	// Step 0b: Passive Group Digest Sweep batches new substantive human messages across both silent_observer_only
	// and approval_gated_post rooms into private working memory and the Knowledge Compiler (strictly zero group replies).
	if digested, compiled, dErr := o.RunPassiveGroupDigestSweep(ctx, now); dErr == nil {
		res.GroupDigests = digested
		res.CompiledPatches += compiled
	} else if !errors.Is(dErr, policy.ErrSystemPaused) {
		o.log.Warn("passive group digest sweep error", "err", dErr)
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

const passiveGroupDigestCursorKey = "passive_group_digest_rowid"

// RunPassiveGroupDigestSweep reads newly observed inbound Telegram group messages past the stored rowid cursor,
// filters out service events and trivial acknowledgments, batches substantive discussions per room into private
// working memory, and compiles relevant updates into the Master Book with strictly zero unsolicited group replies.
func (o *Orchestrator) RunPassiveGroupDigestSweep(ctx context.Context, now time.Time) (int, int, error) {
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return 0, 0, err
	} else if paused {
		return 0, 0, policy.ErrSystemPaused
	}
	var afterRowID int64
	if rawCursor, ok, err := o.store.GetRuntimeValue(ctx, passiveGroupDigestCursorKey); err == nil && ok {
		if parsed, pErr := strconv.ParseInt(strings.TrimSpace(rawCursor), 10, 64); pErr == nil && parsed > 0 {
			afterRowID = parsed
		}
	}
	events, maxRowID, err := o.store.ListInboundGroupEventsAfterRowID(ctx, afterRowID, 200)
	if err != nil {
		return 0, 0, err
	}
	if len(events) == 0 {
		return 0, 0, nil
	}

	type groupBatch struct {
		chatID     int64
		roomName   string
		lines      []string
		speakers   []string
		speakerSet map[string]struct{}
		totalRunes int
		latestAt   time.Time
	}
	var order []int64
	batches := make(map[int64]*groupBatch)
	attachmentsProcessed := 0
	const maxAttachmentsPerSweep = 4
	const maxURLsPerRoom = 4
	fetchedURLsByRoom := make(map[int64]map[string]struct{})

	for _, ev := range events {
		var msg telegram.Message
		if uErr := json.Unmarshal([]byte(ev.PayloadJSON), &msg); uErr != nil {
			continue
		}
		if msg.From != nil && msg.From.IsBot {
			continue
		}
		// Direct replies to the bot's own messages in approval-gated groups are already compiled on arrival.
		if _, isApprovalGroup := o.wl.LookupApprovalGroup(ev.ChatID); isApprovalGroup &&
			msg.ReplyToMessage != nil && msg.ReplyToMessage.From != nil && msg.ReplyToMessage.From.IsBot {
			continue
		}
		text := strings.TrimSpace(msg.Text)
		if text == "" {
			text = strings.TrimSpace(msg.Caption)
		}
		hasAttachment := msg.Document != nil || len(msg.Photo) > 0 || msg.Voice != nil || msg.Audio != nil
		urls := extractMessageURLs(msg)
		if !hasAttachment && len(urls) == 0 && (text == "" || isTrivialGroupAck(text)) {
			continue
		}
		b, exists := batches[ev.ChatID]
		if !exists {
			roomName := strings.TrimSpace(msg.Chat.Title)
			if grp, ok := o.wl.LookupApprovalGroup(ev.ChatID); ok && grp.Name != "" {
				roomName = grp.Name
			} else if grp, ok := o.wl.LookupSilentGroup(ev.ChatID); ok && grp.Name != "" {
				roomName = grp.Name
			}
			if roomName == "" {
				roomName = fmt.Sprintf("Telegram Group %d", ev.ChatID)
			}
			b = &groupBatch{
				chatID:     ev.ChatID,
				roomName:   roomName,
				speakerSet: make(map[string]struct{}),
			}
			batches[ev.ChatID] = b
			order = append(order, ev.ChatID)
		}
		speaker := "Teammate"
		if msg.From != nil {
			if u, ok := o.lookupUser(ctx, msg.From.ID); ok && strings.TrimSpace(u.DisplayName) != "" {
				speaker = u.DisplayName
			} else if strings.TrimSpace(msg.From.FirstName) != "" {
				speaker = strings.TrimSpace(msg.From.FirstName)
			} else if strings.TrimSpace(msg.From.Username) != "" {
				speaker = "@" + strings.TrimSpace(msg.From.Username)
			}
		}
		if _, seen := b.speakerSet[speaker]; !seen {
			b.speakerSet[speaker] = struct{}{}
			b.speakers = append(b.speakers, speaker)
		}
		if text != "" && !isTrivialGroupAck(text) {
			b.lines = append(b.lines, fmt.Sprintf("[%s]: %s", speaker, text))
			b.totalRunes += len([]rune(text))
		} else if text != "" && (hasAttachment || len(urls) > 0) {
			b.lines = append(b.lines, fmt.Sprintf("[%s]: %s", speaker, text))
			b.totalRunes += len([]rune(text))
		}

		// Ingest group attachments (PDF, PNG/JPEG screenshots, Office docs, plain text, voice/audio).
		if hasAttachment && attachmentsProcessed < maxAttachmentsPerSweep {
			if note := o.ingestGroupAttachment(ctx, msg, text); note != "" {
				b.lines = append(b.lines, fmt.Sprintf("[%s attachment]: %s", speaker, note))
				b.totalRunes += len([]rune(note))
				attachmentsProcessed++
			}
		}

		// Fetch and read linked public web pages (both bare URLs and hidden Telegram text_link entities).
		if len(urls) > 0 && o.urlFetcher != nil {
			seenRoomURLs := fetchedURLsByRoom[ev.ChatID]
			if seenRoomURLs == nil {
				seenRoomURLs = make(map[string]struct{})
				fetchedURLsByRoom[ev.ChatID] = seenRoomURLs
			}
			for _, rawURL := range urls {
				if len(seenRoomURLs) >= maxURLsPerRoom {
					break
				}
				if _, dup := seenRoomURLs[rawURL]; dup || o.shouldSkipGroupURL(rawURL) {
					continue
				}
				seenRoomURLs[rawURL] = struct{}{}
				if pageText, fErr := o.urlFetcher.FetchURL(ctx, rawURL); fErr == nil && strings.TrimSpace(pageText) != "" {
					entry := fmt.Sprintf("Linked page (%s): %s", rawURL, truncateRunes(strings.TrimSpace(pageText), 1800))
					b.lines = append(b.lines, fmt.Sprintf("[%s link]: %s", speaker, entry))
					b.totalRunes += len([]rune(entry))
				} else {
					// Record hidden hyperlink URL even if behind login wall so the Compiler still sees the link.
					entry := fmt.Sprintf("Shared URL: %s", rawURL)
					b.lines = append(b.lines, fmt.Sprintf("[%s link]: %s", speaker, entry))
					b.totalRunes += len([]rune(entry))
				}
			}
		}
		if ev.CreatedAt.After(b.latestAt) {
			b.latestAt = ev.CreatedAt
		}
	}

	var primaryAdminID int64
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		primaryAdminID = admins[0].TelegramID
	}

	digested := 0
	compiledPatches := 0
	for _, chatID := range order {
		b := batches[chatID]
		if len(b.lines) == 0 || (b.totalRunes < 25 && len(b.lines) < 2) {
			continue
		}
		transcript := truncateRunes(strings.Join(b.lines, "\n"), 12000)
		sourceRef := fmt.Sprintf("chat:%d:rowid:%d", chatID, maxRowID)
		eventTime := b.latestAt
		if eventTime.IsZero() {
			eventTime = now
		}
		_, _ = o.store.CreatePrivateNote(ctx, store.PrivateNote{
			OwnerUserID: primaryAdminID,
			SourceKind:  "telegram_group_digest",
			SourceRef:   sourceRef,
			Sensitivity: "working_draft",
			Content:     fmt.Sprintf("[%s] %s", b.roomName, truncateRunes(transcript, 4000)),
		})
		summary, cErr := o.CompileAndApplyWithMeta(ctx, CompileMeta{
			SourceKind:   "telegram_group_digest",
			SourceRef:    sourceRef,
			OwnerUserID:  primaryAdminID,
			Title:        "Telegram Group Discussion: " + b.roomName,
			RawContent:   transcript,
			EventTime:    eventTime,
			Participants: b.speakers,
		})
		if cErr != nil {
			o.log.Warn("passive group digest compile failed", "chat_id", chatID, "room", b.roomName, "err", cErr)
		} else {
			compiledPatches += summary.AutoPatched + summary.QueuedPatches
		}
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			ActorID:    primaryAdminID,
			EventType:  "passive_group_digest",
			BeforeText: b.roomName,
			AfterText:  fmt.Sprintf("messages=%d speakers=%d auto_patched=%d queued=%d", len(b.lines), len(b.speakers), summary.AutoPatched, summary.QueuedPatches),
			Decision:   "digested",
		})
		digested++
	}

	if maxRowID > afterRowID {
		_ = o.store.SetRuntimeValue(ctx, passiveGroupDigestCursorKey, strconv.FormatInt(maxRowID, 10))
	}
	return digested, compiledPatches, nil
}

func isTrivialGroupAck(text string) bool {
	trimmed := strings.TrimSpace(strings.ToLower(text))
	if trimmed == "" || strings.HasPrefix(trimmed, "/") {
		return true
	}
	if len([]rune(trimmed)) <= 8 {
		switch strings.Trim(trimmed, "!.?~ ") {
		case "hi", "hello", "hey", "ok", "okay", "yes", "no", "thx", "thanks", "ty", "got it", "noted", "lgtm", "nice", "good",
			"네", "넵", "네네", "알겠습니다", "감사합니다", "감사해요", "고맙습니다", "확인", "확인요", "좋아요", "오케이", "ㅇㅋ", "ㅋㅋ", "ㅋㅋㅋ", "ㅎㅎ", "ㅎㅎㅎ":
			return true
		}
	}
	return len([]rune(trimmed)) < 5
}

var reGroupURL = regexp.MustCompile(`https?://[^\s<>()\[\]"']+`)

func extractMessageURLs(msg telegram.Message) []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(raw string) {
		clean := strings.TrimRight(strings.TrimSpace(raw), ".,;:!?)]}>\"'")
		if clean == "" || (!strings.HasPrefix(clean, "http://") && !strings.HasPrefix(clean, "https://")) {
			return
		}
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	for _, ent := range msg.Entities {
		if ent.Type == "text_link" && ent.URL != "" {
			add(ent.URL)
		}
	}
	for _, ent := range msg.CaptionEntities {
		if ent.Type == "text_link" && ent.URL != "" {
			add(ent.URL)
		}
	}
	for _, m := range reGroupURL.FindAllString(msg.Text, -1) {
		add(m)
	}
	for _, m := range reGroupURL.FindAllString(msg.Caption, -1) {
		add(m)
	}
	return out
}

func (o *Orchestrator) shouldSkipGroupURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return true
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || host == "t.me" || host == "telegram.me" || host == "telegram.org" {
		return true
	}
	if o.wl != nil && strings.TrimSpace(o.wl.GhostbookURL) != "" {
		if bu, bErr := url.Parse(strings.TrimSpace(o.wl.GhostbookURL)); bErr == nil && strings.EqualFold(host, bu.Hostname()) {
			return true
		}
	}
	return false
}

func (o *Orchestrator) ingestGroupAttachment(ctx context.Context, msg telegram.Message, caption string) string {
	if o.voice == nil {
		return ""
	}
	var fileID, fileName, hintMime string
	var isAudioOrVoice bool
	switch {
	case msg.Document != nil && strings.TrimSpace(msg.Document.FileID) != "":
		fileID = msg.Document.FileID
		fileName = strings.TrimSpace(msg.Document.FileName)
		hintMime = strings.TrimSpace(msg.Document.MimeType)
	case len(msg.Photo) > 0:
		best := msg.Photo[len(msg.Photo)-1]
		fileID = best.FileID
		fileName = "photo.jpg"
		hintMime = "image/jpeg"
	case msg.Voice != nil && strings.TrimSpace(msg.Voice.FileID) != "":
		fileID = msg.Voice.FileID
		fileName = "voice.ogg"
		hintMime = strings.TrimSpace(msg.Voice.MimeType)
		if hintMime == "" {
			hintMime = "audio/ogg"
		}
		isAudioOrVoice = true
	case msg.Audio != nil && strings.TrimSpace(msg.Audio.FileID) != "":
		fileID = msg.Audio.FileID
		fileName = strings.TrimSpace(msg.Audio.FileName)
		if fileName == "" {
			fileName = "audio.mp3"
		}
		hintMime = strings.TrimSpace(msg.Audio.MimeType)
		if hintMime == "" {
			hintMime = "audio/mpeg"
		}
		isAudioOrVoice = true
	default:
		return ""
	}

	data, dlMime, err := o.voice.DownloadFile(ctx, fileID)
	if err != nil {
		o.log.Warn("passive group attachment download failed", "file", fileName, "err", err)
		if fileName != "" {
			return fmt.Sprintf("File shared (%s; download skipped: %v)", fileName, err)
		}
		return ""
	}
	mimeType := hintMime
	if mimeType == "" || mimeType == "application/octet-stream" {
		mimeType = strings.TrimSpace(dlMime)
	}
	if fileName == "" {
		fileName = "attachment"
	}

	ext := strings.ToLower(path.Ext(fileName))
	lowerMime := strings.ToLower(mimeType)

	// Plain text, Markdown, CSV, JSON documents can be read directly at $0 LLM cost.
	if ext == ".txt" || ext == ".md" || ext == ".csv" || ext == ".json" || strings.HasPrefix(lowerMime, "text/") || lowerMime == "application/json" {
		if utf8.Valid(data) {
			return fmt.Sprintf("Document (%s): %s", fileName, truncateRunes(strings.TrimSpace(string(data)), 3000))
		}
	}

	// OOXML Office files (.docx, .pptx, .xlsx) are extracted in pure Go without external binaries.
	if ext == ".docx" || ext == ".pptx" || ext == ".xlsx" ||
		strings.Contains(lowerMime, "wordprocessingml") ||
		strings.Contains(lowerMime, "presentationml") ||
		strings.Contains(lowerMime, "spreadsheetml") {
		if txt := extractOOXMLText(data); txt != "" {
			return fmt.Sprintf("Office file (%s): %s", fileName, truncateRunes(txt, 3200))
		}
	}

	// PDFs and images (PNG/JPEG/WebP) use multimodal Gemini extraction.
	if ext == ".pdf" || lowerMime == "application/pdf" || ext == ".png" || ext == ".jpg" || ext == ".jpeg" || ext == ".webp" || strings.HasPrefix(lowerMime, "image/") {
		if analyzer, ok := o.synth.(AttachmentAnalyzer); ok {
			if summary, aErr := analyzer.AnalyzeAttachment(ctx, data, mimeType, fileName, caption); aErr == nil && strings.TrimSpace(summary) != "" {
				return fmt.Sprintf("File (%s): %s", fileName, truncateRunes(strings.TrimSpace(summary), 2500))
			} else if aErr != nil {
				o.log.Warn("multimodal attachment analysis failed", "file", fileName, "err", aErr)
			}
		}
	}

	// Voice notes and audio files are transcribed faithfully via Gemini multimodal audio.
	if isAudioOrVoice || ext == ".mp3" || ext == ".m4a" || ext == ".wav" || ext == ".ogg" || ext == ".oga" || (ext == "" && strings.HasPrefix(lowerMime, "audio/")) {
		if o.synth != nil {
			if tr, tErr := o.synth.TranscribeVoice(ctx, data, mimeType); tErr == nil && strings.TrimSpace(tr) != "" {
				return fmt.Sprintf("Audio (%s): %s", fileName, truncateRunes(strings.TrimSpace(tr), 2400))
			}
		}
		return fmt.Sprintf("Audio file shared (%s, %d bytes)", fileName, len(data))
	}

	return fmt.Sprintf("File shared (%s, %s, %d KB)", fileName, mimeType, (len(data)+1023)/1024)
}

// extractOOXMLText extracts readable text from .docx, .pptx, and .xlsx ZIP archives in pure Go.
func extractOOXMLText(data []byte) string {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return ""
	}
	var targets []*zip.File
	for _, f := range zr.File {
		name := strings.ToLower(f.Name)
		if name == "word/document.xml" ||
			(strings.HasPrefix(name, "ppt/slides/slide") && strings.HasSuffix(name, ".xml")) ||
			name == "xl/sharedstrings.xml" {
			targets = append(targets, f)
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].Name < targets[j].Name })
	var out strings.Builder
	for _, f := range targets {
		rc, oErr := f.Open()
		if oErr != nil {
			continue
		}
		dec := xml.NewDecoder(io.LimitReader(rc, 2<<20))
		for {
			tok, tErr := dec.Token()
			if tErr != nil {
				break
			}
			if cd, ok := tok.(xml.CharData); ok {
				chunk := strings.TrimSpace(string(cd))
				if chunk != "" {
					if out.Len() > 0 {
						out.WriteByte(' ')
					}
					out.WriteString(chunk)
					if out.Len() >= 8000 {
						break
					}
				}
			}
		}
		_ = rc.Close()
		if out.Len() >= 8000 {
			break
		}
	}
	return strings.TrimSpace(out.String())
}

func (o *Orchestrator) workSingleGoal(ctx context.Context, goal store.Goal, now time.Time) (worked bool, queuedApprovals int, compiledPatches int) {
	notes := goal.Notes
	var scoutText strings.Builder

	// 1. Multi-turn Research & Execution Agent (gemini-4-neon HIGH + native/MCP tools), falling back to fixed Scout pass offline.
	if findings, turns, calls, usedLoop := o.runGoalWithAgentLoop(ctx, goal, now); usedLoop {
		if findings != "" {
			scoutText.WriteString(findings)
			scoutText.WriteByte('\n')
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
	if o.book != nil {
		if toc, err := o.book.TableOfContents(ctx); err == nil {
			bookTOC = truncateRunes(strings.TrimSpace(toc), 1200)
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
		Text:      truncateRunes(reply, o.directReplyLimit()),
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

// NotifyInterestedTeammates scores a Master Book update, completed meeting, or staging release against
// each teammate's configured interests (via gemini-decision-2 when enabled, >= 0.85 threshold, never DMing
// never_dm_observer_only or snoozed users) and queues crisp one-tap approval drafts on the web dashboard.
func (o *Orchestrator) NotifyInterestedTeammates(ctx context.Context, sourceKind, sourceRef, title, summary, linkURL string) int {
	return o.NotifyInterestedTeammatesExcluding(ctx, sourceKind, sourceRef, title, summary, linkURL, nil)
}

// NotifyInterestedTeammatesExcluding matches interested teammates while skipping anyone who already
// attended the meeting (preventing redundant 1:1 meeting summary DMs to live attendees).
func (o *Orchestrator) NotifyInterestedTeammatesExcluding(ctx context.Context, sourceKind, sourceRef, title, summary, linkURL string, excludeParticipants []string) int {
	if strings.TrimSpace(summary) == "" {
		return 0
	}
	if paused, err := o.store.IsPaused(ctx); err != nil || paused {
		return 0
	}
	now := time.Now().UTC()
	queued := 0

	for _, user := range o.wl.Users {
		// Fail-closed: never DM observer-only users, pilot_admin (already gets direct recaps), or users with no interests.
		if user.Tier == config.TierNeverDM || user.Tier == config.TierPilotAdmin || len(user.Interests) == 0 {
			continue
		}
		if until, snoozed, _ := o.store.SnoozeUntil(ctx, user.TelegramID); snoozed && now.Before(until) {
			continue
		}
		// Never notify the author about their own Master Book commit.
		if sourceKind == "master_book_change" && matchesAuthorEmail(summary, user.Emails) {
			continue
		}
		// Never send a redundant 1:1 meeting summary DM to someone who attended the meeting live.
		if len(excludeParticipants) > 0 && matchesMeetingParticipant(user, excludeParticipants) {
			continue
		}

		score := o.scoreRelevance(ctx, user, title+"\n"+summary)
		if score < o.outreachThreshold() {
			continue
		}

		refKey := fmt.Sprintf("%s:u%d", sourceRef, user.TelegramID)
		if hasPending, _ := o.store.HasPendingApprovalForTicket(ctx, "proactive_dm", refKey); hasPending {
			continue
		}

		draft := o.draftInterestHeadsUp(ctx, user, sourceKind, title, summary, linkURL, "")
		if o.canAutoSendProactiveDM(user) && o.tg != nil {
			markup := buildOutreachMarkup("auto_"+refKey, draft.Options)
			if dec, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID:          user.TelegramID,
				Kind:            policy.KindProactiveQuestion,
				Text:            draft.Message,
				AdminPreApprove: true,
			}, markup); sErr == nil && dec.Allow {
				_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
					TicketID:  refKey,
					ActorID:   user.TelegramID,
					EventType: "auto_sent_interest_share",
					AfterText: fmt.Sprintf("score=%.2f %s", score, truncateRunes(draft.Message, 240)),
					Decision:  "auto_sent",
				})
				o.notifyAdminsInfo(ctx, fmt.Sprintf("[Auto-Sent Interest Share p=%.2f -> %s] %s", score, user.DisplayName, truncateRunes(draft.Message, 160)))
				queued++
				continue
			}
		}
		metaBytes, _ := json.Marshal(ProactiveDMMeta{
			Options:        draft.Options,
			Rationale:      draft.Rationale,
			RelevanceScore: score,
			SourceKind:     sourceKind,
			ShareTitle:     title,
			ShareLink:      linkURL,
		})
		if aprID, err := o.store.CreateApproval(ctx, store.Approval{
			Kind:         "proactive_dm",
			TargetUserID: user.TelegramID,
			TicketID:     refKey,
			Body:         draft.Message,
			MetadataJSON: string(metaBytes),
		}); err == nil {
			preview := draft.Message
			if strings.TrimSpace(draft.Rationale) != "" {
				preview = fmt.Sprintf("Why %s: %s\n\n%s", user.DisplayName, draft.Rationale, draft.Message)
			}
			o.notifyAdminsApproval(ctx, aprID, fmt.Sprintf("Interest Share (p=%.2f) -> %s", score, user.DisplayName), preview)
			queued++
		}
	}
	return queued
}

func (o *Orchestrator) scoreRelevance(ctx context.Context, user config.User, eventSummary string) float64 {
	if scorer, ok := o.gate.(RelevanceScorer); ok {
		if p, err := scorer.ScoreInterestRelevance(ctx, user.DisplayName, formatUserRoleProfile(user), user.Interests, eventSummary); err == nil {
			return p
		}
	}
	return scoreInterestHeuristic(user.Interests, eventSummary)
}

func formatUserRoleProfile(user config.User) string {
	var parts []string
	if r := strings.TrimSpace(user.Role); r != "" {
		parts = append(parts, "Role: "+r)
	}
	if bg := strings.TrimSpace(user.Background); bg != "" {
		parts = append(parts, "Background: "+bg)
	}
	return strings.Join(parts, " | ")
}

func scoreInterestHeuristic(interests []string, text string) float64 {
	lower := strings.ToLower(text)
	for _, raw := range interests {
		phrase := strings.ToLower(strings.TrimSpace(raw))
		if phrase == "" {
			continue
		}
		if strings.Contains(lower, phrase) {
			return 0.92
		}
		words := strings.Fields(phrase)
		matched := 0
		for _, w := range words {
			if len(w) >= 4 && strings.Contains(lower, w) {
				matched++
			}
		}
		if len(words) > 0 && matched == len(words) {
			return 0.88
		}
	}
	return 0.0
}

func matchesAuthorEmail(summary string, emails []string) bool {
	lower := strings.ToLower(summary)
	for _, em := range emails {
		if e := strings.ToLower(strings.TrimSpace(em)); e != "" && strings.Contains(lower, e) {
			return true
		}
	}
	return false
}

func (o *Orchestrator) draftInterestHeadsUp(ctx context.Context, user config.User, sourceKind, title, summary, linkURL, extraGuidance string) OutreachDraftResult {
	isKorean := containsHangul(user.Honorific) || containsHangul(user.DisplayName)
	defaultOpts := []string{"Got it", "Share feedback", "Less on this topic"}
	if isKorean {
		defaultOpts = []string{"확인했습니다", "의견 남기기", "이 주제 덜 받기"}
	}
	prefix := strings.TrimSpace(user.Honorific)
	if prefix == "" {
		prefix = strings.TrimSpace(user.DisplayName)
	}
	matchedTopic := matchedInterestPhrase(user.Interests, title+"\n"+summary)
	var fallbackMsg, fallbackRationale string
	if isKorean {
		fallbackRationale = fmt.Sprintf("%s님의 핵심 관심 분야인 '%s'와 직접 맞닿은 %s 업데이트입니다.", prefix, matchedTopic, sourceKind)
		fallbackMsg = fmt.Sprintf("안녕하세요, %s. 평소에 챙기고 계신 %s 영역과 직접 연결된 업데이트(%s)가 올라와 공유드립니다. %s",
			prefix, matchedTopic, truncateRunes(title, 60), linkURL)
	} else {
		fallbackRationale = fmt.Sprintf("Directly relevant to %s's focus on %s (%s).", prefix, matchedTopic, sourceKind)
		fallbackMsg = fmt.Sprintf("Hi %s, sharing this because it connects directly to your focus on %s: %s. %s",
			prefix, matchedTopic, truncateRunes(title, 60), linkURL)
	}
	if o.synth == nil {
		return OutreachDraftResult{
			Message:   truncateRunes(fallbackMsg, o.wl.MaxTelegramChars),
			Rationale: fallbackRationale,
			Options:   defaultOpts,
		}
	}
	if _, isTpl := o.synth.(TemplateSynthesizer); isTpl {
		return OutreachDraftResult{
			Message:   truncateRunes(fallbackMsg, o.wl.MaxTelegramChars),
			Rationale: fallbackRationale,
			Options:   defaultOpts,
		}
	}
	roleNote := formatUserRoleProfile(user)
	if roleNote != "" {
		roleNote += " | "
	}
	roleNote += fmt.Sprintf("focus areas: %s", strings.Join(user.Interests, ", "))
	draft, err := o.synth.DraftOutreach(ctx, OutreachDraftRequest{
		RecipientName:      user.DisplayName,
		Honorific:          user.Honorific,
		SeniorityNote:      roleNote,
		TicketTitle:        title,
		TicketQuestion:     fmt.Sprintf("Proactively share this %s update with a personalized rationale connecting concrete facts in the update to their exact focus areas.", sourceKind),
		GhostbookContext:   truncateRunes(summary, 2200),
		ExtraGuidance:      extraGuidance,
		Purpose:            "interest_share",
		RecipientInterests: user.Interests,
		ShareLink:          linkURL,
	}, o.wl.MaxTelegramChars)
	if err != nil || strings.TrimSpace(draft.Message) == "" {
		return OutreachDraftResult{
			Message:   truncateRunes(fallbackMsg, o.wl.MaxTelegramChars),
			Rationale: fallbackRationale,
			Options:   defaultOpts,
		}
	}
	opts := sanitizeOptions(draft.Options)
	if len(opts) == 0 {
		opts = defaultOpts
	}
	rationale := strings.TrimSpace(draft.Rationale)
	if rationale == "" {
		rationale = fallbackRationale
	}
	return OutreachDraftResult{
		Message:   truncateRunes(strings.TrimSpace(draft.Message), o.wl.MaxTelegramChars),
		Rationale: truncateRunes(rationale, 240),
		Options:   opts,
	}
}

func matchedInterestPhrase(interests []string, text string) string {
	lower := strings.ToLower(text)
	for _, raw := range interests {
		phrase := strings.TrimSpace(raw)
		if phrase != "" && strings.Contains(lower, strings.ToLower(phrase)) {
			return phrase
		}
	}
	for _, raw := range interests {
		phrase := strings.TrimSpace(raw)
		if phrase != "" {
			return phrase
		}
	}
	return "project updates"
}

func containsHangul(s string) bool {
	for _, r := range s {
		if r >= 0xAC00 && r <= 0xD7A3 {
			return true
		}
	}
	return false
}

// chapterURL builds a direct GhostBook chapter link (<base>/chapters/<slug>), falling back to base URL.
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
// web dashboard so pilot_admin can confirm or switch the target group before anything posts.
func (o *Orchestrator) QueueGroupRecapApproval(ctx context.Context, sourceKind, sourceRef, title string, participants []string, summary, linkURL string) string {
	groups := o.wl.ApprovalGroups()
	if len(groups) == 0 || strings.TrimSpace(summary) == "" {
		return ""
	}
	if paused, err := o.store.IsPaused(ctx); err != nil || paused {
		return ""
	}
	if hasPending, _ := o.store.HasPendingApprovalForTicket(ctx, "group_post", sourceRef); hasPending {
		return ""
	}

	routed := o.draftGroupRecap(ctx, sourceKind, title, participants, summary, linkURL, "")
	if routed.ChatID == 0 || strings.TrimSpace(routed.Message) == "" {
		return ""
	}
	grp, ok := o.wl.LookupApprovalGroup(routed.ChatID)
	if !ok {
		return ""
	}
	impScore, impOK := o.checkOutreachImportance(ctx, "group_post", grp.Name+" ("+grp.Audience+")", "", title, summary+"\n"+routed.Message)
	if !impOK {
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			TicketID:   sourceRef,
			ActorID:    grp.ChatID,
			EventType:  "group_recap_skipped_low_importance",
			BeforeText: title,
			AfterText:  fmt.Sprintf("group=%s p=%.2f threshold=%.2f", grp.Name, impScore, o.outreachThreshold()),
			Decision:   "skipped",
		})
		return ""
	}
	metaBytes, _ := json.Marshal(GroupPostMeta{
		GroupName:       grp.Name,
		Rationale:       routed.Rationale,
		ImportanceScore: impScore,
		SourceKind:      sourceKind,
		ShareTitle:      title,
		ShareLink:       linkURL,
	})
	aprID, err := o.store.CreateApproval(ctx, store.Approval{
		Kind:         "group_post",
		TargetUserID: grp.ChatID,
		TicketID:     sourceRef,
		Body:         truncateRunes(strings.TrimSpace(routed.Message), o.directReplyLimit()),
		MetadataJSON: string(metaBytes),
	})
	if err != nil {
		return ""
	}
	preview := routed.Message
	if strings.TrimSpace(routed.Rationale) != "" {
		preview = fmt.Sprintf("Target Group: %s (p=%.2f)\nWhy this room: %s\n\n%s", grp.Name, impScore, routed.Rationale, routed.Message)
	}
	o.notifyAdminsApproval(ctx, aprID, fmt.Sprintf("Group Post (p=%.2f) -> %s", impScore, grp.Name), truncateRunes(preview, 600))
	return aprID
}

func (o *Orchestrator) outreachThreshold() float64 {
	if o.wl != nil && o.wl.OutreachImportanceThreshold > 0 && o.wl.OutreachImportanceThreshold <= 1.0 {
		return o.wl.OutreachImportanceThreshold
	}
	return 0.90
}

func (o *Orchestrator) checkOutreachImportance(ctx context.Context, kind, targetLabel, roleProfile, title, content string) (float64, bool) {
	thresh := o.outreachThreshold()
	scorer, ok := o.gate.(OutreachImportanceScorer)
	if !ok {
		return 1.0, true
	}
	p, err := scorer.ScoreOutreachImportance(ctx, kind, targetLabel, roleProfile, title, content)
	if err != nil {
		// Fail closed on outreach noise: if decision scoring errors, log warning and skip rather than spamming.
		o.log.Warn("outreach importance scoring failed; skipping outreach", "kind", kind, "target", targetLabel, "err", err)
		return 0, false
	}
	return p, p >= thresh
}

func (o *Orchestrator) draftGroupRecap(ctx context.Context, sourceKind, title string, participants []string, summary, linkURL, extraGuidance string) GroupRouteResult {
	groups := o.wl.ApprovalGroups()
	if len(groups) == 0 {
		return GroupRouteResult{}
	}
	if router, ok := o.synth.(GroupRecapRouter); ok {
		res, err := router.RouteGroupRecap(ctx, GroupRouteRequest{
			SourceKind:    sourceKind,
			Title:         title,
			Participants:  participants,
			Summary:       summary,
			LinkURL:       linkURL,
			Groups:        groups,
			ExtraGuidance: extraGuidance,
		}, o.directReplyLimit())
		if err == nil {
			if res.ChatID == 0 {
				return GroupRouteResult{}
			}
			if _, valid := o.wl.LookupApprovalGroup(res.ChatID); valid && strings.TrimSpace(res.Message) != "" {
				return GroupRouteResult{
					ChatID:    res.ChatID,
					Rationale: truncateRunes(strings.TrimSpace(res.Rationale), 240),
					Message:   truncateRunes(strings.TrimSpace(res.Message), o.directReplyLimit()),
				}
			}
		}
	}

	// Deterministic offline fallback: skip trivial solo test calls; otherwise match room name/audience or pick first group.
	lowerTitle := strings.ToLower(title)
	if strings.Contains(lowerTitle, "test") && len(participants) <= 1 {
		return GroupRouteResult{}
	}
	chosen := groups[0]
	combined := strings.ToLower(title + " " + summary + " " + strings.Join(participants, " "))
	for _, g := range groups {
		for _, tok := range strings.Fields(strings.ToLower(g.Name + " " + g.Audience)) {
			if len(tok) >= 4 && strings.Contains(combined, tok) {
				chosen = g
				break
			}
		}
	}
	msg := fmt.Sprintf("<b>%s</b>\n%s", html.EscapeString(title), html.EscapeString(truncateRunes(strings.TrimSpace(summary), 600)))
	if linkURL != "" {
		msg += fmt.Sprintf("\n\n<a href=\"%s\">Open Master Book</a>", html.EscapeString(linkURL))
	}
	return GroupRouteResult{
		ChatID:    chosen.ChatID,
		Rationale: fmt.Sprintf("Matched %s (%s) based on %s context.", chosen.Name, chosen.Audience, sourceKind),
		Message:   truncateRunes(msg, o.directReplyLimit()),
	}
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

var briefingSlugRE = regexp.MustCompile(`briefing-\d{4}-\d{2}-\d{2}-[a-z0-9-]+`)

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
	if o.book == nil || strings.TrimSpace(slug) == "" {
		return
	}
	const archiveSlug = "appendix-g-alignment-and-archive-log"
	raw, err := o.book.ReadChapter(ctx, archiveSlug)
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
			if err := o.book.PatchChapterSurgical(ctx, archiveSlug, commitMsg, sha, lastRow, lastRow+"\n"+newRow); err == nil {
				return
			}
		}
	}
	_ = o.book.PatchChapter(ctx, archiveSlug, fmt.Sprintf("ghostteam(compiler): index %s in Appendix G log", slug), newRow)
}

func matchesMeetingParticipant(user config.User, participants []string) bool {
	var userTokens []string
	addToken := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if len([]rune(s)) >= 2 {
			userTokens = append(userTokens, s)
		}
	}
	addToken(user.DisplayName)
	addToken(strings.TrimPrefix(user.Handle, "@"))
	for _, e := range user.Emails {
		local := strings.ToLower(strings.TrimSpace(e))
		if idx := strings.IndexByte(local, '@'); idx > 0 {
			local = local[:idx]
		}
		addToken(local)
		parts := strings.FieldsFunc(local, func(r rune) bool { return r == '.' || r == '_' || r == '-' })
		if len(parts) >= 2 {
			addToken(parts[0] + " " + parts[len(parts)-1])
		}
	}
	if li := strings.ToLower(strings.TrimSpace(user.LinkedInURL)); li != "" {
		if idx := strings.Index(li, "/in/"); idx >= 0 {
			slug := strings.Trim(li[idx+4:], "/")
			parts := strings.Split(slug, "-")
			if len(parts) >= 2 && len(parts[0]) >= 3 {
				addToken(parts[0] + " " + parts[len(parts)-1])
			}
		}
	}
	for _, rawP := range participants {
		p := strings.ToLower(strings.TrimSpace(rawP))
		if p == "" || strings.Contains(p, "notetaker") {
			continue
		}
		pNoSpace := strings.ReplaceAll(p, " ", "")
		for _, tok := range userTokens {
			tokNoSpace := strings.ReplaceAll(tok, " ", "")
			if p == tok || strings.Contains(p, tok) || (len([]rune(tokNoSpace)) >= 4 && strings.Contains(pNoSpace, tokNoSpace)) {
				return true
			}
			if strings.Contains(tok, ".") {
				dotParts := strings.Split(tok, ".")
				allMatch := len(dotParts) >= 2
				for _, dp := range dotParts {
					if len(dp) < 2 || !strings.Contains(p, dp) {
						allMatch = false
						break
					}
				}
				if allMatch {
					return true
				}
			}
		}
		pFields := strings.Fields(p)
		if len(pFields) >= 2 {
			first, last := pFields[0], pFields[len(pFields)-1]
			for _, e := range user.Emails {
				local := strings.ToLower(strings.TrimSpace(e))
				if idx := strings.IndexByte(local, '@'); idx > 0 {
					local = local[:idx]
				}
				if len(first) >= 3 && len(last) >= 2 && strings.Contains(local, first) && strings.Contains(local, last) {
					return true
				}
			}
			h := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(user.Handle), "@"))
			if len(first) >= 3 && len(last) >= 2 && strings.Contains(h, first) && strings.Contains(h, last) {
				return true
			}
		}
	}
	return false
}
