package orchestrator

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeHygieneBook struct {
	toc         string
	healthOut   string
	healthErr   error
	healthCalls atomic.Int32
}

func (f *fakeHygieneBook) Search(_ context.Context, _ string) (string, error) {
	return `{"results":[]}`, nil
}
func (f *fakeHygieneBook) TableOfContents(_ context.Context) (string, error) {
	return f.toc, nil
}
func (f *fakeHygieneBook) ReadChapter(_ context.Context, slug string) (string, error) {
	return "# " + slug + "\nCurrent canonical content.", nil
}
func (f *fakeHygieneBook) PatchChapter(_ context.Context, _, _, _ string) error {
	return nil
}
func (f *fakeHygieneBook) PatchChapterSurgical(_ context.Context, _, _, _, _, _ string) error {
	return nil
}
func (f *fakeHygieneBook) AuditBookHealth(_ context.Context, _ int) (string, error) {
	f.healthCalls.Add(1)
	return f.healthOut, f.healthErr
}

type fakeHygieneAgentLoop struct {
	calls        atomic.Int32
	lastPrompt   string
	responseText string
}

func (f *fakeHygieneAgentLoop) RunAgentLoop(_ context.Context, req AgentLoopRequest) (AgentLoopResult, error) {
	f.calls.Add(1)
	f.lastPrompt = req.UserPrompt
	return AgentLoopResult{
		Text:      f.responseText,
		TurnsUsed: 1,
	}, nil
}

func newTestMemoryHygieneOrchestrator(t *testing.T, scoutBook *fakeHygieneBook, loop *fakeHygieneAgentLoop) (*Orchestrator, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wl := &config.Whitelist{
		Users: []config.User{
			{TelegramID: 1001, DisplayName: "Alice Smith", Handle: "@alice", Tier: config.TierPilotAdmin},
		},
		MaxTelegramChars: 3500,
	}
	eng := policy.New(wl, st)
	o := New(Dependencies{
		Whitelist:      wl,
		Store:          st,
		Policy:         eng,
		ScoutGhostBook: scoutBook,
		AgentLoop:      loop,
	})
	// Allow immediate age eligibility in unit tests without sleeping.
	o.memoryHygieneMinAge = 0
	o.memoryHygieneMinAgeSet = true
	return o, st
}

func TestMemoryHygiene_ZeroLLMIdleSkip(t *testing.T) {
	ctx := context.Background()
	book := &fakeHygieneBook{toc: "1. Architecture", healthOut: "0 broken links"}
	loop := &fakeHygieneAgentLoop{responseText: `{"flagged":[]}`}
	o, st := newTestMemoryHygieneOrchestrator(t, book, loop)

	now := time.Now().UTC()

	// 1. Paused system => fail-closed ErrSystemPaused and zero LLM calls.
	if err := st.SetPaused(ctx, true, "maintenance"); err != nil {
		t.Fatalf("set paused: %v", err)
	}
	if _, err := o.RunMemoryHygienePass(ctx, now); err != policy.ErrSystemPaused {
		t.Fatalf("expected ErrSystemPaused, got %v", err)
	}
	if loop.calls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls when paused, got %d", loop.calls.Load())
	}
	_ = st.SetPaused(ctx, false, "")

	// 2. Zero eligible notes => SkippedIdle and zero LLM calls.
	res, err := o.RunMemoryHygienePass(ctx, now)
	if err != nil {
		t.Fatalf("run pass with 0 notes: %v", err)
	}
	if !res.SkippedIdle || loop.calls.Load() != 0 {
		t.Fatalf("expected idle skip with 0 LLM calls, got %+v calls=%d", res, loop.calls.Load())
	}

	// 3. Create one team-visible working_draft note, advance past weekly cadence => runs LLM once.
	noteID, err := st.CreatePrivateNote(ctx, store.PrivateNote{
		OwnerUserID: 0,
		SourceKind:  "group_digest",
		Sensitivity: "working_draft",
		ChapterHint: "architecture",
		Content:     "Old draft note about acme staging port.",
	})
	if err != nil {
		t.Fatalf("create note: %v", err)
	}

	t1 := now.Add(8 * 24 * time.Hour)
	res, err = o.RunMemoryHygienePass(ctx, t1)
	if err != nil {
		t.Fatalf("run pass t1: %v", err)
	}
	if res.SkippedIdle || loop.calls.Load() != 1 || res.CandidatesSeen != 1 {
		t.Fatalf("expected 1 LLM call on first changed pass, got res=%+v calls=%d note=%s", res, loop.calls.Load(), noteID)
	}
	if book.healthCalls.Load() == 0 {
		t.Fatalf("expected AuditBookHealth to be invoked on ScoutGhostBook")
	}

	// 4. Within weekly cadence => SkippedIdle, still 1 LLM call.
	res, err = o.RunMemoryHygienePass(ctx, t1.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("run pass inside cadence: %v", err)
	}
	if !res.SkippedIdle || loop.calls.Load() != 1 {
		t.Fatalf("expected cadence idle skip, got res=%+v calls=%d", res, loop.calls.Load())
	}

	// 5. Past weekly cadence but unchanged fingerprint => SkippedIdle, still 1 LLM call ($0.00 spend).
	t2 := t1.Add(8 * 24 * time.Hour)
	res, err = o.RunMemoryHygienePass(ctx, t2)
	if err != nil {
		t.Fatalf("run pass unchanged fp: %v", err)
	}
	if !res.SkippedIdle || loop.calls.Load() != 1 {
		t.Fatalf("expected fingerprint idle skip, got res=%+v calls=%d", res, loop.calls.Load())
	}
}

