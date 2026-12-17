package orchestrator

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/calendar"
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/email"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/mcp"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/scout"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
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

type DMReplyRequest struct {
	UserName         string
	Honorific        string
	Message          string
	TicketsSummary   string
	MeetingsSummary  string
	GhostbookContext string
	GhostbookURL     string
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
	GroupName       string  `json:"group_name,omitempty"`
	Rationale       string  `json:"rationale,omitempty"`
	ImportanceScore float64 `json:"importance_score,omitempty"`
	SourceKind      string  `json:"source_kind,omitempty"`
	ShareTitle      string  `json:"share_title,omitempty"`
	ShareLink       string  `json:"share_link,omitempty"`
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

type HeuristicGate struct{}

func (HeuristicGate) CheckContradiction(_ context.Context, _, text string) (ContradictionCheck, error) {
	lower := strings.ToLower(text)
	triggers := []string{
		"pb 등록 필수",
		"외부 송금이 막힌다",
		"custody required",
		"advisory license required",
		"cannot wire directly",
	}
	for _, tr := range triggers {
		if strings.Contains(lower, tr) {
			return ContradictionCheck{
				Conflict: true,
				Reason:   "potential zero-custody or non-advisory invariant conflict detected",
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
	bookURL := req.GhostbookURL
	if bookURL == "" {
		bookURL = s.BookURL
	}
	if bookURL != "" {
		fmt.Fprintf(&b, "\n<a href=\"%s\">Open Master Book</a>", html.EscapeString(bookURL))
	}
	return truncateRunes(strings.TrimSpace(b.String()), maxChars), nil
}

type Orchestrator struct {
	wl            *config.Whitelist
	store         *store.Store
	policy        *policy.Engine
	tg            telegram.Sender
	voice         telegram.FileDownloader
	mail          email.Sender
	book          ghostbook.BookClient
	scout         *scout.Scout
	urlFetcher    URLFetcher
	builder       builder.StagingWorker
	cloudrun      cloudrun.JobRunner
	recall        recall.MeetingClient
	mediaDir      string
	publicBaseURL string
	gate          DecisionGate
	synth         Synthesizer
	compiler      KnowledgeCompiler
	agentLoop     AgentLoopRunner
	mcp           *mcp.Registry
	otpGen        func() (string, error)
	log           *slog.Logger
	botLocks      sync.Map // map[string]*sync.Mutex serializing concurrent Recall webhooks per bot_id
}

type Dependencies struct {
	Whitelist       *config.Whitelist
	Store           *store.Store
	Policy          *policy.Engine
	Telegram        telegram.Sender
	VoiceDownloader telegram.FileDownloader
	Email           email.Sender
	GhostBook       ghostbook.BookClient
	Scout           *scout.Scout
	URLFetcher      URLFetcher
	Builder         builder.StagingWorker
	CloudRun        cloudrun.JobRunner
	Recall          recall.MeetingClient
	MediaDir        string
	PublicBaseURL   string
	Gate            DecisionGate
	Synthesizer     Synthesizer
	Compiler        KnowledgeCompiler
	AgentLoop       AgentLoopRunner
	MCPRegistry     *mcp.Registry
	OTPGenerator    func() (string, error)
	Logger          *slog.Logger
}

func New(deps Dependencies) *Orchestrator {
	gate := deps.Gate
	if gate == nil {
		gate = HeuristicGate{}
	}
	synth := deps.Synthesizer
	if synth == nil {
		synth = TemplateSynthesizer{BookURL: deps.Whitelist.GhostbookURL}
	}
	compiler := deps.Compiler
	if compiler == nil {
		compiler = NoopCompiler{}
	}
	lg := deps.Logger
	if lg == nil {
		lg = slog.Default()
	}
	voice := deps.VoiceDownloader
	if voice == nil && deps.Telegram != nil {
		if dl, ok := deps.Telegram.(telegram.FileDownloader); ok {
			voice = dl
		}
	}
	otpGen := deps.OTPGenerator
	if otpGen == nil {
		otpGen = generateSixDigitOTP
	}
	urlFetcher := deps.URLFetcher
	if urlFetcher == nil && deps.Scout != nil {
		urlFetcher = deps.Scout
	}
	return &Orchestrator{
		wl:            deps.Whitelist,
		store:         deps.Store,
		policy:        deps.Policy,
		tg:            deps.Telegram,
		voice:         voice,
		mail:          deps.Email,
		book:          deps.GhostBook,
		scout:         deps.Scout,
		urlFetcher:    urlFetcher,
		builder:       deps.Builder,
		cloudrun:      deps.CloudRun,
		recall:        deps.Recall,
		mediaDir:      strings.TrimSpace(deps.MediaDir),
		publicBaseURL: strings.TrimRight(strings.TrimSpace(deps.PublicBaseURL), "/"),
		gate:          gate,
		synth:         synth,
		compiler:      compiler,
		agentLoop:     deps.AgentLoop,
		mcp:           deps.MCPRegistry,
		otpGen:        otpGen,
		log:           lg,
	}
}

func (o *Orchestrator) SeedInitialGaps(ctx context.Context) (int, error) {
	count := 0
	for _, g := range o.wl.InitialGaps {
		if err := o.store.UpsertTicket(ctx, store.Ticket{
			ID:       g.ID,
			Title:    g.Title,
			Chapter:  g.Chapter,
			Owners:   g.Owners,
			Question: g.Question,
			Status:   "open",
		}); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

func (o *Orchestrator) HandleTelegramUpdate(ctx context.Context, upd telegram.Update) error {
	if upd.CallbackQuery != nil {
		return o.handleCallback(ctx, upd.CallbackQuery)
	}
	if upd.Message == nil {
		return nil
	}
	msg := upd.Message

	// Silent group observation path: store only, strictly zero unsolicited outbound replies.
	if msg.Chat.ID < 0 || o.wl.IsSilentGroup(msg.Chat.ID) {
		raw, _ := json.Marshal(msg)
		_, err := o.store.RecordEvent(ctx, store.Event{
			Channel:     "telegram_group",
			Direction:   "inbound",
			ChatID:      msg.Chat.ID,
			UserID:      senderID(msg),
			PayloadJSON: string(raw),
		})
		o.log.Info("scout recorded silent group event", "chat_id", msg.Chat.ID)
		// If a whitelisted teammate directly replies to one of our bot's group questions inside an approval-gated group,
		// quietly capture their answer into working memory and Compiler without posting an unapproved group reply.
		if _, isApprovalGroup := o.wl.LookupApprovalGroup(msg.Chat.ID); isApprovalGroup &&
			msg.ReplyToMessage != nil && msg.ReplyToMessage.From != nil && msg.ReplyToMessage.From.IsBot {
			if repUser, ok := o.lookupUser(ctx, senderID(msg)); ok {
				replyText := strings.TrimSpace(msg.Text)
				if replyText == "" {
					replyText = strings.TrimSpace(msg.Caption)
				}
				if replyText != "" {
					promptCtx := truncateRunes(strings.TrimSpace(msg.ReplyToMessage.Text), 300)
					_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
						ActorID:    repUser.TelegramID,
						EventType:  "group_reply_captured",
						BeforeText: promptCtx,
						AfterText:  replyText,
						Decision:   "captured",
					})
					_, _ = o.store.CreatePrivateNote(ctx, store.PrivateNote{
						OwnerUserID: repUser.TelegramID,
						SourceKind:  "telegram_group_reply",
						SourceRef:   fmt.Sprintf("chat:%d:msg:%d", msg.Chat.ID, msg.MessageID),
						Sensitivity: "working_draft",
						Content:     fmt.Sprintf("%s replied in group to bot prompt (%s): %s", repUser.DisplayName, promptCtx, replyText),
					})
					_, _ = o.CompileAndApply(ctx, "telegram_group_reply", fmt.Sprintf("chat:%d:msg:%d", msg.Chat.ID, msg.MessageID), repUser.TelegramID, "Group Reply", fmt.Sprintf("Prompt: %s\n%s replied: %s", promptCtx, repUser.DisplayName, replyText))
					o.notifyAdminsInfo(ctx, fmt.Sprintf("[Group Reply] %s answered bot prompt: %s", repUser.DisplayName, truncateRunes(replyText, 180)))
				}
			}
		}
		return err
	}

	userID := senderID(msg)
	user, ok := o.lookupUser(ctx, userID)
	if !ok {
		return o.handleUnlistedDM(ctx, msg)
	}
	raw, _ := json.Marshal(msg)
	_, _ = o.store.RecordEvent(ctx, store.Event{
		Channel:     "telegram_dm",
		Direction:   "inbound",
		ChatID:      msg.Chat.ID,
		UserID:      userID,
		PayloadJSON: string(raw),
	})

	text := strings.TrimSpace(msg.Text)
	if text == "" {
		text = strings.TrimSpace(msg.Caption)
	}

	// Show native Telegram "typing..." indicator during voice download, DecisionGate, and GhostBook synthesis.
	stopTyping := o.startTyping(ctx, user.TelegramID)
	defer stopTyping()

	// Voice-note capture: download via Telegram getFile and transcribe via Synthesizer.
	if msg.Voice != nil && strings.TrimSpace(msg.Voice.FileID) != "" && o.voice != nil {
		audioBytes, contentType, err := o.voice.DownloadFile(ctx, msg.Voice.FileID)
		if err != nil {
			return fmt.Errorf("download voice note: %w", err)
		}
		mimeType := strings.TrimSpace(msg.Voice.MimeType)
		if mimeType == "" {
			mimeType = contentType
		}
		transcript, err := o.synth.TranscribeVoice(ctx, audioBytes, mimeType)
		if err != nil {
			return fmt.Errorf("transcribe voice note: %w", err)
		}
		transcript = strings.TrimSpace(transcript)
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			ActorID:    user.TelegramID,
			EventType:  "voice_note_transcribed",
			BeforeText: fmt.Sprintf("file_id=%s duration=%ds mime=%s", msg.Voice.FileID, msg.Voice.Duration, mimeType),
			AfterText:  transcript,
			Decision:   "transcribed",
		})
		if transcript != "" {
			if text == "" {
				text = transcript
			} else {
				text = text + "\n" + transcript
			}
		}
	}

	// Admin kill switch commands.
	if user.Tier == config.TierPilotAdmin {
		if strings.HasPrefix(text, "/pause") {
			if err := o.store.SetPaused(ctx, true, "admin_command"); err != nil {
				return err
			}
			_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID: user.TelegramID,
				Kind:   policy.KindAdminControl,
				Text:   "GhostTeam paused. All outbound traffic halted.",
			}, nil)
			return err
		}
		if strings.HasPrefix(text, "/resume") {
			if err := o.store.SetPaused(ctx, false, "admin_resume"); err != nil {
				return err
			}
			_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID: user.TelegramID,
				Kind:   policy.KindAdminControl,
				Text:   "GhostTeam resumed.",
			}, nil)
			return err
		}
		if strings.HasPrefix(text, "/syncboard") {
			if _, err := o.SyncBoard(ctx); err != nil {
				return err
			}
			_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID: user.TelegramID,
				Kind:   policy.KindAdminControl,
				Text:   "Synced /board to GhostBook.",
			}, nil)
			return err
		}
		if strings.HasPrefix(text, "/ask") {
			return o.handleAskCommand(ctx, user, text)
		}
		if strings.HasPrefix(text, "/goal") {
			return o.handleGoalCommand(ctx, user, text)
		}
		if strings.HasPrefix(text, "/run") {
			return o.handleRunWorkerCommand(ctx, user, text)
		}
		if strings.HasPrefix(text, "/improve") {
			return o.handleSelfImproveCommand(ctx, user, text)
		}
	}

	if strings.HasPrefix(text, "/start") || strings.HasPrefix(text, "/help") {
		welcome := fmt.Sprintf("Ready. Use /board for gaps, /snooze to pause 7d, or email %s.", o.wl.EmailAddress)
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   truncateRunes(welcome, o.wl.MaxTelegramChars),
		}, nil)
		return err
	}

	if strings.HasPrefix(text, "/board") {
		summary, err := o.boardSummaryText(ctx)
		if err != nil {
			return err
		}
		_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID:    user.TelegramID,
			Kind:      policy.KindDirectReply,
			Text:      truncateRunes(summary, o.directReplyLimit()),
			ParseMode: "HTML",
		}, nil)
		return err
	}

	if strings.HasPrefix(text, "/join") {
		return o.handleJoinMeetingCommand(ctx, user, text)
	}

	// Flexible natural-language or command snooze (e.g., holiday pause).
	if dur, matched := parseSnoozeRequest(text); matched {
		until := time.Now().UTC().Add(dur)
		if err := o.store.SetSnooze(ctx, user.TelegramID, until, text); err != nil {
			return err
		}
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			ActorID:   user.TelegramID,
			EventType: "user_snooze",
			AfterText: text,
			Decision:  fmt.Sprintf("snoozed_until_%s", until.Format("2006-01-02")),
		})
		ack := fmt.Sprintf("Understood. Proactive messages paused until %s.", until.Format("2006-01-02"))
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   truncateRunes(ack, o.wl.MaxTelegramChars),
		}, nil)
		return err
	}

	// Compiler path: check for contradiction against core invariants.
	check, err := o.gate.CheckContradiction(ctx, "", text)
	if err != nil {
		return err
	}
	if check.Conflict {
		return o.escalateConflict(ctx, user, "", text, check.Reason)
	}

	// If the agent recently asked the admin what goal they have in mind next, capture a natural-language reply directly.
	if captured, gErr := o.maybeCaptureNaturalGoalReply(ctx, user, text); gErr != nil {
		return gErr
	} else if captured {
		return nil
	}

	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   user.TelegramID,
		EventType: "dm_input",
		AfterText: text,
		Decision:  "captured",
	})
	reply := o.buildGroundedDMReply(ctx, user, text)
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID:    user.TelegramID,
		Kind:      policy.KindDirectReply,
		Text:      truncateRunes(reply, o.directReplyLimit()),
		ParseMode: "HTML",
	}, nil)
	return err
}

