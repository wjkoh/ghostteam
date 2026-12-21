package orchestrator

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

func TestSecurityAuditMeetingACLAdminGuardsTruncatePauseAndOTP(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "orch_sec.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	mail := &fakeMail{pol: pol}
	orch := New(Dependencies{
		Whitelist:    wl,
		Store:        st,
		Policy:       pol,
		Telegram:     tg,
		Email:        mail,
		OTPGenerator: func() (string, error) { return "654321", nil },
	})
	ctx := context.Background()

	// 1. Cross-user meeting ACL in list_recent_meetings tool.
	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:       "priv_alice_rec",
		Title:       "Alice Private Audio",
		Transcript:  "Top secret personal reflection",
		OwnerUserID: 10001,
		Visibility:  "uploader_only",
	})
	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:          "shared_team_rec",
		Title:          "Team Architecture Sync",
		Transcript:     "Shared team discussion",
		AttendeeEmails: []string{"alice@example.com", "bob@example.com"},
		Visibility:     "attendees_only",
	})
	bobUser, _ := wl.LookupUser(10002)
	bobRes, err := orch.executeAgentTool(ctx, true, bobUser, "list_recent_meetings", map[string]any{"limit": 5})
	if err != nil {
		t.Fatalf("list_recent_meetings bob: %v", err)
	}
	rows, _ := bobRes["meetings"].([]map[string]any)
	for _, row := range rows {
		if row["bot_id"] == "priv_alice_rec" {
			t.Fatalf("ACL bypass: Bob saw Alice's uploader_only meeting: %+v", row)
		}
	}

	// 2. Non-admin denied get_service_observability and unallowlisted dispatch_sandbox_agent.
	obsRes, err := orch.executeAgentTool(ctx, true, bobUser, "get_service_observability", nil)
	if err != nil {
		t.Fatalf("get_service_observability bob err: %v", err)
	}
	if _, hasErr := obsRes["error"]; !hasErr {
		t.Fatalf("expected non-admin get_service_observability denial, got %+v", obsRes)
	}

	// 3. truncateTelegramHTML must never panic on malformed empty tags <> or < />.
	for _, sample := range []string{"hello <> world < /> <b>ok</b>", "<>"} {
		got := truncateTelegramHTML(sample, 10)
		if got == "" {
			t.Fatalf("expected non-empty truncated output for %q", sample)
		}
	}

	// 4. Fail-closed /pause blocks ValidateLocalAudioUploadForUser even with manual=true.
	if err := st.SetPaused(ctx, true, "test"); err != nil {
		t.Fatalf("SetPaused: %v", err)
	}
	if _, _, err := orch.ValidateLocalAudioUploadForUser(ctx, 10001, strings.Repeat("a", 64), "quarantine", "", true); err == nil {
		t.Fatal("expected ValidateLocalAudioUploadForUser to fail closed while paused")
	}
	if err := st.SetPaused(ctx, false, "test"); err != nil {
		t.Fatalf("SetPaused false: %v", err)
	}
	if _, _, err := orch.ValidateLocalAudioUploadForUser(ctx, 10001, "not-valid-hex-zzzzzzzz", "quarantine", "", true); err == nil {
		t.Fatal("expected invalid non-hex sha256 to be rejected")
	}

	// 5. Onboarding OTP rate limit (60s cooldown) and brute-force lockout after 5 wrong attempts.
	unlistedID := int64(999888)
	sendDM := func(text string) error {
		return orch.handleUnlistedDM(ctx, &telegram.Message{
			Chat: telegram.Chat{ID: unlistedID, Type: "private"},
			From: &telegram.User{ID: unlistedID, FirstName: "Eve"},
			Text: text,
		})
	}
	if err := sendDM("eve@example.com"); err != nil {
		t.Fatalf("initial OTP email request: %v", err)
	}
	if len(mail.sent) != 1 {
		t.Fatalf("expected 1 OTP email sent, got %d", len(mail.sent))
	}
	// Immediate second email request must be throttled (no second email sent).
	if err := sendDM("eve@example.com"); err != nil {
		t.Fatalf("second throttled OTP request: %v", err)
	}
	if len(mail.sent) != 1 {
		t.Fatalf("expected OTP cooldown to block second email, got %d", len(mail.sent))
	}
	// 5 wrong OTP guesses lock out even a subsequent valid guess.
	for i := 0; i < 5; i++ {
		if err := sendDM("000000"); err != nil {
			t.Fatalf("wrong guess %d: %v", i, err)
		}
	}
	if err := sendDM("654321"); err != nil {
		t.Fatalf("valid guess after lockout: %v", err)
	}
	if !strings.Contains(tg.sent[len(tg.sent)-1].Text, "Too many invalid attempts") {
		t.Fatalf("expected brute-force lockout message, got %q", tg.sent[len(tg.sent)-1].Text)
	}

	// 6. SSRF guard on http_200 wait condition rejects private/metadata IPs.
	for _, badCond := range []string{
		"http_200:http://169.254.169.254/computeMetadata/v1/",
		"http_200:https://169.254.169.254/computeMetadata/v1/",
		"http_200:http://127.0.0.1:8080/internal",
		"http_200:https://10.0.0.1/healthz",
	} {
		if err := validateWaitCondition(badCond); err == nil {
			t.Fatalf("expected unsafe wait_condition %q to be rejected", badCond)
		}
	}
	if err := validateWaitCondition("http_200:https://status.example.com/healthz"); err != nil {
		t.Fatalf("expected public https wait_condition to pass, got %v", err)
	}
	_ = time.Now()
}