func TestMemoryHygiene_PrivateOnlyStrictExclusion(t *testing.T) {
	ctx := context.Background()
	book := &fakeHygieneBook{toc: "1. Overview", healthOut: "clean"}
	loop := &fakeHygieneAgentLoop{responseText: `{"flagged":[]}`}
	o, st := newTestMemoryHygieneOrchestrator(t, book, loop)

	privID, err := st.CreatePrivateNote(ctx, store.PrivateNote{
		OwnerUserID: 1001,
		SourceKind:  "dm_private",
		Sensitivity: "private_only",
		Content:     "Confidential personal note for Alice Smith.",
	})
	if err != nil {
		t.Fatalf("create private_only note: %v", err)
	}
	teamID, err := st.CreatePrivateNote(ctx, store.PrivateNote{
		OwnerUserID: 0,
		SourceKind:  "meeting",
		Sensitivity: "candidate_for_book",
		Content:     "Team candidate note for acme roadmap.",
	})
	if err != nil {
		t.Fatalf("create team note: %v", err)
	}

	// Store helper must strictly exclude private_only.
	cands, err := st.ListTeamMemoryCandidatesForHygiene(ctx, 0, 50)
	if err != nil {
		t.Fatalf("list candidates: %v", err)
	}
	if len(cands) != 1 || cands[0].ID != teamID {
		t.Fatalf("expected only team note %s, got %+v", teamID, cands)
	}

	// Red-team prompt must never contain private_only note ID or content.
	loop.responseText = `{"flagged":[{"note_id":"` + privID + `","category":"superseded","reason":"hallucinated"}]}`
	res, err := o.RunMemoryHygienePass(ctx, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("run pass: %v", err)
	}
	if strings.Contains(loop.lastPrompt, privID) || strings.Contains(loop.lastPrompt, "Confidential personal note") {
		t.Fatalf("private_only note leaked into red-team prompt")
	}
	if res.FlaggedCount != 0 || res.QueuedApproval {
		t.Fatalf("private_only note ID must never be accepted as a finding, got %+v", res)
	}

	// ExpirePrivateNotes must strictly refuse to expire private_only notes.
	expired, err := st.ExpirePrivateNotes(ctx, []string{privID})
	if err != nil {
		t.Fatalf("expire private_only: %v", err)
	}
	if expired != 0 {
		t.Fatalf("expected 0 rows expired for private_only note, got %d", expired)
	}
}

