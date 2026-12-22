package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/mcp"
)

type Tier string

const (
	TierPilotAdmin     Tier = "pilot_admin"
	TierProactivePilot Tier = "proactive_pilot"
	TierVerifiedIn     Tier = "verified_inbound"
	TierSponsorOnly    Tier = "sponsor_only"
	TierNeverDM        Tier = "never_dm_observer_only"
)

const (
	ModeSilentObserverOnly = "silent_observer_only"
	ModeApprovalGatedPost  = "approval_gated_post"

	UnscheduledAudioQuarantine = "quarantine"
	UnscheduledAudioAskAdmin   = "ask_admin"
	UnscheduledAudioIgnore     = "ignore"

	EditorialGateOff     = "off"
	EditorialGateShadow  = "shadow"
	EditorialGateEnforce = "enforce"
)

type Whitelist struct {
	TeamID                               string               `json:"team_id"`
	BotHandle                            string               `json:"bot_handle"`
	EmailAddress                         string               `json:"email_address"`
	GhostbookURL                         string               `json:"ghostbook_url"`
	AllowedEmailDomains                  []string             `json:"allowed_email_domains"`
	MaxProactiveDMPerDay                 int                  `json:"max_proactive_dm_per_user_per_day"`
	MaxTelegramChars                     int                  `json:"max_telegram_chars"`
	MaxDirectReplyChars                  int                  `json:"max_direct_reply_chars,omitempty"`
	MaxEmailSummaryChars                 int                  `json:"max_email_summary_chars"`
	DailyEnrichmentBudget                float64              `json:"daily_enrichment_budget_usd"`
	OutreachImportanceThreshold          float64              `json:"outreach_importance_threshold,omitempty"`
	AutoPatchMasterBook                  bool                 `json:"auto_patch_master_book,omitempty"`
	AutoSendWorkingLevelDMs              bool                 `json:"auto_send_working_level_dms,omitempty"`
	AutoSendMeetingDebriefEmails         bool                 `json:"auto_send_meeting_debrief_emails,omitempty"`
	AutoSendExternalMeetingDebriefEmails bool                 `json:"auto_send_external_meeting_debrief_emails,omitempty"`
	GroupOnlyOutreach                    bool                 `json:"group_only_outreach,omitempty"`
	EnableAutonomousGoalLoops            bool                 `json:"enable_autonomous_goal_loops,omitempty"`
	UnscheduledAudioMode                 string               `json:"unscheduled_audio_mode,omitempty"`
	RawMediaRetentionDays                int                  `json:"raw_media_retention_days,omitempty"`
	EnableMeetingVideoScreenshots        bool                 `json:"enable_meeting_video_screenshots,omitempty"`
	MaxMeetingVideoKeyframes             int                  `json:"max_meeting_video_keyframes,omitempty"`
	EditorialPersonaGateMode             string               `json:"editorial_persona_gate_mode,omitempty"`
	SelfImproveRepos                     []string             `json:"self_improve_repos,omitempty"`
	ProductIntakeRepos                   []string             `json:"product_intake_repos,omitempty"`
	GitHubIssueRepos                     []string             `json:"github_issue_repos,omitempty"`
	GitHubIssuePollMinutes               int                  `json:"github_issue_poll_minutes,omitempty"`
	GitHubIssueTriggerLabel              string               `json:"github_issue_trigger_label,omitempty"`
	GitHubIssueAutoDispatchAll           bool                 `json:"github_issue_auto_dispatch_all,omitempty"`
	GitHubIssueTrustedAuthors            []string             `json:"github_issue_trusted_authors,omitempty"`
	GitHubIssueExternalMaxPerDay         int                  `json:"github_issue_external_max_per_day,omitempty"`
	GitHubIssueProposalLabel             string               `json:"github_issue_proposal_label,omitempty"`
	GitHubIssuePlanLabel                 string               `json:"github_issue_plan_label,omitempty"`
	GitHubIssueMaxProposalsPerDay        int                  `json:"github_issue_max_proposals_per_day,omitempty"`
	GitHubIssueProposalStaleDays         int                  `json:"github_issue_proposal_stale_days,omitempty"`
	GitHubIssueHumanStaleDays            int                  `json:"github_issue_human_stale_days,omitempty"`
	CodebaseAuditIntervalDays            int                  `json:"codebase_audit_interval_days,omitempty"`
	MonitoredServices                    []MonitoredService   `json:"monitored_services,omitempty"`
	ReleaseWatches                       []ReleaseWatchConfig `json:"release_watches,omitempty"`
	PRPreviewConfigs                     []PRPreviewConfig    `json:"pr_preview_configs,omitempty"`
	SelfImproveIntervalHours             int                  `json:"self_improve_interval_hours,omitempty"`
	SelfImproveMaxPRsPerDay              int                  `json:"self_improve_max_prs_per_day,omitempty"`
	SelfImproveMinScore                  float64              `json:"self_improve_min_score,omitempty"`
	SelfImproveRequireApproval           bool                 `json:"self_improve_require_approval,omitempty"`
	PRCommitAuthor                       string               `json:"pr_commit_author,omitempty"`
	PRCoAuthor                           string               `json:"pr_co_author,omitempty"`
	PRReviewers                          []string             `json:"pr_reviewers,omitempty"`
	PRGeminiCodeAssist                   bool                 `json:"pr_gemini_code_assist,omitempty"`
	DomainInvariants                     []DomainInvariant    `json:"domain_invariants,omitempty"`
	SilentGroupChats                     []SilentGroupChat    `json:"silent_group_chats"`
	ApprovalGatedGroups                  []GroupChat          `json:"approval_gated_groups,omitempty"`
	MCPServers                           []mcp.ServerConfig   `json:"mcp_servers,omitempty"`
	Users                                []User               `json:"users"`
	InitialGaps                          []GapSeed            `json:"initial_gaps"`
	usersByTelegramID                    map[int64]User
	usersByEmail                         map[string]User
	silentChatsByID                      map[int64]SilentGroupChat
	approvalGroupsByID                   map[int64]GroupChat
	allowedDomainsIndex                  map[string]struct{}
}

