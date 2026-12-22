package policy

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/store"
)

func setupPolicyTest(t *testing.T) (*Engine, *store.Store) {
	t.Helper()
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "policy.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return New(wl, st), st
}

func TestTelegramSilentGroupAndNeverDMBlocked(t *testing.T) {
	eng, _ := setupPolicyTest(t)
	ctx := context.Background()

	_, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID: -1001000001,
		Kind:   KindDirectReply,
		Text:   "hello group",
	})
	if !errors.Is(err, ErrSilentGroupWriteBlocked) {
		t.Fatalf("expected ErrSilentGroupWriteBlocked, got %v", err)
	}

	_, err = eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID: 10004,
		Kind:   KindDirectReply,
		Text:   "hello exec",
	})
	if !errors.Is(err, ErrUserNeverDM) {
		t.Fatalf("expected ErrUserNeverDM, got %v", err)
	}
}

func TestProactiveApprovalRateLimitAndSnooze(t *testing.T) {
	eng, st := setupPolicyTest(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 16, 20, 0, 0, 0, time.UTC)

	// Verified inbound user cannot receive proactive questions.
	_, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID: 10003,
		Kind:   KindProactiveQuestion,
		Text:   "Quick question?",
		Now:    now,
	})
	if !errors.Is(err, ErrProactiveNotPermitted) {
		t.Fatalf("expected ErrProactiveNotPermitted, got %v", err)
	}

	// Executive user with require_admin_approval queues approval first.
	dec, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID: 10002,
		Kind:   KindProactiveQuestion,
		Text:   "Quick question?",
		Now:    now,
	})
	if err != nil || dec.Allow || !dec.RequireApproval {
		t.Fatalf("expected RequireApproval=true, got dec=%+v err=%v", dec, err)
	}

	// Once admin pre-approves, dispatch is allowed.
	dec, err = eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID:          10002,
		Kind:            KindProactiveQuestion,
		Text:            "Quick question?",
		AdminPreApprove: true,
		Now:             now,
	})
	if err != nil || !dec.Allow {
		t.Fatalf("expected Allow=true, got dec=%+v err=%v", dec, err)
	}

	// After 1 outbound proactive DM today, second is rate-limited.
	if err := st.RecordOutbound(ctx, 10002, "telegram", string(KindProactiveQuestion), dec.DayKey); err != nil {
		t.Fatalf("RecordOutbound: %v", err)
	}
	_, err = eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID:          10002,
		Kind:            KindProactiveQuestion,
		Text:            "Second question?",
		AdminPreApprove: true,
		Now:             now,
	})
	if !errors.Is(err, ErrDailyRateLimitExceeded) {
		t.Fatalf("expected ErrDailyRateLimitExceeded, got %v", err)
	}

	// Snooze blocks next day's proactive DM.
	if err := st.SetSnooze(ctx, 10002, now.Add(72*time.Hour), "holiday"); err != nil {
		t.Fatalf("SetSnooze: %v", err)
	}
	_, err = eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID:          10002,
		Kind:            KindProactiveQuestion,
		Text:            "Tomorrow question?",
		AdminPreApprove: true,
		Now:             now.Add(24 * time.Hour),
	})
	if !errors.Is(err, ErrUserSnoozed) {
		t.Fatalf("expected ErrUserSnoozed, got %v", err)
	}
}

