package config

import (
	"os"
	"path/filepath"
	"strings"
)

// SecretEnv resolves a configuration secret from standard cloud-agnostic sources in order:
// 1) Direct environment variable (e.g. TELEGRAM_BOT_TOKEN — .env, SOPS exec-env, Cloud Run, Doppler, Infisical).
// 2) File path in <KEY>_FILE (e.g. TELEGRAM_BOT_TOKEN_FILE — Docker Secrets, Kubernetes mounts, sops-nix, agenix).
// 3) Systemd LoadCredential file at $CREDENTIALS_DIRECTORY/<KEY> (Linux systemd-creds).
func SecretEnv(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	if filePath := strings.TrimSpace(os.Getenv(key + "_FILE")); filePath != "" {
		if raw, err := os.ReadFile(filePath); err == nil {
			if v := strings.TrimSpace(string(raw)); v != "" {
				return v
			}
		}
	}
	if credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY")); credDir != "" && isSafeSecretKey(key) {
		if raw, err := os.ReadFile(filepath.Join(credDir, key)); err == nil {
			if v := strings.TrimSpace(string(raw)); v != "" {
				return v
			}
		}
	}
	return ""
}

func isSafeSecretKey(key string) bool {
	if key == "" {
		return false
	}
	for _, r := range key {
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_') {
			return false
		}
	}
	return true
}
