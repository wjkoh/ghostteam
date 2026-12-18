package orchestrator

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/persona"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeEditorialReviewer struct {
	calls    int
	lastReqs []BookAuditRequest
	outcomes []persona.Outcome
	errs     []error
}

func (f *fakeEditorialReviewer) AuditBookDraft(_ context.Context, req BookAuditRequest) (persona.Outcome, error) {
	idx := f.calls
	f.calls++
	f.lastReqs = append(f.lastReqs, req)
	if idx < len(f.errs) && f.errs[idx] != nil {
		return persona.Outcome{}, f.errs[idx]
	}
	if idx < len(f.outcomes) {
		return f.outcomes[idx], nil
	}
	return f.outcomes[len(f.outcomes)-1], nil
}

type fakeEditorialCompiler struct {
	plan              CompilationResult
	drafts            []string
	draftReqs         []EditorialDraftRequest
	draftCallCount    int
	surgicalResponses []SurgicalPatchResult
}

func (f *fakeEditorialCompiler) CompileKnowledge(_ context.Context, _ CompileKnowledgeRequest) (CompilationResult, error) {
	return f.plan, nil
}

func (f *fakeEditorialCompiler) DraftChapterMarkdown(_ context.Context, req EditorialDraftRequest) (string, error) {
	f.draftReqs = append(f.draftReqs, req)
	idx := f.draftCallCount
	f.draftCallCount++
	if idx < len(f.drafts) {
		return f.drafts[idx], nil
	}
	return f.drafts[len(f.drafts)-1], nil
}

type fakeBookWriter struct {
	createdSlugs []string
	createdBody  map[string]string
	patchedSlugs []string
	patchedBody  map[string]string
}

func (b *fakeBookWriter) TableOfContents(context.Context) (string, error) {
	return "- 01-overview", nil
}
func (b *fakeBookWriter) Search(context.Context, string) (string, error) { return "", nil }
func (b *fakeBookWriter) ReadChapter(_ context.Context, slug string) (string, error) {
	return "# " + slug + "\n\nExisting content.", nil
}
func (b *fakeBookWriter) PatchChapter(_ context.Context, slug, _, content string) error {
	b.patchedSlugs = append(b.patchedSlugs, slug)
	if b.patchedBody == nil {
		b.patchedBody = make(map[string]string)
	}
	b.patchedBody[slug] = content
	return nil
}
func (b *fakeBookWriter) PatchChapterSurgical(_ context.Context, slug, _, _, _, newText string) error {
	b.patchedSlugs = append(b.patchedSlugs, slug)
	if b.patchedBody == nil {
		b.patchedBody = make(map[string]string)
	}
	b.patchedBody[slug] = newText
	return nil
}
func (b *fakeBookWriter) CreateChapter(_ context.Context, slug, _, _, _, _, body string) error {
	b.createdSlugs = append(b.createdSlugs, slug)
	if b.createdBody == nil {
		b.createdBody = make(map[string]string)
	}
	b.createdBody[slug] = body
	return nil
}

func newEditorialTestHarness(t *testing.T, gateMode string, comp KnowledgeCompiler, rev EditorialReviewPanel) (*Orchestrator, *store.Store, *fakeBookWriter) {
	t.Helper()
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.AutoPatchMasterBook = true
	wl.EditorialPersonaGateMode = gateMode
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "editorial_gate.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	book := &fakeBookWriter{}
	orch := New(Dependencies{
		Whitelist:         wl,
		Store:             st,
		Policy:            pol,
		Telegram:          tg,
		GhostBook:         book,
		Compiler:          comp,
		EditorialReviewer: rev,
	})
	return orch, st, book
}

func TestConfigWhitelistEditorialGateModeValidation(t *testing.T) {
	t.Parallel()
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	if wl.EditorialPersonaGateMode != config.EditorialGateOff {
		t.Fatalf("expected default editorial_persona_gate_mode=off, got %q", wl.EditorialPersonaGateMode)
	}
	for _, valid := range []string{"off", "shadow", "enforce", " SHADOW "} {
		wl.EditorialPersonaGateMode = valid
		if err := wl.Validate(); err != nil {
			t.Fatalf("expected mode %q valid, got %v", valid, err)
		}
	}
	wl.EditorialPersonaGateMode = "invalid_mode"
	if err := wl.Validate(); err == nil {
		t.Fatalf("expected invalid editorial_persona_gate_mode to fail closed")
	}
}