func (o *Orchestrator) directReplyLimit() int {
	if o.wl.MaxDirectReplyChars > 0 {
		return o.wl.MaxDirectReplyChars
	}
	return o.wl.MaxTelegramChars
}

func (o *Orchestrator) buildGroundedDMReply(ctx context.Context, user config.User, text string) string {
	tickets, _ := o.store.ListAllTickets(ctx)
	var tb strings.Builder
	for _, t := range tickets {
		fmt.Fprintf(&tb, "- [%s] (%s, chapter %s): %s\n", t.ID, t.Status, t.Chapter, t.Title)
	}

	meetings, _ := o.store.ListMeetings(ctx, "")
	loc := time.UTC
	if user.Timezone != "" {
		if loaded, err := time.LoadLocation(user.Timezone); err == nil {
			loc = loaded
		}
	}
	now := time.Now().UTC()
	var mb strings.Builder
	for _, m := range resolveVisibleUpcomingMeetings(meetings, now, 14*24*time.Hour) {
		fmt.Fprintf(&mb, "- %s at %s (%s)\n", m.Summary, m.StartUTC.In(loc).Format("2006-01-02 3:04 PM MST"), m.MeetingURL)
	}
	if artifacts, err := o.store.ListRecentMeetingArtifacts(ctx, 3); err == nil && len(artifacts) > 0 {
		mb.WriteString("\nRecently captured meeting notes:\n")
		for _, a := range artifacts {
			title := strings.TrimSpace(a.Title)
			if title == "" {
				title = a.BotID
			}
			fmt.Fprintf(&mb, "- %s (captured %s, audio_saved=%v, chat_msgs=%d):\n",
				title, a.UpdatedAt.In(loc).Format("2006-01-02 3:04 PM MST"), a.AudioPath != "", len(a.ChatMessages))
			if strings.TrimSpace(a.Transcript) != "" {
				fmt.Fprintf(&mb, "  Transcript excerpt: %s\n", truncateRunes(strings.TrimSpace(a.Transcript), 700))
			}
			for i, c := range a.ChatMessages {
				if i >= 5 {
					break
				}
				fmt.Fprintf(&mb, "  Chat [%s]: %s\n", c.Sender, truncateRunes(c.Text, 160))
			}
		}
	}
	if pnotes, err := o.store.ListPrivateNotesForUser(ctx, user.TelegramID, user.Tier == config.TierPilotAdmin, 5); err == nil && len(pnotes) > 0 {
		mb.WriteString("\nPrivate working memory notes (strictly scoped to this user):\n")
		for _, n := range pnotes {
			fmt.Fprintf(&mb, "- [%s] %s\n", n.Sensitivity, truncateRunes(n.Content, 240))
		}
	}

	if reply, ok := o.answerDMWithAgentLoop(ctx, user, text, mb.String()); ok {
		return reply
	}

	var gb strings.Builder
	if o.book != nil {
		if res, err := o.book.Search(ctx, text); err == nil && strings.TrimSpace(res) != "" {
			gb.WriteString("Search matches:\n")
			gb.WriteString(truncateRunes(strings.TrimSpace(res), 3000))
			gb.WriteString("\n")
		}
		if toc, err := o.book.TableOfContents(ctx); err == nil && strings.TrimSpace(toc) != "" {
			gb.WriteString("Table of contents:\n")
			gb.WriteString(truncateRunes(strings.TrimSpace(toc), 2000))
		}
	}

	reply, err := o.synth.ReplyDM(ctx, DMReplyRequest{
		UserName:         user.DisplayName,
		Honorific:        user.Honorific,
		Message:          text,
		TicketsSummary:   tb.String(),
		MeetingsSummary:  mb.String(),
		GhostbookContext: gb.String(),
		GhostbookURL:     o.wl.GhostbookURL,
	}, o.directReplyLimit())
	if err != nil || strings.TrimSpace(reply) == "" {
		o.log.Warn("grounded DM synthesis fallback", "err", err)
		return fmt.Sprintf("Recorded. Full context log: %s", o.wl.GhostbookURL)
	}
	return reply
}

func (o *Orchestrator) startTyping(ctx context.Context, chatID int64) func() {
	act, ok := o.tg.(telegram.ChatActionSender)
	if !ok || chatID <= 0 {
		return func() {}
	}
	typingCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = act.SendChatAction(typingCtx, chatID, "typing")
		ticker := time.NewTicker(4 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-typingCtx.Done():
				return
			case <-ticker.C:
				_ = act.SendChatAction(typingCtx, chatID, "typing")
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (o *Orchestrator) DispatchGapQuestion(ctx context.Context, ticketID string, targetUserID int64) (string, error) {
	t, err := o.store.GetTicket(ctx, ticketID)
	if err != nil {
		return "", err
	}
	user, ok := o.wl.LookupUser(targetUserID)
	if !ok {
		return "", policy.ErrUnknownRecipient
	}

	// Scout step: check GhostBook first before asking a human.
	var scoutText strings.Builder
	if o.scout != nil {
		if dossier, sErr := o.scout.PrecheckAndEnrich(ctx, t.Title, nil); sErr == nil {
			for _, f := range dossier.Findings {
				fmt.Fprintf(&scoutText, "- [%s] %s\n", f.Provider, truncateRunes(f.Summary, 300))
			}
		}
	} else if o.book != nil {
		_, _ = o.book.Search(ctx, t.Title)
	}

	draft := o.draftGapOutreach(ctx, user, t, scoutText.String(), "")
	markup := buildOutreachMarkup("t:"+t.ID, draft.Options)

	dec, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID: targetUserID,
		Kind:   policy.KindProactiveQuestion,
		Text:   draft.Message,
	}, markup)
	if err != nil {
		return "", err
	}
	if dec.RequireApproval {
		metaBytes, _ := json.Marshal(ProactiveDMMeta{Options: draft.Options})
		aprID, err := o.store.CreateApproval(ctx, store.Approval{
			Kind:         "proactive_dm",
			TargetUserID: targetUserID,
			TicketID:     t.ID,
			Body:         draft.Message,
			MetadataJSON: string(metaBytes),
		})
		if err != nil {
			return "", err
		}
		o.notifyAdminsApproval(ctx, aprID, user.DisplayName, draft.Message)
		return "queued_approval:" + aprID, nil
	}

	_ = o.store.UpdateTicketStatus(ctx, t.ID, "awaiting_reply", "")
	return "sent", nil
}

func (o *Orchestrator) HandleInboundEmail(ctx context.Context, msg email.InboundEmail) error {
	raw, _ := json.Marshal(msg)
	_, _ = o.store.RecordEvent(ctx, store.Event{
		Channel:     "email",
		Direction:   "inbound",
		SenderEmail: msg.From,
		PayloadJSON: string(raw),
	})

	// Check for iMIP .ics calendar invite or cancellation before running prose summary path.
	if rawICS, ok := extractInboundICS(msg); ok {
		return o.handleInboundCalendarICS(ctx, msg.From, rawICS)
	}

	// Never reply to or queue email drafts for automated/no-reply senders (e.g. no-reply@otter.ai, calendar notifications).
	if isAutomatedSender(msg.From) {
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			EventType:  "automated_email_ignored",
			BeforeText: msg.From,
			AfterText:  truncateRunes(msg.Subject, 200),
			Decision:   "ignored_no_reply",
		})
		o.log.Info("archived automated/no-reply email without replying", "from", msg.From, "subject", msg.Subject)
		return nil
	}

	check, err := o.gate.CheckContradiction(ctx, "", msg.Subject+" "+msg.Text)
	if err != nil {
		return err
	}
	if check.Conflict {
		user, _ := o.wl.LookupEmail(msg.From)
		return o.escalateConflict(ctx, user, "", msg.Subject+": "+msg.Text, check.Reason)
	}

	summary, err := o.synth.SummarizeEmail(ctx, msg, o.wl.MaxEmailSummaryChars)
	if err != nil {
		return err
	}
	_, err = o.mail.SendReply(ctx, policy.EmailRequest{
		To:      msg.From,
		Subject: "Re: " + msg.Subject,
		Body:    summary,
		Summary: true,
	})
	return err
}

func (o *Orchestrator) handleCallback(ctx context.Context, cb *telegram.CallbackQuery) error {
	user, ok := o.lookupUser(ctx, cb.From.ID)
	if !ok {
		return nil
	}
	data := strings.TrimSpace(cb.Data)

	if data == "mute7d" {
		until := time.Now().UTC().Add(7 * 24 * time.Hour)
		_ = o.store.SetSnooze(ctx, user.TelegramID, until, "inline_mute_7d")
		_ = o.tg.AnswerCallback(ctx, cb.ID, "7일간 알림을 중지했습니다.")
		return nil
	}

	if strings.HasPrefix(data, "approve:") || strings.HasPrefix(data, "reject:") {
		parts := strings.SplitN(data, ":", 2)
		action, aprID := parts[0], parts[1]
		apr, err := o.store.GetApproval(ctx, aprID)
		if err != nil {
			return err
		}
		canDecide := user.Tier == config.TierPilotAdmin || (apr.Kind == "onboarding" && user.Tier == config.TierProactivePilot)
		if !canDecide {
			_ = o.tg.AnswerCallback(ctx, cb.ID, "Admin only.")
			return nil
		}
		decided, err := o.ReviewApproval(ctx, aprID, action, "", "", user.TelegramID)
		if err != nil {
			return err
		}
		_ = o.tg.AnswerCallback(ctx, cb.ID, "Decision saved: "+decided.Status)
		return nil
	}

	if strings.HasPrefix(data, "opt:") {
		parts := strings.SplitN(data, ":", 3)
		if len(parts) == 3 {
			refID, idxStr := parts[1], parts[2]
			idx, idxErr := strconv.Atoi(idxStr)
			if idxErr == nil && idx >= 0 {
				var ticketID, promptBody, chosen string
				var expectedOwnerID int64
				if apr, aErr := o.store.GetApproval(ctx, refID); aErr == nil {
					ticketID = apr.TicketID
					promptBody = apr.Body
					if apr.TargetUserID > 0 {
						expectedOwnerID = apr.TargetUserID
					}
					opts := parseProactiveDMOptions(apr.MetadataJSON)
					if idx < len(opts) {
						chosen = opts[idx]
					}
				} else if strings.HasPrefix(refID, "t:") {
					ticketID = strings.TrimPrefix(refID, "t:")
					defaults := []string{"확인 완료", "추가 확인 필요"}
					if idx < len(defaults) {
						chosen = defaults[idx]
					}
				}
				if chosen != "" {
					inGroup := cb.Message != nil && cb.Message.Chat.ID < 0
					isPeerInput := inGroup && expectedOwnerID > 0 && user.TelegramID != expectedOwnerID && user.Tier != config.TierPilotAdmin
					if isPeerInput {
						ownerName := fmt.Sprintf("#%d", expectedOwnerID)
						if ownerUser, ok := o.lookupUser(ctx, expectedOwnerID); ok {
							ownerName = ownerUser.Honorific
							if ownerName == "" {
								ownerName = ownerUser.DisplayName
							}
						}
						_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
							TicketID:   ticketID,
							ActorID:    user.TelegramID,
							EventType:  "group_button_peer_input",
							BeforeText: promptBody,
							AfterText:  fmt.Sprintf("%s selected %q (intended owner: %s)", user.DisplayName, chosen, ownerName),
							Decision:   "peer_note:" + chosen,
						})
						_, _ = o.store.CreatePrivateNote(ctx, store.PrivateNote{
							OwnerUserID: user.TelegramID,
							SourceKind:  "group_button_peer_input",
							SourceRef:   refID,
							Sensitivity: "working_draft",
							ChapterHint: ticketID,
							Content:     fmt.Sprintf("%s tapped %q on %s question: %s", user.DisplayName, chosen, ownerName, truncateRunes(promptBody, 220)),
						})
						o.notifyAdminsInfo(ctx, fmt.Sprintf("[Group Peer Input] %s tapped %q on %s's question (%s)", user.DisplayName, chosen, ownerName, ticketID))
						_ = o.tg.AnswerCallback(ctx, cb.ID, fmt.Sprintf("%s 님 의견으로 기록했습니다. 최종 확인은 %s 님께 유지합니다.", user.DisplayName, ownerName))
						return nil
					}
					_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
						TicketID:   ticketID,
						ActorID:    user.TelegramID,
						EventType:  "inline_option_answer",
						BeforeText: promptBody,
						AfterText:  chosen,
						Decision:   chosen,
					})
					if check, cErr := o.gate.CheckContradiction(ctx, "", chosen); cErr == nil && check.Conflict {
						_ = o.escalateConflict(ctx, user, ticketID, fmt.Sprintf("%s selected: %s", user.DisplayName, chosen), check.Reason)
						_ = o.tg.AnswerCallback(ctx, cb.ID, "응답을 기록하고 관리자에게 확인을 요청했습니다.")
						return nil
					}
					if ticketID != "" && !isPendingChoice(chosen) {
						_ = o.store.UpdateTicketStatus(ctx, ticketID, "resolved", fmt.Sprintf("%s selected: %s", user.DisplayName, chosen))
					}
					_, _ = o.CompileAndApply(ctx, "telegram_option_reply", refID, user.TelegramID, ticketID, fmt.Sprintf("%s answered %q to question: %s", user.DisplayName, chosen, promptBody))
					o.notifyAdminsInfo(ctx, fmt.Sprintf("[Button Reply] %s selected %q (%s)", user.DisplayName, chosen, ticketID))
					_ = o.tg.AnswerCallback(ctx, cb.ID, "기록되었습니다: "+chosen)
					return nil
				}
			}
		}
		_ = o.tg.AnswerCallback(ctx, cb.ID, "응답이 기록되었습니다.")
		return nil
	}

	if strings.HasPrefix(data, "ans:") {
		parts := strings.SplitN(data, ":", 3)
		if len(parts) == 3 {
			ticketID, choice := parts[1], parts[2]
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				TicketID:  ticketID,
				ActorID:   user.TelegramID,
				EventType: "inline_answer",
				Decision:  choice,
			})
			if choice == "confirmed" {
				_ = o.store.UpdateTicketStatus(ctx, ticketID, "resolved", "confirmed via Telegram button")
			}
			_ = o.tg.AnswerCallback(ctx, cb.ID, "응답이 기록되었습니다.")
		}
	}
	return nil
}

