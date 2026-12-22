package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

func (o *Orchestrator) HandleTelegramUpdate(ctx context.Context, upd telegram.Update) error {
	if o.telemetry != nil {
		o.telemetry.RecordEvent("telegram_update", true)
	}
	if upd.CallbackQuery != nil {
		return o.handleCallback(ctx, upd.CallbackQuery)
	}
	if upd.Message == nil {
		return nil
	}
	msg := upd.Message

	// Silent group observation path: store only, strictly zero unsolicited outbound replies.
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
		o.maybeProposeGroupMeetingJoin(ctx, msg)
		// If a whitelisted teammate directly replies to one of our bot's group questions inside an approval-gated group,
		// quietly capture their answer into working memory and Compiler without posting an unapproved group reply.
		if _, isApprovalGroup := o.wl.LookupApprovalGroup(msg.Chat.ID); isApprovalGroup &&
			msg.ReplyToMessage != nil && msg.ReplyToMessage.From != nil && msg.ReplyToMessage.From.IsBot {
			if repUser, ok := o.lookupUser(ctx, senderID(msg)); ok {
				replyText := strings.TrimSpace(msg.Text)
				if replyText == "" {
					replyText = strings.TrimSpace(msg.Caption)
				}
				if replyText != "" {
					promptCtx := truncateRunes(strings.TrimSpace(msg.ReplyToMessage.Text), 300)
					_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
						ActorID:    repUser.TelegramID,
						EventType:  "group_reply_captured",
						BeforeText: promptCtx,
						AfterText:  replyText,
						Decision:   "captured",
					})
					_, _ = o.store.CreatePrivateNote(ctx, store.PrivateNote{
						OwnerUserID: repUser.TelegramID,
						SourceKind:  "telegram_group_reply",
						SourceRef:   fmt.Sprintf("chat:%d:msg:%d", msg.Chat.ID, msg.MessageID),
						Sensitivity: "working_draft",
						Content:     fmt.Sprintf("%s replied in group to bot prompt (%s): %s", repUser.DisplayName, promptCtx, replyText),
					})
					_, _ = o.CompileAndApply(ctx, "telegram_group_reply", fmt.Sprintf("chat:%d:msg:%d", msg.Chat.ID, msg.MessageID), repUser.TelegramID, "Group Reply", fmt.Sprintf("Prompt: %s\n%s replied: %s", promptCtx, repUser.DisplayName, replyText))
					o.notifyAdminsInfo(ctx, fmt.Sprintf("[Group Reply] %s answered bot prompt: %s", repUser.DisplayName, truncateRunes(replyText, 180)))
				}
			}
		}
		return err
	}

	userID := senderID(msg)
	user, ok := o.lookupUser(ctx, userID)
	if !ok {
		return o.handleUnlistedDM(ctx, msg)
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

	// Show native Telegram "typing..." indicator during voice download, DecisionGate, and GhostBook synthesis.
	stopTyping := o.startTyping(ctx, user.TelegramID)
	defer stopTyping()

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
				Text:   "GhostTeam paused. All outbound traffic halted.",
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
				Text:   "GhostTeam resumed.",
			}, nil)
			return err
		}
		if strings.HasPrefix(text, "/syncboard") {
			if _, err := o.SyncBoard(ctx); err != nil {
				return err
			}
			_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID: user.TelegramID,
				Kind:   policy.KindAdminControl,
				Text:   "Synced /board to GhostBook.",
			}, nil)
			return err
		}
		if strings.HasPrefix(text, "/ask") {
			return o.handleAskCommand(ctx, user, text)
		}
		if strings.HasPrefix(text, "/goal") {
			return o.handleGoalCommand(ctx, user, text)
		}
		if strings.HasPrefix(text, "/run") {
			return o.handleRunWorkerCommand(ctx, user, text)
		}
		if strings.HasPrefix(text, "/improve") {
			return o.handleSelfImproveCommand(ctx, user, text)
		}
		if strings.HasPrefix(text, "/dev") {
			return o.handleDevCommand(ctx, user, text)
		}
	}

	if strings.HasPrefix(text, "/start") || strings.HasPrefix(text, "/help") {
		payload := ""
		if strings.HasPrefix(text, "/start") {
			fields := strings.Fields(text)
			if len(fields) >= 2 {
				payload = fields[1]
			}
		}
		return o.handleStartDeepLink(ctx, user, msg.From, payload)
	}

	if strings.HasPrefix(text, "/board") {
		summary, err := o.boardSummaryText(ctx)
		if err != nil {
			return err
		}
		_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID:    user.TelegramID,
			Kind:      policy.KindDirectReply,
			Text:      truncateTelegramHTML(summary, o.directReplyLimit()),
			ParseMode: "HTML",
		}, nil)
		return err
	}

	if strings.HasPrefix(text, "/join") {
		return o.handleJoinMeetingCommand(ctx, user, msg, text)
	}

	// Forwarded or pasted Zoom / Google Meet / Teams invite in DM: schedule or launch directly
	// (or queue admin approval for non-admin teammates) at zero LLM cost.
	if o.recall != nil && shouldHandleDirectMeetingInvite(msg, text) {
		loc := userLocation(user, o.primaryAdminLocation())
		if parsed, ok := parseTelegramMeetingInvite(*msg, "", loc, time.Now().UTC()); ok {
			return o.handleDetectedDMMeetingInvite(ctx, user, parsed)
		}
	}

	// Fast-path bare greetings (<200ms) without invoking heavy reasoning models or SRE jargon.
	if isBareGreeting(text) {
		greet := buildQuickGreetingReply(msg.From, user, text)
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   truncateRunes(greet, o.directReplyLimit()),
		}, nil)
		return err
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

	// If the agent recently asked the admin what goal they have in mind next, capture a natural-language reply directly.
	if captured, gErr := o.maybeCaptureNaturalGoalReply(ctx, user, text); gErr != nil {
		return gErr
	} else if captured {
		return nil
	}

	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   user.TelegramID,
		EventType: "dm_input",
		AfterText: text,
		Decision:  "captured",
	})
	reply := o.buildGroundedDMReply(ctx, user, text)
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID:    user.TelegramID,
		Kind:      policy.KindDirectReply,
		Text:      truncateTelegramHTML(reply, o.directReplyLimit()),
		ParseMode: "HTML",
	}, nil)
	return err
}

