package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/persona"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
	"github.com/wjkoh/ghostteam/internal/telemetry"
)

type fakeAttachmentAnalyzer struct {
	TemplateSynthesizer
	extracted string
}

func (f *fakeAttachmentAnalyzer) AnalyzeAttachment(_ context.Context, _ []byte, _, _, _ string) (string, error) {
	return f.extracted, nil
}

type fakePDFDownloader struct {
	data []byte
	mime string
}

func (f *fakePDFDownloader) DownloadFile(_ context.Context, _ string) ([]byte, string, error) {
	return f.data, f.mime, nil
}

// TestCornerCaseUnresolvableConflictDedupAndNeutralRecordOpen verifies that an unresolvable
// strategic conflict from a silent group halts cleanly without overwriting the Master Book,
// deduplicates repeat mentions, and lets admin document both views neutrally as an open question.
func TestCornerCaseUnresolvableConflictDedupAndNeutralRecordOpen(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.AutoPatchMasterBook = true
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "conflict_corner.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	book := &fakeBookClient{patches: map[string]string{"02-thesis": "# Chapter 2\nUHNW institutional focus."}}
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	comp := &fakeCompiler{
		res: CompilationResult{
			OpinionConflicts: []OpinionConflictProposal{
				{
					Topic:       "AI Family Office Scope: Institutional UHNW vs Mass-Client Convergence",
					Chapter:     "02-thesis",
					PositionA:   "Converge mass-affluent AM, GA, and life coaching.",
					SourceA:     "Silent TF Group Executive Feedback",
					UserA:       "Alice Smith",
					PositionB:   "Stay strictly scoped to institutional UHNW MFOs under non-advisory rails.",
					SourceB:     "Master Book Chapter 2",
					UserB:       "Bob Jones",
					Synthesis:   "Keep Phase 1 focused on UHNW while tracking mass-client bridge separately.",
					AskQuestion: "Should Phase 1 remain UHNW-only or add a mass-client bridge?",
				},
			},
		},
	}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, GhostBook: book, Compiler: comp})
	ctx := context.Background()

	// Run compiler twice on repeated group chatter raising the exact same strategic tension.
	out1, err := orch.CompileAndApply(ctx, "telegram_group_digest", "chat:-1001000001:1", 10001, "Silent TF Group", "Executive feedback on mass-client scope")
	if err != nil || out1.OpinionConflicts != 1 || out1.AutoPatched != 0 {
		t.Fatalf("first conflict compile unexpected: out=%+v err=%v", out1, err)
	}
	out2, err := orch.CompileAndApply(ctx, "telegram_group_digest", "chat:-1001000001:2", 10001, "Silent TF Group", "Follow-up chatter on same scope tension")
	if err != nil || out2.OpinionConflicts != 0 {
		t.Fatalf("second identical conflict must be deduplicated, got out=%+v err=%v", out2, err)
	}
	// Chapter 2 must NOT be overwritten before human decision.
	if book.patches["02-thesis"] != "# Chapter 2\nUHNW institutional focus." {
		t.Fatalf("Master Book chapter must stay untouched until resolved, got %q", book.patches["02-thesis"])
	}

	pending, err := st.ListApprovals(ctx, "pending", 10)
	if err != nil || len(pending) != 1 || pending[0].Kind != "opinion_reconciliation" {
		t.Fatalf("expected exactly 1 pending opinion_reconciliation, got %+v err=%v", pending, err)
	}

	// Admin documents conflict neutrally as-is (record_open) with zero unilateral pick.
	decided, err := orch.ResolveOpinionReconciliation(ctx, pending[0].ID, "record_open", "", "leave open for leadership sync", 10001)
	if err != nil || decided.Status != "approved" {
		t.Fatalf("record_open failed: decided=%+v err=%v", decided, err)
	}
	if !strings.Contains(book.patches["02-thesis"], "Open Alignment Question:") ||
		!strings.Contains(book.patches["02-thesis"], "Position A, Silent TF Group Executive Feedback") ||
		!strings.Contains(book.patches["02-thesis"], "Position B, Master Book Chapter 2") {
		t.Fatalf("expected both positions preserved neutrally in Chapter 2, got %q", book.patches["02-thesis"])
	}
}

// TestCornerCaseBorderlineConfidentialDeckReferenceStub verifies the Kera Capital pattern:
// an out-of-scope third-party confidential PDF shared in a group chat is parsed into private working memory,
// emits ONLY a sanitized Reference Stub to the backlog chapter with zero leaked client figures, and sends zero group replies.
func TestCornerCaseBorderlineConfidentialDeckReferenceStub(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.AutoPatchMasterBook = true
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -99050, Name: "Core Team", Mode: config.ModeApprovalGatedPost, Audience: "Strategy"},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "borderline_deck.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	book := &fakeBookClient{patches: map[string]string{}}
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	comp := &fakeCompiler{
		res: CompilationResult{
			BookPatches: []ChapterPatchProposal{
				{
					Chapter:  "07-backlog",
					Risk:     "low",
					Summary:  "Add sanitized Reference Stub for external MFO benchmark",
					NewText:  "| **Acme RIA** | Five-pillar US founder MFO model (~\\$1.2B AUM). | Placeholder only; full details held in working memory because source deck contains confidential third-party client figures and sits outside Phase 1 scope. Ask AI agent to expand on request. |",
					Citation: "Core Team group chat",
				},
			},
			PrivateNotes: []PrivateNoteProposal{
				{
					Sensitivity: "working_draft",
					ChapterHint: "07-backlog",
					Content:     "Full 5-pillar Acme RIA breakdown including confidential client balance sheet ($143,000) and advisor@acmeria.example.",
				},
			},
		},
	}
	orch := New(Dependencies{
		Whitelist:       wl,
		Store:           st,
		Policy:          pol,
		Telegram:        tg,
		VoiceDownloader: &fakePDFDownloader{data: []byte("%PDF-1.7 sample"), mime: "application/pdf"},
		GhostBook:       book,
		Synthesizer:     &fakeAttachmentAnalyzer{extracted: "Acme RIA 66-page client proposal ($143,000 net worth, advisor@acmeria.example)."},
		Compiler:        comp,
	})
	ctx := context.Background()

	// Record inbound group message with confidential PDF attachment.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		UpdateID: 1,
		Message: &telegram.Message{
			MessageID: 10,
			Chat:      telegram.Chat{ID: -99050, Type: "group", Title: "Core Team"},
			From:      &telegram.User{ID: 10002, FirstName: "Bob"},
			Caption:   "Sharing this third-party MFO deck as a long-term reference if we ever evolve into our own MFO.",
			Document:  &telegram.Document{FileID: "pdf_1", FileName: "ThirdParty_MFO_Proposal.pdf", MimeType: "application/pdf"},
		},
	}); err != nil {
		t.Fatalf("HandleTelegramUpdate: %v", err)
	}
	// Trivial chatter in silent group should produce zero digests and zero writes.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		UpdateID: 2,
		Message: &telegram.Message{
			MessageID: 11,
			Chat:      telegram.Chat{ID: -1001000001, Type: "group", Title: "Silent Room"},
			From:      &telegram.User{ID: 10002, FirstName: "Bob"},
			Text:      "감사합니다",
		},
	}); err != nil {
		t.Fatalf("HandleTelegramUpdate trivial: %v", err)
	}

	digested, compiled, err := orch.RunPassiveGroupDigestSweep(ctx, time.Now().UTC())
	if err != nil || digested != 1 || compiled != 1 {
		t.Fatalf("expected 1 substantive digest (ignoring trivial ack) and 1 sanitized stub patch, got digested=%d compiled=%d err=%v", digested, compiled, err)
	}
	stub := book.patches["07-backlog"]
	if !strings.Contains(stub, "Placeholder only") || strings.Contains(stub, "143,000") || strings.Contains(stub, "advisor@acmeria.example") {
		t.Fatalf("Reference Stub must be sanitized with zero third-party confidential PII, got %q", stub)
	}
	// Verify zero outbound messages went to ANY group chat (only admin DM notification allowed).
	for _, s := range tg.sent {
		if s.ChatID < 0 {
			t.Fatalf("passive group digest must never reply into group chat %d, sent=%+v", s.ChatID, s)
		}
	}
}