func (o *Orchestrator) escalateConflict(ctx context.Context, user config.User, ticketID, body, reason string) error {
	if ticketID != "" {
		_ = o.store.UpdateTicketStatus(ctx, ticketID, "conflict_halted", reason)
	}
	aprID, err := o.store.CreateApproval(ctx, store.Approval{
		Kind:         "conflict_escalation",
		TargetUserID: user.TelegramID,
		TicketID:     ticketID,
		Body:         fmt.Sprintf("Conflict: %s\nInput: %s", reason, body),
	})
	if err != nil {
		return err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		TicketID:  ticketID,
		ActorID:   user.TelegramID,
		EventType: "contradiction_halt",
		AfterText: body,
		Decision:  "halted:" + reason,
	})
	o.notifyAdminsApproval(ctx, aprID, user.DisplayName, fmt.Sprintf("HALT (%s): %s", reason, truncateRunes(body, 100)))
	return nil
}

// ReviewApproval approves or rejects a pending approval with optional edited message body and feedback reason.
// Shared by both Telegram inline callbacks and the web approval dashboard so every action stays policy-gated.
func (o *Orchestrator) ReviewApproval(ctx context.Context, aprID, action, editedBody, reason string, actorID int64) (store.Approval, error) {
	return o.ReviewApprovalWithOptions(ctx, aprID, action, editedBody, nil, reason, actorID)
}

// ReviewApprovalWithOptions approves or rejects a pending approval, updating both edited message body
// and custom one-tap button options before dispatching approved proactive DMs.
func (o *Orchestrator) ReviewApprovalWithOptions(ctx context.Context, aprID, action, editedBody string, editedOptions []string, reason string, actorID int64) (store.Approval, error) {
	return o.ReviewOutreachApproval(ctx, aprID, action, editedBody, editedOptions, 0, reason, actorID)
}

// ReviewOutreachApproval approves or rejects a pending approval, optionally routing a proactive_dm into an
// approval-gated Telegram group chat with @mention and inline one-tap buttons (preserving apr.TargetUserID
// as the authoritative owner for hybrid callback attribution) and rolling back to pending if Telegram send fails.
func (o *Orchestrator) ReviewOutreachApproval(ctx context.Context, aprID, action, editedBody string, editedOptions []string, deliveryChatID int64, reason string, actorID int64) (store.Approval, error) {
	apr, err := o.store.GetApproval(ctx, aprID)
	if err != nil {
		return store.Approval{}, err
	}
	status := "rejected"
	if strings.EqualFold(strings.TrimSpace(action), "approve") {
		status = "approved"
	}
	editedBody = strings.TrimSpace(editedBody)
	reason = strings.TrimSpace(reason)

	metaOverride := ""
	if apr.Kind == "proactive_dm" && len(editedOptions) > 0 {
		cleanOpts := sanitizeOptions(editedOptions)
		if len(cleanOpts) > 0 {
			var existingMeta ProactiveDMMeta
			_ = json.Unmarshal([]byte(apr.MetadataJSON), &existingMeta)
			existingMeta.Options = cleanOpts
			if b, mErr := json.Marshal(existingMeta); mErr == nil {
				metaOverride = string(b)
				apr.MetadataJSON = metaOverride
			}
		}
	}

	if err := o.store.DecideApprovalFull(ctx, aprID, status, actorID, editedBody, metaOverride, reason); err != nil {
		return store.Approval{}, err
	}
	if editedBody != "" {
		apr.Body = editedBody
	}
	apr.Status = status
	apr.DecisionReason = reason
	apr.DecidedBy = actorID

	afterLog := apr.Body
	if reason != "" {
		afterLog = fmt.Sprintf("reason=%s | body=%s", reason, apr.Body)
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		TicketID:   apr.TicketID,
		ActorID:    actorID,
		EventType:  "admin_approval",
		BeforeText: apr.Kind,
		AfterText:  afterLog,
		Decision:   status,
	})

	if status == "rejected" && reason != "" {
		_, _ = o.store.CreatePrivateNote(ctx, store.PrivateNote{
			OwnerUserID: actorID,
			SourceKind:  "approval_rejection",
			SourceRef:   apr.ID,
			Sensitivity: "working_draft",
			ChapterHint: apr.TicketID,
			Content:     fmt.Sprintf("Rejected %s (%s) feedback: %s | Draft was: %s", apr.Kind, apr.TicketID, reason, truncateRunes(apr.Body, 240)),
		})
	}

	rollbackPending := func(sendErr error) (store.Approval, error) {
		_ = o.store.ReopenApproval(ctx, aprID, "Send failed: "+truncateRunes(sendErr.Error(), 200))
		apr.Status = "pending"
		return apr, sendErr
	}

	switch {
	case status == "approved" && apr.Kind == "proactive_dm":
		opts := parseProactiveDMOptions(apr.MetadataJSON)
		if deliveryChatID < 0 {
			if _, ok := o.wl.LookupApprovalGroup(deliveryChatID); !ok {
				return rollbackPending(policy.ErrSilentGroupWriteBlocked)
			}
			sendText := apr.Body
			if targetUser, ok := o.lookupUser(ctx, apr.TargetUserID); ok && strings.TrimSpace(targetUser.Handle) != "" {
				handle := strings.TrimSpace(targetUser.Handle)
				if !strings.HasPrefix(handle, "@") {
					handle = "@" + handle
				}
				if !strings.Contains(strings.ToLower(sendText), strings.ToLower(handle)) {
					sendText = handle + " " + sendText
				}
			}
			markup := buildGroupOutreachMarkup(apr.ID, opts)
			dec, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID:          deliveryChatID,
				Kind:            policy.KindGroupRecap,
				Text:            sendText,
				AdminPreApprove: true,
			}, markup)
			if err != nil {
				return rollbackPending(err)
			}
			if !dec.Allow {
				return rollbackPending(fmt.Errorf("blocked by policy: %s", dec.Reason))
			}
		} else {
			markup := buildOutreachMarkup(apr.ID, opts)
			dec, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID:          apr.TargetUserID,
				Kind:            policy.KindProactiveQuestion,
				Text:            apr.Body,
				AdminPreApprove: true,
			}, markup)
			if err != nil {
				return rollbackPending(err)
			}
			if !dec.Allow {
				return rollbackPending(fmt.Errorf("blocked by policy: %s", dec.Reason))
			}
		}
		if apr.TicketID != "" {
			_ = o.store.UpdateTicketStatus(ctx, apr.TicketID, "awaiting_reply", "")
		}
	case status == "approved" && apr.Kind == "group_post":
		if _, ok := o.wl.LookupApprovalGroup(apr.TargetUserID); !ok {
			return rollbackPending(policy.ErrSilentGroupWriteBlocked)
		}
		dec, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID:          apr.TargetUserID,
			Kind:            policy.KindGroupRecap,
			Text:            apr.Body,
			ParseMode:       "HTML",
			AdminPreApprove: true,
		}, nil)
		if err != nil {
			return rollbackPending(err)
		}
		if !dec.Allow {
			return rollbackPending(fmt.Errorf("blocked by policy: %s", dec.Reason))
		}
	case apr.Kind == "onboarding":
		if err := o.completeOnboardingApproval(ctx, apr, status, actorID); err != nil {
			return apr, err
		}
	case status == "approved" && apr.Kind == "staging_promotion":
		if err := o.executeStagingPromotion(ctx, apr, actorID); err != nil {
			return apr, err
		}
	case status == "approved" && apr.Kind == "meeting_join":
		if err := o.executeMeetingJoinApproval(ctx, apr, actorID); err != nil {
			return apr, err
		}
	case status == "approved" && apr.Kind == "calendar_invite":
		if err := o.executeCalendarInviteApproval(ctx, apr); err != nil {
			return apr, err
		}
	case status == "approved" && apr.Kind == "book_patch":
		if err := o.executeBookPatchApproval(ctx, apr, actorID); err != nil {
			return apr, err
		}
	}
	return apr, nil
}

func (o *Orchestrator) notifyAdminsApproval(ctx context.Context, aprID, subject, preview string) {
	text := fmt.Sprintf("[Approval %s] %s\n%s", aprID, subject, preview)
	if o.publicBaseURL != "" {
		text += fmt.Sprintf("\nReview & edit: %s/", o.publicBaseURL)
	}
	markup := &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineKeyboardButton{
			{
				{Text: "Approve", CallbackData: "approve:" + aprID},
				{Text: "Reject", CallbackData: "reject:" + aprID},
			},
		},
	}
	for _, admin := range o.wl.AdminUsers() {
		_, _ = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   text,
		}, markup)
	}
}

func (o *Orchestrator) draftGapOutreach(ctx context.Context, user config.User, t store.Ticket, scoutFindings, extraGuidance string) OutreachDraftResult {
	var gb string
	if o.book != nil {
		if res, err := o.book.Search(ctx, t.Title); err == nil && strings.TrimSpace(res) != "" {
			gb = truncateRunes(strings.TrimSpace(res), 2200)
		}
	}
	var mtgCtx strings.Builder
	if arts, err := o.store.ListRecentMeetingArtifacts(ctx, 2); err == nil {
		for _, a := range arts {
			if strings.TrimSpace(a.Transcript) != "" {
				fmt.Fprintf(&mtgCtx, "- %s: %s\n", a.Title, truncateRunes(a.Transcript, 300))
			}
		}
	}
	var fbCtx strings.Builder
	admins := o.wl.AdminUsers()
	var adminID int64
	if len(admins) > 0 {
		adminID = admins[0].TelegramID
	}
	if notes, err := o.store.ListPrivateNotesForUser(ctx, adminID, true, 10); err == nil {
		for _, n := range notes {
			if n.SourceKind == "approval_rejection" {
				fmt.Fprintf(&fbCtx, "- %s\n", truncateRunes(n.Content, 240))
			}
		}
	}

	var upcomingCtx strings.Builder
	if mtgs, err := o.store.ListMeetings(ctx, "scheduled"); err == nil {
		now := time.Now().UTC()
		for _, m := range resolveVisibleUpcomingMeetings(mtgs, now, 7*24*time.Hour) {
			fmt.Fprintf(&upcomingCtx, "- %s at %s UTC\n", m.Summary, m.StartUTC.UTC().Format("2006-01-02 15:04"))
		}
	}

	seniority := "working-level colleague"
	if user.RequireAdminApproval {
		seniority = "senior executive (extra respectful, brief, high-level tone)"
	}
	draft, err := o.synth.DraftOutreach(ctx, OutreachDraftRequest{
		RecipientName:    user.DisplayName,
		Honorific:        user.Honorific,
		SeniorityNote:    seniority,
		CurrentTime:      time.Now().UTC().Format(time.RFC3339),
		UpcomingMeetings: upcomingCtx.String(),
		TicketTitle:      t.Title,
		TicketQuestion:   t.Question,
		Chapter:          t.Chapter,
		GhostbookContext: gb,
		ScoutFindings:    strings.TrimSpace(scoutFindings),
		RecentMeetings:   mtgCtx.String(),
		AdminFeedback:    fbCtx.String(),
		ExtraGuidance:    strings.TrimSpace(extraGuidance),
	}, o.wl.MaxTelegramChars)
	if err != nil || strings.TrimSpace(draft.Message) == "" {
		o.log.Warn("outreach draft synthesis fallback", "ticket", t.ID, "err", err)
		return OutreachDraftResult{
			Message: formatQuestion(user, t, o.wl.MaxTelegramChars),
			Options: []string{"확인 완료", "추가 확인 필요"},
		}
	}
	opts := sanitizeOptions(draft.Options)
	if len(opts) == 0 {
		opts = []string{"확인 완료", "추가 확인 필요"}
	}
	return OutreachDraftResult{
		Message: truncateRunes(strings.TrimSpace(draft.Message), o.wl.MaxTelegramChars),
		Options: opts,
	}
}

