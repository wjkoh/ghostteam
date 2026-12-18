package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

func (s *Store) UpsertTicket(ctx context.Context, t Ticket) error {
	now := time.Now().UTC().Format(time.RFC3339)
	if t.Status == "" {
		t.Status = "open"
	}
	ownersJSON, err := json.Marshal(t.Owners)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO tickets(id, title, chapter, owners_json, question, status, resolution, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			title=excluded.title,
			chapter=excluded.chapter,
			owners_json=excluded.owners_json,
			question=excluded.question,
			updated_at=excluded.updated_at
	`, t.ID, t.Title, t.Chapter, string(ownersJSON), t.Question, t.Status, t.Resolution, now, now)
	return err
}

func (s *Store) UpdateTicketStatus(ctx context.Context, id, status, resolution string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `
		UPDATE tickets SET status=?, resolution=?, updated_at=? WHERE id=?
	`, status, resolution, now, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) GetTicket(ctx context.Context, id string) (Ticket, error) {
	var t Ticket
	var ownersRaw, createdRaw, updatedRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, title, chapter, owners_json, question, status, resolution, created_at, updated_at
		FROM tickets WHERE id=?
	`, id).Scan(&t.ID, &t.Title, &t.Chapter, &ownersRaw, &t.Question, &t.Status, &t.Resolution, &createdRaw, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return Ticket{}, ErrNotFound
	}
	if err != nil {
		return Ticket{}, err
	}
	_ = json.Unmarshal([]byte(ownersRaw), &t.Owners)
	t.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	t.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
	return t, nil
}

func (s *Store) ListTicketsByStatus(ctx context.Context, status string) ([]Ticket, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, title, chapter, owners_json, question, status, resolution, created_at, updated_at
		FROM tickets WHERE status=? ORDER BY id ASC
	`, status)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Ticket
	for rows.Next() {
		var t Ticket
		var ownersRaw, createdRaw, updatedRaw string
		if err := rows.Scan(&t.ID, &t.Title, &t.Chapter, &ownersRaw, &t.Question, &t.Status, &t.Resolution, &createdRaw, &updatedRaw); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(ownersRaw), &t.Owners)
		t.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		t.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) ListAllTickets(ctx context.Context) ([]Ticket, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, title, chapter, owners_json, question, status, resolution, created_at, updated_at
		FROM tickets ORDER BY id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Ticket
	for rows.Next() {
		var t Ticket
		var ownersRaw, createdRaw, updatedRaw string
		if err := rows.Scan(&t.ID, &t.Title, &t.Chapter, &ownersRaw, &t.Question, &t.Status, &t.Resolution, &createdRaw, &updatedRaw); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(ownersRaw), &t.Owners)
		t.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		t.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) UpsertGoal(ctx context.Context, g Goal) (string, error) {
	if g.ID == "" {
		g.ID = "goal_" + uuid.NewString()[:8]
	}
	if g.Priority <= 0 {
		g.Priority = 100
	}
	if g.Status == "" {
		g.Status = "active"
	}
	now := time.Now().UTC().Format(time.RFC3339)
	workedStr := ""
	if !g.LastWorkedAt.IsZero() {
		workedStr = g.LastWorkedAt.UTC().Format(time.RFC3339)
	}
	runAfterStr := ""
	if !g.RunAfter.IsZero() {
		runAfterStr = g.RunAfter.UTC().Format(time.RFC3339)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO goals(id, title, description, ticket_id, priority, status, owner_user_id, last_worked_at, notes, run_after, wait_condition, source_ref, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			title=excluded.title,
			description=excluded.description,
			ticket_id=excluded.ticket_id,
			priority=excluded.priority,
			owner_user_id=excluded.owner_user_id,
			run_after=CASE WHEN excluded.run_after != '' THEN excluded.run_after ELSE goals.run_after END,
			wait_condition=CASE WHEN excluded.wait_condition != '' THEN excluded.wait_condition ELSE goals.wait_condition END,
			source_ref=CASE WHEN excluded.source_ref != '' THEN excluded.source_ref ELSE goals.source_ref END,
			updated_at=excluded.updated_at
	`, g.ID, g.Title, g.Description, g.TicketID, g.Priority, g.Status, g.OwnerUserID, workedStr, g.Notes, runAfterStr, strings.TrimSpace(g.WaitCondition), strings.TrimSpace(g.SourceRef), now, now)
	return g.ID, err
}

func (s *Store) FindGoalBySourceRef(ctx context.Context, sourceRef string) (Goal, bool, error) {
	ref := strings.TrimSpace(sourceRef)
	if ref == "" {
		return Goal{}, false, nil
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, title, description, ticket_id, priority, status, owner_user_id, last_worked_at, notes, run_after, wait_condition, source_ref, created_at, updated_at
		FROM goals WHERE source_ref=? ORDER BY created_at DESC LIMIT 1
	`, ref)
	var g Goal
	var workedRaw, runAfterRaw, createdRaw, updatedRaw string
	err := row.Scan(&g.ID, &g.Title, &g.Description, &g.TicketID, &g.Priority, &g.Status, &g.OwnerUserID, &workedRaw, &g.Notes, &runAfterRaw, &g.WaitCondition, &g.SourceRef, &createdRaw, &updatedRaw)
	if err == sql.ErrNoRows {
		return Goal{}, false, nil
	}
	if err != nil {
		return Goal{}, false, err
	}
	if workedRaw != "" {
		g.LastWorkedAt, _ = time.Parse(time.RFC3339, workedRaw)
	}
	if runAfterRaw != "" {
		g.RunAfter, _ = time.Parse(time.RFC3339, runAfterRaw)
	}
	g.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	g.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
	return g, true, nil
}

func (s *Store) UpdateGoalProgress(ctx context.Context, id, status, notes string, workedAt time.Time) error {
	now := time.Now().UTC().Format(time.RFC3339)
	workedStr := ""
	if !workedAt.IsZero() {
		workedStr = workedAt.UTC().Format(time.RFC3339)
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE goals SET status=?, notes=?, last_worked_at=?, updated_at=? WHERE id=?
	`, status, notes, workedStr, now, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ListGoals(ctx context.Context, statusFilter string) ([]Goal, error) {
	var rows *sql.Rows
	var err error
	if statusFilter == "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, title, description, ticket_id, priority, status, owner_user_id, last_worked_at, notes, run_after, wait_condition, source_ref, created_at, updated_at
			FROM goals ORDER BY priority ASC, last_worked_at ASC, created_at ASC
		`)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, title, description, ticket_id, priority, status, owner_user_id, last_worked_at, notes, run_after, wait_condition, source_ref, created_at, updated_at
			FROM goals WHERE status=? ORDER BY priority ASC, last_worked_at ASC, created_at ASC
		`, statusFilter)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Goal
	for rows.Next() {
		var g Goal
		var workedRaw, runAfterRaw, createdRaw, updatedRaw string
		if err := rows.Scan(&g.ID, &g.Title, &g.Description, &g.TicketID, &g.Priority, &g.Status, &g.OwnerUserID, &workedRaw, &g.Notes, &runAfterRaw, &g.WaitCondition, &g.SourceRef, &createdRaw, &updatedRaw); err != nil {
			return nil, err
		}
		if workedRaw != "" {
			g.LastWorkedAt, _ = time.Parse(time.RFC3339, workedRaw)
		}
		if runAfterRaw != "" {
			g.RunAfter, _ = time.Parse(time.RFC3339, runAfterRaw)
		}
		g.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		g.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
		out = append(out, g)
	}
	return out, rows.Err()
}