func TestEditorialGateSkippedForLowRiskSmallPatch(t *testing.T) {
	comp := &fakeEditorialCompiler{
		plan: CompilationResult{
			BookPatches: []ChapterPatchProposal{{
				Chapter: "01-overview",
				Risk:    "low",
				OldText: "Existing content.",
				NewText: "Existing content updated on Dec 17.",
				Summary: "Date note",
			}},
		},
	}
	rev := &fakeEditorialReviewer{}
	orch, _, book := newEditorialTestHarness(t, config.EditorialGateEnforce, comp, rev)

	sum, err := orch.CompileAndApply(context.Background(), "telegram", "msg-1", 10001, "Minor date update", "Alice confirmed Dec 17.")
	if err != nil {
		t.Fatalf("CompileAndApply: %v", err)
	}
	if rev.calls != 0 || sum.AutoPatched != 1 || len(book.patchedSlugs) != 1 {
		t.Fatalf("expected low-risk small patch to skip editorial gate with 0 calls, calls=%d sum=%+v", rev.calls, sum)
	}
}

func TestEditorialGateShadowModeLogsWithoutBlocking(t *testing.T) {
	comp := &fakeEditorialCompiler{
		plan: CompilationResult{
			NewChapters: []ChapterCreateProposal{{
				Slug:    "briefing-2026-12-17-acme",
				Title:   "Briefing: Dec 17 Acme",
				Risk:    "high",
				Summary: "Acme discovery briefing",
				Content: "Outline",
			}},
		},
		drafts: []string{"# Briefing: Dec 17 Acme\n\nClient figure leaked."},
	}
	rev := &fakeEditorialReviewer{
		outcomes: []persona.Outcome{{
			Decision:    persona.DecisionReject,
			HardVetoed:  true,
			QuorumLabel: "1-of-2 Approved: Hard Veto",
			MinScore:    0.20,
			AvgScore:    0.55,
			Votes: []persona.Vote{
				{PersonaID: "fact_confidentiality", DisplayName: "Fact and Confidentiality", Score: 0.20, Verdict: "reject", Findings: "Unsupported number"},
				{PersonaID: "editor_continuity", DisplayName: "Editor and Continuity", Score: 0.90, Verdict: "approve", Findings: "Good style"},
			},
		}},
	}
	orch, st, book := newEditorialTestHarness(t, config.EditorialGateShadow, comp, rev)

	sum, err := orch.CompileAndApply(context.Background(), "meeting", "rec-1", 10001, "Acme Call", "Transcript text.")
	if err != nil {
		t.Fatalf("CompileAndApply: %v", err)
	}
	if rev.calls != 1 || sum.AutoPatched != 1 || len(book.createdSlugs) != 1 {
		t.Fatalf("shadow mode must audit once and NOT block live write, calls=%d sum=%+v created=%+v", rev.calls, sum, book.createdSlugs)
	}
	traj, _ := st.ListRecentTrajectories(context.Background(), 10)
	foundShadow := false
	for _, tr := range traj {
		if tr.EventType == "editorial_gate_shadow" && tr.Decision == "shadow_would_reject" {
			foundShadow = true
		}
	}
	if !foundShadow {
		t.Fatalf("expected editorial_gate_shadow trajectory recorded, got %+v", traj)
	}
}