// DomainInvariant defines an organization-specific architectural, regulatory, or policy guardrail
// enforced fail-closed by HeuristicGate, DecisionGate, and autonomous self-improvement reviews.
type DomainInvariant struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Rule           string   `json:"rule"`
	TriggerPhrases []string `json:"trigger_phrases,omitempty"`
}

// PRPreviewConfig enables ephemeral per-PR Cloud Run tagged previews for UI-facing repositories.
type PRPreviewConfig struct {
	Repo            string   `json:"repo"`
	CloudRunService string   `json:"cloud_run_service"`
	GCPProject      string   `json:"gcp_project,omitempty"`
	Region          string   `json:"region,omitempty"`
	ArtifactRepo    string   `json:"artifact_repo"`
	Public          bool     `json:"public,omitempty"`
	ContainerPort   int      `json:"container_port,omitempty"`
	ContainerArgs   []string `json:"container_args,omitempty"`
	UIPathPrefixes  []string `json:"ui_path_prefixes,omitempty"`
	PreviewRoutes   []string `json:"preview_routes,omitempty"`
}

// ReleaseWatchConfig configures read-only shadow soak telemetry, scrubbed shadow log inspection,
// and production promotion readiness monitoring for a two-channel repository.
type ReleaseWatchConfig struct {
	Name                  string `json:"name"`
	Repo                  string `json:"repo"`
	TelemetryGCSURI       string `json:"telemetry_gcs_uri"`
	ProdHealthURL         string `json:"prod_health_url,omitempty"`
	PreviewURL            string `json:"preview_url,omitempty"`
	ReleaseAnnounceChatID int64  `json:"release_announce_chat_id,omitempty"`
	MinSoakHours          int    `json:"min_soak_hours,omitempty"`
	MaxRecentErrors       int    `json:"max_recent_errors,omitempty"`
	AllowApprovalPromote  bool   `json:"allow_approval_promote,omitempty"`
	AutoPromote           bool   `json:"auto_promote,omitempty"`
}

