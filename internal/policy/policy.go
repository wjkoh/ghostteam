package policy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/store"
)

var (
	ErrSilentGroupWriteBlocked = errors.New("policy: outbound message to silent_observer_only group chat is forbidden")
	ErrUserNeverDM             = errors.New("policy: outbound DM to never_dm_observer_only user is forbidden")
	ErrUnknownRecipient        = errors.New("policy: recipient is not on static whitelist")
	ErrProactiveNotPermitted   = errors.New("policy: user tier does not allow proactive outreach")
	ErrSystemPaused            = errors.New("policy: global /pause kill switch is active")
	ErrUserSnoozed             = errors.New("policy: user has an active snooze window")
	ErrDailyRateLimitExceeded  = errors.New("policy: daily proactive DM cap reached for user")
	ErrMessageTooLong          = errors.New("policy: outbound message exceeds character limit")
	ErrGroupApprovalRequired   = errors.New("policy: outbound group message requires explicit pilot_admin approval")
)

type OutboundKind string

const (
	KindProactiveQuestion OutboundKind = "proactive_question"
	KindDirectReply       OutboundKind = "direct_reply"
	KindAdminControl      OutboundKind = "admin_control"
	KindOnboardingOTP     OutboundKind = "onboarding_otp"
	KindGroupRecap        OutboundKind = "group_recap"
)

type TelegramRequest struct {
	ChatID           int64
	Kind             OutboundKind
	Text             string
	ParseMode        string
	AdminPreApprove  bool
	AutoMeetingRecap bool
	Now              time.Time
}

type EmailAttachment struct {
	Filename      string `json:"filename"`
	ContentType   string `json:"content_type,omitempty"`
	ContentBase64 string `json:"content"`
}

type EmailRequest struct {
	To             string
	Subject        string
	Body           string
	Summary        bool
	OnboardingOTP  bool
	CalendarRSVP   bool
	MeetingDebrief bool
	Attachments    []EmailAttachment
}

type Decision struct {
	Allow           bool
	RequireApproval bool
	DraftOnly       bool
	DayKey          string
	Reason          string
}

type Engine struct {
	wl    *config.Whitelist
	store *store.Store
}

func New(wl *config.Whitelist, st *store.Store) *Engine {
	return &Engine{wl: wl, store: st}
}

func (e *Engine) CheckTelegramSend(ctx context.Context, req TelegramRequest) (Decision, error) {
	if req.ChatID == 0 {
		return Decision{Reason: "invalid_chat_id"}, ErrUnknownRecipient
	}
	if e.wl.IsSilentGroup(req.ChatID) {
		return Decision{Reason: "silent_group_locked"}, ErrSilentGroupWriteBlocked
	}
	if req.ChatID < 0 {
		grp, ok := e.wl.LookupApprovalGroup(req.ChatID)
		if !ok || grp.Mode != config.ModeApprovalGatedPost {
			return Decision{Reason: "silent_group_locked"}, ErrSilentGroupWriteBlocked
		}
		paused, err := e.store.IsPaused(ctx)
		if err != nil {
			return Decision{}, fmt.Errorf("check paused: %w", err)
		}
		if paused {
			return Decision{Reason: "paused"}, ErrSystemPaused
		}
		autoAllowed := req.AutoMeetingRecap && grp.AutoPostMeetingRecaps
		if req.Kind != KindGroupRecap || (!req.AdminPreApprove && !autoAllowed) {
			return Decision{Reason: "group_approval_required"}, ErrGroupApprovalRequired
		}
		limit := e.wl.MaxDirectReplyChars
		if limit < 3500 {
			limit = 3500
		}
		if limit > 4096 {
			limit = 4096
		}
		if utf8.RuneCountInString(req.Text) > limit {
			return Decision{Reason: "telegram_char_limit"}, ErrMessageTooLong
		}
		reason := "admin_approved_group_recap"
		if !req.AdminPreApprove && autoAllowed {
			reason = "auto_meeting_group_recap"
		}
		return Decision{Allow: true, Reason: reason}, nil
	}

	user, ok := e.wl.LookupUser(req.ChatID)
	if !ok && e.store != nil {
		if du, found, err := e.store.GetDynamicUser(ctx, req.ChatID); err != nil {
			return Decision{}, fmt.Errorf("lookup dynamic user: %w", err)
		} else if found {
			user = config.User{
				TelegramID:  du.TelegramID,
				Handle:      du.Handle,
				DisplayName: du.DisplayName,
				Emails:      []string{du.Email},
				Tier:        config.Tier(du.Tier),
				Timezone:    du.Timezone,
			}
			ok = true
		}
	}
	if !ok {
		if req.Kind == KindOnboardingOTP {
			paused, err := e.store.IsPaused(ctx)
			if err != nil {
				return Decision{}, fmt.Errorf("check paused: %w", err)
			}
			if paused {
				return Decision{Reason: "paused"}, ErrSystemPaused
			}
			if utf8.RuneCountInString(req.Text) > e.wl.MaxTelegramChars {
				return Decision{Reason: "telegram_char_limit"}, ErrMessageTooLong
			}
			return Decision{Allow: true, Reason: "onboarding_otp_reply"}, nil
		}
		return Decision{Reason: "unknown_user"}, ErrUnknownRecipient
	}
	if user.Tier == config.TierNeverDM {
		return Decision{Reason: "never_dm_tier"}, ErrUserNeverDM
	}

	paused, err := e.store.IsPaused(ctx)
	if err != nil {
		return Decision{}, fmt.Errorf("check paused: %w", err)
	}
	if paused && !(req.Kind == KindAdminControl && user.Tier == config.TierPilotAdmin) {
		return Decision{Reason: "paused"}, ErrSystemPaused
	}

	if req.Kind != KindAdminControl {
		limit := e.wl.MaxTelegramChars
		if req.Kind == KindDirectReply && e.wl.MaxDirectReplyChars > 0 {
			limit = e.wl.MaxDirectReplyChars
		}
		if utf8.RuneCountInString(req.Text) > limit {
			return Decision{Reason: "telegram_char_limit"}, ErrMessageTooLong
		}
	}

	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	if req.Kind == KindProactiveQuestion {
		if user.Tier != config.TierProactivePilot && user.Tier != config.TierPilotAdmin {
			return Decision{Reason: "tier_blocks_proactive"}, ErrProactiveNotPermitted
		}
		if until, snoozed, err := e.store.SnoozeUntil(ctx, user.TelegramID); err != nil {
			return Decision{}, err
		} else if snoozed && now.Before(until) {
			return Decision{Reason: "snoozed"}, ErrUserSnoozed
		}

		loc, err := time.LoadLocation(user.Timezone)
		if err != nil {
			loc = time.UTC
		}
		dayKey := now.In(loc).Format("2006-01-02")
		cnt, err := e.store.CountOutboundForDay(ctx, user.TelegramID, string(KindProactiveQuestion), dayKey)
		if err != nil {
			return Decision{}, err
		}
		if cnt >= e.wl.MaxProactiveDMPerDay {
			return Decision{DayKey: dayKey, Reason: "daily_rate_cap"}, ErrDailyRateLimitExceeded
		}
		if user.RequireAdminApproval && !req.AdminPreApprove {
			return Decision{
				Allow:           false,
				RequireApproval: true,
				DayKey:          dayKey,
				Reason:          "executive_approval_required",
			}, nil
		}
		return Decision{Allow: true, DayKey: dayKey, Reason: "ok"}, nil
	}

	return Decision{Allow: true, Reason: "ok"}, nil
}