func TestPauseKillSwitchAndCharCaps(t *testing.T) {
	eng, st := setupPolicyTest(t)
	ctx := context.Background()

	// Exceeding 200 chars on proactive outreach fails closed.
	_, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID: 10001,
		Kind:   KindProactiveQuestion,
		Text:   strings.Repeat("a", 201),
	})
	if !errors.Is(err, ErrMessageTooLong) {
		t.Fatalf("expected ErrMessageTooLong for proactive >200, got %v", err)
	}

	// Exceeding 1200 chars on direct reply fails closed.
	_, err = eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID: 10001,
		Kind:   KindDirectReply,
		Text:   strings.Repeat("a", 1201),
	})
	if !errors.Is(err, ErrMessageTooLong) {
		t.Fatalf("expected ErrMessageTooLong for direct reply >1200, got %v", err)
	}

	// Global pause blocks normal replies but allows pilot_admin control ack.
	if err := st.SetPaused(ctx, true, "admin_stop"); err != nil {
		t.Fatalf("SetPaused: %v", err)
	}
	_, err = eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID: 10002,
		Kind:   KindDirectReply,
		Text:   "reply",
	})
	if !errors.Is(err, ErrSystemPaused) {
		t.Fatalf("expected ErrSystemPaused, got %v", err)
	}
	dec, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID: 10001,
		Kind:   KindAdminControl,
		Text:   "Paused.",
	})
	if err != nil || !dec.Allow {
		t.Fatalf("expected admin control ack allowed while paused, got dec=%+v err=%v", dec, err)
	}
}

func TestEmailExternalDraftOnly(t *testing.T) {
	eng, _ := setupPolicyTest(t)
	ctx := context.Background()

	dec, err := eng.CheckEmailSend(ctx, EmailRequest{
		To:      "partner@external-counsel.org",
		Subject: "Question",
		Body:    "Short summary",
		Summary: true,
	})
	if err != nil || dec.Allow || !dec.DraftOnly {
		t.Fatalf("expected external recipient DraftOnly=true, got dec=%+v err=%v", dec, err)
	}

	dec, err = eng.CheckEmailSend(ctx, EmailRequest{
		To:      "alice@example.com",
		Subject: "Summary",
		Body:    "Three-line summary.",
		Summary: true,
	})
	if err != nil || !dec.Allow {
		t.Fatalf("expected allowlisted internal email allowed, got dec=%+v err=%v", dec, err)
	}

	// Onboarding OTP email is allowed for allowlisted corporate domain, blocked (draft-only) for external domain.
	dec, err = eng.CheckEmailSend(ctx, EmailRequest{
		To:            "new.colleague@example.com",
		Subject:       "Verification Code",
		Body:          "Your 6-digit code is 123456.",
		OnboardingOTP: true,
	})
	if err != nil || !dec.Allow {
		t.Fatalf("expected corporate OTP email allowed, got dec=%+v err=%v", dec, err)
	}
	dec, err = eng.CheckEmailSend(ctx, EmailRequest{
		To:            "stranger@outside.org",
		Subject:       "Verification Code",
		Body:          "Your 6-digit code is 123456.",
		OnboardingOTP: true,
	})
	if err != nil || dec.Allow || !dec.DraftOnly {
		t.Fatalf("expected external OTP email downgraded to draft_only, got dec=%+v err=%v", dec, err)
	}
}

func TestDynamicUserRespectsVerifiedInboundTierAndNeverDMInvariant(t *testing.T) {
	eng, st := setupPolicyTest(t)
	ctx := context.Background()

	if err := st.UpsertDynamicUser(ctx, store.DynamicUser{
		TelegramID:  20099,
		DisplayName: "Dana New",
		Email:       "dana@example.com",
		Tier:        string(config.TierVerifiedIn),
		Timezone:    "UTC",
		ApprovedBy:  10001,
	}); err != nil {
		t.Fatalf("UpsertDynamicUser: %v", err)
	}

	// Direct replies work for dynamically onboarded colleagues.
	dec, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID: 20099,
		Kind:   KindDirectReply,
		Text:   "Welcome aboard.",
	})
	if err != nil || !dec.Allow {
		t.Fatalf("expected dynamic verified_inbound direct reply allowed, got dec=%+v err=%v", dec, err)
	}

	// Cold proactive questions remain blocked for verified_inbound.
	_, err = eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID: 20099,
		Kind:   KindProactiveQuestion,
		Text:   "Cold outreach?",
	})
	if !errors.Is(err, ErrProactiveNotPermitted) {
		t.Fatalf("expected ErrProactiveNotPermitted for dynamic verified_inbound, got %v", err)
	}

	// Static never_dm_observer_only user (10004) can NEVER be overridden by dynamic_users.
	_ = st.UpsertDynamicUser(ctx, store.DynamicUser{
		TelegramID: 10004,
		Email:      "exec@example.com",
		Tier:       string(config.TierProactivePilot),
	})
	_, err = eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID: 10004,
		Kind:   KindDirectReply,
		Text:   "Must stay blocked",
	})
	if !errors.Is(err, ErrUserNeverDM) {
		t.Fatalf("expected static ErrUserNeverDM to win over dynamic_users, got %v", err)
	}
}

