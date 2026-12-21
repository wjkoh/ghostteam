package orchestrator

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

type onboardingMeta struct {
	OnboardingID string `json:"onboarding_id"`
	Email        string `json:"email"`
	DisplayName  string `json:"display_name"`
	Handle       string `json:"handle"`
}

func (o *Orchestrator) handleUnlistedDM(ctx context.Context, msg *telegram.Message) error {
	userID := senderID(msg)
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		o.log.Warn("ignored telegram DM from unlisted user", "user_id", userID)
		return nil
	}

	// Step 1 of 20-second colleague onboarding: corporate email submission -> 6-digit OTP email.
	if addr, ok := extractCorporateEmail(text); ok {
		if !o.wl.IsAllowedEmailDomain(addr) {
			o.log.Warn("ignored onboarding email outside allowlisted domains", "user_id", userID)
			return nil
		}
		if existing, found := o.wl.LookupEmail(addr); found && existing.Tier == config.TierNeverDM {
			o.log.Warn("blocked onboarding for never_dm_observer_only email", "user_id", userID)
			return nil
		}
		// Rate-limit OTP email issuance per Telegram user (60s cooldown) to prevent email bombing.
		cooldownKey := fmt.Sprintf("onboarding_otp_sent_at:%d", userID)
		if prevRaw, exists, _ := o.store.GetRuntimeValue(ctx, cooldownKey); exists {
			if prevAt, pErr := time.Parse(time.RFC3339, strings.TrimSpace(prevRaw)); pErr == nil && time.Since(prevAt) < time.Minute {
				_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
					ChatID: userID,
					Kind:   policy.KindOnboardingOTP,
					Text:   "Please wait 60 seconds before requesting another verification code.",
				}, nil)
				return err
			}
		}
		code, err := o.otpGen()
		if err != nil {
			return err
		}
		displayName := ""
		handle := ""
		if msg.From != nil {
			displayName = strings.TrimSpace(msg.From.FirstName)
			if msg.From.Username != "" {
				handle = "@" + strings.TrimPrefix(msg.From.Username, "@")
			}
		}
		if displayName == "" {
			displayName = addr
		}
		if _, err := o.store.CreateOnboarding(ctx, store.OnboardingRequest{
			TelegramID:  userID,
			Handle:      handle,
			DisplayName: displayName,
			Email:       addr,
			OTPHash:     hashOTP(code),
			ExpiresAt:   time.Now().UTC().Add(10 * time.Minute),
		}); err != nil {
			return err
		}
		if o.mail == nil {
			return errors.New("orchestrator: email sender not configured for onboarding OTP")
		}
		dec, err := o.mail.SendReply(ctx, policy.EmailRequest{
			To:            addr,
			Subject:       "GhostTeam Verification Code",
			Body:          fmt.Sprintf("Your 6-digit GhostTeam verification code is: %s\nValid for 10 minutes.", code),
			OnboardingOTP: true,
		})
		if err != nil {
			return err
		}
		if !dec.Allow {
			return nil
		}
		_ = o.store.SetRuntimeValue(ctx, cooldownKey, time.Now().UTC().Format(time.RFC3339))
		_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: userID,
			Kind:   policy.KindOnboardingOTP,
			Text:   truncateRunes(fmt.Sprintf("Sent a 6-digit code to %s. Reply with the code to verify.", addr), o.wl.MaxTelegramChars),
		}, nil)
		return err
	}

	// Step 2 of 20-second colleague onboarding: 6-digit OTP verification -> approver one-tap confirmation.
	if code, ok := extractSixDigitOTP(text); ok {
		req, err := o.store.GetLatestPendingOnboarding(ctx, userID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if time.Now().UTC().After(req.ExpiresAt) {
			_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID: userID,
				Kind:   policy.KindOnboardingOTP,
				Text:   "Verification code expired. Send your corporate email again.",
			}, nil)
			return err
		}
		attemptsKey := fmt.Sprintf("onboarding_otp_fails:%s", req.ID)
		fails := 0
		if rawFails, exists, _ := o.store.GetRuntimeValue(ctx, attemptsKey); exists {
			fails, _ = strconv.Atoi(strings.TrimSpace(rawFails))
		}
		const maxOTPAttempts = 5
		if fails >= maxOTPAttempts {
			_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID: userID,
				Kind:   policy.KindOnboardingOTP,
				Text:   "Too many invalid attempts. Send your corporate email again for a new code.",
			}, nil)
			return err
		}
		providedHash := hashOTP(code)
		if subtle.ConstantTimeCompare([]byte(providedHash), []byte(req.OTPHash)) != 1 {
			fails++
			_ = o.store.SetRuntimeValue(ctx, attemptsKey, strconv.Itoa(fails))
			msgText := "Invalid 6-digit code. Please check your corporate email and retry."
			if fails >= maxOTPAttempts {
				msgText = "Too many invalid attempts. Send your corporate email again for a new code."
			}
			_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID: userID,
				Kind:   policy.KindOnboardingOTP,
				Text:   msgText,
			}, nil)
			return err
		}
		if err := o.store.MarkOnboardingOTPVerified(ctx, req.ID); err != nil {
			return err
		}
		metaBytes, _ := json.Marshal(onboardingMeta{
			OnboardingID: req.ID,
			Email:        req.Email,
			DisplayName:  req.DisplayName,
			Handle:       req.Handle,
		})
		aprID, err := o.store.CreateApproval(ctx, store.Approval{
			Kind:         "onboarding",
			TargetUserID: req.TelegramID,
			TargetEmail:  req.Email,
			Body:         fmt.Sprintf("Colleague OTP verified: %s (%s)", req.DisplayName, req.Email),
			MetadataJSON: string(metaBytes),
		})
		if err != nil {
			return err
		}
		o.notifyAdminsApproval(ctx, aprID, "Colleague Onboarding", fmt.Sprintf("%s (%s) verified corporate email OTP.", req.DisplayName, req.Email))
		_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: userID,
			Kind:   policy.KindOnboardingOTP,
			Text:   "Email verified. Waiting for one-tap team confirmation.",
		}, nil)
		return err
	}

	o.log.Warn("ignored telegram DM from unlisted user", "user_id", userID)
	return nil
}