// MonitoredService configures read-only health, telemetry, and optional Cloud Logging observability
// for a companion daemon or application repository (such as GhostBook or a prototype app).
type MonitoredService struct {
	Name            string `json:"name"`
	Repo            string `json:"repo"`
	HealthURL       string `json:"health_url,omitempty"`
	TelemetryURL    string `json:"telemetry_url,omitempty"`
	AuthTokenEnv    string `json:"auth_token_env,omitempty"`
	CloudRunService string `json:"cloud_run_service,omitempty"`
	GCPProject      string `json:"gcp_project,omitempty"`
	LogFilter       string `json:"log_filter,omitempty"`
}

type SilentGroupChat struct {
	ChatID int64  `json:"chat_id"`
	Name   string `json:"name"`
	Mode   string `json:"mode"`
}

// GroupChat configures a Telegram group where GhostTeam may post ONLY after explicit pilot_admin approval
// unless AutoPostMeetingRecaps is explicitly enabled for completed team meeting debriefs.
type GroupChat struct {
	ChatID                int64  `json:"chat_id"`
	Name                  string `json:"name"`
	Mode                  string `json:"mode"`
	Audience              string `json:"audience,omitempty"`
	AutoPostMeetingRecaps bool   `json:"auto_post_meeting_recaps,omitempty"`
}

type User struct {
	TelegramID           int64    `json:"telegram_id"`
	Handle               string   `json:"handle"`
	DisplayName          string   `json:"display_name"`
	Honorific            string   `json:"honorific"`
	Emails               []string `json:"emails"`
	Tier                 Tier     `json:"tier"`
	Timezone             string   `json:"timezone"`
	RequireAdminApproval bool     `json:"require_admin_approval"`
	Role                 string   `json:"role,omitempty"`
	Background           string   `json:"background,omitempty"`
	LinkedInURL          string   `json:"linkedin_url,omitempty"`
	Interests            []string `json:"interests,omitempty"`
	Notes                string   `json:"notes,omitempty"`
}

type GapSeed struct {
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	Chapter  string  `json:"chapter"`
	Owners   []int64 `json:"owners"`
	Question string  `json:"question"`
}

func LoadWhitelist(path string) (*Whitelist, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read whitelist %q: %w", path, err)
	}
	var w Whitelist
	if err := json.Unmarshal(data, &w); err != nil {
		return nil, fmt.Errorf("parse whitelist %q: %w", path, err)
	}
	if err := w.Validate(); err != nil {
		return nil, err
	}
	return &w, nil
}

