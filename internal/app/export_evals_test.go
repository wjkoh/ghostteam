package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/store"
)

func TestExportGoldenEvalsJSONLAndDirectory(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ghostteam.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.UpsertGoldenEvalTask(ctx, store.GoldenEvalTask{
		TaskID:            "pr_merge:acme/demo#42",
		Category:          "pr_merge",
		Instruction:       `Ship feature for alice@example.com without leaking {"api_key":"topsecret999"}`,
		ExpectedTools:     []string{"read_github_repo_file", "dispatch_sandbox_agent"},
		ReferenceOutcome:  "Merged after 3-persona approval",
		BaselineModel:     "gemini-4-neon",
		BaselineLatencyMS: 1450,
		Outcome:           "pass",
		CreatedAt:         time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("UpsertGoldenEvalTask: %v", err)
	}

	// 1. Export to .jsonl file
	jsonlPath := filepath.Join(tmp, "out", "harbor.jsonl")
	n, target, err := ExportGoldenEvals(ctx, st, jsonlPath, 50)
	if err != nil || n != 1 || target != jsonlPath {
		t.Fatalf("ExportGoldenEvals file: n=%d target=%q err=%v", n, target, err)
	}
	raw, err := os.ReadFile(jsonlPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 JSONL line, got %d", len(lines))
	}
	if strings.Contains(lines[0], "alice@example.com") || strings.Contains(lines[0], "topsecret999") {
		t.Fatalf("leaked PII/secret in JSONL export: %s", lines[0])
	}
	var rec HarborEvalRecord
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("Unmarshal HarborEvalRecord: %v", err)
	}
	if rec.TaskID != "pr_merge:acme/demo#42" || rec.BaselineModel != "gemini-4-neon" || len(rec.ExpectedTools) != 2 {
		t.Fatalf("unexpected HarborEvalRecord: %+v", rec)
	}

	// 2. Export to directory (tasks.jsonl + manifest.json)
	dirOut := filepath.Join(tmp, "harbor-bundle")
	n2, _, err := ExportGoldenEvals(ctx, st, dirOut, 50)
	if err != nil || n2 != 1 {
		t.Fatalf("ExportGoldenEvals dir: n=%d err=%v", n2, err)
	}
	if _, err := os.Stat(filepath.Join(dirOut, "tasks.jsonl")); err != nil {
		t.Fatalf("missing tasks.jsonl in bundle dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirOut, "manifest.json")); err != nil {
		t.Fatalf("missing manifest.json in bundle dir: %v", err)
	}
}
