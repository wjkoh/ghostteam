package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wjkoh/ghostteam/internal/store"
)

// HarborEvalRecord is the standardized JSONL / Harbor-style task schema emitted by `ghostteam export-evals`.
type HarborEvalRecord struct {
	TaskID            string   `json:"task_id"`
	Category          string   `json:"category"`
	Instruction       string   `json:"instruction"`
	ExpectedTools     []string `json:"expected_tools"`
	ReferenceOutcome  string   `json:"reference_outcome"`
	BaselineModel     string   `json:"baseline_model"`
	BaselineLatencyMS int64    `json:"baseline_latency_ms"`
	PromptTokens      int      `json:"prompt_tokens,omitempty"`
	OutputTokens      int      `json:"output_tokens,omitempty"`
	PassOutcome       bool     `json:"pass_outcome"`
	CreatedAt         string   `json:"created_at,omitempty"`
}

// RunExportEvalsCLI exports scrubbed golden evaluation tasks from SQLite into a Harbor-compatible JSONL file.
func RunExportEvalsCLI(args []string) error {
	fs := flag.NewFlagSet("export-evals", flag.ContinueOnError)
	dbPath := fs.String("db", "./ghostteam.db", "SQLite database path")
	outPath := fs.String("out", "", "Output JSONL file path or directory")
	limit := fs.Int("limit", 100, "Maximum number of golden eval tasks to export (<= 0 for all)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	target := strings.TrimSpace(*outPath)
	if target == "" {
		return errors.New("--out is required")
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = st.Close() }()

	tasks, err := st.ListGoldenEvalTasks(context.Background(), *limit)
	if err != nil {
		return fmt.Errorf("list golden eval tasks: %w", err)
	}

	outFile, err := resolveExportOutputPath(target)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outFile), 0o755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}

	f, err := os.OpenFile(outFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open output file: %w", err)
	}
	defer func() { _ = f.Close() }()

	bw := bufio.NewWriter(f)
	for _, t := range tasks {
		tools := make([]string, 0, len(t.ExpectedTools))
		for _, tool := range t.ExpectedTools {
			if clean := store.ScrubEvalText(tool); clean != "" {
				tools = append(tools, clean)
			}
		}
		rec := HarborEvalRecord{
			TaskID:            store.ScrubEvalText(t.TaskID),
			Category:          store.ScrubEvalText(t.Category),
			Instruction:       store.ScrubEvalText(t.Instruction),
			ExpectedTools:     tools,
			ReferenceOutcome:  store.ScrubEvalText(t.ReferenceOutcome),
			BaselineModel:     store.ScrubEvalText(t.BaselineModel),
			BaselineLatencyMS: t.BaselineLatencyMS,
			PromptTokens:      t.PromptTokens,
			OutputTokens:      t.OutputTokens,
			PassOutcome:       t.PassOutcome,
		}
		if !t.CreatedAt.IsZero() {
			rec.CreatedAt = t.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
		}
		line, err := json.Marshal(rec)
		if err != nil {
			return fmt.Errorf("marshal eval record %q: %w", rec.TaskID, err)
		}
		if _, err := bw.Write(line); err != nil {
			return fmt.Errorf("write eval record: %w", err)
		}
		if err := bw.WriteByte('\n'); err != nil {
			return fmt.Errorf("write newline: %w", err)
		}
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("flush output: %w", err)
	}
	fmt.Printf("Exported %d golden eval tasks to %s\n", len(tasks), outFile)
	return nil
}

func resolveExportOutputPath(target string) (string, error) {
	info, err := os.Stat(target)
	if err == nil && info.IsDir() {
		return filepath.Join(target, "golden_evals.jsonl"), nil
	}
	if strings.HasSuffix(target, string(os.PathSeparator)) || !strings.EqualFold(filepath.Ext(target), ".jsonl") {
		if err != nil && !os.IsNotExist(err) {
			return "", fmt.Errorf("stat output path: %w", err)
		}
		if strings.HasSuffix(target, string(os.PathSeparator)) || filepath.Ext(target) == "" {
			return filepath.Join(target, "golden_evals.jsonl"), nil
		}
	}
	return target, nil
}
