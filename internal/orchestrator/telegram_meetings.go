package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/calendar"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

const (
	maxMeetingInviteParseRunes = 8192
	maxTelegramScheduleHorizon = 14 * 24 * time.Hour
	staleGroupInviteCutoff     = 2 * time.Hour
)

type parsedMeetingInvite struct {
	MeetingURL   string
	Title        string
	StartUTC     time.Time
	HasStartTime bool
	SourceLoc    *time.Location
}

var (
	reRFC3339Time = regexp.MustCompile(`\b(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(?::\d{2})?(?:Z|[+-]\d{2}:?\d{2}))\b`)
	reISOYearTime = regexp.MustCompile(`\b(\d{4})[-/.](\d{1,2})[-/.](\d{1,2})\s*(?:\([^)]*\)\s*)?(오전|오후|am|pm|AM|PM)?\s*(\d{1,2}):(\d{2})\s*(오전|오후|am|pm|AM|PM)?`)
	reKRFullDate  = regexp.MustCompile(`(\d{4})\s*년\s*(\d{1,2})\s*월\s*(\d{1,2})\s*일(?:\s*\([^)]*\))?\s*(오전|오후)?\s*(\d{1,2})(?::(\d{2})|\s*시(?:\s*(\d{1,2})\s*분)?)\s*(오전|오후)?`)
	reENMonthDate = regexp.MustCompile(`(?i)\b(Jan(?:uary)?|Feb(?:ruary)?|Mar(?:ch)?|Apr(?:il)?|May|Jun(?:e)?|Jul(?:y)?|Aug(?:ust)?|Sep(?:t(?:ember)?)?|Oct(?:ober)?|Nov(?:ember)?|Dec(?:ember)?)\s+(\d{1,2}),?\s+(\d{4})\s+(\d{1,2}):(\d{2})\s*(AM|PM)?`)
	reShortMDTime = regexp.MustCompile(`(?:(\d{1,2})\s*/\s*(\d{1,2})|(\d{1,2})\s*월\s*(\d{1,2})\s*일)(?:\s*\([^)]*\))?\s*(오전|오후|am|pm|AM|PM)?\s*(\d{1,2})(?::(\d{2})|\s*시(?:\s*(\d{1,2})\s*분)?)\s*(오전|오후|am|pm|AM|PM)?`)
	reRelDayTime  = regexp.MustCompile(`(?i)(오늘|금일|내일|잠시\s*후|today|tomorrow)\s*(?:[^\d\n]{0,20}?)(오전|오후|am|pm|AM|PM)?\s*(\d{1,2})(?::(\d{2})|\s*시(?:\s*(\d{1,2})\s*분)?)\s*(오전|오후|am|pm|AM|PM)?`)
	reBracketed   = regexp.MustCompile(`\[([^\[\]\n]{3,80})\]`)
)

func unwrapMeetingRedirectURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if (host == "google.com" || host == "www.google.com") && u.Path == "/url" {
		if target := strings.TrimSpace(u.Query().Get("q")); target != "" {
			return target
		}
		if target := strings.TrimSpace(u.Query().Get("url")); target != "" {
			return target
		}
	}
	return raw
}

func extractFirstMeetingURL(msg telegram.Message) (string, bool) {
	for _, raw := range extractMessageURLs(msg) {
		candidate := unwrapMeetingRedirectURL(raw)
		if valid, err := recall.ValidateMeetingURL(candidate); err == nil {
			return valid, true
		}
	}
	return "", false
}

func parseTelegramMeetingInvite(msg telegram.Message, fallbackTitle string, defaultLoc *time.Location, now time.Time) (parsedMeetingInvite, bool) {
	meetingURL, ok := extractFirstMeetingURL(msg)
	if !ok {
		return parsedMeetingInvite{}, false
	}
	if defaultLoc == nil {
		defaultLoc = time.UTC
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	rawText := strings.TrimSpace(msg.Text)
	if rawText == "" {
		rawText = strings.TrimSpace(msg.Caption)
	} else if capText := strings.TrimSpace(msg.Caption); capText != "" && capText != rawText {
		rawText = rawText + "\n" + capText
	}
	if utf8.RuneCountInString(rawText) > maxMeetingInviteParseRunes {
		rawText = truncateRunes(rawText, maxMeetingInviteParseRunes)
	}

	title := extractMeetingTitle(rawText, fallbackTitle)
	startUTC, srcLoc, hasStart := extractMeetingStartTime(rawText, defaultLoc, now)

	return parsedMeetingInvite{
		MeetingURL:   meetingURL,
		Title:        title,
		StartUTC:     startUTC,
		HasStartTime: hasStart,
		SourceLoc:    srcLoc,
	}, true
}

func extractMeetingTitle(text, fallback string) string {
	labelPrefixes := []string{
		"주제:", "제목:", "회의명:", "회의:", "안건:",
		"topic:", "subject:", "meeting:", "title:",
	}
	lines := strings.Split(text, "\n")
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		for _, pfx := range labelPrefixes {
			if strings.HasPrefix(lower, pfx) {
				val := strings.TrimSpace(line[len(pfx):])
				if val != "" && !strings.HasPrefix(strings.ToLower(val), "http") {
					return truncateRunes(val, 120)
				}
			}
		}
	}
	if m := reBracketed.FindStringSubmatch(text); len(m) == 2 {
		val := strings.TrimSpace(m[1])
		if val != "" && !strings.HasPrefix(strings.ToLower(val), "http") {
			return truncateRunes(val, 120)
		}
	}
	if fb := strings.TrimSpace(fallback); fb != "" {
		return truncateRunes(fb, 120)
	}
	return "Telegram Meeting"
}

