package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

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
	AgentRole  string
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

type MeetingKeyframe struct {
	GCSURI       string  `json:"gcs_uri"`
	TimestampSec float64 `json:"timestamp_sec"`
	Label        string  `json:"label,omitempty"`
}

type MeetingArtifact struct {
	BotID                string
	MeetingUID           string
	Title                string
	Transcript           string
	ChatMessages         []MeetingChatMessage
	Participants         []string
	AudioURL             string
	AudioPath            string
	AudioBytes           int64
	Summary              string
	LastEvent            string
	ConflictChecked      bool
	NotifiedAt           string
	CompiledAt           string
	AudioTranscribedAt   string
	Keyframes            []MeetingKeyframe
	KeyframesExtractedAt string
	SourceKind           string // "recall" | "local_meeting" | "local_quarantine"
	OwnerUserID          int64
	AttendeeEmails       []string
	Visibility           string // "attendees_only" | "team_shared" | "uploader_only"
	RawExpiresAt         string
	RawPurgedAt          string
	ExportedAt           string
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

type AudioIngest struct {
	SHA256      string
	MeetingUID  string
	Mode        string // "meeting" | "quarantine"
	Status      string // "pending" | "approved" | "uploaded" | "purged" | "ignored" | "rejected"
	ApprovalID  string
	Device      string
	DurationSec int
	Reason      string
	OwnerUserID int64
	Visibility  string // "uploader_only" | "attendees_only"
	RawPurgedAt string
	ExportedAt  string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type UserAPIToken struct {
	TokenHash  string
	UserID     int64
	Label      string
	Scopes     []string
	CreatedAt  time.Time
	LastUsedAt string
	RevokedAt  string
}

type DevTask struct {
	ID            string
	OwnerUserID   int64
	Repo          string
	Objective     string
	Status        string // "submitted" | "working" | "input-required" | "completed" | "failed" | "canceled"
	PRURL         string
	Question      string
	Answer        string
	Summary       string
	ExecutionName string
	CreatedAt     time.Time
	UpdatedAt     time.Time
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
	ID            string
	Title         string
	Description   string
	TicketID      string
	Priority      int
	Status        string // active | blocked_human | completed | paused
	OwnerUserID   int64
	LastWorkedAt  time.Time
	Notes         string
	RunAfter      time.Time
	WaitCondition string
	SourceRef     string
	CreatedAt     time.Time
	UpdatedAt     time.Time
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
	agent_role TEXT NOT NULL DEFAULT '',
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
	keyframes_json TEXT NOT NULL DEFAULT '[]',
	keyframes_extracted_at TEXT NOT NULL DEFAULT '',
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
	run_after TEXT NOT NULL DEFAULT '',
	wait_condition TEXT NOT NULL DEFAULT '',
	source_ref TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS llm_usage_daily (
	day_utc TEXT NOT NULL,
	op TEXT NOT NULL,
	model TEXT NOT NULL,
	calls INTEGER NOT NULL DEFAULT 0,
	errors INTEGER NOT NULL DEFAULT 0,
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	thoughts_tokens INTEGER NOT NULL DEFAULT 0,
	estimated_usd REAL NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (day_utc, op, model)
);
CREATE INDEX IF NOT EXISTS idx_goals_status ON goals(status, priority ASC, updated_at ASC);

CREATE TABLE IF NOT EXISTS processed_emails (
	email_id TEXT PRIMARY KEY,
	processed_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS audio_ingests (
	sha256 TEXT PRIMARY KEY,
	meeting_uid TEXT NOT NULL DEFAULT '',
	mode TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending',
	approval_id TEXT NOT NULL DEFAULT '',
	device TEXT NOT NULL DEFAULT '',
	duration_sec INTEGER NOT NULL DEFAULT 0,
	reason TEXT NOT NULL DEFAULT '',
	owner_user_id INTEGER NOT NULL DEFAULT 0,
	visibility TEXT NOT NULL DEFAULT 'uploader_only',
	raw_purged_at TEXT NOT NULL DEFAULT '',
	exported_at TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audio_ingests_status ON audio_ingests(status, updated_at DESC);

CREATE TABLE IF NOT EXISTS user_api_tokens (
	token_hash TEXT PRIMARY KEY,
	user_id INTEGER NOT NULL,
	label TEXT NOT NULL DEFAULT '',
	scopes TEXT NOT NULL DEFAULT 'audio_upload,mcp_read',
	created_at TEXT NOT NULL,
	last_used_at TEXT NOT NULL DEFAULT '',
	revoked_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_user_api_tokens_user ON user_api_tokens(user_id, revoked_at);

CREATE TABLE IF NOT EXISTS dev_tasks (
	id TEXT PRIMARY KEY,
	owner_user_id INTEGER NOT NULL,
	repo TEXT NOT NULL,
	objective TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'submitted',
	pr_url TEXT NOT NULL DEFAULT '',
	question TEXT NOT NULL DEFAULT '',
	answer TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	execution_name TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_dev_tasks_owner ON dev_tasks(owner_user_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS golden_eval_tasks (
	task_id TEXT PRIMARY KEY,
	category TEXT NOT NULL,
	instruction TEXT NOT NULL,
	expected_tools_json TEXT NOT NULL DEFAULT '[]',
	reference_outcome TEXT NOT NULL DEFAULT '',
	baseline_model TEXT NOT NULL DEFAULT '',
	baseline_latency_ms INTEGER NOT NULL DEFAULT 0,
	baseline_tokens INTEGER NOT NULL DEFAULT 0,
	outcome TEXT NOT NULL DEFAULT 'pass',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_golden_eval_created ON golden_eval_tasks(created_at DESC);
`

func Open(path string) (*Store, error) {
	dsn := path
	if path != "" && path != ":memory:" && !strings.Contains(path, "_pragma=") {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		dsn = path + sep + "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	if err := runMigrations(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}
	return &Store{db: db}, nil
}

// runMigrations applies numbered PRAGMA user_version migrations idempotently without discarding SQLite errors.
func runMigrations(db *sql.DB) error {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	type columnMigration struct {
		version int
		table   string
		column  string
		ddl     string
	}
	migrations := []columnMigration{
		{1, "meetings", "rrule", `ALTER TABLE meetings ADD COLUMN rrule TEXT NOT NULL DEFAULT ''`},
		{2, "meetings", "bot_id", `ALTER TABLE meetings ADD COLUMN bot_id TEXT NOT NULL DEFAULT ''`},
		{3, "meeting_artifacts", "compiled_at", `ALTER TABLE meeting_artifacts ADD COLUMN compiled_at TEXT NOT NULL DEFAULT ''`},
		{4, "meeting_artifacts", "audio_transcribed_at", `ALTER TABLE meeting_artifacts ADD COLUMN audio_transcribed_at TEXT NOT NULL DEFAULT ''`},
		{5, "approvals", "decision_reason", `ALTER TABLE approvals ADD COLUMN decision_reason TEXT NOT NULL DEFAULT ''`},
		{6, "audio_ingests", "owner_user_id", `ALTER TABLE audio_ingests ADD COLUMN owner_user_id INTEGER NOT NULL DEFAULT 0`},
		{7, "audio_ingests", "visibility", `ALTER TABLE audio_ingests ADD COLUMN visibility TEXT NOT NULL DEFAULT 'uploader_only'`},
		{8, "audio_ingests", "raw_purged_at", `ALTER TABLE audio_ingests ADD COLUMN raw_purged_at TEXT NOT NULL DEFAULT ''`},
		{9, "audio_ingests", "exported_at", `ALTER TABLE audio_ingests ADD COLUMN exported_at TEXT NOT NULL DEFAULT ''`},
		{10, "meeting_artifacts", "source_kind", `ALTER TABLE meeting_artifacts ADD COLUMN source_kind TEXT NOT NULL DEFAULT 'recall'`},
		{11, "meeting_artifacts", "owner_user_id", `ALTER TABLE meeting_artifacts ADD COLUMN owner_user_id INTEGER NOT NULL DEFAULT 0`},
		{12, "meeting_artifacts", "attendee_emails_json", `ALTER TABLE meeting_artifacts ADD COLUMN attendee_emails_json TEXT NOT NULL DEFAULT '[]'`},
		{13, "meeting_artifacts", "visibility", `ALTER TABLE meeting_artifacts ADD COLUMN visibility TEXT NOT NULL DEFAULT 'attendees_only'`},
		{14, "meeting_artifacts", "raw_expires_at", `ALTER TABLE meeting_artifacts ADD COLUMN raw_expires_at TEXT NOT NULL DEFAULT ''`},
		{15, "meeting_artifacts", "raw_purged_at", `ALTER TABLE meeting_artifacts ADD COLUMN raw_purged_at TEXT NOT NULL DEFAULT ''`},
		{16, "meeting_artifacts", "exported_at", `ALTER TABLE meeting_artifacts ADD COLUMN exported_at TEXT NOT NULL DEFAULT ''`},
		{17, "goals", "run_after", `ALTER TABLE goals ADD COLUMN run_after TEXT NOT NULL DEFAULT ''`},
		{18, "goals", "wait_condition", `ALTER TABLE goals ADD COLUMN wait_condition TEXT NOT NULL DEFAULT ''`},
		{19, "goals", "source_ref", `ALTER TABLE goals ADD COLUMN source_ref TEXT NOT NULL DEFAULT ''`},
		{20, "trajectories", "agent_role", `ALTER TABLE trajectories ADD COLUMN agent_role TEXT NOT NULL DEFAULT ''`},
		{21, "meeting_artifacts", "keyframes_json", `ALTER TABLE meeting_artifacts ADD COLUMN keyframes_json TEXT NOT NULL DEFAULT '[]'`},
		{22, "meeting_artifacts", "keyframes_extracted_at", `ALTER TABLE meeting_artifacts ADD COLUMN keyframes_extracted_at TEXT NOT NULL DEFAULT ''`},
	}
	for _, m := range migrations {
		if version >= m.version {
			continue
		}
		exists, err := hasColumn(db, m.table, m.column)
		if err != nil {
			return fmt.Errorf("check %s.%s: %w", m.table, m.column, err)
		}
		if !exists {
			if _, err := db.Exec(m.ddl); err != nil {
				return fmt.Errorf("migration v%d (%s.%s): %w", m.version, m.table, m.column, err)
			}
		}
		if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, m.version)); err != nil {
			return fmt.Errorf("set user_version=%d: %w", m.version, err)
		}
		version = m.version
	}
	return nil
}

func hasColumn(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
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

// BackupToFile creates a consistent, online SQLite snapshot at destPath using VACUUM INTO
// without stopping live WAL readers or writers.
func (s *Store) BackupToFile(ctx context.Context, destPath string) error {
	if destPath == "" {
		return errors.New("store: backup path is required")
	}
	_, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, destPath)
	return err
}

// HistorySearchRequest scopes a keyword search across GhostTeam's internal SQLite chat history,