// TestCornerCaseTelemetryToolAccessControlAndRichPayload verifies that get_system_telemetry
// blocks non-admin teammates fail-closed while returning rich latency & pprof stats to pilot_admin.
func TestCornerCaseTelemetryToolAccessControlAndRichPayload(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "tel_acl.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	col := telemetry.NewCollector()
	col.SetPprofAddr("127.0.0.1:6060")
	col.RecordToolCall(telemetry.ToolCallTrace{Tool: "search_book", DurationMS: 22, OK: true})
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: policy.New(wl, st), Telemetry: col})
	ctx := context.Background()

	// Non-admin user blocked fail-closed.
	nonAdminRes, err := orch.executeAgentTool(ctx, true, config.User{TelegramID: 10002, Tier: config.TierProactivePilot}, "get_system_telemetry", nil)
	if err != nil {
		t.Fatalf("executeAgentTool non-admin: %v", err)
	}
	rawNonAdmin, _ := json.Marshal(nonAdminRes)
	if !strings.Contains(string(rawNonAdmin), "restricted to pilot_admin") {
		t.Fatalf("expected non-admin blocked from telemetry, got %s", string(rawNonAdmin))
	}

	// Admin receives full snapshot including pprof_addr and per_tool_stats.
	adminRes, err := orch.executeAgentTool(ctx, true, config.User{TelegramID: 10001, Tier: config.TierPilotAdmin}, "get_system_telemetry", nil)
	if err != nil {
		t.Fatalf("executeAgentTool admin: %v", err)
	}
	rawAdmin, _ := json.Marshal(adminRes)
	if !strings.Contains(string(rawAdmin), "127.0.0.1:6060") || !strings.Contains(string(rawAdmin), `"per_tool_stats"`) {
		t.Fatalf("expected rich telemetry snapshot for admin, got %s", string(rawAdmin))
	}
}

func TestGoalIdleExponentialBackoffAndFreshSignalWakeup(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "backoff.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: policy.New(wl, st)})
	ctx := context.Background()

	if got := orch.goalCooldown(ctx, "g1", false); got != 30*time.Minute {
		t.Fatalf("initial cooldown=%v want 30m", got)
	}
	orch.updateGoalIdleStreak(ctx, "g1", false)
	if got := orch.goalCooldown(ctx, "g1", false); got != 2*time.Hour {
		t.Fatalf("after 1 idle tick cooldown=%v want 2h", got)
	}
	orch.updateGoalIdleStreak(ctx, "g1", false)
	if got := orch.goalCooldown(ctx, "g1", false); got != 6*time.Hour {
		t.Fatalf("after 2 idle ticks cooldown=%v want 6h", got)
	}
	// Fresh Master Book commit or group digest immediately restores 30m cadence.
	if got := orch.goalCooldown(ctx, "g1", true); got != 30*time.Minute {
		t.Fatalf("freshSignals cooldown=%v want 30m", got)
	}
	// Making real progress resets streak to 0 (30m).
	orch.updateGoalIdleStreak(ctx, "g1", true)
	if got := orch.goalCooldown(ctx, "g1", false); got != 30*time.Minute {
		t.Fatalf("after progress cooldown=%v want 30m", got)
	}
}

type mapAttachmentAnalyzer struct {
	TemplateSynthesizer
	byFile map[string]string
}

func (m *mapAttachmentAnalyzer) AnalyzeAttachment(_ context.Context, _ []byte, _, fileName, _ string) (string, error) {
	return m.byFile[fileName], nil
}

type capturingCompiler struct {
	lastRawContent string
	res            CompilationResult
}

func (c *capturingCompiler) CompileKnowledge(_ context.Context, req CompileKnowledgeRequest) (CompilationResult, error) {
	c.lastRawContent = req.RawContent
	return c.res, nil
}