func (e *Engine) CheckEmailSend(ctx context.Context, req EmailRequest) (Decision, error) {
	if strings.TrimSpace(req.To) == "" {
		return Decision{Reason: "empty_recipient"}, ErrUnknownRecipient
	}
	paused, err := e.store.IsPaused(ctx)
	if err != nil {
		return Decision{}, err
	}
	if paused {
		return Decision{Reason: "paused"}, ErrSystemPaused
	}
	if req.Summary && utf8.RuneCountInString(req.Body) > e.wl.MaxEmailSummaryChars {
		return Decision{Reason: "email_summary_limit"}, ErrMessageTooLong
	}
	user, ok := e.wl.LookupEmail(req.To)
	if !ok && e.store != nil {
		if du, found, err := e.store.GetDynamicUserByEmail(ctx, req.To); err != nil {
			return Decision{}, fmt.Errorf("lookup dynamic email: %w", err)
		} else if found {
			user = config.User{
				TelegramID:  du.TelegramID,
				DisplayName: du.DisplayName,
				Emails:      []string{du.Email},
				Tier:        config.Tier(du.Tier),
			}
			ok = true
		}
	}
	if ok && user.Tier == config.TierNeverDM {
		return Decision{Reason: "never_dm_tier"}, ErrUserNeverDM
	}
	if !e.wl.IsAllowedEmailDomain(req.To) {
		if req.CalendarRSVP {
			return Decision{Allow: true, Reason: "calendar_rsvp_reply"}, nil
		}
		if req.MeetingDebrief && e.wl.AutoSendExternalMeetingDebriefEmails {
			return Decision{Allow: true, Reason: "external_meeting_debrief"}, nil
		}
		return Decision{
			Allow:           false,
			RequireApproval: true,
			DraftOnly:       true,
			Reason:          "external_recipient_draft_only",
		}, nil
	}
	if !ok {
		if req.OnboardingOTP || req.CalendarRSVP {
			return Decision{Allow: true, Reason: "allowlisted_domain_protocol_reply"}, nil
		}
		if req.MeetingDebrief {
			return Decision{Allow: true, Reason: "allowlisted_domain_meeting_debrief"}, nil
		}
		return Decision{
			Allow:           false,
			RequireApproval: true,
			DraftOnly:       true,
			Reason:          "unlisted_internal_recipient",
		}, nil
	}
	return Decision{Allow: true, Reason: "ok"}, nil
}
