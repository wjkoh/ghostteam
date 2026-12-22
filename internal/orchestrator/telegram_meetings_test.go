package orchestrator

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

func TestParseTelegramMeetingInvite(t *testing.T) {
	pst := loadLocationWithFallback("America/Los_Angeles", "PST", -8*3600)
	kst := loadLocationWithFallback("Asia/Seoul", "KST", 9*3600)
	now := time.Date(2026, 12, 22, 21, 0, 0, 0, time.UTC)

	tests := []struct {
		name         string
		msg          telegram.Message
		fallback     string
		defaultLoc   *time.Location
		now          time.Time
		wantOK       bool
		wantURL      string
		wantTitle    string
		wantHasStart bool
		wantStartUTC time.Time
	}{
		{
			name: "korean zoom invite afternoon seoul",
			msg: telegram.Message{
				Text: "주제: Acme TF 정기회의\n시간: 2026년 12월 24일 01:00 오후 서울\n\nZoom 회의 참가\nhttps://us05web.zoom.us/j/12345678901?pwd=sampletoken.1",
			},
			fallback:     "Room Meeting",
			defaultLoc:   pst,
			now:          now,
			wantOK:       true,
			wantURL:      "https://us05web.zoom.us/j/12345678901?pwd=sampletoken.1",
			wantTitle:    "Acme TF 정기회의",
			wantHasStart: true,
			wantStartUTC: time.Date(2026, 12, 24, 4, 0, 0, 0, time.UTC),
		},
		{
			name: "korean zoom invite morning parenthesized seoul",
			msg: telegram.Message{
				Text: "금일 오전 회의 링크를 안내드립니다.\n\n주제: 제품 기획 정기회의\n시간: 2026년 12월 24일 10:30 오전 (서울)\n\nZoom 회의 참가\nhttps://us05web.zoom.us/j/85800001111?pwd=tok.1",
			},
			fallback:     "Room Meeting",
			defaultLoc:   pst,
			now:          now,
			wantOK:       true,
			wantURL:      "https://us05web.zoom.us/j/85800001111?pwd=tok.1",
			wantTitle:    "제품 기획 정기회의",
			wantHasStart: true,
			wantStartUTC: time.Date(2026, 12, 24, 1, 30, 0, 0, time.UTC),
		},
		{
			name: "korean short date KST with bracketed title",
			msg: telegram.Message{
				Text: "금주 [Acme 2TF 미팅] 안내드립니다.\n일시: 12/24 (목) 오전 10시 KST\nhttps://us06web.zoom.us/j/99900011122?pwd=abc.1",
			},
			fallback:     "Fallback",
			defaultLoc:   pst,
			now:          now,
			wantOK:       true,
			wantURL:      "https://us06web.zoom.us/j/99900011122?pwd=abc.1",
			wantTitle:    "Acme 2TF 미팅",
			wantHasStart: true,
			wantStartUTC: time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC),
		},
		{
			name: "english zoom invite pacific time",
			msg: telegram.Message{
				Text: "Topic: Weekly Product Sync\nTime: Dec 23, 2026 05:00 PM Pacific Time (US and Canada)\nhttps://us05web.zoom.us/j/55511122233?pwd=xyz.1",
			},
			fallback:     "Fallback",
			defaultLoc:   time.UTC,
			now:          now,
			wantOK:       true,
			wantURL:      "https://us05web.zoom.us/j/55511122233?pwd=xyz.1",
			wantTitle:    "Weekly Product Sync",
			wantHasStart: true,
			wantStartUTC: time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC),
		},
		{
			name: "google redirect wrapped zoom link via text_link entity",
			msg: telegram.Message{
				Text: "Join Zoom Meeting",
				Entities: []telegram.MessageEntity{
					{
						Type:   "text_link",
						Offset: 0,
						Length: 17,
						URL:    "https://www.google.com/url?q=https://us06web.zoom.us/j/87659876235?pwd%3Dsample.1&sa=D&source=calendar",
					},
				},
			},
			fallback:     "Acme Sync",
			defaultLoc:   pst,
			now:          now,
			wantOK:       true,
			wantURL:      "https://us06web.zoom.us/j/87659876235?pwd=sample.1",
			wantTitle:    "Acme Sync",
			wantHasStart: false,
		},
		{
			name: "korean relative soon reminder in KST",
			msg: telegram.Message{
				Text: "잠시 후 10시 회의 리마인드입니다.\nhttps://us06web.zoom.us/j/88465367755?pwd=rem.1",
			},
			fallback:     "Reminder Call",
			defaultLoc:   kst,
			now:          time.Date(2026, 12, 24, 0, 46, 0, 0, time.UTC), // 09:46 KST
			wantOK:       true,
			wantURL:      "https://us06web.zoom.us/j/88465367755?pwd=rem.1",
			wantTitle:    "Reminder Call",
			wantHasStart: true,
			wantStartUTC: time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC), // 10:00 KST
		},
		{
			name: "non meeting article url ignored",
			msg: telegram.Message{
				Text: "Read this article: https://example.com/news/2026",
			},
			fallback:   "Room",
			defaultLoc: time.UTC,
			now:        now,
			wantOK:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseTelegramMeetingInvite(tc.msg, tc.fallback, tc.defaultLoc, tc.now)
			if ok != tc.wantOK {
				t.Fatalf("ok=%v want %v (got=%+v)", ok, tc.wantOK, got)
			}
			if !tc.wantOK {
				return
			}
			if got.MeetingURL != tc.wantURL {
				t.Fatalf("url=%q want %q", got.MeetingURL, tc.wantURL)
			}
			if got.Title != tc.wantTitle {
				t.Fatalf("title=%q want %q", got.Title, tc.wantTitle)
			}
			if got.HasStartTime != tc.wantHasStart {
				t.Fatalf("hasStart=%v want %v", got.HasStartTime, tc.wantHasStart)
			}
			if tc.wantHasStart && !got.StartUTC.Equal(tc.wantStartUTC) {
				t.Fatalf("startUTC=%s want %s", got.StartUTC.Format(time.RFC3339), tc.wantStartUTC.Format(time.RFC3339))
			}
		})
	}
}