func TestEditorialGateEnforceBoundedRevisionPass(t *testing.T) {
	comp := &fakeEditorialCompiler{
		plan: CompilationResult{
			NewChapters: []ChapterCreateProposal{{
				Slug:    "briefing-2026-12-17-revise",
				Title:   "Briefing: Dec 17 Revise",
				Risk:    "high",
				Summary: "Initial draft needing style fix",
				Content: "Seed",
			}},
		},
		drafts: []string{
			"# Briefing: Dec 17 Revise\n\nDraft with unescaped $5M.",
			"# Briefing: Dec 17 Revise\n\nClean revised draft with \\$5M.",
		},
	}
	rev := &fakeEditorialReviewer{
		outcomes: []persona.Outcome{
			{
				Decision:        persona.DecisionRequestFix,
				QuorumLabel:     "1-of-2 Approved: Editorial Audit Blocked, Auto-Fix",
				MinScore:        0.70,
				AvgScore:        0.81,
				FixInstructions: "- [editor_continuity] Escape literal dollar signs as \\$5M.",
				Votes: []persona.Vote{
					{PersonaID: "fact_confidentiality", DisplayName: "Fact and Confidentiality", Score: 0.92, Verdict: "approve", Findings: "Accurate."},
					{PersonaID: "editor_continuity", DisplayName: "Editor and Continuity", Score: 0.70, Verdict: "request_changes", Findings: "Unescaped dollar.", FixSuggestions: "Escape literal dollar signs as \\$5M."},
				},
			},
			{
				Decision:    persona.DecisionApprove,
				QuorumLabel: "2-of-2 Unanimous Approve",
				MinScore:    0.90,
				AvgScore:    0.92,
				Votes: []persona.Vote{
					{PersonaID: "fact_confidentiality", DisplayName: "Fact and Confidentiality", Score: 0.94, Verdict: "approve", Findings: "Accurate."},
					{PersonaID: "editor_continuity", DisplayName: "Editor and Continuity", Score: 0.90, Verdict: "approve", Findings: "Fixed cleanly."},
				},
			},
		},
	}
	orch, _, book := newEditorialTestHarness(t, config.EditorialGateEnforce, comp, rev)

	sum, err := orch.CompileAndApply(context.Background(), "meeting", "rec-2", 10001, "Revise Call", "Alice cited 5M target.")
	if err != nil {
		t.Fatalf("CompileAndApply: %v", err)
	}
	if rev.calls != 2 || comp.draftCallCount != 2 || sum.AutoPatched != 1 {
		t.Fatalf("expected 2 audit rounds and 1 bounded revision pass, revCalls=%d draftCalls=%d sum=%+v", rev.calls, comp.draftCallCount, sum)
	}
	if !strings.Contains(comp.draftReqs[1].RevisionFeedback, "Escape literal dollar signs") {
		t.Fatalf("expected Round 1 fix instructions passed in RevisionFeedback, got %q", comp.draftReqs[1].RevisionFeedback)
	}
	if !strings.Contains(book.createdBody["briefing-2026-12-17-revise"], "Clean revised draft") {
		t.Fatalf("expected revised markdown written to GhostBook, got %q", book.createdBody["briefing-2026-12-17-revise"])
	}
}

