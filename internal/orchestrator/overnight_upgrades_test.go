package orchestrator

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

type fakeCloudRunFeedbackAndBackup struct {
	dispatched []cloudrun.JobRequest
	results    map[string][]byte
	uploads    map[string][]byte
}

func (f *fakeCloudRunFeedbackAndBackup) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatched = append(f.dispatched, req)
	taskID := "task_pr_001"
	return cloudrun.Execution{
		TaskID:       taskID,
		Name:         "projects/acme/locations/us-west1/jobs/worker/executions/exec-pr-1",
		Kind:         req.Kind,
		ResultGCSURI: "gs://acme-bucket/worker-results/" + taskID + ".json",
	}, nil
}

func (f *fakeCloudRunFeedbackAndBackup) ReadGCSResult(_ context.Context, gsURI string) ([]byte, error) {
	if data, ok := f.results[gsURI]; ok {
		return data, nil
	}
	return nil, os.ErrNotExist
}

func (f *fakeCloudRunFeedbackAndBackup) UploadGCSObject(_ context.Context, objectPath, _ string, data []byte) (string, error) {
	if f.uploads == nil {
		f.uploads = make(map[string][]byte)
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	f.uploads[objectPath] = cp
	return "gs://acme-bucket/" + objectPath, nil
}

type fakeRosterTG struct {
	fakeTG
	memberships map[int64]map[int64]bool
	calls       int
}

func (f *fakeRosterTG) IsChatMember(_ context.Context, chatID, userID int64) (bool, error) {
	f.calls++
	if m, ok := f.memberships[chatID]; ok {
		return m[userID], nil
	}
	return false, nil
}

type captureRosterRouter struct {
	TemplateSynthesizer
	lastReq GroupRouteRequest
}

func (c *captureRosterRouter) RouteGroupRecap(_ context.Context, req GroupRouteRequest, _ int) (GroupRouteResult, error) {
	c.lastReq = req
	return GroupRouteResult{
		ChatID:    -99020,
		Rationale: "Exact match with live group members.",
		Message:   "<b>Recap</b>\nSummary ready.",
	}, nil
}

func TestRecordOpenOpinionReconciliation(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "record_open.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	book := &fakeBookClient{}
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, GhostBook: book})
	ctx := context.Background()

	metaBytes, _ := json.Marshal(OpinionReconciliationMeta{
		Topic:       "Phase 1 Market Wedge Scope",
		Chapter:     "02-thesis",
		PositionA:   "Expand into mass-affluent retail channels.",
		SourceA:     "HQ Executive Feedback",
		UserA:       "Alice Smith",
		PositionB:   "Stay strictly scoped to institutional UHNW MFOs.",
		SourceB:     "Master Book Chapter 2",
		UserB:       "Bob Jones",
		Synthesis:   "Keep Phase 1 focused while tracking long-term bridge.",
		AskQuestion: "Should Phase 1 remain UHNW-only or add a retail bridge?",
		SourceRef:   "telegram_group_digest chat:-1",
	})
	aprID, err := st.CreateApproval(ctx, store.Approval{
		Kind:         "opinion_reconciliation",
		TicketID:     "conflict:phase-1-market-wedge",
		Body:         "Keep Phase 1 focused while tracking long-term bridge.",
		MetadataJSON: string(metaBytes),
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}

	decided, err := orch.ResolveOpinionReconciliation(ctx, aprID, "record_open", "", "escalate to leadership sync", 10001)
	if err != nil {
		t.Fatalf("ResolveOpinionReconciliation record_open: %v", err)
	}
	if decided.Status != "approved" || !strings.Contains(decided.DecisionReason, "choice=record_open") {
		t.Fatalf("unexpected decided approval: %+v", decided)
	}
	patched := book.patches["02-thesis"]
	if !strings.Contains(patched, "Open Alignment Question: Phase 1 Market Wedge Scope") ||
		!strings.Contains(patched, "Position A, HQ Executive Feedback") ||
		!strings.Contains(patched, "Position B, Master Book Chapter 2") {
		t.Fatalf("expected neutral open alignment doc patched to chapter, got: %q", patched)
	}
	tickets, err := st.ListAllTickets(ctx)
	if err != nil {
		t.Fatalf("ListAllTickets: %v", err)
	}
	foundOpen := false
	for _, tk := range tickets {
		if tk.Status == "open" && strings.Contains(tk.Title, "Phase 1 Market Wedge Scope") {
			foundOpen = true
		}
	}
	if !foundOpen {
		t.Fatalf("expected open /board ticket created for unresolved conflict, got %+v", tickets)
	}
}

