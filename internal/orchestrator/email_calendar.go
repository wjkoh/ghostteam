package orchestrator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/calendar"
	"github.com/wjkoh/ghostteam/internal/email"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
)

func (o *Orchestrator) HandleInboundEmail(ctx context.Context, msg email.InboundEmail) error {
	raw, _ := json.Marshal(msg)
	_, _ = o.store.RecordEvent(ctx, store.Event{
		Channel:     "email",
		Direction:   "inbound",
		SenderEmail: msg.From,
		PayloadJSON: string(raw),
	})

	// Check for iMIP .ics calendar invite or cancellation before running prose summary path.
	if rawICS, ok := extractInboundICS(msg); ok {
		return o.handleInboundCalendarICS(ctx, msg.From, rawICS)
	}

	// Never reply to or queue email drafts for automated/no-reply or companion-service senders
	// (e.g. no-reply@otter.ai, calendar notifications, GhostBook invite emails, or self-loops).
	if o.isAutomatedOrCompanionEmail(msg) {
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			EventType:  "automated_email_ignored",
			BeforeText: msg.From,
			AfterText:  truncateRunes(msg.Subject, 200),
			Decision:   "ignored_no_reply",
		})
		o.log.Info("archived automated/no-reply email without replying", "from", msg.From, "subject", msg.Subject)
		return nil
	}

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

func isAutomatedSender(from string) bool {
	addr := strings.ToLower(strings.TrimSpace(from))
	if idx := strings.IndexByte(addr, '<'); idx >= 0 {
		if end := strings.IndexByte(addr[idx:], '>'); end > 0 {
			addr = strings.TrimSpace(addr[idx+1 : idx+end])
		}
	}
	at := strings.IndexByte(addr, '@')
	if at <= 0 {
		return false
	}
	local := addr[:at]
	automatedTokens := []string{
		"no-reply", "noreply", "donotreply", "do-not-reply", "do_not_reply",
		"mailer-daemon", "postmaster", "bounce", "bounces", "automated",
		"notifications", "notification", "calendar-notification", "drive-shares-noreply",
		"updates-noreply", "auto-confirm", "alert", "alerts", "ghostbook", "ghostteam",
	}
	for _, tok := range automatedTokens {
		if local == tok || strings.Contains(local, tok) {
			return true
		}
	}
	return strings.HasSuffix(local, "-book") || strings.HasSuffix(local, "-bot")
}

func (o *Orchestrator) isAutomatedOrCompanionEmail(msg email.InboundEmail) bool {
	if isAutomatedSender(msg.From) {
		return true
	}
	addr := strings.ToLower(strings.TrimSpace(msg.From))
	if idx := strings.IndexByte(addr, '<'); idx >= 0 {
		if end := strings.IndexByte(addr[idx:], '>'); end > 0 {
			addr = strings.TrimSpace(addr[idx+1 : idx+end])
		}
	}
	if o != nil && o.wl != nil {
		if selfAddr := strings.ToLower(strings.TrimSpace(o.wl.EmailAddress)); selfAddr != "" && addr == selfAddr {
			return true
		}
		if gbURL := strings.TrimSpace(o.wl.GhostbookURL); gbURL != "" {
			if at := strings.IndexByte(addr, '@'); at > 0 {
				local := addr[:at]
				host := strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(gbURL), "https://"), "http://")
				if slash := strings.IndexByte(host, '/'); slash >= 0 {
					host = host[:slash]
				}
				if dot := strings.IndexByte(host, '.'); dot > 0 {
					hostLabel := host[:dot]
					if hostLabel != "" && local == hostLabel {
						return true
					}
				}
			}
		}
	}
	subjLower := strings.ToLower(strings.TrimSpace(msg.Subject))
	return strings.Contains(subjLower, "connect your ai agent")
}

func (o *Orchestrator) RenderCalendarFeed(ctx context.Context) (string, error) {
	meetings, err := o.store.ListMeetings(ctx, "scheduled")
	if err != nil {
		return "", err
	}
	events := make([]calendar.Event, 0, len(meetings))
	for _, m := range meetings {
		events = append(events, calendar.Event{
			UID:            m.UID,
			Sequence:       m.Sequence,
			Method:         m.Method,
			Summary:        m.Summary,
			Location:       m.Location,
			MeetingURL:     m.MeetingURL,
			OrganizerEmail: m.OrganizerEmail,
			Attendees:      m.Attendees,
			StartUTC:       m.StartUTC,
			EndUTC:         m.EndUTC,
		})
	}
	return calendar.BuildFeedICS(o.wl.TeamID+" Agent Schedule", events, time.Now().UTC()), nil
}