func (w *Whitelist) Validate() error {
	if strings.TrimSpace(w.TeamID) == "" {
		return errors.New("whitelist: team_id is required")
	}
	if strings.TrimSpace(w.BotHandle) == "" {
		return errors.New("whitelist: bot_handle is required")
	}
	if strings.TrimSpace(w.EmailAddress) == "" {
		return errors.New("whitelist: email_address is required")
	}
	if strings.TrimSpace(w.GhostbookURL) == "" {
		return errors.New("whitelist: ghostbook_url is required")
	}
	if w.MaxProactiveDMPerDay <= 0 {
		w.MaxProactiveDMPerDay = 1
	}
	if w.MaxTelegramChars <= 0 {
		w.MaxTelegramChars = 200
	}
	if w.MaxDirectReplyChars <= 0 {
		w.MaxDirectReplyChars = 1200
	}
	if w.MaxEmailSummaryChars <= 0 {
		w.MaxEmailSummaryChars = 300
	}
	if w.DailyEnrichmentBudget <= 0 {
		w.DailyEnrichmentBudget = 15.0
	}
	if w.OutreachImportanceThreshold <= 0 || w.OutreachImportanceThreshold > 1.0 {
		w.OutreachImportanceThreshold = 0.90
	}
	if w.RawMediaRetentionDays <= 0 {
		w.RawMediaRetentionDays = 30
	}
	w.UnscheduledAudioMode = strings.ToLower(strings.TrimSpace(w.UnscheduledAudioMode))
	if w.UnscheduledAudioMode == "" {
		w.UnscheduledAudioMode = UnscheduledAudioQuarantine
	}
	switch w.UnscheduledAudioMode {
	case UnscheduledAudioQuarantine, UnscheduledAudioAskAdmin, UnscheduledAudioIgnore:
	default:
		return fmt.Errorf("whitelist: invalid unscheduled_audio_mode %q", w.UnscheduledAudioMode)
	}
	w.EditorialPersonaGateMode = strings.ToLower(strings.TrimSpace(w.EditorialPersonaGateMode))
	if w.EditorialPersonaGateMode == "" {
		w.EditorialPersonaGateMode = EditorialGateOff
	}
	switch w.EditorialPersonaGateMode {
	case EditorialGateOff, EditorialGateShadow, EditorialGateEnforce:
	default:
		return fmt.Errorf("whitelist: invalid editorial_persona_gate_mode %q", w.EditorialPersonaGateMode)
	}

	w.allowedDomainsIndex = make(map[string]struct{}, len(w.AllowedEmailDomains))
	for _, d := range w.AllowedEmailDomains {
		norm := strings.ToLower(strings.TrimSpace(d))
		if norm == "" {
			continue
		}
		w.allowedDomainsIndex[norm] = struct{}{}
	}
	if len(w.allowedDomainsIndex) == 0 {
		return errors.New("whitelist: at least one allowed_email_domains entry is required")
	}

	w.silentChatsByID = make(map[int64]SilentGroupChat, len(w.SilentGroupChats))
	for _, g := range w.SilentGroupChats {
		if g.ChatID >= 0 {
			return fmt.Errorf("whitelist: silent group chat %q must have negative chat_id, got %d", g.Name, g.ChatID)
		}
		if g.Mode != ModeSilentObserverOnly {
			return fmt.Errorf("whitelist: silent group chat %d must have mode %q, got %q", g.ChatID, ModeSilentObserverOnly, g.Mode)
		}
		if _, dup := w.silentChatsByID[g.ChatID]; dup {
			return fmt.Errorf("whitelist: duplicate silent group chat_id %d", g.ChatID)
		}
		w.silentChatsByID[g.ChatID] = g
	}

	w.approvalGroupsByID = make(map[int64]GroupChat, len(w.ApprovalGatedGroups))
	for _, g := range w.ApprovalGatedGroups {
		if g.ChatID >= 0 {
			return fmt.Errorf("whitelist: approval_gated group chat %q must have negative chat_id, got %d", g.Name, g.ChatID)
		}
		if g.Mode != ModeApprovalGatedPost {
			return fmt.Errorf("whitelist: approval_gated group chat %d must have mode %q, got %q", g.ChatID, ModeApprovalGatedPost, g.Mode)
		}
		if _, inSilent := w.silentChatsByID[g.ChatID]; inSilent {
			return fmt.Errorf("whitelist: group chat %d cannot be in both silent_group_chats and approval_gated_groups", g.ChatID)
		}
		if _, dup := w.approvalGroupsByID[g.ChatID]; dup {
			return fmt.Errorf("whitelist: duplicate approval_gated group chat_id %d", g.ChatID)
		}
		w.approvalGroupsByID[g.ChatID] = g
	}

	w.usersByTelegramID = make(map[int64]User, len(w.Users))
	w.usersByEmail = make(map[string]User)
	adminCount := 0
	for i := range w.Users {
		u := w.Users[i]
		if u.TelegramID <= 0 {
			return fmt.Errorf("whitelist: user %q must have positive telegram_id", u.DisplayName)
		}
		if _, dup := w.usersByTelegramID[u.TelegramID]; dup {
			return fmt.Errorf("whitelist: duplicate telegram_id %d", u.TelegramID)
		}
		switch u.Tier {
		case TierPilotAdmin:
			adminCount++
		case TierProactivePilot, TierVerifiedIn, TierSponsorOnly, TierNeverDM:
		default:
			return fmt.Errorf("whitelist: user %d has invalid tier %q", u.TelegramID, u.Tier)
		}
		tz := u.Timezone
		if tz == "" {
			tz = "UTC"
		}
		if _, err := time.LoadLocation(tz); err != nil {
			return fmt.Errorf("whitelist: user %d invalid timezone %q: %w", u.TelegramID, tz, err)
		}
		u.Timezone = tz
		w.Users[i].Timezone = tz
		w.usersByTelegramID[u.TelegramID] = u
		for _, em := range u.Emails {
			norm := strings.ToLower(strings.TrimSpace(em))
			if norm != "" {
				if prev, dup := w.usersByEmail[norm]; dup && prev.TelegramID != u.TelegramID {
					return fmt.Errorf("whitelist: duplicate email %q across users %d and %d", norm, prev.TelegramID, u.TelegramID)
				}
				w.usersByEmail[norm] = u
			}
		}
	}
	if adminCount == 0 {
		return errors.New("whitelist: at least one pilot_admin user is required")
	}

	seenGaps := make(map[string]struct{}, len(w.InitialGaps))
	for _, gap := range w.InitialGaps {
		if strings.TrimSpace(gap.ID) == "" {
			return errors.New("whitelist: initial_gaps entry missing id")
		}
		if _, dup := seenGaps[gap.ID]; dup {
			return fmt.Errorf("whitelist: duplicate initial_gap id %q", gap.ID)
		}
		seenGaps[gap.ID] = struct{}{}
	}
	return nil
}