// ReviewGroupPostApproval updates the target approval-gated group chat if changed by pilot_admin,
// then executes the standard approval decision flow.
func (o *Orchestrator) ReviewGroupPostApproval(ctx context.Context, aprID, action, editedBody string, targetChatID int64, reason string, actorID int64) (store.Approval, error) {
	if targetChatID < 0 {
		grp, ok := o.wl.LookupApprovalGroup(targetChatID)
		if !ok {
			return store.Approval{}, policy.ErrSilentGroupWriteBlocked
		}
		apr, err := o.store.GetApproval(ctx, aprID)
		if err != nil {
			return store.Approval{}, err
		}
		var meta GroupPostMeta
		_ = json.Unmarshal([]byte(apr.MetadataJSON), &meta)
		meta.GroupName = grp.Name
		metaBytes, _ := json.Marshal(meta)
		if err := o.store.UpdateApprovalTarget(ctx, aprID, targetChatID, string(metaBytes)); err != nil {
			return store.Approval{}, err
		}
	}
	return o.ReviewApprovalWithOptions(ctx, aprID, action, editedBody, nil, reason, actorID)
}

// RedraftApproval regenerates a pending proactive_dm or group_post approval draft
// using gemini-4-neon, grounded in live GhostBook context, recent meetings, and optional admin guidance.
func (o *Orchestrator) RedraftApproval(ctx context.Context, aprID, extraGuidance string) (store.Approval, error) {
	apr, err := o.store.GetApproval(ctx, aprID)
	if err != nil {
		return store.Approval{}, err
	}
	if apr.Status != "pending" {
		return apr, errors.New("approval is no longer pending")
	}
	if apr.Kind == "group_post" {
		var meta GroupPostMeta
		_ = json.Unmarshal([]byte(apr.MetadataJSON), &meta)
		routed := o.draftGroupRecap(ctx, meta.SourceKind, meta.ShareTitle, nil, apr.Body, meta.ShareLink, extraGuidance)
		targetID := apr.TargetUserID
		if routed.ChatID < 0 {
			if grp, ok := o.wl.LookupApprovalGroup(routed.ChatID); ok {
				targetID = grp.ChatID
				meta.GroupName = grp.Name
			}
		}
		if strings.TrimSpace(routed.Rationale) != "" {
			meta.Rationale = routed.Rationale
		}
		metaBytes, _ := json.Marshal(meta)
		if err := o.store.UpdateApprovalTarget(ctx, apr.ID, targetID, string(metaBytes)); err != nil {
			return apr, err
		}
		if err := o.store.UpdateApprovalDraft(ctx, apr.ID, routed.Message, string(metaBytes)); err != nil {
			return apr, err
		}
		apr.TargetUserID = targetID
		apr.Body = routed.Message
		apr.MetadataJSON = string(metaBytes)
		return apr, nil
	}
	if apr.Kind != "proactive_dm" {
		return apr, errors.New("only proactive_dm and group_post approvals can be redrafted")
	}
	user, ok := o.lookupUser(ctx, apr.TargetUserID)
	if !ok {
		return apr, policy.ErrUnknownRecipient
	}
	var existingMeta ProactiveDMMeta
	_ = json.Unmarshal([]byte(apr.MetadataJSON), &existingMeta)

	var draft OutreachDraftResult
	var nextMeta ProactiveDMMeta
	if existingMeta.SourceKind != "" {
		draft = o.draftInterestHeadsUp(ctx, user, existingMeta.SourceKind, existingMeta.ShareTitle, apr.Body, existingMeta.ShareLink, extraGuidance)
		nextMeta = ProactiveDMMeta{
			Options:        draft.Options,
			Rationale:      draft.Rationale,
			RelevanceScore: existingMeta.RelevanceScore,
			SourceKind:     existingMeta.SourceKind,
			ShareTitle:     existingMeta.ShareTitle,
			ShareLink:      existingMeta.ShareLink,
		}
	} else {
		var ticket store.Ticket
		if apr.TicketID != "" {
			if t, tErr := o.store.GetTicket(ctx, apr.TicketID); tErr == nil {
				ticket = t
			}
		}
		if ticket.Question == "" {
			ticket.Question = apr.Body
			ticket.Title = apr.TicketID
		}
		draft = o.draftGapOutreach(ctx, user, ticket, "", extraGuidance)
		nextMeta = ProactiveDMMeta{Options: draft.Options}
	}
	metaBytes, _ := json.Marshal(nextMeta)
	if err := o.store.UpdateApprovalDraft(ctx, apr.ID, draft.Message, string(metaBytes)); err != nil {
		return apr, err
	}
	apr.Body = draft.Message
	apr.MetadataJSON = string(metaBytes)
	return apr, nil
}

func sanitizeOptions(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{})
	for _, raw := range in {
		t := truncateRunes(strings.TrimSpace(raw), 32)
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
		if len(out) >= 4 {
			break
		}
	}
	return out
}

func parseProactiveDMOptions(metaJSON string) []string {
	var meta ProactiveDMMeta
	if err := json.Unmarshal([]byte(metaJSON), &meta); err == nil {
		if opts := sanitizeOptions(meta.Options); len(opts) > 0 {
			return opts
		}
	}
	return []string{"확인 완료", "추가 확인 필요"}
}

func buildOutreachMarkup(refID string, options []string) *telegram.InlineKeyboardMarkup {
	opts := sanitizeOptions(options)
	if len(opts) == 0 {
		opts = []string{"확인 완료", "추가 확인 필요"}
	}
	rows := make([][]telegram.InlineKeyboardButton, 0, len(opts)+1)
	for i, label := range opts {
		rows = append(rows, []telegram.InlineKeyboardButton{
			{Text: label, CallbackData: fmt.Sprintf("opt:%s:%d", refID, i)},
		})
	}
	rows = append(rows, []telegram.InlineKeyboardButton{
		{Text: "7일 알림 끄기", CallbackData: "mute7d"},
	})
	return &telegram.InlineKeyboardMarkup{InlineKeyboard: rows}
}

func buildGroupOutreachMarkup(refID string, options []string) *telegram.InlineKeyboardMarkup {
	opts := sanitizeOptions(options)
	if len(opts) == 0 {
		opts = []string{"확인 완료", "추가 확인 필요"}
	}
	rows := make([][]telegram.InlineKeyboardButton, 0, len(opts))
	for i, label := range opts {
		rows = append(rows, []telegram.InlineKeyboardButton{
			{Text: label, CallbackData: fmt.Sprintf("opt:%s:%d", refID, i)},
		})
	}
	return &telegram.InlineKeyboardMarkup{InlineKeyboard: rows}
}

func isAutomatedSender(from string) bool {
	addr := strings.ToLower(strings.TrimSpace(from))
	if idx := strings.IndexByte(addr, '<'); idx >= 0 {
		if end := strings.IndexByte(addr[idx:], '>'); end > 0 {
			addr = strings.TrimSpace(addr[idx+1 : idx+end])
		}
	}
	at := strings.IndexByte(addr, '@')
	if at <= 0 {
		return false
	}
	local := addr[:at]
	automatedTokens := []string{
		"no-reply", "noreply", "donotreply", "do-not-reply", "do_not_reply",
		"mailer-daemon", "postmaster", "bounce", "bounces", "automated",
		"notifications", "notification", "calendar-notification", "drive-shares-noreply",
		"updates-noreply", "auto-confirm", "alert", "alerts",
	}
	for _, tok := range automatedTokens {
		if local == tok || strings.Contains(local, tok) {
			return true
		}
	}
	return false
}

func isPendingChoice(choice string) bool {
	lower := strings.ToLower(strings.TrimSpace(choice))
	for _, kw := range []string{"확인 중", "추가 확인", "추후", "later", "need to check", "pending"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func formatQuestion(user config.User, t store.Ticket, maxChars int) string {
	prefix := user.Honorific
	if prefix == "" {
		prefix = user.DisplayName
	}
	msg := fmt.Sprintf("%s, [%s] %s", prefix, t.ID, t.Question)
	return truncateRunes(msg, maxChars)
}

func parseSnoozeRequest(text string) (time.Duration, bool) {
	lower := strings.ToLower(strings.TrimSpace(text))
	if strings.HasPrefix(lower, "/snooze") || strings.Contains(lower, "mute 7d") {
		return 7 * 24 * time.Hour, true
	}
	if strings.Contains(lower, "휴가") || strings.Contains(lower, "vacation") || strings.Contains(lower, "out of office") {
		if strings.Contains(lower, "2주") || strings.Contains(lower, "2 week") || strings.Contains(lower, "two week") {
			return 14 * 24 * time.Hour, true
		}
		return 7 * 24 * time.Hour, true
	}
	return 0, false
}

func senderID(msg *telegram.Message) int64 {
	if msg.From != nil {
		return msg.From.ID
	}
	return msg.Chat.ID
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	if max <= 3 {
		return string(runes[:max])
	}
	return string(runes[:max-3]) + "..."
}

func (o *Orchestrator) lookupUser(ctx context.Context, telegramID int64) (config.User, bool) {
	if u, ok := o.wl.LookupUser(telegramID); ok {
		return u, true
	}
	if o.store == nil {
		return config.User{}, false
	}
	du, found, err := o.store.GetDynamicUser(ctx, telegramID)
	if err != nil || !found {
		return config.User{}, false
	}
	return config.User{
		TelegramID:  du.TelegramID,
		Handle:      du.Handle,
		DisplayName: du.DisplayName,
		Emails:      []string{du.Email},
		Tier:        config.Tier(du.Tier),
		Timezone:    du.Timezone,
	}, true
}

type onboardingMeta struct {
	OnboardingID string `json:"onboarding_id"`
	Email        string `json:"email"`
	DisplayName  string `json:"display_name"`
	Handle       string `json:"handle"`
}

func (o *Orchestrator) handleUnlistedDM(ctx context.Context, msg *telegram.Message) error {
	userID := senderID(msg)
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		o.log.Warn("ignored telegram DM from unlisted user", "user_id", userID)
		return nil
	}

	// Step 1 of 20-second colleague onboarding: corporate email submission -> 6-digit OTP email.
	if addr, ok := extractCorporateEmail(text); ok {
		if !o.wl.IsAllowedEmailDomain(addr) {
			o.log.Warn("ignored onboarding email outside allowlisted domains", "user_id", userID)
			return nil
		}
		if existing, found := o.wl.LookupEmail(addr); found && existing.Tier == config.TierNeverDM {
			o.log.Warn("blocked onboarding for never_dm_observer_only email", "user_id", userID)
			return nil
		}
		code, err := o.otpGen()
		if err != nil {
			return err
		}
		displayName := ""
		handle := ""
		if msg.From != nil {
			displayName = strings.TrimSpace(msg.From.FirstName)
			if msg.From.Username != "" {
				handle = "@" + strings.TrimPrefix(msg.From.Username, "@")
			}
		}
		if displayName == "" {
			displayName = addr
		}
		if _, err := o.store.CreateOnboarding(ctx, store.OnboardingRequest{
			TelegramID:  userID,
			Handle:      handle,
			DisplayName: displayName,
			Email:       addr,
			OTPHash:     hashOTP(code),
			ExpiresAt:   time.Now().UTC().Add(10 * time.Minute),
		}); err != nil {
			return err
		}
		if o.mail == nil {
			return errors.New("orchestrator: email sender not configured for onboarding OTP")
		}
		dec, err := o.mail.SendReply(ctx, policy.EmailRequest{
			To:            addr,
			Subject:       "GhostTeam Verification Code",
			Body:          fmt.Sprintf("Your 6-digit GhostTeam verification code is: %s\nValid for 10 minutes.", code),
			OnboardingOTP: true,
		})
		if err != nil {
			return err
		}
		if !dec.Allow {
			return nil
		}
		_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: userID,
			Kind:   policy.KindOnboardingOTP,
			Text:   truncateRunes(fmt.Sprintf("Sent a 6-digit code to %s. Reply with the code to verify.", addr), o.wl.MaxTelegramChars),
		}, nil)
		return err
	}

	// Step 2 of 20-second colleague onboarding: 6-digit OTP verification -> approver one-tap confirmation.
	if code, ok := extractSixDigitOTP(text); ok {
		req, err := o.store.GetLatestPendingOnboarding(ctx, userID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if time.Now().UTC().After(req.ExpiresAt) {
			_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID: userID,
				Kind:   policy.KindOnboardingOTP,
				Text:   "Verification code expired. Send your corporate email again.",
			}, nil)
			return err
		}
		providedHash := hashOTP(code)
		if subtle.ConstantTimeCompare([]byte(providedHash), []byte(req.OTPHash)) != 1 {
			_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID: userID,
				Kind:   policy.KindOnboardingOTP,
				Text:   "Invalid 6-digit code. Please check your corporate email and retry.",
			}, nil)
			return err
		}
		if err := o.store.MarkOnboardingOTPVerified(ctx, req.ID); err != nil {
			return err
		}
		metaBytes, _ := json.Marshal(onboardingMeta{
			OnboardingID: req.ID,
			Email:        req.Email,
			DisplayName:  req.DisplayName,
			Handle:       req.Handle,
		})
		aprID, err := o.store.CreateApproval(ctx, store.Approval{
			Kind:         "onboarding",
			TargetUserID: req.TelegramID,
			TargetEmail:  req.Email,
			Body:         fmt.Sprintf("Colleague OTP verified: %s (%s)", req.DisplayName, req.Email),
			MetadataJSON: string(metaBytes),
		})
		if err != nil {
			return err
		}
		o.notifyAdminsApproval(ctx, aprID, "Colleague Onboarding", fmt.Sprintf("%s (%s) verified corporate email OTP.", req.DisplayName, req.Email))
		_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: userID,
			Kind:   policy.KindOnboardingOTP,
			Text:   "Email verified. Waiting for one-tap team confirmation.",
		}, nil)
		return err
	}

	o.log.Warn("ignored telegram DM from unlisted user", "user_id", userID)
	return nil
}

