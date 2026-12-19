package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScrubEvalTextFailClosedSecretsAndUnclosedPEM(t *testing.T) {
	fakeGHToken := "ghp_" + "1234567890abcdefghij1234567890"
	fakePEMHeader := "-----BEGIN " + "RSA " + "PRIVATE KEY-----"
	raw := strings.Join([]string{
		"Contact alice.smith@example.com with url https://bot:superpass123@api.example.com/v1",
		`{"api_key": "secret-json-val-999", "token": "tok-abc-123", "Authorization": "Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig"}`,
		fakeGHToken + " key=0x0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		fakePEMHeader + "\nMIIEowIBAAKCAQEA_UNCLOSED_TRUNCATED_KEY_MATERIAL",
	}, "\n")

	scrubbed := ScrubEvalText(raw)
	for _, leaked := range []string{
		"alice.smith@example.com",
		"superpass123",
		"secret-json-val-999",
		"tok-abc-123",
		"eyJhbGciOiJIUzI1NiJ9",
		fakeGHToken[:14],
		"0123456789abcdef0123456789abcdef",
		"MIIEowIBAAKCAQEA_UNCLOSED_TRUNCATED_KEY_MATERIAL",
	} {
		if strings.Contains(scrubbed, leaked) {
			t.Fatalf("ScrubEvalText leaked %q in output:\n%s", leaked, scrubbed)
		}
	}
	if !strings.Contains(scrubbed, "[REDACTED_PRIVATE_KEY]") {
		t.Fatalf("expected [REDACTED_PRIVATE_KEY] marker, got:\n%s", scrubbed)
	}
}

func TestGoldenEvalTasksOrderingAndTrajectoryAgentRole(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "evals.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	base := time.Date(2026, 12, 19, 8, 0, 0, 1000, time.UTC)
	if err := st.UpsertGoldenEvalTask(ctx, GoldenEvalTask{
		TaskID:           "pr_merge:acme/app#1",
		Category:         "pr_merge",
		Instruction:      "Fix bug reported by bob@example.com",
		ExpectedTools:    []string{"read_github_repo_file", "dispatch_sandbox_agent"},
		ReferenceOutcome: "Merged cleanly",
		BaselineModel:    "gemini-4-neon",
		CreatedAt:        base,
	}); err != nil {
		t.Fatalf("UpsertGoldenEvalTask 1: %v", err)
	}
	// Second record within the same second (900ms later) must sort strictly before the first.
	if err := st.UpsertGoldenEvalTask(ctx, GoldenEvalTask{
		TaskID:           "pr_merge:acme/app#2",
		Category:         "pr_merge",
		Instruction:      "Second PR within same second",
		ExpectedTools:    []string{"read_github_repo_file"},
		ReferenceOutcome: "Merged cleanly",
		BaselineModel:    "gemini-4-neon",
		CreatedAt:        base.Add(900 * time.Millisecond),
	}); err != nil {
		t.Fatalf("UpsertGoldenEvalTask 2: %v", err)
	}

	cnt, err := st.CountGoldenEvalTasks(ctx)
	if err != nil || cnt != 2 {
		t.Fatalf("CountGoldenEvalTasks = %d, %v; want 2", cnt, err)
	}
	list, err := st.ListGoldenEvalTasks(ctx, 10)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListGoldenEvalTasks = %d, %v", len(list), err)
	}
	if list[0].TaskID != "pr_merge:acme/app#2" || list[1].TaskID != "pr_merge:acme/app#1" {
		t.Fatalf("unexpected sub-second sort order: %+v", list)
	}
	if strings.Contains(list[1].Instruction, "bob@example.com") {
		t.Fatalf("expected email redacted in stored golden eval task, got %q", list[1].Instruction)
	}

	if _, err := st.RecordTrajectory(ctx, Trajectory{
		ActorID:    10001,
		AgentRole:  "scout",
		EventType:  "research_pass",
		BeforeText: "query",
		AfterText:  "result",
		Decision:   "ok",
	}); err != nil {
		t.Fatalf("RecordTrajectory: %v", err)
	}
	trs, err := st.ListRecentTrajectories(ctx, 5)
	if err != nil || len(trs) != 1 || trs[0].AgentRole != "scout" {
		t.Fatalf("expected agent_role=scout on trajectory, got %+v err=%v", trs, err)
	}
}
