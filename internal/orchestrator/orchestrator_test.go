package orchestrator

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wjkoh/ghostdesk/internal/config"
	"github.com/wjkoh/ghostdesk/internal/email"
	"github.com/wjkoh/ghostdesk/internal/policy"
	"github.com/wjkoh/ghostdesk/internal/store"
	"github.com/wjkoh/ghostdesk/internal/telegram"
)

type fakeTG struct {
	pol   *policy.Engine
	store *store.Store
	sent  []policy.TelegramRequest
	acks  []string
	files map[string][]byte
}

func (f *fakeTG) DownloadFile(_ context.Context, fileID string) ([]byte, string, error) {
	if data, ok := f.files[fileID]; ok {
		return data, "audio/ogg", nil
	}
	return []byte("OggS-default"), "audio/ogg", nil
}

func (f *fakeTG) SendMessage(ctx context.Context, req policy.TelegramRequest, _ *telegram.InlineKeyboardMarkup) (policy.Decision, error) {
	dec, err := f.pol.CheckTelegramSend(ctx, req)
	if err != nil {
		return dec, err
	}
	if dec.Allow {
		f.sent = append(f.sent, req)
		if req.Kind == policy.KindProactiveQuestion && dec.DayKey != "" {
			_ = f.store.RecordOutbound(ctx, req.ChatID, "telegram", string(req.Kind), dec.DayKey)
		}
	}
	return dec, nil
}

func (f *fakeTG) AnswerCallback(_ context.Context, _, text string) error {
	f.acks = append(f.acks, text)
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

	// 6. Inbound internal email generates <=300-char 3-line summary reply.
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