func extractMeetingStartTime(text string, defaultLoc *time.Location, now time.Time) (time.Time, *time.Location, bool) {
	lines := strings.Split(text, "\n")
	var timeLines, otherLines []string
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(line, "시간:") || strings.HasPrefix(line, "일시:") ||
			strings.HasPrefix(lower, "time:") || strings.HasPrefix(lower, "when:") ||
			strings.HasPrefix(lower, "date:") {
			timeLines = append(timeLines, line)
		} else {
			otherLines = append(otherLines, line)
		}
	}
	ordered := append(timeLines, otherLines...)
	for _, line := range ordered {
		if t, loc, ok := parseMeetingTimeLine(line, text, defaultLoc, now); ok {
			return t.UTC(), loc, true
		}
	}
	return time.Time{}, defaultLoc, false
}

func parseMeetingTimeLine(line, fullText string, defaultLoc *time.Location, now time.Time) (time.Time, *time.Location, bool) {
	loc := resolveMeetingLocation(line, fullText, defaultLoc)

	// 1. RFC3339 / ISO with explicit offset.
	if m := reRFC3339Time.FindStringSubmatch(line); len(m) == 2 {
		raw := strings.Replace(m[1], " ", "T", 1)
		for _, layout := range []string{time.RFC3339, "2006-01-02T15:04Z07:00", "2006-01-02T15:04:05-0700", "2006-01-02T15:04-0700"} {
			if parsed, err := time.Parse(layout, raw); err == nil {
				return parsed.UTC(), parsed.Location(), true
			}
		}
	}

	// 2. Korean full date: 2026년 12월 16일 01:00 오후 서울 / 2026년 12월 16일 오전 10:30 (서울)
	if m := reKRFullDate.FindStringSubmatch(line); len(m) == 9 {
		yr, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		day, _ := strconv.Atoi(m[3])
		hr, _ := strconv.Atoi(m[5])
		min := 0
		if m[6] != "" {
			min, _ = strconv.Atoi(m[6])
		} else if m[7] != "" {
			min, _ = strconv.Atoi(m[7])
		}
		meridiem := firstNonEmpty(m[4], m[8])
		if t, ok := buildValidatedDateTime(yr, mo, day, hr, min, meridiem, loc); ok {
			return t, loc, true
		}
	}

	// 3. English Zoom format: Dec 23, 2026 05:00 PM Pacific Time
	if m := reENMonthDate.FindStringSubmatch(line); len(m) == 7 {
		mo := parseEnglishMonth(m[1])
		day, _ := strconv.Atoi(m[2])
		yr, _ := strconv.Atoi(m[3])
		hr, _ := strconv.Atoi(m[4])
		min, _ := strconv.Atoi(m[5])
		if t, ok := buildValidatedDateTime(yr, mo, day, hr, min, m[6], loc); ok {
			return t, loc, true
		}
	}

	// 4. ISO numeric date without offset: 2026-12-23 17:00 PST
	if m := reISOYearTime.FindStringSubmatch(line); len(m) == 8 {
		yr, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		day, _ := strconv.Atoi(m[3])
		hr, _ := strconv.Atoi(m[5])
		min, _ := strconv.Atoi(m[6])
		meridiem := firstNonEmpty(m[4], m[7])
		if t, ok := buildValidatedDateTime(yr, mo, day, hr, min, meridiem, loc); ok {
			return t, loc, true
		}
	}

	// 5. Short M/D or M월 D일 + time: 12/24 (목) 오전 10시 KST / 12/23 (수) 오후 5시 PST
	if m := reShortMDTime.FindStringSubmatch(line); len(m) == 10 {
		var mo, day int
		if m[1] != "" {
			mo, _ = strconv.Atoi(m[1])
			day, _ = strconv.Atoi(m[2])
		} else {
			mo, _ = strconv.Atoi(m[3])
			day, _ = strconv.Atoi(m[4])
		}
		hr, _ := strconv.Atoi(m[6])
		min := 0
		if m[7] != "" {
			min, _ = strconv.Atoi(m[7])
		} else if m[8] != "" {
			min, _ = strconv.Atoi(m[8])
		}
		meridiem := firstNonEmpty(m[5], m[9])
		nowLoc := now.In(loc)
		yr := nowLoc.Year()
		if t, ok := buildValidatedDateTime(yr, mo, day, hr, min, meridiem, loc); ok {
			if t.Before(nowLoc.Add(-180 * 24 * time.Hour)) {
				if nextYr, ok2 := buildValidatedDateTime(yr+1, mo, day, hr, min, meridiem, loc); ok2 {
					t = nextYr
				}
			}
			return t, loc, true
		}
	}

	// 6. Relative day + time: 오늘 오후 5시 / 내일 오전 10시 / 잠시 후 10시 / tomorrow 5:00 PM
	if m := reRelDayTime.FindStringSubmatch(line); len(m) == 7 {
		dayWord := strings.ToLower(strings.TrimSpace(m[1]))
		hr, _ := strconv.Atoi(m[3])
		min := 0
		if m[4] != "" {
			min, _ = strconv.Atoi(m[4])
		} else if m[5] != "" {
			min, _ = strconv.Atoi(m[5])
		}
		meridiem := firstNonEmpty(m[2], m[6])
		base := now.In(loc)
		if dayWord == "내일" || dayWord == "tomorrow" {
			base = base.AddDate(0, 0, 1)
		}
		if meridiem == "" && strings.Contains(dayWord, "잠시") && hr >= 1 && hr <= 12 {
			// Pick whichever AM/PM slot is nearest in the upcoming 12 hours.
			candAM, okAM := buildValidatedDateTime(base.Year(), int(base.Month()), base.Day(), hr, min, "AM", loc)
			candPM, okPM := buildValidatedDateTime(base.Year(), int(base.Month()), base.Day(), hr, min, "PM", loc)
			if okAM && !candAM.Before(base.Add(-15*time.Minute)) && candAM.Before(base.Add(6*time.Hour)) {
				return candAM, loc, true
			}
			if okPM && !candPM.Before(base.Add(-15*time.Minute)) && candPM.Before(base.Add(6*time.Hour)) {
				return candPM, loc, true
			}
		}
		if t, ok := buildValidatedDateTime(base.Year(), int(base.Month()), base.Day(), hr, min, meridiem, loc); ok {
			return t, loc, true
		}
	}

	return time.Time{}, loc, false
}