func (o *Orchestrator) completeOnboardingApproval(ctx context.Context, apr store.Approval, status string, approverID int64) error {
	var meta onboardingMeta
	_ = json.Unmarshal([]byte(apr.MetadataJSON), &meta)
	if meta.OnboardingID != "" {
		_ = o.store.CompleteOnboarding(ctx, meta.OnboardingID, status, approverID)
	}
	if status != "approved" {
		return nil
	}
	if err := o.store.UpsertDynamicUser(ctx, store.DynamicUser{
		TelegramID:  apr.TargetUserID,
		Handle:      meta.Handle,
		DisplayName: meta.DisplayName,
		Email:       meta.Email,
		Tier:        string(config.TierVerifiedIn),
		Timezone:    "UTC",
		ApprovedBy:  approverID,
	}); err != nil {
		return err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   approverID,
		EventType: "colleague_onboarded",
		AfterText: meta.Email,
		Decision:  "verified_inbound",
	})
	_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID: apr.TargetUserID,
		Kind:   policy.KindDirectReply,
		Text:   truncateRunes("Approved. You are now verified to DM and forward emails.", o.wl.MaxTelegramChars),
	}, nil)
	return err
}

// RunScoutEnrichment executes Scout GhostBook pre-check plus public registry enrichment under the daily spend cap.
func (o *Orchestrator) RunScoutEnrichment(ctx context.Context, ticketID string, providers []string) (scout.Dossier, error) {
	if o.scout == nil {
		return scout.Dossier{}, errors.New("orchestrator: scout worker not configured")
	}
	t, err := o.store.GetTicket(ctx, ticketID)
	if err != nil {
		return scout.Dossier{}, err
	}
	dossier, err := o.scout.PrecheckAndEnrich(ctx, t.Title, providers)
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		TicketID:  t.ID,
		EventType: "scout_enrichment",
		AfterText: fmt.Sprintf("findings=%d spend=$%.2f", len(dossier.Findings), dossier.DailySpendUSD),
		Decision:  fmt.Sprintf("budget_exhausted=%v", dossier.BudgetExhausted),
	})
	return dossier, err
}

// SyncBoard renders all gap tickets into a Markdown /board chapter and writes it to GhostBook.
func (o *Orchestrator) SyncBoard(ctx context.Context) (string, error) {
	tickets, err := o.store.ListAllTickets(ctx)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("# Gap Tracker Board\n\n")
	b.WriteString("| Ticket | Chapter | Status | Resolution |\n")
	b.WriteString("| :--- | :--- | :--- | :--- |\n")
	for _, t := range tickets {
		res := strings.ReplaceAll(strings.TrimSpace(t.Resolution), "\n", " ")
		if res == "" {
			res = "-"
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", t.ID, t.Chapter, t.Status, res)
	}
	md := b.String()
	if o.book != nil {
		if err := o.book.PatchChapter(ctx, "board", "ghostteam: sync /board gap tracker", md); err != nil {
			return md, err
		}
	}
	return md, nil
}

// ApplyCitedPatch checks invariants via DecisionGate first, halting on conflict, before patching GhostBook and syncing /board.
func (o *Orchestrator) ApplyCitedPatch(ctx context.Context, user config.User, ticketID, chapter, citation, proposedContent string) (string, error) {
	check, err := o.gate.CheckContradiction(ctx, chapter, proposedContent)
	if err != nil {
		return "", err
	}
	if check.Conflict {
		if err := o.escalateConflict(ctx, user, ticketID, proposedContent, check.Reason); err != nil {
			return "", err
		}
		return "conflict_halted", nil
	}

	body := fmt.Sprintf("%s\n\nSource: %s (%s)", strings.TrimSpace(proposedContent), strings.TrimSpace(citation), time.Now().UTC().Format("2006-01-02"))
	commitMsg := fmt.Sprintf("ghostteam: update %s (%s)", strings.TrimSpace(chapter), strings.TrimSpace(ticketID))
	if o.book != nil {
		if err := o.book.PatchChapter(ctx, chapter, commitMsg, body); err != nil {
			return "", err
		}
	}
	if ticketID != "" {
		_ = o.store.UpdateTicketStatus(ctx, ticketID, "resolved", strings.TrimSpace(citation))
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		TicketID:  ticketID,
		ActorID:   user.TelegramID,
		EventType: "chapter_patched",
		AfterText: body,
		Decision:  "patched:" + chapter,
	})
	_, _ = o.SyncBoard(ctx)
	return "patched", nil
}

type stagingPromotionMeta struct {
	BranchName string `json:"branch_name"`
	TargetHost string `json:"target_host"`
}

// PrepareStagingProposal runs verification gates and either auto-deploys to the isolated staging sandbox
// followed by live and soak tests (when AutoDeployEnabled is true) or queues a pilot_admin approval.
// Global /pause always halts autonomous staging deployments fail-closed.
func (o *Orchestrator) PrepareStagingProposal(ctx context.Context, req builder.ProposalRequest) (string, builder.ProposalResult, error) {
	if o.builder == nil {
		return "", builder.ProposalResult{}, builder.ErrNotConfigured
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return "", builder.ProposalResult{}, err
	} else if paused {
		return "paused", builder.ProposalResult{}, policy.ErrSystemPaused
	}
	res, err := o.builder.PrepareStagingBranch(ctx, req)
	if err != nil {
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			TicketID:  req.TicketID,
			EventType: "staging_gate_failed",
			AfterText: fmt.Sprintf("branch=%s failed_gate=%s", req.BranchName, res.FailedGate),
			Decision:  "blocked",
		})
		return "blocked", res, err
	}

	if o.builder.AutoDeployEnabled() {
		if err := o.builder.DeployStaging(ctx, res.BranchName, res.TargetHost); err != nil {
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				TicketID:  res.TicketID,
				EventType: "staging_auto_deploy_failed",
				AfterText: fmt.Sprintf("%s -> %s: %v", res.BranchName, res.TargetHost, err),
				Decision:  "failed",
			})
			return "auto_deploy_failed", res, err
		}
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			TicketID:  res.TicketID,
			EventType: "staging_auto_deployed",
			AfterText: fmt.Sprintf("%s -> %s (pr_auto_approved=%v)", res.BranchName, res.TargetHost, res.PRAutoApproved),
			Decision:  "deployed",
		})
		post, err := o.builder.VerifyStagingLive(ctx, res.BranchName, res.TargetHost)
		if err != nil {
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				TicketID:  res.TicketID,
				EventType: "staging_live_soak_failed",
				AfterText: fmt.Sprintf("%s -> %s failed=%s", res.BranchName, res.TargetHost, post.FailedCheck),
				Decision:  "failed",
			})
			o.notifyAdminsInfo(ctx, fmt.Sprintf("[Staging Alert] %s deployed to %s, live/soak failed at %s", res.BranchName, res.TargetHost, post.FailedCheck))
			return "auto_deployed_live_failed", res, err
		}
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			TicketID:  res.TicketID,
			EventType: "staging_live_soak_passed",
			AfterText: fmt.Sprintf("%s -> %s live=%v soak=%v", res.BranchName, res.TargetHost, post.LivePassed, post.SoakPassed),
			Decision:  "verified",
		})
		o.notifyAdminsInfo(ctx, fmt.Sprintf("[Staging Verified] %s auto-deployed to %s; live and soak tests passed.", res.BranchName, res.TargetHost))
		stagingURL := "https://" + strings.TrimPrefix(strings.TrimPrefix(res.TargetHost, "https://"), "http://")
		o.NotifyInterestedTeammates(ctx, "staging_release", "rel:"+res.BranchName,
			fmt.Sprintf("New staging release on %s (%s)", res.TargetHost, res.BranchName),
			fmt.Sprintf("Branch %s passed all verification gates and live/soak checks on %s.", res.BranchName, res.TargetHost),
			stagingURL)
		o.QueueGroupRecapApproval(ctx, "staging_release", "grp:rel:"+res.BranchName,
			fmt.Sprintf("Staging release live: %s", res.BranchName),
			nil,
			fmt.Sprintf("Branch %s passed verification gates and live/soak checks on %s.", res.BranchName, res.TargetHost),
			stagingURL)
		return "auto_deployed_and_verified", res, nil
	}

	metaBytes, _ := json.Marshal(stagingPromotionMeta{
		BranchName: res.BranchName,
		TargetHost: res.TargetHost,
	})
	aprID, err := o.store.CreateApproval(ctx, store.Approval{
		Kind:         "staging_promotion",
		TicketID:     res.TicketID,
		Body:         fmt.Sprintf("Deploy verified branch %s to %s (%d gates passed)", res.BranchName, res.TargetHost, len(res.GateResults)),
		MetadataJSON: string(metaBytes),
	})
	if err != nil {
		return "", res, err
	}
	o.notifyAdminsApproval(ctx, aprID, "Staging Promotion", fmt.Sprintf("%s -> %s (%d gates passed)", res.BranchName, res.TargetHost, len(res.GateResults)))
	return "queued_approval:" + aprID, res, nil
}

func (o *Orchestrator) executeStagingPromotion(ctx context.Context, apr store.Approval, adminID int64) error {
	if o.builder == nil {
		return builder.ErrNotConfigured
	}
	var meta stagingPromotionMeta
	if err := json.Unmarshal([]byte(apr.MetadataJSON), &meta); err != nil {
		return err
	}
	if err := o.builder.DeployStaging(ctx, meta.BranchName, meta.TargetHost); err != nil {
		return err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		TicketID:  apr.TicketID,
		ActorID:   adminID,
		EventType: "staging_deployed",
		AfterText: fmt.Sprintf("%s -> %s", meta.BranchName, meta.TargetHost),
		Decision:  "deployed",
	})
	post, err := o.builder.VerifyStagingLive(ctx, meta.BranchName, meta.TargetHost)
	if err != nil {
		return err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		TicketID:  apr.TicketID,
		ActorID:   adminID,
		EventType: "staging_live_soak_passed",
		AfterText: fmt.Sprintf("%s -> %s live=%v soak=%v", meta.BranchName, meta.TargetHost, post.LivePassed, post.SoakPassed),
		Decision:  "verified",
	})
	o.NotifyInterestedTeammates(ctx, "staging_release", "rel:"+meta.BranchName,
		fmt.Sprintf("New staging release on %s (%s)", meta.TargetHost, meta.BranchName),
		fmt.Sprintf("Approved staging release %s passed live and soak verification on %s.", meta.BranchName, meta.TargetHost),
		"https://"+strings.TrimPrefix(strings.TrimPrefix(meta.TargetHost, "https://"), "http://"))
	o.QueueGroupRecapApproval(ctx, "staging_release", "grp:rel:"+meta.BranchName,
		fmt.Sprintf("Staging release live: %s", meta.BranchName),
		nil,
		fmt.Sprintf("Approved staging release %s passed live and soak verification on %s.", meta.BranchName, meta.TargetHost),
		"https://"+strings.TrimPrefix(strings.TrimPrefix(meta.TargetHost, "https://"), "http://"))
	return nil
}

func (o *Orchestrator) notifyAdminsInfo(ctx context.Context, text string) {
	if o.tg == nil {
		return
	}
	for _, admin := range o.wl.AdminUsers() {
		_, _ = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   text,
		}, nil)
	}
}

func (o *Orchestrator) notifyAdminsHTML(ctx context.Context, text string) {
	if o.tg == nil {
		return
	}
	for _, admin := range o.wl.AdminUsers() {
		_, _ = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID:    admin.TelegramID,
			Kind:      policy.KindAdminControl,
			Text:      truncateRunes(text, o.directReplyLimit()),
			ParseMode: "HTML",
		}, nil)
	}
}

func (o *Orchestrator) boardSummaryText(ctx context.Context) (string, error) {
	tickets, err := o.store.ListAllTickets(ctx)
	if err != nil {
		return "", err
	}
	var openCnt, resolvedCnt, conflictCnt int
	for _, t := range tickets {
		switch t.Status {
		case "resolved":
			resolvedCnt++
		case "conflict_halted":
			conflictCnt++
		default:
			openCnt++
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<b>Gap Board</b> · %d open · %d resolved · %d halted\n\n", openCnt, resolvedCnt, conflictCnt)
	for _, t := range tickets {
		fmt.Fprintf(&b, "• <code>%s</code> [%s] %s\n", html.EscapeString(t.ID), html.EscapeString(t.Status), html.EscapeString(t.Title))
	}
	if o.wl.GhostbookURL != "" {
		boardURL := strings.TrimRight(o.wl.GhostbookURL, "/") + "/board"
		fmt.Fprintf(&b, "\n<a href=\"%s\">Open Master Book /board</a>", html.EscapeString(boardURL))
	}
	return strings.TrimSpace(b.String()), nil
}

func generateSixDigitOTP() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func hashOTP(code string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(code)))
	return hex.EncodeToString(sum[:])
}

