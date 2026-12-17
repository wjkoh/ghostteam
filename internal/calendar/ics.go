package calendar

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	MethodRequest = "REQUEST"
	MethodReply   = "REPLY"
	MethodCancel  = "CANCEL"

	PartStatAccepted  = "ACCEPTED"
	PartStatTentative = "TENTATIVE"
	PartStatDeclined  = "DECLINED"
)

var (
	ErrInvalidICS = errors.New("calendar: invalid or incomplete iCalendar payload")
	meetURLRE     = regexp.MustCompile(`https://meet\.google\.com/[a-zA-Z0-9-]+`)
	zoomURLRE     = regexp.MustCompile(`https://[a-zA-Z0-9.-]*zoom\.us/j/[0-9]+(?:\?[^\s<>"]*)?`)
	teamsURLRE    = regexp.MustCompile(`https://teams\.(?:microsoft|live)\.com/[^\s<>"]+`)
)

// Event represents a normalized VEVENT parsed from an iMIP .ics calendar payload.
type Event struct {
	UID            string            `json:"uid"`
	RecurrenceID   string            `json:"recurrence_id,omitempty"`
	RRule          string            `json:"rrule,omitempty"`
	TZID           string            `json:"tzid,omitempty"`
	ExDates        []time.Time       `json:"exdates,omitempty"`
	Sequence       int               `json:"sequence"`
	Method         string            `json:"method"`
	Summary        string            `json:"summary"`
	Description    string            `json:"description,omitempty"`
	Location       string            `json:"location,omitempty"`
	MeetingURL     string            `json:"meeting_url,omitempty"`
	OrganizerEmail string            `json:"organizer_email"`
	Attendees      []string          `json:"attendees,omitempty"`
	AttendeeRoles  map[string]string `json:"attendee_roles,omitempty"`
	StartUTC       time.Time         `json:"start_utc"`
	EndUTC         time.Time         `json:"end_utc"`
	RawICS         string            `json:"raw_ics,omitempty"`
}

// InstanceKey uniquely identifies a single event or a specific recurring-series exception.
func (e Event) InstanceKey() string {
	if strings.TrimSpace(e.RecurrenceID) != "" {
		return strings.TrimSpace(e.UID) + "#" + strings.TrimSpace(e.RecurrenceID)
	}
	return strings.TrimSpace(e.UID)
}

// IsOptionalAttendee reports whether email is listed with ROLE=OPT-PARTICIPANT on this VEVENT.
func (e Event) IsOptionalAttendee(email string) bool {
	norm := strings.ToLower(strings.TrimSpace(email))
	if norm == "" || len(e.AttendeeRoles) == 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(e.AttendeeRoles[norm]), "OPT-PARTICIPANT")
}

// ParseICS extracts the primary VEVENT and calendar METHOD from an RFC 5545 / RFC 6047 .ics string.
func ParseICS(raw string) (Event, error) {
	lines := unfoldICS(raw)
	if len(lines) == 0 {
		return Event{}, ErrInvalidICS
	}

	var ev Event
	ev.RawICS = raw
	ev.Method = MethodRequest
	inEvent := false
	inAlarm := false
	seenCal := false
	seenEvent := false
	seenAtt := make(map[string]struct{})

	for _, line := range lines {
		upper := strings.ToUpper(line)
		switch upper {
		case "BEGIN:VCALENDAR":
			seenCal = true
			continue
		case "BEGIN:VEVENT":
			inEvent = true
			seenEvent = true
			continue
		case "END:VEVENT":
			inEvent = false
			continue
		case "BEGIN:VALARM":
			inAlarm = true
			continue
		case "END:VALARM":
			inAlarm = false
			continue
		}
		if inAlarm {
			continue
		}

		name, params, val, ok := splitProperty(line)
		if !ok {
			continue
		}

		if !inEvent {
			if name == "METHOD" && val != "" {
				ev.Method = strings.ToUpper(strings.TrimSpace(val))
			}
			continue
		}

		switch name {
		case "UID":
			ev.UID = strings.TrimSpace(val)
		case "RECURRENCE-ID":
			if t, err := parseICSTime(val, params["TZID"]); err == nil {
				ev.RecurrenceID = t.UTC().Format("20060102T150405Z")
			} else {
				ev.RecurrenceID = strings.TrimSpace(val)
			}
		case "RRULE":
			ev.RRule = strings.TrimSpace(val)
		case "EXDATE":
			for _, part := range strings.Split(val, ",") {
				if t, err := parseICSTime(part, params["TZID"]); err == nil {
					ev.ExDates = append(ev.ExDates, t.UTC())
				}
			}
		case "SEQUENCE":
			if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n >= 0 {
				ev.Sequence = n
			}
		case "SUMMARY":
			ev.Summary = unescapeICS(val)
		case "DESCRIPTION":
			ev.Description = unescapeICS(val)
		case "LOCATION":
			ev.Location = unescapeICS(val)
		case "ORGANIZER":
			ev.OrganizerEmail = extractMailto(val)
		case "ATTENDEE":
			if addr := extractMailto(val); addr != "" {
				if _, dup := seenAtt[addr]; !dup {
					seenAtt[addr] = struct{}{}
					ev.Attendees = append(ev.Attendees, addr)
				}
				if role := strings.ToUpper(strings.TrimSpace(params["ROLE"])); role != "" {
					if ev.AttendeeRoles == nil {
						ev.AttendeeRoles = make(map[string]string)
					}
					ev.AttendeeRoles[addr] = role
				}
			}
		case "DTSTART":
			if params["TZID"] != "" {
				ev.TZID = params["TZID"]
			}
			if t, err := parseICSTime(val, params["TZID"]); err == nil {
				ev.StartUTC = t
			}
		case "DTEND":
			if t, err := parseICSTime(val, params["TZID"]); err == nil {
				ev.EndUTC = t
			}
		case "X-GOOGLE-CONFERENCE":
			if ev.MeetingURL == "" && strings.HasPrefix(strings.TrimSpace(val), "https://") {
				ev.MeetingURL = strings.TrimSpace(val)
			}
		}
	}

	if !seenCal || !seenEvent || ev.UID == "" {
		return Event{}, ErrInvalidICS
	}
	if ev.EndUTC.IsZero() && !ev.StartUTC.IsZero() {
		ev.EndUTC = ev.StartUTC.Add(30 * time.Minute)
	}
	if ev.MeetingURL == "" {
		ev.MeetingURL = extractMeetingURL(ev.Location + "\n" + ev.Description)
	}
	return ev, nil
}

