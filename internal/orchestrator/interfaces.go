package orchestrator

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/email"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/observability"
	"github.com/wjkoh/ghostteam/internal/persona"
	"github.com/wjkoh/ghostteam/internal/store"
)

type ContradictionCheck struct {
	Conflict bool
	Reason   string
}

type DecisionGate interface {
	CheckContradiction(ctx context.Context, chapter, text string) (ContradictionCheck, error)
}

// RelevanceScorer is an optional extension of DecisionGate that computes calibrated 0..1 relevance
// scores (e.g. via gemini-decision-2 with zero output tokens) for interest-matched team notifications.
type RelevanceScorer interface {
	ScoreInterestRelevance(ctx context.Context, userName, roleProfile string, interests []string, eventSummary string) (float64, error)
}

// OutreachImportanceScorer evaluates whether a proposed proactive DM or group post is high-signal and
// critically important enough to interrupt busy teammates (implemented via gemini-decision-2 /decisions).
type OutreachImportanceScorer interface {
	ScoreOutreachImportance(ctx context.Context, kind, targetLabel, roleProfile, title, content string) (float64, error)
}

// AudioQuarantineScores holds calibrated 0..1 probabilities from gemini-decision-2 for unscheduled audio triage.
type AudioQuarantineScores struct {
	ProjectRelevant  float64 `json:"project_relevant"`
	ConfidentialExec float64 `json:"confidential_exec"`
	PersonalPrivate  float64 `json:"personal_private"`
	SafeForTeamBook  float64 `json:"safe_for_team_book"`
}

// AudioQuarantineClassifier scores an ephemeral unscheduled transcript across four fail-closed safety axes.
type AudioQuarantineClassifier interface {
	ClassifyAudioQuarantine(ctx context.Context, transcript string) (AudioQuarantineScores, error)
}

// QuarantineSanitizer extracts strictly sanitized, speaker-neutral team takeaways from a mixed recording,
// stripping confidential executive quotes, personnel/HR items, and private remarks.
type QuarantineSanitizer interface {
	SanitizeQuarantineTranscript(ctx context.Context, title, transcript string) (string, error)
}

type DMReplyRequest struct {
	UserName         string
	Honorific        string
	Message          string
	TicketsSummary   string
	MeetingsSummary  string
	GhostbookContext string
	GhostbookURL     string
}

// MeetingVideoKeyframe represents a deduplicated scene-change JPEG frame extracted by Cloud Run.
type MeetingVideoKeyframe struct {
	GCSURI       string  `json:"gcs_uri"`
	TimestampSec float64 `json:"timestamp_sec"`
	Label        string  `json:"label,omitempty"`
}

type MeetingSummaryRequest struct {
	Title        string
	BotID        string
	Participants []string
	Transcript   string
	ChatMessages []store.MeetingChatMessage
	AudioSaved   bool
	AudioBytes   int64
	GhostbookURL string
	Keyframes    []MeetingVideoKeyframe
}

type MeetingAudioRequest struct {
	BotID            string
	Title            string
	Participants     []string
	RecallTranscript string
	BookTOC          string
	AudioPath        string
	AudioBytes       []byte
	AudioGCSURI      string
	PriorContext     string
	MimeType         string
}

// MeetingAudioTranscriber is an optional extension of Synthesizer that ingests raw meeting MP3 audio
// directly into Gemini (inlineData for short calls, GCS fileData for long calls) for maximum accuracy.
type MeetingAudioTranscriber interface {
	TranscribeMeetingAudio(ctx context.Context, req MeetingAudioRequest) (string, error)
}

// MeetingAudioUploader optionally uploads a raw MP3 to GCS so Cloud Run audio_slice can split very long calls.
type MeetingAudioUploader interface {
	UploadMeetingAudio(ctx context.Context, botID, mimeType string, data []byte) (string, error)
}