func (o *Orchestrator) handleInboundCalendarICS(ctx context.Context, senderEmail, rawICS string) error {
	ev, err := calendar.ParseICS(rawICS)
	if err != nil {
		return err
	}
	organizer := ev.OrganizerEmail
	if organizer == "" {
		organizer = strings.ToLower(strings.TrimSpace(senderEmail))
		ev.OrganizerEmail = organizer
	}
	meetingKey := ev.InstanceKey()

	existingMtg, existingErr := o.store.GetMeeting(ctx, meetingKey)

	if ev.Method == calendar.MethodCancel {
		if existingErr == nil && existingMtg.BotID != "" && o.recall != nil {
			if err := o.recall.DeleteBot(ctx, existingMtg.BotID); err != nil {
				o.log.Warn("failed to delete recall bot for cancelled meeting", "uid", meetingKey, "bot_id", existingMtg.BotID, "err", err)
			}
		}
		if err := o.store.UpsertMeeting(ctx, store.Meeting{
			UID:            meetingKey,
			Sequence:       ev.Sequence,
			Method:         ev.Method,
			Summary:        ev.Summary,
			OrganizerEmail: organizer,
			Attendees:      ev.Attendees,
			Location:       ev.Location,
			MeetingURL:     ev.MeetingURL,
			StartUTC:       ev.StartUTC,
			EndUTC:         ev.EndUTC,
			Status:         "cancelled",
			RSVPStatus:     "CANCELLED",
			RawICS:         rawICS,
		}); err != nil {
			return err
		}
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			EventType: "meeting_cancelled",
			AfterText: fmt.Sprintf("%s (%s)", ev.Summary, meetingKey),
			Decision:  "cancelled",
		})
		return nil
	}

	// Past occurrence backfill (e.g., Google Calendar "Synced invitation" for historical series dates):
	// archive in SQLite without sending retroactive RSVPs or launching a meeting bot.
	// Recurring master series with future occurrences remain active even if their initial DTSTART was in the past.
	now := time.Now().UTC()
	hasFutureRecurrence := ev.RRule != "" && len(ev.ExpandOccurrences(now, now.Add(30*24*time.Hour))) > 0
	isPast := !hasFutureRecurrence && ((!ev.EndUTC.IsZero() && ev.EndUTC.Before(now)) ||
		(ev.EndUTC.IsZero() && !ev.StartUTC.IsZero() && ev.StartUTC.Before(now.Add(-2*time.Hour))))
	if isPast {
		return o.store.UpsertMeeting(ctx, store.Meeting{
			UID:            meetingKey,
			Sequence:       ev.Sequence,
			Method:         ev.Method,
			RRule:          ev.RRule,
			Summary:        ev.Summary,
			OrganizerEmail: organizer,
			Attendees:      ev.Attendees,
			Location:       ev.Location,
			MeetingURL:     ev.MeetingURL,
			StartUTC:       ev.StartUTC,
			EndUTC:         ev.EndUTC,
			Status:         "past",
			RSVPStatus:     "PAST",
			RawICS:         rawICS,
		})
	}

	sameTime := existingErr == nil && existingMtg.StartUTC.Equal(ev.StartUTC)
	sameURL := existingErr == nil && strings.EqualFold(strings.TrimSpace(existingMtg.MeetingURL), strings.TrimSpace(ev.MeetingURL))
	alreadyHasBot := existingErr == nil && existingMtg.Status == "scheduled" && sameTime && sameURL &&
		(existingMtg.BotID != "" || existingMtg.MeetingURL != "")

	if err := o.store.UpsertMeeting(ctx, store.Meeting{
		UID:            meetingKey,
		Sequence:       ev.Sequence,
		Method:         ev.Method,
		RRule:          ev.RRule,
		Summary:        ev.Summary,
		OrganizerEmail: organizer,
		Attendees:      ev.Attendees,
		Location:       ev.Location,
		MeetingURL:     ev.MeetingURL,
		StartUTC:       ev.StartUTC,
		EndUTC:         ev.EndUTC,
		Status:         "scheduled",
		RSVPStatus:     calendar.PartStatAccepted,
		RawICS:         rawICS,
	}); err != nil {
		return err
	}

	replyICS := calendar.BuildReplyICS(ev, o.wl.EmailAddress, calendar.PartStatAccepted, now)
	_, err = o.mail.SendReply(ctx, policy.EmailRequest{
		To:           organizer,
		Subject:      "Accepted: " + ev.Summary,
		Body:         fmt.Sprintf("Accepted %s (%s).", ev.Summary, ev.StartUTC.UTC().Format(time.RFC3339)),
		CalendarRSVP: true,
		Attachments: []policy.EmailAttachment{
			{
				Filename:      "invite.ics",
				ContentType:   "text/calendar; method=REPLY; charset=UTF-8",
				ContentBase64: base64.StdEncoding.EncodeToString([]byte(replyICS)),
			},
		},
	})
	if err != nil {
		return err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		EventType: "meeting_rsvp_accepted",
		AfterText: fmt.Sprintf("%s (%s) url=%s", ev.Summary, meetingKey, ev.MeetingURL),
		Decision:  "accepted",
	})

	// Recurring series expand upcoming non-cancelled occurrences over the scheduling horizon
	// instead of launching directly on the historical master DTSTART.
	if ev.RRule != "" {
		_, _ = o.ScheduleUpcomingRecurringBots(ctx, now, 48*time.Hour)
		return nil
	}

	// Schedule a silent Recall.ai notetaker bot strictly for upcoming or currently active meetings
	// (never for historical synced backfill, and never duplicating an unchanged scheduled instance).
	if o.recall != nil && ev.MeetingURL != "" && !alreadyHasBot && !ev.StartUTC.IsZero() {
		if paused, pErr := o.store.IsPaused(ctx); pErr == nil && !paused {
			if existingErr == nil && existingMtg.BotID != "" && (!sameTime || !sameURL) {
				_ = o.recall.DeleteBot(ctx, existingMtg.BotID)
			}
			var joinAt *time.Time
			earlyStart := ev.StartUTC.UTC().Add(-1 * time.Minute)
			if earlyStart.After(now.Add(time.Minute)) {
				joinAt = &earlyStart
			} else if ev.EndUTC.Before(now.Add(2 * time.Minute)) {
				return nil
			}
			bot, bErr := o.recall.CreateBot(ctx, recall.BotRequest{
				MeetingURL:   ev.MeetingURL,
				JoinAt:       joinAt,
				CaptureVideo: o.wl != nil && o.wl.EnableMeetingVideoScreenshots,
				Metadata: map[string]string{
					"team_id":     o.wl.TeamID,
					"meeting_uid": meetingKey,
					"organizer":   organizer,
				},
			})
			if bErr == nil {
				_ = o.store.SetMeetingBotID(ctx, meetingKey, bot.ID)
				_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
					EventType: "meeting_bot_scheduled",
					AfterText: fmt.Sprintf("bot_id=%s uid=%s url=%s", bot.ID, meetingKey, ev.MeetingURL),
					Decision:  "scheduled",
				})
			} else {
				o.log.Warn("failed to schedule recall bot from calendar invite", "uid", meetingKey, "err", bErr)
			}
		}
	}
	return nil
}