// BuildReplyICS builds an RFC 6047 iMIP METHOD:REPLY .ics payload that updates the attendee's
// status (e.g. ACCEPTED, TENTATIVE, DECLINED) on Google Calendar and Microsoft Outlook.
func BuildReplyICS(ev Event, attendeeEmail, partstat string, now time.Time) string {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	partstat = strings.ToUpper(strings.TrimSpace(partstat))
	switch partstat {
	case PartStatAccepted, PartStatTentative, PartStatDeclined:
	default:
		partstat = PartStatAccepted
	}
	attendeeEmail = strings.ToLower(strings.TrimSpace(attendeeEmail))
	organizerEmail := strings.ToLower(strings.TrimSpace(ev.OrganizerEmail))

	var b strings.Builder
	writeLine := func(s string) {
		b.WriteString(s)
		b.WriteString("\r\n")
	}
	writeLine("BEGIN:VCALENDAR")
	writeLine("PRODID:-//GhostTeam//iMIP Calendar 1.0//EN")
	writeLine("VERSION:2.0")
	writeLine("CALSCALE:GREGORIAN")
	writeLine("METHOD:REPLY")
	writeLine("BEGIN:VEVENT")
	writeLine("UID:" + ev.UID)
	if strings.TrimSpace(ev.RecurrenceID) != "" {
		writeLine("RECURRENCE-ID:" + strings.TrimSpace(ev.RecurrenceID))
	}
	writeLine(fmt.Sprintf("SEQUENCE:%d", ev.Sequence))
	writeLine("DTSTAMP:" + now.UTC().Format("20060102T150405Z"))
	if !ev.StartUTC.IsZero() {
		writeLine("DTSTART:" + ev.StartUTC.UTC().Format("20060102T150405Z"))
	}
	if !ev.EndUTC.IsZero() {
		writeLine("DTEND:" + ev.EndUTC.UTC().Format("20060102T150405Z"))
	}
	if organizerEmail != "" {
		writeLine("ORGANIZER:mailto:" + organizerEmail)
	}
	writeLine(fmt.Sprintf("ATTENDEE;PARTSTAT=%s:mailto:%s", partstat, attendeeEmail))
	writeLine("SUMMARY:" + escapeICS(ev.Summary))
	if ev.Location != "" {
		writeLine("LOCATION:" + escapeICS(ev.Location))
	}
	writeLine("STATUS:CONFIRMED")
	writeLine("END:VEVENT")
	writeLine("END:VCALENDAR")
	return b.String()
}