// CloudRunResultWaiter optionally polls GCS for a dispatched Cloud Run job's JSON manifest (used by audio_slice fallback).
type CloudRunResultWaiter interface {
	ResultBucket() string
	WaitForResult(ctx context.Context, gsURI string, pollInterval, timeout time.Duration) ([]byte, error)
}

// CloudRunResultReader optionally performs a single non-blocking read of a dispatched Cloud Run job's GCS result object.
type CloudRunResultReader interface {
	ReadGCSResult(ctx context.Context, gsURI string) ([]byte, error)
}

// GCSObjectUploader optionally uploads backup artifacts to the team's private GCS bucket.
type GCSObjectUploader interface {
	UploadGCSObject(ctx context.Context, objectPath, contentType string, data []byte) (string, error)
}

type OutreachDraftRequest struct {
	RecipientName      string
	Honorific          string
	SeniorityNote      string
	CurrentTime        string
	UpcomingMeetings   string
	TicketTitle        string
	TicketQuestion     string
	Chapter            string
	GhostbookContext   string
	ScoutFindings      string
	RecentMeetings     string
	AdminFeedback      string
	ExtraGuidance      string
	Purpose            string // "" (default gap question) | "interest_share" (proactive personalized update)
	RecipientInterests []string
	ShareLink          string
}

type OutreachDraftResult struct {
	Message   string   `json:"message"`
	Rationale string   `json:"rationale,omitempty"`
	Options   []string `json:"options"`
}

// ProactiveDMMeta stores the fixed one-tap Telegram inline button options and personalized rationale for a proactive_dm approval.
type ProactiveDMMeta struct {
	Options        []string `json:"options,omitempty"`
	Rationale      string   `json:"rationale,omitempty"`
	RelevanceScore float64  `json:"relevance_score,omitempty"`
	SourceKind     string   `json:"source_kind,omitempty"`
	ShareTitle     string   `json:"share_title,omitempty"`
	ShareLink      string   `json:"share_link,omitempty"`
}

// GroupPostMeta stores the target group metadata and routing rationale for an approval-gated group_post approval.
type GroupPostMeta struct {
	GroupName       string   `json:"group_name,omitempty"`
	Rationale       string   `json:"rationale,omitempty"`
	ImportanceScore float64  `json:"importance_score,omitempty"`
	SourceKind      string   `json:"source_kind,omitempty"`
	ShareTitle      string   `json:"share_title,omitempty"`
	ShareLink       string   `json:"share_link,omitempty"`
	AttachmentPaths []string `json:"attachment_paths,omitempty"`
}

// GroupRouteRequest asks the synthesizer to pick the single best approval-gated Telegram group (or 0 for none)
// and draft a clean group update with routing rationale.
type GroupRouteRequest struct {
	SourceKind    string
	Title         string
	Participants  []string
	Summary       string
	LinkURL       string
	Groups        []config.GroupChat
	GroupMembers  map[int64][]string
	ExtraGuidance string
}

// GroupRouteResult carries the recommended Telegram group chat ID, routing rationale, and group-ready message.
type GroupRouteResult struct {
	ChatID    int64  `json:"chat_id"`
	Rationale string `json:"rationale"`
	Message   string `json:"message"`
}

// GroupRecapRouter is an optional synthesizer capability that selects the right group chat per meeting or release.
type GroupRecapRouter interface {
	RouteGroupRecap(ctx context.Context, req GroupRouteRequest, maxChars int) (GroupRouteResult, error)
}

// AttachmentAnalyzer is an optional multimodal capability that extracts factual content from PDFs, images, and media attachments.
type AttachmentAnalyzer interface {
	AnalyzeAttachment(ctx context.Context, data []byte, mimeType, fileName, caption string) (string, error)
}

// URLFetcher retrieves readable plain text from public http(s) URLs shared in Telegram group chats.
type URLFetcher interface {
	FetchURL(ctx context.Context, rawURL string) (string, error)
}

