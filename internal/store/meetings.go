package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

func (s *Store) UpsertMeeting(ctx context.Context, m Meeting) error {
	now := time.Now().UTC().Format(time.RFC3339)
	if m.Status == "" {
		m.Status = "scheduled"
	}
	if m.Method == "" {
		m.Method = "REQUEST"
	}
	attJSON, err := json.Marshal(m.Attendees)
	if err != nil {
		return err
	}
	startStr := ""
	if !m.StartUTC.IsZero() {
		startStr = m.StartUTC.UTC().Format(time.RFC3339)
	}
	endStr := ""
	if !m.EndUTC.IsZero() {
		endStr = m.EndUTC.UTC().Format(time.RFC3339)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO meetings(uid, sequence, method, rrule, summary, organizer_email, attendees_json, location, meeting_url, start_utc, end_utc, status, rsvp_status, bot_id, raw_ics, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(uid) DO UPDATE SET
			sequence=excluded.sequence,
			method=excluded.method,
			rrule=excluded.rrule,
			summary=excluded.summary,
			organizer_email=excluded.organizer_email,
			attendees_json=excluded.attendees_json,
			location=excluded.location,
			meeting_url=excluded.meeting_url,
			start_utc=excluded.start_utc,
			end_utc=excluded.end_utc,
			status=excluded.status,
			rsvp_status=excluded.rsvp_status,
			bot_id=CASE WHEN excluded.bot_id != '' THEN excluded.bot_id ELSE meetings.bot_id END,
			raw_ics=excluded.raw_ics,
			updated_at=excluded.updated_at
	`, m.UID, m.Sequence, m.Method, m.RRule, m.Summary, m.OrganizerEmail, string(attJSON), m.Location, m.MeetingURL, startStr, endStr, m.Status, m.RSVPStatus, m.BotID, m.RawICS, now, now)
	return err
}

func (s *Store) SetMeetingBotID(ctx context.Context, uid, botID string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `UPDATE meetings SET bot_id=?, updated_at=? WHERE uid=?`, botID, now, uid)
	return err
}

func (s *Store) GetMeeting(ctx context.Context, uid string) (Meeting, error) {
	var m Meeting
	var attRaw, startRaw, endRaw, createdRaw, updatedRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT uid, sequence, method, rrule, summary, organizer_email, attendees_json, location, meeting_url, start_utc, end_utc, status, rsvp_status, bot_id, raw_ics, created_at, updated_at
		FROM meetings WHERE uid=?
	`, uid).Scan(&m.UID, &m.Sequence, &m.Method, &m.RRule, &m.Summary, &m.OrganizerEmail, &attRaw, &m.Location, &m.MeetingURL, &startRaw, &endRaw, &m.Status, &m.RSVPStatus, &m.BotID, &m.RawICS, &createdRaw, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return Meeting{}, ErrNotFound
	}
	if err != nil {
		return Meeting{}, err
	}
	_ = json.Unmarshal([]byte(attRaw), &m.Attendees)
	if startRaw != "" {
		m.StartUTC, _ = time.Parse(time.RFC3339, startRaw)
	}
	if endRaw != "" {
		m.EndUTC, _ = time.Parse(time.RFC3339, endRaw)
	}
	m.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	m.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
	return m, nil
}

func (s *Store) ListMeetings(ctx context.Context, statusFilter string) ([]Meeting, error) {
	var rows *sql.Rows
	var err error
	if statusFilter == "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT uid, sequence, method, rrule, summary, organizer_email, attendees_json, location, meeting_url, start_utc, end_utc, status, rsvp_status, bot_id, raw_ics, created_at, updated_at
			FROM meetings ORDER BY start_utc ASC
		`)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT uid, sequence, method, rrule, summary, organizer_email, attendees_json, location, meeting_url, start_utc, end_utc, status, rsvp_status, bot_id, raw_ics, created_at, updated_at
			FROM meetings WHERE status=? ORDER BY start_utc ASC
		`, statusFilter)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Meeting
	for rows.Next() {
		var m Meeting
		var attRaw, startRaw, endRaw, createdRaw, updatedRaw string
		if err := rows.Scan(&m.UID, &m.Sequence, &m.Method, &m.RRule, &m.Summary, &m.OrganizerEmail, &attRaw, &m.Location, &m.MeetingURL, &startRaw, &endRaw, &m.Status, &m.RSVPStatus, &m.BotID, &m.RawICS, &createdRaw, &updatedRaw); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(attRaw), &m.Attendees)
		if startRaw != "" {
			m.StartUTC, _ = time.Parse(time.RFC3339, startRaw)
		}
		if endRaw != "" {
			m.EndUTC, _ = time.Parse(time.RFC3339, endRaw)
		}
		m.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		m.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) ListRecurringMeetings(ctx context.Context) ([]Meeting, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT uid, sequence, method, rrule, summary, organizer_email, attendees_json, location, meeting_url, start_utc, end_utc, status, rsvp_status, bot_id, raw_ics, created_at, updated_at
		FROM meetings WHERE rrule != '' AND status='scheduled' ORDER BY uid ASC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Meeting
	for rows.Next() {
		var m Meeting
		var attRaw, startRaw, endRaw, createdRaw, updatedRaw string
		if err := rows.Scan(&m.UID, &m.Sequence, &m.Method, &m.RRule, &m.Summary, &m.OrganizerEmail, &attRaw, &m.Location, &m.MeetingURL, &startRaw, &endRaw, &m.Status, &m.RSVPStatus, &m.BotID, &m.RawICS, &createdRaw, &updatedRaw); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(attRaw), &m.Attendees)
		if startRaw != "" {
			m.StartUTC, _ = time.Parse(time.RFC3339, startRaw)
		}
		if endRaw != "" {
			m.EndUTC, _ = time.Parse(time.RFC3339, endRaw)
		}
		m.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		m.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
		out = append(out, m)
	}
	return out, rows.Err()
}

