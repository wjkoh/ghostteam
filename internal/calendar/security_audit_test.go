package calendar

import (
	"testing"
	"time"
)

func TestSecurityAuditRRuleDoSCap(t *testing.T) {
	ev := Event{
		UID:      "ancient-series",
		Summary:  "Ancient Daily Meeting",
		StartUTC: time.Date(1, 1, 1, 9, 0, 0, 0, time.UTC),
		EndUTC:   time.Date(1, 1, 1, 10, 0, 0, 0, time.UTC),
		RRule:    "FREQ=DAILY;INTERVAL=1",
	}
	start := time.Now()
	got := ev.ExpandOccurrences(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC))
	elapsed := time.Since(start)
	if len(got) != 0 {
		t.Fatalf("expected 0 occurrences beyond 5-year cap, got %d", len(got))
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("ExpandWindow took too long (%v), iteration cap may be broken", elapsed)
	}
}
