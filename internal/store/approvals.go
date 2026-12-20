package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

func (s *Store) CreateApproval(ctx context.Context, a Approval) (string, error) {
	if a.ID == "" {
		a.ID = "apr_" + uuid.NewString()[:8]
	}
	if a.Status == "" {
		a.Status = "pending"
	}
	if a.MetadataJSON == "" {
		a.MetadataJSON = "{}"
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO approvals(id, kind, target_user_id, target_email, ticket_id, body, metadata_json, status, decided_by, created_at, decided_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '')
	`, a.ID, a.Kind, a.TargetUserID, a.TargetEmail, a.TicketID, a.Body, a.MetadataJSON, a.Status, a.DecidedBy, now)
	return a.ID, err
}

func (s *Store) GetApproval(ctx context.Context, id string) (Approval, error) {
	var a Approval
	var createdRaw, decidedRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, kind, target_user_id, target_email, ticket_id, body, metadata_json, status, decided_by, decision_reason, created_at, decided_at
		FROM approvals WHERE id=?
	`, id).Scan(&a.ID, &a.Kind, &a.TargetUserID, &a.TargetEmail, &a.TicketID, &a.Body, &a.MetadataJSON, &a.Status, &a.DecidedBy, &a.DecisionReason, &createdRaw, &decidedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return Approval{}, ErrNotFound
	}
	if err != nil {
		return Approval{}, err
	}
	a.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	if decidedRaw != "" {
		t, err := time.Parse(time.RFC3339, decidedRaw)
		if err == nil {
			a.DecidedAt = &t
		}
	}
	return a, nil
}