// TestCornerCaseMultiPagePDFNoEarlyTruncationInGroupDigestAndPrivateNotes verifies that when two PDF decks
// (for example a 7-slide strategy deck and a 29-slide technical deck) arrive in one passive group sweep,
// neither ingestGroupAttachment (previously 2500 runes), room batching (12000 runes), nor private_notes
// persistence (4000 runes) truncates late slides from the second deck.
func TestCornerCaseMultiPagePDFNoEarlyTruncationInGroupDigestAndPrivateNotes(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.AutoPatchMasterBook = true
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -99060, Name: "Partner Desk", Mode: config.ModeApprovalGatedPost, Audience: "Strategy"},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "multi_pdf.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	deck1 := "DECK_1_STRATEGY_OVERVIEW " + strings.Repeat("Roadmap pillar detail. ", 180) + "DECK_1_FINAL_SLIDE"
	deck2 := "DECK_2_CONFIDENTIAL_ARCH " + strings.Repeat("Architecture layer detail. ", 310) + "SLIDE_28_TRACK_B_MODULAR_CORE"

	comp := &capturingCompiler{}
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	orch := New(Dependencies{
		Whitelist:       wl,
		Store:           st,
		Policy:          pol,
		Telegram:        tg,
		VoiceDownloader: &fakePDFDownloader{data: []byte("%PDF-1.7 sample"), mime: "application/pdf"},
		GhostBook:       &fakeBookClient{patches: map[string]string{}},
		Synthesizer: &mapAttachmentAnalyzer{
			byFile: map[string]string{
				"deck1_strategy.pdf":  deck1,
				"deck2_technical.pdf": deck2,
			},
		},
		Compiler: comp,
	})
	ctx := context.Background()

	for i, name := range []string{"deck1_strategy.pdf", "deck2_technical.pdf"} {
		if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
			UpdateID: int64(100 + i),
			Message: &telegram.Message{
				MessageID: int64(200 + i),
				Chat:      telegram.Chat{ID: -99060, Type: "group", Title: "Partner Desk"},
				From:      &telegram.User{ID: 10002, FirstName: "Bob"},
				Caption:   "Sharing partner bank deck",
				Document:  &telegram.Document{FileID: "fid_" + name, FileName: name, MimeType: "application/pdf"},
			},
		}); err != nil {
			t.Fatalf("HandleTelegramUpdate %s: %v", name, err)
		}
	}

	digested, _, err := orch.RunPassiveGroupDigestSweep(ctx, time.Now().UTC())
	if err != nil || digested != 1 {
		t.Fatalf("RunPassiveGroupDigestSweep: digested=%d err=%v", digested, err)
	}
	if !strings.Contains(comp.lastRawContent, "DECK_1_FINAL_SLIDE") ||
		!strings.Contains(comp.lastRawContent, "SLIDE_28_TRACK_B_MODULAR_CORE") {
		t.Fatalf("Compiler RawContent dropped late PDF slides: len=%d", len([]rune(comp.lastRawContent)))
	}
	notes, err := st.ListPrivateNotesForUser(ctx, 10001, true, 10)
	if err != nil || len(notes) == 0 {
		t.Fatalf("expected raw digest private note persisted, got notes=%d err=%v", len(notes), err)
	}
	if !strings.Contains(notes[0].Content, "SLIDE_28_TRACK_B_MODULAR_CORE") {
		t.Fatalf("saved private note truncated late PDF slides: len=%d", len([]rune(notes[0].Content)))
	}
}

type revisingSurgicalCompiler struct {
	plan          CompilationResult
	surgicalCalls int
	surgicalReqs  []EditorialDraftRequest
}

func (r *revisingSurgicalCompiler) CompileKnowledge(_ context.Context, _ CompileKnowledgeRequest) (CompilationResult, error) {
	return r.plan, nil
}

func (r *revisingSurgicalCompiler) DraftChapterMarkdown(_ context.Context, _ EditorialDraftRequest) (string, error) {
	return "", nil
}

func (r *revisingSurgicalCompiler) DraftSurgicalPatch(_ context.Context, req EditorialDraftRequest) (SurgicalPatchResult, error) {
	r.surgicalCalls++
	r.surgicalReqs = append(r.surgicalReqs, req)
	pad := strings.Repeat(" Verified roadmap detail covering retail settlement rails and institutional liquidity corridors.", 7)
	if r.surgicalCalls == 1 {
		return SurgicalPatchResult{
			OldText: "Alpha Nex operates the retail hub.",
			NewText: "Regulator plans to announce rules this year. alphaNEX operates the retail hub." + pad,
		}, nil
	}
	return SurgicalPatchResult{
		OldText: "Alpha Nex operates the retail hub.",
		NewText: "Regulator plans to announce bank tokenization rules during the 2027 roadmap cycle. Alpha Nex operates the retail hub." + pad,
	}, nil
}

// TestCornerCaseEditorialGateEnforceFixesAmbiguousTimingAndCasingBeforeWrite verifies that in enforce mode
// the blind editorial gate catches ambiguous relative dates ("this year") and proper-noun casing drift ("alphaNEX")
// on Round 1, triggers a bounded revision pass with both critiques, and writes only the corrected patch on Round 2.
func TestCornerCaseEditorialGateEnforceFixesAmbiguousTimingAndCasingBeforeWrite(t *testing.T) {
	comp := &revisingSurgicalCompiler{
		plan: CompilationResult{
			BookPatches: []ChapterPatchProposal{
				{
					Chapter:  "briefing-2026-12-17-partner",
					Risk:     "low",
					Summary:  "Update Section 5 roadmap and retail hub",
					Citation: "Partner Desk deck",
					NewText:  "Regulator plans to announce rules this year. alphaNEX operates the retail hub.",
				},
			},
		},
	}
	rev := &fakeEditorialReviewer{
		outcomes: []persona.Outcome{
			{
				Decision:        persona.DecisionRequestFix,
				FixInstructions: "- Fact and Confidentiality: Anchor timing explicitly to the 2027 roadmap cycle.\n- Editor and Continuity: Use Alpha Nex consistently.",
				Votes: []persona.Vote{
					{
						PersonaID:      "fact_confidentiality",
						DisplayName:    "Fact and Confidentiality",
						Score:          0.75,
						Verdict:        "request_changes",
						Findings:       "Phrase 'this year' is ambiguous against the 2027 roadmap column.",
						FixSuggestions: "Anchor timing explicitly to the 2027 roadmap cycle.",
					},
					{
						PersonaID:      "editor_continuity",
						DisplayName:    "Editor and Continuity",
						Score:          0.78,
						Verdict:        "request_changes",
						Findings:       "Lowercase alphaNEX conflicts with established Alpha Nex casing.",
						FixSuggestions: "Use Alpha Nex consistently.",
					},
				},
			},
			{
				Decision: persona.DecisionApprove,
				Votes: []persona.Vote{
					{PersonaID: "fact_confidentiality", DisplayName: "Fact and Confidentiality", Score: 0.94, Verdict: "approve"},
					{PersonaID: "editor_continuity", DisplayName: "Editor and Continuity", Score: 0.95, Verdict: "approve"},
				},
			},
		},
	}

	orch, _, book := newEditorialTestHarness(t, "enforce", comp, rev)
	out, err := orch.CompileAndApplyWithMeta(context.Background(), CompileMeta{
		SourceKind:  "telegram_group_digest",
		SourceRef:   "chat:-99060:rowid:1",
		OwnerUserID: 10001,
		Title:       "Partner Desk Deck",
		RawContent:  "Slide 4 under 2027 column: regulator rules scheduled within the year. Slide 6: alphaNEX hub.",
	})
	if err != nil {
		t.Fatalf("CompileAndApplyWithMeta: %v", err)
	}
	if out.AutoPatched != 1 || comp.surgicalCalls != 2 || rev.calls != 2 {
		t.Fatalf("expected 1 auto-patched write after 2 surgical drafts and 2 blind audits, got out=%+v drafts=%d audits=%d", out, comp.surgicalCalls, rev.calls)
	}
	if !strings.Contains(comp.surgicalReqs[1].RevisionFeedback, "2027 roadmap cycle") ||
		!strings.Contains(comp.surgicalReqs[1].RevisionFeedback, "Alpha Nex") {
		t.Fatalf("Round 2 revision feedback must include both blind critiques, got %q", comp.surgicalReqs[1].RevisionFeedback)
	}
	written := book.patchedBody["briefing-2026-12-17-partner"]
	if strings.Contains(written, "this year") || strings.Contains(written, "alphaNEX") ||
		!strings.Contains(written, "2027 roadmap cycle") || !strings.Contains(written, "Alpha Nex") {
		t.Fatalf("Master Book must receive only the revised patch, got %q", written)
	}
}

