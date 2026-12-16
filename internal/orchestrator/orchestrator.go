package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wjkoh/ghostdesk/internal/config"
	"github.com/wjkoh/ghostdesk/internal/email"
	"github.com/wjkoh/ghostdesk/internal/ghostbook"
	"github.com/wjkoh/ghostdesk/internal/policy"
	"github.com/wjkoh/ghostdesk/internal/store"
	"github.com/wjkoh/ghostdesk/internal/telegram"
)

type ContradictionCheck struct {
	Conflict bool
	Reason   string
}

type DecisionGate interface {
	CheckContradiction(ctx context.Context, chapter, text string) (ContradictionCheck, error)
}

type Synthesizer interface {
	SummarizeEmail(ctx context.Context, msg email.InboundEmail, maxChars int) (string, error)
	TranscribeVoice(ctx context.Context, audio []byte, mimeType string) (string, error)
}

type HeuristicGate struct{}

func (HeuristicGate) CheckContradiction(_ context.Context, _, text string) (ContradictionCheck, error) {
	lower := strings.ToLower(text)
	triggers := []string{
		"pb 등록 필수",
		"외부 송금이 막힌다",
		"custody required",
		"advisory license required",
		"cannot wire directly",
	}
	for _, tr := range triggers {
		if strings.Contains(lower, tr) {
			return ContradictionCheck{
				Conflict: true,
				Reason:   "potential zero-custody or non-advisory invariant conflict detected",
			}, nil
		}
	}
	return ContradictionCheck{Conflict: false}, nil
}

type TemplateSynthesizer struct {
	BookURL string
}

func (s TemplateSynthesizer) SummarizeEmail(_ context.Context, msg email.InboundEmail, maxChars int) (string, error) {
	subj := strings.TrimSpace(msg.Subject)
	if subj == "" {
		subj = "Forwarded Document"
	}
	summary := fmt.Sprintf("1) Received: %s\n2) Logged with %d attachment(s) for verification.\n3) Full record: %s", subj, len(msg.Attachments), s.BookURL)
	return truncateRunes(summary, maxChars), nil
}

func (TemplateSynthesizer) TranscribeVoice(_ context.Context, audio []byte, mimeType string) (string, error) {
	if strings.TrimSpace(mimeType) == "" {
		mimeType = "audio/ogg"
	}
	return fmt.Sprintf("Voice note captured (%d bytes, %s).", len(audio), mimeType), nil
}

type Orchestrator struct {
	wl     *config.Whitelist
	store  *store.Store
	policy *policy.Engine
	tg     telegram.Sender
	voice  telegram.FileDownloader
	mail   email.Sender
	book   ghostbook.BookClient
	gate   DecisionGate
	synth  Synthesizer
	log    *slog.Logger
}

type Dependencies struct {
	Whitelist       *config.Whitelist
	Store           *store.Store
	Policy          *policy.Engine
	Telegram        telegram.Sender
	VoiceDownloader telegram.FileDownloader
	Email           email.Sender
	Ghostbook       ghostbook.BookClient
	Gate            DecisionGate
	Synthesizer     Synthesizer
	Logger          *slog.Logger
}

func New(deps Dependencies) *Orchestrator {
	gate := deps.Gate
	if gate == nil {
		gate = HeuristicGate{}
	}
	synth := deps.Synthesizer
	if synth == nil {
		synth = TemplateSynthesizer{BookURL: deps.Whitelist.GhostbookURL}
	}
	lg := deps.Logger
	if lg == nil {
		lg = slog.Default()
	}
	voice := deps.VoiceDownloader
	if voice == nil && deps.Telegram != nil {
		if dl, ok := deps.Telegram.(telegram.FileDownloader); ok {
			voice = dl
		}
	}
	return &Orchestrator{
		wl:     deps.Whitelist,
		store:  deps.Store,
		policy: deps.Policy,
		tg:     deps.Telegram,
		voice:  voice,
		mail:   deps.Email,
		book:   deps.Ghostbook,
		gate:   gate,
		synth:  synth,
		log:    lg,
	}
}

