package orchestrator

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/email"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

type fakeTG struct {
	pol         *policy.Engine
	store       *store.Store
	sent        []policy.TelegramRequest
	markups     []*telegram.InlineKeyboardMarkup
	edits       []string
	editMarkups []*telegram.InlineKeyboardMarkup
	acks        []string
	files       map[string][]byte
	sendErr     error
	onAck       func()
	onEdit      func()
}

func (f *fakeTG) EditMessageText(_ context.Context, _, _ int64, text, _ string, markup *telegram.InlineKeyboardMarkup) error {
	f.edits = append(f.edits, text)
	f.editMarkups = append(f.editMarkups, markup)
	if f.onEdit != nil {
		f.onEdit()
	}
	return nil
}

func (f *fakeTG) DownloadFile(_ context.Context, fileID string) ([]byte, string, error) {
	if data, ok := f.files[fileID]; ok {
		return data, "audio/ogg", nil
	}
	return []byte("OggS-default"), "audio/ogg", nil
}

func (f *fakeTG) SendMessage(ctx context.Context, req policy.TelegramRequest, markup *telegram.InlineKeyboardMarkup) (policy.Decision, error) {
	dec, err := f.pol.CheckTelegramSend(ctx, req)
	if err != nil {
		return dec, err
	}
	if dec.Allow {
		if f.sendErr != nil {
			return dec, f.sendErr
		}
		f.sent = append(f.sent, req)
		f.markups = append(f.markups, markup)
		if req.Kind == policy.KindProactiveQuestion && dec.DayKey != "" {
			_ = f.store.RecordOutbound(ctx, req.ChatID, "telegram", string(req.Kind), dec.DayKey)
		}
	}
	return dec, nil
}

func (f *fakeTG) AnswerCallback(_ context.Context, _, text string) error {
	f.acks = append(f.acks, text)
	if f.onAck != nil {
		f.onAck()
	}
	return nil
}

type fakeMail struct {
	pol  *policy.Engine
	sent []policy.EmailRequest
}

func (f *fakeMail) SendReply(ctx context.Context, req policy.EmailRequest) (policy.Decision, error) {
	dec, err := f.pol.CheckEmailSend(ctx, req)
	if err != nil {
		return dec, err
	}
	if dec.Allow {
		f.sent = append(f.sent, req)
	}
	return dec, nil
}

func setupOrchestrator(t *testing.T) (*Orchestrator, *store.Store, *fakeTG, *fakeMail) {
	t.Helper()
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "orch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	mail := &fakeMail{pol: pol}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		Email:     mail,
	})
	return orch, st, tg, mail
}

func TestEndToEndPilotWorkflows(t *testing.T) {
	orch, st, tg, mail := setupOrchestrator(t)
	ctx := context.Background()

	// 1. Seed gaps.
	n, err := orch.SeedInitialGaps(ctx)
	if err != nil || n != 1 {
		t.Fatalf("expected 1 seeded gap, got n=%d err=%v", n, err)
	}

	// 2. Silent group message is stored and generates ZERO outbound messages.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: -1001000001, Type: "supergroup"},
			From: &telegram.User{ID: 10002},
			Text: "Discussing settlement rail constraints",
		},
	}); err != nil {
		t.Fatalf("HandleTelegramUpdate group: %v", err)
	}
	if len(tg.sent) != 0 {
		t.Fatalf("expected 0 outbound messages for silent group, got %d", len(tg.sent))
	}

	// 3. Proactive question to executive (10002) queues admin approval first.
	status, err := orch.DispatchGapQuestion(ctx, "T1-001", 10002)
	if err != nil || !strings.HasPrefix(status, "queued_approval:") {
		t.Fatalf("expected queued_approval, got status=%q err=%v", status, err)
	}
	aprID := strings.TrimPrefix(status, "queued_approval:")

	// Admin approves via callback -> dispatches to 10002 and logs trajectory.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:   "cb_1",
			From: telegram.User{ID: 10001},
			Data: "approve:" + aprID,
		},
	}); err != nil {
		t.Fatalf("HandleTelegramUpdate approve: %v", err)
	}
	foundToBob := false
	for _, m := range tg.sent {
		if m.ChatID == 10002 {
			foundToBob = true
		}
	}
	if !foundToBob {
		t.Fatal("expected approved proactive DM sent to 10002")
	}

	// 4. Natural-language Korean holiday snooze pauses proactive DMs.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: 10002, Type: "private"},
			From: &telegram.User{ID: 10002},
			Text: "나 휴가 갈 거니까 2주 동안 조용히 해줘",
		},
	}); err != nil {
		t.Fatalf("HandleTelegramUpdate snooze: %v", err)
	}
	_, snoozed, _ := st.SnoozeUntil(ctx, 10002)
	if !snoozed {
		t.Fatal("expected user 10002 snoozed after holiday message")
	}

	// 5. Contradiction trigger halts auto-write and escalates to admin.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: 10003, Type: "private"},
			From: &telegram.User{ID: 10003},
			Text: "PB 등록 필수라서 외부 송금이 막힌다",
		},
	}); err != nil {
		t.Fatalf("HandleTelegramUpdate conflict: %v", err)
	}

	// 6. Inbound internal email generates <=300-char 3-line summary reply,
	// while automated no-reply notifications are archived silently with ZERO replies or drafts.
	if err := orch.HandleInboundEmail(ctx, email.InboundEmail{
		From:    "Otter.ai <no-reply@otter.ai>",
		Subject: "Alice shared meeting notes",
		Text:    "Automated share notification.",
	}); err != nil {
		t.Fatalf("HandleInboundEmail no-reply: %v", err)
	}
	if len(mail.sent) != 0 {
		t.Fatalf("expected 0 replies to no-reply sender, got %d", len(mail.sent))
	}
	if err := orch.HandleInboundEmail(ctx, email.InboundEmail{
		From:        "alice@example.com",
		Subject:     "Fwd: Regulatory Memo",
		Text:        "Attached review notes.",
		Attachments: []email.Attachment{{Filename: "memo.pdf"}},
	}); err != nil {
		t.Fatalf("HandleInboundEmail: %v", err)
	}
	if len(mail.sent) != 1 {
		t.Fatalf("expected 1 email reply, got %d", len(mail.sent))
	}

	// 7. Admin /pause activates kill switch immediately.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: 10001, Type: "private"},
			From: &telegram.User{ID: 10001},
			Text: "/pause",
		},
	}); err != nil {
		t.Fatalf("HandleTelegramUpdate /pause: %v", err)
	}
	paused, _ := st.IsPaused(ctx)
	if !paused {
		t.Fatal("expected system paused after /pause")
	}
}

type fakeVoiceSynthesizer struct {
	TemplateSynthesizer
	transcripts map[string]string
}

func (f fakeVoiceSynthesizer) TranscribeVoice(_ context.Context, audio []byte, _ string) (string, error) {
	if t, ok := f.transcripts[string(audio)]; ok {
		return t, nil
	}
	return "normal update", nil
}

func TestVoiceNoteDownloadTranscribeSnoozeAndConflict(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "voice_orch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{
		pol:   pol,
		store: st,
		files: map[string][]byte{
			"voice_snooze_20s":   []byte("ogg-snooze"),
			"voice_conflict_20s": []byte("ogg-conflict"),
		},
	}
	mail := &fakeMail{pol: pol}
	synth := fakeVoiceSynthesizer{
		TemplateSynthesizer: TemplateSynthesizer{BookURL: wl.GhostbookURL},
		transcripts: map[string]string{
			"ogg-snooze":   "다음 주 휴가라서 2주 동안 알림 꺼줘",
			"ogg-conflict": "PB 등록 필수라서 외부 송금이 막힌다",
		},
	}
	wl.DomainInvariants = append(wl.DomainInvariants, config.DomainInvariant{
		ID:             "kr_direct_wire",
		Name:           "Korean Direct Wire Rule",
		Rule:           "Do not require mandatory pre-registration that blocks external wires.",
		TriggerPhrases: []string{"pb 등록 필수", "외부 송금이 막힌다"},
	})
	orch := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Policy:      pol,
		Telegram:    tg,
		Email:       mail,
		Synthesizer: synth,
	})
	ctx := context.Background()

	// 1. Voice note in silent group stays 100% silent.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat:  telegram.Chat{ID: -1001000001, Type: "supergroup"},
			From:  &telegram.User{ID: 10002},
			Voice: &telegram.Voice{FileID: "voice_conflict_20s", Duration: 20, MimeType: "audio/ogg"},
		},
	}); err != nil {
		t.Fatalf("silent group voice: %v", err)
	}
	if len(tg.sent) != 0 {
		t.Fatalf("expected 0 outbound messages for silent group voice note, got %d", len(tg.sent))
	}

	// 2. Voice note DM with Korean holiday snooze pauses proactive DMs.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat:  telegram.Chat{ID: 10002, Type: "private"},
			From:  &telegram.User{ID: 10002},
			Voice: &telegram.Voice{FileID: "voice_snooze_20s", Duration: 20, MimeType: "audio/ogg"},
		},
	}); err != nil {
		t.Fatalf("dm snooze voice: %v", err)
	}
	_, snoozed, _ := st.SnoozeUntil(ctx, 10002)
	if !snoozed {
		t.Fatal("expected user 10002 snoozed from voice note transcript")
	}

	// 3. Voice note DM with contradiction escalates to pilot_admin approval queue.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat:  telegram.Chat{ID: 10003, Type: "private"},
			From:  &telegram.User{ID: 10003},
			Voice: &telegram.Voice{FileID: "voice_conflict_20s", Duration: 20, MimeType: "audio/ogg"},
		},
	}); err != nil {
		t.Fatalf("dm conflict voice: %v", err)
	}
	metrics, err := st.Metrics(ctx)
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	if metrics.PendingApprovals != 1 {
		t.Fatalf("expected 1 pending conflict approval from voice note, got %d", metrics.PendingApprovals)
	}
}

type fakeBookClient struct {
	searches []string
	patches  map[string]string
}

func (f *fakeBookClient) Search(_ context.Context, query string) (string, error) {
	f.searches = append(f.searches, query)
	return `{"matches":[]}`, nil
}

func (f *fakeBookClient) TableOfContents(_ context.Context) (string, error) { return "", nil }

func (f *fakeBookClient) ReadChapter(_ context.Context, slug string) (string, error) {
	return f.patches[slug], nil
}

func (f *fakeBookClient) PatchChapter(_ context.Context, slug, _, content string) error {
	if f.patches == nil {
		f.patches = make(map[string]string)
	}
	f.patches[slug] = content
	return nil
}

func (f *fakeBookClient) PatchChapterSurgical(_ context.Context, slug, _, _, _, newText string) error {
	if f.patches == nil {
		f.patches = make(map[string]string)
	}
	f.patches[slug] = newText
	return nil
}

type fakeBuilderWorker struct {
	failPrepare bool
	autoDeploy  bool
	deployed    []string
	verified    []string
}

func (f *fakeBuilderWorker) AutoDeployEnabled() bool {
	return f.autoDeploy
}

func (f *fakeBuilderWorker) PrepareStagingBranch(_ context.Context, req builder.ProposalRequest) (builder.ProposalResult, error) {
	if f.failPrepare {
		return builder.ProposalResult{
			TicketID:   req.TicketID,
			BranchName: req.BranchName,
			TargetHost: req.TargetHost,
			FailedGate: "verify:e2e",
		}, builder.ErrVerificationGateFailed
	}
	return builder.ProposalResult{
		TicketID:          req.TicketID,
		BranchName:        req.BranchName,
		TargetHost:        req.TargetHost,
		PRNumber:          7,
		PRAutoApproved:    f.autoDeploy,
		Passed:            true,
		ReadyForPromotion: true,
		GateResults: []builder.GateResult{
			{Name: "eval:fast", Passed: true},
			{Name: "check:coverage", Passed: true},
			{Name: "verify:e2e", Passed: true},
			{Name: "audit:ui", Passed: true},
		},
	}, nil
}

func (f *fakeBuilderWorker) DeployStaging(_ context.Context, branchName, targetHost string) error {
	f.deployed = append(f.deployed, branchName+"@"+targetHost)
	return nil
}

func (f *fakeBuilderWorker) VerifyStagingLive(_ context.Context, branchName, targetHost string) (builder.PostDeployResult, error) {
	f.verified = append(f.verified, branchName+"@"+targetHost)
	return builder.PostDeployResult{
		BranchName: branchName,
		TargetHost: targetHost,
		Passed:     true,
		LivePassed: true,
		SoakPassed: true,
	}, nil
}

