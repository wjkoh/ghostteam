package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

func (s *Store) CreatePrivateNote(ctx context.Context, n PrivateNote) (string, error) {
	if n.ID == "" {
		n.ID = "note_" + uuid.NewString()[:8]
	}
	if n.Sensitivity == "" {
		n.Sensitivity = "working_draft"
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO private_notes(id, owner_user_id, source_kind, source_ref, sensitivity, chapter_hint, content, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, n.ID, n.OwnerUserID, n.SourceKind, n.SourceRef, n.Sensitivity, n.ChapterHint, n.Content, now, now)
	return n.ID, err
}

// ListPrivateNotesForUser strictly returns only notes owned by ownerUserID (and team-level
// working_draft notes owned by 0 when includeTeamDrafts is true for pilot_admin).
func (s *Store) ListPrivateNotesForUser(ctx context.Context, ownerUserID int64, includeTeamDrafts bool, limit int) ([]PrivateNote, error) {
	if limit <= 0 {
		limit = 10
	}
	var rows *sql.Rows
	var err error
	if includeTeamDrafts {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, owner_user_id, source_kind, source_ref, sensitivity, chapter_hint, content, created_at, updated_at
			FROM private_notes
			WHERE (owner_user_id=? OR (owner_user_id=0 AND sensitivity != 'private_only'))
			  AND sensitivity NOT IN ('expired', 'promoted')
			ORDER BY updated_at DESC LIMIT ?
		`, ownerUserID, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, owner_user_id, source_kind, source_ref, sensitivity, chapter_hint, content, created_at, updated_at
			FROM private_notes
			WHERE owner_user_id=?
			  AND sensitivity NOT IN ('expired', 'promoted')
			ORDER BY updated_at DESC LIMIT ?
		`, ownerUserID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PrivateNote
	for rows.Next() {
		var n PrivateNote
		var createdRaw, updatedRaw string
		if err := rows.Scan(&n.ID, &n.OwnerUserID, &n.SourceKind, &n.SourceRef, &n.Sensitivity, &n.ChapterHint, &n.Content, &createdRaw, &updatedRaw); err != nil {
			return nil, err
		}
		n.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		n.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
		out = append(out, n)
	}
	return out, rows.Err()
}

// ListTeamMemoryCandidatesForHygiene returns ONLY team-visible working_draft and candidate_for_book
// notes older than minAge relative to now, strictly excluding private_only, expired, and promoted notes.
func (s *Store) ListTeamMemoryCandidatesForHygiene(ctx context.Context, now time.Time, minAge time.Duration, limit int) ([]PrivateNote, error) {
	if limit <= 0 {
		limit = 50
	}
	if minAge < 0 {
		minAge = 0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.UTC().Add(-minAge).Format(time.RFC3339)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, owner_user_id, source_kind, source_ref, sensitivity, chapter_hint, content, created_at, updated_at
		FROM private_notes
		WHERE sensitivity IN ('working_draft', 'candidate_for_book')
		  AND updated_at <= ?
		ORDER BY updated_at ASC
		LIMIT ?
	`, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PrivateNote
	for rows.Next() {
		var n PrivateNote
		var createdRaw, updatedRaw string
		if err := rows.Scan(&n.ID, &n.OwnerUserID, &n.SourceKind, &n.SourceRef, &n.Sensitivity, &n.ChapterHint, &n.Content, &createdRaw, &updatedRaw); err != nil {
			return nil, err
		}
		// Fail-closed defense in depth: strictly never return private_only notes.
		if n.Sensitivity != "working_draft" && n.Sensitivity != "candidate_for_book" {
			continue
		}
		n.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		n.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
		out = append(out, n)
	}
	return out, rows.Err()
}

// ExpirePrivateNotes marks the given approved team-visible note IDs as sensitivity = 'expired'.
// It strictly refuses to expire private_only notes.
func (s *Store) ExpirePrivateNotes(ctx context.Context, noteIDs []string) (int, error) {
	seen := make(map[string]struct{}, len(noteIDs))
	clean := make([]string, 0, len(noteIDs))
	for _, id := range noteIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		clean = append(clean, id)
	}
	if len(clean) == 0 {
		return 0, nil
	}
	now := time.Now().UTC().Format(time.RFC3339)
	placeholders := make([]string, len(clean))
	args := make([]any, 0, len(clean)+1)
	args = append(args, now)
	for i, id := range clean {
		placeholders[i] = "?"
		args = append(args, id)
	}
	query := fmt.Sprintf(`
		UPDATE private_notes
		SET sensitivity = 'expired', updated_at = ?
		WHERE id IN (%s)
		  AND sensitivity IN ('working_draft', 'candidate_for_book')
	`, strings.Join(placeholders, ", "))
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(affected), nil
}

// working-memory notes, and meeting transcripts with strict per-user privacy isolation.
type HistorySearchRequest struct {
	Query             string
	Room              string
	ViewerUserID      int64
	ViewerEmails      []string
	IncludeTeamDrafts bool
	Limit             int
}

// HistoryHit is a single matched snippet from internal Telegram chat history, working notes, or meetings.
type HistoryHit struct {
	SourceKind  string `json:"source_kind"`
	SourceRef   string `json:"source_ref"`
	RoomOrTitle string `json:"room_or_title"`
	Speaker     string `json:"speaker,omitempty"`
	Timestamp   string `json:"timestamp"`
	Snippet     string `json:"snippet"`
	Score       int    `json:"-"`
}

// SearchHistory searches private_notes, verbatim Telegram group/caller DM events, and meeting_artifacts
// using Korean- and English-safe tokenized substring matching while strictly isolating private_only notes
// and other users' 1:1 DMs.
func (s *Store) SearchHistory(ctx context.Context, req HistorySearchRequest) ([]HistoryHit, error) {
	terms := tokenizeSearchTerms(req.Query)
	roomFilter := strings.ToLower(strings.TrimSpace(req.Room))
	if len(terms) == 0 && roomFilter == "" {
		return nil, nil
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 20 {
		limit = 20
	}

	var hits []HistoryHit

	// 1. Search private_notes (strict isolation: private_only notes ONLY visible to their exact owner).
	noteQuery := `
		SELECT id, owner_user_id, source_kind, source_ref, sensitivity, chapter_hint, content, updated_at
		FROM private_notes
		WHERE sensitivity NOT IN ('expired', 'promoted')
		  AND (
			(owner_user_id = ? AND ? > 0)
			OR (? = 1 AND sensitivity IN ('working_draft', 'candidate_for_book'))
		)
		ORDER BY updated_at DESC
		LIMIT 300
	`
	incTeam := 0
	if req.IncludeTeamDrafts {
		incTeam = 1
	}
	if rows, err := s.db.QueryContext(ctx, noteQuery, req.ViewerUserID, req.ViewerUserID, incTeam); err == nil {
		for rows.Next() {
			var id, sourceKind, sourceRef, sensitivity, chapterHint, content, updatedAt string
			var ownerID int64
			if sErr := rows.Scan(&id, &ownerID, &sourceKind, &sourceRef, &sensitivity, &chapterHint, &content, &updatedAt); sErr != nil {
				continue
			}
			// Fail-closed defense in depth: never return another user's private_only note.
			if sensitivity == "private_only" && (req.ViewerUserID <= 0 || ownerID != req.ViewerUserID) {
				continue
			}
			title := sourceKind
			if chapterHint != "" {
				title = chapterHint
			} else if sourceRef != "" {
				title = sourceRef
			}
			haystack := strings.ToLower(title + " " + sourceRef + " " + content)
			if roomFilter != "" && !strings.Contains(haystack, roomFilter) {
				continue
			}
			score := countMatchedTerms(haystack, terms)
			if len(terms) > 0 && score == 0 {
				continue
			}
			hits = append(hits, HistoryHit{
				SourceKind:  "private_note:" + sourceKind,
				SourceRef:   id,
				RoomOrTitle: title,
				Timestamp:   updatedAt,
				Snippet:     extractSearchSnippet(content, terms, 460),
				Score:       score*10 + 2,
			})
		}
		_ = rows.Close()
	}

	// 2. Search verbatim events (all observed telegram_group chats + strictly caller's own 1:1 DMs).
	evQuery := `
		SELECT id, channel, chat_id, user_id, payload_json, created_at
		FROM events
		WHERE direction = 'inbound'
		  AND (channel = 'telegram_group' OR (channel IN ('telegram_dm', 'email') AND user_id = ? AND ? > 0))
		ORDER BY rowid DESC
		LIMIT 600
	`
	if rows, err := s.db.QueryContext(ctx, evQuery, req.ViewerUserID, req.ViewerUserID); err == nil {
		for rows.Next() {
			var id, channel, payloadJSON, createdAt string
			var chatID, userID int64
			if sErr := rows.Scan(&id, &channel, &chatID, &userID, &payloadJSON, &createdAt); sErr != nil {
				continue
			}
			// Fail-closed defense in depth: never leak another user's non-group DM.
			if channel != "telegram_group" && (req.ViewerUserID <= 0 || userID != req.ViewerUserID) {
				continue
			}
			roomName, speaker, body := parseEventSearchText(channel, chatID, payloadJSON)
			if body == "" {
				continue
			}
			if roomFilter != "" && !strings.Contains(strings.ToLower(roomName), roomFilter) {
				continue
			}
			haystack := strings.ToLower(roomName + " " + speaker + " " + body)
			score := countMatchedTerms(haystack, terms)
			if len(terms) > 0 && score == 0 {
				continue
			}
			hits = append(hits, HistoryHit{
				SourceKind:  channel,
				SourceRef:   id,
				RoomOrTitle: roomName,
				Speaker:     speaker,
				Timestamp:   createdAt,
				Snippet:     extractSearchSnippet(body, terms, 400),
				Score:       score*10 + 1,
			})
		}
		_ = rows.Close()
	}

	// 3. Search captured meeting transcripts and chat logs with strict ACL isolation.
	mtgQuery := `
		SELECT bot_id, title, participants_json, transcript, summary, owner_user_id, attendee_emails_json, visibility, updated_at
		FROM meeting_artifacts
		ORDER BY updated_at DESC
		LIMIT 50
	`
	if rows, err := s.db.QueryContext(ctx, mtgQuery); err == nil {
		for rows.Next() {
			var botID, title, participantsJSON, transcript, summary, attendeeEmailsJSON, visibility, updatedAt string
			var ownerUserID int64
			if sErr := rows.Scan(&botID, &title, &participantsJSON, &transcript, &summary, &ownerUserID, &attendeeEmailsJSON, &visibility, &updatedAt); sErr != nil {
				continue
			}
			var attendeeEmails []string
			_ = json.Unmarshal([]byte(attendeeEmailsJSON), &attendeeEmails)
			art := MeetingArtifact{
				BotID:          botID,
				OwnerUserID:    ownerUserID,
				AttendeeEmails: attendeeEmails,
				Visibility:     visibility,
			}
			if req.ViewerUserID > 0 || len(req.ViewerEmails) > 0 {
				if !CanAccessMeetingArtifact(art, req.ViewerUserID, req.ViewerEmails) {
					continue
				}
			} else if !req.IncludeTeamDrafts || strings.EqualFold(strings.TrimSpace(visibility), "uploader_only") {
				continue
			}
			if roomFilter != "" && !strings.Contains(strings.ToLower(title), roomFilter) {
				continue
			}
			combined := summary + "\n" + transcript
			haystack := strings.ToLower(title + " " + participantsJSON + " " + combined)
			score := countMatchedTerms(haystack, terms)
			if len(terms) > 0 && score == 0 {
				continue
			}
			snippetSrc := transcript
			if snippetSrc == "" {
				snippetSrc = summary
			}
			hits = append(hits, HistoryHit{
				SourceKind:  "meeting",
				SourceRef:   botID,
				RoomOrTitle: title,
				Timestamp:   updatedAt,
				Snippet:     extractSearchSnippet(snippetSrc, terms, 500),
				Score:       score*10 + 3,
			})
		}
		_ = rows.Close()
	}

	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Timestamp > hits[j].Timestamp
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func tokenizeSearchTerms(query string) []string {
	raw := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	var out []string
	seen := make(map[string]struct{})
	for _, tok := range raw {
		clean := strings.Trim(tok, ".,;:!?\"'()[]{}<>")
		if len([]rune(clean)) < 2 {
			continue
		}
		switch clean {
		case "the", "and", "for", "with", "that", "this", "from", "about", "what", "when", "where", "did", "was", "were", "are", "have", "has":
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
		if len(out) >= 8 {
			break
		}
	}
	return out
}

func countMatchedTerms(haystack string, terms []string) int {
	if len(terms) == 0 {
		return 1
	}
	matched := 0
	for _, t := range terms {
		if strings.Contains(haystack, t) {
			matched++
		}
	}
	return matched
}

func extractSearchSnippet(text string, terms []string, maxRunes int) string {
	text = strings.TrimSpace(text)
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	lowerRunes := []rune(strings.ToLower(text))
	bestPos := -1
	for _, t := range terms {
		tRunes := []rune(t)
		if idx := indexRunes(lowerRunes, tRunes); idx >= 0 {
			if bestPos == -1 || idx < bestPos {
				bestPos = idx
			}
		}
	}
	if bestPos <= 60 {
		return string(runes[:maxRunes]) + "..."
	}
	start := bestPos - 80
	if start < 0 {
		start = 0
	}
	end := start + maxRunes
	if end > len(runes) {
		end = len(runes)
	}
	prefix := ""
	if start > 0 {
		prefix = "..."
	}
	suffix := ""
	if end < len(runes) {
		suffix = "..."
	}
	return prefix + string(runes[start:end]) + suffix
}

func indexRunes(haystack, needle []rune) int {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return -1
	}
	for i := 0; i <= len(haystack)-len(needle); i++ {
		ok := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

func parseEventSearchText(channel string, chatID int64, payloadJSON string) (roomName, speaker, body string) {
	var msg struct {
		Text    string `json:"text"`
		Caption string `json:"caption"`
		Chat    struct {
			Title string `json:"title"`
		} `json:"chat"`
		From struct {
			FirstName string `json:"first_name"`
			Username  string `json:"username"`
		} `json:"from"`
		Subject string `json:"subject"`
	}
	if json.Unmarshal([]byte(payloadJSON), &msg) == nil {
		body = strings.TrimSpace(msg.Text)
		if body == "" {
			body = strings.TrimSpace(msg.Caption)
		}
		if body == "" && msg.Subject != "" {
			body = strings.TrimSpace(msg.Subject)
		}
		roomName = strings.TrimSpace(msg.Chat.Title)
		if roomName == "" {
			if channel == "telegram_group" {
				roomName = fmt.Sprintf("Telegram Group %d", chatID)
			} else {
				roomName = channel
			}
		}
		speaker = strings.TrimSpace(msg.From.FirstName)
		if speaker == "" && msg.From.Username != "" {
			speaker = "@" + strings.TrimSpace(msg.From.Username)
		}
		return roomName, speaker, body
	}
	return channel, "", strings.TrimSpace(payloadJSON)
}
