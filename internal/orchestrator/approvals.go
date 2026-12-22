package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

func (o *Orchestrator) DispatchGapQuestion(ctx context.Context, ticketID string, targetUserID int64) (string, error) {
	t, err := o.store.GetTicket(ctx, ticketID)
	if err != nil {
		return "", err
	}
	user, ok := o.wl.LookupUser(targetUserID)
	if !ok {
		return "", policy.ErrUnknownRecipient
	}

	// Scout step: check GhostBook first before asking a human.
	var scoutText strings.Builder
	if o.scout != nil {
		if dossier, sErr := o.scout.PrecheckAndEnrich(ctx, t.Title, nil); sErr == nil {
			for _, f := range dossier.Findings {
				fmt.Fprintf(&scoutText, "- [%s] %s\n", f.Provider, truncateRunes(f.Summary, 300))
			}
		}
	} else if book := o.bookForScout(); book != nil {
		_, _ = book.Search(ctx, t.Title)
	}

	draft := o.draftGapOutreach(ctx, user, t, scoutText.String(), "")
	markup := buildOutreachMarkup("t:"+t.ID, draft.Options)

	dec, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID: targetUserID,
		Kind:   policy.KindProactiveQuestion,
		Text:   draft.Message,
	}, markup)
	if err != nil {
		return "", err
	}
	if dec.RequireApproval {
		metaBytes, _ := json.Marshal(ProactiveDMMeta{Options: draft.Options})
		aprID, err := o.store.CreateApproval(ctx, store.Approval{
			Kind:         "proactive_dm",
			TargetUserID: targetUserID,
			TicketID:     t.ID,
			Body:         draft.Message,
			MetadataJSON: string(metaBytes),
		})
		if err != nil {
			return "", err
		}
		o.notifyAdminsApproval(ctx, aprID, user.DisplayName, draft.Message)
		return "queued_approval:" + aprID, nil
	}

	_ = o.store.UpdateTicketStatus(ctx, t.ID, "awaiting_reply", "")
	return "sent", nil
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

// ReviewApproval approves or rejects a pending approval with optional edited message body and feedback reason.
// Shared by both Telegram inline callbacks and the web approval dashboard so every action stays policy-gated.
func (o *Orchestrator) ReviewApproval(ctx context.Context, aprID, action, editedBody, reason string, actorID int64) (store.Approval, error) {
	return o.ReviewApprovalWithOptions(ctx, aprID, action, editedBody, nil, reason, actorID)
}

// ReviewApprovalWithOptions approves or rejects a pending approval, updating both edited message body
// and custom one-tap button options before dispatching approved proactive DMs.
func (o *Orchestrator) ReviewApprovalWithOptions(ctx context.Context, aprID, action, editedBody string, editedOptions []string, reason string, actorID int64) (store.Approval, error) {
	return o.ReviewOutreachApproval(ctx, aprID, action, editedBody, editedOptions, 0, reason, actorID)
}

// ReviewOutreachApproval approves or rejects a pending approval, optionally routing a proactive_dm into an
// approval-gated Telegram group chat with @mention and inline one-tap buttons (preserving apr.TargetUserID
// as the authoritative owner for hybrid callback attribution) and rolling back to pending if Telegram send fails.
func (o *Orchestrator) ReviewOutreachApproval(ctx context.Context, aprID, action, editedBody string, editedOptions []string, deliveryChatID int64, reason string, actorID int64) (store.Approval, error) {
	return o.ReviewOutreachApprovalWithMention(ctx, aprID, action, editedBody, editedOptions, deliveryChatID, true, reason, actorID)
}