func TestColleagueOTPOnboardingBoardSyncCitedPatchAndStagingPromotion(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "phase2_orch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	mail := &fakeMail{pol: pol}
	book := &fakeBookClient{}
	bld := &fakeBuilderWorker{}

	orch := New(Dependencies{
		Whitelist:    wl,
		Store:        st,
		Policy:       pol,
		Telegram:     tg,
		Email:        mail,
		GhostBook:    book,
		Builder:      bld,
		OTPGenerator: func() (string, error) { return "482910", nil },
	})
	ctx := context.Background()
	if _, err := orch.SeedInitialGaps(ctx); err != nil {
		t.Fatalf("SeedInitialGaps: %v", err)
	}

	// 1. Unlisted external domain is ignored silently (zero email, zero Telegram).
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: 30001, Type: "private"},
			From: &telegram.User{ID: 30001, FirstName: "Stranger"},
			Text: "/start stranger@outside.org",
		},
	}); err != nil {
		t.Fatalf("external onboarding ignored: %v", err)
	}
	if len(mail.sent) != 0 || len(tg.sent) != 0 {
		t.Fatalf("expected zero outbound for non-allowlisted domain, mail=%d tg=%d", len(mail.sent), len(tg.sent))
	}

	// 2. 20-second colleague onboarding: corporate email -> 6-digit OTP -> approver one-tap confirmation.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: 30002, Type: "private"},
			From: &telegram.User{ID: 30002, FirstName: "Dana", Username: "dana_new"},
			Text: "/onboard dana@example.com",
		},
	}); err != nil {
		t.Fatalf("corporate onboarding start: %v", err)
	}
	if len(mail.sent) != 1 || !strings.Contains(mail.sent[0].Body, "482910") {
		t.Fatalf("expected 6-digit OTP email sent, got %+v", mail.sent)
	}

	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: 30002, Type: "private"},
			From: &telegram.User{ID: 30002, FirstName: "Dana"},
			Text: "482910",
		},
	}); err != nil {
		t.Fatalf("OTP verify: %v", err)
	}

	// Find approval ID sent to admin (10001).
	var onbAprID string
	for _, m := range tg.sent {
		if m.ChatID == 10001 && strings.Contains(m.Text, "[Approval apr_") {
			start := strings.Index(m.Text, "apr_")
			end := strings.Index(m.Text[start:], "]")
			onbAprID = m.Text[start : start+end]
		}
	}
	if onbAprID == "" {
		t.Fatalf("expected onboarding approval notification to admin, got %+v", tg.sent)
	}

	// Existing proactive_pilot approver (10002) taps Approve -> colleague persisted as verified_inbound.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:   "cb_onb",
			From: telegram.User{ID: 10002},
			Data: "approve:" + onbAprID,
		},
	}); err != nil {
		t.Fatalf("approve onboarding: %v", err)
	}
	du, found, err := st.GetDynamicUser(ctx, 30002)
	if err != nil || !found || du.Tier != string(config.TierVerifiedIn) {
		t.Fatalf("expected onboarded dynamic user verified_inbound, got du=%+v found=%v err=%v", du, found, err)
	}

	// 3. Cited chapter patch halts on invariant conflict without touching GhostBook.
	alice, _ := wl.LookupUser(10001)
	status, err := orch.ApplyCitedPatch(ctx, alice, "T1-001", "04-rails", "Telegram DM", "custody required before any wire")
	if err != nil || status != "conflict_halted" {
		t.Fatalf("expected conflict_halted, got status=%q err=%v", status, err)
	}
	if _, patched := book.patches["04-rails"]; patched {
		t.Fatal("contradictory patch must never write to GhostBook")
	}

	// Valid cited patch writes chapter and syncs /board.
	status, err = orch.ApplyCitedPatch(ctx, alice, "T1-001", "04-rails", "Email reply Dec 16", "Direct wire transfers are supported without pre-registration.")
	if err != nil || status != "patched" {
		t.Fatalf("expected patched, got status=%q err=%v", status, err)
	}
	if !strings.Contains(book.patches["04-rails"], "Source: Email reply Dec 16") {
		t.Fatalf("expected cited patch content, got %q", book.patches["04-rails"])
	}
	if !strings.Contains(book.patches["board"], "T1-001") || !strings.Contains(book.patches["board"], "resolved") {
		t.Fatalf("expected synced /board chapter with T1-001 resolved, got %q", book.patches["board"])
	}

	// 4. Builder staging proposal queues admin approval and deploys only after pilot_admin approval.
	stgStatus, _, err := orch.PrepareStagingProposal(ctx, builder.ProposalRequest{
		TicketID:   "T1-001",
		BranchName: "staging/t1-001",
		TargetHost: "staging.example.com",
	})
	if err != nil || !strings.HasPrefix(stgStatus, "queued_approval:") {
		t.Fatalf("expected queued_approval for staging promotion, got %q err=%v", stgStatus, err)
	}
	stgAprID := strings.TrimPrefix(stgStatus, "queued_approval:")
	if len(bld.deployed) != 0 {
		t.Fatal("staging deploy must wait for admin approval")
	}
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:   "cb_stg",
			From: telegram.User{ID: 10001},
			Data: "approve:" + stgAprID,
		},
	}); err != nil {
		t.Fatalf("approve staging promotion: %v", err)
	}
	if len(bld.deployed) != 1 || bld.deployed[0] != "staging/t1-001@staging.example.com" {
		t.Fatalf("expected staging deploy executed after approval, got %v", bld.deployed)
	}
	if len(bld.verified) != 1 || bld.verified[0] != "staging/t1-001@staging.example.com" {
		t.Fatalf("expected live and soak verification executed after staging deploy, got %v", bld.verified)
	}

	// 5. Autonomous staging mode auto-deploys and runs live+soak without manual approval,
	// while still obeying global /pause fail-closed.
	bld.autoDeploy = true
	autoStatus, _, err := orch.PrepareStagingProposal(ctx, builder.ProposalRequest{
		TicketID:   "T1-001",
		BranchName: "staging/t1-auto",
		TargetHost: "staging.example.com",
	})
	if err != nil || autoStatus != "auto_deployed_and_verified" {
		t.Fatalf("expected auto_deployed_and_verified, got %q err=%v", autoStatus, err)
	}
	if len(bld.deployed) != 2 || len(bld.verified) != 2 {
		t.Fatalf("expected autonomous deploy+live+soak executed, deployed=%v verified=%v", bld.deployed, bld.verified)
	}

	if err := st.SetPaused(ctx, true, "admin_stop"); err != nil {
		t.Fatalf("SetPaused: %v", err)
	}
	if _, _, err := orch.PrepareStagingProposal(ctx, builder.ProposalRequest{
		TicketID:   "T1-001",
		BranchName: "staging/t1-paused",
		TargetHost: "staging.example.com",
	}); !errors.Is(err, policy.ErrSystemPaused) {
		t.Fatalf("expected ErrSystemPaused to block autonomous staging deploy, got %v", err)
	}
}

func TestIMIPCalendarInviteAutoRSVPExternalHoldAndCancel(t *testing.T) {
	orch, st, tg, mail := setupOrchestrator(t)
	ctx := context.Background()

	internalICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"METHOD:REQUEST",
		"BEGIN:VEVENT",
		"UID:mtg-internal-001@example.com",
		"SEQUENCE:0",
		"DTSTART:20991218T180000Z",
		"DTEND:20991218T183000Z",
		"SUMMARY:Weekly Sync",
		"DESCRIPTION:Google Meet https://meet.google.com/xyz-abcd-efg",
		"ORGANIZER:mailto:alice@example.com",
		"ATTENDEE:mailto:desk@example.com",
		"END:VEVENT",
		"END:VCALENDAR",
	}, "\r\n")

	// 1. Internal invite auto-accepts with METHOD:REPLY .ics attachment and shows in feed.
	if err := orch.HandleInboundEmail(ctx, email.InboundEmail{
		From:    "alice@example.com",
		Subject: "Invitation: Weekly Sync",
		Attachments: []email.Attachment{
			{
				Filename:    "invite.ics",
				ContentType: "text/calendar; method=REQUEST",
				Content:     base64.StdEncoding.EncodeToString([]byte(internalICS)),
			},
		},
	}); err != nil {
		t.Fatalf("HandleInboundEmail internal ICS: %v", err)
	}
	if len(mail.sent) != 1 || !mail.sent[0].CalendarRSVP || len(mail.sent[0].Attachments) != 1 {
		t.Fatalf("expected 1 iMIP RSVP email with .ics attachment, got %+v", mail.sent)
	}
	decodedReply, err := base64.StdEncoding.DecodeString(mail.sent[0].Attachments[0].ContentBase64)
	if err != nil || !strings.Contains(string(decodedReply), "METHOD:REPLY") || !strings.Contains(string(decodedReply), "PARTSTAT=ACCEPTED") {
		t.Fatalf("invalid METHOD:REPLY ICS attachment: %q err=%v", string(decodedReply), err)
	}
	mtg, err := st.GetMeeting(ctx, "mtg-internal-001@example.com")
	if err != nil || mtg.Status != "scheduled" || mtg.MeetingURL != "https://meet.google.com/xyz-abcd-efg" {
		t.Fatalf("unexpected persisted meeting: %+v err=%v", mtg, err)
	}
	feed, err := orch.RenderCalendarFeed(ctx)
	if err != nil || !strings.Contains(feed, "mtg-internal-001@example.com") {
		t.Fatalf("expected meeting in calendar feed: %q err=%v", feed, err)
	}

	// 2. External domain calendar invite also auto-accepts with METHOD:REPLY .ics RSVP.
	extICS := strings.ReplaceAll(internalICS, "mtg-internal-001@example.com", "mtg-ext-002@outside.org")
	extICS = strings.ReplaceAll(extICS, "alice@example.com", "vendor@outside.org")
	if err := orch.HandleInboundEmail(ctx, email.InboundEmail{
		From:    "vendor@outside.org",
		Subject: "External Intro",
		Text:    extICS,
	}); err != nil {
		t.Fatalf("HandleInboundEmail external ICS: %v", err)
	}
	if len(mail.sent) != 2 {
		t.Fatalf("external invite should auto-RSVP, got %d sent emails", len(mail.sent))
	}
	extMtg, err := st.GetMeeting(ctx, "mtg-ext-002@outside.org")
	if err != nil || extMtg.Status != "scheduled" || extMtg.RSVPStatus != "ACCEPTED" {
		t.Fatalf("expected external meeting scheduled and ACCEPTED, got %+v err=%v", extMtg, err)
	}
	_ = tg

	// 3. METHOD:CANCEL cancels the meeting and drops it from scheduled feed.
	cancelICS := strings.ReplaceAll(internalICS, "METHOD:REQUEST", "METHOD:CANCEL")
	if err := orch.HandleInboundEmail(ctx, email.InboundEmail{
		From:    "alice@example.com",
		Subject: "Canceled: Weekly Sync",
		Text:    cancelICS,
	}); err != nil {
		t.Fatalf("HandleInboundEmail cancel ICS: %v", err)
	}
	cancelled, _ := st.GetMeeting(ctx, "mtg-internal-001@example.com")
	if cancelled.Status != "cancelled" {
		t.Fatalf("expected cancelled meeting, got %+v", cancelled)
	}
	feedAfter, _ := orch.RenderCalendarFeed(ctx)
	if strings.Contains(feedAfter, "mtg-internal-001@example.com") {
		t.Fatalf("cancelled meeting must not appear in scheduled feed: %q", feedAfter)
	}
}

type fakeRecallClient struct {
	created   []recall.BotRequest
	deleted   []string
	media     map[string][]byte
	artifacts map[string]recall.WebhookEvent
}

func (f *fakeRecallClient) CreateBot(_ context.Context, req recall.BotRequest) (recall.Bot, error) {
	f.created = append(f.created, req)
	return recall.Bot{ID: "bot_test_001"}, nil
}

func (f *fakeRecallClient) DeleteBot(_ context.Context, botID string) error {
	f.deleted = append(f.deleted, botID)
	return nil
}

func (f *fakeRecallClient) FetchTranscript(_ context.Context, _ string) (string, map[string]string, error) {
	return "", nil, nil
}

func (f *fakeRecallClient) FetchArtifacts(_ context.Context, botID string) (recall.WebhookEvent, error) {
	if ev, ok := f.artifacts[botID]; ok {
		return ev, nil
	}
	return recall.WebhookEvent{BotID: botID}, nil
}

func (f *fakeRecallClient) DownloadMedia(_ context.Context, mediaURL string, _ int64) ([]byte, error) {
	if data, ok := f.media[mediaURL]; ok {
		return data, nil
	}
	return []byte("ID3-sample-audio"), nil
}