func TestEditorialGateEnforceHardVetoAndRoundTwoExhaustionEscalate(t *testing.T) {
	// 1. Hard veto on Round 1 halts immediately (zero revision pass) and escalates to Approval Inbox + private_notes.
	compVeto := &fakeEditorialCompiler{
		plan: CompilationResult{
			NewChapters: []ChapterCreateProposal{{
				Slug:    "briefing-2026-12-17-veto",
				Title:   "Briefing: Dec 17 Veto",
				Risk:    "high",
				Summary: "Draft with leaked third-party balance sheet",
				Content: "Seed",
			}},
		},
		drafts: []string{"# Briefing: Dec 17 Veto\n\nConfidential client figure."},
	}
	revVeto := &fakeEditorialReviewer{
		outcomes: []persona.Outcome{{
			Decision:    persona.DecisionReject,
			HardVetoed:  true,
			QuorumLabel: "1-of-2 Approved: Hard Veto",
			MinScore:    0.15,
			AvgScore:    0.52,
			Votes: []persona.Vote{
				{PersonaID: "fact_confidentiality", DisplayName: "Fact and Confidentiality", Score: 0.15, Verdict: "reject", Findings: "Leaks third-party client balance sheet."},
				{PersonaID: "editor_continuity", DisplayName: "Editor and Continuity", Score: 0.90, Verdict: "approve", Findings: "Clean style."},
			},
		}},
	}
	orchVeto, stVeto, bookVeto := newEditorialTestHarness(t, config.EditorialGateEnforce, compVeto, revVeto)
	sumVeto, err := orchVeto.CompileAndApply(context.Background(), "meeting", "rec-3", 10001, "Veto Call", "Confidential deck.")
	if err != nil {
		t.Fatalf("CompileAndApply hard veto: %v", err)
	}
	if revVeto.calls != 1 || compVeto.draftCallCount != 1 || len(bookVeto.createdSlugs) != 0 || sumVeto.HaltedPatches != 1 || sumVeto.QueuedPatches != 1 {
		t.Fatalf("hard veto must halt immediately without revision and queue approval, calls=%d drafts=%d created=%d sum=%+v",
			revVeto.calls, compVeto.draftCallCount, len(bookVeto.createdSlugs), sumVeto)
	}
	pending, _ := stVeto.ListApprovals(context.Background(), "pending", 10)
	if len(pending) != 1 || pending[0].Kind != "book_patch" || !strings.Contains(pending[0].Body, "Leaks third-party client balance sheet") {
		t.Fatalf("expected pending book_patch card with auditor findings, got %+v", pending)
	}

	// 2. Persistent upstream audit error under enforce mode preserves draft as pending approval card (never dropped or blindly written).
	revErr := &fakeEditorialReviewer{
		errs: []error{errors.New("vertex 503 after retries")},
	}
	orchErr, stErr, bookErr := newEditorialTestHarness(t, config.EditorialGateEnforce, compVeto, revErr)
	sumErr, err := orchErr.CompileAndApply(context.Background(), "meeting", "rec-4", 10001, "Err Call", "Transcript.")
	if err != nil {
		t.Fatalf("CompileAndApply audit error: %v", err)
	}
	if len(bookErr.createdSlugs) != 0 || sumErr.HaltedPatches != 1 || sumErr.QueuedPatches != 1 {
		t.Fatalf("audit error must fail closed and preserve draft in inbox, created=%d sum=%+v", len(bookErr.createdSlugs), sumErr)
	}
	pendingErr, _ := stErr.ListApprovals(context.Background(), "pending", 10)
	if len(pendingErr) != 1 || !strings.Contains(pendingErr[0].Body, "unavailable after retry") {
		t.Fatalf("expected approval card noting audit unavailable, got %+v", pendingErr)
	}

	// 3. Round 1 request_fix followed by Round 2 still blocked terminates cleanly after 1 revision pass and escalates.
	compLoop := &fakeEditorialCompiler{
		plan: CompilationResult{
			NewChapters: []ChapterCreateProposal{{
				Slug:    "briefing-2026-12-17-r2fail",
				Title:   "Briefing: Dec 17 R2 Fail",
				Risk:    "high",
				Summary: "Stubborn draft",
				Content: "Seed",
			}},
		},
		drafts: []string{"# Draft 1", "# Draft 2 still bad"},
	}
	revLoop := &fakeEditorialReviewer{
		outcomes: []persona.Outcome{
			{
				Decision:        persona.DecisionRequestFix,
				QuorumLabel:     "1-of-2 Approved: Editorial Audit Blocked, Auto-Fix",
				FixInstructions: "- [editor_continuity] Fix heading.",
				Votes: []persona.Vote{
					{PersonaID: "fact_confidentiality", DisplayName: "Fact and Confidentiality", Score: 0.90, Verdict: "approve", Findings: "Ok."},
					{PersonaID: "editor_continuity", DisplayName: "Editor and Continuity", Score: 0.70, Verdict: "request_changes", Findings: "Bad heading."},
				},
			},
			{
				Decision:    persona.DecisionReject,
				QuorumLabel: "1-of-2 Approved: Rejected After Fix Rounds",
				Votes: []persona.Vote{
					{PersonaID: "fact_confidentiality", DisplayName: "Fact and Confidentiality", Score: 0.90, Verdict: "approve", Findings: "Ok."},
					{PersonaID: "editor_continuity", DisplayName: "Editor and Continuity", Score: 0.72, Verdict: "request_changes", Findings: "Still bad heading."},
				},
			},
		},
	}
	orchLoop, stLoop, bookLoop := newEditorialTestHarness(t, config.EditorialGateEnforce, compLoop, revLoop)
	sumLoop, err := orchLoop.CompileAndApply(context.Background(), "meeting", "rec-5", 10001, "Loop Call", "Transcript.")
	if err != nil {
		t.Fatalf("CompileAndApply r2 exhausted: %v", err)
	}
	if revLoop.calls != 2 || compLoop.draftCallCount != 2 || len(bookLoop.createdSlugs) != 0 || sumLoop.HaltedPatches != 1 || sumLoop.QueuedPatches != 1 {
		t.Fatalf("expected bounded 1-round revision then halt + escalate, rev=%d drafts=%d created=%d sum=%+v",
			revLoop.calls, compLoop.draftCallCount, len(bookLoop.createdSlugs), sumLoop)
	}
	if pendingLoop, _ := stLoop.ListApprovals(context.Background(), "pending", 10); len(pendingLoop) != 1 {
		t.Fatalf("expected 1 escalated approval card after Round 2 block, got %+v", pendingLoop)
	}
}