func TestApprovalGatedGroupPostEnforcesAdminPreApproveAndSilentLock(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -999002, Name: "Project Working Group", Mode: config.ModeApprovalGatedPost, Audience: "Core working team"},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate with approval group: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "group_pol.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	eng := New(wl, st)
	ctx := context.Background()

	// 1. Silent group remains permanently blocked even with AdminPreApprove=true.
	if _, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID:          -999001,
		Kind:            KindGroupRecap,
		Text:            "Must never post to silent group",
		AdminPreApprove: true,
	}); !errors.Is(err, ErrSilentGroupWriteBlocked) {
		t.Fatalf("expected ErrSilentGroupWriteBlocked for silent group, got %v", err)
	}

	// 2. Approval-gated group without AdminPreApprove=true is blocked.
	if _, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID: -999002,
		Kind:   KindGroupRecap,
		Text:   "Unapproved recap",
	}); !errors.Is(err, ErrGroupApprovalRequired) {
		t.Fatalf("expected ErrGroupApprovalRequired without AdminPreApprove, got %v", err)
	}

	// 3. Approval-gated group with KindGroupRecap + AdminPreApprove=true is allowed (including rich HTML recaps >1200 chars up to 3500).
	dec, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID:          -999002,
		Kind:            KindGroupRecap,
		Text:            strings.Repeat("a", 1600),
		AdminPreApprove: true,
	})
	if err != nil || !dec.Allow {
		t.Fatalf("expected admin-approved HTML group recap (1600 chars) allowed, got dec=%+v err=%v", dec, err)
	}
	if _, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID:          -999002,
		Kind:            KindGroupRecap,
		Text:            strings.Repeat("a", 3501),
		AdminPreApprove: true,
	}); !errors.Is(err, ErrMessageTooLong) {
		t.Fatalf("expected ErrMessageTooLong for group recap >3500 chars, got %v", err)
	}

	// 4. Global /pause blocks even admin-approved group recaps.
	_ = st.SetPaused(ctx, true, "test_pause")
	if _, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID:          -999002,
		Kind:            KindGroupRecap,
		Text:            "Should block while paused",
		AdminPreApprove: true,
	}); !errors.Is(err, ErrSystemPaused) {
		t.Fatalf("expected ErrSystemPaused while paused, got %v", err)
	}
}