type failClosedSurgicalBook struct {
	fakeBookClient
	appendCalls       int
	surgicalCalls     int
	failSurgicalError error
}

func (b *failClosedSurgicalBook) ReadChapter(_ context.Context, slug string) (string, error) {
	if md, ok := b.patches[slug]; ok {
		return `{"content_markdown":` + strconv.Quote(md) + `,"revision_sha":"sha_fc_1"}`, nil
	}
	return "", errors.New("not found")
}

func (b *failClosedSurgicalBook) PatchChapter(_ context.Context, slug, msg, content string) error {
	b.appendCalls++
	return b.fakeBookClient.PatchChapter(context.Background(), slug, msg, content)
}

func (b *failClosedSurgicalBook) PatchChapterSurgical(_ context.Context, slug, _, _, oldText, newText string) error {
	b.surgicalCalls++
	if b.failSurgicalError != nil {
		return b.failSurgicalError
	}
	cur := b.patches[slug]
	if !strings.Contains(cur, oldText) {
		return errors.New("old_text not found")
	}
	b.patches[slug] = strings.Replace(cur, oldText, newText, 1)
	return nil
}

func TestSurgicalPatchFailClosedNeverAppendsOnMissOrDuplicate(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.AutoPatchMasterBook = true
	st, err := store.Open(filepath.Join(t.TempDir(), "fc.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}

	// Case 1: Duplicate already-applied typo fix (old_text gone, new_text already present) must skip cleanly without appending to EOF.
	book := &failClosedSurgicalBook{
		fakeBookClient: fakeBookClient{
			patches: map[string]string{
				"briefing-2026-12-17-acme": "# Briefing\n\nBeta handles tokenization cleanly.",
			},
		},
	}
	comp := &fakeCompiler{
		res: CompilationResult{
			BookPatches: []ChapterPatchProposal{
				{
					Chapter:  "briefing-2026-12-17-acme",
					Risk:     "low",
					OldText:  "Bta",
					NewText:  "Beta",
					Summary:  "Fix duplicate spelling typo",
					Citation: "Editorial consistency",
				},
			},
		},
	}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, GhostBook: book, Compiler: comp})
	out, err := orch.CompileAndApply(context.Background(), "goal", "dup_fix", 10001, "Fix typo", "Beta spelling")
	if err != nil {
		t.Fatalf("CompileAndApply duplicate: %v", err)
	}
	if out.AutoPatched != 0 || book.appendCalls != 0 || book.surgicalCalls != 0 {
		t.Fatalf("duplicate surgical patch must skip without append or write, got out=%+v append=%d surgical=%d", out, book.appendCalls, book.surgicalCalls)
	}
	if strings.HasSuffix(book.patches["briefing-2026-12-17-acme"], "\nBeta") {
		t.Fatalf("corrupted EOF detected: %q", book.patches["briefing-2026-12-17-acme"])
	}

	// Case 2: Missing old_text not already applied must fail closed without appending.
	comp.res.BookPatches = []ChapterPatchProposal{
		{
			Chapter:  "briefing-2026-12-17-acme",
			Risk:     "low",
			OldText:  "Nonexistent sentence.",
			NewText:  "Replacement sentence.",
			Summary:  "Update nonexistent block",
			Citation: "Editorial check",
		},
	}
	out2, err := orch.CompileAndApply(context.Background(), "goal", "miss_fix", 10001, "Update", "Update")
	if err != nil {
		t.Fatalf("CompileAndApply miss: %v", err)
	}
	if out2.AutoPatched != 0 || book.appendCalls != 0 {
		t.Fatalf("missing old_text must fail closed without append, got out=%+v append=%d", out2, book.appendCalls)
	}

	// Case 3: Surgical MCP error (e.g. revision conflict) must fail closed without falling back to append.
	book.failSurgicalError = errors.New("revision conflict")
	comp.res.BookPatches = []ChapterPatchProposal{
		{
			Chapter:  "briefing-2026-12-17-acme",
			Risk:     "low",
			OldText:  "Beta handles tokenization cleanly.",
			NewText:  "Beta handles multi-chain tokenization cleanly.",
			Summary:  "Update tokenization note",
			Citation: "Editorial check",
		},
	}
	out3, err := orch.CompileAndApply(context.Background(), "goal", "conflict_fix", 10001, "Update", "Update")
	if err != nil {
		t.Fatalf("CompileAndApply conflict: %v", err)
	}
	if out3.AutoPatched != 0 || book.appendCalls != 0 || book.surgicalCalls != 1 {
		t.Fatalf("surgical error must fail closed without append, got out=%+v append=%d surgical=%d", out3, book.appendCalls, book.surgicalCalls)
	}
}

type capturingLongChapterCompiler struct {
	fakeCompiler
	gotExisting string
}

func (c *capturingLongChapterCompiler) DraftSurgicalPatch(_ context.Context, req EditorialDraftRequest) (SurgicalPatchResult, error) {
	c.gotExisting = req.ExistingChapter
	return SurgicalPatchResult{
		OldText: "Section 4 target: January 2027 launch.",
		NewText: "Section 4 target: Q1 2027 launch.",
	}, nil
}

func TestSurgicalPatchPassesFullChapterUpTo36KRunes(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.AutoPatchMasterBook = true
	st, err := store.Open(filepath.Join(t.TempDir(), "long.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}

	// Build a 24,000-rune chapter where Section 4 starts past the old 18,000-rune cutoff.
	padding := strings.Repeat("Acme platform details and partner schedules fill this canonical appendix. ", 270)
	longChapter := "# Appendix C: Partner Rails\n\n" + padding + "\n\n## 4. Retail Hub\n\nSection 4 target: January 2027 launch."
	if len(longChapter) < 19500 {
		t.Fatalf("expected test chapter > 19500 chars, got %d", len(longChapter))
	}

	book := &failClosedSurgicalBook{
		fakeBookClient: fakeBookClient{
			patches: map[string]string{
				"appendix-c-partner-rails": longChapter,
			},
		},
	}
	comp := &capturingLongChapterCompiler{
		fakeCompiler: fakeCompiler{
			res: CompilationResult{
				BookPatches: []ChapterPatchProposal{
					{
						Chapter:  "appendix-c-partner-rails",
						Risk:     "low",
						Summary:  "Align Section 4 launch date to Q1 2027",
						Citation: "Partner update",
						NewText:  "Section 4 launch moved to Q1 2027.",
					},
				},
			},
		},
	}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, GhostBook: book, Compiler: comp})
	out, err := orch.CompileAndApply(context.Background(), "book_guardian", "commit_1", 10001, "Launch sync", "Launch moved to Q1 2027.")
	if err != nil {
		t.Fatalf("CompileAndApply: %v", err)
	}
	if !strings.Contains(comp.gotExisting, "Section 4 target: January 2027 launch.") {
		t.Fatalf("DraftSurgicalPatch truncated Section 4 beyond 18K runes (got %d chars)", len(comp.gotExisting))
	}
	if out.AutoPatched != 1 || !strings.Contains(book.patches["appendix-c-partner-rails"], "Section 4 target: Q1 2027 launch.") {
		t.Fatalf("expected surgical update inside Section 4, got out=%+v", out)
	}
}

