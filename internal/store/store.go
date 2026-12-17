package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

type Store struct {
	db *sql.DB
}

type Event struct {
	ID          string
	Channel     string
	Direction   string
	ChatID      int64
	UserID      int64
	SenderEmail string
	PayloadJSON string
	CreatedAt   time.Time
}

type Ticket struct {
	ID         string
	Title      string
	Chapter    string
	Owners     []int64
	Question   string
	Status     string
	Resolution string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type Approval struct {
	ID             string
	Kind           string
	TargetUserID   int64
	TargetEmail    string
	TicketID       string
	Body           string
	MetadataJSON   string
	Status         string
	DecidedBy      int64
	DecisionReason string
	CreatedAt      time.Time
	DecidedAt      *time.Time
}

type Trajectory struct {
	ID         string
	TicketID   string
	ActorID    int64
	EventType  string
	BeforeText string
	AfterText  string
	Decision   string
	CreatedAt  time.Time
}

type Metrics struct {
	EventsTotal       int
	OpenTickets       int
	ConflictTickets   int
	ResolvedTickets   int
	PendingApprovals  int
	Trajectories      int
	DynamicUsers      int
	ScheduledMeetings int
	Paused            bool
}

type Meeting struct {
	UID            string
	Sequence       int
	Method         string
	RRule          string
	Summary        string
	OrganizerEmail string
	Attendees      []string
	Location       string
	MeetingURL     string
	StartUTC       time.Time
	EndUTC         time.Time
	Status         string
	RSVPStatus     string
	BotID          string
	RawICS         string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type MeetingChatMessage struct {
	Sender    string `json:"sender"`
	Text      string `json:"text"`
	To        string `json:"to,omitempty"`
	Timestamp string `json:"timestamp,omitempty"`
}

type MeetingArtifact struct {
	BotID              string
	MeetingUID         string
	Title              string
	Transcript         string
	ChatMessages       []MeetingChatMessage
	Participants       []string
	AudioURL           string
	AudioPath          string
	AudioBytes         int64
	Summary            string
	LastEvent          string
	ConflictChecked    bool
	NotifiedAt         string
	CompiledAt         string
	AudioTranscribedAt string
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

type PrivateNote struct {
	ID          string
	OwnerUserID int64
	SourceKind  string
	SourceRef   string
	Sensitivity string // private_only | working_draft | candidate_for_book | promoted | expired
	ChapterHint string
	Content     string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type Goal struct {
	ID           string
	Title        string
	Description  string
	TicketID     string
	Priority     int
	Status       string // active | blocked_human | completed | paused
	OwnerUserID  int64
	LastWorkedAt time.Time
	Notes        string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

type OnboardingRequest struct {
	ID          string
	TelegramID  int64
	Handle      string
	DisplayName string
	Email       string
	OTPHash     string
	ExpiresAt   time.Time
	OTPVerified bool
	Status      string
	ApprovedBy  int64
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type DynamicUser struct {
	TelegramID  int64
	Handle      string
	DisplayName string
	Email       string
	Tier        string
	Timezone    string
	ApprovedBy  int64
	CreatedAt   time.Time
}

const schemaSQL = `
PRAGMA journal_mode=WAL;
PRAGMA busy_timeout=5000;
PRAGMA foreign_keys=ON;

CREATE TABLE IF NOT EXISTS runtime_state (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS events (
	id TEXT PRIMARY KEY,
	channel TEXT NOT NULL,
	direction TEXT NOT NULL,
	chat_id INTEGER NOT NULL DEFAULT 0,
	user_id INTEGER NOT NULL DEFAULT 0,
	sender_email TEXT NOT NULL DEFAULT '',
	payload_json TEXT NOT NULL,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS tickets (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	chapter TEXT NOT NULL,
	owners_json TEXT NOT NULL,
	question TEXT NOT NULL,
	status TEXT NOT NULL,
	resolution TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS approvals (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	target_user_id INTEGER NOT NULL DEFAULT 0,
	target_email TEXT NOT NULL DEFAULT '',
	ticket_id TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL,
	metadata_json TEXT NOT NULL DEFAULT '{}',
	status TEXT NOT NULL,
	decided_by INTEGER NOT NULL DEFAULT 0,
	decision_reason TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	decided_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS outbound_log (
	id TEXT PRIMARY KEY,
	user_id INTEGER NOT NULL,
	channel TEXT NOT NULL,
	kind TEXT NOT NULL,
	day_key TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_outbound_user_day ON outbound_log(user_id, kind, day_key);

CREATE TABLE IF NOT EXISTS user_snoozes (
	user_id INTEGER PRIMARY KEY,
	until_utc TEXT NOT NULL,
	reason TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS trajectories (
	id TEXT PRIMARY KEY,
	ticket_id TEXT NOT NULL DEFAULT '',
	actor_id INTEGER NOT NULL DEFAULT 0,
	event_type TEXT NOT NULL,
	before_text TEXT NOT NULL DEFAULT '',
	after_text TEXT NOT NULL DEFAULT '',
	decision TEXT NOT NULL,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS onboarding_requests (
	id TEXT PRIMARY KEY,
	telegram_id INTEGER NOT NULL,
	handle TEXT NOT NULL DEFAULT '',
	display_name TEXT NOT NULL DEFAULT '',
	email TEXT NOT NULL,
	otp_hash TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	otp_verified INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL,
	approved_by INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_onboarding_tg ON onboarding_requests(telegram_id, status);

CREATE TABLE IF NOT EXISTS dynamic_users (
	telegram_id INTEGER PRIMARY KEY,
	handle TEXT NOT NULL DEFAULT '',
	display_name TEXT NOT NULL DEFAULT '',
	email TEXT NOT NULL,
	tier TEXT NOT NULL,
	timezone TEXT NOT NULL DEFAULT 'UTC',
	approved_by INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_dynamic_users_email ON dynamic_users(email);

CREATE TABLE IF NOT EXISTS enrichment_spend (
	id TEXT PRIMARY KEY,
	provider TEXT NOT NULL,
	query TEXT NOT NULL,
	cost_usd REAL NOT NULL,
	day_key TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_enrichment_spend_day ON enrichment_spend(day_key);

CREATE TABLE IF NOT EXISTS meetings (
	uid TEXT PRIMARY KEY,
	sequence INTEGER NOT NULL DEFAULT 0,
	method TEXT NOT NULL DEFAULT 'REQUEST',
	rrule TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	organizer_email TEXT NOT NULL DEFAULT '',
	attendees_json TEXT NOT NULL DEFAULT '[]',
	location TEXT NOT NULL DEFAULT '',
	meeting_url TEXT NOT NULL DEFAULT '',
	start_utc TEXT NOT NULL DEFAULT '',
	end_utc TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'scheduled',
	rsvp_status TEXT NOT NULL DEFAULT '',
	bot_id TEXT NOT NULL DEFAULT '',
	raw_ics TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_meetings_start ON meetings(start_utc);

CREATE TABLE IF NOT EXISTS meeting_artifacts (
	bot_id TEXT PRIMARY KEY,
	meeting_uid TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	transcript TEXT NOT NULL DEFAULT '',
	chat_json TEXT NOT NULL DEFAULT '[]',
	participants_json TEXT NOT NULL DEFAULT '[]',
	audio_url TEXT NOT NULL DEFAULT '',
	audio_path TEXT NOT NULL DEFAULT '',
	audio_bytes INTEGER NOT NULL DEFAULT 0,
	summary TEXT NOT NULL DEFAULT '',
	last_event TEXT NOT NULL DEFAULT '',
	conflict_checked INTEGER NOT NULL DEFAULT 0,
	notified_at TEXT NOT NULL DEFAULT '',
	compiled_at TEXT NOT NULL DEFAULT '',
	audio_transcribed_at TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_meeting_artifacts_updated ON meeting_artifacts(updated_at DESC);

CREATE TABLE IF NOT EXISTS private_notes (
	id TEXT PRIMARY KEY,
	owner_user_id INTEGER NOT NULL DEFAULT 0,
	source_kind TEXT NOT NULL DEFAULT '',
	source_ref TEXT NOT NULL DEFAULT '',
	sensitivity TEXT NOT NULL DEFAULT 'working_draft',
	chapter_hint TEXT NOT NULL DEFAULT '',
	content TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_private_notes_owner ON private_notes(owner_user_id, sensitivity, updated_at DESC);

CREATE TABLE IF NOT EXISTS goals (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	ticket_id TEXT NOT NULL DEFAULT '',
	priority INTEGER NOT NULL DEFAULT 100,
	status TEXT NOT NULL DEFAULT 'active',
	owner_user_id INTEGER NOT NULL DEFAULT 0,
	last_worked_at TEXT NOT NULL DEFAULT '',
	notes TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_goals_status ON goals(status, priority ASC, updated_at ASC);

CREATE TABLE IF NOT EXISTS processed_emails (
	email_id TEXT PRIMARY KEY,
	processed_at TEXT NOT NULL
);
`

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	// Idempotent migrations for databases created before newer columns existed.
	_, _ = db.Exec(`ALTER TABLE meetings ADD COLUMN rrule TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE meetings ADD COLUMN bot_id TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE meeting_artifacts ADD COLUMN compiled_at TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE meeting_artifacts ADD COLUMN audio_transcribed_at TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE approvals ADD COLUMN decision_reason TEXT NOT NULL DEFAULT ''`)
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) SetPaused(ctx context.Context, paused bool, reason string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	val := "false"
	if paused {
		val = "true"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO runtime_state(key, value, updated_at) VALUES('paused', ?, ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at
	`, val, now)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO runtime_state(key, value, updated_at) VALUES('pause_reason', ?, ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at
	`, reason, now)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) IsPaused(ctx context.Context) (bool, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM runtime_state WHERE key='paused'`).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return val == "true", nil
}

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
		INSERT INTO trajectories(id, ticket_id, actor_id, event_type, before_text, after_text, decision, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)
	`, tr.ID, tr.TicketID, tr.ActorID, tr.EventType, tr.BeforeText, tr.AfterText, tr.Decision, tr.CreatedAt.UTC().Format(time.RFC3339))
	return tr.ID, err
}

func (s *Store) Metrics(ctx context.Context) (Metrics, error) {
	var m Metrics
	var err error
	if m.Paused, err = s.IsPaused(ctx); err != nil {
		return m, err
	}
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events`).Scan(&m.EventsTotal)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tickets WHERE status IN ('open','awaiting_reply')`).Scan(&m.OpenTickets)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tickets WHERE status='conflict_halted'`).Scan(&m.ConflictTickets)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tickets WHERE status='resolved'`).Scan(&m.ResolvedTickets)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM approvals WHERE status='pending'`).Scan(&m.PendingApprovals)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM trajectories`).Scan(&m.Trajectories)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM dynamic_users`).Scan(&m.DynamicUsers)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM meetings WHERE status='scheduled'`).Scan(&m.ScheduledMeetings)
	return m, nil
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
	existing, err := s.GetMeetingArtifact(ctx, in.BotID)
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

	chatJSON, err := json.Marshal(merged.ChatMessages)
	if err != nil {
		return MeetingArtifact{}, err
	}
	partJSON, err := json.Marshal(merged.Participants)
	if err != nil {
		return MeetingArtifact{}, err
	}
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)
	ccInt := 0
	if merged.ConflictChecked {
		ccInt = 1
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO meeting_artifacts(bot_id, meeting_uid, title, transcript, chat_json, participants_json, audio_url, audio_path, audio_bytes, summary, last_event, conflict_checked, notified_at, compiled_at, audio_transcribed_at, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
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
			updated_at=excluded.updated_at
	`, merged.BotID, merged.MeetingUID, merged.Title, merged.Transcript, string(chatJSON), string(partJSON), merged.AudioURL, merged.AudioPath, merged.AudioBytes, merged.Summary, merged.LastEvent, ccInt, merged.NotifiedAt, merged.CompiledAt, merged.AudioTranscribedAt, nowStr, nowStr)
	if err != nil {
		return MeetingArtifact{}, err
	}
	if merged.CreatedAt.IsZero() {
		merged.CreatedAt = now
	}
	merged.UpdatedAt = now
	return merged, nil
}

func (s *Store) GetMeetingArtifact(ctx context.Context, botID string) (MeetingArtifact, error) {
	var a MeetingArtifact
	var chatRaw, partRaw, createdRaw, updatedRaw string
	var ccInt int
	err := s.db.QueryRowContext(ctx, `
		SELECT bot_id, meeting_uid, title, transcript, chat_json, participants_json, audio_url, audio_path, audio_bytes, summary, last_event, conflict_checked, notified_at, compiled_at, audio_transcribed_at, created_at, updated_at
		FROM meeting_artifacts WHERE bot_id=?
	`, botID).Scan(&a.BotID, &a.MeetingUID, &a.Title, &a.Transcript, &chatRaw, &partRaw, &a.AudioURL, &a.AudioPath, &a.AudioBytes, &a.Summary, &a.LastEvent, &ccInt, &a.NotifiedAt, &a.CompiledAt, &a.AudioTranscribedAt, &createdRaw, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return MeetingArtifact{}, ErrNotFound
	}
	if err != nil {
		return MeetingArtifact{}, err
	}
	a.ConflictChecked = ccInt == 1
	_ = json.Unmarshal([]byte(chatRaw), &a.ChatMessages)
	_ = json.Unmarshal([]byte(partRaw), &a.Participants)
	a.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
	a.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
	return a, nil
}

func (s *Store) ListRecentMeetingArtifacts(ctx context.Context, limit int) ([]MeetingArtifact, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT bot_id, meeting_uid, title, transcript, chat_json, participants_json, audio_url, audio_path, audio_bytes, summary, last_event, conflict_checked, notified_at, compiled_at, audio_transcribed_at, created_at, updated_at
		FROM meeting_artifacts ORDER BY updated_at DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MeetingArtifact
	for rows.Next() {
		var a MeetingArtifact
		var chatRaw, partRaw, createdRaw, updatedRaw string
		var ccInt int
		if err := rows.Scan(&a.BotID, &a.MeetingUID, &a.Title, &a.Transcript, &chatRaw, &partRaw, &a.AudioURL, &a.AudioPath, &a.AudioBytes, &a.Summary, &a.LastEvent, &ccInt, &a.NotifiedAt, &a.CompiledAt, &a.AudioTranscribedAt, &createdRaw, &updatedRaw); err != nil {
			return nil, err
		}
		a.ConflictChecked = ccInt == 1
		_ = json.Unmarshal([]byte(chatRaw), &a.ChatMessages)
		_ = json.Unmarshal([]byte(partRaw), &a.Participants)
		a.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		a.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) SetRuntimeValue(ctx context.Context, key, value string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO runtime_state(key, value, updated_at) VALUES(?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at
	`, key, value, now)
	return err
}

func (s *Store) GetRuntimeValue(ctx context.Context, key string) (string, bool, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM runtime_state WHERE key=?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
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
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO goals(id, title, description, ticket_id, priority, status, owner_user_id, last_worked_at, notes, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			title=excluded.title,
			description=excluded.description,
			ticket_id=excluded.ticket_id,
			priority=excluded.priority,
			owner_user_id=excluded.owner_user_id,
			updated_at=excluded.updated_at
	`, g.ID, g.Title, g.Description, g.TicketID, g.Priority, g.Status, g.OwnerUserID, workedStr, g.Notes, now, now)
	return g.ID, err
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
			SELECT id, title, description, ticket_id, priority, status, owner_user_id, last_worked_at, notes, created_at, updated_at
			FROM goals ORDER BY priority ASC, last_worked_at ASC, created_at ASC
		`)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, title, description, ticket_id, priority, status, owner_user_id, last_worked_at, notes, created_at, updated_at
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
		var workedRaw, createdRaw, updatedRaw string
		if err := rows.Scan(&g.ID, &g.Title, &g.Description, &g.TicketID, &g.Priority, &g.Status, &g.OwnerUserID, &workedRaw, &g.Notes, &createdRaw, &updatedRaw); err != nil {
			return nil, err
		}
		if workedRaw != "" {
			g.LastWorkedAt, _ = time.Parse(time.RFC3339, workedRaw)
		}
		g.CreatedAt, _ = time.Parse(time.RFC3339, createdRaw)
		g.UpdatedAt, _ = time.Parse(time.RFC3339, updatedRaw)
		out = append(out, g)
	}
	return out, rows.Err()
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
func (s *Store) MarkEmailProcessed(ctx context.Context, emailID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO processed_emails(email_id, processed_at) VALUES(?, ?)
	`, emailID, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// UnmarkEmailProcessed deletes a Resend email_id mark when processing fails transiently so the next poll retries.
func (s *Store) UnmarkEmailProcessed(ctx context.Context, emailID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM processed_emails WHERE email_id=?`, emailID)
	return err
}

// HistorySearchRequest scopes a keyword search across GhostTeam's internal SQLite chat history,
// working-memory notes, and meeting transcripts with strict per-user privacy isolation.
type HistorySearchRequest struct {
	Query             string
	Room              string
	ViewerUserID      int64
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
		WHERE (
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

	// 3. Search captured meeting transcripts and chat logs.
	mtgQuery := `
		SELECT bot_id, title, participants_json, transcript, summary, updated_at
		FROM meeting_artifacts
		ORDER BY updated_at DESC
		LIMIT 50
	`
	if rows, err := s.db.QueryContext(ctx, mtgQuery); err == nil {
		for rows.Next() {
			var botID, title, participantsJSON, transcript, summary, updatedAt string
			if sErr := rows.Scan(&botID, &title, &participantsJSON, &transcript, &summary, &updatedAt); sErr != nil {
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