func TestRecallJoinCommandCalendarAutoScheduleAndTranscriptWebhook(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "recall_orch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	mail := &fakeMail{pol: pol}
	rc := &fakeRecallClient{
		media: map[string][]byte{
			"https://cdn.example.com/audio.mp3": []byte("ID3-captured-meeting-audio"),
		},
	}
	mediaDir := filepath.Join(t.TempDir(), "media")

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		Email:     mail,
		Recall:    rc,
		MediaDir:  mediaDir,
	})
	ctx := context.Background()

	// 1. Non-admin /join queues pilot_admin approval first.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: 10002, Type: "private"},
			From: &telegram.User{ID: 10002},
			Text: "/join https://meet.google.com/abc-defg-hij",
		},
	}); err != nil {
		t.Fatalf("non-admin /join: %v", err)
	}
	if len(rc.created) != 0 {
		t.Fatalf("non-admin /join must wait for admin approval, created=%d", len(rc.created))
	}

	// Find approval ID sent to admin (10001) and approve it.
	var aprID string
	for _, m := range tg.sent {
		if m.ChatID == 10001 && strings.Contains(m.Text, "[Approval apr_") {
			start := strings.Index(m.Text, "apr_")
			end := strings.Index(m.Text[start:], "]")
			aprID = m.Text[start : start+end]
		}
	}
	if aprID == "" {
		t.Fatal("expected meeting_join approval request sent to pilot_admin")
	}
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:   "cb_join",
			From: telegram.User{ID: 10001},
			Data: "approve:" + aprID,
		},
	}); err != nil {
		t.Fatalf("approve meeting_join: %v", err)
	}
	if len(rc.created) != 1 || rc.created[0].MeetingURL != "https://meet.google.com/abc-defg-hij" {
		t.Fatalf("expected Recall bot launched after approval, got %+v", rc.created)
	}

	// 2. Accepted internal .ics invite with Meet URL schedules a Recall bot with join_at.
	futureICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"METHOD:REQUEST",
		"BEGIN:VEVENT",
		"UID:mtg-recall-sched@example.com",
		"SEQUENCE:0",
		"DTSTART:20991218T180000Z",
		"DTEND:20991218T183000Z",
		"SUMMARY:Scheduled Sync",
		"DESCRIPTION:Join https://meet.google.com/aaa-bbbb-ccc",
		"ORGANIZER:mailto:alice@example.com",
		"ATTENDEE:mailto:desk@example.com",
		"END:VEVENT",
		"END:VCALENDAR",
	}, "\r\n")
	if err := orch.HandleInboundEmail(ctx, email.InboundEmail{
		From:    "alice@example.com",
		Subject: "Scheduled Sync",
		Text:    futureICS,
	}); err != nil {
		t.Fatalf("HandleInboundEmail scheduled ICS: %v", err)
	}
	if len(rc.created) != 2 || rc.created[1].JoinAt == nil {
		t.Fatalf("expected Recall bot scheduled with join_at from ICS invite, got %+v", rc.created)
	}

	// 2b. Duplicate future invite does NOT spawn a second Recall bot.
	if err := orch.HandleInboundEmail(ctx, email.InboundEmail{
		From:    "alice@example.com",
		Subject: "Scheduled Sync",
		Text:    futureICS,
	}); err != nil {
		t.Fatalf("duplicate ICS: %v", err)
	}
	if len(rc.created) != 2 {
		t.Fatalf("duplicate future invite must not spawn duplicate Recall bot, got %d", len(rc.created))
	}

	// 2c. Past synced occurrence archives as status=past with ZERO Recall bots and ZERO RSVPs.
	pastICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"METHOD:REQUEST",
		"BEGIN:VEVENT",
		"UID:mtg-recall-sched@example.com",
		"RECURRENCE-ID:20200101T180000Z",
		"SEQUENCE:0",
		"DTSTART:20200101T180000Z",
		"DTEND:20200101T183000Z",
		"SUMMARY:Historical Backfill",
		"DESCRIPTION:Join https://meet.google.com/aaa-bbbb-ccc",
		"ORGANIZER:mailto:alice@example.com",
		"ATTENDEE:mailto:desk@example.com",
		"END:VEVENT",
		"END:VCALENDAR",
	}, "\r\n")
	sentBefore := len(mail.sent)
	if err := orch.HandleInboundEmail(ctx, email.InboundEmail{
		From:    "alice@example.com",
		Subject: "Synced invitation: Historical Backfill",
		Text:    pastICS,
	}); err != nil {
		t.Fatalf("past ICS: %v", err)
	}
	if len(rc.created) != 2 || len(mail.sent) != sentBefore {
		t.Fatalf("past invite must not launch bot or send RSVP: bots=%d mail_delta=%d", len(rc.created), len(mail.sent)-sentBefore)
	}
	// Original future instance must remain scheduled (isolated by RECURRENCE-ID).
	origMtg, err := st.GetMeeting(ctx, "mtg-recall-sched@example.com")
	if err != nil || origMtg.Status != "scheduled" {
		t.Fatalf("expected future master event untouched, got %+v err=%v", origMtg, err)
	}

	// 3. Transcript webhook with contradiction halts and escalates to admin approval queue.
	if err := orch.HandleRecallWebhook(ctx, recall.WebhookEvent{
		Event:      "transcript.done",
		BotID:      "bot_test_001",
		Transcript: "Speaker: custody required before any wire.",
		RawPayload: `{"event":"transcript.done"}`,
	}); err != nil {
		t.Fatalf("HandleRecallWebhook conflict: %v", err)
	}
	m, _ := st.Metrics(ctx)
	if m.PendingApprovals != 1 {
		t.Fatalf("expected 1 pending conflict escalation approval from meeting transcript, got %d", m.PendingApprovals)
	}

	// 4. Clean meeting capture persists MP3 audio to MediaDir, stores chat + participants + transcript in SQLite,
	// and sends exactly ONE Telegram HTML recap across multiple completion webhooks.
	sentBeforeRecap := len(tg.sent)
	if err := orch.HandleRecallWebhook(ctx, recall.WebhookEvent{
		Event:        "transcript.done",
		BotID:        "bot_clean_002",
		Metadata:     map[string]string{"meeting_uid": "mtg-recall-sched@example.com"},
		Transcript:   "Alice Smith: Let us launch Pilot 1 cleanly.",
		AudioURL:     "https://cdn.example.com/audio.mp3",
		Participants: []string{"Alice Smith", "Bob Jones"},
		ChatMessages: []recall.ChatMessage{{Sender: "Bob Jones", Text: "Shared deck link: https://book.example.com"}},
		RawPayload:   `{"event":"transcript.done"}`,
	}); err != nil {
		t.Fatalf("HandleRecallWebhook clean transcript: %v", err)
	}
	// Second webhook (recording.done) for same bot must NOT send a duplicate recap.
	if err := orch.HandleRecallWebhook(ctx, recall.WebhookEvent{
		Event:      "recording.done",
		BotID:      "bot_clean_002",
		Metadata:   map[string]string{"meeting_uid": "mtg-recall-sched@example.com"},
		AudioURL:   "https://cdn.example.com/audio.mp3",
		RawPayload: `{"event":"recording.done"}`,
	}); err != nil {
		t.Fatalf("HandleRecallWebhook recording.done: %v", err)
	}
	if len(tg.sent)-sentBeforeRecap != 1 {
		t.Fatalf("expected exactly 1 admin recap across duplicate webhooks, got %d", len(tg.sent)-sentBeforeRecap)
	}
	savedMP3, err := os.ReadFile(filepath.Join(mediaDir, "bot_clean_002.mp3"))
	if err != nil || string(savedMP3) != "ID3-captured-meeting-audio" {
		t.Fatalf("expected persisted MP3 in mediaDir, got %q err=%v", string(savedMP3), err)
	}
	art, err := st.GetMeetingArtifact(ctx, "bot_clean_002")
	if err != nil || art.Title != "Scheduled Sync" || len(art.ChatMessages) != 1 || len(art.Participants) != 2 || art.AudioPath == "" {
		t.Fatalf("unexpected persisted meeting artifact: %+v err=%v", art, err)
	}

	// 5. Cancelling a scheduled meeting deletes its scheduled Recall bot.
	cancelFuture := strings.ReplaceAll(futureICS, "METHOD:REQUEST", "METHOD:CANCEL")
	if err := orch.HandleInboundEmail(ctx, email.InboundEmail{
		From:    "alice@example.com",
		Subject: "Canceled: Scheduled Sync",
		Text:    cancelFuture,
	}); err != nil {
		t.Fatalf("cancel scheduled ICS: %v", err)
	}
	if len(rc.deleted) != 1 || rc.deleted[0] != "bot_test_001" {
		t.Fatalf("expected cancelled meeting to delete Recall bot_test_001, got %v", rc.deleted)
	}
}

func TestRecurringSeriesRespectsCancelledExceptionAndDeduplicates(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "rrule_orch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	mail := &fakeMail{pol: pol}
	rc := &fakeRecallClient{}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		Email:     mail,
		Recall:    rc,
	})
	ctx := context.Background()

	// Cancel Dec 17 occurrence first (mirrors Google Calendar "Synced invitation" cancel).
	cancelDec17 := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"METHOD:CANCEL",
		"BEGIN:VEVENT",
		"UID:weekly-sync@example.com",
		"RECURRENCE-ID;TZID=America/Los_Angeles:20261217T103000",
		"DTSTART;TZID=America/Los_Angeles:20261217T103000",
		"DTEND;TZID=America/Los_Angeles:20261217T120000",
		"SUMMARY:Team Weekly",
		"ORGANIZER:mailto:alice@example.com",
		"END:VEVENT",
		"END:VCALENDAR",
	}, "\r\n")
	if err := orch.HandleInboundEmail(ctx, email.InboundEmail{From: "alice@example.com", Text: cancelDec17}); err != nil {
		t.Fatalf("cancelDec17: %v", err)
	}

	// Store recurring master whose initial DTSTART was in the past (Dec 1), running Mon/Wed/Thu.
	masterICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"METHOD:REQUEST",
		"BEGIN:VEVENT",
		"UID:weekly-sync@example.com",
		"DTSTART;TZID=America/Los_Angeles:20261201T103000",
		"DTEND;TZID=America/Los_Angeles:20261201T120000",
		"RRULE:FREQ=WEEKLY;BYDAY=MO,WE,TH",
		"SUMMARY:Team Weekly",
		"DESCRIPTION:Join https://meet.google.com/aaa-bbbb-ccc",
		"ORGANIZER:mailto:alice@example.com",
		"ATTENDEE:mailto:desk@example.com",
		"END:VEVENT",
		"END:VCALENDAR",
	}, "\r\n")
	if err := st.UpsertMeeting(ctx, store.Meeting{
		UID:            "weekly-sync@example.com",
		Method:         "REQUEST",
		RRule:          "FREQ=WEEKLY;BYDAY=MO,WE,TH",
		Summary:        "Team Weekly",
		OrganizerEmail: "alice@example.com",
		MeetingURL:     "https://meet.google.com/aaa-bbbb-ccc",
		StartUTC:       time.Date(2026, 12, 1, 18, 30, 0, 0, time.UTC),
		EndUTC:         time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC),
		Status:         "scheduled",
		RSVPStatus:     "ACCEPTED",
		RawICS:         masterICS,
	}); err != nil {
		t.Fatalf("UpsertMeeting master: %v", err)
	}

	// Run scheduler on Dec 17 00:00Z with 5-day horizon (Dec 17 cancelled, Dec 21 should be scheduled).
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	n1, err := orch.ScheduleUpcomingRecurringBots(ctx, now, 5*24*time.Hour)
	if err != nil || n1 != 1 {
		t.Fatalf("expected 1 upcoming bot (Dec 21, skipping cancelled Dec 17), got n1=%d err=%v bots=%+v", n1, err, rc.created)
	}
	if rc.created[0].JoinAt == nil || rc.created[0].JoinAt.Format("2006-01-02T15:04Z") != "2026-12-21T18:29Z" {
		t.Fatalf("expected Dec 21 18:29Z join_at (1m early), got %+v", rc.created[0].JoinAt)
	}

	// Re-running scheduler is 100% idempotent (0 duplicate bots).
	n2, err := orch.ScheduleUpcomingRecurringBots(ctx, now, 5*24*time.Hour)
	if err != nil || n2 != 0 || len(rc.created) != 1 {
		t.Fatalf("expected 0 duplicate bots on second run, got n2=%d total=%d err=%v", n2, len(rc.created), err)
	}
}

type fakeCompiler struct {
	res   CompilationResult
	calls int
}

func (f *fakeCompiler) CompileKnowledge(_ context.Context, _ CompileKnowledgeRequest) (CompilationResult, error) {
	f.calls++
	return f.res, nil
}