type tocGroundingBook struct {
	fakeBookClient
	tocJSON     string
	searchReply string
}

func (b *tocGroundingBook) TableOfContents(_ context.Context) (string, error) {
	return b.tocJSON, nil
}

func (b *tocGroundingBook) Search(_ context.Context, _ string) (string, error) {
	return b.searchReply, nil
}

type capturingCompileReqCompiler struct {
	gotReq CompileKnowledgeRequest
}

func (c *capturingCompileReqCompiler) CompileKnowledge(_ context.Context, req CompileKnowledgeRequest) (CompilationResult, error) {
	c.gotReq = req
	return CompilationResult{}, nil
}

func TestExtractCompactTOCAndDirectoryGroundingInCompiler(t *testing.T) {
	// Build a realistic 30KB+ get_table_of_contents JSON blob where late appendices sit far past byte 4500.
	type tocEntry struct {
		Slug        string `json:"slug"`
		Title       string `json:"title"`
		PartTitle   string `json:"part_title"`
		LiveURL     string `json:"live_url"`
		Permalink   string `json:"permalink_url"`
		LastUpdated string `json:"last_updated_iso"`
	}
	var chapters []tocEntry
	for i := 1; i <= 35; i++ {
		slug := fmt.Sprintf("%02d-chapter-topic-%02d", i, i)
		chapters = append(chapters, tocEntry{
			Slug:        slug,
			Title:       fmt.Sprintf("Chapter %d: Topic %d", i, i),
			PartTitle:   "Part I: Core",
			LiveURL:     "https://book.example.com/chapters/" + slug + "/" + strings.Repeat("x", 350),
			Permalink:   "https://book.example.com/chapters/" + slug + "/rev/" + strings.Repeat("a", 350),
			LastUpdated: "2026-12-17T00:00:00Z",
		})
	}
	chapters = append(chapters,
		tocEntry{Slug: "appendix-d-team-directory", Title: "Appendix D: Team Directory", PartTitle: "Part V: Reference"},
		tocEntry{Slug: "appendix-m-adoption", Title: "Appendix M: Agent Adoption", PartTitle: "Part V: Reference"},
	)
	summaryMD := "# Summary\n- [Chapter 1: Topic 1](01-chapter-topic-01.md)\n- [Appendix D: Team Directory](appendix-d-team-directory.md)\n- [Appendix M: Agent Adoption](appendix-m-adoption.md)\n"
	rawTOCBytes, err := json.Marshal(map[string]any{
		"chapters":         chapters,
		"summary_markdown": summaryMD,
	})
	if err != nil {
		t.Fatalf("marshal TOC: %v", err)
	}
	rawTOC := string(rawTOCBytes)
	if len(rawTOC) < 25000 {
		t.Fatalf("expected raw TOC JSON > 25000 bytes, got %d", len(rawTOC))
	}

	compact := extractCompactTOC(rawTOC)
	if !strings.Contains(compact, "appendix-m-adoption.md") || len(compact) > 500 {
		t.Fatalf("extractCompactTOC must return compact summary_markdown with late appendices, got len=%d content=%q", len(compact), compact)
	}
	if dirSlug := extractDirectorySlug(rawTOC); dirSlug != "appendix-d-team-directory" {
		t.Fatalf("expected appendix-d-team-directory, got %q", dirSlug)
	}

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "toc_grounding.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}

	book := &tocGroundingBook{
		tocJSON:     rawTOC,
		searchReply: `{"matches":[{"slug":"appendix-c-rails","snippet":"Acme Retail Hub targets Q1 2027 launch"}]}`,
		fakeBookClient: fakeBookClient{
			patches: map[string]string{
				"appendix-d-team-directory": "# Appendix D: Team Directory\n| **Alice Smith** | Alice Smith, Alice | Acme Corp, VP |",
			},
		},
	}
	comp := &capturingCompileReqCompiler{}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, GhostBook: book, Compiler: comp})
	if _, err := orch.CompileAndApply(context.Background(), "meeting_transcript", "mtg-1", 10001, "Acme Retail Hub", "Alice Smith reviewed Q1 2027."); err != nil {
		t.Fatalf("CompileAndApply: %v", err)
	}
	if !strings.Contains(comp.gotReq.BookTOC, "appendix-m-adoption.md") {
		t.Fatalf("CompileKnowledge BookTOC missing late appendix: %q", comp.gotReq.BookTOC)
	}
	if !strings.Contains(comp.gotReq.RelatedBookContext, "Alice Smith") ||
		!strings.Contains(comp.gotReq.RelatedBookContext, "Acme Retail Hub targets Q1 2027 launch") {
		t.Fatalf("CompileKnowledge RelatedBookContext missing directory or search hits: %q", comp.gotReq.RelatedBookContext)
	}
}

type burstWatcherBook struct {
	fakeBookClient
	commits   []ghostbook.CommitSummary
	diffs     map[string]string
	inspected []string
}

func (b *burstWatcherBook) ListRecentChanges(_ context.Context, limit int) ([]ghostbook.CommitSummary, error) {
	if limit > 0 && len(b.commits) > limit {
		return b.commits[:limit], nil
	}
	return b.commits, nil
}

func (b *burstWatcherBook) GetCommitDiff(_ context.Context, commitSHA string) (string, error) {
	b.inspected = append(b.inspected, commitSHA)
	return b.diffs[commitSHA], nil
}

