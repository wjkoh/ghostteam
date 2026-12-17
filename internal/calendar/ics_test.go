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
		"BEGIN:VALARM",
		"ACTION:DISPLAY",
		"DESCRIPTION:This is an event reminder",
		"SUMMARY:Alarm notification",
		"TRIGGER:-P0DT0H10M0S",
		"END:VALARM",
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

func TestExpandWeeklyRRuleWithTZIDAndExDate(t *testing.T) {
	t.Parallel()

	recurring := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"METHOD:REQUEST",
		"BEGIN:VEVENT",
		"UID:series-weekly-001@example.com",
		"DTSTART;TZID=America/Los_Angeles:20261201T103000",
		"DTEND;TZID=America/Los_Angeles:20261201T120000",
		"RRULE:FREQ=WEEKLY;BYDAY=MO,WE,TH",
		"EXDATE;TZID=America/Los_Angeles:20261221T103000",
		"SUMMARY:Team Sync",
		"DESCRIPTION:Meet https://meet.google.com/aaa-bbbb-ccc",
		"ORGANIZER:mailto:alice@example.com",
		"END:VEVENT",
		"END:VCALENDAR",
	}, "\r\n")

	ev, err := ParseICS(recurring)
	if err != nil {
		t.Fatalf("ParseICS recurring: %v", err)
	}
	if ev.RRule != "FREQ=WEEKLY;BYDAY=MO,WE,TH" || ev.TZID != "America/Los_Angeles" {
		t.Fatalf("unexpected rrule/tzid: %+v", ev)
	}

	// Window from Wed Dec 16 17:00 UTC to Thu Dec 24 23:59 UTC:
	// Expect Thu Dec 17 18:30Z, Wed Dec 23 18:30Z, Thu Dec 24 18:30Z (Mon Dec 21 excluded by EXDATE).
	from := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 24, 23, 59, 0, 0, time.UTC)
	occs := ev.ExpandOccurrences(from, to)
	if len(occs) != 3 {
		t.Fatalf("expected 3 occurrences (skipping Dec 21 EXDATE), got %d: %+v", len(occs), occs)
	}
	wantDates := []string{"2026-12-17T18:30Z", "2026-12-23T18:30Z", "2026-12-24T18:30Z"}
	for i, want := range wantDates {
		if got := occs[i].StartUTC.Format("2006-01-02T15:04Z"); got != want {
			t.Fatalf("occ[%d] got %s want %s", i, got, want)
		}
		if occs[i].InstanceKey() != "series-weekly-001@example.com#"+occs[i].RecurrenceID {
			t.Fatalf("unexpected InstanceKey: %q", occs[i].InstanceKey())
		}
	}
}

func FuzzParseICS(f *testing.F) {
	f.Add("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:u1\r\nDTSTART:20261218T180000Z\r\nSUMMARY:Sync\r\nEND:VEVENT\r\nEND:VCALENDAR")
	f.Add("invalid ics payload")
	f.Fuzz(func(t *testing.T, input string) {
		_, _ = ParseICS(input)
	})
}
