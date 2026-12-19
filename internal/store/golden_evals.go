package store

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// GoldenEvalTask represents a scrubbed, Harbor-compatible evaluation record captured from a
// verified GhostTeam workflow (such as a merged autonomous PR or a clean inbox workflow).
type GoldenEvalTask struct {
	TaskID            string    `json:"task_id"`
	Category          string    `json:"category"`
	Instruction       string    `json:"instruction"`
	ExpectedTools     []string  `json:"expected_tools"`
	ReferenceOutcome  string    `json:"reference_outcome"`
	BaselineModel     string    `json:"baseline_model"`
	BaselineLatencyMS int64     `json:"baseline_latency_ms"`
	PromptTokens      int       `json:"prompt_tokens,omitempty"`
	OutputTokens      int       `json:"output_tokens,omitempty"`
	PassOutcome       bool      `json:"pass_outcome"`
	SourceRef         string    `json:"source_ref,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
}

var (
	evalPrivateKeyRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]+PRIVATE KEY-----.*?-----END [A-Z0-9 ]+PRIVATE KEY-----`)
	evalEmailRe      = regexp.MustCompile(`(?i)\b[A-Z0-9._%+\-]+@[A-Z0-9.\-]+\.[A-Z]{2,}\b`)
	evalGHTokenRe    = regexp.MustCompile(`\b(?:github_pat_[A-Za-z0-9_]{20,}|gh[pousr]_[A-Za-z0-9]{20,})\b`)
	evalResendKeyRe  = regexp.MustCompile(`\bre_[A-Za-z0-9_]{16,}\b`)
	evalTGBotRe      = regexp.MustCompile(`(?:/bot)?[0-9]{5,}:[A-Za-z0-9_-]{16,}`)
	evalBearerRe     = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-~+/=]{12,}`)
	evalAPIKeyRe     = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_\-]{16,}|AIza[0-9A-Za-z_\-]{20,}|ya29\.[0-9A-Za-z_\-]{20,}|xox[baprs]-[0-9A-Za-z\-]{12,}|AKIA[0-9A-Z]{16})\b`)
	evalSecretKVRe   = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret|secret[_-]?key|password|passwd|private[_-]?key)\s*([:=])\s*["']?([^\s"',;]+)["']?`)
	evalPhoneRe      = regexp.MustCompile(`(?:\+\d{1,3}[\s.-]?)?(?:\(\d{3}\)|\b\d{3})[\s.-]\d{3}[\s.-]\d{4}\b`)
	evalHandleRe     = regexp.MustCompile(`(?:^|[\s(])@[A-Za-z][A-Za-z0-9_]{2,31}\b`)
	evalIPv4Re       = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
)

// ScrubEvalText strips emails, tokens, secrets, phone numbers, handles, IP addresses, and
// private key blocks fail-closed before persisting or exporting golden evaluation records.
func ScrubEvalText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = evalPrivateKeyRe.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	s = evalGHTokenRe.ReplaceAllString(s, "[REDACTED_TOKEN]")
	s = evalResendKeyRe.ReplaceAllString(s, "[REDACTED_TOKEN]")
	s = evalTGBotRe.ReplaceAllString(s, "[REDACTED_TOKEN]")
	s = evalBearerRe.ReplaceAllString(s, "Bearer [REDACTED_TOKEN]")
	s = evalAPIKeyRe.ReplaceAllString(s, "[REDACTED_TOKEN]")
	s = evalSecretKVRe.ReplaceAllString(s, "$1$2[REDACTED_SECRET]")
	s = evalEmailRe.ReplaceAllString(s, "[REDACTED_EMAIL]")
	s = evalPhoneRe.ReplaceAllString(s, "[REDACTED_PHONE]")
	s = evalIPv4Re.ReplaceAllString(s, "[REDACTED_IP]")
	s = evalHandleRe.ReplaceAllStringFunc(s, func(m string) string {
		if strings.HasPrefix(m, "@") {
			return "[REDACTED_HANDLE]"
		}
		return m[:1] + "[REDACTED_HANDLE]"
	})
	return strings.TrimSpace(s)
}

func scrubGoldenEvalTask(t GoldenEvalTask) GoldenEvalTask {
	t.TaskID = ScrubEvalText(t.TaskID)
	t.Category = ScrubEvalText(t.Category)
	if t.Category == "" {
		t.Category = "general"
	}
	t.Instruction = ScrubEvalText(t.Instruction)
	t.ReferenceOutcome = ScrubEvalText(t.ReferenceOutcome)
	t.BaselineModel = ScrubEvalText(t.BaselineModel)
	t.SourceRef = ScrubEvalText(t.SourceRef)
	if t.BaselineLatencyMS < 0 {
		t.BaselineLatencyMS = 0
	}
	if t.PromptTokens < 0 {
		t.PromptTokens = 0
	}
	if t.OutputTokens < 0 {
		t.OutputTokens = 0
	}
	cleanTools := make([]string, 0, len(t.ExpectedTools))
	seen := make(map[string]struct{}, len(t.ExpectedTools))
	for _, tool := range t.ExpectedTools {
		clean := ScrubEvalText(tool)
		if clean == "" {
			continue
		}
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		cleanTools = append(cleanTools, clean)
	}
	t.ExpectedTools = cleanTools
	return t
}

// SaveGoldenEvalTask persists a scrubbed golden evaluation record, upserting on task_id.
func (s *Store) SaveGoldenEvalTask(ctx context.Context, task GoldenEvalTask) (string, error) {
	task = scrubGoldenEvalTask(task)
	if task.TaskID == "" {
		task.TaskID = fmt.Sprintf("eval-%d", time.Now().UTC().UnixNano())
	}
	if task.CreatedAt.IsZero() {
		task.CreatedAt = time.Now().UTC()
	}
	toolsJSON, err := json.Marshal(task.ExpectedTools)
	if err != nil {
		return "", fmt.Errorf("marshal expected_tools: %w", err)
	}
	passInt := 0
	if task.PassOutcome {
		passInt = 1
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO golden_eval_tasks (
			task_id, category, instruction, expected_tools_json, reference_outcome,
			baseline_model, baseline_latency_ms, prompt_tokens, output_tokens,
			pass_outcome, source_ref, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(task_id) DO UPDATE SET
			category = excluded.category,
			instruction = excluded.instruction,
			expected_tools_json = excluded.expected_tools_json,
			reference_outcome = excluded.reference_outcome,
			baseline_model = excluded.baseline_model,
			baseline_latency_ms = excluded.baseline_latency_ms,
			prompt_tokens = excluded.prompt_tokens,
			output_tokens = excluded.output_tokens,
			pass_outcome = excluded.pass_outcome,
			source_ref = excluded.source_ref,
			created_at = excluded.created_at
	`, task.TaskID, task.Category, task.Instruction, string(toolsJSON), task.ReferenceOutcome,
		task.BaselineModel, task.BaselineLatencyMS, task.PromptTokens, task.OutputTokens,
		passInt, task.SourceRef, task.CreatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return "", fmt.Errorf("save golden eval task: %w", err)
	}
	return task.TaskID, nil
}

