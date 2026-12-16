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
}