func TestBookGuardianDrainsBurstOfSevenCommitsWithoutSkipping(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "guardian_burst.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}

	// Seed last seen at sha0; 7 new commits arrived (sha7 newest -> sha1 oldest).
	ctx := context.Background()
	if err := st.SetRuntimeValue(ctx, "last_seen_book_sha", "sha0"); err != nil {
		t.Fatalf("SetRuntimeValue: %v", err)
	}
	var commits []ghostbook.CommitSummary
	diffs := make(map[string]string)
	for i := 7; i >= 1; i-- {
		sha := fmt.Sprintf("sha%d", i)
		commits = append(commits, ghostbook.CommitSummary{
			CommitSHA:     sha,
			FullSHA:       sha,
			AuthorName:    "Alice Smith",
			AuthorEmail:   "alice@example.com",
			CommitMessage: fmt.Sprintf("Update section %d", i),
			FilesChanged:  []string{"src/01-overview.md"},
		})
		diffs[sha] = fmt.Sprintf("+Updated metric %d", i)
	}
	commits = append(commits, ghostbook.CommitSummary{CommitSHA: "sha0", FullSHA: "sha0", AuthorName: "Alice Smith", AuthorEmail: "alice@example.com"})

	book := &burstWatcherBook{commits: commits, diffs: diffs}
	comp := &fakeCompiler{}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, GhostBook: book, Compiler: comp})

	// Tick 1: processes oldest 5 (sha1..sha5) and advances cursor to sha5 (not sha7).
	res1, err := orch.RunBookGuardian(ctx)
	if err != nil {
		t.Fatalf("RunBookGuardian tick 1: %v", err)
	}
	if res1.CommitsInspected != 5 {
		t.Fatalf("tick 1 expected 5 commits inspected, got %d", res1.CommitsInspected)
	}
	if got := strings.Join(book.inspected, ","); got != "sha1,sha2,sha3,sha4,sha5" {
		t.Fatalf("tick 1 expected chronological sha1..sha5, got %s", got)
	}
	cursor1, _, _ := st.GetRuntimeValue(ctx, "last_seen_book_sha")
	if cursor1 != "sha5" {
		t.Fatalf("tick 1 cursor expected sha5, got %q", cursor1)
	}

	// Tick 2: drains remaining 2 (sha6, sha7) and advances cursor to sha7.
	res2, err := orch.RunBookGuardian(ctx)
	if err != nil {
		t.Fatalf("RunBookGuardian tick 2: %v", err)
	}
	if res2.CommitsInspected != 2 {
		t.Fatalf("tick 2 expected 2 commits inspected, got %d", res2.CommitsInspected)
	}
	if got := strings.Join(book.inspected, ","); got != "sha1,sha2,sha3,sha4,sha5,sha6,sha7" {
		t.Fatalf("tick 2 expected all 7 commits in order, got %s", got)
	}
	cursor2, _, _ := st.GetRuntimeValue(ctx, "last_seen_book_sha")
	if cursor2 != "sha7" {
		t.Fatalf("tick 2 cursor expected sha7, got %q", cursor2)
	}

	// Tick 3: idle with 0 commits inspected.
	res3, err := orch.RunBookGuardian(ctx)
	if err != nil || res3.CommitsInspected != 0 {
		t.Fatalf("tick 3 expected 0 commits, got %+v err=%v", res3, err)
	}
}

type countingAgentLoop struct {
	calls        int
	lastMaxTurns int
}

func (c *countingAgentLoop) RunAgentLoop(_ context.Context, req AgentLoopRequest) (AgentLoopResult, error) {
	c.calls++
	c.lastMaxTurns = req.MaxTurns
	return AgentLoopResult{Text: "Verified findings", TurnsUsed: 1}, nil
}

func TestSupervisorDefaultEventDrivenSkipsGoalSpinning(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	if wl.EnableAutonomousGoalLoops {
		t.Fatal("example whitelist must default enable_autonomous_goal_loops to false")
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "event_driven.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	loop := &countingAgentLoop{}

	ctx := context.Background()
	_, _ = st.UpsertGoal(ctx, store.Goal{ID: "goal_promoted_1", Title: "[scout] Audit settlement docs", Status: "active", Priority: 20})
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, AgentLoop: loop})

	res, err := orch.RunSupervisorTick(ctx, time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("RunSupervisorTick: %v", err)
	}
	if res.GoalsWorked != 0 || loop.calls != 0 {
		t.Fatalf("default event-driven mode must skip goal loops, got res=%+v loopCalls=%d", res, loop.calls)
	}
}

func TestOptInGoalLoopAutoCompletesSinglePassSkipsBuilderAndEnforcesBudget(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.EnableAutonomousGoalLoops = true
	st, err := store.Open(filepath.Join(t.TempDir(), "optin_goal.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	loop := &countingAgentLoop{}
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)

	_, _ = st.UpsertGoal(ctx, store.Goal{ID: "goal_b1", Title: "[builder] Refactor worker", Status: "active", Priority: 10})
	_, _ = st.UpsertGoal(ctx, store.Goal{ID: "goal_s1", Title: "[scout] Check MAS filing", Status: "active", Priority: 20})
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, AgentLoop: loop})

	res, err := orch.RunSupervisorTick(ctx, now)
	if err != nil {
		t.Fatalf("RunSupervisorTick: %v", err)
	}
	if res.GoalsWorked != 1 || loop.calls != 1 || loop.lastMaxTurns != 3 {
		t.Fatalf("expected 1 scout goal worked with maxTurns=3 (builder skipped), got res=%+v calls=%d maxTurns=%d", res, loop.calls, loop.lastMaxTurns)
	}
	goals, _ := st.ListGoals(ctx, "")
	for _, g := range goals {
		if g.ID == "goal_s1" && g.Status != "completed" {
			t.Fatalf("expected non-ticket scout goal auto-completed after single pass, got %s", g.Status)
		}
		if g.ID == "goal_b1" && g.Status != "active" {
			t.Fatalf("expected skipped builder goal untouched, got %s", g.Status)
		}
	}

	// Recording >= $100.00 daily agent_turn spend halts further background loops.
	_ = st.RecordLLMUsage(ctx, now, "agent_turn", "gemini-4-neon", 80_000_000, 1_000_000, 0, true)
	_, _ = st.UpsertGoal(ctx, store.Goal{ID: "goal_s2", Title: "[scout] Another research task", Status: "active", Priority: 15})
	res2, err := orch.RunSupervisorTick(ctx, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("RunSupervisorTick over cap: %v", err)
	}
	if res2.GoalsWorked != 0 || loop.calls != 1 {
		t.Fatalf("expected $100.00 daily cap to halt further agent_turn loops, got res=%+v calls=%d", res2, loop.calls)
	}
}

func TestCompilerDeduplicatesPromotedGoals(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "dedup_goals.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	comp := &fakeCompiler{
		res: CompilationResult{
			PromotedTasks: []PromotedTask{
				{Role: "scout", Title: "Verify Acme Onboarding Flow!", Priority: 30},
			},
		},
	}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, Compiler: comp})
	ctx := context.Background()

	out1, err := orch.CompileAndApply(ctx, "meeting", "m1", 10001, "Sync 1", "Summary 1")
	if err != nil || out1.NewGoals != 1 {
		t.Fatalf("first compile expected 1 new goal, got %+v err=%v", out1, err)
	}
	// Second compile with slightly different role/punctuation must deduplicate.
	comp.res.PromotedTasks = []PromotedTask{
		{Role: "builder", Title: "verify acme onboarding flow", Priority: 20},
	}
	out2, err := orch.CompileAndApply(ctx, "meeting", "m2", 10001, "Sync 2", "Summary 2")
	if err != nil || out2.NewGoals != 0 {
		t.Fatalf("second compile expected 0 duplicate goals, got %+v err=%v", out2, err)
	}
	goals, _ := st.ListGoals(ctx, "")
	if len(goals) != 1 {
		t.Fatalf("expected exactly 1 deduplicated goal row, got %d", len(goals))
	}
}

