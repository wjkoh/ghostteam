package calendar

import (
	"strings"
	"testing"
	"time"
)

func TestParseICSBuildReplyAndFeed(t *testing.T) {
	t.Parallel()

	sample := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"METHOD:REQUEST",
		"BEGIN:VEVENT",
		"UID:mtg-20261217-001@example.com",
		"SEQUENCE:2",
		"DTSTART;TZID=America/Los_Angeles:20261217T100000",
		"DTEND;TZID=America/Los_Angeles:20261217T103000",
		"SUMMARY:Settlement Rail Sync\\, Phase 2",
		"DESCRIPTION:Join via Google Meet at https://meet.google.com/abc-defg-hij",
		"  and bring wiring notes.",
		"ORGANIZER;CN=Alice Smith:mailto:alice@example.com",
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:desk@example.com",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:bob@example.com",
		"END:VEVENT",
		"END:VCALENDAR",
	}, "\r\n")

	ev, err := ParseICS(sample)
	if err != nil {
		t.Fatalf("ParseICS: %v", err)
	}
	if ev.UID != "mtg-20261217-001@example.com" || ev.Sequence != 2 || ev.Method != MethodRequest {
		t.Fatalf("unexpected header fields: %+v", ev)
	}
	if ev.Summary != "Settlement Rail Sync, Phase 2" {
		t.Fatalf("unexpected summary: %q", ev.Summary)
	}
	if ev.OrganizerEmail != "alice@example.com" {
		t.Fatalf("unexpected organizer: %q", ev.OrganizerEmail)
	}
	if ev.MeetingURL != "https://meet.google.com/abc-defg-hij" {
		t.Fatalf("unexpected meeting URL: %q", ev.MeetingURL)
	}
	if len(ev.Attendees) != 2 {
		t.Fatalf("expected 2 attendees, got %v", ev.Attendees)
	}
	if ev.StartUTC.UTC().Format("2006-01-02T15:04Z") != "2026-12-17T18:00Z" {
		t.Fatalf("unexpected UTC start time: %s", ev.StartUTC)
	}

	reply := BuildReplyICS(ev, "desk@example.com", PartStatAccepted, time.Date(2026, 12, 16, 23, 0, 0, 0, time.UTC))
	for _, want := range []string{
		"METHOD:REPLY\r\n",
		"UID:mtg-20261217-001@example.com\r\n",
		"SEQUENCE:2\r\n",
		"ORGANIZER:mailto:alice@example.com\r\n",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:desk@example.com\r\n",
	} {
		if !strings.Contains(reply, want) {
			t.Fatalf("reply ICS missing %q:\n%s", want, reply)
		}
	}

	feed := BuildFeedICS("Acme Agent Schedule", []Event{ev}, time.Date(2026, 12, 16, 23, 0, 0, 0, time.UTC))
	if !strings.Contains(feed, "METHOD:PUBLISH\r\n") || !strings.Contains(feed, "X-WR-CALNAME:Acme Agent Schedule\r\n") {
		t.Fatalf("unexpected feed ICS:\n%s", feed)
	}

	if _, err := ParseICS("not a calendar"); err == nil {
		t.Fatal("expected error for invalid ICS")
	}
}
