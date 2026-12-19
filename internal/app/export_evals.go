package app

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/store"
)

// HarborEvalRecord is the standardized JSONL schema emitted by `ghostteam export-evals`.
type HarborEvalRecord struct {
	TaskID            string   `json:"task_id"`
	Category          string   `json:"category"`
	Instruction       string   `json:"instruction"`
	ExpectedTools     []string `json:"expected_tools"`
	ReferenceOutcome  string   `json:"reference_outcome"`
	BaselineModel     string   `json:"baseline_model"`
	BaselineLatencyMS int64    `json:"baseline_latency_ms"`
	BaselineTokens    int      `json:"baseline_tokens,omitempty"`
	Outcome           string   `json:"outcome"`
	CreatedAt         string   `json:"created_at"`
}

// RunExportEvalsCLI implements `ghostteam export-evals --db <path> --out <file.jsonl|dir|-> --limit <N>`.
func RunExportEvalsCLI(args []string) error {
	fs := flag.NewFlagSet("export-evals", flag.ContinueOnError)
	dbPath := fs.String("db", "/var/lib/ghostteam/ghostteam.db", "Path to GhostTeam SQLite database")
	outPath := fs.String("out", "-", "Output .jsonl file path, output directory, or '-' for stdout")
	limit := fs.Int("limit", 200, "Maximum golden eval tasks to export")
	if err := fs.Parse(args); err != nil {
		return err
	}

	st, err := store.Open(strings.TrimSpace(*dbPath))
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer func() { _ = st.Close() }()

	count, target, err := ExportGoldenEvals(context.Background(), st, strings.TrimSpace(*outPath), *limit)
	if err != nil {
		return err
	}
	if target != "-" {
		fmt.Printf("exported %d golden eval tasks to %s\n", count, target)
	}
	return nil
}

// ExportGoldenEvals writes verified, re-scrubbed Harbor JSONL records to stdout ("-"), a .jsonl file,
// or a directory (creating tasks.jsonl and manifest.json).
func ExportGoldenEvals(ctx context.Context, st *store.Store, outPath string, limit int) (int, string, error) {
	tasks, err := st.ListGoldenEvalTasks(ctx, limit)
	if err != nil {
		return 0, "", fmt.Errorf("list golden eval tasks: %w", err)
	}

	records := make([]HarborEvalRecord, 0, len(tasks))
	for _, t := range tasks {
		tools := t.ExpectedTools
		if tools == nil {
			tools = []string{}
		}
		records = append(records, HarborEvalRecord{
			TaskID:            store.ScrubEvalText(t.TaskID),
			Category:          strings.TrimSpace(t.Category),
			Instruction:       store.ScrubEvalText(t.Instruction),
			ExpectedTools:     tools,
			ReferenceOutcome:  store.ScrubEvalText(t.ReferenceOutcome),
			BaselineModel:     strings.TrimSpace(t.BaselineModel),
			BaselineLatencyMS: t.BaselineLatencyMS,
			BaselineTokens:    t.BaselineTokens,
			Outcome:           strings.TrimSpace(t.Outcome),
			CreatedAt:         t.CreatedAt.UTC().Format(time.RFC3339),
		})
	}

	if outPath == "" || outPath == "-" {
		if err := writeHarborJSONL(os.Stdout, records); err != nil {
			return 0, "-", err
		}
		return len(records), "-", nil
	}

	if strings.HasSuffix(strings.ToLower(outPath), ".jsonl") {
		if dir := filepath.Dir(outPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return 0, outPath, err
			}
		}
		if err := writeHarborJSONLFile(outPath, records); err != nil {
			return 0, outPath, err
		}
		return len(records), outPath, nil
	}

	if err := os.MkdirAll(outPath, 0o755); err != nil {
		return 0, outPath, err
	}
	jsonlPath := filepath.Join(outPath, "tasks.jsonl")
	if err := writeHarborJSONLFile(jsonlPath, records); err != nil {
		return 0, jsonlPath, err
	}
	manifest := map[string]any{
		"schema":         "harbor-eval-v1",
		"exported_at":    time.Now().UTC().Format(time.RFC3339),
		"task_count":     len(records),
		"tasks_filename": "tasks.jsonl",
	}
	manifestRaw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return 0, outPath, err
	}
	if err := os.WriteFile(filepath.Join(outPath, "manifest.json"), append(manifestRaw, '\n'), 0o644); err != nil {
		return 0, outPath, err
	}
	return len(records), outPath, nil
}

func writeHarborJSONLFile(path string, records []HarborEvalRecord) (retErr error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && retErr == nil {
			retErr = closeErr
		}
	}()
	return writeHarborJSONL(f, records)
}

func writeHarborJSONL(w io.Writer, records []HarborEvalRecord) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, r := range records {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	return nil
}