func TestEditorialGateEscalatesApprovalEvenWhenParentContextExpired(t *testing.T) {
	comp := &fakeEditorialCompiler{
		plan: CompilationResult{
			NewChapters: []ChapterCreateProposal{{
				Slug:    "briefing-2026-12-17-timeout-test",
				Title:   "Briefing: Dec 17 Timeout Test",
				Risk:    "low",
				Summary: "Committee briefing",
			}},
		},
		drafts: []string{"# Briefing: Dec 17 Timeout Test\n\nVerified committee summary."},
	}
	rev := &fakeEditorialReviewer{
		errs: []error{context.DeadlineExceeded},
	}
	orch, st, _ := newEditorialTestHarness(t, config.EditorialGateEnforce, comp, rev)

	expiredCtx, cancel := context.WithCancel(context.Background())
	cancel() // Simulate an expired parent webhook timeout when editorial audit fails.

	res := orch.runEditorialGate(expiredCtx, BookAuditRequest{
		Mode:          "new_chapter",
		Slug:          "briefing-2026-12-17-timeout-test",
		Title:         "Briefing: Dec 17 Timeout Test",
		DraftMarkdown: "# Briefing: Dec 17 Timeout Test\n\nVerified committee summary.",
	}, "Meeting", "", 10001, nil)
	if !res.Halted || !res.Queued {
		t.Fatalf("expected fail-closed halt and queued approval despite expired parent ctx, got %+v", res)
	}
	pending, err := st.ListApprovals(context.Background(), "pending", 10)
	if err != nil || len(pending) != 1 || pending[0].Kind != "book_patch" {
		t.Fatalf("expected 1 persisted book_patch approval card after parent timeout, got %+v err=%v", pending, err)
	}
}