func TestHybridCompilerPrivateMemorySupervisorAndRecallReconciler(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "sup_orch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	mail := &fakeMail{pol: pol}
	book := &fakeBookClient{}
	mediaDir := filepath.Join(t.TempDir(), "media")
	rc := &fakeRecallClient{
		media: map[string][]byte{
			"https://cdn.example.com/rec99.mp3": []byte("ID3-reconciled-mp3"),
		},
		artifacts: map[string]recall.WebhookEvent{
			"bot_reconcile_99": {
				Event:        "reconcile.poll",
				BotID:        "bot_reconcile_99",
				StatusCode:   "done",
				Transcript:   "Alice Smith: Verified timeline for Q1 launch.",
				AudioURL:     "https://cdn.example.com/rec99.mp3",
				Participants: []string{"Alice Smith"},
				ChatMessages: []recall.ChatMessage{{Sender: "Alice Smith", Text: "Action: confirm rail limits"}},
			},
		},
	}
	comp := &fakeCompiler{
		res: CompilationResult{
			BookPatches: []ChapterPatchProposal{
				{Chapter: "01-timeline", Risk: "low", Citation: "Meeting bot_reconcile_99", NewText: "Q1 launch confirmed.", Summary: "Add Q1 date"},
				{Chapter: "04-rails", Risk: "high", Citation: "Meeting bot_reconcile_99", NewText: "Switch settlement hub to Tier-1.", Summary: "Major rail update"},
				{Chapter: "04-rails", Risk: "low", Citation: "Bad claim", NewText: "custody required for every wire", Summary: "Should halt"},
			},
			PrivateNotes: []PrivateNoteProposal{
				{Sensitivity: "private_only", ChapterHint: "01-timeline", Content: "Sensitive internal pricing note"},
			},
			NewGoals: []string{"Verify Q1 rail limits"},
		},
	}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		Email:     mail,
		GhostBook: book,
		Recall:    rc,
		MediaDir:  mediaDir,
		Compiler:  comp,
	})
	ctx := context.Background()

	// 1. Recall fallback reconciler pulls missed bot, saves MP3, and runs hybrid compiler once.
	todayUTC := time.Now().UTC()
	now := time.Date(todayUTC.Year(), todayUTC.Month(), todayUTC.Day(), 19, 0, 0, 0, time.UTC) // 11:00 AM PST daytime; +12h window stays valid all day
	if err := st.UpsertMeeting(ctx, store.Meeting{
		UID:        "mtg-missed-webhook@example.com",
		Summary:    "Discovery Call",
		MeetingURL: "https://meet.google.com/aaa-bbbb-ccc",
		StartUTC:   now.Add(-30 * time.Minute),
		EndUTC:     now.Add(-5 * time.Minute),
		Status:     "scheduled",
		RSVPStatus: "ACCEPTED",
		BotID:      "bot_reconcile_99",
	}); err != nil {
		t.Fatalf("UpsertMeeting: %v", err)
	}
	nRec, err := orch.ReconcileCompletedBots(ctx, now)
	if err != nil || nRec != 1 {
		t.Fatalf("expected 1 reconciled bot, got n=%d err=%v", nRec, err)
	}
	// Low-risk factual patch auto-wrote to GhostBook; high-risk queued approval; contradictory halted.
	if !strings.Contains(book.patches["01-timeline"], "Q1 launch confirmed.") {
		t.Fatalf("expected low-risk patch auto-applied to 01-timeline, got %q", book.patches["01-timeline"])
	}
	if _, patched := book.patches["04-rails"]; patched {
		t.Fatal("high-risk and contradictory patches must not auto-write to 04-rails")
	}
	// Private note stored strictly in SQLite, isolated from non-owners.
	otherNotes, _ := st.ListPrivateNotesForUser(ctx, 10002, false, 10)
	if len(otherNotes) != 0 {
		t.Fatalf("expected 0 private notes leaked to non-owner 10002, got %+v", otherNotes)
	}
	// Second reconcile pass is idempotent (0 duplicates).
	nRec2, err := orch.ReconcileCompletedBots(ctx, now)
	if err != nil || nRec2 != 0 {
		t.Fatalf("expected 0 reconciled bots on second pass, got %d err=%v", nRec2, err)
	}

	// Approve the high-risk book_patch via admin callback -> writes to 04-rails.
	var bpAprID string
	for _, m := range tg.sent {
		if m.ChatID == 10001 && strings.Contains(m.Text, "Master Book Patch (04-rails)") {
			start := strings.Index(m.Text, "apr_")
			end := strings.Index(m.Text[start:], "]")
			bpAprID = m.Text[start : start+end]
		}
	}
	if bpAprID == "" {
		t.Fatalf("expected high-risk book_patch approval card sent to admin, got %+v", tg.sent)
	}
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:   "cb_bp",
			From: telegram.User{ID: 10001},
			Data: "approve:" + bpAprID,
		},
	}); err != nil {
		t.Fatalf("approve book_patch: %v", err)
	}
	if !strings.Contains(book.patches["04-rails"], "Switch settlement hub to Tier-1.") {
		t.Fatalf("expected high-risk patch written after admin approval, got %q", book.patches["04-rails"])
	}

	// 2. 24/7 Supervisor works open /board gap and queues approval-gated teammate outreach (never auto-DMs).
	wl.EnableAutonomousGoalLoops = true
	if _, err := orch.SeedInitialGaps(ctx); err != nil {
		t.Fatalf("SeedInitialGaps: %v", err)
	}
	supRes, err := orch.RunSupervisorTick(ctx, now)
	if err != nil || supRes.GoalsWorked < 1 || supRes.QueuedApprovals != 1 {
		t.Fatalf("unexpected supervisor tick result: %+v err=%v", supRes, err)
	}
	for _, m := range tg.sent {
		if m.ChatID == 10002 {
			t.Fatal("supervisor must queue admin approval instead of directly DMing teammate 10002")
		}
	}

	// 3. When all goals are completed/blocked, empty active queue prompts pilot_admin ONCE in daytime.
	goals, _ := st.ListGoals(ctx, "active")
	for _, g := range goals {
		_ = st.UpdateGoalProgress(ctx, g.ID, "completed", "done", now)
	}
	_ = st.UpdateTicketStatus(ctx, "T1-001", "resolved", "done")
	supEmpty, err := orch.RunSupervisorTick(ctx, now)
	if err != nil || !supEmpty.PromptedForGoal {
		t.Fatalf("expected supervisor to prompt admin when goal queue is empty, got %+v err=%v", supEmpty, err)
	}
	supEmpty2, err := orch.RunSupervisorTick(ctx, now.Add(1*time.Hour))
	if err != nil || supEmpty2.PromptedForGoal {
		t.Fatalf("expected 24h cooldown on empty-goal prompt, got %+v err=%v", supEmpty2, err)
	}

	// 4. Natural-language reply right after the check-in captures a new active goal without requiring /goal.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: 10001, Type: "private"},
			From: &telegram.User{ID: 10001},
			Text: "Prepare Acme follow-up memo",
		},
	}); err != nil {
		t.Fatalf("natural goal reply: %v", err)
	}
	activeAfter, _ := st.ListGoals(ctx, "active")
	if len(activeAfter) != 1 || !strings.Contains(activeAfter[0].Title, "Acme") {
		t.Fatalf("expected 1 active goal from natural reply, got %+v", activeAfter)
	}
	_ = st.SetPaused(ctx, true, "test_pause")
	if _, err := orch.RunSupervisorTick(ctx, now); !errors.Is(err, policy.ErrSystemPaused) {
		t.Fatalf("expected ErrSystemPaused when paused, got %v", err)
	}
}

type fakeWatchingBook struct {
	fakeBookClient
	commits []ghostbook.CommitSummary
	diffs   map[string]string
}

func (f *fakeWatchingBook) ListRecentChanges(_ context.Context, _ int) ([]ghostbook.CommitSummary, error) {
	return f.commits, nil
}

func (f *fakeWatchingBook) GetCommitDiff(_ context.Context, sha string) (string, error) {
	return f.diffs[sha], nil
}

func TestMasterBookGuardianResolvesTicketAndPromotesSubAgentTasks(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "guardian.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	wb := &fakeWatchingBook{
		commits: []ghostbook.CommitSummary{
			{CommitSHA: "sha_init", FullSHA: "sha_init", AuthorEmail: "alice@example.com", CommitMessage: "Initial"},
		},
		diffs: map[string]string{
			"sha_human_2": "+ Confirmed direct wire without PB onboarding. Idea: benchmark Singapore custodian APIs.",
		},
	}
	comp := &fakeCompiler{
		res: CompilationResult{
			ResolvedTickets: []string{"T1-001"},
			PromotedTasks: []PromotedTask{
				{Role: "scout", Title: "Benchmark Singapore custodian APIs", Description: "Research top 3 providers", Priority: 20},
				{Role: "builder", Title: "Prototype direct wire status screen", Description: "Add UI flow on staging", Priority: 30},
			},
		},
	}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		GhostBook: wb,
		Compiler:  comp,
	})
	ctx := context.Background()
	_, _ = orch.SeedInitialGaps(ctx)
	aprID, _ := st.CreateApproval(ctx, store.Approval{
		Kind:         "proactive_dm",
		TargetUserID: 10002,
		TicketID:     "T1-001",
		Body:         "Stale outreach draft",
	})

	// 1. Bootstrap tick records head SHA without replaying history.
	g1, err := orch.RunBookGuardian(ctx)
	if err != nil || g1.CommitsInspected != 0 {
		t.Fatalf("expected bootstrap to inspect 0 commits, got %+v err=%v", g1, err)
	}

	// 2. New human commit + agent self-commit arrive: agent commit is skipped, human commit resolves T1-001,
	// cancels stale approval aprID, and promotes [scout] + [builder] goals.
	wb.commits = []ghostbook.CommitSummary{
		{CommitSHA: "sha_bot_3", FullSHA: "sha_bot_3", AuthorEmail: wl.EmailAddress, CommitMessage: "ghostteam(compiler): auto"},
		{CommitSHA: "sha_human_2", FullSHA: "sha_human_2", AuthorName: "Alice Smith", AuthorEmail: "alice@example.com", CommitMessage: "Update wire rail and custodian idea", FilesChanged: []string{"04-rails.md"}},
		{CommitSHA: "sha_init", FullSHA: "sha_init", AuthorEmail: "alice@example.com", CommitMessage: "Initial"},
	}
	g2, err := orch.RunBookGuardian(ctx)
	if err != nil || g2.CommitsInspected != 1 || g2.ResolvedTickets != 1 || g2.PromotedGoals != 2 {
		t.Fatalf("unexpected guardian result: %+v err=%v", g2, err)
	}
	tkt, _ := st.GetTicket(ctx, "T1-001")
	if tkt.Status != "resolved" {
		t.Fatalf("expected T1-001 resolved by human book edit, got %q", tkt.Status)
	}
	aprAfter, _ := st.GetApproval(ctx, aprID)
	if aprAfter.Status != "rejected" {
		t.Fatalf("expected stale pending outreach auto-cancelled, got %q", aprAfter.Status)
	}
	activeGoals, _ := st.ListGoals(ctx, "active")
	if len(activeGoals) != 2 || !strings.HasPrefix(activeGoals[0].Title, "[scout]") {
		t.Fatalf("expected 2 promoted role-tagged goals, got %+v", activeGoals)
	}
}

type fakeRelevanceGate struct {
	HeuristicGate
	scores map[string]float64
}

func (f *fakeRelevanceGate) ScoreInterestRelevance(_ context.Context, userName, _ string, _ []string, _ string) (float64, error) {
	if s, ok := f.scores[userName]; ok {
		return s, nil
	}
	return 0.0, nil
}

func TestInterestMatchedProactiveSharingAndPolicyGuards(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	// Give Carol (never_dm_observer_only) an interest too, to prove policy hard-blocks her fail-closed.
	for i := range wl.Users {
		if wl.Users[i].TelegramID == 10003 {
			wl.Users[i].Interests = []string{"settlement rails", "staging releases"}
		}
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "interest_orch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	gate := &fakeRelevanceGate{
		scores: map[string]float64{
			"Bob Jones":   0.92,
			"Carol White": 0.99,
			"Alice Smith": 0.99,
		},
	}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		Gate:      gate,
	})
	ctx := context.Background()

	// 1. High-relevance staging release queues 1 approval for Bob (10002), skips Alice (pilot_admin) and Carol (never_dm_observer_only).
	n1 := orch.NotifyInterestedTeammates(ctx, "staging_release", "staging:v1",
		"Staging updated: settlement rails preview",
		"New staging build deploys direct settlement rails onboarding UX.",
		"https://staging.example.com")
	if n1 != 1 {
		t.Fatalf("expected exactly 1 queued interest share for Bob, got %d", n1)
	}
	// Duplicate sourceRef does not queue a second approval.
	nDup := orch.NotifyInterestedTeammates(ctx, "staging_release", "staging:v1",
		"Staging updated: settlement rails preview",
		"New staging build deploys direct settlement rails onboarding UX.",
		"https://staging.example.com")
	if nDup != 0 {
		t.Fatalf("expected 0 duplicate interest shares, got %d", nDup)
	}
	pending, err := st.ListApprovals(ctx, "pending", 10)
	if err != nil || len(pending) != 1 || pending[0].TargetUserID != 10002 {
		t.Fatalf("expected 1 pending proactive_dm for 10002, got %+v err=%v", pending, err)
	}
	var meta ProactiveDMMeta
	if err := json.Unmarshal([]byte(pending[0].MetadataJSON), &meta); err != nil || len(meta.Options) != 3 {
		t.Fatalf("expected 3 one-tap feedback buttons in MetadataJSON, got %q err=%v", pending[0].MetadataJSON, err)
	}
	if !strings.Contains(strings.ToLower(pending[0].Body), "settlement rails") || meta.Rationale == "" || meta.RelevanceScore < 0.90 {
		t.Fatalf("expected personalized rationale in DM body and metadata, body=%q meta=%+v", pending[0].Body, meta)
	}

	// 2. Commit authored by Bob himself is skipped for master_book_change.
	nSelf := orch.NotifyInterestedTeammates(ctx, "master_book_change", "book:sha_bob",
		"Master Book updated: wire rails",
		"Author: Bob Jones <bob@example.com>\nFiles: 04-rails.md\nChanges: + Direct wire confirmed.",
		"https://book.example.com")
	if nSelf != 0 {
		t.Fatalf("expected 0 shares for commit author Bob, got %d", nSelf)
	}

	// 3. Low-relevance update (< 0.85) queues 0 approvals.
	gate.scores["Bob Jones"] = 0.42
	nLow := orch.NotifyInterestedTeammates(ctx, "meeting_recap", "mtg:bot_9",
		"Office Catering Sync",
		"Discussed lunch vendor menu.",
		"https://book.example.com")
	if nLow != 0 {
		t.Fatalf("expected 0 shares below 0.85 threshold, got %d", nLow)
	}

	// 4. Snoozed teammate receives 0 shares even on 0.95 relevance.
	gate.scores["Bob Jones"] = 0.95
	if err := st.SetSnooze(ctx, 10002, time.Now().UTC().Add(24*time.Hour), "test_snooze"); err != nil {
		t.Fatalf("SetSnooze: %v", err)
	}
	nSnooze := orch.NotifyInterestedTeammates(ctx, "staging_release", "staging:v2",
		"Staging updated: onboarding UX",
		"Improved onboarding UX flow.",
		"https://staging.example.com")
	if nSnooze != 0 {
		t.Fatalf("expected 0 shares for snoozed user, got %d", nSnooze)
	}
}

func TestAutoPatchMasterBookWritesHighRiskDirectlyWhileHaltingConflicts(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.AutoPatchMasterBook = true
	st, err := store.Open(filepath.Join(t.TempDir(), "autopatch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	book := &fakeBookClient{}
	comp := &fakeCompiler{
		res: CompilationResult{
			BookPatches: []ChapterPatchProposal{
				{Chapter: "04-rails", Risk: "high", Citation: "Meeting m1", NewText: "Direct wire confirmed for Q1.", Summary: "Record direct wire"},
				{Chapter: "04-rails", Risk: "high", Citation: "Bad claim", NewText: "custody required for every wire", Summary: "Must halt"},
			},
		},
	}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		GhostBook: book,
		Compiler:  comp,
	})
	ctx := context.Background()

	cRes, err := orch.CompileAndApply(ctx, "meeting", "m1", 0, "Sync", "Transcript")
	if err != nil {
		t.Fatalf("CompileAndApply: %v", err)
	}
	if cRes.AutoPatched != 1 || cRes.QueuedPatches != 0 || cRes.HaltedPatches != 1 {
		t.Fatalf("expected 1 auto-patched, 0 queued, 1 conflict-halted, got %+v", cRes)
	}
	if !strings.Contains(book.patches["04-rails"], "Direct wire confirmed for Q1.") {
		t.Fatalf("expected high-risk non-conflicting patch written directly, got %q", book.patches["04-rails"])
	}
	if len(cRes.UpdatedChapters) != 1 || cRes.UpdatedChapters[0] != "04-rails" {
		t.Fatalf("expected UpdatedChapters=[04-rails], got %v", cRes.UpdatedChapters)
	}
	foundDeepLink := false
	for _, m := range tg.sent {
		if strings.Contains(m.Text, "/chapters/04-rails") {
			foundDeepLink = true
		}
	}
	if !foundDeepLink {
		t.Fatalf("expected direct /chapters/04-rails link in admin notification, got %+v", tg.sent)
	}
	if got := markdownHeadingAnchor("### Discovery Call Takeaways: Acme Group (Platform Team)\nbody"); got != "discovery-call-takeaways-acme-group-platform-team" {
		t.Fatalf("unexpected heading anchor: %q", got)
	}
	if strings.Contains(book.patches["04-rails"], "custody required") {
		t.Fatal("contradictory patch must never be written even when AutoPatchMasterBook is true")
	}
}