type Synthesizer interface {
	SummarizeEmail(ctx context.Context, msg email.InboundEmail, maxChars int) (string, error)
	SummarizeMeeting(ctx context.Context, req MeetingSummaryRequest, maxChars int) (string, error)
	DraftOutreach(ctx context.Context, req OutreachDraftRequest, maxChars int) (OutreachDraftResult, error)
	TranscribeVoice(ctx context.Context, audio []byte, mimeType string) (string, error)
	ReplyDM(ctx context.Context, req DMReplyRequest, maxChars int) (string, error)
}

type HeuristicGate struct {
	Invariants []config.DomainInvariant
}

func (g HeuristicGate) CheckContradiction(_ context.Context, _, text string) (ContradictionCheck, error) {
	lower := strings.ToLower(text)
	if len(g.Invariants) > 0 {
		for _, inv := range g.Invariants {
			for _, tr := range inv.TriggerPhrases {
				needle := strings.ToLower(strings.TrimSpace(tr))
				if needle != "" && strings.Contains(lower, needle) {
					label := strings.TrimSpace(inv.Name)
					if label == "" {
						label = strings.TrimSpace(inv.ID)
					}
					if label == "" {
						label = "configured domain invariant"
					}
					return ContradictionCheck{
						Conflict: true,
						Reason:   fmt.Sprintf("domain invariant conflict detected (%s)", label),
					}, nil
				}
			}
		}
		return ContradictionCheck{Conflict: false}, nil
	}
	triggers := []string{
		"bypass authentication",
		"disable approval gate",
		"custody required",
		"advisory license required",
		"cannot wire directly",
	}
	for _, tr := range triggers {
		if strings.Contains(lower, tr) {
			return ContradictionCheck{
				Conflict: true,
				Reason:   "potential policy or architectural invariant conflict detected",
			}, nil
		}
	}
	return ContradictionCheck{Conflict: false}, nil
}

type TemplateSynthesizer struct {
	BookURL string
}

func (s TemplateSynthesizer) SummarizeEmail(_ context.Context, msg email.InboundEmail, maxChars int) (string, error) {
	subj := strings.TrimSpace(msg.Subject)
	if subj == "" {
		subj = "Forwarded Document"
	}
	summary := fmt.Sprintf("1) Received: %s\n2) Logged with %d attachment(s) for verification.\n3) Full record: %s", subj, len(msg.Attachments), s.BookURL)
	return truncateRunes(summary, maxChars), nil
}

func (TemplateSynthesizer) TranscribeVoice(_ context.Context, audio []byte, mimeType string) (string, error) {
	if strings.TrimSpace(mimeType) == "" {
		mimeType = "audio/ogg"
	}
	return fmt.Sprintf("Voice note captured (%d bytes, %s).", len(audio), mimeType), nil
}

func (s TemplateSynthesizer) ReplyDM(_ context.Context, req DMReplyRequest, maxChars int) (string, error) {
	url := req.GhostbookURL
	if url == "" {
		url = s.BookURL
	}
	return truncateRunes(fmt.Sprintf("Recorded. Full context log: %s", url), maxChars), nil
}

func (s TemplateSynthesizer) DraftOutreach(_ context.Context, req OutreachDraftRequest, maxChars int) (OutreachDraftResult, error) {
	prefix := strings.TrimSpace(req.Honorific)
	if prefix == "" {
		prefix = strings.TrimSpace(req.RecipientName)
	}
	msg := fmt.Sprintf("%s, %s", prefix, strings.TrimSpace(req.TicketQuestion))
	return OutreachDraftResult{
		Message: truncateRunes(strings.TrimSpace(msg), maxChars),
		Options: []string{"확인 완료", "추가 확인 필요"},
	}, nil
}