func TestCloudRunPRFeedbackLoopAndDailySQLiteBackup(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/demo-v0"}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "pr_feedback.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	cr := &fakeCloudRunFeedbackAndBackup{results: make(map[string][]byte)}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, CloudRun: cr})
	ctx := context.Background()

	prMeta, _ := json.Marshal(selfImprovePRMeta{
		Repo:          "acme/demo-v0",
		Title:         "Add wire validation banner",
		TriggerSource: "Master Book commit abc",
		MinScore:      0.90,
		AvgScore:      0.92,
	})
	aprID, err := st.CreateApproval(ctx, store.Approval{
		Kind:         "self_improve_pr",
		TargetUserID: 10001,
		TicketID:     "improve:acme/demo-v0",
		Body:         "Add wire validation banner with unit tests.",
		MetadataJSON: string(prMeta),
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	if _, err := orch.ReviewApproval(ctx, aprID, "approve", "", "", 10001); err != nil {
		t.Fatalf("approve self_improve_pr: %v", err)
	}

	// Still running -> 0 completed.
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	if n := orch.ReconcileCloudRunPRJobs(ctx, t0); n != 0 {
		t.Fatalf("expected 0 completed while GCS object missing, got %d", n)
	}

	// Worker writes GCS result with PR URL -> reconciler notifies admin with clickable PR link!
	cr.results["gs://acme-bucket/worker-results/task_pr_001.json"] = []byte(`{"status":"ok","summary":"All tests green. Opened https://github.com/acme/demo-v0/pull/42"}`)
	if n := orch.ReconcileCloudRunPRJobs(ctx, t0.Add(5*time.Minute)); n != 1 {
		t.Fatalf("expected 1 completed PR job, got %d", n)
	}
	lastMsg := tg.sent[len(tg.sent)-1].Text
	if !strings.Contains(lastMsg, "PR Worker Finished") || !strings.Contains(lastMsg, "https://github.com/acme/demo-v0/pull/42") {
		t.Fatalf("expected admin notification with clickable GitHub PR URL, got %q", lastMsg)
	}
	// Completed Draft PR also surfaces a draft_pr_review card in the top dashboard inbox.
	pendingReviews, err := st.ListApprovals(ctx, "pending", 10)
	if err != nil {
		t.Fatalf("ListApprovals: %v", err)
	}
	foundDraftCard := false
	for _, a := range pendingReviews {
		if a.Kind == "draft_pr_review" && strings.Contains(a.MetadataJSON, "https://github.com/acme/demo-v0/pull/42") {
			foundDraftCard = true
		}
	}
	if !foundDraftCard {
		t.Fatalf("expected pending draft_pr_review card on dashboard inbox, got %+v", pendingReviews)
	}
	// Second tick does not duplicate notification.
	if n := orch.ReconcileCloudRunPRJobs(ctx, t0.Add(10*time.Minute)); n != 0 {
		t.Fatalf("expected 0 completed on second tick after drain, got %d", n)
	}

	// Daily SQLite VACUUM INTO backup uploads valid gzipped SQLite header once per UTC day.
	uri, err := orch.MaybeBackupDatabaseToGCS(ctx, t0)
	if err != nil {
		t.Fatalf("MaybeBackupDatabaseToGCS: %v", err)
	}
	if !strings.Contains(uri, "backups/"+wl.TeamID+"/ghostteam-2026-12-17.db.gz") {
		t.Fatalf("unexpected backup URI: %q", uri)
	}
	gzData := cr.uploads["backups/"+wl.TeamID+"/ghostteam-2026-12-17.db.gz"]
	gzr, err := gzip.NewReader(bytes.NewReader(gzData))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	rawDB, err := io.ReadAll(gzr)
	_ = gzr.Close()
	if err != nil || !strings.HasPrefix(string(rawDB), "SQLite format 3\x00") {
		t.Fatalf("expected valid SQLite header inside gzipped backup, got len=%d err=%v", len(rawDB), err)
	}
	// Second backup call same day is a no-op.
	if uri2, err := orch.MaybeBackupDatabaseToGCS(ctx, t0.Add(2*time.Hour)); err != nil || uri2 != "" {
		t.Fatalf("expected second same-day backup to skip, got uri=%q err=%v", uri2, err)
	}
}

func TestLiveTelegramGroupRosterRefreshAndRoutingInjection(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -99010, Name: "Core Group", Mode: config.ModeApprovalGatedPost, Audience: "General"},
		{ChatID: -99020, Name: "SF Working Group", Mode: config.ModeApprovalGatedPost, Audience: "SF"},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "roster.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	rtg := &fakeRosterTG{
		fakeTG: fakeTG{pol: pol, store: st},
		memberships: map[int64]map[int64]bool{
			-99010: {10001: true},
			-99020: {10001: true, 10002: true, 10003: true},
		},
	}
	router := &captureRosterRouter{}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: rtg, Synthesizer: router})
	ctx := context.Background()

	t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	if n := orch.RefreshGroupRosters(ctx, t0); n != 2 {
		t.Fatalf("expected 2 groups refreshed, got %d", n)
	}
	callsAfterFirst := rtg.calls
	// Calling again within 6h uses cache with zero Telegram API calls.
	if n := orch.RefreshGroupRosters(ctx, t0.Add(2*time.Hour)); n != 0 || rtg.calls != callsAfterFirst {
		t.Fatalf("expected 6h cache hit with 0 extra calls, got n=%d calls=%d->%d", n, callsAfterFirst, rtg.calls)
	}

	_ = orch.draftGroupRecap(ctx, "meeting_recap", "Discovery Call", []string{"Alice Smith", "Bob Jones"}, "Call notes", "https://book.example.com/chapters/b1", "")
	if len(router.lastReq.GroupMembers[-99020]) != 3 {
		t.Fatalf("expected live 3-member roster injected into GroupRouteRequest for -99020, got %+v", router.lastReq.GroupMembers)
	}
}

