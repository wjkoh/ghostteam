package policy

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/store"
)

func TestSecurityAuditPolicyFailClosedEdges(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	// Add a never_dm user with an external email address to verify TierNeverDM beats external CalendarRSVP.
	wl.Users = append(wl.Users, config.User{
		TelegramID:  19999,
		DisplayName: "External Observer",
		Emails:      []string{"observer@external-partner.org"},
		Tier:        config.TierNeverDM,
		Timezone:    "UTC",
	})
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "policy_sec.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	eng := New(wl, st)
	ctx := context.Background()

	// 1. ChatID == 0 must fail closed even for KindOnboardingOTP.
	if _, err := eng.CheckTelegramSend(ctx, TelegramRequest{
		ChatID: 0,
		Kind:   KindOnboardingOTP,
		Text:   "123456",
	}); !errors.Is(err, ErrUnknownRecipient) {
		t.Fatalf("expected ErrUnknownRecipient for ChatID=0, got %v", err)
	}

	// 2. Empty email recipient must fail closed even for CalendarRSVP.
	if _, err := eng.CheckEmailSend(ctx, EmailRequest{
		To:           "   ",
		Subject:      "RSVP",
		Body:         "Accepted",
		CalendarRSVP: true,
	}); !errors.Is(err, ErrUnknownRecipient) {
		t.Fatalf("expected ErrUnknownRecipient for empty To, got %v", err)
	}

	// 3. TierNeverDM user on external domain must be blocked even for CalendarRSVP.
	if _, err := eng.CheckEmailSend(ctx, EmailRequest{
		To:           "observer@external-partner.org",
		Subject:      "RSVP",
		Body:         "Accepted",
		CalendarRSVP: true,
	}); !errors.Is(err, ErrUserNeverDM) {
		t.Fatalf("expected ErrUserNeverDM for external observer RSVP, got %v", err)
	}
}
