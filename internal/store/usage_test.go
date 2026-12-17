package store

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestPersistentLLMUsageLedgerAndSummary(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	today := time.Date(2026, 12, 17, 18, 0, 0, 0, time.UTC)
	yesterday := today.AddDate(0, 0, -1)
	oldDay := today.AddDate(0, 0, -10)

	// Record calls across today, yesterday, and >7d ago.
	if err := st.RecordLLMUsage(ctx, today, "generate", "gemini-4-neon", 100_000, 10_000, 5_000, true); err != nil {
		t.Fatalf("RecordLLMUsage 1: %v", err)
	}
	if err := st.RecordLLMUsage(ctx, today, "generate", "gemini-4-neon", 50_000, 5_000, 0, false); err != nil {
		t.Fatalf("RecordLLMUsage 2: %v", err)
	}
	if err := st.RecordLLMUsage(ctx, yesterday, "decide", "gemini-decision-2", 200_000, 0, 0, true); err != nil {
		t.Fatalf("RecordLLMUsage 3: %v", err)
	}
	if err := st.RecordLLMUsage(ctx, oldDay, "agent_turn", "gemini-4-neon", 1_000_000, 0, 0, true); err != nil {
		t.Fatalf("RecordLLMUsage old: %v", err)
	}

	sum, err := st.LLMUsageSummary(ctx, today, 7)
	if err != nil {
		t.Fatalf("LLMUsageSummary: %v", err)
	}
	if sum.TodayCalls != 2 || sum.Last7DaysCalls != 3 {
		t.Fatalf("unexpected call counts: today=%d 7d=%d", sum.TodayCalls, sum.Last7DaysCalls)
	}
	// Today: 150k prompt * $1.25/M = $0.1875; 20k out+think * $10/M = $0.20 -> $0.3875.
	if math.Abs(sum.TodayUSD-0.3875) > 0.0001 {
		t.Fatalf("unexpected TodayUSD: got %.6f want 0.3875", sum.TodayUSD)
	}
	// Yesterday: 200k prompt * $0.10/M = $0.02 -> 7d total = $0.4075 (10d ago excluded).
	if math.Abs(sum.Last7DaysUSD-0.4075) > 0.0001 {
		t.Fatalf("unexpected Last7DaysUSD: got %.6f want 0.4075", sum.Last7DaysUSD)
	}
	if len(sum.ByOp) != 2 || sum.ByOp[0].Op != "generate" || sum.ByOp[0].Errors != 1 {
		t.Fatalf("unexpected ByOp breakdown: %+v", sum.ByOp)
	}
}
