package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSecretEnvPrecedenceAndSources(t *testing.T) {
	dir := t.TempDir()
	fileSecret := filepath.Join(dir, "token.txt")
	if err := os.WriteFile(fileSecret, []byte("from-key-file\n"), 0o600); err != nil {
		t.Fatalf("WriteFile key_file: %v", err)
	}
	credDir := filepath.Join(dir, "creds")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatalf("MkdirAll creds: %v", err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "DEMO_SECRET"), []byte("from-systemd-cred\n"), 0o600); err != nil {
		t.Fatalf("WriteFile systemd cred: %v", err)
	}

	// 1. Direct env var wins over _FILE and CREDENTIALS_DIRECTORY.
	t.Setenv("DEMO_SECRET", "from-direct-env")
	t.Setenv("DEMO_SECRET_FILE", fileSecret)
	t.Setenv("CREDENTIALS_DIRECTORY", credDir)
	if got := SecretEnv("DEMO_SECRET"); got != "from-direct-env" {
		t.Fatalf("direct env precedence failed: got %q", got)
	}

	// 2. _FILE wins over CREDENTIALS_DIRECTORY when direct env is empty.
	t.Setenv("DEMO_SECRET", "")
	if got := SecretEnv("DEMO_SECRET"); got != "from-key-file" {
		t.Fatalf("_FILE fallback failed: got %q", got)
	}

	// 3. CREDENTIALS_DIRECTORY fallback works when both direct env and _FILE are empty.
	t.Setenv("DEMO_SECRET_FILE", "")
	if got := SecretEnv("DEMO_SECRET"); got != "from-systemd-cred" {
		t.Fatalf("CREDENTIALS_DIRECTORY fallback failed: got %q", got)
	}

	// 4. Missing everywhere returns empty string safely.
	if got := SecretEnv("UNSET_DEMO_SECRET"); got != "" {
		t.Fatalf("expected empty for unset secret, got %q", got)
	}
}