func (o *Orchestrator) directReplyLimit() int {
	if o.wl.MaxDirectReplyChars > 0 {
		return o.wl.MaxDirectReplyChars
	}
	return o.wl.MaxTelegramChars
}

func (o *Orchestrator) buildGroundedDMReply(ctx context.Context, user config.User, text string) string {
	tickets, _ := o.store.ListAllTickets(ctx)
	var tb strings.Builder
	for _, t := range tickets {
		fmt.Fprintf(&tb, "- [%s] (%s, chapter %s): %s\n", t.ID, t.Status, t.Chapter, t.Title)
	}

	meetings, _ := o.store.ListMeetings(ctx, "")
	loc := time.UTC
	if user.Timezone != "" {
		if loaded, err := time.LoadLocation(user.Timezone); err == nil {
			loc = loaded
		}
	}
	now := time.Now().UTC()
	var mb strings.Builder
	for _, m := range resolveVisibleUpcomingMeetings(meetings, now, 14*24*time.Hour) {
		fmt.Fprintf(&mb, "- %s at %s (%s)\n", m.Summary, m.StartUTC.In(loc).Format("2006-01-02 3:04 PM MST"), m.MeetingURL)
	}
	if artifacts, err := o.store.ListAccessibleMeetingArtifacts(ctx, user.TelegramID, user.Emails, 3); err == nil && len(artifacts) > 0 {
		mb.WriteString("\nRecently captured meeting notes:\n")
		for _, a := range artifacts {
			title := strings.TrimSpace(a.Title)
			if title == "" {
				title = a.BotID
			}
			fmt.Fprintf(&mb, "- %s (captured %s, audio_saved=%v, chat_msgs=%d):\n",
				title, a.UpdatedAt.In(loc).Format("2006-01-02 3:04 PM MST"), a.AudioPath != "", len(a.ChatMessages))
			if strings.TrimSpace(a.Transcript) != "" {
				fmt.Fprintf(&mb, "  Transcript excerpt: %s\n", truncateRunes(strings.TrimSpace(a.Transcript), 700))
			}
			for i, c := range a.ChatMessages {
				if i >= 5 {
					break
				}
				fmt.Fprintf(&mb, "  Chat [%s]: %s\n", c.Sender, truncateRunes(c.Text, 160))
			}
		}
	}
	if pnotes, err := o.store.ListPrivateNotesForUser(ctx, user.TelegramID, user.Tier == config.TierPilotAdmin, 5); err == nil && len(pnotes) > 0 {
		mb.WriteString("\nPrivate working memory notes (strictly scoped to this user):\n")
		for _, n := range pnotes {
			fmt.Fprintf(&mb, "- [%s] %s\n", n.Sensitivity, truncateRunes(n.Content, 240))
		}
	}

	if reply, ok := o.answerDMWithAgentLoop(ctx, user, text, mb.String()); ok {
		return reply
	}

	var gb strings.Builder
	if book := o.bookForScout(); book != nil {
		searchQuery := extractCompactSearchQuery(text)
		if res, err := book.Search(ctx, searchQuery); err == nil && strings.TrimSpace(res) != "" {
			gb.WriteString("Search matches:\n")
			gb.WriteString(truncateRunes(strings.TrimSpace(res), 3000))
			gb.WriteString("\n")
		}
		if toc, err := book.TableOfContents(ctx); err == nil && strings.TrimSpace(toc) != "" {
			gb.WriteString("Table of contents:\n")
			gb.WriteString(truncateRunes(extractCompactTOC(toc), 4000))
		}
	}

	reply, err := o.synth.ReplyDM(ctx, DMReplyRequest{
		UserName:         user.DisplayName,
		Honorific:        user.Honorific,
		Message:          text,
		TicketsSummary:   tb.String(),
		MeetingsSummary:  mb.String(),
		GhostbookContext: gb.String(),
		GhostbookURL:     o.wl.GhostbookURL,
	}, o.directReplyLimit())
	if err != nil || strings.TrimSpace(reply) == "" {
		o.log.Warn("grounded DM synthesis fallback", "err", err)
		return fmt.Sprintf("Recorded. Full context log: %s", o.wl.GhostbookURL)
	}
	return reply
}