func buildValidatedDateTime(yr, mo, day, hr, min int, meridiem string, loc *time.Location) (time.Time, bool) {
	if yr < 2000 || yr > 2199 || mo < 1 || mo > 12 || day < 1 || day > 31 || min < 0 || min > 59 {
		return time.Time{}, false
	}
	mer := strings.ToLower(strings.TrimSpace(meridiem))
	switch mer {
	case "am", "오전":
		if hr < 1 || hr > 12 {
			return time.Time{}, false
		}
		if hr == 12 {
			hr = 0
		}
	case "pm", "오후":
		if hr < 1 || hr > 12 {
			return time.Time{}, false
		}
		if hr != 12 {
			hr += 12
		}
	default:
		if hr < 0 || hr > 23 {
			return time.Time{}, false
		}
	}
	if loc == nil {
		loc = time.UTC
	}
	t := time.Date(yr, time.Month(mo), day, hr, min, 0, 0, loc)
	if int(t.Month()) != mo || t.Day() != day {
		return time.Time{}, false
	}
	return t, true
}

func resolveMeetingLocation(line, fullText string, defaultLoc *time.Location) *time.Location {
	for _, candidate := range []string{line, fullText} {
		if loc := matchLocationHint(candidate); loc != nil {
			return loc
		}
	}
	if defaultLoc != nil {
		return defaultLoc
	}
	return time.UTC
}

func matchLocationHint(text string) *time.Location {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(text, "서울") || strings.Contains(text, "한국") ||
		strings.Contains(lower, "asia/seoul") || strings.Contains(lower, "seoul") ||
		strings.Contains(lower, "korea") || hasWordToken(lower, "kst"):
		return loadLocationWithFallback("Asia/Seoul", "KST", 9*3600)
	case strings.Contains(lower, "america/los_angeles") || strings.Contains(lower, "pacific") ||
		hasWordToken(lower, "pst") || hasWordToken(lower, "pdt") || strings.Contains(text, "샌프란시스코"):
		return loadLocationWithFallback("America/Los_Angeles", "PST", -8*3600)
	case strings.Contains(lower, "america/new_york") || strings.Contains(lower, "eastern") ||
		hasWordToken(lower, "est") || hasWordToken(lower, "edt") || strings.Contains(text, "뉴욕"):
		return loadLocationWithFallback("America/New_York", "EST", -5*3600)
	case strings.Contains(lower, "asia/singapore") || strings.Contains(lower, "singapore") ||
		hasWordToken(lower, "sgt") || strings.Contains(text, "싱가포르"):
		return loadLocationWithFallback("Asia/Singapore", "SGT", 8*3600)
	case hasWordToken(lower, "utc") || hasWordToken(lower, "gmt"):
		return time.UTC
	default:
		return nil
	}
}

func loadLocationWithFallback(iana, abbr string, offsetSeconds int) *time.Location {
	if loc, err := time.LoadLocation(iana); err == nil {
		return loc
	}
	return time.FixedZone(abbr, offsetSeconds)
}