func extractCorporateEmail(text string) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(text))
	for _, f := range fields {
		clean := strings.Trim(f, "<>,.;:")
		if strings.Count(clean, "@") == 1 && !strings.HasPrefix(clean, "@") && !strings.HasSuffix(clean, "@") {
			parts := strings.SplitN(clean, "@", 2)
			if strings.Contains(parts[1], ".") {
				return strings.ToLower(clean), true
			}
		}
	}
	return "", false
}

func (o *Orchestrator) RenderCalendarFeed(ctx context.Context) (string, error) {
	meetings, err := o.store.ListMeetings(ctx, "scheduled")
	if err != nil {
		return "", err
	}
	events := make([]calendar.Event, 0, len(meetings))
	for _, m := range meetings {
		events = append(events, calendar.Event{
			UID:            m.UID,
			Sequence:       m.Sequence,
			Method:         m.Method,
			Summary:        m.Summary,
			Location:       m.Location,
			MeetingURL:     m.MeetingURL,
			OrganizerEmail: m.OrganizerEmail,
			Attendees:      m.Attendees,
			StartUTC:       m.StartUTC,
			EndUTC:         m.EndUTC,
		})
	}
	return calendar.BuildFeedICS(o.wl.TeamID+" Agent Schedule", events, time.Now().UTC()), nil
}

func (o *Orchestrator) handleInboundCalendarICS(ctx context.Context, senderEmail, rawICS string) error {
	ev, err := calendar.ParseICS(rawICS)
	if err != nil {
		return err
	}
	organizer := ev.OrganizerEmail
	if organizer == "" {
		organizer = strings.ToLower(strings.TrimSpace(senderEmail))
		ev.OrganizerEmail = organizer
	}
	meetingKey := ev.InstanceKey()

	existingMtg, existingErr := o.store.GetMeeting(ctx, meetingKey)

	if ev.Method == calendar.MethodCancel {
		if existingErr == nil && existingMtg.BotID != "" && o.recall != nil {
			if err := o.recall.DeleteBot(ctx, existingMtg.BotID); err != nil {
				o.log.Warn("failed to delete recall bot for cancelled meeting", "uid", meetingKey, "bot_id", existingMtg.BotID, "err", err)
			}
		}
		if err := o.store.UpsertMeeting(ctx, store.Meeting{
			UID:            meetingKey,
			Sequence:       ev.Sequence,
			Method:         ev.Method,
			Summary:        ev.Summary,
			OrganizerEmail: organizer,
			Attendees:      ev.Attendees,
			Location:       ev.Location,
			MeetingURL:     ev.MeetingURL,
			StartUTC:       ev.StartUTC,
			EndUTC:         ev.EndUTC,
			Status:         "cancelled",
			RSVPStatus:     "CANCELLED",
			RawICS:         rawICS,
		}); err != nil {
			return err
		}
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			EventType: "meeting_cancelled",
			AfterText: fmt.Sprintf("%s (%s)", ev.Summary, meetingKey),
			Decision:  "cancelled",
		})
		return nil
	}

	// Past occurrence backfill (e.g., Google Calendar "Synced invitation" for historical series dates):
	// archive in SQLite without sending retroactive RSVPs or launching a meeting bot.
	// Recurring master series with future occurrences remain active even if their initial DTSTART was in the past.
	now := time.Now().UTC()
	hasFutureRecurrence := ev.RRule != "" && len(ev.ExpandOccurrences(now, now.Add(30*24*time.Hour))) > 0
	isPast := !hasFutureRecurrence && ((!ev.EndUTC.IsZero() && ev.EndUTC.Before(now)) ||
		(ev.EndUTC.IsZero() && !ev.StartUTC.IsZero() && ev.StartUTC.Before(now.Add(-2*time.Hour))))
	if isPast {
		return o.store.UpsertMeeting(ctx, store.Meeting{
			UID:            meetingKey,
			Sequence:       ev.Sequence,
			Method:         ev.Method,
			RRule:          ev.RRule,
			Summary:        ev.Summary,
			OrganizerEmail: organizer,
			Attendees:      ev.Attendees,
			Location:       ev.Location,
			MeetingURL:     ev.MeetingURL,
			StartUTC:       ev.StartUTC,
			EndUTC:         ev.EndUTC,
			Status:         "past",
			RSVPStatus:     "PAST",
			RawICS:         rawICS,
		})
	}

	sameTime := existingErr == nil && existingMtg.StartUTC.Equal(ev.StartUTC)
	sameURL := existingErr == nil && strings.EqualFold(strings.TrimSpace(existingMtg.MeetingURL), strings.TrimSpace(ev.MeetingURL))
	alreadyHasBot := existingErr == nil && existingMtg.Status == "scheduled" && sameTime && sameURL &&
		(existingMtg.BotID != "" || existingMtg.MeetingURL != "")

	if err := o.store.UpsertMeeting(ctx, store.Meeting{
		UID:            meetingKey,
		Sequence:       ev.Sequence,
		Method:         ev.Method,
		RRule:          ev.RRule,
		Summary:        ev.Summary,
		OrganizerEmail: organizer,
		Attendees:      ev.Attendees,
		Location:       ev.Location,
		MeetingURL:     ev.MeetingURL,
		StartUTC:       ev.StartUTC,
		EndUTC:         ev.EndUTC,
		Status:         "scheduled",
		RSVPStatus:     calendar.PartStatAccepted,
		RawICS:         rawICS,
	}); err != nil {
		return err
	}

	replyICS := calendar.BuildReplyICS(ev, o.wl.EmailAddress, calendar.PartStatAccepted, now)
	_, err = o.mail.SendReply(ctx, policy.EmailRequest{
		To:           organizer,
		Subject:      "Accepted: " + ev.Summary,
		Body:         fmt.Sprintf("Accepted %s (%s).", ev.Summary, ev.StartUTC.UTC().Format(time.RFC3339)),
		CalendarRSVP: true,
		Attachments: []policy.EmailAttachment{
			{
				Filename:      "invite.ics",
				ContentType:   "text/calendar; method=REPLY; charset=UTF-8",
				ContentBase64: base64.StdEncoding.EncodeToString([]byte(replyICS)),
			},
		},
	})
	if err != nil {
		return err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		EventType: "meeting_rsvp_accepted",
		AfterText: fmt.Sprintf("%s (%s) url=%s", ev.Summary, meetingKey, ev.MeetingURL),
		Decision:  "accepted",
	})

	// Recurring series expand upcoming non-cancelled occurrences over the scheduling horizon
	// instead of launching directly on the historical master DTSTART.
	if ev.RRule != "" {
		_, _ = o.ScheduleUpcomingRecurringBots(ctx, now, 48*time.Hour)
		return nil
	}

	// Schedule a silent Recall.ai notetaker bot strictly for upcoming or currently active meetings
	// (never for historical synced backfill, and never duplicating an unchanged scheduled instance).
	if o.recall != nil && ev.MeetingURL != "" && !alreadyHasBot && !ev.StartUTC.IsZero() {
		if paused, pErr := o.store.IsPaused(ctx); pErr == nil && !paused {
			if existingErr == nil && existingMtg.BotID != "" && (!sameTime || !sameURL) {
				_ = o.recall.DeleteBot(ctx, existingMtg.BotID)
			}
			var joinAt *time.Time
			earlyStart := ev.StartUTC.UTC().Add(-1 * time.Minute)
			if earlyStart.After(now.Add(time.Minute)) {
				joinAt = &earlyStart
			} else if ev.EndUTC.Before(now.Add(2 * time.Minute)) {
				return nil
			}
			bot, bErr := o.recall.CreateBot(ctx, recall.BotRequest{
				MeetingURL: ev.MeetingURL,
				JoinAt:     joinAt,
				Metadata: map[string]string{
					"team_id":     o.wl.TeamID,
					"meeting_uid": meetingKey,
					"organizer":   organizer,
				},
			})
			if bErr == nil {
				_ = o.store.SetMeetingBotID(ctx, meetingKey, bot.ID)
				_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
					EventType: "meeting_bot_scheduled",
					AfterText: fmt.Sprintf("bot_id=%s uid=%s url=%s", bot.ID, meetingKey, ev.MeetingURL),
					Decision:  "scheduled",
				})
			} else {
				o.log.Warn("failed to schedule recall bot from calendar invite", "uid", meetingKey, "err", bErr)
			}
		}
	}
	return nil
}

// ScheduleUpcomingRecurringBots expands active recurring series within [now+2m, now+horizon],
// skips any cancelled or already-scheduled RECURRENCE-ID occurrence, and schedules Recall bots with join_at.
func (o *Orchestrator) ScheduleUpcomingRecurringBots(ctx context.Context, now time.Time, horizon time.Duration) (int, error) {
	if o.recall == nil {
		return 0, nil
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return 0, err
	} else if paused {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if horizon <= 0 {
		horizon = 48 * time.Hour
	}

	series, err := o.store.ListRecurringMeetings(ctx)
	if err != nil {
		return 0, err
	}
	scheduled := 0
	from := now.Add(2 * time.Minute)
	to := now.Add(horizon)

	for _, master := range series {
		if strings.TrimSpace(master.RawICS) == "" || strings.TrimSpace(master.MeetingURL) == "" {
			continue
		}
		ev, err := calendar.ParseICS(master.RawICS)
		if err != nil {
			continue
		}
		if ev.MeetingURL == "" {
			ev.MeetingURL = master.MeetingURL
		}
		for _, occ := range ev.ExpandOccurrences(from, to) {
			occKey := occ.InstanceKey()
			if existing, err := o.store.GetMeeting(ctx, occKey); err == nil {
				if existing.Status == "cancelled" || existing.Status == "scheduled" || existing.Status == "pending_approval" {
					continue
				}
			}
			joinAt := occ.StartUTC.UTC().Add(-1 * time.Minute)
			bot, err := o.recall.CreateBot(ctx, recall.BotRequest{
				MeetingURL: ev.MeetingURL,
				JoinAt:     &joinAt,
				Metadata: map[string]string{
					"team_id":     o.wl.TeamID,
					"meeting_uid": occKey,
					"organizer":   master.OrganizerEmail,
				},
			})
			if err != nil {
				o.log.Warn("recurring recall schedule failed", "uid", occKey, "err", err)
				continue
			}
			_ = o.store.UpsertMeeting(ctx, store.Meeting{
				UID:            occKey,
				Sequence:       occ.Sequence,
				Method:         calendar.MethodRequest,
				Summary:        occ.Summary,
				OrganizerEmail: master.OrganizerEmail,
				Attendees:      occ.Attendees,
				Location:       occ.Location,
				MeetingURL:     ev.MeetingURL,
				StartUTC:       occ.StartUTC,
				EndUTC:         occ.EndUTC,
				Status:         "scheduled",
				RSVPStatus:     calendar.PartStatAccepted,
				BotID:          bot.ID,
			})
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				EventType: "meeting_bot_scheduled",
				AfterText: fmt.Sprintf("bot_id=%s uid=%s url=%s join_at=%s", bot.ID, occKey, ev.MeetingURL, joinAt.Format(time.RFC3339)),
				Decision:  "scheduled",
			})
			scheduled++
		}
	}
	return scheduled, nil
}

type meetingJoinMeta struct {
	MeetingURL  string `json:"meeting_url"`
	RequestedBy int64  `json:"requested_by"`
}

func (o *Orchestrator) handleRunWorkerCommand(ctx context.Context, admin config.User, text string) error {
	if o.cloudrun == nil {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   "Cloud Run Job worker is not configured (set CLOUDRUN_JOB_NAME).",
		}, nil)
		return err
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return err
	} else if paused {
		return policy.ErrSystemPaused
	}
	parts := strings.Fields(strings.TrimSpace(text))
	kind := "ping"
	payloadJSON := "{}"
	if len(parts) >= 2 {
		kind = strings.ToLower(strings.TrimSpace(parts[1]))
	}
	if kind == "web_snapshot" && len(parts) >= 3 {
		b, _ := json.Marshal(map[string]string{"url": strings.TrimSpace(parts[2])})
		payloadJSON = string(b)
	}
	if (kind == "agent" || kind == "agent_task") && len(parts) >= 3 {
		kind = "agent_task"
		objective := strings.TrimSpace(strings.Join(parts[2:], " "))
		b, _ := json.Marshal(map[string]any{
			"objective": objective,
			"max_turns": 20,
		})
		payloadJSON = string(b)
	}
	exec, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		Kind:        kind,
		PayloadJSON: payloadJSON,
	})
	if err != nil {
		_, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   fmt.Sprintf("Cloud Run dispatch failed: %v", err),
		}, nil)
		return sErr
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   admin.TelegramID,
		EventType: "cloudrun_job_dispatched",
		AfterText: fmt.Sprintf("kind=%s exec=%s result=%s", exec.Kind, exec.Name, exec.ResultGCSURI),
		Decision:  "dispatched",
	})
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID:    admin.TelegramID,
		Kind:      policy.KindAdminControl,
		Text:      fmt.Sprintf("<b>Cloud Run Worker Dispatched</b>\n• Kind: <code>%s</code>\n• Task: <code>%s</code>\n• Execution: <code>%s</code>", html.EscapeString(exec.Kind), html.EscapeString(exec.TaskID), html.EscapeString(exec.Name)),
		ParseMode: "HTML",
	}, nil)
	return err
}