func TestAutoMeetingRecapPolicyFailClosed(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "auto_grp_policy.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wl := &config.Whitelist{
		TeamID:               "acme-test",
		BotHandle:            "@acme_bot",
		EmailAddress:         "desk@example.com",
		GhostbookURL:         "https://book.example.com",
		AllowedEmailDomains:  []string{"example.com"},
		MaxProactiveDMPerDay: 1,
		MaxTelegramChars:     200,
		MaxEmailSummaryChars: 300,
		SilentGroupChats: []config.SilentGroupChat{
			{ChatID: -999101, Name: "Silent Room", Mode: config.ModeSilentObserverOnly},
		},
		ApprovalGatedGroups: []config.GroupChat{
			{ChatID: -999102, Name: "Gated Only Room", Mode: config.ModeApprovalGatedPost, AutoPostMeetingRecaps: false},
			{ChatID: -999103, Name: "Auto Debrief Room", Mode: config.ModeApprovalGatedPost, AutoPostMeetingRecaps: true},
		},
		Users: []config.User{
			{TelegramID: 1, DisplayName: "Alice", Emails: []string{"alice@example.com"}, Tier: config.TierPilotAdmin, Timezone: "UTC"},
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	eng := New(wl, st)
	ctx := context.Background()

	// 1. Silent group stays hard-blocked even when AutoMeetingRecap=true.
	if _, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID:           -999101,
		Kind:             KindGroupRecap,
		Text:             "Never silent",
		AutoMeetingRecap: true,
	}); !errors.Is(err, ErrSilentGroupWriteBlocked) {
		t.Fatalf("expected ErrSilentGroupWriteBlocked, got %v", err)
	}

	// 2. Non-opted-in approval group stays blocked without AdminPreApprove.
	if _, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID:           -999102,
		Kind:             KindGroupRecap,
		Text:             "Needs approval",
		AutoMeetingRecap: true,
	}); !errors.Is(err, ErrGroupApprovalRequired) {
		t.Fatalf("expected ErrGroupApprovalRequired for non-opted-in group, got %v", err)
	}

	// 3. Opted-in group allows KindGroupRecap with AutoMeetingRecap=true, but still rejects other kinds.
	dec, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID:           -999103,
		Kind:             KindGroupRecap,
		Text:             "<b>Meeting Debrief</b>\n• Milestone confirmed.",
		ParseMode:        "HTML",
		AutoMeetingRecap: true,
	})
	if err != nil || !dec.Allow || dec.Reason != "auto_meeting_group_recap" {
		t.Fatalf("expected auto_meeting_group_recap allowed, got dec=%+v err=%v", dec, err)
	}
	if _, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID:           -999103,
		Kind:             KindProactiveQuestion,
		Text:             "Not a recap",
		AutoMeetingRecap: true,
	}); !errors.Is(err, ErrGroupApprovalRequired) {
		t.Fatalf("expected ErrGroupApprovalRequired for non-recap kind, got %v", err)
	}

	// 4. Global /pause blocks auto meeting recaps fail-closed.
	_ = st.SetPaused(ctx, true, "test_pause")
	if _, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID:           -999103,
		Kind:             KindGroupRecap,
		Text:             "Paused recap",
		AutoMeetingRecap: true,
	}); !errors.Is(err, ErrSystemPaused) {
		t.Fatalf("expected ErrSystemPaused while paused, got %v", err)
	}
}