func TestAutoMeetingDebriefGroupAndParticipantEmails(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.AutoSendMeetingDebriefEmails = true
	wl.ApprovalGatedGroups = []config.GroupChat{
		{
			ChatID:                -99021,
			Name:                  "Acme Working Group",
			Mode:                  config.ModeApprovalGatedPost,
			Audience:              "Core team debriefs for Alice Smith and Bob Jones",
			AutoPostMeetingRecaps: true,
		},
	}
	// Give Bob two email aliases to verify user-level deduplication.
	for i := range wl.Users {
		if wl.Users[i].TelegramID == 10002 {
			wl.Users[i].Emails = []string{"bob@example.com", "robert.jones@example.com"}
		}
		if wl.Users[i].TelegramID == 10004 {
			wl.Users[i].Emails = []string{"observer@example.com"}
		}
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "debrief_auto.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	mail := &fakeMail{pol: pol}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, Email: mail})
	ctx := context.Background()

	_ = st.UpsertMeeting(ctx, store.Meeting{
		UID:            "mtg_uid_1",
		Summary:        "Acme Committee Bi-Weekly",
		OrganizerEmail: "alice@example.com",
		Attendees: []string{
			"alice@example.com",
			"bob@example.com",
			"robert.jones@example.com",
			"observer@example.com",
			"guest@external.org",
			"desk@example.com",
		},
		Status: "scheduled",
		BotID:  "bot_committee_1",
	})
	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:        "bot_committee_1",
		MeetingUID:   "mtg_uid_1",
		Title:        "Acme Committee Bi-Weekly",
		Participants: []string{"Alice Smith", "Bob Jones", "Carol Lee"},
		Summary:      "<b>Acme Committee Bi-Weekly</b>\n• Confirmed April 1 MVP launch.",
		Transcript:   "Alice: MVP launches April 1.",
		Visibility:   "attendees_only",
	})

	grpRes, sentCount, err := orch.DeliverMeetingDebrief(ctx, "bot_committee_1", []string{"https://book.example.com/chapters/briefing-1"}, false)
	if err != nil {
		t.Fatalf("DeliverMeetingDebrief: %v", err)
	}
	if !strings.HasPrefix(grpRes, "auto:") {
		t.Fatalf("expected auto-posted group recap result, got %q", grpRes)
	}
	if sentCount != 2 {
		t.Fatalf("expected exactly 2 whitelisted internal emails (Alice + deduplicated Bob; observer blocked, guest drafted, bot skipped), got %d sent=%+v", sentCount, mail.sent)
	}
	// Verify Telegram group received direct post without pending group_post approval.
	groupSent := 0
	for _, m := range tg.sent {
		if m.ChatID == -99021 {
			groupSent++
		}
	}
	if groupSent != 1 {
		t.Fatalf("expected 1 auto-posted Telegram group message to -99021, got %d", groupSent)
	}
	// Verify guest@external.org was NOT emailed directly (DraftOnly).
	for _, em := range mail.sent {
		if em.To == "guest@external.org" || em.To == "observer@example.com" || em.To == "desk@example.com" {
			t.Fatalf("unexpected direct email to %q", em.To)
		}
		if strings.Contains(em.Body, "<b>") {
			t.Fatalf("expected HTML tags stripped from debrief email body, got %q", em.Body)
		}
		if !strings.Contains(em.Body, "https://book.example.com/chapters/briefing-1") {
			t.Fatalf("expected Master Book link in debrief email body, got %q", em.Body)
		}
	}

	// Second invocation must be idempotent (zero duplicate group posts or duplicate emails).
	grpRes2, sentCount2, err := orch.DeliverMeetingDebrief(ctx, "bot_committee_1", []string{"https://book.example.com/chapters/briefing-1"}, false)
	if err != nil || grpRes2 != "" || sentCount2 != 0 {
		t.Fatalf("expected idempotent retry with 0 new sends, got grp=%q emails=%d err=%v", grpRes2, sentCount2, err)
	}

	// 1:1 meeting with an unlisted allowlisted-domain colleague sends debrief emails to both participants
	// WITHOUT auto-posting to a team Telegram group.
	_ = st.UpsertMeeting(ctx, store.Meeting{
		UID:            "mtg_1on1_1",
		Summary:        "Alex <> Alice 1:1",
		OrganizerEmail: "alice@example.com",
		Attendees:      []string{"alice@example.com", "alex@example.com", "desk@example.com"},
		Status:         "scheduled",
		BotID:          "bot_1on1_1",
	})
	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:        "bot_1on1_1",
		MeetingUID:   "mtg_1on1_1",
		Title:        "Alex <> Alice 1:1",
		Participants: []string{"Alice Smith", "Alex Lee"},
		Summary:      "<b>1:1 Sync</b>\n• Aligned on adoption pilot.",
		Transcript:   "Alice and Alex aligned.",
		Visibility:   "attendees_only",
	})
	grp1on1, emails1on1, err := orch.DeliverMeetingDebrief(ctx, "bot_1on1_1", []string{"https://book.example.com/chapters/appendix-m"}, true)
	if err != nil || grp1on1 != "" || emails1on1 != 2 {
		t.Fatalf("expected 1:1 email-only debrief sent to 2 internal participants with no group post, got grp=%q emails=%d err=%v", grp1on1, emails1on1, err)
	}

	// Personal uploader_only meeting must fail closed with zero group posts and zero emails.
	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:          "bot_private_1",
		Title:          "Personal Sync",
		Summary:        "Private notes",
		AttendeeEmails: []string{"alice@example.com"},
		Visibility:     "uploader_only",
	})
	if _, _, err := orch.DeliverMeetingDebrief(ctx, "bot_private_1", nil, false); err == nil {
		t.Fatal("expected uploader_only meeting debrief broadcast to fail closed")
	}
}