func (s TemplateSynthesizer) SummarizeMeeting(_ context.Context, req MeetingSummaryRequest, maxChars int) (string, error) {
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "Meeting " + req.BotID
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<b>Meeting Captured · %s</b>\n", html.EscapeString(title))
	if len(req.Participants) > 0 {
		fmt.Fprintf(&b, "• Participants: %s\n", html.EscapeString(strings.Join(req.Participants, ", ")))
	}
	if req.AudioSaved {
		fmt.Fprintf(&b, "• Audio MP3 saved (%d KB)\n", (req.AudioBytes+1023)/1024)
	}
	if strings.TrimSpace(req.Transcript) != "" {
		fmt.Fprintf(&b, "• Transcript: %s\n", html.EscapeString(truncateRunes(strings.TrimSpace(req.Transcript), 400)))
	}
	if len(req.ChatMessages) > 0 {
		fmt.Fprintf(&b, "• In-meeting chat messages captured: %d\n", len(req.ChatMessages))
	}
	return truncateRunes(strings.TrimSpace(b.String()), maxChars), nil
}

// CompileKnowledgeRequest supplies raw meeting, email, or Scout material to the high-thinking Knowledge Compiler.
type CompileKnowledgeRequest struct {
	SourceKind         string
	SourceRef          string
	Title              string
	EventDate          string
	Participants       []string
	RawContent         string
	BookTOC            string
	StyleGuide         string
	RecentBriefing     string
	RelatedBookContext string
	TicketsSummary     string
	ExistingDrafts     string
	GhostbookURL       string
}

// ChapterCreateProposal creates a new standalone chapter (for example a dedicated Appendix G meeting briefing).
type ChapterCreateProposal struct {
	Slug       string `json:"slug"`
	Title      string `json:"title"`
	ParentSlug string `json:"parent_slug,omitempty"`
	PartTitle  string `json:"part_title,omitempty"`
	Risk       string `json:"risk"` // "low" | "high"
	Citation   string `json:"citation"`
	Summary    string `json:"summary"`
	Content    string `json:"content"`
	TicketID   string `json:"ticket_id,omitempty"`
}

// ChapterPatchProposal is a structured Master Book update emitted by the Knowledge Compiler.
type ChapterPatchProposal struct {
	Chapter  string `json:"chapter"`
	Risk     string `json:"risk"` // "low" | "high"
	Citation string `json:"citation"`
	OldText  string `json:"old_text,omitempty"`
	NewText  string `json:"new_text"`
	Summary  string `json:"summary"`
	TicketID string `json:"ticket_id,omitempty"`
}

// PrivateNoteProposal is a sensitive, early, or trivial insight routed strictly into GhostTeam private SQLite storage.
type PrivateNoteProposal struct {
	Sensitivity string `json:"sensitivity"` // "private_only" | "working_draft" | "candidate_for_book"
	ChapterHint string `json:"chapter_hint,omitempty"`
	Content     string `json:"content"`
}

// PromotedTask is a concrete, high-leverage next task routed to a specific sub-agent role.
type PromotedTask struct {
	Role        string `json:"role"` // "scout" | "builder" | "compiler" | "coordinator"
	Title       string `json:"title"`
	Description string `json:"description"`
	Priority    int    `json:"priority,omitempty"`
}

// OpinionConflictProposal captures a strategic disagreement between two stakeholders across meetings,
// DMs, or Master Book chapters that needs human mediation rather than silent overwriting.
type OpinionConflictProposal struct {
	Topic       string `json:"topic"`
	Chapter     string `json:"chapter"`
	PositionA   string `json:"position_a"`
	SourceA     string `json:"source_a"`
	UserA       string `json:"user_a,omitempty"`
	PositionB   string `json:"position_b"`
	SourceB     string `json:"source_b"`
	UserB       string `json:"user_b,omitempty"`
	Synthesis   string `json:"synthesis"`
	AskQuestion string `json:"ask_question,omitempty"`
}

// OpinionReconciliationMeta is persisted in Approval.MetadataJSON for opinion_reconciliation cards.
type OpinionReconciliationMeta struct {
	Topic       string `json:"topic"`
	Chapter     string `json:"chapter"`
	PositionA   string `json:"position_a"`
	SourceA     string `json:"source_a"`
	UserA       string `json:"user_a,omitempty"`
	PositionB   string `json:"position_b"`
	SourceB     string `json:"source_b"`
	UserB       string `json:"user_b,omitempty"`
	Synthesis   string `json:"synthesis"`
	AskQuestion string `json:"ask_question,omitempty"`
	SourceRef   string `json:"source_ref,omitempty"`
}