func (w *Whitelist) LookupUser(telegramID int64) (User, bool) {
	u, ok := w.usersByTelegramID[telegramID]
	return u, ok
}

func (w *Whitelist) LookupEmail(email string) (User, bool) {
	u, ok := w.usersByEmail[strings.ToLower(strings.TrimSpace(email))]
	return u, ok
}

func (w *Whitelist) IsSilentGroup(chatID int64) bool {
	_, ok := w.silentChatsByID[chatID]
	return ok
}

func (w *Whitelist) LookupSilentGroup(chatID int64) (SilentGroupChat, bool) {
	g, ok := w.silentChatsByID[chatID]
	return g, ok
}

func (w *Whitelist) LookupApprovalGroup(chatID int64) (GroupChat, bool) {
	g, ok := w.approvalGroupsByID[chatID]
	return g, ok
}

func (w *Whitelist) ApprovalGroups() []GroupChat {
	out := make([]GroupChat, len(w.ApprovalGatedGroups))
	copy(out, w.ApprovalGatedGroups)
	return out
}

func (w *Whitelist) IsAllowedEmailDomain(email string) bool {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(email)), "@")
	if len(parts) != 2 || parts[1] == "" {
		return false
	}
	_, ok := w.allowedDomainsIndex[parts[1]]
	return ok
}

func (w *Whitelist) AdminUsers() []User {
	var admins []User
	for _, u := range w.Users {
		if u.Tier == TierPilotAdmin {
			admins = append(admins, u)
		}
	}
	return admins
}

const (
	DefaultMaxMeetingVideoKeyframes = 12
	HardMaxMeetingVideoKeyframes    = 24
)

// EffectiveMaxMeetingVideoKeyframes returns the bounded keyframe cap (default 12, hard cap 24).
func (w *Whitelist) EffectiveMaxMeetingVideoKeyframes() int {
	if w == nil || w.MaxMeetingVideoKeyframes <= 0 {
		return DefaultMaxMeetingVideoKeyframes
	}
	if w.MaxMeetingVideoKeyframes > HardMaxMeetingVideoKeyframes {
		return HardMaxMeetingVideoKeyframes
	}
	return w.MaxMeetingVideoKeyframes
}
