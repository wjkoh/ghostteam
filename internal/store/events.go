package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

func (s *Store) RecordEvent(ctx context.Context, ev Event) (string, error) {
	if ev.ID == "" {
		ev.ID = uuid.NewString()
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO events(id, channel, direction, chat_id, user_id, sender_email, payload_json, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)
	`, ev.ID, ev.Channel, ev.Direction, ev.ChatID, ev.UserID, ev.SenderEmail, ev.PayloadJSON, ev.CreatedAt.UTC().Format(time.RFC3339))
	return ev.ID, err
}

// ListInboundGroupEventsAfterRowID returns inbound Telegram group events strictly after afterRowID in
// monotonic SQLite rowid order along with the highest observed rowid so passive group sweeps never skip or duplicate.
func (s *Store) ListInboundGroupEventsAfterRowID(ctx context.Context, afterRowID int64, limit int) ([]Event, int64, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT rowid, id, channel, direction, chat_id, user_id, sender_email, payload_json, created_at
		FROM events
		WHERE rowid > ? AND channel = 'telegram_group' AND direction = 'inbound' AND chat_id < 0
		ORDER BY rowid ASC
		LIMIT ?
	`, afterRowID, limit)
	if err != nil {
		return nil, afterRowID, err
	}
	defer func() { _ = rows.Close() }()
	var out []Event
	maxRowID := afterRowID
	for rows.Next() {
		var rowID int64
		var ev Event
		var ts string
		if err := rows.Scan(&rowID, &ev.ID, &ev.Channel, &ev.Direction, &ev.ChatID, &ev.UserID, &ev.SenderEmail, &ev.PayloadJSON, &ts); err != nil {
			return nil, maxRowID, err
		}
		if t, pErr := time.Parse(time.RFC3339, ts); pErr == nil {
			ev.CreatedAt = t
		}
		if rowID > maxRowID {
			maxRowID = rowID
		}
		out = append(out, ev)
	}
	return out, maxRowID, rows.Err()
}

func (s *Store) RecordOutbound(ctx context.Context, userID int64, channel, kind, dayKey string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO outbound_log(id, user_id, channel, kind, day_key, created_at)
		VALUES(?, ?, ?, ?, ?, ?)
	`, uuid.NewString(), userID, channel, kind, dayKey, time.Now().UTC().Format(time.RFC3339))
	return err
}

func (s *Store) CountOutboundForDay(ctx context.Context, userID int64, kind, dayKey string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM outbound_log WHERE user_id=? AND kind=? AND day_key=?
	`, userID, kind, dayKey).Scan(&count)
	return count, err
}

func (s *Store) SetSnooze(ctx context.Context, userID int64, until time.Time, reason string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO user_snoozes(user_id, until_utc, reason, updated_at)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET until_utc=excluded.until_utc, reason=excluded.reason, updated_at=excluded.updated_at
	`, userID, until.UTC().Format(time.RFC3339), reason, now)
	return err
}

func (s *Store) SnoozeUntil(ctx context.Context, userID int64) (time.Time, bool, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT until_utc FROM user_snoozes WHERE user_id=?`, userID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false, err
	}
	return t, true, nil
}

func (s *Store) RecordTrajectory(ctx context.Context, tr Trajectory) (string, error) {
	if tr.ID == "" {
		tr.ID = uuid.NewString()
	}
	if tr.CreatedAt.IsZero() {
		tr.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO trajectories(id, ticket_id, actor_id, agent_role, event_type, before_text, after_text, decision, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, tr.ID, tr.TicketID, tr.ActorID, strings.TrimSpace(tr.AgentRole), tr.EventType, tr.BeforeText, tr.AfterText, tr.Decision, tr.CreatedAt.UTC().Format(time.RFC3339))
	return tr.ID, err
}

func (s *Store) ListRecentTrajectories(ctx context.Context, limit int) ([]Trajectory, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, ticket_id, actor_id, agent_role, event_type, before_text, after_text, decision, created_at
		FROM trajectories
		ORDER BY created_at DESC, rowid DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Trajectory
	for rows.Next() {
		var tr Trajectory
		var createdRaw string
		if err := rows.Scan(&tr.ID, &tr.TicketID, &tr.ActorID, &tr.AgentRole, &tr.EventType, &tr.BeforeText, &tr.AfterText, &tr.Decision, &createdRaw); err != nil {
			return nil, err
		}
		tr.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		out = append(out, tr)
	}
	return out, rows.Err()
}

func (s *Store) SpendForDay(ctx context.Context, dayKey string) (float64, error) {
	var total float64
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(cost_usd), 0) FROM enrichment_spend WHERE day_key=?
	`, dayKey).Scan(&total)
	return total, err
}

// ReserveEnrichmentSpend atomically verifies that adding costUSD stays within budgetUSD for dayKey
// before recording the spend row. Returns (allowed, newTotal, err).
func (s *Store) ReserveEnrichmentSpend(ctx context.Context, provider, query string, costUSD, budgetUSD float64, dayKey string) (bool, float64, error) {
	if costUSD < 0 {
		return false, 0, errors.New("store: negative enrichment cost")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var current float64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(cost_usd), 0) FROM enrichment_spend WHERE day_key=?
	`, dayKey).Scan(&current); err != nil {
		return false, 0, err
	}
	if current+costUSD > budgetUSD+1e-9 {
		return false, current, nil
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO enrichment_spend(id, provider, query, cost_usd, day_key, created_at)
		VALUES(?, ?, ?, ?, ?, ?)
	`, uuid.NewString(), provider, query, costUSD, dayKey, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return false, current, err
	}
	if err := tx.Commit(); err != nil {
		return false, current, err
	}
	return true, current + costUSD, nil
}