func hasWordToken(lowerText, token string) bool {
	idx := 0
	for {
		pos := strings.Index(lowerText[idx:], token)
		if pos < 0 {
			return false
		}
		start := idx + pos
		end := start + len(token)
		leftOK := start == 0 || !isASCIILetter(lowerText[start-1])
		rightOK := end == len(lowerText) || !isASCIILetter(lowerText[end])
		if leftOK && rightOK {
			return true
		}
		idx = start + 1
	}
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func parseEnglishMonth(s string) int {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "jan", "january":
		return 1
	case "feb", "february":
		return 2
	case "mar", "march":
		return 3
	case "apr", "april":
		return 4
	case "may":
		return 5
	case "jun", "june":
		return 6
	case "jul", "july":
		return 7
	case "aug", "august":
		return 8
	case "sep", "sept", "september":
		return 9
	case "oct", "october":
		return 10
	case "nov", "november":
		return 11
	case "dec", "december":
		return 12
	default:
		return 0
	}
}

func canonicalMeetingURLKey(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return strings.ToLower(strings.TrimSpace(rawURL))
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	p := strings.TrimRight(strings.TrimSpace(u.Path), "/")
	return host + p
}

func buildTelegramMeetingUID(meetingURL string, startUTC time.Time, hasStart bool, now time.Time) string {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	dayKey := now.UTC().Format("20060102")
	if hasStart && !startUTC.IsZero() {
		dayKey = startUTC.UTC().Format("20060102")
	}
	sum := sha256.Sum256([]byte(canonicalMeetingURLKey(meetingURL) + "|" + dayKey))
	return "tg-" + hex.EncodeToString(sum[:8])
}

func (o *Orchestrator) primaryAdminLocation() *time.Location {
	if o.wl != nil {
		for _, admin := range o.wl.AdminUsers() {
			if tz := strings.TrimSpace(admin.Timezone); tz != "" {
				if loc, err := time.LoadLocation(tz); err == nil {
					return loc
				}
			}
		}
	}
	return time.UTC
}

func userLocation(user config.User, fallback *time.Location) *time.Location {
	if tz := strings.TrimSpace(user.Timezone); tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return loc
		}
	}
	if fallback != nil {
		return fallback
	}
	return time.UTC
}

func (o *Orchestrator) roomDisplayName(chat telegram.Chat) string {
	if o.wl != nil {
		if grp, ok := o.wl.LookupApprovalGroup(chat.ID); ok && strings.TrimSpace(grp.Name) != "" {
			return strings.TrimSpace(grp.Name)
		}
		if grp, ok := o.wl.LookupSilentGroup(chat.ID); ok && strings.TrimSpace(grp.Name) != "" {
			return strings.TrimSpace(grp.Name)
		}
	}
	if t := strings.TrimSpace(chat.Title); t != "" {
		return t
	}
	return fmt.Sprintf("Telegram Group %d", chat.ID)
}

func (o *Orchestrator) messageSenderLabel(ctx context.Context, msg *telegram.Message) string {
	if msg == nil || msg.From == nil {
		return "Teammate"
	}
	if u, ok := o.lookupUser(ctx, msg.From.ID); ok && strings.TrimSpace(u.DisplayName) != "" {
		return strings.TrimSpace(u.DisplayName)
	}
	name := strings.TrimSpace(strings.TrimSpace(msg.From.FirstName) + " " + strings.TrimSpace(msg.From.LastName))
	if name != "" {
		return name
	}
	if msg.From.Username != "" {
		return "@" + strings.TrimSpace(msg.From.Username)
	}
	return fmt.Sprintf("user-%d", msg.From.ID)
}

func shouldHandleDirectMeetingInvite(msg *telegram.Message, text string) bool {
	if msg == nil {
		return false
	}
	if msg.ForwardDate > 0 {
		return true
	}
	lower := strings.ToLower(text)
	for _, kw := range []string{
		"zoom", "회의 참가", "join zoom", "meeting id", "회의 id",
		"주제:", "시간:", "일시:", "topic:", "time:", "passcode", "암호",
		"meet.google.com", "teams.microsoft.com", "teams.live.com",
	} {
		if strings.Contains(lower, kw) {
			if strings.Contains(text, "?") && !strings.Contains(lower, "zoom.us/j/") && !strings.Contains(lower, "pwd=") {
				// Avoid intercepting conversational questions that happen to mention a meeting link.
				if utf8.RuneCountInString(text) > 160 {
					return false
				}
			}
			// If it is a short question asking *about* a link rather than asking to join, let DM loop answer unless invite markers are present.
			hasQuestionMark := strings.Contains(stripURLs(text), "?")
			hasInviteCue := strings.Contains(lower, "주제:") || strings.Contains(lower, "시간:") ||
				strings.Contains(lower, "일시:") || strings.Contains(lower, "topic:") ||
				strings.Contains(lower, "time:") || strings.Contains(lower, "회의 참가") ||
				strings.Contains(lower, "join zoom") || strings.Contains(lower, "join") ||
				strings.Contains(lower, "참가") || strings.Contains(lower, "들어가") ||
				strings.Contains(lower, "스케줄") || strings.Contains(lower, "schedule")
			if hasQuestionMark && !hasInviteCue {
				return false
			}
			return true
		}
	}
	return false
}

func stripURLs(text string) string {
	return reGroupURL.ReplaceAllString(text, "")
}