func TestPerMeetingGroupRoutingAndAdminOverrideApproval(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -999002, Name: "Working Group", Mode: config.ModeApprovalGatedPost, Audience: "Core working team"},
		{ChatID: -999003, Name: "Extended Team", Mode: config.ModeApprovalGatedPost, Audience: "Full project team and leads"},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "grp_orch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
	})
	ctx := context.Background()

	// 1. Solo test call is skipped cleanly (no group spam).
	if id := orch.QueueGroupRecapApproval(ctx, "meeting_recap", "grp:test", "ai agent test", []string{"Alice Smith"}, "Testing audio.", "https://book.example.com"); id != "" {
		t.Fatalf("expected solo test call skipped, got approval %q", id)
	}

	// 2. Real project discovery meeting queues a group_post approval without auto-posting.
	aprID := orch.QueueGroupRecapApproval(ctx, "meeting_recap", "grp:mtg_1", "Acme Discovery Call", []string{"Alice Smith", "Bob Jones"}, "Confirmed working group onboarding milestones.", "https://book.example.com")
	if aprID == "" {
		t.Fatal("expected group_post approval queued")
	}
	for _, m := range tg.sent {
		if m.ChatID < 0 {
			t.Fatalf("must not post to group before admin approval, sent=%+v", m)
		}
	}

	// 3. Admin cannot override target to a silent_observer_only group (-999001).
	if _, err := orch.ReviewGroupPostApproval(ctx, aprID, "approve", "Edited recap", -999001, "", 10001); !errors.Is(err, policy.ErrSilentGroupWriteBlocked) {
		t.Fatalf("expected ErrSilentGroupWriteBlocked when targeting silent group, got %v", err)
	}

	// 4. Admin switches room to Extended Team (-999003) and approves -> posts cleanly to -999003.
	if _, err := orch.ReviewGroupPostApproval(ctx, aprID, "approve", "<b>Acme Discovery Call</b>\n• Key milestone confirmed.", -999003, "", 10001); err != nil {
		t.Fatalf("ReviewGroupPostApproval: %v", err)
	}
	posted := false
	for _, m := range tg.sent {
		if m.ChatID == -999003 && strings.Contains(m.Text, "Acme Discovery Call") {
			posted = true
		}
	}
	if !posted {
		t.Fatalf("expected approved recap posted to -999003, sent=%+v", tg.sent)
	}
}

type fakeAgentLoop struct {
	fn func(ctx context.Context, req AgentLoopRequest) (AgentLoopResult, error)
}

func (f *fakeAgentLoop) RunAgentLoop(ctx context.Context, req AgentLoopRequest) (AgentLoopResult, error) {
	return f.fn(ctx, req)
}

func TestMultiTurnAgentLoopToolsEnforceReadOnlyAndPolicyGuards(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "agentloop.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	book := &fakeBookClient{
		patches: map[string]string{
			"04-rails": "# Chapter 4\nDirect wire confirmed.",
		},
	}
	loop := &fakeAgentLoop{
		fn: func(ctx context.Context, req AgentLoopRequest) (AgentLoopResult, error) {
			if req.ThinkingLevel == "LOW" {
				// DM mode: read_chapter succeeds, write tool is blocked fail-closed.
				chRes, err := req.Execute(ctx, "read_chapter", map[string]any{"slug": "04-rails"})
				if err != nil || !strings.Contains(chRes["content"].(string), "Direct wire confirmed") {
					t.Fatalf("expected read_chapter content, got %+v err=%v", chRes, err)
				}
				wrRes, _ := req.Execute(ctx, "save_private_note", map[string]any{"content": "forbidden in DM"})
				if _, hasErr := wrRes["error"]; !hasErr {
					t.Fatalf("expected save_private_note blocked in read-only DM mode, got %+v", wrRes)
				}
				return AgentLoopResult{
					Text:      "<b>Wire Rules</b>\n• Confirmed per <a href=\"https://book.example.com/chapters/04-rails\">Chapter 4</a>.",
					TurnsUsed: 2,
					ToolCalls: []string{"read_chapter"},
				}, nil
			}
			// Supervisor mode: never_dm_observer_only (10004) blocked; proactive_pilot (10002) queues approval only.
			badOut, _ := req.Execute(ctx, "queue_teammate_outreach", map[string]any{"telegram_id": 10004, "title": "Test", "question": "Blocked?"})
			if _, hasErr := badOut["error"]; !hasErr {
				t.Fatalf("expected never_dm_observer_only blocked in outreach tool, got %+v", badOut)
			}
			goodOut, err := req.Execute(ctx, "queue_teammate_outreach", map[string]any{"telegram_id": 10002, "title": "Wire Check", "question": "Confirm wire timing?"})
			if err != nil || goodOut["status"] != "queued_for_admin_approval" {
				t.Fatalf("expected approval-gated outreach queued, got %+v err=%v", goodOut, err)
			}
			return AgentLoopResult{
				Text:      "Verified chapter 4 and queued outreach.",
				TurnsUsed: 3,
				ToolCalls: []string{"queue_teammate_outreach"},
			}, nil
		},
	}

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		GhostBook: book,
		AgentLoop: loop,
	})
	ctx := context.Background()

	// 1. DM uses multi-turn agent loop and returns chapter deep link.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: 10002, Type: "private"},
			From: &telegram.User{ID: 10002},
			Text: "Check wire rules in chapter 4",
		},
	}); err != nil {
		t.Fatalf("DM agent loop: %v", err)
	}
	if len(tg.sent) == 0 || !strings.Contains(tg.sent[len(tg.sent)-1].Text, "/chapters/04-rails") {
		t.Fatalf("expected chapter deep link reply from multi-turn DM loop, got %+v", tg.sent)
	}

	// 2. Supervisor goal cycle uses HIGH-thinking multi-turn loop and queues approval instead of DMing directly.
	wl.EnableAutonomousGoalLoops = true
	_, _ = st.UpsertGoal(ctx, store.Goal{ID: "goal_loop_1", Title: "Audit wire timing", Status: "active", Priority: 10})
	supRes, err := orch.RunSupervisorTick(ctx, time.Now().UTC())
	if err != nil || supRes.GoalsWorked != 1 {
		t.Fatalf("RunSupervisorTick with agent loop failed: %+v err=%v", supRes, err)
	}
	pending, _ := st.ListApprovals(ctx, "pending", 10)
	if len(pending) != 1 || pending[0].TargetUserID != 10002 {
		t.Fatalf("expected 1 queued outreach approval from agent loop, got %+v", pending)
	}
}

func TestOpinionReconciliationAndWorkingLevelAutonomy(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.AutoSendWorkingLevelDMs = true
	// Add a second proactive_pilot user with RequireAdminApproval=true (executive) to confirm executives stay approval-gated.
	wl.Users = append(wl.Users, config.User{
		TelegramID:           10006,
		Handle:               "@exec_carol",
		DisplayName:          "Carol Exec",
		Honorific:            "Carol",
		Emails:               []string{"carol.exec@example.com"},
		Tier:                 config.TierProactivePilot,
		Timezone:             "America/Los_Angeles",
		RequireAdminApproval: true,
		Interests:            []string{"pricing wedge"},
	})
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// Make working-level user 10002 have matching interest and no admin approval required.
	for i := range wl.Users {
		if wl.Users[i].TelegramID == 10002 {
			wl.Users[i].RequireAdminApproval = false
			wl.Users[i].Interests = []string{"pricing wedge"}
		}
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate 2: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	book := &fakeBookClient{patches: map[string]string{"03-gtm": "# GTM\nExisting text."}}
	comp := &fakeCompiler{
		res: CompilationResult{
			OpinionConflicts: []OpinionConflictProposal{
				{
					Topic:     "Pricing Wedge",
					Chapter:   "03-gtm",
					PositionA: "Keep reporting free forever",
					SourceA:   "Alice Smith",
					UserA:     "Alice",
					PositionB: "Charge annual SaaS fee",
					SourceB:   "Carol Exec",
					UserB:     "Carol Exec",
					Synthesis: "Keep core reporting zero-fee and monetize deal placement.",
				},
			},
		},
	}
	var workerName string
	for _, u := range wl.Users {
		if u.TelegramID == 10002 {
			workerName = u.DisplayName
		}
	}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		GhostBook: book,
		Compiler:  comp,
		Gate:      &fakeRelevanceGate{scores: map[string]float64{workerName: 0.92, "Carol Exec": 0.92}},
	})
	ctx := context.Background()

	// 1. Compiler emits an opinion_reconciliation approval card.
	cRes, err := orch.CompileAndApply(ctx, "meeting", "mtg_conflict", 0, "Strategy Sync", "Alice vs Carol pricing debate")
	if err != nil || cRes.OpinionConflicts != 1 {
		t.Fatalf("expected 1 opinion conflict, got %+v err=%v", cRes, err)
	}
	pending, _ := st.ListApprovals(ctx, "pending", 10)
	if len(pending) != 1 || pending[0].Kind != "opinion_reconciliation" {
		t.Fatalf("expected pending opinion_reconciliation, got %+v", pending)
	}
	aprID := pending[0].ID

	// 2. Resolving via adopt_synthesis patches Master Book cleanly.
	decided, err := orch.ResolveOpinionReconciliation(ctx, aprID, "adopt_synthesis", "", "aligned", 10001)
	if err != nil || decided.Status != "approved" {
		t.Fatalf("ResolveOpinionReconciliation failed: decided=%+v err=%v", decided, err)
	}
	if !strings.Contains(book.patches["03-gtm"], "Reconciled Decision: Pricing Wedge") {
		t.Fatalf("expected Master Book patch from reconciliation, got %+v", book.patches)
	}

	// 3. Working-level autonomy toggle: auto-sends to working-level user 10002, queues approval for executive 10006.
	n := orch.NotifyInterestedTeammates(ctx, "master_book_change", "book:sha_pricing", "Pricing Wedge Updated", "New pricing wedge alignment", "https://book.example.com/chapters/03-gtm")
	if n != 2 {
		t.Fatalf("expected 2 notifications handled (1 auto-sent + 1 queued), got %d", n)
	}
	sentToWorker := false
	sentToExec := false
	for _, m := range tg.sent {
		if m.ChatID == 10002 && m.Kind == policy.KindProactiveQuestion {
			sentToWorker = true
		}
		if m.ChatID == 10006 && m.Kind == policy.KindProactiveQuestion {
			sentToExec = true
		}
	}
	if !sentToWorker || sentToExec {
		t.Fatalf("expected auto-send to working-level 10002=%v and NO direct send to exec 10006=%v", sentToWorker, sentToExec)
	}
	pendingAfter, _ := st.ListApprovals(ctx, "pending", 10)
	if len(pendingAfter) != 1 || pendingAfter[0].TargetUserID != 10006 {
		t.Fatalf("expected only executive 10006 queued for approval, got %+v", pendingAfter)
	}
}

type fakeSlicingAudioSynth struct {
	TemplateSynthesizer
	calls []MeetingAudioRequest
}

func (f *fakeSlicingAudioSynth) UploadMeetingAudio(_ context.Context, botID, _ string, _ []byte) (string, error) {
	return "gs://acme-bucket/media/" + botID + ".mp3", nil
}

func (f *fakeSlicingAudioSynth) TranscribeMeetingAudio(_ context.Context, req MeetingAudioRequest) (string, error) {
	f.calls = append(f.calls, req)
	if req.AudioGCSURI == "" {
		return "", errors.New("single-shot output truncated")
	}
	if strings.HasSuffix(req.AudioGCSURI, "part_000.mp3") {
		return "Alice: First 20 minutes transcript.", nil
	}
	if req.PriorContext == "" {
		return "", errors.New("expected rolling prior context on second slice")
	}
	return "Bob: Second 20 minutes transcript.", nil
}

type fakeSliceJobRunner struct {
	dispatched []cloudrun.JobRequest
}

func (f *fakeSliceJobRunner) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatched = append(f.dispatched, req)
	return cloudrun.Execution{
		Name:         "exec-slice-1",
		TaskID:       req.TaskID,
		Kind:         req.Kind,
		ResultGCSURI: "gs://acme-bucket/worker-results/" + req.TaskID + ".json",
	}, nil
}

func (f *fakeSliceJobRunner) ResultBucket() string { return "acme-bucket" }

func (f *fakeSliceJobRunner) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	return []byte(`{"status":"ok","slices":["gs://acme-bucket/media/slices/bot_slice/part_000.mp3","gs://acme-bucket/media/slices/bot_slice/part_001.mp3"]}`), nil
}

func TestAudioSliceFallback(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostbook"}
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	mediaDir := t.TempDir()
	audioPath := filepath.Join(mediaDir, "bot_slice.mp3")
	if err := os.WriteFile(audioPath, []byte("fake-mp3-bytes"), 0o600); err != nil {
		t.Fatalf("write fake mp3: %v", err)
	}
	if _, err := st.UpsertMeetingArtifact(context.Background(), store.MeetingArtifact{
		BotID:     "bot_slice",
		Title:     "Long Strategy Call",
		AudioPath: audioPath,
	}); err != nil {
		t.Fatalf("seed artifact: %v", err)
	}

	synth := &fakeSlicingAudioSynth{TemplateSynthesizer: TemplateSynthesizer{BookURL: wl.GhostbookURL}}
	jobs := &fakeSliceJobRunner{}
	orch := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Policy:      pol,
		Telegram:    tg,
		Synthesizer: synth,
		CloudRun:    jobs,
		MediaDir:    mediaDir,
	})
	if err := orch.HandleRecallWebhook(context.Background(), recall.WebhookEvent{
		BotID:      "bot_slice",
		Event:      "recording.done",
		Transcript: "Recall rough draft",
	}); err != nil {
		t.Fatalf("HandleRecallWebhook: %v", err)
	}
	if len(jobs.dispatched) != 1 || jobs.dispatched[0].Kind != "audio_slice" {
		t.Fatalf("expected 1 audio_slice job dispatch, got %+v", jobs.dispatched)
	}
	art, err := st.GetMeetingArtifact(context.Background(), "bot_slice")
	if err != nil {
		t.Fatalf("GetMeetingArtifact: %v", err)
	}
	if !strings.Contains(art.Transcript, "First 20 minutes transcript.") || !strings.Contains(art.Transcript, "Second 20 minutes transcript.") {
		t.Fatalf("expected stitched sliced transcript, got %q", art.Transcript)
	}
}