func (o *Orchestrator) SeedInitialGaps(ctx context.Context) (int, error) {
	count := 0
	for _, g := range o.wl.InitialGaps {
		if err := o.store.UpsertTicket(ctx, store.Ticket{
			ID:       g.ID,
			Title:    g.Title,
			Chapter:  g.Chapter,
			Owners:   g.Owners,
			Question: g.Question,
			Status:   "open",
		}); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

func (o *Orchestrator) HandleTelegramUpdate(ctx context.Context, upd telegram.Update) error {
	if upd.CallbackQuery != nil {
		return o.handleCallback(ctx, upd.CallbackQuery)
	}
	if upd.Message == nil {
		return nil
	}
	msg := upd.Message

	// Silent group observation path: store only, strictly zero outbound replies.
	if msg.Chat.ID < 0 || o.wl.IsSilentGroup(msg.Chat.ID) {
		raw, _ := json.Marshal(msg)
		_, err := o.store.RecordEvent(ctx, store.Event{
			Channel:     "telegram_group",
			Direction:   "inbound",
			ChatID:      msg.Chat.ID,
			UserID:      senderID(msg),
			PayloadJSON: string(raw),
		})
		o.log.Info("scout recorded silent group event", "chat_id", msg.Chat.ID)
		return err
	}

	userID := senderID(msg)
	user, ok := o.wl.LookupUser(userID)
	if !ok {
		o.log.Warn("ignored telegram DM from unlisted user", "user_id", userID)
		return nil
	}
	raw, _ := json.Marshal(msg)
	_, _ = o.store.RecordEvent(ctx, store.Event{
		Channel:     "telegram_dm",
		Direction:   "inbound",
		ChatID:      msg.Chat.ID,
		UserID:      userID,
		PayloadJSON: string(raw),
	})

	text := strings.TrimSpace(msg.Text)
	if text == "" {
		text = strings.TrimSpace(msg.Caption)
	}

	// Voice-note capture: download via Telegram getFile and transcribe via Synthesizer.
	if msg.Voice != nil && strings.TrimSpace(msg.Voice.FileID) != "" && o.voice != nil {
		audioBytes, contentType, err := o.voice.DownloadFile(ctx, msg.Voice.FileID)
		if err != nil {
			return fmt.Errorf("download voice note: %w", err)
		}
		mimeType := strings.TrimSpace(msg.Voice.MimeType)
		if mimeType == "" {
			mimeType = contentType
		}
		transcript, err := o.synth.TranscribeVoice(ctx, audioBytes, mimeType)
		if err != nil {
			return fmt.Errorf("transcribe voice note: %w", err)
		}
		transcript = strings.TrimSpace(transcript)
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			ActorID:    user.TelegramID,
			EventType:  "voice_note_transcribed",
			BeforeText: fmt.Sprintf("file_id=%s duration=%ds mime=%s", msg.Voice.FileID, msg.Voice.Duration, mimeType),
			AfterText:  transcript,
			Decision:   "transcribed",
		})
		if transcript != "" {
			if text == "" {
				text = transcript
			} else {
				text = text + "\n" + transcript
			}
		}
	}

	// Admin kill switch commands.
	if user.Tier == config.TierPilotAdmin {
		if strings.HasPrefix(text, "/pause") {
			if err := o.store.SetPaused(ctx, true, "admin_command"); err != nil {
				return err
			}
			_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID: user.TelegramID,
				Kind:   policy.KindAdminControl,
				Text:   "GhostDesk paused. All outbound traffic halted.",
			}, nil)
			return err
		}
		if strings.HasPrefix(text, "/resume") {
			if err := o.store.SetPaused(ctx, false, "admin_resume"); err != nil {
				return err
			}
			_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID: user.TelegramID,
				Kind:   policy.KindAdminControl,
				Text:   "GhostDesk resumed.",
			}, nil)
			return err
		}
	}

	// Flexible natural-language or command snooze (e.g., holiday pause).
	if dur, matched := parseSnoozeRequest(text); matched {
		until := time.Now().UTC().Add(dur)
		if err := o.store.SetSnooze(ctx, user.TelegramID, until, text); err != nil {
			return err
		}
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			ActorID:   user.TelegramID,
			EventType: "user_snooze",
			AfterText: text,
			Decision:  fmt.Sprintf("snoozed_until_%s", until.Format("2006-01-02")),
		})
		ack := fmt.Sprintf("Understood. Proactive messages paused until %s.", until.Format("2006-01-02"))
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   truncateRunes(ack, o.wl.MaxTelegramChars),
		}, nil)
		return err
	}

	// Compiler path: check for contradiction against core invariants.
	check, err := o.gate.CheckContradiction(ctx, "", text)
	if err != nil {
		return err
	}
	if check.Conflict {
		return o.escalateConflict(ctx, user, "", text, check.Reason)
	}

	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   user.TelegramID,
		EventType: "dm_input",
		AfterText: text,
		Decision:  "captured",
	})
	reply := fmt.Sprintf("Recorded. Full context log: %s", o.wl.GhostbookURL)
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID: user.TelegramID,
		Kind:   policy.KindDirectReply,
		Text:   truncateRunes(reply, o.wl.MaxTelegramChars),
	}, nil)
	return err
}

