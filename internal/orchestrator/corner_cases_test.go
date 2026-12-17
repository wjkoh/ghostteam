package orchestrator

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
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
