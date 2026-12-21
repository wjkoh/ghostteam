package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecurityAuditSecretEnvTraversalAndDuplicateEmail(t *testing.T) {
	parentDir := t.TempDir()
	credDir := filepath.Join(parentDir, "creds")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(parentDir, "escaped"), []byte("leaked-secret"), 0o600); err != nil {
		t.Fatalf("WriteFile escaped: %v", err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "VALID_KEY"), []byte("ok-secret"), 0o600); err != nil {
		t.Fatalf("WriteFile VALID_KEY: %v", err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", credDir)

	if got := SecretEnv("../escaped"); got != "" {
		t.Fatalf("SecretEnv must block path traversal keys, got %q", got)
	}
	if got := SecretEnv("VALID_KEY"); got != "ok-secret" {
		t.Fatalf("expected valid credential ok-secret, got %q", got)
	}

	wl, err := LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	// Empty timezone must normalize directly onto w.Users[i].
	wl.Users = append(wl.Users, User{
		TelegramID:  10099,
		DisplayName: "No TZ User",
		Emails:      []string{"notz@example.com"},
		Tier:        TierVerifiedIn,
	})
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate with empty tz: %v", err)
	}
	if wl.Users[len(wl.Users)-1].Timezone != "UTC" {
		t.Fatalf("expected normalized UTC timezone persisted on slice element, got %q", wl.Users[len(wl.Users)-1].Timezone)
	}

	// Duplicate email across two users must fail closed.
	wl.Users = append(wl.Users, User{
		TelegramID:  10100,
		DisplayName: "Dup Email User",
		Emails:      []string{"NOTZ@example.com"},
		Tier:        TierProactivePilot,
	})
	if err := wl.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate email") {
		t.Fatalf("expected duplicate email validation error, got %v", err)
	}
}
