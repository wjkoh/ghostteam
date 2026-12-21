package calendar

import (
	"strconv"
	"strings"
	"time"
)

// ExpandOccurrences expands a single or recurring VEVENT (DAILY or WEEKLY RRULE) into concrete
// instances starting within [from, to], preserving local TZID wall-clock times and skipping EXDATEs.
func (e Event) ExpandOccurrences(from, to time.Time) []Event {
	from = from.UTC()
	to = to.UTC()
	if e.StartUTC.IsZero() || to.Before(from) {
		return nil
	}
	dur := e.EndUTC.Sub(e.StartUTC)
	if dur <= 0 {
		dur = 30 * time.Minute
	}

	if strings.TrimSpace(e.RRule) == "" {
		if !e.StartUTC.Before(from) && !e.StartUTC.After(to) {
			return []Event{e}
		}
		return nil
	}

	params := parseRRule(e.RRule)
	freq := strings.ToUpper(params["FREQ"])
	if freq != "DAILY" && freq != "WEEKLY" {
		return nil
	}
	interval := 1
	if iv, err := strconv.Atoi(params["INTERVAL"]); err == nil && iv > 0 {
		interval = iv
	}
	maxCount := 0
	if c, err := strconv.Atoi(params["COUNT"]); err == nil && c > 0 {
		maxCount = c
	}
	var until time.Time
	if uRaw := params["UNTIL"]; uRaw != "" {
		if u, err := parseICSTime(uRaw, "UTC"); err == nil {
			until = u.UTC()
		}
	}

	loc := time.UTC
	if e.TZID != "" {
		if loaded, err := time.LoadLocation(e.TZID); err == nil {
			loc = loaded
		}
	}
	startLocal := e.StartUTC.In(loc)
	hour, min, sec := startLocal.Hour(), startLocal.Minute(), startLocal.Second()

	byDays := parseByDay(params["BYDAY"])
	if freq == "WEEKLY" && len(byDays) == 0 {
		byDays = map[time.Weekday]bool{startLocal.Weekday(): true}
	}

	excluded := make(map[int64]bool, len(e.ExDates))
	for _, ex := range e.ExDates {
		excluded[ex.UTC().Truncate(time.Minute).Unix()] = true
	}

	var out []Event
	emittedCount := 0

	// Cap iteration safely at 5 years from series start or until window end.
	limitEnd := to
	fiveYears := e.StartUTC.AddDate(5, 0, 0)
	if limitEnd.After(fiveYears) {
		limitEnd = fiveYears
	}
	if !until.IsZero() && until.Before(limitEnd) {
		limitEnd = until
	}
	if limitEnd.Before(e.StartUTC) {
		return nil
	}

	startDay := time.Date(startLocal.Year(), startLocal.Month(), startLocal.Day(), 0, 0, 0, 0, loc)
	// Align weekly intervals to the start week's Sunday.
	startWeekAnchor := startDay.AddDate(0, 0, -int(startDay.Weekday()))

	const maxDaysIter = 366 * 6
	iter := 0
	for day := startDay; !day.After(limitEnd.In(loc).AddDate(0, 0, 1)) && iter < maxDaysIter; day = day.AddDate(0, 0, 1) {
		iter++
		if freq == "DAILY" {
			daysDiff := int(day.Sub(startDay).Hours()/24 + 0.5)
			if daysDiff < 0 || daysDiff%interval != 0 {
				continue
			}
		} else {
			weekAnchor := day.AddDate(0, 0, -int(day.Weekday()))
			weeksDiff := int(weekAnchor.Sub(startWeekAnchor).Hours()/(24*7) + 0.5)
			if weeksDiff < 0 || weeksDiff%interval != 0 || !byDays[day.Weekday()] {
				continue
			}
		}

		candLocal := time.Date(day.Year(), day.Month(), day.Day(), hour, min, sec, 0, loc)
		candUTC := candLocal.UTC()
		if candUTC.Before(e.StartUTC) {
			continue
		}
		if !until.IsZero() && candUTC.After(until) {
			break
		}
		emittedCount++
		if maxCount > 0 && emittedCount > maxCount {
			break
		}
		if candUTC.After(to) {
			break
		}
		if excluded[candUTC.Truncate(time.Minute).Unix()] {
			continue
		}
		if !candUTC.Before(from) && !candUTC.After(to) {
			occ := e
			occ.RRule = ""
			occ.RecurrenceID = candUTC.Format("20060102T150405Z")
			occ.StartUTC = candUTC
			occ.EndUTC = candUTC.Add(dur)
			out = append(out, occ)
		}
	}
	return out
}

func parseRRule(raw string) map[string]string {
	m := make(map[string]string)
	for _, part := range strings.Split(strings.TrimSpace(raw), ";") {
		eq := strings.IndexByte(part, '=')
		if eq <= 0 {
			continue
		}
		k := strings.ToUpper(strings.TrimSpace(part[:eq]))
		v := strings.TrimSpace(part[eq+1:])
		if k != "" && v != "" {
			m[k] = v
		}
	}
	return m
}

func parseByDay(raw string) map[time.Weekday]bool {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	out := make(map[time.Weekday]bool)
	for _, tok := range strings.Split(strings.ToUpper(raw), ",") {
		tok = strings.TrimSpace(tok)
		if len(tok) > 2 {
			tok = tok[len(tok)-2:]
		}
		switch tok {
		case "SU":
			out[time.Sunday] = true
		case "MO":
			out[time.Monday] = true
		case "TU":
			out[time.Tuesday] = true
		case "WE":
			out[time.Wednesday] = true
		case "TH":
			out[time.Thursday] = true
		case "FR":
			out[time.Friday] = true
		case "SA":
			out[time.Saturday] = true
		}
	}
	return out
}