func TestGroupMeetingLinkDetectionApprovalScheduleAndCancel(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "tg_group_meetings.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	rc := &fakeRecallClient{}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		Email:     &fakeMail{pol: pol},
		Recall:    rc,
	})
	ctx := context.Background()

	// Use a future meeting 3 hours from now in KST.
	kst := loadLocationWithFallback("Asia/Seoul", "KST", 9*3600)
	futureStart := time.Now().UTC().Add(3 * time.Hour).Truncate(time.Minute)
	futureKST := futureStart.In(kst)
	meridiem := "오전"
	hr12 := futureKST.Hour()
	if hr12 == 0 {
		hr12 = 12
	} else if hr12 == 12 {
		meridiem = "오후"
	} else if hr12 > 12 {
		hr12 -= 12
		meridiem = "오후"
	}
	futureInvite := fmt.Sprintf("주제: Acme TF 정기회의\n시간: %d년 %d월 %d일 %02d:%02d %s 서울\n\nZoom 회의 참가\nhttps://us05web.zoom.us/j/88200011122?pwd=future.1",
		futureKST.Year(), int(futureKST.Month()), futureKST.Day(), hr12, futureKST.Minute(), meridiem)

	silentGroupID := wl.SilentGroupChats[0].ChatID
	// 1. Silent observer group receives a future Zoom invite -> zero writes to group, one approval card to pilot_admin.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 501,
			Chat:      telegram.Chat{ID: silentGroupID, Type: "supergroup", Title: "Acme TF"},
			From:      &telegram.User{ID: 10002, FirstName: "Bob"},
			Text:      futureInvite,
		},
	}); err != nil {
		t.Fatalf("group zoom invite: %v", err)
	}
	if len(rc.created) != 0 {
		t.Fatalf("group invite must NEVER auto-join without admin approval, created=%d", len(rc.created))
	}
	for _, sent := range tg.sent {
		if sent.ChatID == silentGroupID {
			t.Fatalf("silent group write violated: %+v", sent)
		}
	}
	if len(tg.sent) != 1 || tg.sent[0].ChatID != 10001 {
		t.Fatalf("expected 1 admin approval card, got %+v", tg.sent)
	}
	if !strings.Contains(tg.sent[0].Text, "Acme TF 정기회의") {
		t.Fatalf("expected parsed meeting title in admin card, got: %s", tg.sent[0].Text)
	}
	if len(tg.markups) != 1 || tg.markups[0] == nil || len(tg.markups[0].InlineKeyboard) != 2 {
		t.Fatalf("expected Schedule Join / Join Now / Ignore keyboard, got %+v", tg.markups)
	}
	schedBtn := tg.markups[0].InlineKeyboard[0][0]
	nowBtn := tg.markups[0].InlineKeyboard[0][1]
	ignoreBtn := tg.markups[0].InlineKeyboard[1][0]
	if !strings.HasPrefix(schedBtn.CallbackData, "approve:apr_") ||
		!strings.HasPrefix(nowBtn.CallbackData, "mjoin_now:apr_") ||
		!strings.HasPrefix(ignoreBtn.CallbackData, "reject:apr_") {
		t.Fatalf("unexpected callback buttons: %+v", tg.markups[0].InlineKeyboard)
	}

	// 2. Duplicate/edited repost of the same link in the group must deduplicate cleanly.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 502,
			Chat:      telegram.Chat{ID: silentGroupID, Type: "supergroup", Title: "Acme TF"},
			From:      &telegram.User{ID: 10002, FirstName: "Bob"},
			Text:      futureInvite,
		},
	}); err != nil {
		t.Fatalf("duplicate group invite: %v", err)
	}
	if len(tg.sent) != 1 {
		t.Fatalf("expected duplicate group link to be deduplicated, sent=%d", len(tg.sent))
	}

	// 3. Stale meeting from 5 hours ago must be ignored.
	staleInvite := "주제: Past Sync\n시간: 2020년 1월 2일 10:00 오전 서울\nhttps://us05web.zoom.us/j/11122233344?pwd=old.1"
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 503,
			Chat:      telegram.Chat{ID: silentGroupID, Type: "supergroup", Title: "Acme TF"},
			From:      &telegram.User{ID: 10002, FirstName: "Bob"},
			Text:      staleInvite,
		},
	}); err != nil {
		t.Fatalf("stale group invite: %v", err)
	}
	if len(tg.sent) != 1 {
		t.Fatalf("expected stale meeting invite to be ignored, sent=%d", len(tg.sent))
	}

	// 4. Admin taps Schedule Join (approve:<aprID>) -> Recall bot scheduled with join_at = start - 1m.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:   "cb_sched",
			From: telegram.User{ID: 10001},
			Message: &telegram.Message{
				MessageID: 901,
				Chat:      telegram.Chat{ID: 10001, Type: "private"},
			},
			Data: schedBtn.CallbackData,
		},
	}); err != nil {
		t.Fatalf("approve scheduled join: %v", err)
	}
	if len(rc.created) != 1 {
		t.Fatalf("expected 1 scheduled Recall bot, got %d", len(rc.created))
	}
	if rc.created[0].JoinAt == nil {
		t.Fatal("expected non-nil JoinAt for future meeting")
	}
	wantJoinAt := futureStart.Add(-1 * time.Minute)
	if !rc.created[0].JoinAt.Equal(wantJoinAt) {
		t.Fatalf("JoinAt=%s want %s", rc.created[0].JoinAt.Format(time.RFC3339), wantJoinAt.Format(time.RFC3339))
	}
	uid := rc.created[0].Metadata["meeting_uid"]
	if uid == "" {
		t.Fatal("expected meeting_uid metadata on Recall bot")
	}
	mtg, err := st.GetMeeting(ctx, uid)
	if err != nil {
		t.Fatalf("GetMeeting(%s): %v", uid, err)
	}
	if mtg.Summary != "Acme TF 정기회의" || mtg.Status != "scheduled" || mtg.BotID != "bot_test_001" {
		t.Fatalf("unexpected persisted meeting: %+v", mtg)
	}
	if len(tg.editMarkups) == 0 || tg.editMarkups[len(tg.editMarkups)-1] == nil {
		t.Fatal("expected approval card edited with Cancel Bot button")
	}
	cancelData := tg.editMarkups[len(tg.editMarkups)-1].InlineKeyboard[0][0].CallbackData
	if cancelData != "mbot_cancel:"+uid {
		t.Fatalf("cancel callback=%q want %q", cancelData, "mbot_cancel:"+uid)
	}

	// 5. Admin taps Cancel Bot -> Recall DeleteBot called and meeting marked cancelled.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:   "cb_cancel",
			From: telegram.User{ID: 10001},
			Message: &telegram.Message{
				MessageID: 901,
				Chat:      telegram.Chat{ID: 10001, Type: "private"},
			},
			Data: cancelData,
		},
	}); err != nil {
		t.Fatalf("cancel meeting bot: %v", err)
	}
	if len(rc.deleted) != 1 || rc.deleted[0] != "bot_test_001" {
		t.Fatalf("expected DeleteBot(bot_test_001), got %+v", rc.deleted)
	}
	mtgAfter, err := st.GetMeeting(ctx, uid)
	if err != nil || mtgAfter.Status != "cancelled" {
		t.Fatalf("expected cancelled status, got %+v err=%v", mtgAfter, err)
	}

	// 6. Second future group link -> admin taps Join Now (mjoin_now:<aprID>) -> JoinAt is nil (immediate).
	invite2 := fmt.Sprintf("Topic: Urgent Sync\nTime: %s\nhttps://us05web.zoom.us/j/77788899900?pwd=now.1", futureStart.Format(time.RFC3339))
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 504,
			Chat:      telegram.Chat{ID: silentGroupID, Type: "supergroup", Title: "Acme TF"},
			From:      &telegram.User{ID: 10002, FirstName: "Bob"},
			Text:      invite2,
		},
	}); err != nil {
		t.Fatalf("second group invite: %v", err)
	}
	joinNowData := tg.markups[len(tg.markups)-1].InlineKeyboard[0][1].CallbackData
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:   "cb_now",
			From: telegram.User{ID: 10001},
			Message: &telegram.Message{
				MessageID: 902,
				Chat:      telegram.Chat{ID: 10001, Type: "private"},
			},
			Data: joinNowData,
		},
	}); err != nil {
		t.Fatalf("mjoin_now callback: %v", err)
	}
	if len(rc.created) != 2 || rc.created[1].JoinAt != nil {
		t.Fatalf("expected immediate Recall bot (JoinAt=nil), got %+v", rc.created)
	}

	// 7. Third group link -> admin taps Ignore (reject:<aprID>) -> no Recall bot, meeting marked cancelled.
	invite3 := "https://meet.google.com/zzz-yyyy-xxx"
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 505,
			Chat:      telegram.Chat{ID: silentGroupID, Type: "supergroup", Title: "Acme TF"},
			From:      &telegram.User{ID: 10002, FirstName: "Bob"},
			Text:      invite3,
		},
	}); err != nil {
		t.Fatalf("third group invite: %v", err)
	}
	rejectData := tg.markups[len(tg.markups)-1].InlineKeyboard[0][1].CallbackData
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		CallbackQuery: &telegram.CallbackQuery{
			ID:   "cb_rej",
			From: telegram.User{ID: 10001},
			Message: &telegram.Message{
				MessageID: 903,
				Chat:      telegram.Chat{ID: 10001, Type: "private"},
			},
			Data: rejectData,
		},
	}); err != nil {
		t.Fatalf("reject meeting_join: %v", err)
	}
	if len(rc.created) != 2 {
		t.Fatalf("rejected meeting_join must not launch Recall bot, created=%d", len(rc.created))
	}
}