// ScheduleUpcomingRecurringBots expands active recurring series within [now+2m, now+horizon],

func (o *Orchestrator) executeCalendarInviteApproval(ctx context.Context, apr store.Approval) error {
	pending, err := o.store.ListMeetings(ctx, "pending_approval")
	if err != nil {
		return err
	}
	for _, m := range pending {
		if strings.EqualFold(m.OrganizerEmail, apr.TargetEmail) && m.RawICS != "" {
			return o.handleInboundCalendarICS(ctx, m.OrganizerEmail, m.RawICS)
		}
	}
	return nil
}

// HandleRecallWebhook processes verified Recall.ai status, audio, chat, and transcript webhooks,

func extractInboundICS(msg email.InboundEmail) (string, bool) {
	for _, att := range msg.Attachments {
		isICS := strings.Contains(strings.ToLower(att.ContentType), "text/calendar") ||
			strings.HasSuffix(strings.ToLower(strings.TrimSpace(att.Filename)), ".ics")
		if !isICS || strings.TrimSpace(att.Content) == "" {
			continue
		}
		raw := strings.TrimSpace(att.Content)
		if strings.Contains(raw, "BEGIN:VCALENDAR") {
			return raw, true
		}
		if decoded, err := base64.StdEncoding.DecodeString(raw); err == nil && strings.Contains(string(decoded), "BEGIN:VCALENDAR") {
			return string(decoded), true
		}
	}
	if strings.Contains(msg.Text, "BEGIN:VCALENDAR") && strings.Contains(msg.Text, "BEGIN:VEVENT") {
		return msg.Text, true
	}
	return "", false
}

func resolveVisibleUpcomingMeetings(all []store.Meeting, now time.Time, horizon time.Duration) []store.Meeting {
	overridden := make(map[string]bool)
	for _, m := range all {
		if strings.Contains(m.UID, "#") {
			overridden[m.UID] = true
		}
	}
	endWindow := now.Add(horizon)
	seen := make(map[string]bool)
	var out []store.Meeting

	for _, m := range all {
		if m.Status != "scheduled" || m.RRule != "" {
			continue
		}
		if !m.EndUTC.IsZero() && m.EndUTC.Before(now) {
			continue
		}
		if m.StartUTC.After(endWindow) {
			continue
		}
		if !strings.Contains(m.UID, "#") && !m.StartUTC.IsZero() {
			if overridden[m.UID+"#"+m.StartUTC.UTC().Format("20060102T150405Z")] {
				continue
			}
		}
		key := m.UID + "|" + m.StartUTC.UTC().Format(time.RFC3339)
		if !seen[key] {
			seen[key] = true
			out = append(out, m)
		}
	}

	for _, m := range all {
		if m.Status != "scheduled" || m.RRule == "" || strings.TrimSpace(m.RawICS) == "" {
			continue
		}
		ev, err := calendar.ParseICS(m.RawICS)
		if err != nil {
			continue
		}
		for _, occ := range ev.ExpandOccurrences(now, endWindow) {
			occKey := occ.InstanceKey()
			if overridden[occKey] {
				continue
			}
			key := occKey + "|" + occ.StartUTC.UTC().Format(time.RFC3339)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, store.Meeting{
				UID:        occKey,
				Summary:    m.Summary,
				MeetingURL: m.MeetingURL,
				StartUTC:   occ.StartUTC,
				EndUTC:     occ.EndUTC,
				Status:     "scheduled",
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].StartUTC.Before(out[j].StartUTC)
	})
	return out
}