func (o *Orchestrator) completeOnboardingApproval(ctx context.Context, apr store.Approval, status string, approverID int64) error {
	var meta onboardingMeta
	_ = json.Unmarshal([]byte(apr.MetadataJSON), &meta)
	if meta.OnboardingID != "" {
		_ = o.store.CompleteOnboarding(ctx, meta.OnboardingID, status, approverID)
	}
	if status != "approved" {
		return nil
	}
	if err := o.store.UpsertDynamicUser(ctx, store.DynamicUser{
		TelegramID:  apr.TargetUserID,
		Handle:      meta.Handle,
		DisplayName: meta.DisplayName,
		Email:       meta.Email,
		Tier:        string(config.TierVerifiedIn),
		Timezone:    "UTC",
		ApprovedBy:  approverID,
	}); err != nil {
		return err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   approverID,
		EventType: "colleague_onboarded",
		AfterText: meta.Email,
		Decision:  "verified_inbound",
	})
	_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID: apr.TargetUserID,
		Kind:   policy.KindDirectReply,
		Text:   truncateRunes("Approved. You are now verified to DM and forward emails.", o.wl.MaxTelegramChars),
	}, nil)
	return err
}

func generateSixDigitOTP() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func hashOTP(code string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(code)))
	return hex.EncodeToString(sum[:])
}

func extractCorporateEmail(text string) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(text))
	for _, f := range fields {
		clean := strings.Trim(f, "<>,.;:")
		if strings.Count(clean, "@") == 1 && !strings.HasPrefix(clean, "@") && !strings.HasSuffix(clean, "@") {
			parts := strings.SplitN(clean, "@", 2)
			if strings.Contains(parts[1], ".") {
				return strings.ToLower(clean), true
			}
		}
	}
	return "", false
}

func extractSixDigitOTP(text string) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(text))
	for _, f := range fields {
		if len(f) == 6 {
			allDigits := true
			for i := 0; i < 6; i++ {
				if f[i] < '0' || f[i] > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				return f, true
			}
		}
	}
	return "", false
}

// resolveVisibleUpcomingMeetings expands recurring series while suppressing any occurrence
