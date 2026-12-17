package telemetry

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestCollectorRingBufferRedactionAndCounters(t *testing.T) {
	col := NewCollector()
	var buf bytes.Buffer
	base := slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})
	logger := slog.New(col.WrapHandler(base))

	logger.Info("startup", "api_key", "super-secret-value", "team_id", "acme")
	logger.Warn("vertex retry", "status", 503, "bearer_token", "tok_123", "err", errors.New("permission denied on job; Get https://api.telegram.org/bot123456789:AAFakeSecretBotTokenXYZ/getUpdates failed"))
	col.RecordHTTP(200)
	col.RecordHTTP(401)
	col.RecordHTTP(404)
	col.RecordHTTP(500)
	col.RecordLLMCall(LLMCallTrace{
		Op:               "generate",
		Model:            "gemini-4-neon",
		ThinkingLevel:    "HIGH",
		DurationMS:       1420,
		PromptTokens:     5000,
		CandidatesTokens: 800,
		ThoughtsTokens:   1200,
		OK:               true,
	})
	col.RecordLLMCall(LLMCallTrace{Op: "decide", Model: "gemini-decision-2", DurationMS: 320, OK: false, Error: "status 429"})
	col.RecordToolCall(ToolCallTrace{Tool: "search_book", DurationMS: 95, OK: true})
	col.RecordToolCall(ToolCallTrace{Tool: "search_web_brightdata", DurationMS: 410, OK: false, Error: "budget cap"})
	col.RecordSupervisorTick("goals_worked=2 compiled_patches=1")
	col.SetPprofAddr("127.0.0.1:6060")
	col.RecordEvent("telegram_update", true)
	col.RecordEvent("telegram_send", true)
	col.RecordEvent("telegram_send", false)
	col.RecordEvent("book_read", true)
	col.RecordEvent("book_write", true)
	col.RecordEvent("cloudrun_dispatch", true)
	col.RecordEvent("cloudrun_completed", true)
	col.RecordEvent("sqlite_backup", true)
	col.RecordEvent("roster_refresh", true)
	col.RecordEvent("group_digest", true)
	col.RecordEvent("self_improve_run", true)
	col.RecordEvent("self_improve_idle_skip", true)

	snap := col.Snapshot()
	if snap.PprofAddr != "127.0.0.1:6060" || snap.NumCPU <= 0 {
		t.Fatalf("unexpected pprof/cpu fields: %+v", snap)
	}
	if snap.PerToolStats["search_web_brightdata"].Errors != 1 || snap.PerToolStats["search_book"].AvgMS != 95 {
		t.Fatalf("unexpected per_tool_stats: %+v", snap.PerToolStats)
	}
	if snap.PerModelStats["gemini-4-neon"].PromptTokens != 5000 || snap.PerModelStats["gemini-decision-2"].Errors != 1 {
		t.Fatalf("unexpected per_model_stats: %+v", snap.PerModelStats)
	}
	if snap.Counters.TelegramUpdates != 1 || snap.Counters.TelegramSent != 1 || snap.Counters.TelegramErrors != 1 ||
		snap.Counters.BookReads != 1 || snap.Counters.BookWrites != 1 || snap.Counters.SQLiteBackups != 1 ||
		snap.Counters.RosterRefreshes != 1 || snap.Counters.GroupDigests != 1 || snap.Counters.SelfImproveIdleSkips != 1 {
		t.Fatalf("unexpected subsystem counters: %+v", snap.Counters)
	}
	if snap.Counters.HTTPRequests != 4 || snap.Counters.HTTPErrors != 1 {
		t.Fatalf("unexpected HTTP counters (401/404 should not count as 5xx server errors): %+v", snap.Counters)
	}
	if snap.Counters.LLMCalls != 2 || snap.Counters.LLMErrors != 1 || snap.Counters.PromptTokens != 5000 || snap.Counters.ThoughtsTokens != 1200 {
		t.Fatalf("unexpected LLM counters: %+v", snap.Counters)
	}
	if snap.Counters.ToolCalls != 2 || snap.Counters.ToolErrors != 1 {
		t.Fatalf("unexpected Tool counters: %+v", snap.Counters)
	}
	if snap.Counters.SupervisorTicks != 1 || !strings.Contains(snap.Counters.LastSupervisorMsg, "goals_worked=2") {
		t.Fatalf("unexpected supervisor counters: %+v", snap.Counters)
	}
	if len(snap.RecentErrors) != 1 || snap.RecentErrors[0].Attrs["bearer_token"] != "[REDACTED]" {
		t.Fatalf("expected redacted recent error, got %+v", snap.RecentErrors)
	}
	// Regression: Go error values must serialize as readable error text in /api/telemetry JSON, never {}.
	rawJSON, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("json.Marshal(snap): %v", err)
	}
	if !strings.Contains(string(rawJSON), "permission denied on job") || strings.Contains(string(rawJSON), `"err":{}`) {
		t.Fatalf("expected error string serialized cleanly in telemetry JSON, got %s", string(rawJSON))
	}
	if strings.Contains(string(rawJSON), "AAFakeSecretBotTokenXYZ") || !strings.Contains(string(rawJSON), "/bot[REDACTED]/") {
		t.Fatalf("expected Telegram bot URL token redacted in telemetry JSON, got %s", string(rawJSON))
	}
	if len(snap.RecentLogs) != 2 || snap.RecentLogs[1].Attrs["api_key"] != "[REDACTED]" {
		t.Fatalf("expected redacted api_key in logs, got %+v", snap.RecentLogs)
	}
	if snap.Goroutines <= 0 || snap.GoVersion == "" {
		t.Fatalf("expected runtime stats populated, got %+v", snap)
	}
}