// maybeProposeGroupMeetingJoin detects Zoom, Google Meet, and Teams invite links shared in
// observed Telegram groups and queues a fail-closed one-tap admin approval card without ever
// posting back into the group chat.
func (o *Orchestrator) maybeProposeGroupMeetingJoin(ctx context.Context, msg *telegram.Message) {
	if msg == nil || o.recall == nil || o.store == nil {
		return
	}
	if msg.From != nil && msg.From.IsBot {
		return
	}
	if paused, err := o.store.IsPaused(ctx); err != nil || paused {
		return
	}

	now := time.Now().UTC()
	adminLoc := o.primaryAdminLocation()
	roomName := o.roomDisplayName(msg.Chat)
	parsed, ok := parseTelegramMeetingInvite(*msg, roomName+" Meeting", adminLoc, now)
	if !ok {
		return
	}
	if parsed.HasStartTime && parsed.StartUTC.Before(now.Add(-staleGroupInviteCutoff)) {
		return
	}

	uid := buildTelegramMeetingUID(parsed.MeetingURL, parsed.StartUTC, parsed.HasStartTime, now)
	if existing, err := o.store.GetMeeting(ctx, uid); err == nil {
		if existing.BotID != "" || existing.Status == "scheduled" || existing.Status == "pending_approval" || existing.Status == "cancelled" {
			return
		}
	}
	if o.hasPendingMeetingJoinApproval(ctx, parsed.MeetingURL, uid) {
		return
	}

	startUTC := parsed.StartUTC
	endUTC := time.Time{}
	if parsed.HasStartTime && !startUTC.IsZero() {
		endUTC = startUTC.Add(time.Hour)
	}
	if err := o.store.UpsertMeeting(ctx, store.Meeting{
		UID:        uid,
		Method:     calendar.MethodRequest,
		Summary:    parsed.Title,
		Location:   roomName,
		MeetingURL: parsed.MeetingURL,
		StartUTC:   startUTC,
		EndUTC:     endUTC,
		Status:     "pending_approval",
		RSVPStatus: "NEEDS-ACTION",
	}); err != nil {
		o.log.Warn("failed to upsert detected group meeting", "uid", uid, "err", err)
	}

	senderLabel := o.messageSenderLabel(ctx, msg)
	meta := meetingJoinMeta{
		MeetingURL:   parsed.MeetingURL,
		Title:        parsed.Title,
		MeetingUID:   uid,
		SourceChatID: msg.Chat.ID,
		SourceRoom:   roomName,
		SenderName:   senderLabel,
	}
	if parsed.HasStartTime && !startUTC.IsZero() {
		meta.StartUTC = startUTC.UTC().Format(time.RFC3339)
	}
	metaBytes, _ := json.Marshal(meta)

	whenLine := "Immediate join (no start time found)"
	if parsed.HasStartTime && !startUTC.IsZero() {
		whenLine = formatMeetingTimeForDisplay(startUTC, adminLoc, parsed.SourceLoc)
	}
	body := fmt.Sprintf("Detected meeting link in %s (shared by %s)\nTitle: %s\nWhen: %s\nLink: %s",
		roomName, senderLabel, parsed.Title, whenLine, parsed.MeetingURL)

	aprID, err := o.store.CreateApproval(ctx, store.Approval{
		Kind:         "meeting_join",
		Body:         body,
		MetadataJSON: string(metaBytes),
	})
	if err != nil {
		o.log.Warn("failed to create meeting_join approval from group", "uid", uid, "err", err)
		return
	}

	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   senderID(msg),
		EventType: "group_meeting_link_detected",
		AfterText: fmt.Sprintf("apr=%s uid=%s room=%s url=%s start=%s", aprID, uid, roomName, parsed.MeetingURL, meta.StartUTC),
		Decision:  "queued_approval",
	})

	o.notifyAdminsMeetingJoinApproval(ctx, aprID, meta, parsed.HasStartTime, startUTC, parsed.SourceLoc, now)
}

func (o *Orchestrator) hasPendingMeetingJoinApproval(ctx context.Context, meetingURL, uid string) bool {
	pending, err := o.store.ListApprovals(ctx, "pending", 50)
	if err != nil {
		return false
	}
	targetCanon := canonicalMeetingURLKey(meetingURL)
	for _, a := range pending {
		if a.Kind != "meeting_join" {
			continue
		}
		var meta meetingJoinMeta
		if json.Unmarshal([]byte(a.MetadataJSON), &meta) != nil {
			continue
		}
		if (uid != "" && meta.MeetingUID == uid) || canonicalMeetingURLKey(meta.MeetingURL) == targetCanon {
			return true
		}
	}
	return false
}

func formatMeetingTimeForDisplay(startUTC time.Time, primaryLoc, sourceLoc *time.Location) string {
	if primaryLoc == nil {
		primaryLoc = time.UTC
	}
	primary := startUTC.In(primaryLoc).Format("2006-01-02 3:04 PM MST")
	if sourceLoc != nil && sourceLoc.String() != primaryLoc.String() {
		_, pOff := startUTC.In(primaryLoc).Zone()
		_, sOff := startUTC.In(sourceLoc).Zone()
		if pOff != sOff {
			return fmt.Sprintf("%s (%s)", primary, startUTC.In(sourceLoc).Format("3:04 PM MST"))
		}
	}
	return primary
}

