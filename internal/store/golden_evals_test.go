package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScrubEvalTextRedactsPIIAndSecrets(t *testing.T) {
	ghToken := "ghp_" + "1234567890abcdefghij123456"
	ghPat := "github_" + "pat_11AAAAAA_BBBBBBBBBBBBBBBBBBBBBB"
	resendKey := "re_" + "abcdefghijklmnop12345"
	pemBlock := "-----BEGIN RSA " + "PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA " + "PRIVATE KEY-----"

	raw := strings.Join([]string{
		"Contact alice.smith@example.com or @alice_ops on +1-555-867-5309 from 10.20.30.40",
		"GitHub token " + ghToken + " and " + ghPat,
		"Resend " + resendKey + " and Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig",
		"Telegram /bot123456789:AAH1234567890abcdefGHIJ and api_key=supersecretvalue123",
		pemBlock,
	}, "\n")

	scrubbed := ScrubEvalText(raw)
	for _, forbidden := range []string{
		"alice.smith@example.com",
		"@alice_ops",
		"555-867-5309",
		"10.20.30.40",
		ghToken,
		"11AAAAAA_BBBB",
		resendKey,
		"eyJhbGciOiJIUzI1NiJ9",
		"123456789:AAH1234567890",
		"supersecretvalue123",
		"MIIEowIBAAKCAQEA",
	} {
		if strings.Contains(scrubbed, forbidden) {
			t.Fatalf("expected %q to be redacted, got:\n%s", forbidden, scrubbed)
		}
	}
	for _, marker := range []string{
		"[REDACTED_EMAIL]",
		"[REDACTED_HANDLE]",
		"[REDACTED_PHONE]",
		"[REDACTED_IP]",
		"[REDACTED_TOKEN]",
		"[REDACTED_SECRET]",
		"[REDACTED_PRIVATE_KEY]",
	} {
		if !strings.Contains(scrubbed, marker) {
			t.Fatalf("expected redaction marker %q in output:\n%s", marker, scrubbed)
		}
	}
}

func TestGoldenEvalTaskStoreCRUDAndLimit(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "golden.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	id1, err := st.SaveGoldenEvalTask(ctx, GoldenEvalTask{
		TaskID:            "pr:acme/ghostteam:42",
		Category:          "autonomous_pr",
		Instruction:       "Fix auth bug reported by bob@example.com with token " + "ghp_" + "1234567890abcdefghij123456",
		ExpectedTools:     []string{"read_github_repo_file", "submit_pr", "submit_pr"},
		ReferenceOutcome:  "merged: Fix auth bug",
		BaselineModel:     "gemini-4-neon",
		BaselineLatencyMS: 1450,
		PromptTokens:      1200,
		OutputTokens:      340,
		PassOutcome:       true,
		SourceRef:         "pr:acme/ghostteam:42",
		CreatedAt:         t0,
	})
	if err != nil {
		t.Fatalf("SaveGoldenEvalTask 1: %v", err)
	}
	if id1 != "pr:acme/ghostteam:42" {
		t.Fatalf("unexpected id1: %q", id1)
	}

	_, err = st.SaveGoldenEvalTask(ctx, GoldenEvalTask{
		TaskID:            "inbox:goal-99",
		Category:          "inbox_workflow",
		Instruction:       "Audit deployment config",
		ExpectedTools:     []string{"check_official_models"},
		ReferenceOutcome:  "completed cleanly",
		BaselineModel:     "gemini-4-neon",
		BaselineLatencyMS: 800,
		PassOutcome:       true,
		CreatedAt:         t0.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("SaveGoldenEvalTask 2: %v", err)
	}

	cnt, err := st.CountGoldenEvalTasks(ctx)
	if err != nil || cnt != 2 {
		t.Fatalf("CountGoldenEvalTasks: got (%d, %v), want (2, nil)", cnt, err)
	}

	limited, err := st.ListGoldenEvalTasks(ctx, 1)
	if err != nil || len(limited) != 1 {
		t.Fatalf("ListGoldenEvalTasks(1): got (%d, %v), want (1, nil)", len(limited), err)
	}
	if limited[0].TaskID != "inbox:goal-99" {
		t.Fatalf("expected newest task first, got %q", limited[0].TaskID)
	}

	all, err := st.ListGoldenEvalTasks(ctx, 0)
	if err != nil || len(all) != 2 {
		t.Fatalf("ListGoldenEvalTasks(0): got (%d, %v), want (2, nil)", len(all), err)
	}
	prTask := all[1]
	if strings.Contains(prTask.Instruction, "bob@example.com") || strings.Contains(prTask.Instruction, "ghp_") {
		t.Fatalf("expected PII/secret redacted in stored instruction, got %q", prTask.Instruction)
	}
	if len(prTask.ExpectedTools) != 2 {
		t.Fatalf("expected deduplicated tools, got %v", prTask.ExpectedTools)
	}
}