// UpsertMeetingArtifact merges newly arrived meeting media artifacts (transcript, chat, participants, audio)
// into SQLite without erasing previously captured non-empty fields.
func (s *Store) UpsertMeetingArtifact(ctx context.Context, in MeetingArtifact) (MeetingArtifact, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MeetingArtifact{}, err
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := getMeetingArtifactTx(ctx, tx, in.BotID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return MeetingArtifact{}, err
	}
	merged := existing
	merged.BotID = in.BotID
	if in.MeetingUID != "" {
		merged.MeetingUID = in.MeetingUID
	}
	if in.Title != "" {
		merged.Title = in.Title
	}
	if in.Transcript != "" {
		// Never overwrite a direct multimodal LLM audio transcript with a lower-accuracy Recall STT fallback.
		if existing.AudioTranscribedAt == "" || in.AudioTranscribedAt != "" {
			merged.Transcript = in.Transcript
		}
	}
	if len(in.ChatMessages) > 0 {
		merged.ChatMessages = mergeChatMessages(existing.ChatMessages, in.ChatMessages)
	}
	if len(in.Participants) > 0 {
		merged.Participants = mergeUniqueStrings(existing.Participants, in.Participants)
	}
	if in.AudioURL != "" {
		merged.AudioURL = in.AudioURL
	}
	if in.AudioPath != "" {
		merged.AudioPath = in.AudioPath
	}
	if in.AudioBytes > 0 {
		merged.AudioBytes = in.AudioBytes
	}
	if in.Summary != "" {
		merged.Summary = in.Summary
	}
	if in.LastEvent != "" {
		merged.LastEvent = in.LastEvent
	}
	if in.ConflictChecked {
		merged.ConflictChecked = true
	}
	if in.NotifiedAt != "" {
		merged.NotifiedAt = in.NotifiedAt
	}
	if in.CompiledAt != "" {
		merged.CompiledAt = in.CompiledAt
	}
	if in.AudioTranscribedAt != "" {
		merged.AudioTranscribedAt = in.AudioTranscribedAt
	}
	if in.SourceKind != "" {
		merged.SourceKind = in.SourceKind
	}
	if merged.SourceKind == "" {
		merged.SourceKind = "recall"
	}
	if merged.OwnerUserID == 0 && in.OwnerUserID != 0 {
		merged.OwnerUserID = in.OwnerUserID
	}
	if len(in.AttendeeEmails) > 0 {
		merged.AttendeeEmails = mergeUniqueStrings(existing.AttendeeEmails, in.AttendeeEmails)
	}
	if in.Visibility != "" {
		merged.Visibility = in.Visibility
	}
	if merged.Visibility == "" {
		merged.Visibility = "attendees_only"
	}
	if in.RawExpiresAt != "" {
		merged.RawExpiresAt = in.RawExpiresAt
	}
	if in.RawPurgedAt != "" {
		merged.RawPurgedAt = in.RawPurgedAt
	}
	if in.ExportedAt != "" {
		merged.ExportedAt = in.ExportedAt
	}
	if len(in.Keyframes) > 0 {
		merged.Keyframes = in.Keyframes
	}
	if in.KeyframesExtractedAt != "" {
		merged.KeyframesExtractedAt = in.KeyframesExtractedAt
	}

	chatJSON, err := json.Marshal(merged.ChatMessages)
	if err != nil {
		return MeetingArtifact{}, err
	}
	partJSON, err := json.Marshal(merged.Participants)
	if err != nil {
		return MeetingArtifact{}, err
	}
	kfJSON, err := json.Marshal(merged.Keyframes)
	if err != nil {
		return MeetingArtifact{}, err
	}
	if string(kfJSON) == "null" {
		kfJSON = []byte("[]")
	}
	attEmailsJSON := normalizeLowerEmailsJSON(merged.AttendeeEmails)
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)
	ccInt := 0
	if merged.ConflictChecked {
		ccInt = 1
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO meeting_artifacts(bot_id, meeting_uid, title, transcript, chat_json, participants_json, audio_url, audio_path, audio_bytes, summary, last_event, conflict_checked, notified_at, compiled_at, audio_transcribed_at, source_kind, owner_user_id, attendee_emails_json, visibility, raw_expires_at, raw_purged_at, exported_at, keyframes_json, keyframes_extracted_at, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(bot_id) DO UPDATE SET
			meeting_uid=excluded.meeting_uid,
			title=excluded.title,
			transcript=excluded.transcript,
			chat_json=excluded.chat_json,
			participants_json=excluded.participants_json,
			audio_url=excluded.audio_url,
			audio_path=excluded.audio_path,
			audio_bytes=excluded.audio_bytes,
			summary=excluded.summary,
			last_event=excluded.last_event,
			conflict_checked=excluded.conflict_checked,
			notified_at=excluded.notified_at,
			compiled_at=excluded.compiled_at,
			audio_transcribed_at=excluded.audio_transcribed_at,
			source_kind=excluded.source_kind,
			owner_user_id=CASE WHEN meeting_artifacts.owner_user_id != 0 THEN meeting_artifacts.owner_user_id ELSE excluded.owner_user_id END,
			attendee_emails_json=excluded.attendee_emails_json,
			visibility=excluded.visibility,
			raw_expires_at=excluded.raw_expires_at,
			raw_purged_at=excluded.raw_purged_at,
			exported_at=excluded.exported_at,
			keyframes_json=excluded.keyframes_json,
			keyframes_extracted_at=excluded.keyframes_extracted_at,
			updated_at=excluded.updated_at
	`, merged.BotID, merged.MeetingUID, merged.Title, merged.Transcript, string(chatJSON), string(partJSON), merged.AudioURL, merged.AudioPath, merged.AudioBytes, merged.Summary, merged.LastEvent, ccInt, merged.NotifiedAt, merged.CompiledAt, merged.AudioTranscribedAt, merged.SourceKind, merged.OwnerUserID, attEmailsJSON, merged.Visibility, merged.RawExpiresAt, merged.RawPurgedAt, merged.ExportedAt, string(kfJSON), merged.KeyframesExtractedAt, nowStr, nowStr)
	if err != nil {
		return MeetingArtifact{}, err
	}
	if err := tx.Commit(); err != nil {
		return MeetingArtifact{}, err
	}
	if merged.CreatedAt.IsZero() {
		merged.CreatedAt = now
	}
	merged.UpdatedAt = now
	return merged, nil
}

func getMeetingArtifactTx(ctx context.Context, tx *sql.Tx, botID string) (MeetingArtifact, error) {
	var a MeetingArtifact
	var chatRaw, partRaw, attRaw, kfRaw, createdRaw, updatedRaw string
	var ccInt int
	err := tx.QueryRowContext(ctx, `
		SELECT bot_id, meeting_uid, title, transcript, chat_json, participants_json, audio_url, audio_path, audio_bytes, summary, last_event, conflict_checked, notified_at, compiled_at, audio_transcribed_at, source_kind, owner_user_id, attendee_emails_json, visibility, raw_expires_at, raw_purged_at, exported_at, keyframes_json, keyframes_extracted_at, created_at, updated_at
		FROM meeting_artifacts WHERE bot_id=?
	`, botID).Scan(&a.BotID, &a.MeetingUID, &a.Title, &a.Transcript, &chatRaw, &partRaw, &a.AudioURL, &a.AudioPath, &a.AudioBytes, &a.Summary, &a.LastEvent, &ccInt, &a.NotifiedAt, &a.CompiledAt, &a.AudioTranscribedAt, &a.SourceKind, &a.OwnerUserID, &attRaw, &a.Visibility, &a.RawExpiresAt, &a.RawPurgedAt, &a.ExportedAt, &kfRaw, &a.KeyframesExtractedAt, &createdRaw, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return MeetingArtifact{}, ErrNotFound
	}
	if err != nil {
		return MeetingArtifact{}, err
	}
	a.ConflictChecked = ccInt == 1
	_ = json.Unmarshal([]byte(chatRaw), &a.ChatMessages)
	_ = json.Unmarshal([]byte(partRaw), &a.Participants)
	_ = json.Unmarshal([]byte(attRaw), &a.AttendeeEmails)
	_ = json.Unmarshal([]byte(kfRaw), &a.Keyframes)
	a.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	a.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
	return a, nil
}

func (s *Store) GetMeetingArtifact(ctx context.Context, botID string) (MeetingArtifact, error) {
	var a MeetingArtifact
	var chatRaw, partRaw, attRaw, kfRaw, createdRaw, updatedRaw string
	var ccInt int
	err := s.db.QueryRowContext(ctx, `
		SELECT bot_id, meeting_uid, title, transcript, chat_json, participants_json, audio_url, audio_path, audio_bytes, summary, last_event, conflict_checked, notified_at, compiled_at, audio_transcribed_at, source_kind, owner_user_id, attendee_emails_json, visibility, raw_expires_at, raw_purged_at, exported_at, keyframes_json, keyframes_extracted_at, created_at, updated_at
		FROM meeting_artifacts WHERE bot_id=?
	`, botID).Scan(&a.BotID, &a.MeetingUID, &a.Title, &a.Transcript, &chatRaw, &partRaw, &a.AudioURL, &a.AudioPath, &a.AudioBytes, &a.Summary, &a.LastEvent, &ccInt, &a.NotifiedAt, &a.CompiledAt, &a.AudioTranscribedAt, &a.SourceKind, &a.OwnerUserID, &attRaw, &a.Visibility, &a.RawExpiresAt, &a.RawPurgedAt, &a.ExportedAt, &kfRaw, &a.KeyframesExtractedAt, &createdRaw, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return MeetingArtifact{}, ErrNotFound
	}
	if err != nil {
		return MeetingArtifact{}, err
	}
	a.ConflictChecked = ccInt == 1
	_ = json.Unmarshal([]byte(chatRaw), &a.ChatMessages)
	_ = json.Unmarshal([]byte(partRaw), &a.Participants)
	_ = json.Unmarshal([]byte(attRaw), &a.AttendeeEmails)
	_ = json.Unmarshal([]byte(kfRaw), &a.Keyframes)
	a.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	a.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
	return a, nil
}

func (s *Store) ListRecentMeetingArtifacts(ctx context.Context, limit int) ([]MeetingArtifact, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT bot_id, meeting_uid, title, transcript, chat_json, participants_json, audio_url, audio_path, audio_bytes, summary, last_event, conflict_checked, notified_at, compiled_at, audio_transcribed_at, source_kind, owner_user_id, attendee_emails_json, visibility, raw_expires_at, raw_purged_at, exported_at, keyframes_json, keyframes_extracted_at, created_at, updated_at
		FROM meeting_artifacts ORDER BY updated_at DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MeetingArtifact
	for rows.Next() {
		var a MeetingArtifact
		var chatRaw, partRaw, attRaw, kfRaw, createdRaw, updatedRaw string
		var ccInt int
		if err := rows.Scan(&a.BotID, &a.MeetingUID, &a.Title, &a.Transcript, &chatRaw, &partRaw, &a.AudioURL, &a.AudioPath, &a.AudioBytes, &a.Summary, &a.LastEvent, &ccInt, &a.NotifiedAt, &a.CompiledAt, &a.AudioTranscribedAt, &a.SourceKind, &a.OwnerUserID, &attRaw, &a.Visibility, &a.RawExpiresAt, &a.RawPurgedAt, &a.ExportedAt, &kfRaw, &a.KeyframesExtractedAt, &createdRaw, &updatedRaw); err != nil {
			return nil, err
		}
		a.ConflictChecked = ccInt == 1
		_ = json.Unmarshal([]byte(chatRaw), &a.ChatMessages)
		_ = json.Unmarshal([]byte(partRaw), &a.Participants)
		_ = json.Unmarshal([]byte(attRaw), &a.AttendeeEmails)
		_ = json.Unmarshal([]byte(kfRaw), &a.Keyframes)
		a.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		a.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListUnpurgedMeetingArtifacts returns meeting artifacts that still retain raw audio, keyframes, or unpurged personal transcripts.
func (s *Store) ListUnpurgedMeetingArtifacts(ctx context.Context, limit int) ([]MeetingArtifact, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT bot_id, meeting_uid, title, transcript, chat_json, participants_json, audio_url, audio_path, audio_bytes, summary, last_event, conflict_checked, notified_at, compiled_at, audio_transcribed_at, source_kind, owner_user_id, attendee_emails_json, visibility, raw_expires_at, raw_purged_at, exported_at, keyframes_json, keyframes_extracted_at, created_at, updated_at
		FROM meeting_artifacts
		WHERE raw_purged_at = '' AND (audio_path != '' OR keyframes_json != '[]' OR visibility = 'uploader_only')
		ORDER BY created_at ASC
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MeetingArtifact
	for rows.Next() {
		var a MeetingArtifact
		var chatRaw, partRaw, attRaw, kfRaw, createdRaw, updatedRaw string
		var ccInt int
		if err := rows.Scan(&a.BotID, &a.MeetingUID, &a.Title, &a.Transcript, &chatRaw, &partRaw, &a.AudioURL, &a.AudioPath, &a.AudioBytes, &a.Summary, &a.LastEvent, &ccInt, &a.NotifiedAt, &a.CompiledAt, &a.AudioTranscribedAt, &a.SourceKind, &a.OwnerUserID, &attRaw, &a.Visibility, &a.RawExpiresAt, &a.RawPurgedAt, &a.ExportedAt, &kfRaw, &a.KeyframesExtractedAt, &createdRaw, &updatedRaw); err != nil {
			return nil, err
		}
		a.ConflictChecked = ccInt == 1
		_ = json.Unmarshal([]byte(chatRaw), &a.ChatMessages)
		_ = json.Unmarshal([]byte(partRaw), &a.Participants)
		_ = json.Unmarshal([]byte(attRaw), &a.AttendeeEmails)
		_ = json.Unmarshal([]byte(kfRaw), &a.Keyframes)
		a.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		a.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
		out = append(out, a)
	}
	return out, rows.Err()
}

// MarkMeetingArtifactRawPurged clears raw audio and keyframe metadata and optionally scrubs the raw transcript once TTL expires.
func (s *Store) MarkMeetingArtifactRawPurged(ctx context.Context, botID string, now time.Time, scrubTranscript bool) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.UTC().Format(time.RFC3339)
	if scrubTranscript {
		_, err := s.db.ExecContext(ctx, `
			UPDATE meeting_artifacts
			SET audio_path='', audio_bytes=0, keyframes_json='[]', transcript='', raw_purged_at=?, updated_at=?
			WHERE bot_id=?`, ts, ts, strings.TrimSpace(botID))
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE meeting_artifacts
		SET audio_path='', audio_bytes=0, keyframes_json='[]', raw_purged_at=?, updated_at=?
		WHERE bot_id=?`, ts, ts, strings.TrimSpace(botID))
	return err
}

func mergeChatMessages(existing, incoming []MeetingChatMessage) []MeetingChatMessage {
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	out := make([]MeetingChatMessage, 0, len(existing)+len(incoming))
	for _, m := range append(existing, incoming...) {
		key := m.Timestamp + "|" + m.Sender + "|" + m.Text
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, m)
	}
	return out
}

func mergeUniqueStrings(existing, incoming []string) []string {
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	out := make([]string, 0, len(existing)+len(incoming))
	for _, s := range append(existing, incoming...) {
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// MarkEmailProcessed records a Resend email_id atomically and returns true if this is the first time seeing it.