// ReviewOutreachApprovalWithMention approves or rejects a pending approval with explicit control over whether
// to prepend the target teammate's @handle when delivering to an approval-gated Telegram group chat.
func (o *Orchestrator) ReviewOutreachApprovalWithMention(ctx context.Context, aprID, action, editedBody string, editedOptions []string, deliveryChatID int64, includeMention bool, reason string, actorID int64) (store.Approval, error) {
	apr, err := o.store.GetApproval(ctx, aprID)
	if err != nil {
		return store.Approval{}, err
	}
	status := "rejected"
	if strings.EqualFold(strings.TrimSpace(action), "approve") {
		status = "approved"
	}
	editedBody = strings.TrimSpace(editedBody)
	reason = strings.TrimSpace(reason)

	metaOverride := ""
	if apr.Kind == "proactive_dm" && len(editedOptions) > 0 {
		cleanOpts := sanitizeOptions(editedOptions)
		if len(cleanOpts) > 0 {
			var existingMeta ProactiveDMMeta
			_ = json.Unmarshal([]byte(apr.MetadataJSON), &existingMeta)
			existingMeta.Options = cleanOpts
			if b, mErr := json.Marshal(existingMeta); mErr == nil {
				metaOverride = string(b)
				apr.MetadataJSON = metaOverride
			}
		}
	}

	if err := o.store.DecideApprovalFull(ctx, aprID, status, actorID, editedBody, metaOverride, reason); err != nil {
		return store.Approval{}, err
	}
	if editedBody != "" {
		apr.Body = editedBody
	}
	apr.Status = status
	apr.DecisionReason = reason
	apr.DecidedBy = actorID

	afterLog := apr.Body
	if reason != "" {
		afterLog = fmt.Sprintf("reason=%s | body=%s", reason, apr.Body)
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		TicketID:   apr.TicketID,
		ActorID:    actorID,
		EventType:  "admin_approval",
		BeforeText: apr.Kind,
		AfterText:  afterLog,
		Decision:   status,
	})

	if status == "rejected" && reason != "" {
		_, _ = o.store.CreatePrivateNote(ctx, store.PrivateNote{
			OwnerUserID: actorID,
			SourceKind:  "approval_rejection",
			SourceRef:   apr.ID,
			Sensitivity: "working_draft",
			ChapterHint: apr.TicketID,
			Content:     fmt.Sprintf("Rejected %s (%s) feedback: %s | Draft was: %s", apr.Kind, apr.TicketID, reason, truncateRunes(apr.Body, 240)),
		})
	}

	rollbackPending := func(sendErr error) (store.Approval, error) {
		if rErr := o.store.ReopenApproval(ctx, aprID, "Send failed: "+truncateRunes(sendErr.Error(), 200)); rErr != nil {
			o.log.Warn("failed to reopen approval after send failure", "approval_id", aprID, "err", rErr)
		}
		apr.Status = "pending"
		return apr, sendErr
	}

	switch {
	case status == "approved" && apr.Kind == "proactive_dm":
		opts := parseProactiveDMOptions(apr.MetadataJSON)
		if deliveryChatID < 0 {
			if _, ok := o.wl.LookupApprovalGroup(deliveryChatID); !ok {
				return rollbackPending(policy.ErrSilentGroupWriteBlocked)
			}
			sendText := apr.Body
			parseMode := ""
			if includeMention {
				if targetUser, ok := o.lookupUser(ctx, apr.TargetUserID); ok {
					handle := strings.TrimSpace(targetUser.Handle)
					if handle != "" {
						if !strings.HasPrefix(handle, "@") {
							handle = "@" + handle
						}
						if !strings.Contains(strings.ToLower(sendText), strings.ToLower(handle)) {
							sendText = handle + " " + sendText
						}
					} else if apr.TargetUserID > 0 {
						label := strings.TrimSpace(targetUser.Honorific)
						if label == "" {
							label = strings.TrimSpace(targetUser.DisplayName)
						}
						if label == "" {
							label = fmt.Sprintf("user-%d", apr.TargetUserID)
						}
						escapedBody := html.EscapeString(sendText)
						escapedLabel := html.EscapeString(label)
						mentionTag := fmt.Sprintf(`<a href="tg://user?id=%d">%s</a>`, apr.TargetUserID, escapedLabel)
						if strings.Contains(escapedBody, escapedLabel) {
							sendText = strings.Replace(escapedBody, escapedLabel, mentionTag, 1)
						} else {
							sendText = mentionTag + " " + escapedBody
						}
						parseMode = "HTML"
					}
				}
			}
			markup := buildGroupOutreachMarkup(apr.ID, opts)
			dec, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID:          deliveryChatID,
				Kind:            policy.KindGroupRecap,
				Text:            sendText,
				ParseMode:       parseMode,
				AdminPreApprove: true,
			}, markup)
			if err != nil {
				return rollbackPending(err)
			}
			if !dec.Allow {
				return rollbackPending(fmt.Errorf("blocked by policy: %s", dec.Reason))
			}
		} else {
			if o.wl.GroupOnlyOutreach {
				return rollbackPending(errors.New("1:1 DM delivery disabled in group_only_outreach mode; select an approval-gated group"))
			}
			markup := buildOutreachMarkup(apr.ID, opts)
			dec, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID:          apr.TargetUserID,
				Kind:            policy.KindProactiveQuestion,
				Text:            apr.Body,
				AdminPreApprove: true,
			}, markup)
			if err != nil {
				return rollbackPending(err)
			}
			if !dec.Allow {
				return rollbackPending(fmt.Errorf("blocked by policy: %s", dec.Reason))
			}
		}
		if apr.TicketID != "" {
			_ = o.store.UpdateTicketStatus(ctx, apr.TicketID, "awaiting_reply", "")
		}
	case status == "approved" && apr.Kind == "group_post":
		if _, ok := o.wl.LookupApprovalGroup(apr.TargetUserID); !ok {
			return rollbackPending(policy.ErrSilentGroupWriteBlocked)
		}
		dec, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID:          apr.TargetUserID,
			Kind:            policy.KindGroupRecap,
			Text:            apr.Body,
			ParseMode:       "HTML",
			AdminPreApprove: true,
		}, nil)
		if err != nil {
			return rollbackPending(err)
		}
		if !dec.Allow {
			return rollbackPending(fmt.Errorf("blocked by policy: %s", dec.Reason))
		}
		if docSender, ok := o.tg.(telegram.DocumentSender); ok && strings.TrimSpace(apr.MetadataJSON) != "" {
			var gMeta GroupPostMeta
			if json.Unmarshal([]byte(apr.MetadataJSON), &gMeta) == nil && len(gMeta.AttachmentPaths) > 0 {
				for _, rawPath := range gMeta.AttachmentPaths {
					cleanPath := filepath.Clean(strings.TrimSpace(rawPath))
					if cleanPath == "" || cleanPath == "." {
						continue
					}
					info, sErr := os.Stat(cleanPath)
					if sErr != nil || info.IsDir() {
						return apr, fmt.Errorf("group_post attachment %q unavailable: %v", cleanPath, sErr)
					}
					data, rErr := os.ReadFile(cleanPath)
					if rErr != nil {
						return apr, fmt.Errorf("read group_post attachment %q: %w", cleanPath, rErr)
					}
					if _, dErr := docSender.SendDocument(ctx, policy.TelegramRequest{
						ChatID:          apr.TargetUserID,
						Kind:            policy.KindGroupRecap,
						AdminPreApprove: true,
					}, filepath.Base(cleanPath), data); dErr != nil {
						return apr, fmt.Errorf("send group_post attachment %q: %w", filepath.Base(cleanPath), dErr)
					}
				}
			}
		}
	case apr.Kind == "onboarding":
		if err := o.completeOnboardingApproval(ctx, apr, status, actorID); err != nil {
			return apr, err
		}
	case status == "approved" && apr.Kind == "staging_promotion":
		if err := o.executeStagingPromotion(ctx, apr, actorID); err != nil {
			return apr, err
		}
	case apr.Kind == "meeting_join":
		if status == "approved" {
			if _, err := o.executeMeetingJoinApproval(ctx, apr, actorID); err != nil {
				return rollbackPending(err)
			}
		} else {
			if err := o.rejectMeetingJoinApproval(ctx, apr); err != nil {
				o.log.Warn("failed to mark rejected meeting_join cancelled", "approval_id", apr.ID, "err", err)
			}
		}
	case status == "approved" && apr.Kind == "calendar_invite":
		if err := o.executeCalendarInviteApproval(ctx, apr); err != nil {
			return apr, err
		}
	case status == "approved" && apr.Kind == "book_patch":
		if err := o.executeBookPatchApproval(ctx, apr, actorID); err != nil {
			return apr, err
		}
	case status == "approved" && apr.Kind == "self_improve_pr":
		if err := o.executeSelfImproveApproval(ctx, apr, actorID); err != nil {
			return rollbackPending(err)
		}
	case apr.Kind == "audio_upload":
		if err := o.completeAudioUploadApproval(ctx, apr, status); err != nil {
			return apr, err
		}
	case status == "approved" && apr.Kind == "quarantine_brief":
		if err := o.executeQuarantineBriefApproval(ctx, apr); err != nil {
			return rollbackPending(err)
		}
	case status == "approved" && apr.Kind == "promote_release":
		if err := o.executePromoteReleaseApproval(ctx, apr); err != nil {
			return rollbackPending(err)
		}
	case status == "approved" && apr.Kind == "github_issue_intake":
		if err := o.executeGitHubIssueIntakeApproval(ctx, apr); err != nil {
			return rollbackPending(err)
		}
	case apr.Kind == "memory_prune":
		if err := o.completeMemoryPruneApproval(ctx, apr, status, actorID); err != nil {
			return rollbackPending(err)
		}
	}
	return apr, nil
}