// OntologyBookClient is an optional extension of ghostbook.BookClient for querying
// GhostBook's knowledge graph and updating src/ONTOLOGY.json without breaking mocks
// or older GhostBook servers that do not expose ontology MCP tools.
type OntologyBookClient interface {
	QueryGraphTyped(ctx context.Context, req ghostbook.GraphQueryRequest) (ghostbook.GraphQueryResponse, error)
	UpdateOntologyTyped(ctx context.Context, req ghostbook.OntologyUpdateRequest) (ghostbook.OntologyUpdateResponse, error)
}

// OntologyUpdateProposal captures newly introduced entities, aliases, and directed relations
// extracted by the Knowledge Compiler for GhostBook's src/ONTOLOGY.json.
type OntologyUpdateProposal struct {
	EntityTypes   []string                     `json:"entity_types,omitempty"`
	RelationTypes []string                     `json:"relation_types,omitempty"`
	Entities      []ghostbook.OntologyEntity   `json:"entities,omitempty"`
	Relations     []ghostbook.OntologyRelation `json:"relations,omitempty"`
}

// CompilationResult classifies newly extracted intelligence into Master Book new chapters, chapter patches,
// private working notes, opinion conflicts, newly resolved tickets, promoted next tasks, and ontology updates.
type CompilationResult struct {
	NewChapters      []ChapterCreateProposal   `json:"new_chapters,omitempty"`
	BookPatches      []ChapterPatchProposal    `json:"book_patches"`
	PrivateNotes     []PrivateNoteProposal     `json:"private_notes"`
	OpinionConflicts []OpinionConflictProposal `json:"opinion_conflicts,omitempty"`
	ResolvedTickets  []string                  `json:"resolved_tickets,omitempty"`
	PromotedTasks    []PromotedTask            `json:"promoted_tasks,omitempty"`
	NewGoals         []string                  `json:"new_goals,omitempty"`
	OntologyUpdates  *OntologyUpdateProposal   `json:"ontology_updates,omitempty"`
}

// EditorialDraftRequest asks Pass 2 of the editorial Compiler to write pure native Markdown (never JSON-escaped)
// obeying STYLE_GUIDE and grounded in the full source material plus the live target chapter.
type EditorialDraftRequest struct {
	Mode             string // "new_chapter" | "chapter_patch" | "surgical_patch"
	Slug             string
	Title            string
	EventDate        string
	Participants     []string
	Summary          string
	Citation         string
	BookTOC          string
	StyleGuide       string
	RecentBriefing   string
	ExistingChapter  string
	RawContent       string
	DraftSeed        string
	RelatedLinks     []string
	RevisionFeedback string // Structured Round 1 blind auditor feedback for bounded revision pass
}

// BookAuditRequest supplies tailored evidence slices to the blind 2-persona editorial gate.
type BookAuditRequest struct {
	Mode            string // "new_chapter" | "chapter_patch" | "surgical_patch"
	Slug            string
	Title           string
	EventDate       string
	Participants    []string
	Summary         string
	Risk            string
	DraftMarkdown   string
	OldText         string
	RawContent      string
	StyleGuide      string
	BookTOC         string
	RecentBriefing  string
	ExistingChapter string
	PriorFixRound   int
}

// EditorialReviewPanel audits high-impact Master Book drafts across blind isolated editorial personas.
type EditorialReviewPanel interface {
	AuditBookDraft(ctx context.Context, req BookAuditRequest) (persona.Outcome, error)
}

// SurgicalPatchResult carries an in-place old_text -> new_text replacement grounded in a live chapter.
type SurgicalPatchResult struct {
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
}

