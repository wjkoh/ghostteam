package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

const (
	memoryHygieneLastRunKey      = "memory_hygiene_last_run_at"
	memoryHygieneSignalFPKey     = "memory_hygiene_signal_fp"
	memoryHygieneCooldownPrefix  = "memory_hygiene_cooldown:"
	memoryHygieneTicketID        = "memory_hygiene"
	memoryHygieneDefaultInterval = 7 * 24 * time.Hour
	memoryHygieneDefaultMinAge   = 7 * 24 * time.Hour
	memoryHygieneCooldownWindow  = 14 * 24 * time.Hour
	memoryHygieneMaxCandidates   = 40
	memoryHygieneMaxBookFindings = 20
	llmOpMemoryHygiene           = "agent_turn:memory_hygiene"
)

// MemoryHygieneResult summarizes one execution of the change-triggered Memory-Hygiene pass.
type MemoryHygieneResult struct {
	SkippedIdle    bool
	CandidatesSeen int
	FlaggedCount   int
	QueuedApproval bool
	ApprovalID     string
	BookHealthRaw  string
}

// MemoryPruneFinding captures one red-team finding recommending expiration of a working-memory note.
type MemoryPruneFinding struct {
	NoteID   string `json:"note_id"`
	Category string `json:"category"` // "superseded" | "contradicted" | "duplicate"
	Chapter  string `json:"chapter,omitempty"`
	Reason   string `json:"reason"`
}

// MemoryPruneMeta is persisted in Approval.MetadataJSON for bundled memory_prune cards.
type MemoryPruneMeta struct {
	NoteIDs           []string             `json:"note_ids"`
	Findings          []MemoryPruneFinding `json:"findings"`
	BookHealthSummary string               `json:"book_health_summary,omitempty"`
}

func (o *Orchestrator) memoryHygieneCadence() time.Duration {
	if o != nil && o.memoryHygieneInterval > 0 {
		return o.memoryHygieneInterval
	}
	return memoryHygieneDefaultInterval
}

func (o *Orchestrator) memoryHygieneNoteMinAge() time.Duration {
	if o != nil && o.memoryHygieneMinAge >= 0 && o.memoryHygieneMinAgeSet {
		return o.memoryHygieneMinAge
	}
	return memoryHygieneDefaultMinAge
}

