package vertex

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

// to separate mature Master Book chapter updates from private or early working-memory notes.
type Compiler struct {
	client     *Client
	authorName string
	invariants []config.DomainInvariant
}

// NewCompiler constructs a Gemini 4 Neon HIGH-thinking Knowledge Compiler.
func NewCompiler(client *Client) *Compiler {
	return &Compiler{client: client}
}

// SetAuthorName sets the display name used in newly drafted briefing metadata headers.
func (c *Compiler) SetAuthorName(name string) {
	c.authorName = strings.TrimSpace(name)
}

// SetInvariants configures organization-specific domain invariants for strategic alignment reviews.
func (c *Compiler) SetInvariants(invariants []config.DomainInvariant) {
	c.invariants = append([]config.DomainInvariant(nil), invariants...)
}

var (
	_ orchestrator.EditorialWriter     = (*Compiler)(nil)
	_ orchestrator.SurgicalPatchWriter = (*Compiler)(nil)
)

// CompileKnowledge analyzes raw meeting transcripts, chats, or Scout dossiers at HIGH thinking
// and emits a structured editorial plan: standalone Appendix G briefings, surgical thematic chapter patches,
// private working-memory notes, newly resolved tickets, and promoted sub-agent goals.
func (c *Compiler) CompileKnowledge(ctx context.Context, req orchestrator.CompileKnowledgeRequest) (orchestrator.CompilationResult, error) {
	if c.client == nil {
		return orchestrator.CompilationResult{}, ErrNotConfigured
	}
	if strings.TrimSpace(req.RawContent) == "" {
		return orchestrator.CompilationResult{}, nil
	}
	sysPrompt := "You are the Knowledge Compiler and Master Book Guardian for an internal AI agent team. " +
		"Analyze the provided full meeting transcript, chat log, research dossier, or Master Book human commit diff against STYLE_GUIDE, the Master Book table of contents, and open /board gaps. " +
		"Responsibilities: " +
		"1) Standalone Meeting Briefings (new_chapters): For any substantive project discovery call, strategy sync, or partner review that belongs in the Master Book (skip solo tests or strictly confidential internal HR/HQ demos), propose ONE dedicated briefing chapter under parent_slug='appendix-g-alignment-and-archive-log' with slug 'briefing-YYYY-MM-DD-<short-topic>' and concise title 'Briefing: Mon DD <Topic>'. Put a brief structured outline in content (Pass 2 will expand it to full STYLE_GUIDE native Markdown). " +
		"2) Thematic Chapter Patches (book_patches): Maintain Master Book neatness by folding new verified facts cleanly INTO existing tables and narrative rather than stacking repetitive call addenda at the bottom. Enforce single-owner canonical distillation: place detailed affiliate, partner, or vendor specifications in ONE canonical chapter or appendix to stay under the 2,500-word soft ceiling, and in secondary chapters emit only a concise cross-link instead of copying the same table or breakdown across multiple pages. If the TOC includes a dedicated platform or agent-adoption appendix (such as an adoption or rollout appendix), route cross-team tooling, context-layer, or AI-agent rollout updates strictly into that adoption appendix instead of core business chapters. Emit surgical book_patches ONLY for verified factual additions, cross-chapter consistency syncs, or answering open /board gaps. When a standalone briefing chapter is also created, keep thematic book_patches concise and cross-link the briefing. Tag risk='low' for routine factual notes/dates; risk='high' for architectural, regulatory, or commercial updates. " +
		"3) Cross-Briefing Continuity: Compare the new source against the provided latest Appendix G briefing. Explicitly connect follow-ups or surface meaningful strategic tensions in opinion_conflicts. " +
		"4) Strictly follow STYLE_GUIDE prose standards: Strunk & White active voice, 12-20 word sentences, Markdown tables over nested bullets, zero inline parentheses, zero em dashes, zero scare quotes, zero backticks around prose/numbers/names, and NEVER expose internal ticket or task IDs (such as T1-005 or OPEN-...) in Master Book prose or tables. " +
		"5) Keep immature, trivial, or strictly confidential internal organizational items OUT of new_chapters and book_patches; store them in private_notes. Exception for valuable out-of-scope or third-party confidential reference benchmarks (such as future-phase partner decks): keep confidential client figures and personal names strictly in private_notes, and emit ONE concise, sanitized Reference Stub row or 2-sentence placeholder in the appropriate backlog chapter stating what the benchmark covers, why full detail is intentionally withheld for now, and noting that the AI agent holds the sanitized breakdown in working memory and can expand it on request. " +
		"6) Opinion Conflicts (opinion_conflicts): If this source reveals a meaningful strategic, product, or GTM disagreement between two teammates or against an existing Master Book stance or the latest briefing (even when neither violates hard compliance invariants), emit an opinion_conflicts entry with both positions, exact sources, stakeholder names, a neutral recommended synthesis, and a short clarifying question instead of silently overwriting either side. " +
		"7) If the input definitively answers any open /board ticket ID, list that exact ticket ID in resolved_tickets. " +
		"8) Promote ONLY concrete, high-leverage next tasks into promoted_tasks assigned to 'scout', 'builder', 'compiler', or 'coordinator'. " +
		"9) Knowledge Graph Ontology (ontology_updates): Whenever you propose substantive new_chapters or book_patches that introduce canonical people, organizations, systems, projects, or directed relationships, optionally emit ontology_updates with lowercase entity_types, relation_types, entities (id, type, name, aliases, summary, primary_chapter_slug), and relations (from, type, to, source_slug, note). Every newly added entity MUST include at least one grounded semantic entity-to-entity relation linking it to an existing or co-extracted entity in src/ONTOLOGY.json using defined relation types such as owns, leads, regulates, competes_with, partners_with, uses, or depends_on (chapter-only links do not satisfy this rule); never emit standalone orphan entities with zero entity-to-entity relations. Canonical entity names and aliases must never contain middots (·) or em dashes (—). " +
		"Respond ONLY with JSON matching: " +
		"{\"new_chapters\":[{\"slug\":\"briefing-2026-12-16-topic\",\"title\":\"Briefing: Dec 16 Topic\",\"parent_slug\":\"appendix-g-alignment-and-archive-log\",\"part_title\":\"\",\"risk\":\"low|high\",\"citation\":\"string\",\"summary\":\"string\",\"content\":\"string\",\"ticket_id\":\"\"}]," +
		"\"book_patches\":[{\"chapter\":\"slug\",\"risk\":\"low|high\",\"citation\":\"string\",\"old_text\":\"\",\"new_text\":\"string\",\"summary\":\"string\",\"ticket_id\":\"\"}]," +
		"\"private_notes\":[{\"sensitivity\":\"private_only|working_draft|candidate_for_book\",\"chapter_hint\":\"\",\"content\":\"string\"}]," +
		"\"opinion_conflicts\":[{\"topic\":\"string\",\"chapter\":\"slug\",\"position_a\":\"string\",\"source_a\":\"string\",\"user_a\":\"name\",\"position_b\":\"string\",\"source_b\":\"string\",\"user_b\":\"name\",\"synthesis\":\"string\",\"ask_question\":\"string\"}]," +
		"\"resolved_tickets\":[\"T1-001\"]," +
		"\"promoted_tasks\":[{\"role\":\"scout|builder|compiler|coordinator\",\"title\":\"string\",\"description\":\"string\",\"priority\":30}]," +
		"\"new_goals\":[]," +
		"\"ontology_updates\":{\"entity_types\":[\"person\",\"organization\"],\"relation_types\":[\"works_at\"],\"entities\":[{\"id\":\"alice-smith\",\"type\":\"person\",\"name\":\"Alice Smith\",\"aliases\":[\"Alice\"],\"summary\":\"string\",\"primary_chapter_slug\":\"slug\"}],\"relations\":[{\"from\":\"alice-smith\",\"type\":\"works_at\",\"to\":\"acme\",\"source_slug\":\"slug\",\"note\":\"\"}]}}. If nothing actionable exists, return empty arrays."

	var b strings.Builder
	fmt.Fprintf(&b, "Source: %s (%s)\n", strings.TrimSpace(req.SourceKind), strings.TrimSpace(req.SourceRef))
	if strings.TrimSpace(req.Title) != "" {
		fmt.Fprintf(&b, "Title: %s\n", strings.TrimSpace(req.Title))
	}
	if strings.TrimSpace(req.EventDate) != "" {
		fmt.Fprintf(&b, "Exact event date (MUST use this exact date in briefing slug and prose; never guess a different date): %s\n", strings.TrimSpace(req.EventDate))
	}
	if len(req.Participants) > 0 {
		fmt.Fprintf(&b, "Meeting participants: %s\n", strings.Join(req.Participants, ", "))
	}
	if strings.TrimSpace(req.StyleGuide) != "" {
		fmt.Fprintf(&b, "\nMaster Book STYLE_GUIDE (obey strictly):\n%s\n", truncateRunes(strings.TrimSpace(req.StyleGuide), 5000))
	}
	if strings.TrimSpace(req.BookTOC) != "" {
		fmt.Fprintf(&b, "\nMaster Book Table of Contents:\n%s\n", req.BookTOC)
	}
	if strings.TrimSpace(req.RecentBriefing) != "" {
		fmt.Fprintf(&b, "\nMost Recent Appendix G Briefing (reconcile continuity and surface strategic tensions):\n%s\n", truncateRunes(strings.TrimSpace(req.RecentBriefing), 4500))
	}
	if strings.TrimSpace(req.RelatedBookContext) != "" {
		fmt.Fprintf(&b, "\nRelated Master Book Context (use exact name spellings and avoid duplicating existing sections):\n%s\n", truncateRunes(strings.TrimSpace(req.RelatedBookContext), 7000))
	}
	if strings.TrimSpace(req.TicketsSummary) != "" {
		fmt.Fprintf(&b, "\nOpen /board gap tickets:\n%s\n", req.TicketsSummary)
	}
	if strings.TrimSpace(req.ExistingDrafts) != "" {
		fmt.Fprintf(&b, "\nExisting private working-memory notes:\n%s\n", req.ExistingDrafts)
	}
	fmt.Fprintf(&b, "\nRaw content:\n%s", truncateRunes(strings.TrimSpace(req.RawContent), 120000))

	raw, err := c.client.GenerateWithThinking(ctx, c.client.cfg.NeonModel, "HIGH", sysPrompt, b.String(), "", nil, true)
	if err != nil {
		return orchestrator.CompilationResult{}, err
	}
	var res orchestrator.CompilationResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		return orchestrator.CompilationResult{}, fmt.Errorf("vertex compiler parse: %w", err)
	}
	return res, nil
}