// SurgicalPatchWriter is an optional extension of EditorialWriter that integrates new facts directly into
// existing tables or prose via exact old_text -> new_text replacements rather than stacking bottom subsections.
type SurgicalPatchWriter interface {
	DraftSurgicalPatch(ctx context.Context, req EditorialDraftRequest) (SurgicalPatchResult, error)
}

// EditorialWriter is an optional extension of KnowledgeCompiler that writes native Markdown in Pass 2
// after reading STYLE_GUIDE and the live target chapter.
type EditorialWriter interface {
	DraftChapterMarkdown(ctx context.Context, req EditorialDraftRequest) (string, error)
}

// KnowledgeCompiler abstracts the gemini-4-neon HIGH reasoning pass for hermetic offline testing.
type KnowledgeCompiler interface {
	CompileKnowledge(ctx context.Context, req CompileKnowledgeRequest) (CompilationResult, error)
}

// NoopCompiler is the deterministic offline fallback when Vertex AI is unconfigured.
type NoopCompiler struct{}

func (NoopCompiler) CompileKnowledge(_ context.Context, _ CompileKnowledgeRequest) (CompilationResult, error) {
	return CompilationResult{}, nil
}

type bookPatchMeta struct {
	Chapter  string `json:"chapter"`
	Citation string `json:"citation"`
	OldText  string `json:"old_text,omitempty"`
	NewText  string `json:"new_text"`
	Summary  string `json:"summary"`
	TicketID string `json:"ticket_id,omitempty"`
}

// CompileSummary reports the outcome of a Knowledge Compiler pass.
type CompileSummary struct {
	AutoPatched      int
	QueuedPatches    int
	HaltedPatches    int
	PrivateNotes     int
	OpinionConflicts int
	ResolvedTickets  int
	NewGoals         int
	OntologyUpdated  bool
	UpdatedChapters  []string
	UpdatedLinks     []string
}

// CompileMeta bundles source metadata (including real event date and participant roster) for CompileAndApplyWithMeta.
type CompileMeta struct {
	SourceKind   string
	SourceRef    string
	OwnerUserID  int64
	Title        string
	EventTime    time.Time
	Participants []string
	RawContent   string
}

// SelfImproveDiscoveryRequest provides fresh, change-triggered evidence to the autonomous discovery loop.
type SelfImproveDiscoveryRequest struct {
	AllowedRepos     []string
	RecentBookDiffs  string
	BookTOC          string
	RecentErrors     string
	RecentNotes      string
	OpenTickets      string
	PreviousProposal string
}

// ImprovementProposal is a concrete code, UX, or reliability improvement candidate for one allowlisted repo.
type ImprovementProposal struct {
	Repo               string `json:"repo"`
	Title              string `json:"title"`
	ProblemEvidence    string `json:"problem_evidence"`
	ProposedChange     string `json:"proposed_change"`
	TriggerSource      string `json:"trigger_source"`
	Risk               string `json:"risk"` // "low" | "medium" | "high"
	NeedsHumanDecision bool   `json:"needs_human_decision,omitempty"`
}

// PersonaReview captures one independent persona's score, critique, and veto judgment.
type PersonaReview struct {
	Persona            string  `json:"persona"` // "product_value" | "architect_security" | "simplicity_roi" | "strategic_alignment"
	Score              float64 `json:"score"`
	Veto               bool    `json:"veto"`
	NeedsHumanDecision bool    `json:"needs_human_decision,omitempty"`
	Critique           string  `json:"critique"`
}

// PersonaPanelEvaluation aggregates all four persona critiques for deterministic threshold routing.
type PersonaPanelEvaluation struct {
	Reviews            []PersonaReview `json:"reviews"`
	MinScore           float64         `json:"min_score"`
	AvgScore           float64         `json:"avg_score"`
	Vetoed             bool            `json:"vetoed"`
	VetoReason         string          `json:"veto_reason,omitempty"`
	NeedsHumanDecision bool            `json:"needs_human_decision"`
	DecisionQuestion   string          `json:"decision_question,omitempty"`
	DecisionOptions    []string        `json:"decision_options,omitempty"`
	Summary            string          `json:"summary"`
}