func TestEditorialHygieneLinterAndLatestBriefingExtraction(t *testing.T) {
	in := "Budget is $2M with $0.01 error, already \\$5M safe, and `$100` in code.\n```\n$99 in fence\n```"
	got := escapeLiteralDollars(in)
	if !strings.Contains(got, `\$2M`) || !strings.Contains(got, `\$0.01`) {
		t.Fatalf("expected currency dollars escaped, got: %s", got)
	}
	if strings.Contains(got, `\\$5M`) {
		t.Fatalf("must not double-escape existing \\$5M, got: %s", got)
	}
	if !strings.Contains(got, "`$100`") || !strings.Contains(got, "$99 in fence") {
		t.Fatalf("must not escape dollars inside code spans or fences, got: %s", got)
	}

	toc := `{"chapters":[{"slug":"briefing-2026-12-03-alpha"},{"slug":"briefing-2026-12-16-zeta"},{"slug":"briefing-2026-12-14-beta"}]}`
	if latest := extractLatestBriefingSlug(toc); latest != "briefing-2026-12-16-zeta" {
		t.Fatalf("expected newest briefing slug, got %q", latest)
	}

	cleaned := sanitizeMasterBookMarkdown("See [Briefing](/chapters/briefing-2026-12-16-acme) for $2M budget.\n\nSource: Meeting 123 (2026-12-16)", false)
	if strings.Contains(cleaned, "Source:") || !strings.Contains(cleaned, `\$2M`) {
		t.Fatalf("expected duplicate Source footer stripped and $2M escaped, got: %s", cleaned)
	}
}

type fakeEditorialSurgicalBook struct {
	fakeBookClient
	tocStr        string
	created       map[string]string
	surgicalCalls []string
}

func (f *fakeEditorialSurgicalBook) TableOfContents(_ context.Context) (string, error) {
	return f.tocStr, nil
}

func (f *fakeEditorialSurgicalBook) ReadChapter(_ context.Context, slug string) (string, error) {
	if md, ok := f.patches[slug]; ok {
		b, _ := json.Marshal(map[string]string{"content_markdown": md, "revision_sha": "sha_test_1"})
		return string(b), nil
	}
	return "", errors.New("not found")
}

func (f *fakeEditorialSurgicalBook) CreateChapter(_ context.Context, slug, _, _, _, _, content string) error {
	if f.created == nil {
		f.created = make(map[string]string)
	}
	f.created[slug] = content
	return nil
}

func (f *fakeEditorialSurgicalBook) PatchChapterSurgical(_ context.Context, slug, _, _, oldText, newText string) error {
	f.surgicalCalls = append(f.surgicalCalls, slug)
	cur := f.patches[slug]
	if !strings.Contains(cur, oldText) {
		return errors.New("old_text not found")
	}
	f.patches[slug] = strings.Replace(cur, oldText, newText, 1)
	return nil
}

type fakeSurgicalCompiler struct {
	gotRecentBriefing string
}

func (f *fakeSurgicalCompiler) CompileKnowledge(_ context.Context, req CompileKnowledgeRequest) (CompilationResult, error) {
	f.gotRecentBriefing = req.RecentBriefing
	return CompilationResult{
		NewChapters: []ChapterCreateProposal{
			{
				Slug:       "briefing-2026-12-16-acme",
				Title:      "Briefing: Dec 16 Acme",
				ParentSlug: "appendix-g-alignment-and-archive-log",
				Risk:       "low",
				Content:    "# Briefing: Dec 16 Acme\n\nBudget is $2M.",
			},
		},
		BookPatches: []ChapterPatchProposal{
			{
				Chapter: "03-gtm",
				Risk:    "low",
				Summary: "Fold Acme signal into GTM table",
				NewText: "Acme requires $0.00 error bar.",
			},
		},
	}, nil
}

func (f *fakeSurgicalCompiler) DraftSurgicalPatch(_ context.Context, _ EditorialDraftRequest) (SurgicalPatchResult, error) {
	return SurgicalPatchResult{
		OldText: "| **Parsing** | Manual |",
		NewText: "| **Parsing** | Deterministic $0.00 bar per [Briefing: Dec 16 Acme](/chapters/briefing-2026-12-16-acme) |",
	}, nil
}

func TestSurgicalInPlacePatchAndAppendixGLogSync(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.AutoPatchMasterBook = true
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	book := &fakeEditorialSurgicalBook{
		tocStr: `{"chapters":[{"slug":"briefing-2026-12-15-prev"}]}`,
		fakeBookClient: fakeBookClient{
			patches: map[string]string{
				"briefing-2026-12-15-prev":             "# Previous Leadership Briefing\nKey strategic guidance.",
				"03-gtm":                               "# GTM\n| Area | Status |\n| :--- | :--- |\n| **Parsing** | Manual |",
				"appendix-g-alignment-and-archive-log": "# Appendix G\n## 2. Active Rolling Briefings\n| Date | Briefing | People | Chapters |\n| :--- | :--- | :--- | :--- |\n| **2026-12-15** | [Prev](/chapters/briefing-2026-12-15-prev) | Alice | 03-gtm |\n\n## 3. Historical",
			},
		},
	}
	comp := &fakeSurgicalCompiler{}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		GhostBook: book,
		Compiler:  comp,
	})

	res, err := orch.CompileAndApplyWithMeta(context.Background(), CompileMeta{
		SourceKind:   "meeting",
		SourceRef:    "bot_1",
		Title:        "Acme Call",
		EventTime:    time.Date(2026, 12, 17, 1, 0, 0, 0, time.UTC),
		Participants: []string{"Alice", "Bob"},
		RawContent:   "Acme needs zero error parsing.",
	})
	if err != nil || res.AutoPatched != 2 {
		t.Fatalf("CompileAndApplyWithMeta failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(comp.gotRecentBriefing, "Previous Leadership Briefing") {
		t.Fatalf("expected latest Appendix G briefing fed into Pass 1, got %q", comp.gotRecentBriefing)
	}
	if !strings.Contains(book.created["briefing-2026-12-16-acme"], `\$2M`) {
		t.Fatalf("expected created briefing dollars escaped, got %q", book.created["briefing-2026-12-16-acme"])
	}
	if !strings.Contains(book.patches["03-gtm"], `Deterministic \$0.00 bar`) {
		t.Fatalf("expected surgical in-place table update on 03-gtm, got %q", book.patches["03-gtm"])
	}
	if !strings.Contains(book.patches["appendix-g-alignment-and-archive-log"], "/chapters/briefing-2026-12-16-acme") {
		t.Fatalf("expected Appendix G log row appended, got %q", book.patches["appendix-g-alignment-and-archive-log"])
	}
}

func TestNotifyInterestedSkipsMeetingAttendees(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.Users = append(wl.Users, config.User{
		TelegramID:  10007,
		Handle:      "@diana_ops",
		DisplayName: "Diana Ops",
		Honorific:   "Diana",
		Emails:      []string{"diana.ops@example.com"},
		Tier:        config.TierProactivePilot,
		Timezone:    "America/Los_Angeles",
		Interests:   []string{"platform adoption"},
	})
	var bobName string
	for i := range wl.Users {
		if wl.Users[i].TelegramID == 10002 {
			wl.Users[i].Interests = []string{"platform adoption"}
			bobName = wl.Users[i].DisplayName
		}
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		Gate:      &fakeRelevanceGate{scores: map[string]float64{bobName: 0.94, "Diana Ops": 0.94}},
	})

	// Bob attended the call; Diana did not. Only Diana should receive an interest share DM.
	n := orch.NotifyInterestedTeammatesExcluding(context.Background(), "meeting_recap", "mtg:bot_rollout",
		"Platform Adoption Sync", "Discussed platform adoption rollout.", "", []string{bobName, "External Guest"})
	if n != 1 {
		t.Fatalf("expected 1 DM queued (skipping live attendee Bob), got %d", n)
	}
	pending, _ := st.ListApprovals(context.Background(), "pending", 10)
	if len(pending) != 1 || pending[0].TargetUserID != 10007 {
		t.Fatalf("expected only non-attendee Diana (10007) queued, got %+v", pending)
	}
}

func TestSelfImproveCommandDispatchesPRSandbox(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostbook"}
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	jobs := &fakeSliceJobRunner{}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		CloudRun:  jobs,
	})
	if err := orch.HandleTelegramUpdate(context.Background(), telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: 10001, Type: "private"},
			From: &telegram.User{ID: 10001},
			Text: "/improve acme/ghostbook add unit test for heading linter",
		},
	}); err != nil {
		t.Fatalf("/improve failed: %v", err)
	}
	if len(jobs.dispatched) != 1 || jobs.dispatched[0].Kind != "agent_task" {
		t.Fatalf("expected 1 agent_task dispatch, got %+v", jobs.dispatched)
	}
	if !strings.Contains(jobs.dispatched[0].PayloadJSON, "NEVER push directly to main") {
		t.Fatalf("expected PR-first guardrail in payload, got %s", jobs.dispatched[0].PayloadJSON)
	}
}

type fakeImportanceGate struct {
	HeuristicGate
	scoreByTitle map[string]float64
	defaultScore float64
}

func (f *fakeImportanceGate) ScoreInterestRelevance(_ context.Context, _, _ string, _ []string, summary string) (float64, error) {
	for k, v := range f.scoreByTitle {
		if strings.Contains(summary, k) {
			return v, nil
		}
	}
	return f.defaultScore, nil
}

func (f *fakeImportanceGate) ScoreOutreachImportance(_ context.Context, _, _, _, title, _ string) (float64, error) {
	if v, ok := f.scoreByTitle[title]; ok {
		return v, nil
	}
	return f.defaultScore, nil
}

func TestOutreachImportanceDecisionThresholdGatesAllPaths(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.OutreachImportanceThreshold = 0.90
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -99001, Name: "Core Working Group", Mode: config.ModeApprovalGatedPost, Audience: "Core strategy and product"},
	}
	for i := range wl.Users {
		if wl.Users[i].TelegramID == 10002 {
			wl.Users[i].Interests = []string{"rails"}
		}
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	gate := &fakeImportanceGate{
		defaultScore: 0.70,
		scoreByTitle: map[string]float64{
			"Minor Check":     0.62,
			"Borderline Note": 0.85,
			"Critical Rail":   0.95,
			"Routine Sync":    0.72,
			"Major Discovery": 0.94,
		},
	}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		Gate:      gate,
	})
	ctx := context.Background()

	// 1. Borderline interest share (0.85 < 0.90) is blocked; high-signal (0.95) is queued.
	if n := orch.NotifyInterestedTeammates(ctx, "meeting_recap", "mtg:low", "Borderline Note", "Borderline Note on rails", ""); n != 0 {
		t.Fatalf("expected 0.85 share blocked by 0.90 threshold, got %d", n)
	}
	if n := orch.NotifyInterestedTeammates(ctx, "meeting_recap", "mtg:high", "Critical Rail", "Critical Rail update on rails", ""); n != 1 {
		t.Fatalf("expected 0.95 share allowed, got %d", n)
	}

	// 2. Low-importance group recap (0.72 < 0.90) is blocked; major discovery (0.94) is queued with score saved.
	if id := orch.QueueGroupRecapApproval(ctx, "meeting_recap", "grp:low", "Routine Sync", []string{"Alice", "Bob"}, "Routine weekly sync.", ""); id != "" {
		t.Fatalf("expected low-importance group recap skipped, got %q", id)
	}
	grpID := orch.QueueGroupRecapApproval(ctx, "meeting_recap", "grp:high", "Major Discovery", []string{"Alice", "Bob"}, "Major external client discovery.", "https://book.example.com/chapters/briefing-1")
	if grpID == "" {
		t.Fatal("expected high-importance group recap queued")
	}
	apr, _ := st.GetApproval(ctx, grpID)
	var gMeta GroupPostMeta
	_ = json.Unmarshal([]byte(apr.MetadataJSON), &gMeta)
	if gMeta.ImportanceScore < 0.93 {
		t.Fatalf("expected ImportanceScore=0.94 persisted in GroupPostMeta, got %+v", gMeta)
	}

	// 3. Agent loop queue_teammate_outreach blocks low-importance (0.62) and allows critical (0.95).
	lowRes, err := orch.executeAgentTool(ctx, false, config.User{TelegramID: 10001}, "queue_teammate_outreach", map[string]any{
		"telegram_id": 10002,
		"title":       "Minor Check",
		"question":    "Any minor updates?",
	})
	if err != nil || lowRes["status"] != "skipped_low_importance" {
		t.Fatalf("expected agent outreach skipped_low_importance, got %+v err=%v", lowRes, err)
	}
	highRes, err := orch.executeAgentTool(ctx, false, config.User{TelegramID: 10001}, "queue_teammate_outreach", map[string]any{
		"telegram_id": 10002,
		"title":       "Critical Rail",
		"question":    "Confirm custody rule before launch?",
	})
	if err != nil || highRes["status"] != "queued_for_admin_approval" {
		t.Fatalf("expected critical agent outreach queued, got %+v err=%v", highRes, err)
	}
}