func (o *Orchestrator) notifyAdminsMeetingJoinApproval(ctx context.Context, aprID string, meta meetingJoinMeta, hasStart bool, startUTC time.Time, sourceLoc *time.Location, now time.Time) {
	if o.tg == nil {
		return
	}
	adminLoc := o.primaryAdminLocation()
	isFuture := hasStart && !startUTC.IsZero() && startUTC.UTC().Add(-1*time.Minute).After(now.Add(1*time.Minute))

	var sb strings.Builder
	fmt.Fprintf(&sb, "<b>[Approval %s]</b> Meeting Link Detected\n", html.EscapeString(aprID))
	if meta.SourceRoom != "" {
		fmt.Fprintf(&sb, "• Room: %s", html.EscapeString(meta.SourceRoom))
		if meta.SenderName != "" {
			fmt.Fprintf(&sb, " (%s)", html.EscapeString(meta.SenderName))
		}
		sb.WriteString("\n")
	} else if meta.SenderName != "" {
		fmt.Fprintf(&sb, "• Requested by: %s\n", html.EscapeString(meta.SenderName))
	}
	if meta.Title != "" {
		fmt.Fprintf(&sb, "• Title: %s\n", html.EscapeString(meta.Title))
	}
	if hasStart && !startUTC.IsZero() {
		fmt.Fprintf(&sb, "• Time: %s\n", html.EscapeString(formatMeetingTimeForDisplay(startUTC, adminLoc, sourceLoc)))
	} else {
		sb.WriteString("• Time: Immediate (no start time found)\n")
	}
	fmt.Fprintf(&sb, "• Link: %s", html.EscapeString(meta.MeetingURL))
	if o.publicBaseURL != "" {
		dashURL := strings.TrimRight(o.publicBaseURL, "/") + "/"
		fmt.Fprintf(&sb, "\n\n<a href=\"%s\">Review in Inbox</a>", html.EscapeString(dashURL))
	}

	var rows [][]telegram.InlineKeyboardButton
	if isFuture {
		joinLabel := startUTC.In(adminLoc).Add(-1 * time.Minute).Format("3:04 PM MST")
		rows = [][]telegram.InlineKeyboardButton{
			{
				{Text: "Schedule Join (" + joinLabel + ")", CallbackData: "approve:" + aprID},
				{Text: "Join Now", CallbackData: "mjoin_now:" + aprID},
			},
			{
				{Text: "Ignore", CallbackData: "reject:" + aprID},
			},
		}
	} else {
		rows = [][]telegram.InlineKeyboardButton{
			{
				{Text: "Join Now", CallbackData: "approve:" + aprID},
				{Text: "Ignore", CallbackData: "reject:" + aprID},
			},
		}
	}
	markup := &telegram.InlineKeyboardMarkup{InlineKeyboard: rows}
	text := truncateTelegramHTML(sb.String(), o.directReplyLimit())

	for _, admin := range o.wl.AdminUsers() {
		_, _ = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID:    admin.TelegramID,
			Kind:      policy.KindAdminControl,
			Text:      text,
			ParseMode: "HTML",
		}, markup)
	}
}

type scheduledMeetingResult struct {
	BotID      string
	MeetingUID string
	Title      string
	MeetingURL string
	JoinAt     *time.Time
	StartUTC   time.Time
}

