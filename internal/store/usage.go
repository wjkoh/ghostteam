package store

import (
	"context"
	"strings"
	"time"
)

// LLMUsageRow represents aggregated daily token usage and estimated USD spend for one operation and model.
type LLMUsageRow struct {
	DayUTC         string  `json:"day_utc"`
	Op             string  `json:"op"`
	Model          string  `json:"model"`
	Calls          int     `json:"calls"`
	Errors         int     `json:"errors"`
	PromptTokens   int64   `json:"prompt_tokens"`
	OutputTokens   int64   `json:"output_tokens"`
	ThoughtsTokens int64   `json:"thoughts_tokens"`
	EstimatedUSD   float64 `json:"estimated_usd"`
}

// LLMUsageSummary aggregates persistent token and USD spend metrics across restarts.
type LLMUsageSummary struct {
	TodayUSD        float64       `json:"today_usd"`
	Last7DaysUSD    float64       `json:"last_7_days_usd"`
	TodayCalls      int           `json:"today_calls"`
	Last7DaysCalls  int           `json:"last_7_days_calls"`
	TodayTokens     int64         `json:"today_tokens"`
	Last7DaysTokens int64         `json:"last_7_days_tokens"`
	ByOp            []LLMUsageRow `json:"by_op"`
}

// EstimateLLMUSD computes a conservative Vertex AI USD cost estimate from prompt, candidate, and thinking tokens.
func EstimateLLMUSD(model string, promptTokens, outputTokens, thoughtsTokens int) float64 {
	inTok := float64(maxInt(0, promptTokens))
	outTok := float64(maxInt(0, outputTokens) + maxInt(0, thoughtsTokens))
	low := strings.ToLower(strings.TrimSpace(model))
	var inPerM, outPerM float64
	switch {
	case strings.Contains(low, "decision") || strings.Contains(low, "flash-lite"):
		inPerM, outPerM = 0.10, 0.40
	case strings.Contains(low, "flash"):
		inPerM, outPerM = 0.30, 2.50
	default:
		// Frontier reasoning models (e.g. gemini-4-neon / pro).
		inPerM, outPerM = 1.25, 10.00
	}
	return (inTok/1_000_000.0)*inPerM + (outTok/1_000_000.0)*outPerM
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// RecordLLMUsage atomically increments the persistent daily token and USD spend ledger in SQLite.
func (s *Store) RecordLLMUsage(ctx context.Context, now time.Time, op, model string, promptTokens, outputTokens, thoughtsTokens int, ok bool) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	dayUTC := now.UTC().Format("2006-01-02")
	op = strings.TrimSpace(op)
	if op == "" {
		op = "unknown"
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model = "unknown"
	}
	errInc := 0
	if !ok {
		errInc = 1
	}
	estUSD := EstimateLLMUSD(model, promptTokens, outputTokens, thoughtsTokens)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO llm_usage_daily (
			day_utc, op, model, calls, errors, prompt_tokens, output_tokens, thoughts_tokens, estimated_usd, updated_at
		) VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(day_utc, op, model) DO UPDATE SET
			calls = calls + 1,
			errors = errors + excluded.errors,
			prompt_tokens = prompt_tokens + excluded.prompt_tokens,
			output_tokens = output_tokens + excluded.output_tokens,
			thoughts_tokens = thoughts_tokens + excluded.thoughts_tokens,
			estimated_usd = estimated_usd + excluded.estimated_usd,
			updated_at = excluded.updated_at`,
		dayUTC, op, model, errInc, maxInt(0, promptTokens), maxInt(0, outputTokens), maxInt(0, thoughtsTokens), estUSD, now.UTC().Format(time.RFC3339),
	)
	return err
}

// LLMUsageSummary returns today's and rolling multi-day persistent LLM spend and per-operation breakdowns.
func (s *Store) LLMUsageSummary(ctx context.Context, now time.Time, days int) (LLMUsageSummary, error) {
	var out LLMUsageSummary
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if days <= 0 {
		days = 7
	}
	today := now.UTC().Format("2006-01-02")
	since := now.UTC().AddDate(0, 0, -(days - 1)).Format("2006-01-02")

	// Totals across today and rolling window.
	rows, err := s.db.QueryContext(ctx, `
		SELECT day_utc, calls, prompt_tokens + output_tokens + thoughts_tokens, estimated_usd
		FROM llm_usage_daily
		WHERE day_utc >= ?`, since)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var day string
		var calls int
		var tokens int64
		var usd float64
		if err := rows.Scan(&day, &calls, &tokens, &usd); err != nil {
			return out, err
		}
		out.Last7DaysCalls += calls
		out.Last7DaysTokens += tokens
		out.Last7DaysUSD += usd
		if day == today {
			out.TodayCalls += calls
			out.TodayTokens += tokens
			out.TodayUSD += usd
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	// Grouped breakdown by (op, model) over the rolling window ordered by estimated USD descending.
	gRows, err := s.db.QueryContext(ctx, `
		SELECT op, model, SUM(calls), SUM(errors), SUM(prompt_tokens), SUM(output_tokens), SUM(thoughts_tokens), SUM(estimated_usd)
		FROM llm_usage_daily
		WHERE day_utc >= ?
		GROUP BY op, model
		ORDER BY SUM(estimated_usd) DESC, SUM(calls) DESC
		LIMIT 12`, since)
	if err != nil {
		return out, err
	}
	defer func() { _ = gRows.Close() }()
	for gRows.Next() {
		var r LLMUsageRow
		if err := gRows.Scan(&r.Op, &r.Model, &r.Calls, &r.Errors, &r.PromptTokens, &r.OutputTokens, &r.ThoughtsTokens, &r.EstimatedUSD); err != nil {
			return out, err
		}
		out.ByOp = append(out.ByOp, r)
	}
	return out, gRows.Err()
}

// GetDailyLLMOpSpendUSD returns total estimated USD spend for one operation on a given UTC day (YYYY-MM-DD).
func (s *Store) GetDailyLLMOpSpendUSD(ctx context.Context, dayUTC, op string) (float64, error) {
	dayUTC = strings.TrimSpace(dayUTC)
	op = strings.TrimSpace(op)
	if dayUTC == "" || op == "" {
		return 0, nil
	}
	var total float64
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(estimated_usd), 0)
		FROM llm_usage_daily
		WHERE day_utc = ? AND op = ?`,
		dayUTC, op,
	).Scan(&total)
	if err != nil {
		return 0, err
	}
	return total, nil
}
