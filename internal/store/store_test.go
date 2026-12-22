package store

import (
	"context"
	"path/filepath"
	"strings"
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

func TestSearchHistoryKoreanEnglishAndPrivacyIsolation(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "search_history.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	// Seed User 10001 private_only note and 1:1 DM (MUST NEVER leak to User 10002).
	_, _ = st.CreatePrivateNote(ctx, PrivateNote{
		OwnerUserID: 10001,
		SourceKind:  "dm",
		Sensitivity: "private_only",
		Content:     "Confidential compensation memo zebra999 for Alice only.",
	})
	_, _ = st.RecordEvent(ctx, Event{
		Channel:     "telegram_dm",
		Direction:   "inbound",
		ChatID:      10001,
		UserID:      10001,
		PayloadJSON: `{"text":"Private 1:1 note zebra999 about salary band","from":{"first_name":"Alice"}}`,
	})

	// Seed shared team working_draft note, shared telegram_group event, and meeting transcripts with ACLs.
	_, _ = st.CreatePrivateNote(ctx, PrivateNote{
		OwnerUserID: 10001,
		SourceKind:  "tgread_backfill",
		SourceRef:   "platform_room",
		Sensitivity: "working_draft",
		Content:     "플랫폼 팀에서는 분산 캐시 분리 구조를 검토 중입니다.",
	})
	_, _ = st.RecordEvent(ctx, Event{
		Channel:     "telegram_group",
		Direction:   "inbound",
		ChatID:      -99010,
		UserID:      10002,
		PayloadJSON: `{"chat":{"title":"Platform Engineering"},"from":{"first_name":"Bob"},"text":"분산 캐시 설계 요건과 배포 일정을 공유합니다."}`,
	})
	_, _ = st.UpsertMeetingArtifact(ctx, MeetingArtifact{
		BotID:          "bot-search-1",
		Title:          "Acme Architecture Review",
		Transcript:     "Alice: Quarterly latency targets and read replica failover are top priority.",
		AttendeeEmails: []string{"alice@example.com", "bob@example.com"},
		Visibility:     "attendees_only",
	})
	_, _ = st.UpsertMeetingArtifact(ctx, MeetingArtifact{
		BotID:       "bot-search-private",
		Title:       "Alice Personal Recording",
		Transcript:  "Alice: Strictly private voice memo secretmeeting777 for Alice only.",
		OwnerUserID: 10001,
		Visibility:  "uploader_only",
	})

	// 1. Privacy check: User 10002 searching for "zebra999" or Alice's uploader_only meeting gets ZERO hits.
	leaked, err := st.SearchHistory(ctx, HistorySearchRequest{
		Query:             "zebra999",
		ViewerUserID:      10002,
		ViewerEmails:      []string{"bob@example.com"},
		IncludeTeamDrafts: true,
		Limit:             10,
	})
	if err != nil {
		t.Fatalf("SearchHistory privacy: %v", err)
	}
	if len(leaked) != 0 {
		t.Fatalf("privacy violation: User 10002 saw User 10001 private_only/DM hits: %+v", leaked)
	}
	leakedMtg, err := st.SearchHistory(ctx, HistorySearchRequest{
		Query:             "secretmeeting777",
		ViewerUserID:      10002,
		ViewerEmails:      []string{"bob@example.com"},
		IncludeTeamDrafts: true,
		Limit:             10,
	})
	if err != nil || len(leakedMtg) != 0 {
		t.Fatalf("privacy violation: User 10002 saw Alice uploader_only meeting: %+v err=%v", leakedMtg, err)
	}

	// 2. Owner check: User 10001 finds their own private_only note, DM, and uploader_only meeting.
	ownHits, err := st.SearchHistory(ctx, HistorySearchRequest{
		Query:             "zebra999",
		ViewerUserID:      10001,
		ViewerEmails:      []string{"alice@example.com"},
		IncludeTeamDrafts: true,
		Limit:             10,
	})
	if err != nil || len(ownHits) != 2 {
		t.Fatalf("expected User 10001 to find 2 own private hits, got %+v err=%v", ownHits, err)
	}
	ownMtg, err := st.SearchHistory(ctx, HistorySearchRequest{
		Query:             "secretmeeting777",
		ViewerUserID:      10001,
		ViewerEmails:      []string{"alice@example.com"},
		IncludeTeamDrafts: true,
		Limit:             10,
	})
	if err != nil || len(ownMtg) != 1 {
		t.Fatalf("expected User 10001 to find own uploader_only meeting, got %+v err=%v", ownMtg, err)
	}

	// 3. Korean substring search across group events + team working_draft notes works for User 10002.
	koHits, err := st.SearchHistory(ctx, HistorySearchRequest{
		Query:             "분산 캐시",
		ViewerUserID:      10002,
		ViewerEmails:      []string{"bob@example.com"},
		IncludeTeamDrafts: true,
		Limit:             10,
	})
	if err != nil || len(koHits) < 2 {
		t.Fatalf("expected >=2 Korean hits across group + working_draft note, got %+v err=%v", koHits, err)
	}

	// 4. Meeting transcript search finds failover excerpt for attendee Bob, not for non-attendee Carol.
	mtgHits, err := st.SearchHistory(ctx, HistorySearchRequest{
		Query:             "read replica failover",
		ViewerUserID:      10002,
		ViewerEmails:      []string{"bob@example.com"},
		IncludeTeamDrafts: true,
		Limit:             10,
	})
	if err != nil || len(mtgHits) != 1 || !strings.Contains(mtgHits[0].Snippet, "read replica failover") {
		t.Fatalf("expected 1 meeting transcript hit for attendee Bob, got %+v err=%v", mtgHits, err)
	}
	nonAttendeeHits, err := st.SearchHistory(ctx, HistorySearchRequest{
		Query:             "read replica failover",
		ViewerUserID:      10003,
		ViewerEmails:      []string{"carol@example.com"},
		IncludeTeamDrafts: true,
		Limit:             10,
	})
	if err != nil || len(nonAttendeeHits) != 0 {
		t.Fatalf("expected 0 hits for non-attendee Carol, got %+v err=%v", nonAttendeeHits, err)
	}
}

func TestStoreMigrationsMetricsGoalsApprovalsAndEmails(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "full_crud.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	// Verify PRAGMA user_version reached migration 21 cleanly and reopening is idempotent.
	var ver int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != 21 {
		t.Fatalf("expected PRAGMA user_version=21, got %d err=%v", ver, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st, err = Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}

	// Runtime state round-trip.
	if err := st.SetRuntimeValue(ctx, "cursor_key", "42"); err != nil {
		t.Fatalf("SetRuntimeValue: %v", err)
	}
	if v, ok, err := st.GetRuntimeValue(ctx, "cursor_key"); err != nil || !ok || v != "42" {
		t.Fatalf("GetRuntimeValue: v=%q ok=%v err=%v", v, ok, err)
	}

	// Processed email deduplication and rollback.
	first, err := st.MarkEmailProcessed(ctx, "em_001")
	if err != nil || !first {
		t.Fatalf("MarkEmailProcessed first: %v %v", first, err)
	}
	second, err := st.MarkEmailProcessed(ctx, "em_001")
	if err != nil || second {
		t.Fatalf("MarkEmailProcessed dup: %v %v", second, err)
	}
	if err := st.UnmarkEmailProcessed(ctx, "em_001"); err != nil {
		t.Fatalf("UnmarkEmailProcessed: %v", err)
	}
	retry, _ := st.MarkEmailProcessed(ctx, "em_001")
	if !retry {
		t.Fatal("expected unmarked email to process on retry")
	}

	// Approvals draft/target update, reopen, and ticket cancel.
	aprID, err := st.CreateApproval(ctx, Approval{
		Kind:         "proactive_dm",
		TargetUserID: 10002,
		TicketID:     "T1-001",
		Body:         "Initial draft",
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	if has, err := st.HasPendingApprovalForTicket(ctx, "proactive_dm", "T1-001"); err != nil || !has {
		t.Fatalf("HasPendingApprovalForTicket: %v %v", has, err)
	}
	if err := st.UpdateApprovalDraft(ctx, aprID, "Updated draft", `{"options":["A","B"]}`); err != nil {
		t.Fatalf("UpdateApprovalDraft: %v", err)
	}
	if err := st.UpdateApprovalTarget(ctx, aprID, -99010, `{"source_ref":"test"}`); err != nil {
		t.Fatalf("UpdateApprovalTarget: %v", err)
	}
	if err := st.DecideApprovalWithReason(ctx, aprID, "approved", 10001, "Approved body", "looks good"); err != nil {
		t.Fatalf("DecideApprovalWithReason: %v", err)
	}
	if err := st.ReopenApproval(ctx, aprID, "Send failed: 400"); err != nil {
		t.Fatalf("ReopenApproval: %v", err)
	}
	reopened, err := st.GetApproval(ctx, aprID)
	if err != nil || reopened.Status != "pending" || !strings.Contains(reopened.DecisionReason, "Send failed") {
		t.Fatalf("expected reopened pending approval, got %+v err=%v", reopened, err)
	}
	if err := st.CancelPendingApprovalsForTicket(ctx, "T1-001", "resolved elsewhere"); err != nil {
		t.Fatalf("CancelPendingApprovalsForTicket: %v", err)
	}

	// Goals CRUD + Meetings CRUD + Metrics.
	gid, err := st.UpsertGoal(ctx, Goal{Title: "Verify rails", Description: "Confirm custody rule", Priority: 10})
	if err != nil {
		t.Fatalf("UpsertGoal: %v", err)
	}
	if err := st.UpdateGoalProgress(ctx, gid, "completed", "done", time.Now().UTC()); err != nil {
		t.Fatalf("UpdateGoalProgress: %v", err)
	}
	goals, err := st.ListGoals(ctx, "completed")
	if err != nil || len(goals) != 1 {
		t.Fatalf("ListGoals: %+v err=%v", goals, err)
	}
	if err := st.UpsertMeeting(ctx, Meeting{
		UID:        "mtg-recur-1",
		Summary:    "Weekly Sync",
		MeetingURL: "https://meet.google.com/abc-defg-hij",
		StartUTC:   time.Now().UTC().Add(time.Hour),
		EndUTC:     time.Now().UTC().Add(2 * time.Hour),
		Status:     "scheduled",
		RRule:      "FREQ=WEEKLY",
	}); err != nil {
		t.Fatalf("UpsertMeeting: %v", err)
	}
	if err := st.SetMeetingBotID(ctx, "mtg-recur-1", "bot_r1"); err != nil {
		t.Fatalf("SetMeetingBotID: %v", err)
	}
	recur, err := st.ListRecurringMeetings(ctx)
	if err != nil || len(recur) != 1 || recur[0].BotID != "bot_r1" {
		t.Fatalf("ListRecurringMeetings: %+v err=%v", recur, err)
	}
	m, err := st.Metrics(ctx)
	if err != nil || m.Paused {
		t.Fatalf("Metrics: %+v err=%v", m, err)
	}
}

func TestStoreBackupToFileDynamicUsersAndEmailUnmark(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "src.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.UpsertDynamicUser(ctx, DynamicUser{
		TelegramID:  20010,
		Handle:      "@alice_dyn",
		DisplayName: "Alice Dyn",
		Email:       "alice.dyn@example.com",
		Tier:        "verified_inbound",
		Timezone:    "UTC",
		ApprovedBy:  10001,
	}); err != nil {
		t.Fatalf("UpsertDynamicUser: %v", err)
	}
	byEmail, ok, err := st.GetDynamicUserByEmail(ctx, "ALICE.DYN@example.com")
	if err != nil || !ok || byEmail.TelegramID != 20010 {
		t.Fatalf("GetDynamicUserByEmail: got=%+v ok=%v err=%v", byEmail, ok, err)
	}
	allDyn, err := st.ListDynamicUsers(ctx)
	if err != nil || len(allDyn) != 1 || allDyn[0].DisplayName != "Alice Dyn" {
		t.Fatalf("ListDynamicUsers: got=%+v err=%v", allDyn, err)
	}

	first, err := st.MarkEmailProcessed(ctx, "em_1")
	if err != nil || !first {
		t.Fatalf("MarkEmailProcessed first: %v %v", first, err)
	}
	dup, err := st.MarkEmailProcessed(ctx, "em_1")
	if err != nil || dup {
		t.Fatalf("MarkEmailProcessed dup: %v %v", dup, err)
	}
	if err := st.UnmarkEmailProcessed(ctx, "em_1"); err != nil {
		t.Fatalf("UnmarkEmailProcessed: %v", err)
	}
	retry, err := st.MarkEmailProcessed(ctx, "em_1")
	if err != nil || !retry {
		t.Fatalf("MarkEmailProcessed after unmark: %v %v", retry, err)
	}

	snapPath := filepath.Join(t.TempDir(), "backup.db")
	if err := st.BackupToFile(ctx, snapPath); err != nil {
		t.Fatalf("BackupToFile: %v", err)
	}
	restored, err := Open(snapPath)
	if err != nil {
		t.Fatalf("Open restored snapshot: %v", err)
	}
	t.Cleanup(func() { _ = restored.Close() })
	restoredUsers, err := restored.ListDynamicUsers(ctx)
	if err != nil || len(restoredUsers) != 1 || restoredUsers[0].TelegramID != 20010 {
		t.Fatalf("expected dynamic user preserved in hot backup, got %+v err=%v", restoredUsers, err)
	}
}