func (o *Orchestrator) DispatchGapQuestion(ctx context.Context, ticketID string, targetUserID int64) (string, error) {
	t, err := o.store.GetTicket(ctx, ticketID)
	if err != nil {
		return "", err
	}
	user, ok := o.wl.LookupUser(targetUserID)
	if !ok {
		return "", policy.ErrUnknownRecipient
	}

	// Scout step: check Ghostbook first before asking a human.
	if o.book != nil {
		_, _ = o.book.Search(ctx, t.Title)
	}

	prompt := formatQuestion(user, t, o.wl.MaxTelegramChars)
	markup := &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineKeyboardButton{
			{
				{Text: "확인 완료", CallbackData: "ans:" + t.ID + ":confirmed"},
				{Text: "추가 확인 필요", CallbackData: "ans:" + t.ID + ":needs_check"},
			},
			{
				{Text: "7일 알림 끄기", CallbackData: "mute7d"},
			},
		},
	}

	dec, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID: targetUserID,
		Kind:   policy.KindProactiveQuestion,
		Text:   prompt,
	}, markup)
	if err != nil {
		return "", err
	}
	if dec.RequireApproval {
		aprID, err := o.store.CreateApproval(ctx, store.Approval{
			Kind:         "proactive_dm",
			TargetUserID: targetUserID,
			TicketID:     t.ID,
			Body:         prompt,
		})
		if err != nil {
			return "", err
		}
		o.notifyAdminsApproval(ctx, aprID, user.DisplayName, prompt)
		return "queued_approval:" + aprID, nil
	}

	_ = o.store.UpdateTicketStatus(ctx, t.ID, "awaiting_reply", "")
	return "sent", nil
}

func (o *Orchestrator) HandleInboundEmail(ctx context.Context, msg email.InboundEmail) error {
	raw, _ := json.Marshal(msg)
	_, _ = o.store.RecordEvent(ctx, store.Event{
		Channel:     "email",
		Direction:   "inbound",
		SenderEmail: msg.From,
		PayloadJSON: string(raw),
	})

	check, err := o.gate.CheckContradiction(ctx, "", msg.Subject+" "+msg.Text)
	if err != nil {
		return err
	}
	if check.Conflict {
		user, _ := o.wl.LookupEmail(msg.From)
		return o.escalateConflict(ctx, user, "", msg.Subject+": "+msg.Text, check.Reason)
	}

	summary, err := o.synth.SummarizeEmail(ctx, msg, o.wl.MaxEmailSummaryChars)
	if err != nil {
		return err
	}
	_, err = o.mail.SendReply(ctx, policy.EmailRequest{
		To:      msg.From,
		Subject: "Re: " + msg.Subject,
		Body:    summary,
		Summary: true,
	})
	return err
}

