package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

func HashAPIToken(raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}

func normalizeScopes(scopes []string) []string {
	seen := make(map[string]struct{}, len(scopes))
	var out []string
	for _, s := range scopes {
		c := strings.ToLower(strings.TrimSpace(s))
		if c == "" {
			continue
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	if len(out) == 0 {
		return []string{"audio_upload", "mcp_read"}
	}
	return out
}

// MintUserAPIToken generates a cryptographically random user-scoped bearer token,
// persists ONLY its SHA-256 hash in SQLite, and returns the plaintext token once.
func (s *Store) MintUserAPIToken(ctx context.Context, userID int64, label string, scopes []string) (rawToken string, record UserAPIToken, err error) {
	if userID <= 0 {
		return "", UserAPIToken{}, errors.New("store: user_id must be > 0")
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", UserAPIToken{}, err
	}
	rawToken = "gt_" + hex.EncodeToString(buf)
	hash := HashAPIToken(rawToken)
	normScopes := normalizeScopes(scopes)
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO user_api_tokens(token_hash, user_id, label, scopes, created_at, last_used_at, revoked_at)
		VALUES(?, ?, ?, ?, ?, '', '')
	`, hash, userID, strings.TrimSpace(label), strings.Join(normScopes, ","), nowStr)
	if err != nil {
		return "", UserAPIToken{}, err
	}
	return rawToken, UserAPIToken{
		TokenHash: hash,
		UserID:    userID,
		Label:     strings.TrimSpace(label),
		Scopes:    normScopes,
		CreatedAt: now,
	}, nil
}

// VerifyUserAPIToken hashes rawToken, verifies it is unrevoked and carries requiredScope,
// and updates last_used_at. Fails closed with ErrNotFound on any mismatch.
func (s *Store) VerifyUserAPIToken(ctx context.Context, rawToken, requiredScope string) (UserAPIToken, error) {
	trimmed := strings.TrimSpace(rawToken)
	if trimmed == "" {
		return UserAPIToken{}, ErrNotFound
	}
	hash := HashAPIToken(trimmed)
	var tok UserAPIToken
	var scopesRaw, createdRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT token_hash, user_id, label, scopes, created_at, last_used_at, revoked_at
		FROM user_api_tokens WHERE token_hash=?
	`, hash).Scan(&tok.TokenHash, &tok.UserID, &tok.Label, &scopesRaw, &createdRaw, &tok.LastUsedAt, &tok.RevokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return UserAPIToken{}, ErrNotFound
	}
	if err != nil {
		return UserAPIToken{}, err
	}
	if strings.TrimSpace(tok.RevokedAt) != "" {
		return UserAPIToken{}, ErrNotFound
	}
	tok.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	tok.Scopes = normalizeScopes(strings.Split(scopesRaw, ","))
	req := strings.ToLower(strings.TrimSpace(requiredScope))
	if req != "" {
		matched := false
		for _, sc := range tok.Scopes {
			if sc == req || sc == "*" {
				matched = true
				break
			}
		}
		if !matched {
			return UserAPIToken{}, errors.New("token lacks required scope: " + req)
		}
	}
	nowStr := time.Now().UTC().Format(time.RFC3339)
	_, _ = s.db.ExecContext(ctx, `UPDATE user_api_tokens SET last_used_at=? WHERE token_hash=?`, nowStr, hash)
	tok.LastUsedAt = nowStr
	return tok, nil
}

func (s *Store) HasActiveUserAPITokenWithScope(ctx context.Context, scope string) (bool, error) {
	req := strings.ToLower(strings.TrimSpace(scope))
	rows, err := s.db.QueryContext(ctx, `SELECT scopes FROM user_api_tokens WHERE revoked_at=''`)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		for _, sc := range strings.Split(raw, ",") {
			norm := strings.ToLower(strings.TrimSpace(sc))
			if norm == "*" || norm == req {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

func (s *Store) RevokeUserAPIToken(ctx context.Context, hashPrefix string) (int64, error) {
	prefix := strings.ToLower(strings.TrimSpace(hashPrefix))
	if len(prefix) < 8 || len(prefix) > 64 {
		return 0, errors.New("store: token hash prefix must be 8 to 64 hex characters")
	}
	for _, r := range prefix {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return 0, errors.New("store: token hash prefix must contain only hex characters")
		}
	}
	nowStr := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `
		UPDATE user_api_tokens SET revoked_at=? WHERE token_hash LIKE ? AND revoked_at=''
	`, nowStr, prefix+"%")
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CreateDevTask persists a new async coding task submitted via MCP or A2A.
func (s *Store) CreateDevTask(ctx context.Context, t DevTask) (DevTask, error) {
	if strings.TrimSpace(t.ID) == "" {
		t.ID = "dev_" + uuid.NewString()[:8]
	}
	if strings.TrimSpace(t.Status) == "" {
		t.Status = "submitted"
	}
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO dev_tasks(id, owner_user_id, repo, objective, status, pr_url, question, answer, summary, execution_name, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, t.ID, t.OwnerUserID, strings.TrimSpace(t.Repo), strings.TrimSpace(t.Objective), t.Status, strings.TrimSpace(t.PRURL), strings.TrimSpace(t.Question), strings.TrimSpace(t.Answer), strings.TrimSpace(t.Summary), strings.TrimSpace(t.ExecutionName), nowStr, nowStr)
	if err != nil {
		return DevTask{}, err
	}
	t.CreatedAt = now
	t.UpdatedAt = now
	return t, nil
}

func (s *Store) GetDevTask(ctx context.Context, id string) (DevTask, error) {
	var t DevTask
	var createdRaw, updatedRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, owner_user_id, repo, objective, status, pr_url, question, answer, summary, execution_name, created_at, updated_at
		FROM dev_tasks WHERE id=?
	`, strings.TrimSpace(id)).Scan(&t.ID, &t.OwnerUserID, &t.Repo, &t.Objective, &t.Status, &t.PRURL, &t.Question, &t.Answer, &t.Summary, &t.ExecutionName, &createdRaw, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return DevTask{}, ErrNotFound
	}
	if err != nil {
		return DevTask{}, err
	}
	t.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	t.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
	return t, nil
}

func (s *Store) UpdateDevTask(ctx context.Context, t DevTask) (DevTask, error) {
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
		UPDATE dev_tasks
		SET status=CASE WHEN ? != '' THEN ? ELSE status END,
		    pr_url=CASE WHEN ? != '' THEN ? ELSE pr_url END,
		    question=CASE WHEN ? != '' THEN ? ELSE question END,
		    answer=CASE WHEN ? != '' THEN ? ELSE answer END,
		    summary=CASE WHEN ? != '' THEN ? ELSE summary END,
		    execution_name=CASE WHEN ? != '' THEN ? ELSE execution_name END,
		    updated_at=?
		WHERE id=?
	`, t.Status, t.Status, t.PRURL, t.PRURL, t.Question, t.Question, t.Answer, t.Answer, t.Summary, t.Summary, t.ExecutionName, t.ExecutionName, nowStr, t.ID)
	if err != nil {
		return DevTask{}, err
	}
	return s.GetDevTask(ctx, t.ID)
}

func (s *Store) ListDevTasks(ctx context.Context, ownerUserID int64, limit int) ([]DevTask, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	var rows *sql.Rows
	var err error
	if ownerUserID > 0 {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, owner_user_id, repo, objective, status, pr_url, question, answer, summary, execution_name, created_at, updated_at
			FROM dev_tasks WHERE owner_user_id=? ORDER BY updated_at DESC LIMIT ?
		`, ownerUserID, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, owner_user_id, repo, objective, status, pr_url, question, answer, summary, execution_name, created_at, updated_at
			FROM dev_tasks ORDER BY updated_at DESC LIMIT ?
		`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DevTask
	for rows.Next() {
		var t DevTask
		var createdRaw, updatedRaw string
		if err := rows.Scan(&t.ID, &t.OwnerUserID, &t.Repo, &t.Objective, &t.Status, &t.PRURL, &t.Question, &t.Answer, &t.Summary, &t.ExecutionName, &createdRaw, &updatedRaw); err != nil {
			return nil, err
		}
		t.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		t.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
		out = append(out, t)
	}
	return out, rows.Err()
}

// CanAccessMeetingArtifact enforces deterministic owner and attendee ACL rules.
func CanAccessMeetingArtifact(a MeetingArtifact, callerUserID int64, callerEmails []string) bool {
	vis := strings.ToLower(strings.TrimSpace(a.Visibility))
	if vis == "" {
		vis = "attendees_only"
	}
	if vis == "team_shared" {
		return callerUserID > 0
	}
	if a.OwnerUserID != 0 && a.OwnerUserID == callerUserID {
		return true
	}
	if vis == "uploader_only" {
		return false
	}
	// attendees_only: caller must match at least one lowercase attendee email.
	if len(callerEmails) == 0 || len(a.AttendeeEmails) == 0 {
		return false
	}
	callerSet := make(map[string]struct{}, len(callerEmails))
	for _, em := range callerEmails {
		if norm := strings.ToLower(strings.TrimSpace(em)); norm != "" {
			callerSet[norm] = struct{}{}
		}
	}
	for _, att := range a.AttendeeEmails {
		if _, ok := callerSet[strings.ToLower(strings.TrimSpace(att))]; ok {
			return true
		}
	}
	return false
}

// ListAccessibleMeetingArtifacts returns only meeting artifacts the caller is deterministically authorized to read.
func (s *Store) ListAccessibleMeetingArtifacts(ctx context.Context, callerUserID int64, callerEmails []string, limit int) ([]MeetingArtifact, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	all, err := s.ListRecentMeetingArtifacts(ctx, limit*3)
	if err != nil {
		return nil, err
	}
	var out []MeetingArtifact
	for _, a := range all {
		if CanAccessMeetingArtifact(a, callerUserID, callerEmails) {
			out = append(out, a)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

// GetAccessibleMeetingArtifact enforces deterministic ACL checks on a single meeting artifact.
func (s *Store) GetAccessibleMeetingArtifact(ctx context.Context, botID string, callerUserID int64, callerEmails []string) (MeetingArtifact, error) {
	a, err := s.GetMeetingArtifact(ctx, botID)
	if err != nil {
		return MeetingArtifact{}, err
	}
	if !CanAccessMeetingArtifact(a, callerUserID, callerEmails) {
		return MeetingArtifact{}, fmt.Errorf("forbidden: caller %d cannot access artifact %s", callerUserID, botID)
	}
	return a, nil
}

// AckAndScrubMeetingArtifact records exported_at and optionally scrubs raw transcript and audio_path
// strictly when the caller owns the uploader_only artifact (or is an authorized attendee for cursor ack only).
func (s *Store) AckAndScrubMeetingArtifact(ctx context.Context, botID string, callerUserID int64, callerEmails []string, purgeRaw bool) (MeetingArtifact, error) {
	a, err := s.GetAccessibleMeetingArtifact(ctx, botID, callerUserID, callerEmails)
	if err != nil {
		return MeetingArtifact{}, err
	}
	nowStr := time.Now().UTC().Format(time.RFC3339)
	if purgeRaw {
		if a.OwnerUserID != callerUserID || callerUserID == 0 {
			return MeetingArtifact{}, fmt.Errorf("forbidden: only owner can purge raw artifact %s", botID)
		}
		_, err = s.db.ExecContext(ctx, `
			UPDATE meeting_artifacts
			SET exported_at=?, raw_purged_at=?, transcript='', audio_path='', audio_bytes=0, updated_at=?
			WHERE bot_id=?
		`, nowStr, nowStr, nowStr, botID)
	} else {
		_, err = s.db.ExecContext(ctx, `
			UPDATE meeting_artifacts
			SET exported_at=?, updated_at=?
			WHERE bot_id=?
		`, nowStr, nowStr, botID)
	}
	if err != nil {
		return MeetingArtifact{}, err
	}
	return s.GetMeetingArtifact(ctx, botID)
}

func normalizeLowerEmailsJSON(emails []string) string {
	seen := make(map[string]struct{}, len(emails))
	var out []string
	for _, e := range emails {
		c := strings.ToLower(strings.TrimSpace(e))
		if c == "" {
			continue
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	if out == nil {
		out = []string{}
	}
	b, _ := json.Marshal(out)
	return string(b)
}