// RunMemoryHygienePass runs a bounded weekly, strictly change-triggered red-team audit of
// team-visible working-memory notes against current Master Book chapters and GhostBook's
// read-only audit_book_health output. It exits immediately with $0.00 LLM spend when paused,
// within the cadence window, or when the deterministic signal fingerprint is unchanged.
// Flagged notes are never auto-deleted; they are queued as one bundled memory_prune card
// in the Approval Inbox.
func (o *Orchestrator) RunMemoryHygienePass(ctx context.Context, now time.Time) (MemoryHygieneResult, error) {
	var res MemoryHygieneResult
	if o == nil || o.store == nil {
		res.SkippedIdle = true
		return res, nil
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return res, err
	} else if paused {
		return res, policy.ErrSystemPaused
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	// 1. Bounded weekly cadence gate (zero LLM spend inside window).
	interval := o.memoryHygieneCadence()
	if rawLast, ok, err := o.store.GetRuntimeValue(ctx, memoryHygieneLastRunKey); err == nil && ok && strings.TrimSpace(rawLast) != "" {
		if lastRun, pErr := time.Parse(time.RFC3339, strings.TrimSpace(rawLast)); pErr == nil {
			if now.Sub(lastRun) < interval {
				res.SkippedIdle = true
				return res, nil
			}
		}
	}

	// 2. Fetch ONLY team-visible working_draft and candidate_for_book notes older than minAge.
	rawCandidates, err := o.store.ListTeamMemoryCandidatesForHygiene(ctx, o.memoryHygieneNoteMinAge(), memoryHygieneMaxCandidates)
	if err != nil {
		return res, err
	}

	// Filter out private_only (defense in depth) and notes currently in 14-day rejection cooldown.
	eligible := make([]store.PrivateNote, 0, len(rawCandidates))
	eligibleByID := make(map[string]store.PrivateNote, len(rawCandidates))
	for _, n := range rawCandidates {
		if n.Sensitivity != "working_draft" && n.Sensitivity != "candidate_for_book" {
			continue
		}
		if o.isMemoryNoteInCooldown(ctx, n.ID, now) {
			continue
		}
		eligible = append(eligible, n)
		eligibleByID[n.ID] = n
	}
	res.CandidatesSeen = len(eligible)

	// 3. Invoke GhostBook read-only audit_book_health via the read-only Scout client where configured.
	var bookHealth string
	if book := o.bookForScout(); book != nil {
		if auditor, ok := book.(ghostbook.BookHealthAuditor); ok {
			if hOut, hErr := auditor.AuditBookHealth(ctx, memoryHygieneMaxBookFindings); hErr == nil {
				bookHealth = strings.TrimSpace(hOut)
			} else {
				o.log.Warn("memory hygiene audit_book_health failed; continuing with notes only", "err", hErr)
			}
		}
	}
	res.BookHealthRaw = bookHealth

	// 4. Zero eligible notes => zero LLM spend.
	if len(eligible) == 0 {
		_ = o.store.SetRuntimeValue(ctx, memoryHygieneLastRunKey, now.UTC().Format(time.RFC3339))
		res.SkippedIdle = true
		return res, nil
	}

	// 5. Deterministic fingerprint gate over eligible note IDs/updated_at + AuditBookHealth output.
	fp := computeMemoryHygieneFingerprint(eligible, bookHealth)
	if prevFP, ok, err := o.store.GetRuntimeValue(ctx, memoryHygieneSignalFPKey); err == nil && ok && prevFP == fp {
		_ = o.store.SetRuntimeValue(ctx, memoryHygieneLastRunKey, now.UTC().Format(time.RFC3339))
		res.SkippedIdle = true
		return res, nil
	}

	if o.agentLoop == nil {
		res.SkippedIdle = true
		return res, nil
	}

	// 6. Gather read-only Master Book TOC for red-team grounding.
	var bookTOC string
	if book := o.bookForScout(); book != nil {
		if toc, tErr := book.TableOfContents(ctx); tErr == nil {
			bookTOC = truncateRunes(strings.TrimSpace(toc), 3000)
		}
	}

	// 7. Run blind red-team prompt flagging strictly superseded, contradicted, or duplicate notes.
	systemPrompt := "You are a blind Memory-Hygiene Red-Team Auditor for a team knowledge base.\n" +
		"Your job is to inspect aged team-visible working-memory notes against the current Master Book and Book Health findings, " +
		"and flag ONLY notes that are strictly:\n" +
		"- `superseded`: already incorporated into or replaced by a newer Master Book chapter or decision.\n" +
		"- `contradicted`: directly contradicted by the current Master Book.\n" +
		"- `duplicate`: redundant duplicate of another working-memory note in the list.\n\n" +
		"Be conservative. When in doubt, do NOT flag a note. Never invent note IDs.\n" +
		"Return STRICT JSON ONLY with this exact schema:\n" +
		`{"flagged":[{"note_id":"note_xxx","category":"superseded|contradicted|duplicate","chapter":"optional-slug","reason":"concise evidence-backed reason"}]}` + "\n" +
		`If no notes should be pruned, return {"flagged":[]}.`

	var userPrompt strings.Builder
	userPrompt.WriteString("## Eligible Team Working-Memory Notes\n")
	for _, n := range eligible {
		fmt.Fprintf(&userPrompt, "- ID: %s | Sensitivity: %s | Updated: %s | ChapterHint: %s | Source: %s\n  Content: %s\n",
			n.ID,
			n.Sensitivity,
			n.UpdatedAt.UTC().Format(time.RFC3339),
			strings.TrimSpace(n.ChapterHint),
			strings.TrimSpace(n.SourceKind),
			truncateRunes(strings.TrimSpace(n.Content), 400),
		)
	}
	if bookTOC != "" {
		userPrompt.WriteString("\n## Current Master Book Table of Contents\n")
		userPrompt.WriteString(bookTOC)
		userPrompt.WriteString("\n")
	}
	if bookHealth != "" {
		userPrompt.WriteString("\n## GhostBook audit_book_health Findings\n")
		userPrompt.WriteString(truncateRunes(bookHealth, 2500))
		userPrompt.WriteString("\n")
	}

	tools := o.buildReadOnlyBookTools()
	loopRes, err := o.agentLoop.RunAgentLoop(ctx, AgentLoopRequest{
		Operation:     llmOpMemoryHygiene,
		ThinkingLevel: "MEDIUM",
		SystemPrompt:  systemPrompt,
		UserPrompt:    userPrompt.String(),
		MaxTurns:      6,
		Tools:         tools,
		Execute:       o.executeReadOnlyBookTool,
	})
	if err != nil {
		return res, err
	}

	// Persist fingerprint and last-run timestamp after a successful audit pass.
	_ = o.store.SetRuntimeValue(ctx, memoryHygieneSignalFPKey, fp)
	_ = o.store.SetRuntimeValue(ctx, memoryHygieneLastRunKey, now.UTC().Format(time.RFC3339))

	findings := parseMemoryHygieneFindings(loopRes.Text, eligibleByID)
	res.FlaggedCount = len(findings)
	if len(findings) == 0 {
		return res, nil
	}

	// Avoid queueing duplicate pending memory_prune cards.
	if hasPending, _ := o.store.HasPendingApprovalForTicket(ctx, "memory_prune", memoryHygieneTicketID); hasPending {
		return res, nil
	}

	noteIDs := make([]string, 0, len(findings))
	var body strings.Builder
	fmt.Fprintf(&body, "Memory-Hygiene Red-Team Auditor flagged %d stale/duplicate/contradicted working-memory note(s) for expiration:\n\n", len(findings))
	for _, f := range findings {
		noteIDs = append(noteIDs, f.NoteID)
		note := eligibleByID[f.NoteID]
		chap := strings.TrimSpace(f.Chapter)
		if chap == "" {
			chap = strings.TrimSpace(note.ChapterHint)
		}
		if chap != "" {
			fmt.Fprintf(&body, "- [%s] %s (%s): %s\n  Snippet: %s\n", f.Category, f.NoteID, chap, f.Reason, truncateRunes(strings.TrimSpace(note.Content), 140))
		} else {
			fmt.Fprintf(&body, "- [%s] %s: %s\n  Snippet: %s\n", f.Category, f.NoteID, f.Reason, truncateRunes(strings.TrimSpace(note.Content), 140))
		}
	}
	if bookHealth != "" {
		fmt.Fprintf(&body, "\nBook Health Summary: %s\n", truncateRunes(bookHealth, 400))
	}

	meta := MemoryPruneMeta{
		NoteIDs:           noteIDs,
		Findings:          findings,
		BookHealthSummary: truncateRunes(bookHealth, 400),
	}
	metaBytes, _ := json.Marshal(meta)

	var targetAdminID int64
	if o.wl != nil {
		if admins := o.wl.AdminUsers(); len(admins) > 0 {
			targetAdminID = admins[0].TelegramID
		}
	}

	aprID, err := o.store.CreateApproval(ctx, store.Approval{
		Kind:         "memory_prune",
		TargetUserID: targetAdminID,
		TicketID:     memoryHygieneTicketID,
		Body:         strings.TrimSpace(body.String()),
		MetadataJSON: string(metaBytes),
	})
	if err != nil {
		return res, err
	}
	res.QueuedApproval = true
	res.ApprovalID = aprID
	if o.wl != nil && o.tg != nil {
		o.notifyAdminsApproval(ctx, aprID, "Memory-Hygiene Prune Proposal", truncateRunes(strings.TrimSpace(body.String()), 360))
	}
	return res, nil
}

func (o *Orchestrator) completeMemoryPruneApproval(ctx context.Context, apr store.Approval, status string, actorID int64) error {
	var meta MemoryPruneMeta
	if err := json.Unmarshal([]byte(apr.MetadataJSON), &meta); err != nil {
		return fmt.Errorf("parse memory_prune metadata: %w", err)
	}
	if status == "approved" {
		expiredCount, err := o.store.ExpirePrivateNotes(ctx, meta.NoteIDs)
		if err != nil {
			return err
		}
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			TicketID:   apr.TicketID,
			ActorID:    actorID,
			EventType:  "memory_pruned",
			BeforeText: strings.Join(meta.NoteIDs, ","),
			AfterText:  fmt.Sprintf("expired %d note(s)", expiredCount),
			Decision:   "approved",
		})
		return nil
	}

	// Rejected: record a 14-day cooldown per note ID so rejected notes are not re-proposed immediately.
	expiry := time.Now().UTC().Add(memoryHygieneCooldownWindow).Format(time.RFC3339)
	for _, id := range meta.NoteIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		_ = o.store.SetRuntimeValue(ctx, memoryHygieneCooldownPrefix+id, expiry)
	}
	return nil
}