// DraftChapterMarkdown executes Pass 2 of the editorial Compiler in pure native Markdown (never JSON-escaped)
// at HIGH thinking level, obeying STYLE_GUIDE and grounded in the full transcript plus live target chapter.
func (c *Compiler) DraftChapterMarkdown(ctx context.Context, req orchestrator.EditorialDraftRequest) (string, error) {
	if c.client == nil {
		return "", ErrNotConfigured
	}
	authorLabel := strings.TrimSpace(c.authorName)
	if authorLabel == "" {
		authorLabel = "GhostTeam"
	}
	var sysPrompt string
	if req.Mode == "new_chapter" {
		sysPrompt = "You are writing a complete, publication-grade Master Book briefing chapter in pure Markdown. " +
			"Strictly obey the provided Master Book STYLE_GUIDE and Strunk & White prose standards: " +
			"active voice, crisp 12-20 word sentences, plain builder English, no consultant fluff, " +
			"Markdown tables for multi-attribute comparisons, numbers, portfolio splits, criteria, and action items, " +
			"bold lead-ins for bullets and first-column table labels only, " +
			"ZERO inline parentheses (...), ZERO em dashes (—), ZERO scare quotes, ZERO inline backticks around prose, numbers, percentages, currencies, dates, or names, and ZERO body horizontal rules (---). " +
			"Escape literal dollar signs in prose and tables as \\$ (for example \\$2M, \\$0.01) so KaTeX math rendering never triggers. " +
			"Structure cleanly with: # Title, ONE single-line metadata header directly under the title (format: 'Weekday, Month DD, YYYY · Participants: Name 1, Name 2 · Author: " + authorLabel + "'; NEVER use a Call Overview metadata table), ## 1. Executive Summary, structured analytical sections with Markdown tables, outbound relative Markdown links (/chapters/<slug>) to relevant Master Book chapters from the TOC, explicit connection to the most recent briefing where relevant, and a closing section containing a Markdown Action Items table with columns | Action Item | Owner | Timing & Scope |. " +
			"Ground EVERY number, name, and claim strictly in the provided source transcript, anchoring relative timing phrases (such as 'this year' or Korean '연내') to explicit calendar years or quarters, and NEVER expose internal ticket or task IDs (such as T1-005 or OPEN-...) in prose or tables. Output ONLY the finished Markdown with no code fence wrapper."
	} else {
		sysPrompt = "You are writing a concise, publication-grade Markdown section to append cleanly to an existing Master Book chapter. " +
			"Read the existing chapter excerpt carefully so your heading level, tone, numbering, established proper-noun casing, and cross-links match seamlessly without duplicating existing content. " +
			"Anchor any relative timing phrases (such as 'this year' or Korean '연내') to explicit calendar years or quarters, and NEVER expose internal ticket or task IDs (such as T1-005 or OPEN-...) in prose or tables. " +
			"Strictly obey the provided Master Book STYLE_GUIDE and Strunk & White prose standards: " +
			"active voice, crisp 12-20 word sentences, Markdown tables over nested bullet walls, " +
			"bold lead-ins for bullets and first-column table labels only, " +
			"ZERO inline parentheses (...), ZERO em dashes (—), ZERO scare quotes, ZERO inline backticks around prose/numbers/names, and ZERO body horizontal rules (---). " +
			"Escape literal dollar signs in prose and tables as \\$ (for example \\$2M, \\$0.01) so KaTeX math rendering never triggers. " +
			"Start with a clear descriptive ## or ### section heading (used as the deep-link anchor), include any provided related briefing link cleanly, cite the source once in plain prose (no duplicate Source: footer), and output ONLY the Markdown section with no code fence wrapper."
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Target chapter slug: %s\nTitle: %s\n", strings.TrimSpace(req.Slug), strings.TrimSpace(req.Title))
	if strings.TrimSpace(req.EventDate) != "" {
		fmt.Fprintf(&b, "Exact event date (MUST match this date): %s\n", strings.TrimSpace(req.EventDate))
	}
	if len(req.Participants) > 0 {
		fmt.Fprintf(&b, "Meeting participants: %s\n", strings.Join(req.Participants, ", "))
	}
	if strings.TrimSpace(req.Summary) != "" {
		fmt.Fprintf(&b, "Editorial intent: %s\n", strings.TrimSpace(req.Summary))
	}
	if strings.TrimSpace(req.Citation) != "" {
		fmt.Fprintf(&b, "Citation: %s\n", strings.TrimSpace(req.Citation))
	}
	if len(req.RelatedLinks) > 0 {
		fmt.Fprintf(&b, "Related Master Book URLs to cross-link: %s\n", strings.Join(req.RelatedLinks, ", "))
	}
	if strings.TrimSpace(req.StyleGuide) != "" {
		fmt.Fprintf(&b, "\nMaster Book STYLE_GUIDE (obey every rule strictly):\n%s\n", truncateRunes(strings.TrimSpace(req.StyleGuide), 6000))
	}
	if strings.TrimSpace(req.BookTOC) != "" {
		fmt.Fprintf(&b, "\nMaster Book Table of Contents (use valid /chapters/<slug> links):\n%s\n", truncateRunes(strings.TrimSpace(req.BookTOC), 6000))
	}
	if strings.TrimSpace(req.RecentBriefing) != "" {
		fmt.Fprintf(&b, "\nMost Recent Appendix G Briefing (connect relevant strategic threads):\n%s\n", truncateRunes(strings.TrimSpace(req.RecentBriefing), 3500))
	}
	if strings.TrimSpace(req.ExistingChapter) != "" {
		fmt.Fprintf(&b, "\nExisting target chapter excerpt (match style and avoid duplication):\n%s\n", truncateRunes(strings.TrimSpace(req.ExistingChapter), 9000))
	}
	if strings.TrimSpace(req.DraftSeed) != "" {
		fmt.Fprintf(&b, "\nPass-1 structured outline / seed:\n%s\n", truncateRunes(strings.TrimSpace(req.DraftSeed), 4000))
	}
	if strings.TrimSpace(req.RevisionFeedback) != "" {
		fmt.Fprintf(&b, "\nMANDATORY BLIND AUDITOR REVISION FEEDBACK (address every item cleanly without inventing facts):\n%s\n", truncateRunes(strings.TrimSpace(req.RevisionFeedback), 3000))
	}
	fmt.Fprintf(&b, "\nFull verified source material:\n%s", truncateRunes(strings.TrimSpace(req.RawContent), 120000))

	out, err := c.client.GenerateWithThinking(ctx, c.client.cfg.NeonModel, "HIGH", sysPrompt, b.String(), "", nil, false)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(stripCodeFence(out)), nil
}

// DraftSurgicalPatch integrates newly verified facts directly into an existing Master Book chapter's live
// tables or narrative via an exact verbatim old_text -> new_text replacement (only falling back to empty old_text
// append when no existing section or table can absorb the update cleanly).
func (c *Compiler) DraftSurgicalPatch(ctx context.Context, req orchestrator.EditorialDraftRequest) (orchestrator.SurgicalPatchResult, error) {
	if c.client == nil {
		return orchestrator.SurgicalPatchResult{}, ErrNotConfigured
	}
	sysPrompt := "You are a senior technical editor integrating newly verified field evidence into an existing Master Book chapter. " +
		"PREFER surgical in-place integration over stacking a new subsection at the bottom: locate the exact existing table, bullet list, or narrative paragraph in ExistingChapter where the new evidence belongs, copy that verbatim contiguous block into old_text, and write the cleanly updated block (preserving existing verified facts while adding the new signal and relative /chapters/... cross-link) in new_text. " +
		"Only leave old_text empty (appending a concise new ### section) if no existing section in the chapter fits the update. " +
		"REFERENCE STUB SAFETY: When the editorial intent is a Reference Stub or placeholder for an out-of-scope or third-party confidential benchmark, NEVER copy confidential third-party client financials, personal advisor names, or private PII from the raw source into new_text; keep new_text to a concise sanitized stub explaining what the benchmark covers, why full detail is withheld for now, and noting that the AI agent holds the breakdown in working memory and can expand it on request. " +
		"ENTITY CASING & DATE ANCHORING: Preserve exact established proper-noun spelling and capitalization already used in ExistingChapter unless the source explicitly announces a rename. Always anchor relative timing phrases (such as 'this year' or Korean '연내') to an explicit calendar year or quarter supported by the source. NEVER expose internal ticket or task IDs (such as T1-005 or OPEN-...) in Master Book prose or tables. " +
		"Strictly obey STYLE_GUIDE: Strunk & White active voice, 12-20 word sentences, bold lead-ins only, zero inline parentheses, zero em dashes, zero scare quotes, zero inline backticks around prose/numbers/names, escape literal dollar signs as \\$ (e.g. \\$2M), and no duplicate Source: footer. " +
		"Respond ONLY with JSON: {\"old_text\":\"verbatim excerpt from ExistingChapter or empty string\",\"new_text\":\"updated Markdown replacement\"}."

	var b strings.Builder
	fmt.Fprintf(&b, "Target chapter slug: %s\nSource title: %s\n", strings.TrimSpace(req.Slug), strings.TrimSpace(req.Title))
	if strings.TrimSpace(req.EventDate) != "" {
		fmt.Fprintf(&b, "Exact event date: %s\n", strings.TrimSpace(req.EventDate))
	}
	if strings.TrimSpace(req.Summary) != "" {
		fmt.Fprintf(&b, "Editorial intent: %s\n", strings.TrimSpace(req.Summary))
	}
	if len(req.RelatedLinks) > 0 {
		fmt.Fprintf(&b, "Related Master Book URLs to cross-link: %s\n", strings.Join(req.RelatedLinks, ", "))
	}
	if strings.TrimSpace(req.StyleGuide) != "" {
		fmt.Fprintf(&b, "\nSTYLE_GUIDE:\n%s\n", truncateRunes(strings.TrimSpace(req.StyleGuide), 4500))
	}
	if strings.TrimSpace(req.ExistingChapter) != "" {
		fmt.Fprintf(&b, "\nExistingChapter (copy old_text verbatim from here when editing in place):\n%s\n", truncateRunes(strings.TrimSpace(req.ExistingChapter), 36000))
	}
	if strings.TrimSpace(req.DraftSeed) != "" {
		fmt.Fprintf(&b, "\nPass-1 proposed update:\n%s\n", truncateRunes(strings.TrimSpace(req.DraftSeed), 3000))
	}
	if strings.TrimSpace(req.RevisionFeedback) != "" {
		fmt.Fprintf(&b, "\nMANDATORY BLIND AUDITOR REVISION FEEDBACK (address every item cleanly without inventing facts):\n%s\n", truncateRunes(strings.TrimSpace(req.RevisionFeedback), 3000))
	}
	fmt.Fprintf(&b, "\nVerified source material:\n%s", truncateRunes(strings.TrimSpace(req.RawContent), 80000))

	raw, err := c.client.GenerateWithThinking(ctx, c.client.cfg.NeonModel, "HIGH", sysPrompt, b.String(), "", nil, true)
	if err != nil {
		return orchestrator.SurgicalPatchResult{}, err
	}
	var parsed orchestrator.SurgicalPatchResult
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return orchestrator.SurgicalPatchResult{}, fmt.Errorf("vertex surgical patch parse: %w", err)
	}
	parsed.OldText = strings.TrimSpace(parsed.OldText)
	parsed.NewText = strings.TrimSpace(stripCodeFence(parsed.NewText))
	return parsed, nil
}