// handleSelfImproveCommand launches a PR-first Cloud Run coding sandbox targeting GhostBook or GhostTeam
// with strict guardrails: feature branch only, mandatory go vet + go test -race, zero PII, and no direct pushes to main.
func (o *Orchestrator) handleSelfImproveCommand(ctx context.Context, admin config.User, text string) error {
	if o.cloudrun == nil {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   "Self-improvement sandbox is not configured (set CLOUDRUN_JOB_NAME).",
		}, nil)
		return err
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return err
	} else if paused {
		return policy.ErrSystemPaused
	}
	parts := strings.Fields(strings.TrimSpace(text))
	if len(parts) < 3 {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   "Usage: /improve <owner/repo> <sanitized engineering task>",
		}, nil)
		return err
	}
	repo := strings.TrimSpace(parts[1])
	if !strings.Contains(repo, "/") || strings.Contains(repo, "..") || strings.Contains(repo, " ") {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   "Specify repo as owner/name (for example: acme/ghostbook or acme/ghostteam).",
		}, nil)
		return err
	}
	taskDesc := strings.TrimSpace(strings.Join(parts[2:], " "))
	objective := fmt.Sprintf(
		"PR-FIRST SELF-IMPROVEMENT TASK for GitHub repository %s.\n"+
			"Objective: %s\n\n"+
			"Mandatory guardrails:\n"+
			"1. Clone https://github.com/%s.git into /workspace/repo on a new feature branch (agent/improve-...). NEVER push directly to main.\n"+
			"2. Implement minimal, idiomatic Go changes plus deterministic unit tests.\n"+
			"3. Run `gofmt -l .`, `go vet ./...`, and `go test -race -count=1 ./...` and confirm 100%% pass.\n"+
			"4. ZERO PII OR SECRETS: Verify no real private organization names, personal emails, Telegram IDs, or credentials exist in git diff.\n"+
			"5. NEVER weaken internal/policy or secret-handling guardrails.\n"+
			"6. If SELF_IMPROVE_GITHUB_TOKEN is set in the environment, push the feature branch and open a GitHub Pull Request via the GitHub REST API; otherwise save the verified `git diff` summary in the final report for human review.",
		repo, taskDesc, repo,
	)
	payloadBytes, _ := json.Marshal(map[string]any{
		"objective": objective,
		"repo":      repo,
		"mode":      "self_improve_pr",
		"max_turns": 25,
	})
	exec, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		Kind:        "agent_task",
		PayloadJSON: string(payloadBytes),
	})
	if err != nil {
		_, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   fmt.Sprintf("Self-improve dispatch failed: %v", err),
		}, nil)
		return sErr
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   admin.TelegramID,
		EventType: "self_improve_dispatched",
		AfterText: fmt.Sprintf("repo=%s exec=%s task=%s", repo, exec.Name, truncateRunes(taskDesc, 200)),
		Decision:  "dispatched_pr_sandbox",
	})
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID:    admin.TelegramID,
		Kind:      policy.KindAdminControl,
		Text:      fmt.Sprintf("<b>Self-Improvement Sandbox Dispatched</b>\n• Repo: <code>%s</code>\n• Mode: PR-first (never pushes to main)\n• Execution: <code>%s</code>", html.EscapeString(repo), html.EscapeString(exec.Name)),
		ParseMode: "HTML",
	}, nil)
	return err
}

func (o *Orchestrator) handleAskCommand(ctx context.Context, admin config.User, text string) error {
	parts := strings.Fields(strings.TrimSpace(text))
	if len(parts) < 2 {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   "Usage: /ask <ticket_id>",
		}, nil)
		return err
	}
	t, err := o.store.GetTicket(ctx, parts[1])
	if err != nil {
		_, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   fmt.Sprintf("Ticket %s not found.", parts[1]),
		}, nil)
		return sErr
	}
	if len(t.Owners) == 0 {
		_, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   fmt.Sprintf("Ticket %s has no configured owner.", t.ID),
		}, nil)
		return sErr
	}
	status, err := o.DispatchGapQuestion(ctx, t.ID, t.Owners[0])
	if err != nil {
		_, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   fmt.Sprintf("Dispatch %s blocked: %v", t.ID, err),
		}, nil)
		return sErr
	}
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID: admin.TelegramID,
		Kind:   policy.KindAdminControl,
		Text:   fmt.Sprintf("Dispatched %s -> %s", t.ID, status),
	}, nil)
	return err
}

func (o *Orchestrator) handleJoinMeetingCommand(ctx context.Context, user config.User, text string) error {
	if o.recall == nil {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   "Meeting bot integration is not configured.",
		}, nil)
		return err
	}
	parts := strings.Fields(strings.TrimSpace(text))
	if len(parts) < 2 {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   "Usage: /join https://meet.google.com/...",
		}, nil)
		return err
	}
	meetingURL, err := recall.ValidateMeetingURL(parts[1])
	if err != nil {
		_, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   "Unsupported meeting URL. Use a Google Meet, Zoom, or Teams HTTPS link.",
		}, nil)
		return sErr
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return err
	} else if paused {
		return policy.ErrSystemPaused
	}

	if user.Tier != config.TierPilotAdmin {
		metaBytes, _ := json.Marshal(meetingJoinMeta{
			MeetingURL:  meetingURL,
			RequestedBy: user.TelegramID,
		})
		aprID, err := o.store.CreateApproval(ctx, store.Approval{
			Kind:         "meeting_join",
			TargetUserID: user.TelegramID,
			Body:         fmt.Sprintf("%s requested silent bot join: %s", user.DisplayName, meetingURL),
			MetadataJSON: string(metaBytes),
		})
		if err != nil {
			return err
		}
		o.notifyAdminsApproval(ctx, aprID, "Meeting Bot Join", fmt.Sprintf("%s -> %s", user.DisplayName, meetingURL))
		_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   "Queued for pilot admin approval before joining the meeting.",
		}, nil)
		return err
	}

	bot, err := o.recall.CreateBot(ctx, recall.BotRequest{
		MeetingURL: meetingURL,
		Metadata: map[string]string{
			"team_id":      o.wl.TeamID,
			"requested_by": fmt.Sprintf("%d", user.TelegramID),
		},
	})
	if err != nil {
		return err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   user.TelegramID,
		EventType: "meeting_bot_launched",
		AfterText: fmt.Sprintf("bot_id=%s url=%s", bot.ID, meetingURL),
		Decision:  "launched",
	})
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID: user.TelegramID,
		Kind:   policy.KindAdminControl,
		Text:   truncateRunes(fmt.Sprintf("Silent meeting bot launched (id=%s).", bot.ID), o.wl.MaxTelegramChars),
	}, nil)
	return err
}

func (o *Orchestrator) executeMeetingJoinApproval(ctx context.Context, apr store.Approval, adminID int64) error {
	if o.recall == nil {
		return recall.ErrNotConfigured
	}
	var meta meetingJoinMeta
	if err := json.Unmarshal([]byte(apr.MetadataJSON), &meta); err != nil {
		return err
	}
	bot, err := o.recall.CreateBot(ctx, recall.BotRequest{
		MeetingURL: meta.MeetingURL,
		Metadata: map[string]string{
			"team_id":      o.wl.TeamID,
			"requested_by": fmt.Sprintf("%d", meta.RequestedBy),
			"approved_by":  fmt.Sprintf("%d", adminID),
		},
	})
	if err != nil {
		return err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   adminID,
		EventType: "meeting_bot_launched",
		AfterText: fmt.Sprintf("bot_id=%s url=%s", bot.ID, meta.MeetingURL),
		Decision:  "approved_and_launched",
	})
	if meta.RequestedBy > 0 {
		_, _ = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: meta.RequestedBy,
			Kind:   policy.KindDirectReply,
			Text:   truncateRunes(fmt.Sprintf("Approved. Silent meeting bot joining (id=%s).", bot.ID), o.wl.MaxTelegramChars),
		}, nil)
	}
	return nil
}

func (o *Orchestrator) executeCalendarInviteApproval(ctx context.Context, apr store.Approval) error {
	pending, err := o.store.ListMeetings(ctx, "pending_approval")
	if err != nil {
		return err
	}
	for _, m := range pending {
		if strings.EqualFold(m.OrganizerEmail, apr.TargetEmail) && m.RawICS != "" {
			return o.handleInboundCalendarICS(ctx, m.OrganizerEmail, m.RawICS)
		}
	}
	return nil
}