func (o *Orchestrator) isMemoryNoteInCooldown(ctx context.Context, noteID string, now time.Time) bool {
	raw, ok, err := o.store.GetRuntimeValue(ctx, memoryHygieneCooldownPrefix+strings.TrimSpace(noteID))
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return false
	}
	expiry, err := time.Parse(time.RFC3339, strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return now.Before(expiry)
}

func computeMemoryHygieneFingerprint(notes []store.PrivateNote, bookHealth string) string {
	parts := make([]string, 0, len(notes))
	for _, n := range notes {
		parts = append(parts, n.ID+"|"+n.UpdatedAt.UTC().Format(time.RFC3339))
	}
	sort.Strings(parts)
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte("\n"))
	}
	h.Write([]byte("BOOK_HEALTH:\n"))
	h.Write([]byte(strings.TrimSpace(bookHealth)))
	return hex.EncodeToString(h.Sum(nil))
}

func parseMemoryHygieneFindings(raw string, eligible map[string]store.PrivateNote) []MemoryPruneFinding {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil
	}
	if start := strings.Index(text, "{"); start >= 0 {
		if end := strings.LastIndex(text, "}"); end > start {
			text = text[start : end+1]
		}
	}
	var parsed struct {
		Flagged []MemoryPruneFinding `json:"flagged"`
	}
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		return nil
	}
	seen := make(map[string]struct{}, len(parsed.Flagged))
	out := make([]MemoryPruneFinding, 0, len(parsed.Flagged))
	for _, f := range parsed.Flagged {
		id := strings.TrimSpace(f.NoteID)
		if id == "" {
			continue
		}
		if _, ok := eligible[id]; !ok {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		cat := strings.ToLower(strings.TrimSpace(f.Category))
		switch cat {
		case "superseded", "contradicted", "duplicate":
		default:
			continue
		}
		reason := strings.TrimSpace(f.Reason)
		if reason == "" {
			reason = "flagged by memory-hygiene auditor"
		}
		seen[id] = struct{}{}
		out = append(out, MemoryPruneFinding{
			NoteID:   id,
			Category: cat,
			Chapter:  strings.TrimSpace(f.Chapter),
			Reason:   reason,
		})
	}
	return out
}

