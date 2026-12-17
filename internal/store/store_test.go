package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreLifecycle(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()

	paused, err := st.IsPaused(ctx)
	if err != nil || paused {
		t.Fatalf("expected unpaused default, got paused=%v err=%v", paused, err)
	}
	if err := st.SetPaused(ctx, true, "drill"); err != nil {
		t.Fatalf("SetPaused: %v", err)
	}
	if paused, err = st.IsPaused(ctx); err != nil || !paused {
		t.Fatalf("expected paused=true, got %v err=%v", paused, err)
	}

	if err := st.UpsertTicket(ctx, Ticket{
		ID:       "T1-001",
		Title:    "Wiring Rule",
		Chapter:  "04-rails",
		Owners:   []int64{10002},
		Question: "Direct wire allowed?",
	}); err != nil {
		t.Fatalf("UpsertTicket: %v", err)
	}

	open, err := st.ListTicketsByStatus(ctx, "open")
	if err != nil || len(open) != 1 {
		t.Fatalf("expected 1 open ticket, got %d err=%v", len(open), err)
	}

	aprID, err := st.CreateApproval(ctx, Approval{
		Kind:         "proactive_dm",
		TargetUserID: 10002,
		TicketID:     "T1-001",
		Body:         "Quick question?",
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	if err := st.DecideApproval(ctx, aprID, "approved", 10001); err != nil {
		t.Fatalf("DecideApproval: %v", err)
	}

	until := time.Now().UTC().Add(7 * 24 * time.Hour)
	if err := st.SetSnooze(ctx, 10002, until, "holiday"); err != nil {
		t.Fatalf("SetSnooze: %v", err)
	}
	gotUntil, ok, err := st.SnoozeUntil(ctx, 10002)
	if err != nil || !ok || gotUntil.Before(time.Now().UTC()) {
		t.Fatalf("unexpected snooze state: ok=%v until=%v err=%v", ok, gotUntil, err)
	}

	if err := st.RecordOutbound(ctx, 10002, "telegram", "proactive_question", "2026-12-16"); err != nil {
		t.Fatalf("RecordOutbound: %v", err)
	}
	cnt, err := st.CountOutboundForDay(ctx, 10002, "proactive_question", "2026-12-16")
	if err != nil || cnt != 1 {
		t.Fatalf("expected count=1, got %d err=%v", cnt, err)
	}

	if _, err := st.RecordTrajectory(ctx, Trajectory{
		TicketID:  "T1-001",
		ActorID:   10001,
		EventType: "approval_decision",
		Decision:  "approved",
	}); err != nil {
		t.Fatalf("RecordTrajectory: %v", err)
	}

	m, err := st.Metrics(ctx)
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	if !m.Paused || m.OpenTickets != 1 || m.Trajectories != 1 || m.PendingApprovals != 0 {
		t.Fatalf("unexpected metrics: %+v", m)
	}

	// Enrichment spend enforces hard $15/day budget atomically.
	ok, total, err := st.ReserveEnrichmentSpend(ctx, "brightdata", "acme fund", 10.0, 15.0, "2026-12-16")
	if err != nil || !ok || total != 10.0 {
		t.Fatalf("first spend reserve failed: ok=%v total=%v err=%v", ok, total, err)
	}
	ok, total, err = st.ReserveEnrichmentSpend(ctx, "brightdata", "acme second", 5.01, 15.0, "2026-12-16")
	if err != nil || ok || total != 10.0 {
		t.Fatalf("expected budget ceiling rejection, got ok=%v total=%v err=%v", ok, total, err)
	}
	ok, total, err = st.ReserveEnrichmentSpend(ctx, "sec", "form d", 5.0, 15.0, "2026-12-16")
	if err != nil || !ok || total != 15.0 {
		t.Fatalf("expected exact $15.00 spend allowed, got ok=%v total=%v err=%v", ok, total, err)
	}

	// Onboarding and dynamic user lifecycle.
	onbID, err := st.CreateOnboarding(ctx, OnboardingRequest{
		TelegramID:  20001,
		Handle:      "@new_colleague",
		DisplayName: "New Colleague",
		Email:       "new@example.com",
		OTPHash:     "hash123",
		ExpiresAt:   time.Now().UTC().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateOnboarding: %v", err)
	}
	if err := st.MarkOnboardingOTPVerified(ctx, onbID); err != nil {
		t.Fatalf("MarkOnboardingOTPVerified: %v", err)
	}
	if err := st.CompleteOnboarding(ctx, onbID, "approved", 10001); err != nil {
		t.Fatalf("CompleteOnboarding: %v", err)
	}
	if err := st.UpsertDynamicUser(ctx, DynamicUser{
		TelegramID:  20001,
		Handle:      "@new_colleague",
		DisplayName: "New Colleague",
		Email:       "new@example.com",
		Tier:        "verified_inbound",
		Timezone:    "America/Los_Angeles",
		ApprovedBy:  10001,
	}); err != nil {
		t.Fatalf("UpsertDynamicUser: %v", err)
	}
	du, found, err := st.GetDynamicUser(ctx, 20001)
	if err != nil || !found || du.Email != "new@example.com" {
		t.Fatalf("GetDynamicUser: du=%+v found=%v err=%v", du, found, err)
	}
}

func TestUpsertMeetingArtifactPreservesAudioLLMTranscript(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Initial Recall STT arrives.
	art, err := st.UpsertMeetingArtifact(ctx, MeetingArtifact{
		BotID:      "bot-audio-1",
		Title:      "Acme Discovery Call",
		Transcript: "Recall streaming draft with typo",
	})
	if err != nil || art.Transcript != "Recall streaming draft with typo" {
		t.Fatalf("initial upsert failed: art=%+v err=%v", art, err)
	}

	// Direct multimodal LLM audio transcript supersedes Recall draft.
	art, err = st.UpsertMeetingArtifact(ctx, MeetingArtifact{
		BotID:              "bot-audio-1",
		Transcript:         "High-accuracy LLM audio transcript",
		AudioTranscribedAt: "2026-12-17T01:52:52Z",
	})
	if err != nil || art.Transcript != "High-accuracy LLM audio transcript" {
		t.Fatalf("audio transcript upsert failed: art=%+v err=%v", art, err)
	}

	// Subsequent Recall reconciler tick sends streaming STT again: MUST NOT overwrite LLM transcript.
	art, err = st.UpsertMeetingArtifact(ctx, MeetingArtifact{
		BotID:      "bot-audio-1",
		Transcript: "Recall streaming draft with typo",
		LastEvent:  "reconcile",
	})
	if err != nil {
		t.Fatalf("reconcile upsert failed: %v", err)
	}
	if art.Transcript != "High-accuracy LLM audio transcript" {
		t.Fatalf("LLM audio transcript was overwritten by Recall STT: %q", art.Transcript)
	}
}