// BuildFeedICS renders a read-only VCALENDAR subscription feed of scheduled meetings.
func BuildFeedICS(calendarName string, events []Event, now time.Time) string {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if strings.TrimSpace(calendarName) == "" {
		calendarName = "GhostTeam Agent Schedule"
	}
	var b strings.Builder
	writeLine := func(s string) {
		b.WriteString(s)
		b.WriteString("\r\n")
	}
	writeLine("BEGIN:VCALENDAR")
	writeLine("PRODID:-//GhostTeam//iMIP Calendar 1.0//EN")
	writeLine("VERSION:2.0")
	writeLine("CALSCALE:GREGORIAN")
	writeLine("METHOD:PUBLISH")
	writeLine("X-WR-CALNAME:" + escapeICS(calendarName))
	for _, ev := range events {
		if strings.TrimSpace(ev.UID) == "" {
			continue
		}
		writeLine("BEGIN:VEVENT")
		writeLine("UID:" + ev.UID)
		writeLine(fmt.Sprintf("SEQUENCE:%d", ev.Sequence))
		writeLine("DTSTAMP:" + now.UTC().Format("20060102T150405Z"))
		if !ev.StartUTC.IsZero() {
			writeLine("DTSTART:" + ev.StartUTC.UTC().Format("20060102T150405Z"))
		}
		if !ev.EndUTC.IsZero() {
			writeLine("DTEND:" + ev.EndUTC.UTC().Format("20060102T150405Z"))
		}
		writeLine("SUMMARY:" + escapeICS(ev.Summary))
		if ev.MeetingURL != "" {
			writeLine("LOCATION:" + escapeICS(ev.MeetingURL))
		} else if ev.Location != "" {
			writeLine("LOCATION:" + escapeICS(ev.Location))
		}
		if ev.OrganizerEmail != "" {
			writeLine("ORGANIZER:mailto:" + strings.ToLower(strings.TrimSpace(ev.OrganizerEmail)))
		}
		writeLine("END:VEVENT")
	}
	writeLine("END:VCALENDAR")
	return b.String()
}

func unfoldICS(raw string) []string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	rawLines := strings.Split(normalized, "\n")
	out := make([]string, 0, len(rawLines))
	for _, l := range rawLines {
		if (strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t")) && len(out) > 0 {
			out[len(out)-1] += l[1:]
			continue
		}
		trimmed := strings.TrimSpace(l)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func splitProperty(line string) (name string, params map[string]string, value string, ok bool) {
	colon := strings.IndexByte(line, ':')
	if colon <= 0 {
		return "", nil, "", false
	}
	head := line[:colon]
	value = line[colon+1:]
	parts := strings.Split(head, ";")
	name = strings.ToUpper(strings.TrimSpace(parts[0]))
	params = make(map[string]string)
	for _, p := range parts[1:] {
		eq := strings.IndexByte(p, '=')
		if eq > 0 {
			k := strings.ToUpper(strings.TrimSpace(p[:eq]))
			v := strings.Trim(strings.TrimSpace(p[eq+1:]), `"`)
			params[k] = v
		}
	}
	return name, params, value, true
}

func extractMailto(val string) string {
	v := strings.TrimSpace(val)
	lower := strings.ToLower(v)
	if idx := strings.Index(lower, "mailto:"); idx >= 0 {
		v = v[idx+len("mailto:"):]
	}
	v = strings.Trim(v, "<>\"' ")
	if strings.Count(v, "@") != 1 {
		return ""
	}
	return strings.ToLower(v)
}

func parseICSTime(val, tzid string) (time.Time, error) {
	v := strings.TrimSpace(val)
	if strings.HasSuffix(v, "Z") {
		return time.Parse("20060102T150405Z", v)
	}
	if len(v) == 8 {
		t, err := time.Parse("20060102", v)
		return t.UTC(), err
	}
	loc := time.UTC
	if tzid != "" {
		if loaded, err := time.LoadLocation(tzid); err == nil {
			loc = loaded
		}
	}
	t, err := time.ParseInLocation("20060102T150405", v, loc)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

func extractMeetingURL(text string) string {
	if m := meetURLRE.FindString(text); m != "" {
		return m
	}
	if z := zoomURLRE.FindString(text); z != "" {
		return z
	}
	if tm := teamsURLRE.FindString(text); tm != "" {
		return tm
	}
	return ""
}

func escapeICS(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, ";", `\;`)
	s = strings.ReplaceAll(s, ",", `\,`)
	return s
}

func unescapeICS(s string) string {
	s = strings.ReplaceAll(s, `\n`, "\n")
	s = strings.ReplaceAll(s, `\N`, "\n")
	s = strings.ReplaceAll(s, `\,`, ",")
	s = strings.ReplaceAll(s, `\;`, ";")
	s = strings.ReplaceAll(s, `\\`, `\`)
	return strings.TrimSpace(s)
}