func TestForwardDMUpgradedJoinAndAgentTool(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "tg_dm_meetings.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	rc := &fakeRecallClient{}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		Email:     &fakeMail{pol: pol},
		Recall:    rc,
	})
	ctx := context.Background()

	futureStart := time.Now().UTC().Add(4 * time.Hour).Truncate(time.Minute)

	// 1. Admin forwards a Zoom invite directly in DM -> auto-schedules with JoinAt and Cancel Bot button.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID:   701,
			Chat:        telegram.Chat{ID: 10001, Type: "private"},
			From:        &telegram.User{ID: 10001},
			ForwardDate: time.Now().UTC().Unix(),
			Text:        fmt.Sprintf("Topic: Forwarded Weekly Sync\nTime: %s\nhttps://us05web.zoom.us/j/22233344455?pwd=fwd.1", futureStart.Format(time.RFC3339)),
		},
	}); err != nil {
		t.Fatalf("admin forward DM: %v", err)
	}
	if len(rc.created) != 1 || rc.created[0].JoinAt == nil {
		t.Fatalf("expected scheduled Recall bot from forwarded DM, got %+v", rc.created)
	}
	if !rc.created[0].JoinAt.Equal(futureStart.Add(-1 * time.Minute)) {
		t.Fatalf("JoinAt=%s want %s", rc.created[0].JoinAt.Format(time.RFC3339), futureStart.Add(-1*time.Minute).Format(time.RFC3339))
	}
	if len(tg.markups) == 0 || tg.markups[0] == nil || !strings.HasPrefix(tg.markups[0].InlineKeyboard[0][0].CallbackData, "mbot_cancel:") {
		t.Fatalf("expected Cancel Bot inline button, got %+v", tg.markups)
	}

	// 2. Admin uses upgraded /join with multi-line invite text -> schedules with title and JoinAt.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID: 702,
			Chat:      telegram.Chat{ID: 10001, Type: "private"},
			From:      &telegram.User{ID: 10001},
			Text:      fmt.Sprintf("/join Topic: Design Review\nTime: %s\nhttps://meet.google.com/abc-defg-hij", futureStart.Format(time.RFC3339)),
		},
	}); err != nil {
		t.Fatalf("upgraded /join: %v", err)
	}
	if len(rc.created) != 2 || rc.created[1].JoinAt == nil {
		t.Fatalf("expected scheduled Recall bot from upgraded /join, got %+v", rc.created)
	}

	// 3. Non-admin forwards Zoom invite -> queued for admin approval, never launched directly.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			MessageID:   703,
			Chat:        telegram.Chat{ID: 10002, Type: "private"},
			From:        &telegram.User{ID: 10002},
			ForwardDate: time.Now().UTC().Unix(),
			Text:        "https://us05web.zoom.us/j/66677788899?pwd=bob.1",
		},
	}); err != nil {
		t.Fatalf("non-admin forward DM: %v", err)
	}
	if len(rc.created) != 2 {
		t.Fatalf("non-admin forwarded invite must wait for approval, created=%d", len(rc.created))
	}

	// 4. schedule_meeting_bot agent tool enforces pilot_admin and schedules cleanly.
	nonAdminRes, err := orch.executeAgentTool(ctx, false, wl.Users[1], "schedule_meeting_bot", map[string]any{
		"meeting_url": "https://meet.google.com/non-admn-usr",
	})
	if err != nil || nonAdminRes["error"] == nil {
		t.Fatalf("expected non-admin tool denial, got res=%+v err=%v", nonAdminRes, err)
	}
	adminRes, err := orch.executeAgentTool(ctx, false, wl.Users[0], "schedule_meeting_bot", map[string]any{
		"meeting_url":   "https://us05web.zoom.us/j/33344455566?pwd=tool.1",
		"title":         "Agent Scheduled Sync",
		"start_rfc3339": futureStart.Format(time.RFC3339),
	})
	if err != nil || adminRes["error"] != nil {
		t.Fatalf("admin schedule_meeting_bot failed: res=%+v err=%v", adminRes, err)
	}
	if adminRes["scheduled"] != true || len(rc.created) != 3 || rc.created[2].JoinAt == nil {
		t.Fatalf("expected scheduled bot from agent tool, res=%+v created=%+v", adminRes, rc.created)
	}
}

func FuzzParseTelegramMeetingInvite(f *testing.F) {
	f.Add("주제: Weekly TF\n시간: 2026년 12월 24일 01:00 오후 서울\nhttps://us05web.zoom.us/j/12345678901?pwd=abc.1")
	f.Add("Topic: Sync\nTime: Dec 23, 2026 05:00 PM PST\nhttps://meet.google.com/abc-defg-hij")
	f.Add("https://www.google.com/url?q=https://us06web.zoom.us/j/999?pwd=1")
	f.Add("일시: 12/24 (목) 오전 10시 KST https://teams.microsoft.com/l/meetup-join/abc")
	f.Add("random text without any link")
	now := time.Date(2026, 12, 22, 21, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, text string) {
		msg := telegram.Message{Text: text}
		_, _ = parseTelegramMeetingInvite(msg, "Fallback", time.UTC, now)
	})
}
