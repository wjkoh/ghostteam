package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

func (s *Store) UpsertAudioIngest(ctx context.Context, in AudioIngest) (AudioIngest, error) {
	sha := strings.ToLower(strings.TrimSpace(in.SHA256))
	if sha == "" {
		return AudioIngest{}, errors.New("audio_ingest sha256 is required")
	}
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)
	if in.Status == "" {
		in.Status = "pending"
	}
	if in.Visibility == "" {
		in.Visibility = "uploader_only"
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO audio_ingests(sha256, meeting_uid, mode, status, approval_id, device, duration_sec, reason, owner_user_id, visibility, raw_purged_at, exported_at, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(sha256) DO UPDATE SET
			meeting_uid=CASE WHEN excluded.meeting_uid != '' THEN excluded.meeting_uid ELSE audio_ingests.meeting_uid END,
			mode=CASE WHEN excluded.mode != '' THEN excluded.mode ELSE audio_ingests.mode END,
			status=excluded.status,
			approval_id=CASE WHEN excluded.approval_id != '' THEN excluded.approval_id ELSE audio_ingests.approval_id END,
			device=CASE WHEN excluded.device != '' THEN excluded.device ELSE audio_ingests.device END,
			duration_sec=CASE WHEN excluded.duration_sec > 0 THEN excluded.duration_sec ELSE audio_ingests.duration_sec END,
			reason=CASE WHEN excluded.reason != '' THEN excluded.reason ELSE audio_ingests.reason END,
			owner_user_id=CASE WHEN audio_ingests.owner_user_id != 0 THEN audio_ingests.owner_user_id ELSE excluded.owner_user_id END,
			visibility=CASE WHEN excluded.visibility != '' THEN excluded.visibility ELSE audio_ingests.visibility END,
			raw_purged_at=CASE WHEN excluded.raw_purged_at != '' THEN excluded.raw_purged_at ELSE audio_ingests.raw_purged_at END,
			exported_at=CASE WHEN excluded.exported_at != '' THEN excluded.exported_at ELSE audio_ingests.exported_at END,
			updated_at=excluded.updated_at
	`, sha, in.MeetingUID, in.Mode, in.Status, in.ApprovalID, in.Device, in.DurationSec, in.Reason, in.OwnerUserID, in.Visibility, in.RawPurgedAt, in.ExportedAt, nowStr, nowStr)
	if err != nil {
		return AudioIngest{}, err
	}
	return s.GetAudioIngest(ctx, sha)
}

func (s *Store) GetAudioIngest(ctx context.Context, sha256Hex string) (AudioIngest, error) {
	sha := strings.ToLower(strings.TrimSpace(sha256Hex))
	var out AudioIngest
	var createdRaw, updatedRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT sha256, meeting_uid, mode, status, approval_id, device, duration_sec, reason, owner_user_id, visibility, raw_purged_at, exported_at, created_at, updated_at
		FROM audio_ingests WHERE sha256=?
	`, sha).Scan(&out.SHA256, &out.MeetingUID, &out.Mode, &out.Status, &out.ApprovalID, &out.Device, &out.DurationSec, &out.Reason, &out.OwnerUserID, &out.Visibility, &out.RawPurgedAt, &out.ExportedAt, &createdRaw, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return AudioIngest{}, ErrNotFound
	}
	if err != nil {
		return AudioIngest{}, err
	}
	out.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	out.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
	return out, nil
}

func (s *Store) UpdateAudioIngestStatus(ctx context.Context, sha256Hex, status, reason string) error {
	sha := strings.ToLower(strings.TrimSpace(sha256Hex))
	nowStr := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
		UPDATE audio_ingests
		SET status=?, reason=CASE WHEN ? != '' THEN ? ELSE reason END, updated_at=?
		WHERE sha256=?
	`, status, reason, reason, nowStr, sha)
	return err
}

// HasCapturedMeetingArtifact reports whether a scheduled meeting UID already has a transcribed
// or saved audio artifact from Recall.ai or a prior local upload.
func (s *Store) HasCapturedMeetingArtifact(ctx context.Context, meetingUID string) (bool, error) {
	uid := strings.TrimSpace(meetingUID)
	if uid == "" {
		return false, nil
	}
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM meeting_artifacts
		WHERE meeting_uid=? AND (audio_transcribed_at != '' OR transcript != '' OR audio_path != '')
	`, uid).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}
