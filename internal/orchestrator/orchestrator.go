package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/email"
	"github.com/wjkoh/ghostteam/internal/gcpauth"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/mcp"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/scout"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
	"github.com/wjkoh/ghostteam/internal/telemetry"
)

type Orchestrator struct {
	wl                     *config.Whitelist
	store                  *store.Store
	policy                 *policy.Engine
	tg                     telegram.Sender
	voice                  telegram.FileDownloader
	mail                   email.Sender
	book                   ghostbook.BookClient
	scoutBook              ghostbook.BookClient
	compilerBook           ghostbook.BookClient
	scout                  *scout.Scout
	urlFetcher             URLFetcher
	builder                builder.StagingWorker
	cloudrun               cloudrun.JobRunner
	recall                 recall.MeetingClient
	mediaDir               string
	publicBaseURL          string
	gate                   DecisionGate
	synth                  Synthesizer
	compiler               KnowledgeCompiler
	editorialReviewer      EditorialReviewPanel
	selfImprove            SelfImprovementPanel
	prReviewer             PRReviewPanel
	prGitHub               PRGitHubClient
	agentLoop              AgentLoopRunner
	mcp                    *mcp.Registry
	telemetry              *telemetry.Collector
	observer               ServiceObserver
	modelCatalog           ModelCatalogClient
	modelRadarFeedURL      string // Optional test-only override for official Vertex AI Atom feed.
	releaseWatchTokens     gcpauth.TokenSource
	releaseWatchHTTP       *http.Client
	releaseWatchGCSBaseURL string // Optional test-only override for GCS JSON API base URL.
	otpGen                 func() (string, error)
	log                    *slog.Logger
	botLocks               sync.Map // map[string]*sync.Mutex serializing concurrent Recall webhooks per bot_id
	videoKeyframesDone     sync.Map // map[string]struct{} idempotency guard for Cloud Run video_keyframes per bot_id
	prGateMu               sync.Mutex
	groupRosterMu          sync.RWMutex
	groupRoster            map[int64][]string
	groupRosterAt          time.Time
}

type Dependencies struct {
	Whitelist         *config.Whitelist
	Store             *store.Store
	Policy            *policy.Engine
	Telegram          telegram.Sender
	VoiceDownloader   telegram.FileDownloader
	Email             email.Sender
	GhostBook         ghostbook.BookClient
	ScoutGhostBook    ghostbook.BookClient
	CompilerGhostBook ghostbook.BookClient
	Scout             *scout.Scout
	URLFetcher        URLFetcher
	Builder           builder.StagingWorker
	CloudRun          cloudrun.JobRunner
	Recall            recall.MeetingClient
	MediaDir          string
	PublicBaseURL     string
	Gate              DecisionGate
	Synthesizer       Synthesizer
	Compiler          KnowledgeCompiler
	EditorialReviewer EditorialReviewPanel
	SelfImprove       SelfImprovementPanel
	PRReviewer        PRReviewPanel
	PRGitHub          PRGitHubClient
	AgentLoop         AgentLoopRunner
	MCPRegistry       *mcp.Registry
	Telemetry         *telemetry.Collector
	Observer          ServiceObserver
	ModelCatalog      ModelCatalogClient
	OTPGenerator      func() (string, error)
	Logger            *slog.Logger
}

func New(deps Dependencies) *Orchestrator {
	gate := deps.Gate
	if gate == nil {
		var invariants []config.DomainInvariant
		if deps.Whitelist != nil {
			invariants = deps.Whitelist.DomainInvariants
		}
		gate = HeuristicGate{Invariants: invariants}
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
		wl:                deps.Whitelist,
		store:             deps.Store,
		policy:            deps.Policy,
		tg:                deps.Telegram,
		voice:             voice,
		mail:              deps.Email,
		book:              deps.GhostBook,
		scoutBook:         deps.ScoutGhostBook,
		compilerBook:      deps.CompilerGhostBook,
		scout:             deps.Scout,
		urlFetcher:        urlFetcher,
		builder:           deps.Builder,
		cloudrun:          deps.CloudRun,
		recall:            deps.Recall,
		mediaDir:          strings.TrimSpace(deps.MediaDir),
		publicBaseURL:     strings.TrimRight(strings.TrimSpace(deps.PublicBaseURL), "/"),
		gate:              gate,
		synth:             synth,
		compiler:          compiler,
		editorialReviewer: deps.EditorialReviewer,
		selfImprove:       deps.SelfImprove,
		prReviewer:        deps.PRReviewer,
		prGitHub:          deps.PRGitHub,
		agentLoop:         deps.AgentLoop,
		mcp:               deps.MCPRegistry,
		telemetry:         deps.Telemetry,
		observer:          deps.Observer,
		modelCatalog:      deps.ModelCatalog,
		otpGen:            otpGen,
		log:               lg,
	}
}

func (o *Orchestrator) bookForScout() ghostbook.BookClient {
	if o != nil && o.scoutBook != nil {
		return o.scoutBook
	}
	if o == nil {
		return nil
	}
	return o.book
}

func (o *Orchestrator) bookForCompiler() ghostbook.BookClient {
	if o != nil && o.compilerBook != nil {
		return o.compilerBook
	}
	if o == nil {
		return nil
	}
	return o.book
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
	if book := o.bookForCompiler(); book != nil {
		if err := book.PatchChapter(ctx, "board", "ghostteam: sync /board gap tracker", md); err != nil {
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
	if book := o.bookForCompiler(); book != nil {
		if err := book.PatchChapter(ctx, chapter, commitMsg, body); err != nil {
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

var (
	tgMarkdownLinkRE   = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	tgMarkdownFenceRE  = regexp.MustCompile("(?s)```[a-zA-Z0-9_-]*\\s*|```")
	tgMarkdownHeadingR = regexp.MustCompile(`(?m)^\s*#{1,6}\s+`)
	tgMarkdownBulletRE = regexp.MustCompile(`(?m)^\s*[-*+]\s+`)
)

// cleanTelegramSnippet strips raw Markdown syntax (headings, backticks, bold/italic markers, links, fences)
// from LLM-generated summaries before HTML-escaping them into Telegram HTML alerts. When a multi-section
// Markdown report starts with a clear lead paragraph before a "### ..." heading, only the crisp lead
// summary is kept so alerts stay concise and readable on mobile.
func cleanTelegramSnippet(raw string, maxRunes int) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\r\n", "\n")
	if s == "" {
		return ""
	}
	// If the summary has a lead paragraph followed by a Markdown section heading, prefer the crisp lead paragraph.
	if idx := strings.Index(s, "\n#"); idx > 40 {
		lead := strings.TrimSpace(s[:idx])
		if lead != "" {
			s = lead
		}
	}
	s = tgMarkdownFenceRE.ReplaceAllString(s, " ")
	s = tgMarkdownLinkRE.ReplaceAllString(s, "$1")
	s = tgMarkdownHeadingR.ReplaceAllString(s, "")
	s = tgMarkdownBulletRE.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "__", "")
	s = strings.ReplaceAll(s, "`", "")
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes > 0 {
		s = truncateRunes(s, maxRunes)
	}
	return s
}

func (o *Orchestrator) notifyAdminsHTML(ctx context.Context, text string) {
	if o.tg == nil {
		return
	}
	for _, admin := range o.wl.AdminUsers() {
		_, _ = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID:    admin.TelegramID,
			Kind:      policy.KindAdminControl,
			Text:      truncateTelegramHTML(text, o.directReplyLimit()),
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