// HandleRecallWebhook processes verified Recall.ai status, audio, chat, and transcript webhooks,
// persisting captured MP3 audio to MediaDir and all structured artifacts to SQLite idempotently.
func (o *Orchestrator) HandleRecallWebhook(ctx context.Context, ev recall.WebhookEvent) error {
	_, _ = o.store.RecordEvent(ctx, store.Event{
		Channel:     "recall",
		Direction:   "inbound",
		PayloadJSON: ev.RawPayload,
	})
	if strings.TrimSpace(ev.BotID) == "" {
		return nil
	}
	botLockAny, _ := o.botLocks.LoadOrStore(ev.BotID, &sync.Mutex{})
	botLock := botLockAny.(*sync.Mutex)
	botLock.Lock()
	defer botLock.Unlock()

	meetingUID := ""
	if ev.Metadata != nil {
		meetingUID = strings.TrimSpace(ev.Metadata["meeting_uid"])
	}
	title := ""
	if meetingUID != "" {
		if mtg, err := o.store.GetMeeting(ctx, meetingUID); err == nil && strings.TrimSpace(mtg.Summary) != "" {
			title = strings.TrimSpace(mtg.Summary)
		}
	}

	existingArt, _ := o.store.GetMeetingArtifact(ctx, ev.BotID)
	audioPath := existingArt.AudioPath
	audioBytes := existingArt.AudioBytes

	if ev.AudioURL != "" && audioPath == "" && o.mediaDir != "" && o.recall != nil && isSafeMediaToken(ev.BotID) {
		if mp3, err := o.recall.DownloadMedia(ctx, ev.AudioURL, 128<<20); err == nil && len(mp3) > 0 {
			if savedPath, wErr := saveMediaAtomic(o.mediaDir, ev.BotID+".mp3", mp3); wErr == nil {
				audioPath = savedPath
				audioBytes = int64(len(mp3))
				o.log.Info("saved meeting mixed audio mp3", "bot_id", ev.BotID, "bytes", audioBytes)
			} else {
				o.log.Warn("failed to persist meeting audio mp3", "bot_id", ev.BotID, "err", wErr)
			}
		} else if err != nil {
			o.log.Warn("failed to download meeting audio mp3", "bot_id", ev.BotID, "err", err)
		}
	}

	storeChats := make([]store.MeetingChatMessage, 0, len(ev.ChatMessages))
	for _, c := range ev.ChatMessages {
		storeChats = append(storeChats, store.MeetingChatMessage{
			Sender:    c.Sender,
			Text:      c.Text,
			To:        c.To,
			Timestamp: c.Timestamp,
		})
	}

	inboundTranscript := strings.TrimSpace(ev.Transcript)
	if existingArt.AudioTranscribedAt != "" {
		inboundTranscript = ""
	}
	art, err := o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:        ev.BotID,
		MeetingUID:   meetingUID,
		Title:        title,
		Transcript:   inboundTranscript,
		ChatMessages: storeChats,
		Participants: ev.Participants,
		AudioURL:     ev.AudioURL,
		AudioPath:    audioPath,
		AudioBytes:   audioBytes,
		LastEvent:    ev.Event,
	})
	if err != nil {
		return err
	}

	if ev.AudioURL != "" || len(storeChats) > 0 || strings.TrimSpace(ev.Transcript) != "" {
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			EventType:  "meeting_media_captured",
			BeforeText: fmt.Sprintf("bot_id=%s event=%s", ev.BotID, ev.Event),
			AfterText:  fmt.Sprintf("audio_url=%v audio_saved=%v audio_bytes=%d transcript_chars=%d chat_msgs=%d participants=%d", art.AudioURL != "", art.AudioPath != "", art.AudioBytes, len(art.Transcript), len(art.ChatMessages), len(art.Participants)),
			Decision:   "captured",
		})
	}

	// Direct multimodal MP3 audio ingestion via Gemini 4 Neon (highest accuracy for Korean/English jargon).
	// Wait until Recall's speaker draft is present OR recording.done/bot.done arrives so speaker names anchor cleanly.
	if art.AudioPath != "" && art.AudioTranscribedAt == "" &&
		(strings.TrimSpace(art.Transcript) != "" || ev.Event == "recording.done" || ev.Event == "bot.done") {
		if audioLLM, ok := o.synth.(MeetingAudioTranscriber); ok {
			if mp3Bytes, rErr := os.ReadFile(art.AudioPath); rErr == nil && len(mp3Bytes) > 0 {
				var toc string
				if o.book != nil {
					if t, tErr := o.book.TableOfContents(ctx); tErr == nil {
						toc = truncateRunes(strings.TrimSpace(t), 2000)
					}
				}
				req := MeetingAudioRequest{
					BotID:            art.BotID,
					Title:            art.Title,
					Participants:     art.Participants,
					RecallTranscript: art.Transcript,
					BookTOC:          toc,
					AudioPath:        art.AudioPath,
					AudioBytes:       mp3Bytes,
					MimeType:         "audio/mpeg",
				}
				var refined string
				var aErr error
				// Calls > 64 MiB (~75 min) go straight to 20-minute ffmpeg slicing via Cloud Run; shorter calls try single-shot first with automatic slice fallback on error.
				const autoSliceThresholdBytes = 64 << 20
				if len(mp3Bytes) > autoSliceThresholdBytes {
					refined, aErr = o.transcribeViaCloudRunSlices(ctx, audioLLM, req)
					if aErr != nil {
						refined, aErr = audioLLM.TranscribeMeetingAudio(ctx, req)
					}
				} else {
					refined, aErr = audioLLM.TranscribeMeetingAudio(ctx, req)
					if aErr != nil {
						if sliced, sErr := o.transcribeViaCloudRunSlices(ctx, audioLLM, req); sErr == nil && strings.TrimSpace(sliced) != "" {
							refined, aErr = sliced, nil
						}
					}
				}
				if aErr == nil && strings.TrimSpace(refined) != "" {
					art, _ = o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
						BotID:              ev.BotID,
						Transcript:         strings.TrimSpace(refined),
						AudioTranscribedAt: time.Now().UTC().Format(time.RFC3339),
					})
					_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
						EventType:  "meeting_audio_llm_transcribed",
						BeforeText: fmt.Sprintf("bot_id=%s audio_bytes=%d", ev.BotID, len(mp3Bytes)),
						AfterText:  fmt.Sprintf("transcript_chars=%d", len(art.Transcript)),
						Decision:   "transcribed_from_audio",
					})
					o.log.Info("transcribed meeting mp3 directly with multimodal llm", "bot_id", ev.BotID, "audio_bytes", len(mp3Bytes), "transcript_chars", len(art.Transcript))
				} else if aErr != nil {
					o.log.Warn("multimodal meeting audio transcription fallback to recall transcript", "bot_id", ev.BotID, "err", aErr)
				}
			}
		}
	}

	// Run invariant contradiction gate once we have transcript or chat text.
	combinedText := buildArtifactGateText(art)
	if combinedText != "" && !art.ConflictChecked {
		check, err := o.gate.CheckContradiction(ctx, "", combinedText)
		if err != nil {
			return err
		}
		art, _ = o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
			BotID:           ev.BotID,
			ConflictChecked: true,
		})
		if check.Conflict {
			label := art.Title
			if label == "" {
				label = "Meeting Transcript (" + ev.BotID + ")"
			}
			return o.escalateConflict(ctx, config.User{DisplayName: label}, "", combinedText, check.Reason)
		}
	}

	// Send one concise Telegram HTML recap to pilot_admin once meaningful artifacts arrive.
	shouldNotify := art.NotifiedAt == "" &&
		(strings.TrimSpace(art.Transcript) != "" ||
			len(art.ChatMessages) > 0 ||
			(ev.Event == "recording.done" && (art.AudioPath != "" || art.AudioURL != "")))
	if !shouldNotify {
		return nil
	}

	recap, sErr := o.synth.SummarizeMeeting(ctx, MeetingSummaryRequest{
		Title:        art.Title,
		BotID:        art.BotID,
		Participants: art.Participants,
		Transcript:   art.Transcript,
		ChatMessages: art.ChatMessages,
		AudioSaved:   art.AudioPath != "",
		AudioBytes:   art.AudioBytes,
		GhostbookURL: o.wl.GhostbookURL,
	}, o.directReplyLimit())
	if sErr != nil || strings.TrimSpace(recap) == "" {
		o.log.Warn("meeting summary synthesis fallback", "bot_id", ev.BotID, "err", sErr)
		recap, _ = (TemplateSynthesizer{BookURL: o.wl.GhostbookURL}).SummarizeMeeting(ctx, MeetingSummaryRequest{
			Title:        art.Title,
			BotID:        art.BotID,
			Participants: art.Participants,
			Transcript:   art.Transcript,
			ChatMessages: art.ChatMessages,
			AudioSaved:   art.AudioPath != "",
			AudioBytes:   art.AudioBytes,
			GhostbookURL: o.wl.GhostbookURL,
		}, o.directReplyLimit())
	}

	_, _ = o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:      ev.BotID,
		Summary:    recap,
		NotifiedAt: time.Now().UTC().Format(time.RFC3339),
	})
	o.notifyAdminsHTML(ctx, recap)

	// Run the HIGH-thinking Knowledge Compiler once per completed meeting to update private working memory
	// and apply hybrid Master Book patches (auto-patch low-risk cited facts; 1-tap approval for major edits).
	if art.CompiledAt == "" && combinedText != "" && o.compiler != nil {
		var updatedChapters []string
		var updatedLinks []string
		eventTime := art.CreatedAt
		if eventTime.IsZero() {
			eventTime = time.Now().UTC()
		}
		if cRes, cErr := o.CompileAndApplyWithMeta(ctx, CompileMeta{
			SourceKind:   "meeting",
			SourceRef:    ev.BotID,
			OwnerUserID:  0,
			Title:        art.Title,
			EventTime:    eventTime,
			Participants: art.Participants,
			RawContent:   combinedText,
		}); cErr == nil {
			updatedChapters = cRes.UpdatedChapters
			updatedLinks = cRes.UpdatedLinks
			_, _ = o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
				BotID:      ev.BotID,
				CompiledAt: time.Now().UTC().Format(time.RFC3339),
			})
			if cRes.AutoPatched > 0 || cRes.PrivateNotes > 0 || cRes.QueuedPatches > 0 {
				o.log.Info("post-meeting knowledge compilation complete",
					"bot_id", ev.BotID,
					"auto_patched", cRes.AutoPatched,
					"queued_patches", cRes.QueuedPatches,
					"private_notes", cRes.PrivateNotes,
				)
			}
		} else {
			o.log.Warn("post-meeting knowledge compilation failed", "bot_id", ev.BotID, "err", cErr)
		}
		// Only attach a Master Book URL when this meeting actually updated at least one chapter.
		shareLink := ""
		var chapterLinksNote string
		if len(updatedLinks) > 0 {
			shareLink = updatedLinks[0]
			chapterLinksNote = "\nRelated Master Book pages and sections: " + strings.Join(updatedLinks, ", ")
		} else if len(updatedChapters) > 0 {
			shareLink = o.chapterURL(updatedChapters[0])
			var urls []string
			for _, slug := range updatedChapters {
				urls = append(urls, o.chapterURL(slug))
			}
			chapterLinksNote = "\nRelated Master Book pages: " + strings.Join(urls, ", ")
		}
		o.NotifyInterestedTeammatesExcluding(ctx, "meeting_recap", "mtg:"+ev.BotID,
			art.Title, truncateRunes(recap+chapterLinksNote+"\n"+art.Transcript, 1600), shareLink, art.Participants)
		o.QueueGroupRecapApproval(ctx, "meeting_recap", "grp:mtg:"+ev.BotID,
			art.Title, art.Participants, truncateRunes(recap+chapterLinksNote+"\n"+art.Transcript, 3000), shareLink)
	}
	return nil
}

func (o *Orchestrator) transcribeViaCloudRunSlices(ctx context.Context, audioLLM MeetingAudioTranscriber, req MeetingAudioRequest) (string, error) {
	if o.cloudrun == nil || len(req.AudioBytes) == 0 {
		return "", errors.New("audio slice fallback unavailable")
	}
	uploader, okUp := o.synth.(MeetingAudioUploader)
	waiter, okWait := o.cloudrun.(CloudRunResultWaiter)
	if !okUp || !okWait || strings.TrimSpace(waiter.ResultBucket()) == "" {
		return "", errors.New("audio slice fallback missing gcs uploader or result waiter")
	}
	srcURI, err := uploader.UploadMeetingAudio(ctx, req.BotID, req.MimeType, req.AudioBytes)
	if err != nil {
		return "", err
	}
	bucket := waiter.ResultBucket()
	outPrefix := fmt.Sprintf("gs://%s/media/slices/%s", bucket, req.BotID)
	payloadBytes, _ := json.Marshal(map[string]any{
		"source_gcs_uri":    srcURI,
		"output_gcs_prefix": outPrefix,
		"segment_seconds":   1200,
	})
	exec, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		TaskID:      "slice_" + req.BotID,
		Kind:        "audio_slice",
		PayloadJSON: string(payloadBytes),
	})
	if err != nil {
		return "", err
	}
	rawRes, err := waiter.WaitForResult(ctx, exec.ResultGCSURI, 5*time.Second, 3*time.Minute)
	if err != nil {
		return "", err
	}
	var manifest struct {
		Status string   `json:"status"`
		Slices []string `json:"slices"`
	}
	if err := json.Unmarshal(rawRes, &manifest); err != nil || len(manifest.Slices) == 0 {
		return "", fmt.Errorf("audio slice manifest empty or invalid")
	}
	var stitched strings.Builder
	var rollingTail string
	for i, sliceURI := range manifest.Slices {
		sliceReq := req
		sliceReq.AudioBytes = nil
		sliceReq.AudioGCSURI = sliceURI
		sliceReq.PriorContext = rollingTail
		partText, err := audioLLM.TranscribeMeetingAudio(ctx, sliceReq)
		if err != nil {
			return "", fmt.Errorf("slice %d (%s): %w", i, sliceURI, err)
		}
		partText = strings.TrimSpace(partText)
		if partText == "" {
			continue
		}
		if stitched.Len() > 0 {
			stitched.WriteByte('\n')
		}
		stitched.WriteString(partText)
		runes := []rune(partText)
		if len(runes) > 1200 {
			rollingTail = string(runes[len(runes)-1200:])
		} else {
			rollingTail = partText
		}
	}
	o.log.Info("transcribed meeting via cloudrun ffmpeg audio_slice fallback",
		"bot_id", req.BotID, "slices", len(manifest.Slices), "transcript_chars", stitched.Len())
	return stitched.String(), nil
}

func buildArtifactGateText(art store.MeetingArtifact) string {
	var b strings.Builder
	if strings.TrimSpace(art.Transcript) != "" {
		b.WriteString(strings.TrimSpace(art.Transcript))
	}
	for _, c := range art.ChatMessages {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "[Chat %s] %s", c.Sender, c.Text)
	}
	return b.String()
}

func isSafeMediaToken(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func saveMediaAtomic(dir, filename string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	target := filepath.Join(dir, filename)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return target, nil
}

func extractInboundICS(msg email.InboundEmail) (string, bool) {
	for _, att := range msg.Attachments {
		isICS := strings.Contains(strings.ToLower(att.ContentType), "text/calendar") ||
			strings.HasSuffix(strings.ToLower(strings.TrimSpace(att.Filename)), ".ics")
		if !isICS || strings.TrimSpace(att.Content) == "" {
			continue
		}
		raw := strings.TrimSpace(att.Content)
		if strings.Contains(raw, "BEGIN:VCALENDAR") {
			return raw, true
		}
		if decoded, err := base64.StdEncoding.DecodeString(raw); err == nil && strings.Contains(string(decoded), "BEGIN:VCALENDAR") {
			return string(decoded), true
		}
	}
	if strings.Contains(msg.Text, "BEGIN:VCALENDAR") && strings.Contains(msg.Text, "BEGIN:VEVENT") {
		return msg.Text, true
	}
	return "", false
}

func extractSixDigitOTP(text string) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(text))
	for _, f := range fields {
		if len(f) == 6 {
			allDigits := true
			for i := 0; i < 6; i++ {
				if f[i] < '0' || f[i] > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				return f, true
			}
		}
	}
	return "", false
}

// resolveVisibleUpcomingMeetings expands recurring series while suppressing any occurrence
// overridden or cancelled by a RECURRENCE-ID exception, returning chronologically sorted upcoming meetings.
func resolveVisibleUpcomingMeetings(all []store.Meeting, now time.Time, horizon time.Duration) []store.Meeting {
	overridden := make(map[string]bool)
	for _, m := range all {
		if strings.Contains(m.UID, "#") {
			overridden[m.UID] = true
		}
	}
	endWindow := now.Add(horizon)
	seen := make(map[string]bool)
	var out []store.Meeting

	for _, m := range all {
		if m.Status != "scheduled" || m.RRule != "" {
			continue
		}
		if !m.EndUTC.IsZero() && m.EndUTC.Before(now) {
			continue
		}
		if m.StartUTC.After(endWindow) {
			continue
		}
		if !strings.Contains(m.UID, "#") && !m.StartUTC.IsZero() {
			if overridden[m.UID+"#"+m.StartUTC.UTC().Format("20060102T150405Z")] {
				continue
			}
		}
		key := m.UID + "|" + m.StartUTC.UTC().Format(time.RFC3339)
		if !seen[key] {
			seen[key] = true
			out = append(out, m)
		}
	}

	for _, m := range all {
		if m.Status != "scheduled" || m.RRule == "" || strings.TrimSpace(m.RawICS) == "" {
			continue
		}
		ev, err := calendar.ParseICS(m.RawICS)
		if err != nil {
			continue
		}
		for _, occ := range ev.ExpandOccurrences(now, endWindow) {
			occKey := occ.InstanceKey()
			if overridden[occKey] {
				continue
			}
			key := occKey + "|" + occ.StartUTC.UTC().Format(time.RFC3339)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, store.Meeting{
				UID:        occKey,
				Summary:    m.Summary,
				MeetingURL: m.MeetingURL,
				StartUTC:   occ.StartUTC,
				EndUTC:     occ.EndUTC,
				Status:     "scheduled",
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].StartUTC.Before(out[j].StartUTC)
	})
	return out
}