type failingSendTG struct {
	fakeTG
	failErr error
}

func (f *failingSendTG) SendMessage(ctx context.Context, req policy.TelegramRequest, markup *telegram.InlineKeyboardMarkup) (policy.Decision, error) {
	if f.failErr != nil {
		return policy.Decision{Allow: true}, f.failErr
	}
	return f.fakeTG.SendMessage(ctx, req, markup)
}

// TestGroupRecapCharacterLimitInvariantAndSendRollback locks two real production regressions:
// 1) A rich 1,800-char 5-link HTML group recap must pass BOTH draft generation AND policy.Engine approval.
// 2) Any Telegram send failure must roll the approval cleanly back to pending via ReopenApproval.
func TestGroupRecapCharacterLimitInvariantAndSendRollback(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -99020, Name: "Working Group SF", Mode: config.ModeApprovalGatedPost, Audience: "SF execution team"},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "limit_rollback.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	ftg := &failingSendTG{
		fakeTG:  fakeTG{pol: pol, store: st},
		failErr: os.ErrDeadlineExceeded,
	}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: ftg})
	ctx := context.Background()

	richHTML := "<b>Acme Engineering Discovery Call Summary</b>\n<i>Dec 16, Team Sync</i>\n\n" +
		strings.Repeat("Detailed findings covering 50~60% latency reduction and 2~3% p99 tail headroom improvements. ", 16) +
		"\n\n<b>Master Book Updates</b>\n<blockquote>" +
		"• <a href=\"https://book.example.com/chapters/briefing-1\">Briefing</a>\n" +
		"• <a href=\"https://book.example.com/chapters/03-gtm#wedge\">Chapter 3</a>\n" +
		"• <a href=\"https://book.example.com/chapters/04-rails#pb\">Chapter 4</a>\n" +
		"• <a href=\"https://book.example.com/chapters/05-shelf#deals\">Chapter 5</a>\n" +
		"• <a href=\"https://book.example.com/chapters/13-sg#playbook\">Chapter 13</a></blockquote>"
	if len(richHTML) < 1600 || len(richHTML) > 3500 {
		t.Fatalf("test fixture must sit between 1600 and 3500 chars to catch 1200-char policy drift, got %d", len(richHTML))
	}

	aprID, err := st.CreateApproval(ctx, store.Approval{
		Kind:         "group_post",
		TargetUserID: -99020,
		Body:         richHTML,
		MetadataJSON: `{"group_name":"Working Group SF"}`,
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}

	// 1. Simulated Telegram error MUST roll approval back to pending (never lost as approved).
	if _, err := orch.ReviewGroupPostApproval(ctx, aprID, "approve", "", -99020, "", 10001); err == nil {
		t.Fatal("expected error on simulated Telegram failure")
	}
	afterFail, err := st.GetApproval(ctx, aprID)
	if err != nil || afterFail.Status != "pending" {
		t.Fatalf("expected failed send rolled back to pending, got %+v err=%v", afterFail, err)
	}

	// 2. Once Telegram succeeds, the 1,800-char rich HTML recap MUST pass real policy.Engine and send cleanly.
	ftg.failErr = nil
	decided, err := orch.ReviewGroupPostApproval(ctx, aprID, "approve", "", -99020, "", 10001)
	if err != nil || decided.Status != "approved" {
		t.Fatalf("expected rich 1,800-char HTML group recap approved through real policy.Engine, got decided=%+v err=%v", decided, err)
	}
	if len(ftg.sent) != 1 || ftg.sent[0].ChatID != -99020 || ftg.sent[0].ParseMode != "HTML" {
		t.Fatalf("expected 1 HTML group message sent to -99020, got %+v", ftg.sent)
	}
}