func (o *Orchestrator) startTyping(ctx context.Context, chatID int64) func() {
	act, ok := o.tg.(telegram.ChatActionSender)
	if !ok || chatID <= 0 {
		return func() {}
	}
	typingCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = act.SendChatAction(typingCtx, chatID, "typing")
		ticker := time.NewTicker(4 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-typingCtx.Done():
				return
			case <-ticker.C:
				_ = act.SendChatAction(typingCtx, chatID, "typing")
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (o *Orchestrator) handleCallback(ctx context.Context, cb *telegram.CallbackQuery) error {
	user, ok := o.lookupUser(ctx, cb.From.ID)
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

	if strings.HasPrefix(data, "mjoin_now:") {
		aprID := strings.TrimPrefix(data, "mjoin_now:")
		if user.Tier != config.TierPilotAdmin {
			_ = o.tg.AnswerCallback(ctx, cb.ID, "Admin only.")
			return nil
		}
		decided, err := o.ReviewApproval(ctx, aprID, "approve", "", "join_now", user.TelegramID)
		if err != nil {
			return err
		}
		_ = o.tg.AnswerCallback(ctx, cb.ID, "Joining meeting now.")
		o.updateMeetingJoinCallbackMessage(ctx, cb, decided, user)
		return nil
	}

	if strings.HasPrefix(data, "mbot_cancel:") {
		uid := strings.TrimPrefix(data, "mbot_cancel:")
		if user.Tier != config.TierPilotAdmin {
			_ = o.tg.AnswerCallback(ctx, cb.ID, "Admin only.")
			return nil
		}
		mtg, err := o.cancelScheduledMeetingBot(ctx, uid, user.TelegramID)
		if err != nil {
			_ = o.tg.AnswerCallback(ctx, cb.ID, "Cancel failed.")
			return err
		}
		_ = o.tg.AnswerCallback(ctx, cb.ID, "Meeting bot cancelled.")
		if editor, ok := o.tg.(telegram.MessageEditor); ok && cb.Message != nil && cb.Message.MessageID > 0 {
			emptyKeyboard := &telegram.InlineKeyboardMarkup{InlineKeyboard: [][]telegram.InlineKeyboardButton{}}
			updated := fmt.Sprintf("<b>Silent Meeting Bot Cancelled</b>\n• Title: %s", html.EscapeString(mtg.Summary))
			_ = editor.EditMessageText(ctx, cb.Message.Chat.ID, cb.Message.MessageID, updated, "HTML", emptyKeyboard)
		}
		return nil
	}

	if strings.HasPrefix(data, "approve:") || strings.HasPrefix(data, "reject:") {
		parts := strings.SplitN(data, ":", 2)
		action, aprID := parts[0], parts[1]
		apr, err := o.store.GetApproval(ctx, aprID)
		if err != nil {
			return err
		}
		canDecide := user.Tier == config.TierPilotAdmin || (apr.Kind == "onboarding" && user.Tier == config.TierProactivePilot)
		if !canDecide {
			_ = o.tg.AnswerCallback(ctx, cb.ID, "Admin only.")
			return nil
		}
		decided, err := o.ReviewApproval(ctx, aprID, action, "", "", user.TelegramID)
		if err != nil {
			return err
		}
		_ = o.tg.AnswerCallback(ctx, cb.ID, "Decision saved: "+decided.Status)
		if decided.Kind == "meeting_join" {
			o.updateMeetingJoinCallbackMessage(ctx, cb, decided, user)
		}
		return nil
	}

	if strings.HasPrefix(data, "opt:") {
		parts := strings.SplitN(data, ":", 3)
		if len(parts) == 3 {
			refID, idxStr := parts[1], parts[2]
			idx, idxErr := strconv.Atoi(idxStr)
			if idxErr == nil && idx >= 0 {
				var ticketID, promptBody, chosen string
				var expectedOwnerID int64
				var allOpts []string
				if apr, aErr := o.store.GetApproval(ctx, refID); aErr == nil {
					ticketID = apr.TicketID
					promptBody = apr.Body
					if apr.TargetUserID > 0 {
						expectedOwnerID = apr.TargetUserID
					}
					allOpts = parseProactiveDMOptions(apr.MetadataJSON)
					if idx < len(allOpts) {
						chosen = allOpts[idx]
					}
				} else if strings.HasPrefix(refID, "t:") {
					ticketID = strings.TrimPrefix(refID, "t:")
					allOpts = []string{"확인 완료", "추가 확인 필요"}
					if idx < len(allOpts) {
						chosen = allOpts[idx]
					}
				}
				if chosen != "" {
					if cb.Message != nil && strings.Contains(cb.Message.Text, "✅ ") {
						_ = o.tg.AnswerCallback(ctx, cb.ID, "이미 선택이 완료된 항목입니다.")
						return nil
					}
					inGroup := cb.Message != nil && cb.Message.Chat.ID < 0
					isPeerInput := inGroup && expectedOwnerID > 0 && user.TelegramID != expectedOwnerID && user.Tier != config.TierPilotAdmin
					actorLabel := user.Honorific
					if actorLabel == "" {
						actorLabel = user.DisplayName
					}
					if isPeerInput {
						ownerName := fmt.Sprintf("#%d", expectedOwnerID)
						if ownerUser, ok := o.lookupUser(ctx, expectedOwnerID); ok {
							ownerName = ownerUser.Honorific
							if ownerName == "" {
								ownerName = ownerUser.DisplayName
							}
						}
						// Instant UX feedback first: toast + append peer note while keeping buttons live for named owner.
						_ = o.tg.AnswerCallback(ctx, cb.ID, fmt.Sprintf("%s 님 의견으로 기록했습니다. 최종 확인은 %s 님께 유지합니다.", user.DisplayName, ownerName))
						if editor, ok := o.tg.(telegram.MessageEditor); ok && cb.Message != nil && cb.Message.MessageID > 0 {
							baseText := strings.TrimSpace(cb.Message.Text)
							if baseText == "" {
								baseText = promptBody
							}
							updated := baseText + fmt.Sprintf("\n\n💬 %s 의견: %s", actorLabel, chosen)
							_ = editor.EditMessageText(ctx, cb.Message.Chat.ID, cb.Message.MessageID, updated, "", buildGroupOutreachMarkup(refID, allOpts))
						}
						_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
							TicketID:   ticketID,
							ActorID:    user.TelegramID,
							EventType:  "group_button_peer_input",
							BeforeText: promptBody,
							AfterText:  fmt.Sprintf("%s selected %q (intended owner: %s)", user.DisplayName, chosen, ownerName),
							Decision:   "peer_note:" + chosen,
						})
						_, _ = o.store.CreatePrivateNote(ctx, store.PrivateNote{
							OwnerUserID: user.TelegramID,
							SourceKind:  "group_button_peer_input",
							SourceRef:   refID,
							Sensitivity: "working_draft",
							ChapterHint: ticketID,
							Content:     fmt.Sprintf("%s tapped %q on %s question: %s", user.DisplayName, chosen, ownerName, truncateRunes(promptBody, 220)),
						})
						o.notifyAdminsInfo(ctx, fmt.Sprintf("[Group Peer Input] %s tapped %q on %s's question (%s)", user.DisplayName, chosen, ownerName, ticketID))
						return nil
					}
					// Instant UX feedback BEFORE any multi-second LLM compilation:
					// 1) Acknowledge Telegram callback immediately so the button spinner clears with a toast.
					// 2) Edit the message in place to show the recorded checkmark and clear buttons against double-clicks.
					_ = o.tg.AnswerCallback(ctx, cb.ID, "기록되었습니다: "+chosen)
					if editor, ok := o.tg.(telegram.MessageEditor); ok && cb.Message != nil && cb.Message.MessageID > 0 {
						baseText := strings.TrimSpace(cb.Message.Text)
						if baseText == "" {
							baseText = promptBody
						}
						updated := baseText + fmt.Sprintf("\n\n✅ %s 선택: %s", actorLabel, chosen)
						emptyKeyboard := &telegram.InlineKeyboardMarkup{InlineKeyboard: [][]telegram.InlineKeyboardButton{}}
						if eErr := editor.EditMessageText(ctx, cb.Message.Chat.ID, cb.Message.MessageID, updated, "", emptyKeyboard); eErr != nil {
							o.log.Warn("failed to edit telegram message after button click", "chat_id", cb.Message.Chat.ID, "message_id", cb.Message.MessageID, "err", eErr)
						}
					}
					_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
						TicketID:   ticketID,
						ActorID:    user.TelegramID,
						EventType:  "inline_option_answer",
						BeforeText: promptBody,
						AfterText:  chosen,
						Decision:   chosen,
					})
					if check, cErr := o.gate.CheckContradiction(ctx, "", chosen); cErr == nil && check.Conflict {
						_ = o.escalateConflict(ctx, user, ticketID, fmt.Sprintf("%s selected: %s", user.DisplayName, chosen), check.Reason)
						return nil
					}
					if ticketID != "" && !isPendingChoice(chosen) {
						_ = o.store.UpdateTicketStatus(ctx, ticketID, "resolved", fmt.Sprintf("%s selected: %s", user.DisplayName, chosen))
					}
					_, _ = o.CompileAndApply(ctx, "telegram_option_reply", refID, user.TelegramID, ticketID, fmt.Sprintf("%s answered %q to question: %s", user.DisplayName, chosen, promptBody))
					o.notifyAdminsInfo(ctx, fmt.Sprintf("[Button Reply] %s selected %q (%s)", user.DisplayName, chosen, ticketID))
					return nil
				}
			}
		}
		_ = o.tg.AnswerCallback(ctx, cb.ID, "응답이 기록되었습니다.")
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

func isPendingChoice(choice string) bool {
	lower := strings.ToLower(strings.TrimSpace(choice))
	for _, kw := range []string{"확인 중", "추가 확인", "추후", "later", "need to check", "pending"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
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