func (o *Orchestrator) buildReadOnlyBookTools() []AgentToolSpec {
	if o.bookForScout() == nil {
		return nil
	}
	return []AgentToolSpec{
		{
			Name:        "search_book",
			Description: "Search the Master Book for chapters or passages relevant to a working-memory note.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "Search query"},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "read_chapter",
			Description: "Read a specific Master Book chapter by slug to verify whether a note is superseded or contradicted.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"slug": map[string]any{"type": "string", "description": "Chapter slug"},
				},
				"required": []string{"slug"},
			},
		},
	}
}

func (o *Orchestrator) executeReadOnlyBookTool(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	book := o.bookForScout()
	if book == nil {
		return map[string]any{"error": "ghostbook not configured"}, nil
	}
	switch strings.TrimSpace(name) {
	case "search_book":
		q, _ := args["query"].(string)
		res, err := book.Search(ctx, strings.TrimSpace(q))
		if err != nil {
			return map[string]any{"error": err.Error()}, nil
		}
		return map[string]any{"result": truncateRunes(res, 2500)}, nil
	case "read_chapter":
		slug, _ := args["slug"].(string)
		res, err := book.ReadChapter(ctx, strings.TrimSpace(slug))
		if err != nil {
			return map[string]any{"error": err.Error()}, nil
		}
		return map[string]any{"result": truncateRunes(res, 3500)}, nil
	default:
		return map[string]any{"error": fmt.Sprintf("read-only memory hygiene auditor cannot call tool %q", name)}, nil
	}
}
