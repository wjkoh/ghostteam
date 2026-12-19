package store

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Fixed-width UTC nanosecond timestamp guarantees lexicographical SQLite ORDER BY created_at DESC
// matches chronological order even for multiple records written within the same second.
const goldenEvalTimeLayout = "2006-01-02T15:04:05.000000000Z"

// GoldenEvalTask captures a scrubbed, verified workflow benchmark task exportable to Harbor JSONL.
type GoldenEvalTask struct {
	TaskID            string    `json:"task_id"`
	Category          string    `json:"category"`
	Instruction       string    `json:"instruction"`
	ExpectedTools     []string  `json:"expected_tools"`
	ReferenceOutcome  string    `json:"reference_outcome"`
	BaselineModel     string    `json:"baseline_model"`
	BaselineLatencyMS int64     `json:"baseline_latency_ms"`
	BaselineTokens    int       `json:"baseline_tokens,omitempty"`
	Outcome           string    `json:"outcome"`
	CreatedAt         time.Time `json:"created_at"`
}

var (
	// Matches both closed PEM private key blocks and truncated/unclosed PEM blocks to end of text.
	evalPrivateKeyRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?:.*?-----END [A-Z0-9 ]*PRIVATE KEY-----|.*)`)
	evalURLCredRe    = regexp.MustCompile(`(https?://)([^/\s:@]+):([^/\s@]+)@`)
	evalBearerRe     = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._\-+/=]{8,}`)
	evalTokenPrefRe  = regexp.MustCompile(`\b(?:ghp|github_pat|whsec|re|sk|xoxb|xoxp|xoxa)_[A-Za-z0-9_+\-/=]{10,}\b|\bAIza[0-9A-Za-z_\-]{25,}\b|\bsk-[A-Za-z0-9_\-]{16,}\b`)
	evalSecretKVRe   = regexp.MustCompile(`(?i)("?(?:api[_-]?key|secret|token|password|passphrase|private[_-]?key|access[_-]?token|client[_-]?secret|signing[_-]?secret|authorization)"?\s*[:=]\s*)("[^"\n]*"|'[^'\n]*'|[^\s,"'{}]+)`)
	evalEmailRe      = regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`)
	evalHex64Re      = regexp.MustCompile(`\b0x[0-9a-fA-F]{64}\b`)
	evalTelegramIDRe = regexp.MustCompile(`(?i)\b(telegram[_-]?id|chat[_-]?id|user[_-]?id)\s*[:=]\s*-?\d{6,}\b`)
)

// ScrubEvalText strips private keys (including unclosed PEM blocks), URL credentials, Bearer/API tokens,
// quoted or unquoted secret key-value pairs, emails, 64-hex keys, and Telegram numeric IDs fail-closed.
// Callers MUST invoke ScrubEvalText BEFORE any length truncation so PEM footers or secret values are never split.
func ScrubEvalText(raw string) string {
	s := raw
	if strings.TrimSpace(s) == "" {
		return ""
	}
	s = evalPrivateKeyRe.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	s = evalURLCredRe.ReplaceAllString(s, "${1}[REDACTED_CRED]@")
	s = evalBearerRe.ReplaceAllString(s, "$1 [REDACTED_TOKEN]")
	s = evalTokenPrefRe.ReplaceAllString(s, "[REDACTED_TOKEN]")
	s = evalSecretKVRe.ReplaceAllString(s, `${1}"[REDACTED_SECRET]"`)
	s = evalEmailRe.ReplaceAllString(s, "[REDACTED_EMAIL]")
	s = evalHex64Re.ReplaceAllString(s, "0x[REDACTED_HEX64]")
	s = evalTelegramIDRe.ReplaceAllString(s, "$1=[REDACTED_ID]")
	return strings.TrimSpace(s)
}

func scrubEvalTools(tools []string) []string {
	if len(tools) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(tools))
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		clean := strings.TrimSpace(ScrubEvalText(t))
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

// UpsertGoldenEvalTask scrubs and persists a verified golden evaluation task idempotently by task_id.
func (s *Store) UpsertGoldenEvalTask(ctx context.Context, task GoldenEvalTask) error {
	taskID := strings.TrimSpace(ScrubEvalText(task.TaskID))
	if taskID == "" {
		return fmt.Errorf("golden eval task_id is required")
	}
	category := strings.TrimSpace(task.Category)
	if category == "" {
		category = "workflow"
	}
	outcome := strings.TrimSpace(task.Outcome)
	if outcome == "" {
		outcome = "pass"
	}
	if task.CreatedAt.IsZero() {
		task.CreatedAt = time.Now().UTC()
	}
	tools := scrubEvalTools(task.ExpectedTools)
	toolsJSON, err := json.Marshal(tools)
	if err != nil {
		return fmt.Errorf("marshal expected_tools: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO golden_eval_tasks(
			task_id, category, instruction, expected_tools_json, reference_outcome,
			baseline_model, baseline_latency_ms, baseline_tokens, outcome, created_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(task_id) DO UPDATE SET
			category=excluded.category,
			instruction=excluded.instruction,
			expected_tools_json=excluded.expected_tools_json,
			reference_outcome=excluded.reference_outcome,
			baseline_model=excluded.baseline_model,
			baseline_latency_ms=excluded.baseline_latency_ms,
			baseline_tokens=excluded.baseline_tokens,
			outcome=excluded.outcome,
			created_at=excluded.created_at
	`,
		taskID,
		category,
		ScrubEvalText(task.Instruction),
		string(toolsJSON),
		ScrubEvalText(task.ReferenceOutcome),
		strings.TrimSpace(task.BaselineModel),
		task.BaselineLatencyMS,
		task.BaselineTokens,
		outcome,
		task.CreatedAt.UTC().Format(goldenEvalTimeLayout),
	)
	return err
}

// ListGoldenEvalTasks returns verified golden evaluation tasks ordered newest-first.
func (s *Store) ListGoldenEvalTasks(ctx context.Context, limit int) ([]GoldenEvalTask, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT task_id, category, instruction, expected_tools_json, reference_outcome,
		       baseline_model, baseline_latency_ms, baseline_tokens, outcome, created_at
		FROM golden_eval_tasks
		ORDER BY created_at DESC, rowid DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]GoldenEvalTask, 0)
	for rows.Next() {
		var t GoldenEvalTask
		var toolsRaw, createdRaw string
		if err := rows.Scan(
			&t.TaskID, &t.Category, &t.Instruction, &toolsRaw, &t.ReferenceOutcome,
			&t.BaselineModel, &t.BaselineLatencyMS, &t.BaselineTokens, &t.Outcome, &createdRaw,
		); err != nil {
			return nil, err
		}
		if strings.TrimSpace(toolsRaw) != "" {
			_ = json.Unmarshal([]byte(toolsRaw), &t.ExpectedTools)
		}
		if t.ExpectedTools == nil {
			t.ExpectedTools = []string{}
		}
		if parsed, pErr := time.Parse(goldenEvalTimeLayout, createdRaw); pErr == nil {
			t.CreatedAt = parsed
		} else if parsed, pErr := time.Parse(time.RFC3339Nano, createdRaw); pErr == nil {
			t.CreatedAt = parsed
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CountGoldenEvalTasks returns the total number of stored verified golden evaluation tasks.
func (s *Store) CountGoldenEvalTasks(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM golden_eval_tasks`).Scan(&n)
	return n, err
}