// SelfImprovementPanel discovers candidate improvements from concrete evidence and scores them across four personas.
type SelfImprovementPanel interface {
	DiscoverImprovements(ctx context.Context, req SelfImproveDiscoveryRequest) ([]ImprovementProposal, error)
	EvaluateProposal(ctx context.Context, proposal ImprovementProposal, bookTOC string) (PersonaPanelEvaluation, error)
}

// PRGitHubClient abstracts GitHub REST PR inspection, reviewer requests, consolidated comments, and closing rejected PRs.
type PRGitHubClient interface {
	GetPullRequest(ctx context.Context, owner, repo string, number int) (builder.PRSnapshot, error)
	RequestReviewers(ctx context.Context, owner, repo string, number int, author string, reviewers []string) ([]string, error)
	PostIssueComment(ctx context.Context, owner, repo string, number int, body string) error
	ClosePullRequest(ctx context.Context, owner, repo string, number int) error
}

// PRBodyUpdater is an optional extension of PRGitHubClient that updates a pull request description
// so GhostTeam can maintain a live Merge Status summary block at the top of the PR body.
// *builder.PRReviewClient satisfies this interface automatically.
type PRBodyUpdater interface {
	UpdatePullRequestBody(ctx context.Context, owner, repo string, number int, body string) error
}

// PRReadyMarker is an optional extension of PRGitHubClient that promotes a Draft pull request
// to Ready for Review once GhostTeam's CI and 3-persona blind review gates pass.
// *builder.PRReviewClient satisfies this interface automatically.
type PRReadyMarker interface {
	MarkPullRequestReady(ctx context.Context, owner, repo string, number int, nodeID string) error
}

// PRLabelManager is an optional extension of PRGitHubClient that manages PR workflow labels
// (ai-reviewing, ai-fixing, ready-to-merge) via GitHub's issue labels API.
// *builder.PRReviewClient satisfies this interface automatically.
type PRLabelManager interface {
	AddIssueLabels(ctx context.Context, owner, repo string, number int, labels []string) error
	RemoveIssueLabel(ctx context.Context, owner, repo string, number int, label string) error
}

// GitHubIssueClient abstracts GitHub REST issue listing, reading, creating, labeling, commenting, and closing.
// *builder.PRReviewClient satisfies both PRGitHubClient and GitHubIssueClient automatically.
type GitHubIssueClient interface {
	ListIssues(ctx context.Context, owner, repo, state string, since time.Time, limit int) ([]builder.IssueSnapshot, error)
	GetIssue(ctx context.Context, owner, repo string, number int) (builder.IssueSnapshot, error)
	CreateIssue(ctx context.Context, owner, repo, title, body string, labels []string) (builder.IssueSnapshot, error)
	AddIssueLabels(ctx context.Context, owner, repo string, number int, labels []string) error
	RemoveIssueLabel(ctx context.Context, owner, repo string, number int, label string) error
	PostIssueComment(ctx context.Context, owner, repo string, number int, body string) error
	CloseIssue(ctx context.Context, owner, repo string, number int, reason string) error
}

// GitHubRepoContentReader optionally reads directory listings and text files from allowlisted GitHub repositories.
type GitHubRepoContentReader interface {
	GetRepoContent(ctx context.Context, owner, repo, filePath string) (builder.RepoContent, error)
}

// GitHubRepoInspector optionally queries default-branch HEAD SHAs and failed CI workflow runs.
type GitHubRepoInspector interface {
	GetDefaultBranchHeadSHA(ctx context.Context, owner, repo string) (branch string, sha string, err error)
	ListFailedWorkflowRuns(ctx context.Context, owner, repo, branch string, limit int) ([]builder.WorkflowRunSummary, error)
}