func TestGroupMentionButtonsHybridOwnerAndSendRollback(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -99010, Name: "Pilot Test Group", Mode: config.ModeApprovalGatedPost, Audience: "Internal test"},
	}
	for i := range wl.Users {
		if wl.Users[i].TelegramID == 10002 {
			wl.Users[i].Handle = "@bob_exec"
		}
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "group_mention.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
	})
	ctx := context.Background()
	if _, err := orch.SeedInitialGaps(ctx); err != nil {
		t.Fatalf("SeedInitialGaps: %v", err)
	}

	metaBytes, _ := json.Marshal(ProactiveDMMeta{
		Options: []string{"직접 송금 가능", "내부 확인 중"},
	})
	aprID, err := st.CreateApproval(ctx, store.Approval{
		Kind:         "proactive_dm",
		TargetUserID: 10002,
		TicketID:     "T1-001",
		Body:         "Bob님, PB 직접 송금 규칙 확인 부탁드립니다.",
		MetadataJSON: string(metaBytes),
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}

	// 1. Failed DM send (e.g. Telegram 400 chat not found) rolls approval back to pending.
	tg.sendErr = errors.New(`telegram sendMessage status 400: {"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`)
	if _, err := orch.ReviewOutreachApproval(ctx, aprID, "approve", "", nil, 0, "", 10001); err == nil {
		t.Fatal("expected error when Telegram send fails")
	}
	afterFail, err := st.GetApproval(ctx, aprID)
	if err != nil || afterFail.Status != "pending" {
		t.Fatalf("expected failed approval rolled back to pending, got status=%q err=%v", afterFail.Status, err)
	}
	tg.sendErr = nil

	// 2. Delivering to an unlisted/silent group fails closed and rolls back to pending.
	if _, err := orch.ReviewOutreachApproval(ctx, aprID, "approve", "", nil, -1001000001, "", 10001); !errors.Is(err, policy.ErrSilentGroupWriteBlocked) {
		t.Fatalf("expected ErrSilentGroupWriteBlocked for silent group delivery, got %v", err)
	}
	afterSilent, _ := st.GetApproval(ctx, aprID)
	if afterSilent.Status != "pending" {
		t.Fatalf("expected approval still pending after silent group block, got %q", afterSilent.Status)
	}

	// 3. Delivering to an approval-gated group prepends @bob_exec and sends option buttons without mute7d.
	decided, err := orch.ReviewOutreachApproval(ctx, aprID, "approve", "", nil, -99010, "", 10001)
	if err != nil || decided.Status != "approved" {
		t.Fatalf("ReviewOutreachApproval group delivery: %v (status=%q)", err, decided.Status)
	}
	if len(tg.sent) != 1 || tg.sent[0].ChatID != -99010 || !strings.HasPrefix(tg.sent[0].Text, "@bob_exec ") {
		t.Fatalf("expected @bob_exec mention in approval-gated group -99010, got %+v", tg.sent)
	}
	if len(tg.markups) != 1 || tg.markups[0] == nil || len(tg.markups[0].InlineKeyboard) != 2 {
		t.Fatalf("expected 2 group option rows without mute7d, got %+v", tg.markups)
	}
	for _, row := range tg.markups[0].InlineKeyboard {
		for _, btn := range row {
			if strings.HasPrefix(btn.CallbackData, "mute7d") {
				t.Fatalf("group outreach must not include personal mute7d button: %+v", btn)
			}
		}
	}

	// 4. Hybrid callback: another whitelisted teammate (10003) clicking in group records peer input and keeps ticket open.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:      "cb_peer",
			From:    telegram.User{ID: 10003},
			Message: &telegram.Message{MessageID: 55, Chat: telegram.Chat{ID: -99010, Type: "supergroup"}, Text: "@bob_exec Bob님, PB 직접 송금 규칙 확인 부탁드립니다."},
			Data:    "opt:" + aprID + ":1",
		},
	}); err != nil {
		t.Fatalf("peer callback: %v", err)
	}
	if len(tg.edits) != 1 || !strings.Contains(tg.edits[0], "💬") {
		t.Fatalf("expected peer callback to append peer note via EditMessageText, got %+v", tg.edits)
	}
	ticketAfterPeer, err := st.GetTicket(ctx, "T1-001")
	if err != nil || ticketAfterPeer.Status == "resolved" {
		t.Fatalf("peer click must NOT resolve ticket for named owner, got status=%q err=%v", ticketAfterPeer.Status, err)
	}
	peerNotes, err := st.ListPrivateNotesForUser(ctx, 10003, false, 10)
	if err != nil {
		t.Fatalf("ListPrivateNotesForUser: %v", err)
	}
	foundPeerNote := false
	for _, n := range peerNotes {
		if n.SourceKind == "group_button_peer_input" && n.OwnerUserID == 10003 {
			foundPeerNote = true
		}
	}
	if !foundPeerNote {
		t.Fatalf("expected group_button_peer_input private note for peer 10003, got %+v", peerNotes)
	}

	// 5. Named owner (10002) clicking in group resolves the ticket authoritatively and marks message resolved.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:      "cb_owner",
			From:    telegram.User{ID: 10002},
			Message: &telegram.Message{MessageID: 55, Chat: telegram.Chat{ID: -99010, Type: "supergroup"}, Text: "@bob_exec Bob님, PB 직접 송금 규칙 확인 부탁드립니다."},
			Data:    "opt:" + aprID + ":0",
		},
	}); err != nil {
		t.Fatalf("owner callback: %v", err)
	}
	if len(tg.edits) != 2 || !strings.Contains(tg.edits[1], "✅") {
		t.Fatalf("expected owner callback to edit message with ✅ confirmation, got %+v", tg.edits)
	}
	ticketAfterOwner, err := st.GetTicket(ctx, "T1-001")
	if err != nil || ticketAfterOwner.Status != "resolved" {
		t.Fatalf("owner click must resolve ticket T1-001, got status=%q err=%v", ticketAfterOwner.Status, err)
	}

	// 6. Direct Telegram reply to bot message in approval-gated group captures note silently (zero group replies).
	sentBeforeReply := len(tg.sent)
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 77,
			Chat:      telegram.Chat{ID: -99010, Type: "supergroup"},
			From:      &telegram.User{ID: 10002},
			Text:      "확인했습니다. PB 직접 송금 가능합니다.",
			ReplyToMessage: &telegram.Message{
				MessageID: 76,
				From:      &telegram.User{ID: 999999, IsBot: true, Username: "ghostteam_bot"},
				Text:      "@bob_exec Bob님, PB 직접 송금 규칙 확인 부탁드립니다.",
			},
		},
	}); err != nil {
		t.Fatalf("group thread reply: %v", err)
	}
	for _, m := range tg.sent[sentBeforeReply:] {
		if m.ChatID == -99010 {
			t.Fatalf("group reply capture must never post unsolicited reply into group, got %+v", m)
		}
	}
	replyNotes, _ := st.ListPrivateNotesForUser(ctx, 10002, false, 10)
	foundReplyNote := false
	for _, n := range replyNotes {
		if n.SourceKind == "telegram_group_reply" && strings.Contains(n.Content, "PB 직접 송금 가능합니다") {
			foundReplyNote = true
		}
	}
	if !foundReplyNote {
		t.Fatalf("expected telegram_group_reply note captured silently, got %+v", replyNotes)
	}
}

func TestPassiveGroupDigestSweepCompilesSilentAndApprovalGroupsWithZeroOutbound(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.AutoPatchMasterBook = true
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -99020, Name: "Core Working Group", Mode: config.ModeApprovalGatedPost, Audience: "Core product"},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "passive_digest.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	book := &fakeBookClient{}
	comp := &fakeCompiler{
		res: CompilationResult{
			BookPatches: []ChapterPatchProposal{
				{
					Chapter:  "04-rails",
					Risk:     "low",
					Citation: "Telegram group digest",
					NewText:  "Custody remains strictly zero-custody on PB rails.",
					Summary:  "Synced passive group discussion into chapter 04",
				},
			},
		},
	}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		GhostBook: book,
		Compiler:  comp,
	})
	ctx := context.Background()

	// 1. Trivial ack and service join event produce zero digests and zero compiler calls.
	_ = orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 1,
			Chat:      telegram.Chat{ID: -1001000001, Type: "group", Title: "Silent Room"},
			From:      &telegram.User{ID: 10002},
			Text:      "hi",
		},
	})
	_ = orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 2,
			Chat:      telegram.Chat{ID: -99020, Type: "group", Title: "Core Working Group"},
			From:      &telegram.User{ID: 10001},
		},
	})
	digested, compiled, err := orch.RunPassiveGroupDigestSweep(ctx, time.Now().UTC())
	if err != nil || digested != 0 || compiled != 0 {
		t.Fatalf("expected 0 digests for trivial ack/service event, got digested=%d compiled=%d err=%v", digested, compiled, err)
	}

	// 2. Substantive messages in BOTH silent_observer_only (-1001000001) and approval_gated_post (-99020) compile with ZERO outbound sends.
	_ = orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 3,
			Chat:      telegram.Chat{ID: -1001000001, Type: "group", Title: "Silent Room"},
			From:      &telegram.User{ID: 10002},
			Text:      "MAS counsel confirmed zero-custody direct PB wires require no CMS license.",
		},
	})
	_ = orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 4,
			Chat:      telegram.Chat{ID: -99020, Type: "group", Title: "Core Working Group"},
			From:      &telegram.User{ID: 10003},
			Text:      "Prototype v0.2 deal comparison table is ready for tomorrow's SFO walkthrough.",
		},
	})
	digested, compiled, err = orch.RunPassiveGroupDigestSweep(ctx, time.Now().UTC())
	if err != nil || digested != 2 || compiled != 2 {
		t.Fatalf("expected 2 digested rooms and 2 compiled patches, got digested=%d compiled=%d err=%v", digested, compiled, err)
	}
	for _, m := range tg.sent {
		if m.ChatID < 0 || m.Kind != policy.KindAdminControl {
			t.Fatalf("passive group digest sweep must send ZERO group replies or teammate DMs, got %+v", m)
		}
		if !strings.Contains(m.Text, "<i>Trigger: Telegram Group Digest,") {
			t.Fatalf("expected Master Book Updated notification to include human-readable Trigger line, got %q", m.Text)
		}
	}
	notes, err := st.ListPrivateNotesForUser(ctx, 10001, false, 10)
	if err != nil || len(notes) < 2 {
		t.Fatalf("expected at least 2 working_draft notes saved from passive group sweep, got %+v err=%v", notes, err)
	}

	// 3. Re-running sweep immediately processes zero duplicate events because cursor advanced.
	digested2, compiled2, err := orch.RunPassiveGroupDigestSweep(ctx, time.Now().UTC())
	if err != nil || digested2 != 0 || compiled2 != 0 {
		t.Fatalf("expected 0 duplicate work on second sweep, got digested=%d compiled=%d err=%v", digested2, compiled2, err)
	}
}

type fakeAttachmentSynth struct {
	TemplateSynthesizer
	summaries map[string]string
}

func (f fakeAttachmentSynth) TranscribeVoice(_ context.Context, _ []byte, _ string) (string, error) {
	return "Quarterly liquidity confirmed at 2.5% cash yield.", nil
}

func (f fakeAttachmentSynth) AnalyzeAttachment(_ context.Context, _ []byte, _, fileName, _ string) (string, error) {
	if s, ok := f.summaries[fileName]; ok {
		return s, nil
	}
	return "Extracted summary for " + fileName, nil
}

type fakeURLFetcher struct {
	pages map[string]string
}

func (f fakeURLFetcher) FetchURL(_ context.Context, rawURL string) (string, error) {
	if p, ok := f.pages[rawURL]; ok {
		return p, nil
	}
	return "", errors.New("not found")
}