func (o *Orchestrator) notifyAdminsApproval(ctx context.Context, aprID, subject, preview string) {
	if o.tg == nil {
		return
	}
	headerHTML := fmt.Sprintf("<b>[Approval %s]</b> %s\n", html.EscapeString(aprID), html.EscapeString(subject))
	bodyHTML := markdownToTelegramHTML(preview)
	footerHTML := ""
	if o.publicBaseURL != "" {
		dashURL := strings.TrimRight(o.publicBaseURL, "/") + "/"
		footerHTML = fmt.Sprintf("\n\n<a href=\"%s\">Review &amp; edit</a>", html.EscapeString(dashURL))
	}
	limit := o.directReplyLimit()
	bodyBudget := limit - utf8.RuneCountInString(headerHTML) - utf8.RuneCountInString(footerHTML)
	var text string
	if bodyBudget > 80 {
		text = headerHTML + truncateTelegramHTML(bodyHTML, bodyBudget) + footerHTML
	} else {
		text = truncateTelegramHTML(headerHTML+bodyHTML+footerHTML, limit)
	}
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
			ChatID:    admin.TelegramID,
			Kind:      policy.KindAdminControl,
			Text:      text,
			ParseMode: "HTML",
		}, markup)
	}
}

func (o *Orchestrator) draftGapOutreach(ctx context.Context, user config.User, t store.Ticket, scoutFindings, extraGuidance string) OutreachDraftResult {
	var gb string
	if book := o.bookForScout(); book != nil {
		if res, err := book.Search(ctx, t.Title); err == nil && strings.TrimSpace(res) != "" {
			gb = truncateRunes(strings.TrimSpace(res), 2200)
		}
	}
	var mtgCtx strings.Builder
	if arts, err := o.store.ListRecentMeetingArtifacts(ctx, 2); err == nil {
		for _, a := range arts {
			if strings.TrimSpace(a.Transcript) != "" {
				fmt.Fprintf(&mtgCtx, "- %s: %s\n", a.Title, truncateRunes(a.Transcript, 300))
			}
		}
	}
	var fbCtx strings.Builder
	admins := o.wl.AdminUsers()
	var adminID int64
	if len(admins) > 0 {
		adminID = admins[0].TelegramID
	}
	if notes, err := o.store.ListPrivateNotesForUser(ctx, adminID, true, 10); err == nil {
		for _, n := range notes {
			if n.SourceKind == "approval_rejection" {
				fmt.Fprintf(&fbCtx, "- %s\n", truncateRunes(n.Content, 240))
			}
		}
	}

	var upcomingCtx strings.Builder
	if mtgs, err := o.store.ListMeetings(ctx, "scheduled"); err == nil {
		now := time.Now().UTC()
		for _, m := range resolveVisibleUpcomingMeetings(mtgs, now, 7*24*time.Hour) {
			fmt.Fprintf(&upcomingCtx, "- %s at %s UTC\n", m.Summary, m.StartUTC.UTC().Format("2006-01-02 15:04"))
		}
	}

	seniority := "working-level colleague"
	if user.RequireAdminApproval {
		seniority = "senior executive (extra respectful, brief, high-level tone)"
	}
	draft, err := o.synth.DraftOutreach(ctx, OutreachDraftRequest{
		RecipientName:    user.DisplayName,
		Honorific:        user.Honorific,
		SeniorityNote:    seniority,
		CurrentTime:      time.Now().UTC().Format(time.RFC3339),
		UpcomingMeetings: upcomingCtx.String(),
		TicketTitle:      t.Title,
		TicketQuestion:   t.Question,
		Chapter:          t.Chapter,
		GhostbookContext: gb,
		ScoutFindings:    strings.TrimSpace(scoutFindings),
		RecentMeetings:   mtgCtx.String(),
		AdminFeedback:    fbCtx.String(),
		ExtraGuidance:    strings.TrimSpace(extraGuidance),
	}, o.wl.MaxTelegramChars)
	if err != nil || strings.TrimSpace(draft.Message) == "" {
		o.log.Warn("outreach draft synthesis fallback", "ticket", t.ID, "err", err)
		return OutreachDraftResult{
			Message: formatQuestion(user, t, o.wl.MaxTelegramChars),
			Options: []string{"확인 완료", "추가 확인 필요"},
		}
	}
	opts := sanitizeOptions(draft.Options)
	if len(opts) == 0 {
		opts = []string{"확인 완료", "추가 확인 필요"}
	}
	return OutreachDraftResult{
		Message: truncateRunes(strings.TrimSpace(draft.Message), o.wl.MaxTelegramChars),
		Options: opts,
	}
}