func TestMeetingDebriefEmailsStripBareHomepageAndLinkRelatedSectionsOnly(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.GhostbookURL = "https://book.example.com"
	wl.AutoSendMeetingDebriefEmails = true
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// 1. Unit-test bare homepage stripping across Korean, English, legacy, and mixed link blocks.
	koWithBare := "<b>회의 요약</b>\n• 핵심 결정 완료.\n\n<b>Master Book 업데이트</b>\n<blockquote>• <a href=\"https://book.example.com\">Master Book 바로가기</a></blockquote>"
	strippedKo := stripBareMasterBookHomepageSection(stripTelegramHTMLForEmail(koWithBare), wl.GhostbookURL)
	if strings.Contains(strippedKo, "Master Book 업데이트") || strings.Contains(strippedKo, "https://book.example.com") {
		t.Fatalf("expected bare Korean homepage block stripped, got %q", strippedKo)
	}

	mixed := "Summary body.\n\nMaster Book Updates\n• Open Master Book: https://book.example.com/\n• Appendix M: https://book.example.com/chapters/appendix-m#bench"
	strippedMixed := stripBareMasterBookHomepageSection(mixed, wl.GhostbookURL)
	if !strings.Contains(strippedMixed, "Master Book Updates") || !strings.Contains(strippedMixed, "https://book.example.com/chapters/appendix-m#bench") {
		t.Fatalf("expected specific chapter link preserved, got %q", strippedMixed)
	}
	if strings.Contains(strippedMixed, "Open Master Book") {
		t.Fatalf("expected bare homepage bullet removed from mixed block, got %q", strippedMixed)
	}

	// 2. TemplateSynthesizer.SummarizeMeeting must not append bare homepage link.
	tmplOut, err := (TemplateSynthesizer{BookURL: wl.GhostbookURL}).SummarizeMeeting(context.Background(), MeetingSummaryRequest{
		Title:        "Partner Sync",
		BotID:        "bot_tmpl_1",
		Participants: []string{"Alice Smith"},
		Transcript:   "Alice: Ship next Tuesday.",
		GhostbookURL: wl.GhostbookURL,
	}, 1000)
	if err != nil {
		t.Fatalf("TemplateSynthesizer.SummarizeMeeting: %v", err)
	}
	if strings.Contains(tmplOut, "https://book.example.com") {
		t.Fatalf("expected TemplateSynthesizer.SummarizeMeeting to omit bare homepage link, got %q", tmplOut)
	}

	// 3. End-to-end DeliverMeetingDebrief strips legacy bare homepage block and keeps only related pages/sections.
	st, err := store.Open(filepath.Join(t.TempDir(), "debrief_links.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	mail := &fakeMail{pol: pol}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, Email: mail})
	ctx := context.Background()

	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:          "bot_visit_1",
		Title:          "Partner Office Visit",
		Participants:   []string{"Alice Smith"},
		AttendeeEmails: []string{"alice@example.com"},
		Summary:        koWithBare,
		Transcript:     "Alice: Benchmark reviewed.",
		Visibility:     "attendees_only",
	})

	_, sentCount, err := orch.DeliverMeetingDebrief(ctx, "bot_visit_1", []string{
		"https://book.example.com",
		"https://book.example.com/chapters/appendix-m#benchmark",
	}, true)
	if err != nil || sentCount != 1 {
		t.Fatalf("DeliverMeetingDebrief failed: sent=%d err=%v", sentCount, err)
	}
	gotBody := mail.sent[0].Body
	if strings.Contains(gotBody, "Master Book 업데이트") || strings.Contains(gotBody, "Master Book 바로가기") {
		t.Fatalf("expected bare Master Book footer removed from email body, got %q", gotBody)
	}
	wantLine := "Related Master Book pages and sections: https://book.example.com/chapters/appendix-m#benchmark"
	if !strings.Contains(gotBody, wantLine) {
		t.Fatalf("expected %q in email body, got %q", wantLine, gotBody)
	}
	if strings.Count(gotBody, "https://book.example.com") != 1 {
		t.Fatalf("expected exactly one Master Book URL (the related section link), got %q", gotBody)
	}
}

func TestAutoSendExternalMeetingDebriefEmailsScrubsMasterBookLinks(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.GhostbookURL = "https://book.example.com"
	wl.AutoSendMeetingDebriefEmails = true
	wl.AutoSendExternalMeetingDebriefEmails = true
	wl.Users = append(wl.Users, config.User{
		TelegramID:  10099,
		DisplayName: "External Observer",
		Emails:      []string{"observer@partner.io"},
		Tier:        config.TierNeverDM,
		Timezone:    "UTC",
	})
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "debrief_ext.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	mail := &fakeMail{pol: pol}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, Email: mail})
	ctx := context.Background()

	_ = st.UpsertMeeting(ctx, store.Meeting{
		UID:            "mtg_ext_1",
		Summary:        "Partner Architecture Sync",
		OrganizerEmail: "host@partner.io",
		Attendees: []string{
			"alice@example.com",
			"guest@external.org",
			"observer@partner.io",
			"desk@example.com",
		},
		Status: "scheduled",
		BotID:  "bot_ext_1",
	})
	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:        "bot_ext_1",
		MeetingUID:   "mtg_ext_1",
		Title:        "Partner Architecture Sync",
		Participants: []string{"Alice Smith", "Partner Host", "Guest Engineer"},
		Summary:      "<b>Partner Architecture Sync</b>\n• Agreed on HTTP JSON federation.\n\n<b>Master Book Updates</b>\n• <a href=\"https://book.example.com/chapters/briefing-1\">Briefing 1</a>",
		Transcript:   "Alice and Partner aligned on HTTP JSON federation.",
		Visibility:   "attendees_only",
	})

	_, sentCount, err := orch.DeliverMeetingDebrief(ctx, "bot_ext_1", []string{"https://book.example.com/chapters/briefing-1#federation"}, true)
	if err != nil {
		t.Fatalf("DeliverMeetingDebrief: %v", err)
	}
	if sentCount != 3 {
		t.Fatalf("expected 3 emails (alice@example.com, guest@external.org, host@partner.io; observer and bot skipped), got %d sent=%+v", sentCount, mail.sent)
	}

	byTo := make(map[string]policy.EmailRequest)
	for _, em := range mail.sent {
		byTo[em.To] = em
	}
	if _, ok := byTo["observer@partner.io"]; ok {
		t.Fatal("never_dm_observer_only external user must never be emailed")
	}
	if _, ok := byTo["desk@example.com"]; ok {
		t.Fatal("bot email address must never be emailed")
	}
	aliceMail, ok := byTo["alice@example.com"]
	if !ok {
		t.Fatal("expected internal attendee alice@example.com to receive debrief")
	}
	if !strings.Contains(aliceMail.Body, "https://book.example.com/chapters/briefing-1#federation") {
		t.Fatalf("expected internal attendee email to include Master Book link, got %q", aliceMail.Body)
	}
	for _, extAddr := range []string{"guest@external.org", "host@partner.io"} {
		extMail, ok := byTo[extAddr]
		if !ok {
			t.Fatalf("expected external calendar attendee %q to receive debrief", extAddr)
		}
		if !strings.Contains(extMail.Body, "Agreed on HTTP JSON federation.") {
			t.Fatalf("expected summary content preserved for %q, got %q", extAddr, extMail.Body)
		}
		if strings.Contains(extMail.Body, "book.example.com") || strings.Contains(extMail.Body, "Master Book") {
			t.Fatalf("expected private Master Book links and heading stripped for external recipient %q, got %q", extAddr, extMail.Body)
		}
	}
}