func (o *Orchestrator) scheduleOrLaunchTelegramMeeting(ctx context.Context, meta meetingJoinMeta, actorID int64, forceNow bool) (scheduledMeetingResult, error) {
	if o.recall == nil {
		return scheduledMeetingResult{}, recall.ErrNotConfigured
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return scheduledMeetingResult{}, err
	} else if paused {
		return scheduledMeetingResult{}, policy.ErrSystemPaused
	}

	meetingURL, err := recall.ValidateMeetingURL(meta.MeetingURL)
	if err != nil {
		return scheduledMeetingResult{}, err
	}
	now := time.Now().UTC()

	var startUTC time.Time
	hasStart := false
	if strings.TrimSpace(meta.StartUTC) != "" {
		if parsed, pErr := time.Parse(time.RFC3339, strings.TrimSpace(meta.StartUTC)); pErr == nil {
			startUTC = parsed.UTC()
			hasStart = true
		}
	}

	title := strings.TrimSpace(meta.Title)
	if title == "" {
		if strings.TrimSpace(meta.SourceRoom) != "" {
			title = strings.TrimSpace(meta.SourceRoom) + " Meeting"
		} else {
			title = "Telegram Meeting"
		}
	}

	uid := strings.TrimSpace(meta.MeetingUID)
	if uid == "" {
		uid = buildTelegramMeetingUID(meetingURL, startUTC, hasStart, now)
	}

	// If an older scheduled bot already exists for this meeting UID, replace it cleanly.
	if existing, gErr := o.store.GetMeeting(ctx, uid); gErr == nil && existing.BotID != "" && existing.Status == "scheduled" {
		if dErr := o.recall.DeleteBot(ctx, existing.BotID); dErr != nil {
			o.log.Warn("failed to delete prior scheduled recall bot before replacing", "uid", uid, "bot_id", existing.BotID, "err", dErr)
		}
	}

	var joinAt *time.Time
	if !forceNow && hasStart {
		earlyStart := startUTC.Add(-1 * time.Minute)
		if earlyStart.After(now.Add(1*time.Minute)) && earlyStart.Before(now.Add(maxTelegramScheduleHorizon)) {
			joinAt = &earlyStart
		}
	}

	reqMeta := map[string]string{
		"team_id":     o.wl.TeamID,
		"meeting_uid": uid,
	}
	if meta.RequestedBy > 0 {
		reqMeta["requested_by"] = fmt.Sprintf("%d", meta.RequestedBy)
	} else if actorID > 0 {
		reqMeta["requested_by"] = fmt.Sprintf("%d", actorID)
	}
	if actorID > 0 {
		reqMeta["approved_by"] = fmt.Sprintf("%d", actorID)
	}
	if strings.TrimSpace(meta.SourceRoom) != "" {
		reqMeta["source_room"] = strings.TrimSpace(meta.SourceRoom)
	}

	bot, err := o.recall.CreateBot(ctx, recall.BotRequest{
		MeetingURL:   meetingURL,
		JoinAt:       joinAt,
		CaptureVideo: o.wl.EnableMeetingVideoScreenshots,
		Metadata:     reqMeta,
	})
	if err != nil {
		return scheduledMeetingResult{}, err
	}

	storedStart := startUTC
	if storedStart.IsZero() || forceNow {
		storedStart = now
	}
	location := strings.TrimSpace(meta.SourceRoom)
	if location == "" {
		location = "Telegram"
	}
	if err := o.store.UpsertMeeting(ctx, store.Meeting{
		UID:        uid,
		Method:     calendar.MethodRequest,
		Summary:    title,
		Location:   location,
		MeetingURL: meetingURL,
		StartUTC:   storedStart,
		EndUTC:     storedStart.Add(time.Hour),
		Status:     "scheduled",
		RSVPStatus: calendar.PartStatAccepted,
		BotID:      bot.ID,
	}); err != nil {
		o.log.Warn("failed to persist scheduled telegram meeting", "uid", uid, "bot_id", bot.ID, "err", err)
	}

	evType := "meeting_bot_launched"
	decision := "launched"
	after := fmt.Sprintf("bot_id=%s uid=%s url=%s", bot.ID, uid, meetingURL)
	if joinAt != nil {
		evType = "meeting_bot_scheduled"
		decision = "scheduled"
		after = fmt.Sprintf("bot_id=%s uid=%s url=%s join_at=%s", bot.ID, uid, meetingURL, joinAt.Format(time.RFC3339))
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   actorID,
		EventType: evType,
		AfterText: after,
		Decision:  decision,
	})

	return scheduledMeetingResult{
		BotID:      bot.ID,
		MeetingUID: uid,
		Title:      title,
		MeetingURL: meetingURL,
		JoinAt:     joinAt,
		StartUTC:   storedStart,
	}, nil
}

func formatScheduledMeetingHTML(res scheduledMeetingResult, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	var sb strings.Builder
	if res.JoinAt != nil {
		sb.WriteString("<b>Silent Meeting Bot Scheduled</b>\n")
		fmt.Fprintf(&sb, "• Title: %s\n", html.EscapeString(res.Title))
		fmt.Fprintf(&sb, "• Join at: %s\n", html.EscapeString(res.JoinAt.In(loc).Format("2006-01-02 3:04 PM MST")))
		fmt.Fprintf(&sb, "• Bot ID: <code>%s</code>", html.EscapeString(res.BotID))
	} else {
		sb.WriteString("<b>Silent Meeting Bot Launched</b>\n")
		fmt.Fprintf(&sb, "• Title: %s\n", html.EscapeString(res.Title))
		fmt.Fprintf(&sb, "• Bot ID: <code>%s</code>", html.EscapeString(res.BotID))
	}
	return sb.String()
}

func cancelBotMarkup(meetingUID string) *telegram.InlineKeyboardMarkup {
	if strings.TrimSpace(meetingUID) == "" || len("mbot_cancel:"+meetingUID) > 64 {
		return nil
	}
	return &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineKeyboardButton{
			{
				{Text: "Cancel Bot", CallbackData: "mbot_cancel:" + meetingUID},
			},
		},
	}
}