// ReviewGroupPostApproval updates the target approval-gated group chat if changed by pilot_admin,
// then executes the standard approval decision flow.
func (o *Orchestrator) ReviewGroupPostApproval(ctx context.Context, aprID, action, editedBody string, targetChatID int64, reason string, actorID int64) (store.Approval, error) {
	if targetChatID < 0 {
		grp, ok := o.wl.LookupApprovalGroup(targetChatID)
		if !ok {
			return store.Approval{}, policy.ErrSilentGroupWriteBlocked
		}
		apr, err := o.store.GetApproval(ctx, aprID)
		if err != nil {
			return store.Approval{}, err
		}
		var meta GroupPostMeta
		_ = json.Unmarshal([]byte(apr.MetadataJSON), &meta)
		meta.GroupName = grp.Name
		metaBytes, _ := json.Marshal(meta)
		if err := o.store.UpdateApprovalTarget(ctx, aprID, targetChatID, string(metaBytes)); err != nil {
			return store.Approval{}, err
		}
	}
	return o.ReviewApprovalWithOptions(ctx, aprID, action, editedBody, nil, reason, actorID)
}

// RedraftApproval regenerates a pending proactive_dm or group_post approval draft
// using gemini-4-neon, grounded in live GhostBook context, recent meetings, and optional admin guidance.
func (o *Orchestrator) RedraftApproval(ctx context.Context, aprID, extraGuidance string) (store.Approval, error) {
	apr, err := o.store.GetApproval(ctx, aprID)
	if err != nil {
		return store.Approval{}, err
	}
	if apr.Status != "pending" {
		return apr, errors.New("approval is no longer pending")
	}
	if apr.Kind == "group_post" {
		var meta GroupPostMeta
		_ = json.Unmarshal([]byte(apr.MetadataJSON), &meta)
		routed := o.draftGroupRecap(ctx, meta.SourceKind, meta.ShareTitle, nil, apr.Body, meta.ShareLink, extraGuidance)
		targetID := apr.TargetUserID
		if routed.ChatID < 0 {
			if grp, ok := o.wl.LookupApprovalGroup(routed.ChatID); ok {
				targetID = grp.ChatID
				meta.GroupName = grp.Name
			}
		}
		if strings.TrimSpace(routed.Rationale) != "" {
			meta.Rationale = routed.Rationale
		}
		metaBytes, _ := json.Marshal(meta)
		if err := o.store.UpdateApprovalTarget(ctx, apr.ID, targetID, string(metaBytes)); err != nil {
			return apr, err
		}
		if err := o.store.UpdateApprovalDraft(ctx, apr.ID, routed.Message, string(metaBytes)); err != nil {
			return apr, err
		}
		apr.TargetUserID = targetID
		apr.Body = routed.Message
		apr.MetadataJSON = string(metaBytes)
		return apr, nil
	}
	if apr.Kind != "proactive_dm" {
		return apr, errors.New("only proactive_dm and group_post approvals can be redrafted")
	}
	user, ok := o.lookupUser(ctx, apr.TargetUserID)
	if !ok {
		return apr, policy.ErrUnknownRecipient
	}
	var existingMeta ProactiveDMMeta
	_ = json.Unmarshal([]byte(apr.MetadataJSON), &existingMeta)

	var draft OutreachDraftResult
	var nextMeta ProactiveDMMeta
	if existingMeta.SourceKind != "" {
		draft = o.draftInterestHeadsUp(ctx, user, existingMeta.SourceKind, existingMeta.ShareTitle, apr.Body, existingMeta.ShareLink, extraGuidance)
		nextMeta = ProactiveDMMeta{
			Options:        draft.Options,
			Rationale:      draft.Rationale,
			RelevanceScore: existingMeta.RelevanceScore,
			SourceKind:     existingMeta.SourceKind,
			ShareTitle:     existingMeta.ShareTitle,
			ShareLink:      existingMeta.ShareLink,
		}
	} else {
		var ticket store.Ticket
		if apr.TicketID != "" {
			if t, tErr := o.store.GetTicket(ctx, apr.TicketID); tErr == nil {
				ticket = t
			}
		}
		if ticket.Question == "" {
			ticket.Question = apr.Body
			ticket.Title = apr.TicketID
		}
		draft = o.draftGapOutreach(ctx, user, ticket, "", extraGuidance)
		nextMeta = ProactiveDMMeta{Options: draft.Options}
	}
	metaBytes, _ := json.Marshal(nextMeta)
	if err := o.store.UpdateApprovalDraft(ctx, apr.ID, draft.Message, string(metaBytes)); err != nil {
		return apr, err
	}
	apr.Body = draft.Message
	apr.MetadataJSON = string(metaBytes)
	return apr, nil
}

