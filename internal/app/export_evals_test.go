package app

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/store"
)

func TestRunExportEvalsCLIFileAndDir(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "evals.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	ctx := context.Background()
	t0 := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	_, err = st.SaveGoldenEvalTask(ctx, store.GoldenEvalTask{
		TaskID:            "pr:acme/ghostteam:10",
		Category:          "autonomous_pr",
		Instruction:       "Harden webhook for alice@example.com with " + "ghp_" + "1234567890abcdefghij123456",
		ExpectedTools:     []string{"read_github_repo_file", "run_tests", "submit_pr"},
		ReferenceOutcome:  "merged: Harden webhook",
		BaselineModel:     "gemini-4-neon",
		BaselineLatencyMS: 920,
		PassOutcome:       true,
		CreatedAt:         t0,
	})
	if err != nil {
		t.Fatalf("SaveGoldenEvalTask 1: %v", err)
	}
	_, err = st.SaveGoldenEvalTask(ctx, store.GoldenEvalTask{
		TaskID:            "inbox:goal-22",
		Category:          "inbox_workflow",
		Instruction:       "Verify release notes and open upgrade issue",
		ExpectedTools:     []string{"check_official_models"},
		ReferenceOutcome:  "completed cleanly",
		BaselineModel:     "gemini-4-neon",
		BaselineLatencyMS: 410,
		PassOutcome:       true,
		CreatedAt:         t0.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("SaveGoldenEvalTask 2: %v", err)
	}
	_ = st.Close()

	// 1. Export directly to a .jsonl file with --limit 1.
	outFile := filepath.Join(dir, "out.jsonl")
	if err := RunExportEvalsCLI([]string{"--db", dbPath, "--out", outFile, "--limit", "1"}); err != nil {
		t.Fatalf("RunExportEvalsCLI file: %v", err)
	}
	records := readHarborJSONL(t, outFile)
	if len(records) != 1 {
		t.Fatalf("expected 1 record with --limit 1, got %d", len(records))
	}
	if records[0].TaskID != "inbox:goal-22" || records[0].BaselineModel != "gemini-4-neon" || records[0].BaselineLatencyMS != 410 {
		t.Fatalf("unexpected record[0]: %+v", records[0])
	}

	// 2. Export to a directory with all records (--limit 0).
	outDir := filepath.Join(dir, "harbor_export")
	if err := RunExportEvalsCLI([]string{"--db", dbPath, "--out", outDir, "--limit", "0"}); err != nil {
		t.Fatalf("RunExportEvalsCLI dir: %v", err)
	}
	dirRecords := readHarborJSONL(t, filepath.Join(outDir, "golden_evals.jsonl"))
	if len(dirRecords) != 2 {
		t.Fatalf("expected 2 records in dir export, got %d", len(dirRecords))
	}
	rawBytes, err := os.ReadFile(filepath.Join(outDir, "golden_evals.jsonl"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	raw := string(rawBytes)
	if strings.Contains(raw, "alice@example.com") || strings.Contains(raw, "ghp_") {
		t.Fatalf("expected zero PII/secrets in exported JSONL, got:\n%s", raw)
	}
}

func readHarborJSONL(t *testing.T, path string) []HarborEvalRecord {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()

	var out []HarborEvalRecord
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec HarborEvalRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal JSONL line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan %s: %v", path, err)
	}
	return out
}