func (o *Orchestrator) handleDetectedDMMeetingInvite(ctx context.Context, user config.User, parsed parsedMeetingInvite) error {
	if o.recall == nil {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   "Meeting bot integration is not configured.",
		}, nil)
		return err
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return err
	} else if paused {
		return policy.ErrSystemPaused
	}

	now := time.Now().UTC()
	uid := buildTelegramMeetingUID(parsed.MeetingURL, parsed.StartUTC, parsed.HasStartTime, now)
	meta := meetingJoinMeta{
		MeetingURL:  parsed.MeetingURL,
		Title:       parsed.Title,
		MeetingUID:  uid,
		RequestedBy: user.TelegramID,
		SenderName:  user.DisplayName,
	}
	if parsed.HasStartTime && !parsed.StartUTC.IsZero() {
		meta.StartUTC = parsed.StartUTC.UTC().Format(time.RFC3339)
	}

	if user.Tier != config.TierPilotAdmin {
		metaBytes, _ := json.Marshal(meta)
		whenDesc := "immediate join"
		if parsed.HasStartTime && !parsed.StartUTC.IsZero() {
			whenDesc = formatMeetingTimeForDisplay(parsed.StartUTC, o.primaryAdminLocation(), parsed.SourceLoc)
		}
		aprID, err := o.store.CreateApproval(ctx, store.Approval{
			Kind:         "meeting_join",
			TargetUserID: user.TelegramID,
			Body:         fmt.Sprintf("%s requested silent bot join (%s): %s (%s)", user.DisplayName, whenDesc, parsed.Title, parsed.MeetingURL),
			MetadataJSON: string(metaBytes),
		})
		if err != nil {
			return err
		}
		o.notifyAdminsMeetingJoinApproval(ctx, aprID, meta, parsed.HasStartTime, parsed.StartUTC, parsed.SourceLoc, now)
		_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   "Queued for pilot admin approval before joining the meeting.",
		}, nil)
		return err
	}

	res, err := o.scheduleOrLaunchTelegramMeeting(ctx, meta, user.TelegramID, false)
	if err != nil {
		return err
	}
	loc := userLocation(user, o.primaryAdminLocation())
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID:    user.TelegramID,
		Kind:      policy.KindAdminControl,
		Text:      truncateTelegramHTML(formatScheduledMeetingHTML(res, loc), o.directReplyLimit()),
		ParseMode: "HTML",
	}, cancelBotMarkup(res.MeetingUID))
	return err
}

func (o *Orchestrator) cancelScheduledMeetingBot(ctx context.Context, meetingUID string, actorID int64) (store.Meeting, error) {
	if o.recall == nil {
		return store.Meeting{}, recall.ErrNotConfigured
	}
	mtg, err := o.store.GetMeeting(ctx, strings.TrimSpace(meetingUID))
	if err != nil {
		return store.Meeting{}, err
	}
	if mtg.Status == "cancelled" {
		return mtg, nil
	}
	if strings.TrimSpace(mtg.BotID) != "" {
		if err := o.recall.DeleteBot(ctx, mtg.BotID); err != nil {
			return mtg, err
		}
	}
	mtg.Status = "cancelled"
	mtg.RSVPStatus = "CANCELLED"
	if err := o.store.UpsertMeeting(ctx, mtg); err != nil {
		return mtg, err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   actorID,
		EventType: "meeting_bot_cancelled",
		AfterText: fmt.Sprintf("bot_id=%s uid=%s summary=%s", mtg.BotID, mtg.UID, mtg.Summary),
		Decision:  "cancelled",
	})
	return mtg, nil
}

func (o *Orchestrator) rejectMeetingJoinApproval(ctx context.Context, apr store.Approval) error {
	var meta meetingJoinMeta
	if json.Unmarshal([]byte(apr.MetadataJSON), &meta) != nil || strings.TrimSpace(meta.MeetingUID) == "" {
		return nil
	}
	mtg, err := o.store.GetMeeting(ctx, meta.MeetingUID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if mtg.Status == "pending_approval" {
		mtg.Status = "cancelled"
		mtg.RSVPStatus = "DECLINED"
		return o.store.UpsertMeeting(ctx, mtg)
	}
	return nil
}

func (o *Orchestrator) updateMeetingJoinCallbackMessage(ctx context.Context, cb *telegram.CallbackQuery, decided store.Approval, actor config.User) {
	editor, ok := o.tg.(telegram.MessageEditor)
	if !ok || cb == nil || cb.Message == nil || cb.Message.MessageID <= 0 {
		return
	}
	var meta meetingJoinMeta
	_ = json.Unmarshal([]byte(decided.MetadataJSON), &meta)
	title := strings.TrimSpace(meta.Title)
	if title == "" {
		title = "Meeting"
	}
	if decided.Status != "approved" {
		emptyKeyboard := &telegram.InlineKeyboardMarkup{InlineKeyboard: [][]telegram.InlineKeyboardButton{}}
		updated := fmt.Sprintf("<b>Meeting Join Ignored</b>\n• Title: %s", html.EscapeString(title))
		_ = editor.EditMessageText(ctx, cb.Message.Chat.ID, cb.Message.MessageID, updated, "HTML", emptyKeyboard)
		return
	}

	loc := userLocation(actor, o.primaryAdminLocation())
	var res scheduledMeetingResult
	res.Title = title
	res.MeetingUID = meta.MeetingUID
	res.MeetingURL = meta.MeetingURL
	if meta.MeetingUID != "" {
		if mtg, err := o.store.GetMeeting(ctx, meta.MeetingUID); err == nil {
			res.BotID = mtg.BotID
			if strings.TrimSpace(mtg.Summary) != "" {
				res.Title = mtg.Summary
			}
			if !strings.EqualFold(strings.TrimSpace(decided.DecisionReason), "join_now") && !mtg.StartUTC.IsZero() {
				joinAt := mtg.StartUTC.UTC().Add(-1 * time.Minute)
				if joinAt.After(time.Now().UTC()) {
					res.JoinAt = &joinAt
				}
			}
		}
	}
	_ = editor.EditMessageText(ctx, cb.Message.Chat.ID, cb.Message.MessageID, formatScheduledMeetingHTML(res, loc), "HTML", cancelBotMarkup(res.MeetingUID))
}