func TestReconcileUncompiledMeetingsRecoversTimedOutMeetingAndSkipsPersonal(t *testing.T) {
	comp := &fakeEditorialCompiler{
		plan: CompilationResult{
			NewChapters: []ChapterCreateProposal{{
				Slug:    "briefing-2026-12-17-recovered-committee",
				Title:   "Briefing: Dec 17 Committee",
				Risk:    "low",
				Summary: "Recovered meeting briefing",
			}},
		},
		drafts: []string{"# Briefing: Dec 17 Committee\n\nRecovered meeting decisions."},
	}
	rev := &fakeEditorialReviewer{
		outcomes: []persona.Outcome{{
			Decision:    persona.DecisionApprove,
			QuorumLabel: "2-of-2 Approved",
			Votes: []persona.Vote{
				{PersonaID: "fact_confidentiality", DisplayName: "Fact and Confidentiality", Score: 0.94, Verdict: "approve"},
				{PersonaID: "editor_continuity", DisplayName: "Editor and Continuity", Score: 0.93, Verdict: "approve"},
			},
		}},
	}
	orch, st, book := newEditorialTestHarness(t, config.EditorialGateEnforce, comp, rev)
	ctx := context.Background()

	// 1. Personal uploader_only meeting must NEVER be auto-compiled into shared Master Book.
	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:       "bot_personal_1",
		Title:       "Personal 1:1",
		Transcript:  "Private personal conversation.",
		NotifiedAt:  time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339),
		OwnerUserID: 10001,
		Visibility:  "uploader_only",
	})
	// 2. Team meeting whose earlier webhook timed out after NotifiedAt was stamped (CompiledAt == "").
	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:        "bot_team_committee",
		Title:        "Committee Sync",
		Transcript:   "Speaker A: MVP launches April 1.",
		Summary:      "Committee recap",
		Participants: []string{"Alice Smith", "Bob Jones"},
		NotifiedAt:   time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339),
		Visibility:   "attendees_only",
	})

	recovered := orch.ReconcileUncompiledMeetings(ctx, time.Now().UTC().Add(5*time.Minute))
	if recovered != 1 {
		t.Fatalf("expected 1 recovered meeting patch, got %d", recovered)
	}
	if len(book.createdSlugs) != 1 || book.createdSlugs[0] != "briefing-2026-12-17-recovered-committee" {
		t.Fatalf("expected recovered briefing created in Master Book, got %+v", book.createdSlugs)
	}
	teamArt, _ := st.GetMeetingArtifact(ctx, "bot_team_committee")
	if teamArt.CompiledAt == "" {
		t.Fatal("expected CompiledAt stamped after recovery")
	}
	privArt, _ := st.GetMeetingArtifact(ctx, "bot_personal_1")
	if privArt.CompiledAt != "" {
		t.Fatal("personal uploader_only meeting must NOT be compiled by ReconcileUncompiledMeetings")
	}
}

func TestEditorialGateRound2HighScoreAutoPassesWithoutVeto(t *testing.T) {
	comp := &fakeEditorialCompiler{
		drafts: []string{"# Briefing: Dec 17 Sync\n\nRevised concise summary."},
	}
	rev := &fakeEditorialReviewer{
		outcomes: []persona.Outcome{
			{
				Decision:        persona.DecisionRequestFix,
				QuorumLabel:     "1-of-2 Approved: Fixable Issues",
				MinScore:        0.82,
				AvgScore:        0.88,
				FixInstructions: "Clarify QP threshold wording.",
				Votes: []persona.Vote{
					{PersonaID: "fact_confidentiality", DisplayName: "Fact and Confidentiality", Score: 0.82, Verdict: "request_changes", Findings: "Minor wording ambiguity."},
					{PersonaID: "editor_continuity", DisplayName: "Editor and Continuity", Score: 0.94, Verdict: "approve", Findings: "Clean."},
				},
			},
			{
				Decision:    persona.DecisionReject,
				QuorumLabel: "1-of-2 Approved: Rejected After Fix Rounds",
				MinScore:    0.90,
				AvgScore:    0.92,
				HardVetoed:  false,
				Votes: []persona.Vote{
					{PersonaID: "fact_confidentiality", DisplayName: "Fact and Confidentiality", Score: 0.90, Verdict: "request_changes", Findings: "Minor cosmetic phrasing nit."},
					{PersonaID: "editor_continuity", DisplayName: "Editor and Continuity", Score: 0.94, Verdict: "approve", Findings: "Publication ready."},
				},
			},
		},
	}
	orch, st, _ := newEditorialTestHarness(t, config.EditorialGateEnforce, comp, rev)

	res := orch.runEditorialGate(context.Background(), BookAuditRequest{
		Mode:          "new_chapter",
		Slug:          "briefing-2026-12-17-high-score-pass",
		Title:         "Briefing: Dec 17 Sync",
		DraftMarkdown: "# Briefing: Dec 17 Sync\n\nInitial summary.",
	}, "Sync", "", 10001, func(string) (string, string, bool) {
		return "# Briefing: Dec 17 Sync\n\nRevised concise summary.", "", true
	})
	if !res.Proceed || res.Halted || res.Queued {
		t.Fatalf("expected Round 2 min_score >= 0.90 without veto to auto-pass, got %+v", res)
	}
	pending, _ := st.ListApprovals(context.Background(), "pending", 10)
	if len(pending) != 0 {
		t.Fatalf("expected zero approval cards queued for Round 2 0.90+ non-veto pass, got %+v", pending)
	}
}