func (s *Store) ListApprovals(ctx context.Context, statusFilter string, limit int) ([]Approval, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	if statusFilter == "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, kind, target_user_id, target_email, ticket_id, body, metadata_json, status, decided_by, decision_reason, created_at, decided_at
			FROM approvals ORDER BY created_at DESC LIMIT ?
		`, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, kind, target_user_id, target_email, ticket_id, body, metadata_json, status, decided_by, decision_reason, created_at, decided_at
			FROM approvals WHERE status=? ORDER BY created_at DESC LIMIT ?
		`, statusFilter, limit)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Approval
	for rows.Next() {
		var a Approval
		var createdRaw, decidedRaw string
		if err := rows.Scan(&a.ID, &a.Kind, &a.TargetUserID, &a.TargetEmail, &a.TicketID, &a.Body, &a.MetadataJSON, &a.Status, &a.DecidedBy, &a.DecisionReason, &createdRaw, &decidedRaw); err != nil {
			return nil, err
		}
		a.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		if decidedRaw != "" {
			if t, err := time.Parse(time.RFC3339, decidedRaw); err == nil {
				a.DecidedAt = &t
			}
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) DecideApproval(ctx context.Context, id, status string, decidedBy int64) error {
	return s.DecideApprovalWithReason(ctx, id, status, decidedBy, "", "")
}

func (s *Store) UpdateApprovalDraft(ctx context.Context, id, body, metadataJSON string) error {
	var res sql.Result
	var err error
	if metadataJSON != "" {
		res, err = s.db.ExecContext(ctx, `
			UPDATE approvals SET body=?, metadata_json=? WHERE id=? AND status='pending'
		`, body, metadataJSON, id)
	} else {
		res, err = s.db.ExecContext(ctx, `
			UPDATE approvals SET body=? WHERE id=? AND status='pending'
		`, body, id)
	}
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateApprovalMetadata persists post-decision execution metadata (such as filed issue numbers)
// without altering approval status.
func (s *Store) UpdateApprovalMetadata(ctx context.Context, id, metadataJSON string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE approvals SET metadata_json=? WHERE id=?`, metadataJSON, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateApprovalTarget updates the target chat/user ID and optional metadata of a pending approval
// (for example when pilot_admin selects a different target Telegram group before approving).
func (s *Store) UpdateApprovalTarget(ctx context.Context, id string, targetUserID int64, metadataJSON string) error {
	var res sql.Result
	var err error
	if metadataJSON != "" {
		res, err = s.db.ExecContext(ctx, `
			UPDATE approvals SET target_user_id=?, metadata_json=? WHERE id=? AND status='pending'
		`, targetUserID, metadataJSON, id)
	} else {
		res, err = s.db.ExecContext(ctx, `
			UPDATE approvals SET target_user_id=? WHERE id=? AND status='pending'
		`, targetUserID, id)
	}
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DecideApprovalWithReason(ctx context.Context, id, status string, decidedBy int64, editedBody, reason string) error {
	return s.DecideApprovalFull(ctx, id, status, decidedBy, editedBody, "", reason)
}

func (s *Store) DecideApprovalFull(ctx context.Context, id, status string, decidedBy int64, editedBody, metadataJSON, reason string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `
		UPDATE approvals SET
			status=?,
			decided_by=?,
			decision_reason=?,
			body=CASE WHEN ? != '' THEN ? ELSE body END,
			metadata_json=CASE WHEN ? != '' THEN ? ELSE metadata_json END,
			decided_at=?
		WHERE id=? AND status='pending'
	`, status, decidedBy, reason, editedBody, editedBody, metadataJSON, metadataJSON, now, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ReopenApproval rolls an approved item back to pending when downstream delivery fails
// (for example, Telegram 400 chat not found) so undelivered drafts stay visible in the inbox.
func (s *Store) ReopenApproval(ctx context.Context, id, reason string) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE approvals SET
			status='pending',
			decided_by=0,
			decision_reason=?,
			decided_at=''
		WHERE id=? AND status='approved'
	`, reason, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) HasPendingApprovalForTicket(ctx context.Context, kind, ticketID string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM approvals WHERE kind=? AND ticket_id=? AND status='pending'
	`, kind, ticketID).Scan(&n)
	return n > 0, err
}

func (s *Store) CancelPendingApprovalsForTicket(ctx context.Context, ticketID, reason string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
		UPDATE approvals SET status='rejected', decision_reason=?, decided_at=?
		WHERE ticket_id=? AND status='pending'
	`, reason, now, ticketID)
	return err
}

func (s *Store) CreateOnboarding(ctx context.Context, req OnboardingRequest) (string, error) {
	if req.ID == "" {
		req.ID = "onb_" + uuid.NewString()[:8]
	}
	if req.Status == "" {
		req.Status = "pending_otp"
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO onboarding_requests(id, telegram_id, handle, display_name, email, otp_hash, expires_at, otp_verified, status, approved_by, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, 0, ?, 0, ?, ?)
	`, req.ID, req.TelegramID, req.Handle, req.DisplayName, req.Email, req.OTPHash, req.ExpiresAt.UTC().Format(time.RFC3339), req.Status, now, now)
	return req.ID, err
}

func (s *Store) GetLatestPendingOnboarding(ctx context.Context, telegramID int64) (OnboardingRequest, error) {
	var r OnboardingRequest
	var expRaw, createdRaw, updatedRaw string
	var verified int
	err := s.db.QueryRowContext(ctx, `
		SELECT id, telegram_id, handle, display_name, email, otp_hash, expires_at, otp_verified, status, approved_by, created_at, updated_at
		FROM onboarding_requests
		WHERE telegram_id=? AND status='pending_otp'
		ORDER BY created_at DESC LIMIT 1
	`, telegramID).Scan(&r.ID, &r.TelegramID, &r.Handle, &r.DisplayName, &r.Email, &r.OTPHash, &expRaw, &verified, &r.Status, &r.ApprovedBy, &createdRaw, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return OnboardingRequest{}, ErrNotFound
	}
	if err != nil {
		return OnboardingRequest{}, err
	}
	r.OTPVerified = verified == 1
	r.ExpiresAt, _ = time.Parse(time.RFC3339, expRaw)
	r.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	r.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
	return r, nil
}

func (s *Store) GetOnboarding(ctx context.Context, id string) (OnboardingRequest, error) {
	var r OnboardingRequest
	var expRaw, createdRaw, updatedRaw string
	var verified int
	err := s.db.QueryRowContext(ctx, `
		SELECT id, telegram_id, handle, display_name, email, otp_hash, expires_at, otp_verified, status, approved_by, created_at, updated_at
		FROM onboarding_requests WHERE id=?
	`, id).Scan(&r.ID, &r.TelegramID, &r.Handle, &r.DisplayName, &r.Email, &r.OTPHash, &expRaw, &verified, &r.Status, &r.ApprovedBy, &createdRaw, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return OnboardingRequest{}, ErrNotFound
	}
	if err != nil {
		return OnboardingRequest{}, err
	}
	r.OTPVerified = verified == 1
	r.ExpiresAt, _ = time.Parse(time.RFC3339, expRaw)
	r.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	r.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
	return r, nil
}

func (s *Store) MarkOnboardingOTPVerified(ctx context.Context, id string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `
		UPDATE onboarding_requests SET otp_verified=1, status='awaiting_approval', updated_at=?
		WHERE id=? AND status='pending_otp'
	`, now, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) CompleteOnboarding(ctx context.Context, id, status string, approvedBy int64) error {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `
		UPDATE onboarding_requests SET status=?, approved_by=?, updated_at=?
		WHERE id=?
	`, status, approvedBy, now, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpsertDynamicUser(ctx context.Context, u DynamicUser) error {
	if u.Timezone == "" {
		u.Timezone = "UTC"
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO dynamic_users(telegram_id, handle, display_name, email, tier, timezone, approved_by, created_at)
		VALUES(?, ?, ?, lower(trim(?)), ?, ?, ?, ?)
		ON CONFLICT(telegram_id) DO UPDATE SET
			handle=excluded.handle,
			display_name=excluded.display_name,
			email=excluded.email,
			tier=excluded.tier,
			timezone=excluded.timezone,
			approved_by=excluded.approved_by
	`, u.TelegramID, u.Handle, u.DisplayName, u.Email, u.Tier, u.Timezone, u.ApprovedBy, now)
	return err
}

func (s *Store) GetDynamicUser(ctx context.Context, telegramID int64) (DynamicUser, bool, error) {
	var u DynamicUser
	var createdRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT telegram_id, handle, display_name, email, tier, timezone, approved_by, created_at
		FROM dynamic_users WHERE telegram_id=?
	`, telegramID).Scan(&u.TelegramID, &u.Handle, &u.DisplayName, &u.Email, &u.Tier, &u.Timezone, &u.ApprovedBy, &createdRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return DynamicUser{}, false, nil
	}
	if err != nil {
		return DynamicUser{}, false, err
	}
	u.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	return u, true, nil
}

func (s *Store) GetDynamicUserByEmail(ctx context.Context, email string) (DynamicUser, bool, error) {
	var u DynamicUser
	var createdRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT telegram_id, handle, display_name, email, tier, timezone, approved_by, created_at
		FROM dynamic_users WHERE email=lower(trim(?)) LIMIT 1
	`, email).Scan(&u.TelegramID, &u.Handle, &u.DisplayName, &u.Email, &u.Tier, &u.Timezone, &u.ApprovedBy, &createdRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return DynamicUser{}, false, nil
	}
	if err != nil {
		return DynamicUser{}, false, err
	}
	u.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	return u, true, nil
}

func (s *Store) ListDynamicUsers(ctx context.Context) ([]DynamicUser, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT telegram_id, handle, display_name, email, tier, timezone, approved_by, created_at
		FROM dynamic_users ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DynamicUser
	for rows.Next() {
		var u DynamicUser
		var createdRaw string
		if err := rows.Scan(&u.TelegramID, &u.Handle, &u.DisplayName, &u.Email, &u.Tier, &u.Timezone, &u.ApprovedBy, &createdRaw); err != nil {
			return nil, err
		}
		u.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		out = append(out, u)
	}
	return out, rows.Err()
}