func (o *Orchestrator) handleCallback(ctx context.Context, cb *telegram.CallbackQuery) error {
	user, ok := o.wl.LookupUser(cb.From.ID)
	if !ok {
		return nil
	}
	data := strings.TrimSpace(cb.Data)

	if data == "mute7d" {
		until := time.Now().UTC().Add(7 * 24 * time.Hour)
		_ = o.store.SetSnooze(ctx, user.TelegramID, until, "inline_mute_7d")
		_ = o.tg.AnswerCallback(ctx, cb.ID, "7일간 알림을 중지했습니다.")
		return nil
	}

	if strings.HasPrefix(data, "approve:") || strings.HasPrefix(data, "reject:") {
		if user.Tier != config.TierPilotAdmin {
			_ = o.tg.AnswerCallback(ctx, cb.ID, "Admin only.")
			return nil
		}
		parts := strings.SplitN(data, ":", 2)
		action, aprID := parts[0], parts[1]
		apr, err := o.store.GetApproval(ctx, aprID)
		if err != nil {
			return err
		}
		status := "rejected"
		if action == "approve" {
			status = "approved"
		}
		if err := o.store.DecideApproval(ctx, aprID, status, user.TelegramID); err != nil {
			return err
		}
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			TicketID:  apr.TicketID,
			ActorID:   user.TelegramID,
			EventType: "admin_approval",
			AfterText: apr.Body,
			Decision:  status,
		})
		if status == "approved" && apr.Kind == "proactive_dm" {
			_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID:          apr.TargetUserID,
				Kind:            policy.KindProactiveQuestion,
				Text:            apr.Body,
				AdminPreApprove: true,
			}, nil)
			if err != nil {
				return err
			}
			if apr.TicketID != "" {
				_ = o.store.UpdateTicketStatus(ctx, apr.TicketID, "awaiting_reply", "")
			}
		}
		_ = o.tg.AnswerCallback(ctx, cb.ID, "Decision saved: "+status)
		return nil
	}

	if strings.HasPrefix(data, "ans:") {
		parts := strings.SplitN(data, ":", 3)
		if len(parts) == 3 {
			ticketID, choice := parts[1], parts[2]
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				TicketID:  ticketID,
				ActorID:   user.TelegramID,
				EventType: "inline_answer",
				Decision:  choice,
			})
			if choice == "confirmed" {
				_ = o.store.UpdateTicketStatus(ctx, ticketID, "resolved", "confirmed via Telegram button")
			}
			_ = o.tg.AnswerCallback(ctx, cb.ID, "응답이 기록되었습니다.")
		}
	}
	return nil
}

func (o *Orchestrator) escalateConflict(ctx context.Context, user config.User, ticketID, body, reason string) error {
	if ticketID != "" {
		_ = o.store.UpdateTicketStatus(ctx, ticketID, "conflict_halted", reason)
	}
	aprID, err := o.store.CreateApproval(ctx, store.Approval{
		Kind:         "conflict_escalation",
		TargetUserID: user.TelegramID,
		TicketID:     ticketID,
		Body:         fmt.Sprintf("Conflict: %s\nInput: %s", reason, body),
	})
	if err != nil {
		return err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		TicketID:  ticketID,
		ActorID:   user.TelegramID,
		EventType: "contradiction_halt",
		AfterText: body,
		Decision:  "halted:" + reason,
	})
	o.notifyAdminsApproval(ctx, aprID, user.DisplayName, fmt.Sprintf("HALT (%s): %s", reason, truncateRunes(body, 100)))
	return nil
}

func (o *Orchestrator) notifyAdminsApproval(ctx context.Context, aprID, subject, preview string) {
	text := fmt.Sprintf("[Approval %s] %s\n%s", aprID, subject, preview)
	markup := &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineKeyboardButton{
			{
				{Text: "Approve", CallbackData: "approve:" + aprID},
				{Text: "Reject", CallbackData: "reject:" + aprID},
			},
		},
	}
	for _, admin := range o.wl.AdminUsers() {
		_, _ = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   text,
		}, markup)
	}
}

func formatQuestion(user config.User, t store.Ticket, maxChars int) string {
	prefix := user.Honorific
	if prefix == "" {
		prefix = user.DisplayName
	}
	msg := fmt.Sprintf("%s, [%s] %s", prefix, t.ID, t.Question)
	return truncateRunes(msg, maxChars)
}

func parseSnoozeRequest(text string) (time.Duration, bool) {
	lower := strings.ToLower(strings.TrimSpace(text))
	if strings.HasPrefix(lower, "/snooze") || strings.Contains(lower, "mute 7d") {
		return 7 * 24 * time.Hour, true
	}
	if strings.Contains(lower, "휴가") || strings.Contains(lower, "vacation") || strings.Contains(lower, "out of office") {
		if strings.Contains(lower, "2주") || strings.Contains(lower, "2 week") || strings.Contains(lower, "two week") {
			return 14 * 24 * time.Hour, true
		}
		return 7 * 24 * time.Hour, true
	}
	return 0, false
}

func senderID(msg *telegram.Message) int64 {
	if msg.From != nil {
		return msg.From.ID
	}
	return msg.Chat.ID
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	if max <= 3 {
		return string(runes[:max])
	}
	return string(runes[:max-3]) + "..."
}