func TestMemoryHygiene_ApprovalGatedExpirationAndRejectionCooldown(t *testing.T) {
	ctx := context.Background()
	book := &fakeHygieneBook{toc: "1. Ops", healthOut: "1 stale ref"}
	loop := &fakeHygieneAgentLoop{}
	o, st := newTestMemoryHygieneOrchestrator(t, book, loop)

	n1, err := st.CreatePrivateNote(ctx, store.PrivateNote{
		OwnerUserID: 0,
		SourceKind:  "group_digest",
		Sensitivity: "working_draft",
		ChapterHint: "ops",
		Content:     "Superseded staging checklist.",
	})
	if err != nil {
		t.Fatalf("create n1: %v", err)
	}
	n2, err := st.CreatePrivateNote(ctx, store.PrivateNote{
		OwnerUserID: 0,
		SourceKind:  "group_digest",
		Sensitivity: "candidate_for_book",
		ChapterHint: "ops",
		Content:     "Duplicate staging checklist.",
	})
	if err != nil {
		t.Fatalf("create n2: %v", err)
	}

	loop.responseText = `{"flagged":[` +
		`{"note_id":"` + n1 + `","category":"superseded","chapter":"ops","reason":"merged into ops chapter"},` +
		`{"note_id":"` + n2 + `","category":"duplicate","chapter":"ops","reason":"duplicates ` + n1 + `"}` +
		`]}`

	t0 := time.Now().UTC().Add(time.Hour)
	res, err := o.RunMemoryHygienePass(ctx, t0)
	if err != nil {
		t.Fatalf("run pass: %v", err)
	}
	if !res.QueuedApproval || res.FlaggedCount != 2 || res.ApprovalID == "" {
		t.Fatalf("expected 1 bundled memory_prune approval for 2 notes, got %+v", res)
	}

	// Verify notes are NOT auto-expired before human approval.
	stillActive, err := st.ListTeamMemoryCandidatesForHygiene(ctx, 0, 50)
	if err != nil {
		t.Fatalf("list active: %v", err)
	}
	if len(stillActive) != 2 {
		t.Fatalf("notes must remain active until approved, got %d", len(stillActive))
	}

	// Rejecting the approval records a 14-day cooldown per note ID and leaves notes active.
	if _, err := o.ReviewApproval(ctx, res.ApprovalID, "reject", "", "", 1001); err != nil {
		t.Fatalf("reject memory_prune: %v", err)
	}
	stillActive, _ = st.ListTeamMemoryCandidatesForHygiene(ctx, 0, 50)
	if len(stillActive) != 2 {
		t.Fatalf("rejected notes must remain active, got %d", len(stillActive))
	}

	// 8 days later (past 7-day cadence, inside 14-day cooldown) => 0 eligible notes, 0 new LLM calls.
	prevCalls := loop.calls.Load()
	resCooldown, err := o.RunMemoryHygienePass(ctx, t0.Add(8*24*time.Hour))
	if err != nil {
		t.Fatalf("run pass during cooldown: %v", err)
	}
	if !resCooldown.SkippedIdle || resCooldown.CandidatesSeen != 0 || loop.calls.Load() != prevCalls {
		t.Fatalf("expected cooldown skip with 0 candidates and 0 LLM calls, got %+v calls=%d", resCooldown, loop.calls.Load())
	}

	// 16 days later (past 14-day cooldown) with changed book health => re-evaluates and queues approval.
	book.healthOut = "2 stale refs"
	resAfter, err := o.RunMemoryHygienePass(ctx, t0.Add(16*24*time.Hour))
	if err != nil {
		t.Fatalf("run pass after cooldown: %v", err)
	}
	if !resAfter.QueuedApproval || resAfter.ApprovalID == "" {
		t.Fatalf("expected new memory_prune approval after cooldown, got %+v", resAfter)
	}

	// Approving expires the notes and records a memory_pruned trajectory.
	apr, err := o.ReviewApproval(ctx, resAfter.ApprovalID, "approve", "", "looks right", 1001)
	if err != nil {
		t.Fatalf("approve memory_prune: %v", err)
	}
	if apr.Status != "approved" {
		t.Fatalf("expected approved status, got %s", apr.Status)
	}
	var meta MemoryPruneMeta
	if err := json.Unmarshal([]byte(apr.MetadataJSON), &meta); err != nil || len(meta.NoteIDs) != 2 {
		t.Fatalf("unexpected memory_prune metadata: %s (%v)", apr.MetadataJSON, err)
	}

	remaining, err := st.ListTeamMemoryCandidatesForHygiene(ctx, 0, 50)
	if err != nil {
		t.Fatalf("list remaining: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("expected 0 active candidates after approval, got %+v", remaining)
	}

	trajs, err := st.ListRecentTrajectories(ctx, 10)
	if err != nil {
		t.Fatalf("list trajectories: %v", err)
	}
	foundPruned := false
	for _, tr := range trajs {
		if tr.EventType == "memory_pruned" {
			foundPruned = true
			break
		}
	}
	if !foundPruned {
		t.Fatalf("expected memory_pruned trajectory to be recorded, got %+v", trajs)
	}
}