func sanitizeOptions(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{})
	for _, raw := range in {
		t := truncateRunes(strings.TrimSpace(raw), 32)
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
		if len(out) >= 4 {
			break
		}
	}
	return out
}

func parseProactiveDMOptions(metaJSON string) []string {
	var meta ProactiveDMMeta
	if err := json.Unmarshal([]byte(metaJSON), &meta); err == nil {
		if opts := sanitizeOptions(meta.Options); len(opts) > 0 {
			return opts
		}
	}
	return []string{"확인 완료", "추가 확인 필요"}
}

func buildOutreachMarkup(refID string, options []string) *telegram.InlineKeyboardMarkup {
	opts := sanitizeOptions(options)
	if len(opts) == 0 {
		opts = []string{"확인 완료", "추가 확인 필요"}
	}
	rows := make([][]telegram.InlineKeyboardButton, 0, len(opts)+1)
	for i, label := range opts {
		rows = append(rows, []telegram.InlineKeyboardButton{
			{Text: label, CallbackData: fmt.Sprintf("opt:%s:%d", refID, i)},
		})
	}
	rows = append(rows, []telegram.InlineKeyboardButton{
		{Text: "7일 알림 끄기", CallbackData: "mute7d"},
	})
	return &telegram.InlineKeyboardMarkup{InlineKeyboard: rows}
}

func buildGroupOutreachMarkup(refID string, options []string) *telegram.InlineKeyboardMarkup {
	opts := sanitizeOptions(options)
	if len(opts) == 0 {
		opts = []string{"확인 완료", "추가 확인 필요"}
	}
	rows := make([][]telegram.InlineKeyboardButton, 0, len(opts))
	for i, label := range opts {
		rows = append(rows, []telegram.InlineKeyboardButton{
			{Text: label, CallbackData: fmt.Sprintf("opt:%s:%d", refID, i)},
		})
	}
	return &telegram.InlineKeyboardMarkup{InlineKeyboard: rows}
}

func formatQuestion(user config.User, t store.Ticket, maxChars int) string {
	prefix := user.Honorific
	if prefix == "" {
		prefix = user.DisplayName
	}
	msg := fmt.Sprintf("%s, [%s] %s", prefix, t.ID, t.Question)
	return truncateRunes(msg, maxChars)
}