// GitHubRepoVisibilityReader optionally checks whether a target repository is private or public.
type GitHubRepoVisibilityReader interface {
	IsRepoPrivate(ctx context.Context, owner, repo string) (bool, error)
}

// ServiceObserver executes read-only health, telemetry, Cloud Logging, and CI checks for monitored services.
type ServiceObserver interface {
	ProbeService(ctx context.Context, svc config.MonitoredService, now time.Time) observability.ServiceReport
}

// PublisherModel represents one official model entry returned by an authenticated provider catalog API.
type PublisherModel struct {
	ID          string `json:"id"`
	LaunchStage string `json:"launch_stage,omitempty"`
}

// ModelSmokeTestResult summarizes a minimal 1-token live verification probe against a newly listed model.
type ModelSmokeTestResult struct {
	ModelID    string `json:"model_id"`
	OK         bool   `json:"ok"`
	ThinkingOK bool   `json:"thinking_ok"`
	LatencyMS  int64  `json:"latency_ms"`
	Error      string `json:"error,omitempty"`
}

// ModelCatalogClient queries authenticated provider model registries (Tier 1 ground truth) and
// runs minimal live smoke tests on newly discovered candidate models.
type ModelCatalogClient interface {
	ActiveModel() string
	ListPublisherModels(ctx context.Context) ([]PublisherModel, error)
	SmokeTestModel(ctx context.Context, modelID string) ModelSmokeTestResult
}

// PRPreviewClient optionally deploys and cleans up ephemeral per-PR Cloud Run tagged previews.
// *cloudrun.Client satisfies this interface automatically when Cloud Run is configured.
type PRPreviewClient interface {
	DeployPRPreview(ctx context.Context, req cloudrun.PRPreviewRequest) (cloudrun.PRPreviewResult, error)
	RemovePRPreviewTag(ctx context.Context, req cloudrun.PRPreviewCleanupRequest) error
}

// PRDiffReviewRequest provides a live pull request diff, 5-section body, CI checks, and Gemini Code Assist comments
// to the 3-persona post-PR review panel.
type PRDiffReviewRequest struct {
	Repo           string
	PRNumber       int
	PRURL          string
	Title          string
	Body           string
	Diff           string
	CIStatus       string // "success" | "failure" | "pending" | "none"
	CISummary      string
	GeminiComments string
	PriorFixRound  int
}

// PRPersonaVerdict captures one independent blind reviewer persona's score and verdict on the actual git diff.
type PRPersonaVerdict struct {
	Persona        string  `json:"persona"` // "architect_security" | "simplicity_roi" | "product_operator"
	Score          float64 `json:"score"`
	Verdict        string  `json:"verdict"` // "approve" | "request_changes" | "reject"
	Findings       string  `json:"findings"`
	FixSuggestions string  `json:"fix_suggestions,omitempty"`
}

// PRDiffReviewResult aggregates the 3 blind parallel persona audits and deterministic Go quorum/veto verdict.
type PRDiffReviewResult struct {
	Reviews         []PRPersonaVerdict `json:"reviews"`
	MinScore        float64            `json:"min_score"`
	AvgScore        float64            `json:"avg_score"`
	ApproveCount    int                `json:"approve_count"`
	TotalReviewers  int                `json:"total_reviewers"`
	HardVetoed      bool               `json:"hard_vetoed,omitempty"`
	QuorumLabel     string             `json:"quorum_label,omitempty"`
	DissentSummary  string             `json:"dissent_summary,omitempty"`
	Decision        string             `json:"decision"` // "recommend_approve" | "request_fix" | "reject"
	Summary         string             `json:"summary"`
	FixInstructions string             `json:"fix_instructions,omitempty"`
}

// PRReviewPanel evaluates an opened pull request diff, CI status, and Gemini Code Assist feedback across three personas.
type PRReviewPanel interface {
	ReviewPullRequestDiff(ctx context.Context, req PRDiffReviewRequest) (PRDiffReviewResult, error)
}