func TestPassiveGroupDigestIngestsAttachmentsOfficeVoiceAndHiddenURLs(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "attach_digest.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Build a minimal valid in-memory .pptx archive to verify pure-Go OOXML text extraction.
	var pptBuf bytes.Buffer
	zw := zip.NewWriter(&pptBuf)
	slideW, _ := zw.Create("ppt/slides/slide1.xml")
	_, _ = slideW.Write([]byte(`<p:sld><a:t>Q1 Tokenization Roadmap</a:t><a:t>Zero-Custody Target Launch May 2027</a:t></p:sld>`))
	_ = zw.Close()

	pol := policy.New(wl, st)
	tg := &fakeTG{
		pol:   pol,
		store: st,
		files: map[string][]byte{
			"pdf_memo_1":  []byte("%PDF-1.7 sample memo"),
			"pptx_deck_1": pptBuf.Bytes(),
			"photo_hi_1":  []byte("\xff\xd8\xff\xe0jpeg-bytes"),
			"voice_grp_1": []byte("OggS-group-voice"),
		},
	}
	synth := fakeAttachmentSynth{
		TemplateSynthesizer: TemplateSynthesizer{BookURL: wl.GhostbookURL},
		summaries: map[string]string{
			"term_sheet.pdf": "Credit fund targets 3% quarterly distribution with 2-year lockup.",
			"photo.jpg":      "Whiteboard diagram showing PB direct wire settlement flow.",
		},
	}
	fetcher := fakeURLFetcher{
		pages: map[string]string{
			"https://mas.example.org/circular-13o": "MAS Circular 13O: family office tax incentive threshold remains S$20M.",
			"https://news.example.org/gpu-credit":  "GPU financing note: 18-month amortizing yield structure.",
		},
	}
	var capturedRaw string
	capComp := captureCompiler{onCompile: func(req CompileKnowledgeRequest) { capturedRaw = req.RawContent }}
	orch := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Policy:      pol,
		Telegram:    tg,
		Synthesizer: synth,
		URLFetcher:  fetcher,
		Compiler:    capComp,
	})
	ctx := context.Background()

	// 1. PDF attachment with caption.
	_ = orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 10,
			Chat:      telegram.Chat{ID: -1001000001, Type: "group", Title: "Silent Room"},
			From:      &telegram.User{ID: 10002},
			Caption:   "Sharing term sheet",
			Document:  &telegram.Document{FileID: "pdf_memo_1", FileName: "term_sheet.pdf", MimeType: "application/pdf"},
		},
	})
	// 2. Office .pptx deck with NO caption.
	_ = orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 11,
			Chat:      telegram.Chat{ID: -1001000001, Type: "group", Title: "Silent Room"},
			From:      &telegram.User{ID: 10002},
			Document:  &telegram.Document{FileID: "pptx_deck_1", FileName: "roadmap.pptx"},
		},
	})
	// 3. Screenshot photo with NO caption (picks highest-res photo_hi_1).
	_ = orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 12,
			Chat:      telegram.Chat{ID: -1001000001, Type: "group", Title: "Silent Room"},
			From:      &telegram.User{ID: 10003},
			Photo: []telegram.PhotoSize{
				{FileID: "photo_lo_1", Width: 90, Height: 90},
				{FileID: "photo_hi_1", Width: 1280, Height: 720},
			},
		},
	})
	// 4. Group voice note.
	_ = orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 13,
			Chat:      telegram.Chat{ID: -1001000001, Type: "group", Title: "Silent Room"},
			From:      &telegram.User{ID: 10002},
			Voice:     &telegram.Voice{FileID: "voice_grp_1", Duration: 14, MimeType: "audio/ogg"},
		},
	})
	// 5. Message with BOTH a hidden text_link entity AND a visible bare URL.
	_ = orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 14,
			Chat:      telegram.Chat{ID: -1001000001, Type: "group", Title: "Silent Room"},
			From:      &telegram.User{ID: 10003},
			Text:      "Check MAS circular here and also https://news.example.org/gpu-credit.",
			Entities: []telegram.MessageEntity{
				{Type: "text_link", Offset: 6, Length: 12, URL: "https://mas.example.org/circular-13o"},
			},
		},
	})

	digested, _, err := orch.RunPassiveGroupDigestSweep(ctx, time.Now().UTC())
	if err != nil || digested != 1 {
		t.Fatalf("expected 1 digested room, got digested=%d err=%v", digested, err)
	}
	for _, want := range []string{
		"Credit fund targets 3% quarterly distribution",
		"Q1 Tokenization Roadmap",
		"Whiteboard diagram showing PB direct wire settlement flow",
		"Quarterly liquidity confirmed at 2.5% cash yield",
		"MAS Circular 13O: family office tax incentive threshold remains S$20M",
		"GPU financing note: 18-month amortizing yield structure",
	} {
		if !strings.Contains(capturedRaw, want) {
			t.Fatalf("expected compiled group digest to include %q, got:\n%s", want, capturedRaw)
		}
	}
	if len(tg.sent) != 0 {
		t.Fatalf("silent group attachment/link sweep must send ZERO outbound messages, got %+v", tg.sent)
	}

	// Verify multi-turn agent tool search_chat_history finds the digested attachment/URL history while isolating private_only notes.
	_, _ = st.CreatePrivateNote(ctx, store.PrivateNote{
		OwnerUserID: 10001,
		SourceKind:  "dm",
		Sensitivity: "private_only",
		Content:     "Top-secret HR note secret777",
	})
	res, err := orch.executeAgentTool(ctx, true, config.User{TelegramID: 10002}, "search_chat_history", map[string]any{
		"query": "Tokenization Roadmap",
	})
	if err != nil || res["count"].(int) == 0 {
		t.Fatalf("expected search_chat_history to find digested pptx roadmap, got %+v err=%v", res, err)
	}
	privRes, err := orch.executeAgentTool(ctx, true, config.User{TelegramID: 10002}, "search_chat_history", map[string]any{
		"query": "secret777",
	})
	if err != nil || privRes["count"].(int) != 0 {
		t.Fatalf("expected search_chat_history to block other user's private_only note, got %+v err=%v", privRes, err)
	}
}

type captureCompiler struct {
	onCompile func(CompileKnowledgeRequest)
}

func (c captureCompiler) CompileKnowledge(_ context.Context, req CompileKnowledgeRequest) (CompilationResult, error) {
	if c.onCompile != nil {
		c.onCompile(req)
	}
	return CompilationResult{}, nil
}

func FuzzExtractOOXMLText(f *testing.F) {
	f.Add([]byte("not a zip file"))
	f.Add([]byte("PK\x03\x04corrupted"))
	f.Fuzz(func(t *testing.T, data []byte) {
		// Must never panic or exhaust memory on arbitrary/malformed ZIP bytes.
		_ = extractOOXMLText(data)
	})
}

func TestGroupOnlyOutreachBlocksOneToOneAndSupportsOptionalMention(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.GroupOnlyOutreach = true
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -99050, Name: "Sandbox Group", Mode: config.ModeApprovalGatedPost},
	}
	for i := range wl.Users {
		if wl.Users[i].TelegramID == 10002 {
			wl.Users[i].Handle = "@bob_exec"
			wl.Users[i].Interests = []string{"rails"}
		}
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "group_only.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg})
	ctx := context.Background()

	// 1. GroupOnlyOutreach suppresses 1:1 interest_share DM proposals.
	if n := orch.NotifyInterestedTeammates(ctx, "meeting_recap", "mtg:1", "Rails Update", "Important rails custody update", "https://book.example.com/chapters/04-rails"); n != 0 {
		t.Fatalf("expected 0 1:1 interest DMs when GroupOnlyOutreach=true, got %d", n)
	}

	// 2. Approving without a group target (deliveryChatID=0) fails closed and stays pending.
	aprID, err := st.CreateApproval(ctx, store.Approval{
		Kind:         "proactive_dm",
		TargetUserID: 10002,
		Body:         "Confirm custody rail?",
		MetadataJSON: `{"options":["Confirmed","Need check"]}`,
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	if _, err := orch.ReviewOutreachApprovalWithMention(ctx, aprID, "approve", "", nil, 0, true, "", 10001); err == nil {
		t.Fatal("expected error blocking 1:1 DM when GroupOnlyOutreach=true")
	}

	// 3. Approving to approval-gated group with includeMention=false sends without prepending @bob_exec.
	if _, err := orch.ReviewOutreachApprovalWithMention(ctx, aprID, "approve", "", nil, -99050, false, "", 10001); err != nil {
		t.Fatalf("group send without mention failed: %v", err)
	}
	if len(tg.sent) != 1 || tg.sent[0].ChatID != -99050 || strings.Contains(tg.sent[0].Text, "@bob_exec") {
		t.Fatalf("expected group send without @bob_exec mention, got %+v", tg.sent)
	}

	// 4. User without Telegram @username uses native tg://user?id= HTML mention inline without duplicating their name.
	for i := range wl.Users {
		if wl.Users[i].TelegramID == 10003 {
			wl.Users[i].Handle = ""
			wl.Users[i].Honorific = "Carol 매니저님"
		}
	}
	_ = wl.Validate()
	aprNoHandle, err := st.CreateApproval(ctx, store.Approval{
		Kind:         "proactive_dm",
		TargetUserID: 10003,
		Body:         "Carol 매니저님, UI 시안 확인 부탁드립니다.",
		MetadataJSON: `{"options":["확인 완료","수정 필요"]}`,
	})
	if err != nil {
		t.Fatalf("CreateApproval no-handle: %v", err)
	}
	if _, err := orch.ReviewOutreachApprovalWithMention(ctx, aprNoHandle, "approve", "", nil, -99050, true, "", 10001); err != nil {
		t.Fatalf("group send with tg://user?id= fallback failed: %v", err)
	}
	last := tg.sent[len(tg.sent)-1]
	wantTag := `<a href="tg://user?id=10003">Carol 매니저님</a>`
	if last.ParseMode != "HTML" || !strings.Contains(last.Text, wantTag) || strings.Count(last.Text, "Carol 매니저님") != 1 {
		t.Fatalf("expected inline tg://user?id= HTML mention without duplicate name, got mode=%q text=%q", last.ParseMode, last.Text)
	}
}

func TestCallbackInstantFeedbackOrderingButtonClearAndDedup(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -99060, Name: "Sandbox Group", Mode: config.ModeApprovalGatedPost},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "cb_regression.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var sequence []string
	compileCalls := 0
	pol := policy.New(wl, st)
	tg := &fakeTG{
		pol:    pol,
		store:  st,
		onAck:  func() { sequence = append(sequence, "ack") },
		onEdit: func() { sequence = append(sequence, "edit") },
	}
	comp := captureCompiler{onCompile: func(_ CompileKnowledgeRequest) {
		compileCalls++
		sequence = append(sequence, "compile")
	}}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, Compiler: comp})
	ctx := context.Background()

	aprID, err := st.CreateApproval(ctx, store.Approval{
		Kind:         "proactive_dm",
		TargetUserID: 10002,
		Body:         "Confirm custody rail?",
		MetadataJSON: `{"options":["Confirmed","Need check"]}`,
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}

	// 1. Peer tap keeps inline buttons intact and fires ack + edit with 💬.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:      "cb_peer_1",
			From:    telegram.User{ID: 10003},
			Message: &telegram.Message{MessageID: 88, Chat: telegram.Chat{ID: -99060, Type: "group"}, Text: "Confirm custody rail?"},
			Data:    "opt:" + aprID + ":1",
		},
	}); err != nil {
		t.Fatalf("peer callback: %v", err)
	}
	if len(tg.editMarkups) != 1 || tg.editMarkups[0] == nil || len(tg.editMarkups[0].InlineKeyboard) != 2 {
		t.Fatalf("peer click must keep 2 buttons live for owner, got %+v", tg.editMarkups)
	}

	// 2. Owner tap MUST fire ack -> edit (clearing buttons) BEFORE compile runs.
	sequence = nil
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:      "cb_owner_1",
			From:    telegram.User{ID: 10002},
			Message: &telegram.Message{MessageID: 88, Chat: telegram.Chat{ID: -99060, Type: "group"}, Text: "Confirm custody rail?"},
			Data:    "opt:" + aprID + ":0",
		},
	}); err != nil {
		t.Fatalf("owner callback: %v", err)
	}
	if strings.Join(sequence, ",") != "ack,edit,compile" {
		t.Fatalf("expected instant feedback order ack,edit,compile; got %v", sequence)
	}
	if len(tg.editMarkups) != 2 || tg.editMarkups[1] == nil || len(tg.editMarkups[1].InlineKeyboard) != 0 {
		t.Fatalf("owner click must clear inline buttons (empty keyboard), got %+v", tg.editMarkups[1])
	}

	// 3. Stale duplicate tap on an already-resolved (✅) message is deduplicated with ZERO extra compile calls.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:      "cb_dup_1",
			From:    telegram.User{ID: 10002},
			Message: &telegram.Message{MessageID: 88, Chat: telegram.Chat{ID: -99060, Type: "group"}, Text: tg.edits[1]},
			Data:    "opt:" + aprID + ":0",
		},
	}); err != nil {
		t.Fatalf("dup callback: %v", err)
	}
	if compileCalls != 1 {
		t.Fatalf("expected duplicate click deduplicated (1 total compile), got %d", compileCalls)
	}
}

type movedOrMissingBook struct {
	fakeBookClient
	failMissing bool
}

func (m *movedOrMissingBook) ReadChapter(_ context.Context, slug string) (string, error) {
	if slug == "appendix-old" {
		return `{"lifecycle_status":"moved","moved_to_slug":"appendix-live","revision_sha":"old123"}`, nil
	}
	if slug == "appendix-live" {
		return `{"lifecycle_status":"current","revision_sha":"live456","content_markdown":"Old link"}`, nil
	}
	return "", errors.New("chapter or revision not found: " + slug)
}

func (m *movedOrMissingBook) PatchChapter(_ context.Context, slug, msg, content string) error {
	if m.failMissing && slug == "appendix-missing" {
		return errors.New("chapter or revision not found: appendix-missing")
	}
	return m.fakeBookClient.PatchChapter(context.Background(), slug, msg, content)
}

func TestAutoPatchFollowsMovedSlugAndSuppressesBrokenApprovalFallback(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.AutoPatchMasterBook = true
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "moved_slug.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	book := &movedOrMissingBook{failMissing: true}
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	comp := &fakeCompiler{
		res: CompilationResult{
			BookPatches: []ChapterPatchProposal{
				{
					Chapter:  "appendix-old",
					Risk:     "low",
					OldText:  "Old link",
					NewText:  "Fixed link",
					Summary:  "Fix link via moved slug redirect",
					Citation: "Link hygiene check",
				},
				{
					Chapter:  "appendix-missing",
					Risk:     "low",
					NewText:  "Cannot patch nonexistent chapter",
					Summary:  "Missing slug should not queue approval",
					Citation: "Link hygiene check",
				},
			},
		},
	}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, GhostBook: book, Compiler: comp})
	ctx := context.Background()

	out, err := orch.CompileAndApply(ctx, "goal", "goal_1", 10001, "Link check", "Check links")
	if err != nil {
		t.Fatalf("CompileAndApply: %v", err)
	}
	if out.AutoPatched != 1 || out.QueuedPatches != 0 {
		t.Fatalf("expected 1 auto-patch (redirected) and 0 queued approvals, got %+v", out)
	}
	if got := book.patches["appendix-live"]; !strings.Contains(got, "Fixed link") {
		t.Fatalf("expected moved chapter redirect to patch appendix-live, got %+v", book.patches)
	}
	pending, err := st.ListApprovals(ctx, "pending", 10)
	if err != nil {
		t.Fatalf("ListApprovals: %v", err)
	}
	for _, a := range pending {
		if a.Kind == "book_patch" {
			t.Fatalf("unexpected broken book_patch approval queued under AutoPatchMasterBook: %+v", a)
		}
	}
}