// ListGoldenEvalTasks returns scrubbed golden evaluation tasks ordered newest-first.
// When limit <= 0, all stored tasks are returned.
func (s *Store) ListGoldenEvalTasks(ctx context.Context, limit int) ([]GoldenEvalTask, error) {
	query := `
		SELECT task_id, category, instruction, expected_tools_json, reference_outcome,
		       baseline_model, baseline_latency_ms, prompt_tokens, output_tokens,
		       pass_outcome, source_ref, created_at
		FROM golden_eval_tasks
		ORDER BY created_at DESC, task_id ASC`
	var args []any
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list golden eval tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []GoldenEvalTask
	for rows.Next() {
		var (
			t         GoldenEvalTask
			toolsJSON string
			passInt   int
			createdAt string
		)
		if err := rows.Scan(
			&t.TaskID, &t.Category, &t.Instruction, &toolsJSON, &t.ReferenceOutcome,
			&t.BaselineModel, &t.BaselineLatencyMS, &t.PromptTokens, &t.OutputTokens,
			&passInt, &t.SourceRef, &createdAt,
		); err != nil {
			return nil, fmt.Errorf("scan golden eval task: %w", err)
		}
		_ = json.Unmarshal([]byte(toolsJSON), &t.ExpectedTools)
		t.PassOutcome = passInt != 0
		if ts, err := time.Parse(time.RFC3339Nano, createdAt); err == nil {
			t.CreatedAt = ts
		}
		out = append(out, scrubGoldenEvalTask(t))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate golden eval tasks: %w", err)
	}
	return out, nil
}

// CountGoldenEvalTasks returns the total number of stored golden evaluation tasks.
func (s *Store) CountGoldenEvalTasks(ctx context.Context) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM golden_eval_tasks`).Scan(&count); err != nil {
		return 0, fmt.Errorf("count golden eval tasks: %w", err)
	}
	return count, nil
}