func TestMeetingDebriefEmailPolicyFailClosed(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "debrief_email_policy.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wl := &config.Whitelist{
		TeamID:               "acme-test",
		BotHandle:            "@acme_bot",
		EmailAddress:         "desk@example.com",
		GhostbookURL:         "https://book.example.com",
		AllowedEmailDomains:  []string{"example.com"},
		MaxProactiveDMPerDay: 1,
		MaxTelegramChars:     200,
		MaxEmailSummaryChars: 300,
		Users: []config.User{
			{TelegramID: 1, DisplayName: "Alice", Emails: []string{"alice@example.com"}, Tier: config.TierPilotAdmin, Timezone: "UTC"},
			{TelegramID: 2, DisplayName: "Observer", Emails: []string{"observer@example.com"}, Tier: config.TierNeverDM, Timezone: "UTC"},
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	eng := New(wl, st)
	ctx := context.Background()

	// 1. Unlisted internal colleague on allowed_email_domains is allowed ONLY when MeetingDebrief=true.
	dec, err := eng.CheckEmailSend(ctx, EmailRequest{
		To:             "alex@example.com",
		Subject:        "[Meeting Debrief] 1:1 Sync",
		Body:           "Summary of 1:1 sync.",
		MeetingDebrief: true,
	})
	if err != nil || !dec.Allow || dec.Reason != "allowlisted_domain_meeting_debrief" {
		t.Fatalf("expected allowlisted_domain_meeting_debrief, got dec=%+v err=%v", dec, err)
	}
	decNormal, err := eng.CheckEmailSend(ctx, EmailRequest{
		To:      "alex@example.com",
		Subject: "Random note",
		Body:    "Not a debrief.",
	})
	if err != nil || decNormal.Allow || !decNormal.DraftOnly {
		t.Fatalf("non-debrief email to unlisted colleague must remain draft_only, got dec=%+v err=%v", decNormal, err)
	}

	// 2. External recipient stays draft_only even with MeetingDebrief=true.
	decExt, err := eng.CheckEmailSend(ctx, EmailRequest{
		To:             "guest@external.org",
		Subject:        "[Meeting Debrief] External Call",
		Body:           "Summary",
		MeetingDebrief: true,
	})
	if err != nil || decExt.Allow || !decExt.DraftOnly || decExt.Reason != "external_recipient_draft_only" {
		t.Fatalf("external recipient must stay draft_only, got dec=%+v err=%v", decExt, err)
	}

	// 3. Listed never_dm_observer_only user remains hard-blocked even with MeetingDebrief=true.
	if _, err := eng.CheckEmailSend(ctx, EmailRequest{
		To:             "observer@example.com",
		Subject:        "[Meeting Debrief] Sync",
		Body:           "Summary",
		MeetingDebrief: true,
	}); !errors.Is(err, ErrUserNeverDM) {
		t.Fatalf("expected ErrUserNeverDM for observer account, got %v", err)
	}

	// 4. Opt-in AutoSendExternalMeetingDebriefEmails allows external MeetingDebrief ONLY,
	// while keeping non-debrief external emails draft_only, external TierNeverDM blocked, and /pause enforced.
	wl.AutoSendExternalMeetingDebriefEmails = true
	wl.Users = append(wl.Users, config.User{
		TelegramID:  3,
		DisplayName: "External Observer",
		Emails:      []string{"observer@external.org"},
		Tier:        config.TierNeverDM,
		Timezone:    "UTC",
	})
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate external observer: %v", err)
	}
	decExtAllowed, err := eng.CheckEmailSend(ctx, EmailRequest{
		To:             "guest@external.org",
		Subject:        "[Meeting Debrief] External Call",
		Body:           "Clean summary without internal links.",
		MeetingDebrief: true,
	})
	if err != nil || !decExtAllowed.Allow || decExtAllowed.Reason != "external_meeting_debrief" {
		t.Fatalf("expected external_meeting_debrief allowed when opted in, got dec=%+v err=%v", decExtAllowed, err)
	}
	decExtNormal, err := eng.CheckEmailSend(ctx, EmailRequest{
		To:      "guest@external.org",
		Subject: "Random follow-up",
		Body:    "Not a meeting debrief.",
	})
	if err != nil || decExtNormal.Allow || !decExtNormal.DraftOnly || decExtNormal.Reason != "external_recipient_draft_only" {
		t.Fatalf("non-debrief external email must remain draft_only even with opt-in, got dec=%+v err=%v", decExtNormal, err)
	}
	if _, err := eng.CheckEmailSend(ctx, EmailRequest{
		To:             "observer@external.org",
		Subject:        "[Meeting Debrief] External Call",
		Body:           "Summary",
		MeetingDebrief: true,
	}); !errors.Is(err, ErrUserNeverDM) {
		t.Fatalf("expected ErrUserNeverDM for external observer even with opt-in, got %v", err)
	}
	_ = st.SetPaused(ctx, true, "test_pause")
	if _, err := eng.CheckEmailSend(ctx, EmailRequest{
		To:             "guest@external.org",
		Subject:        "[Meeting Debrief] External Call",
		Body:           "Summary",
		MeetingDebrief: true,
	}); !errors.Is(err, ErrSystemPaused) {
		t.Fatalf("expected ErrSystemPaused for external debrief while paused, got %v", err)
	}
}
