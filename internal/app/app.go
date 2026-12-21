package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wjkoh/ghostteam/internal/audiowatch"
	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/email"
	"github.com/wjkoh/ghostteam/internal/gcpauth"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/mcp"
	"github.com/wjkoh/ghostteam/internal/observability"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/scout"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
	"github.com/wjkoh/ghostteam/internal/telemetry"
	"github.com/wjkoh/ghostteam/internal/vertex"
	"github.com/wjkoh/ghostteam/internal/web"
)

// ServerConfig configures an in-process or standalone GhostTeam HTTP runtime.
type ServerConfig struct {
	WhitelistPath   string
	DBPath          string
	ListenAddr      string
	PprofListenAddr string // Loopback-only pprof bind address (e.g. "127.0.0.1:6060"; "off" disables).
	BuildVersion    string
	Logger          *slog.Logger
	// Optional overrides for hermetic E2E tests (leave empty in production).
	TelegramBaseURL string
	ResendBaseURL   string
	RecallBaseURL   string
	DrainTimeout    time.Duration
}

// RunValidate parses flags and validates a static whitelist JSON file.
func RunValidate(args []string) error {
	fs := flag.NewFlagSet("validate-config", flag.ContinueOnError)
	wlPath := fs.String("whitelist", "", "Path to static whitelist JSON")
	checkRoles := fs.Bool("check-roles", false, "Verify configured distinct per-role GhostBook tokens (Scout read-only, Compiler auth)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *wlPath == "" {
		return errors.New("--whitelist is required")
	}
	wl, err := config.LoadWhitelist(*wlPath)
	if err != nil {
		return err
	}
	if *checkRoles {
		bookToken := config.SecretEnv("GHOSTBOOK_BEARER_TOKEN")
		var scoutClient, compilerClient *ghostbook.Client
		var scoutDistinct, compilerDistinct bool
		if scoutTok := config.ResolveGhostBookToken(config.RoleScout); scoutTok != "" && scoutTok != bookToken {
			scoutClient = ghostbook.NewClient(wl.GhostbookURL, scoutTok)
			scoutClient.SetAuthorName(config.DefaultRoleRegistry()[config.RoleScout].DisplayName)
			scoutDistinct = true
		}
		if compTok := config.ResolveGhostBookToken(config.RoleCompiler); compTok != "" && compTok != bookToken {
			compilerClient = ghostbook.NewClient(wl.GhostbookURL, compTok)
			compilerClient.SetAuthorName(config.DefaultRoleRegistry()[config.RoleCompiler].DisplayName)
			compilerDistinct = true
		}
		results := runRoleScopePreflight(context.Background(), scoutClient, scoutDistinct, compilerClient, compilerDistinct, nil)
		var checkedRoles []string
		for _, res := range results {
			if !res.Configured {
				continue
			}
			if !res.ReadOK || res.Overprivileged || res.Err != nil {
				return res.Err
			}
			checkedRoles = append(checkedRoles, res.Role)
		}
		if len(checkedRoles) == 0 {
			fmt.Println("ROLES none checked (no distinct per-role GhostBook tokens configured)")
		} else {
			fmt.Printf("ROLES OK checked=%s\n", strings.Join(checkedRoles, ","))
		}
	}
	fmt.Printf("OK team=%s bot=%s silent_groups=%d users=%d initial_gaps=%d\n",
		wl.TeamID, wl.BotHandle, len(wl.SilentGroupChats), len(wl.Users), len(wl.InitialGaps))
	return nil
}

const rolePreflightTimeout = 5 * time.Second

// runRoleScopePreflight verifies distinct per-role GhostBook tokens (Scout read-only, Compiler auth)
// with a bounded timeout. It is a no-op when no distinct role tokens are configured.
func runRoleScopePreflight(
	ctx context.Context,
	scoutClient *ghostbook.Client,
	scoutDistinct bool,
	compilerClient *ghostbook.Client,
	compilerDistinct bool,
	logger *slog.Logger,
) []ghostbook.RolePreflightResult {
	if !scoutDistinct && !compilerDistinct {
		return nil
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	pCtx, cancel := context.WithTimeout(ctx, rolePreflightTimeout)
	defer cancel()

	var results []ghostbook.RolePreflightResult
	if scoutDistinct && scoutClient != nil {
		res := scoutClient.PreflightRoleScope(pCtx, string(config.RoleScout), true)
		results = append(results, res)
		switch {
		case !res.Configured:
		case !res.ReadOK:
			logger.Error("ghostbook scout role preflight failed authentication/read check",
				"role", res.Role, "err", res.Err)
		case res.Overprivileged:
			logger.Warn("SECURITY: distinct GHOSTBOOK_SCOUT_TOKEN unexpectedly holds write scope; expected read-only permission denied",
				"role", res.Role, "severity", "high", "err", res.Err)
		case res.Err != nil:
			logger.Error("ghostbook scout role preflight write probe failed",
				"role", res.Role, "err", res.Err)
		case res.ReadOnlyEnforced:
			logger.Info("ghostbook scout role preflight passed (read-only enforced)", "role", res.Role)
		}
	}
	if compilerDistinct && compilerClient != nil {
		res := compilerClient.PreflightRoleScope(pCtx, string(config.RoleCompiler), false)
		results = append(results, res)
		switch {
		case !res.Configured:
		case !res.ReadOK:
			logger.Error("ghostbook compiler role preflight failed authentication/read check",
				"role", res.Role, "err", res.Err)
		default:
			logger.Info("ghostbook compiler role preflight passed", "role", res.Role)
		}
	}
	return results
}

// RunSeedGaps seeds initial /board gap tickets into SQLite.
func RunSeedGaps(args []string) error {
	fs := flag.NewFlagSet("seed-gaps", flag.ContinueOnError)
	wlPath := fs.String("whitelist", "", "Path to static whitelist JSON")
	dbPath := fs.String("db", "./ghostteam.db", "SQLite database path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	wl, err := config.LoadWhitelist(*wlPath)
	if err != nil {
		return err
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	orch := orchestrator.New(orchestrator.Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
	})
	n, err := orch.SeedInitialGaps(context.Background())
	if err != nil {
		return err
	}
	fmt.Printf("Seeded %d initial gaps into %s\n", n, *dbPath)
	return nil
}

// RunServeCLI parses CLI flags and runs the GhostTeam daemon until SIGINT/SIGTERM.
func RunServeCLI(args []string, buildVersion string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	wlPath := fs.String("whitelist", "", "Path to static whitelist JSON")
	dbPath := fs.String("db", "./ghostteam.db", "SQLite database path")
	listen := fs.String("listen", "127.0.0.1:8090", "HTTP listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *wlPath == "" {
		return errors.New("--whitelist is required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	pprofAddr := strings.TrimSpace(os.Getenv("PPROF_LISTEN_ADDR"))
	if pprofAddr == "" {
		pprofAddr = "127.0.0.1:6060"
	}
	return RunServe(ctx, ServerConfig{
		WhitelistPath:   *wlPath,
		DBPath:          *dbPath,
		ListenAddr:      *listen,
		PprofListenAddr: pprofAddr,
		BuildVersion:    buildVersion,
	}, nil)
}

// Runtime bundles the live HTTP mux and wired dependencies for integration and E2E testing.
type Runtime struct {
	Whitelist    *config.Whitelist
	Store        *store.Store
	Policy       *policy.Engine
	Orchestrator *orchestrator.Orchestrator
	Telegram     *telegram.Client
	Email        *email.ResendClient
	Recall       *recall.Client
	Telemetry    *telemetry.Collector
	Mux          *http.ServeMux
	Handler      http.Handler
	Logger       *slog.Logger
}

// BuildRuntime initializes SQLite, policy, external adapters, orchestrator, and HTTP routes without binding a port.
func BuildRuntime(cfg ServerConfig, workCtx context.Context, startWorker func(func())) (*Runtime, error) {
	col := telemetry.NewCollector()
	baseLogger := cfg.Logger
	if baseLogger == nil {
		baseLogger = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	logger := slog.New(col.WrapHandler(baseLogger.Handler()))
	wl, err := config.LoadWhitelist(cfg.WhitelistPath)
	if err != nil {
		return nil, err
	}
	if envMode := strings.ToLower(strings.TrimSpace(os.Getenv("GHOSTTEAM_UNSCHEDULED_AUDIO_MODE"))); envMode != "" {
		switch envMode {
		case config.UnscheduledAudioQuarantine, config.UnscheduledAudioAskAdmin, config.UnscheduledAudioIgnore:
			wl.UnscheduledAudioMode = envMode
		default:
			logger.Warn("ignoring invalid GHOSTTEAM_UNSCHEDULED_AUDIO_MODE", "value", envMode)
		}
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return nil, err
	}

	pol := policy.New(wl, st)
	tgToken := config.SecretEnv("TELEGRAM_BOT_TOKEN")
	resendKey := config.SecretEnv("RESEND_API_KEY")
	webhookSecret := config.SecretEnv("RESEND_WEBHOOK_SECRET")
	bookToken := config.SecretEnv("GHOSTBOOK_BEARER_TOKEN")

	tgClient := telegram.NewClient(tgToken, pol, st)
	if strings.TrimSpace(cfg.TelegramBaseURL) != "" {
		tgClient.SetBaseURL(cfg.TelegramBaseURL)
	}
	mailClient := email.NewResendClient(resendKey, wl.EmailAddress, webhookSecret, pol, st)
	if strings.TrimSpace(cfg.ResendBaseURL) != "" {
		mailClient.SetAPIBase(cfg.ResendBaseURL)
	}
	emailFromName := strings.TrimSpace(os.Getenv("EMAIL_FROM_NAME"))
	if emailFromName == "" {
		emailFromName = strings.TrimSpace(os.Getenv("RECALL_BOT_NAME"))
	}
	if emailFromName != "" {
		mailClient.SetFromName(emailFromName)
	}
	bookClient := ghostbook.NewClient(wl.GhostbookURL, bookToken)
	bookAuthor := strings.TrimSpace(os.Getenv("GHOSTBOOK_AUTHOR_NAME"))
	if bookAuthor == "" {
		bookAuthor = emailFromName
	}
	if bookAuthor == "" && strings.TrimSpace(wl.PRCoAuthor) != "" {
		if lt := strings.Index(wl.PRCoAuthor, "<"); lt > 0 {
			bookAuthor = strings.TrimSpace(wl.PRCoAuthor[:lt])
		} else {
			bookAuthor = strings.TrimSpace(wl.PRCoAuthor)
		}
	}
	if bookAuthor != "" {
		bookClient.SetAuthorName(bookAuthor)
	}
	scoutBookClient := bookClient
	scoutDistinct := false
	if scoutTok := config.ResolveGhostBookToken(config.RoleScout); scoutTok != "" && scoutTok != bookToken {
		sc := ghostbook.NewClient(wl.GhostbookURL, scoutTok)
		sc.SetAuthorName(config.DefaultRoleRegistry()[config.RoleScout].DisplayName)
		scoutBookClient = sc
		scoutDistinct = true
		logger.Info("per-role scout ghostbook token configured", "role", string(config.RoleScout))
	}
	compilerBookClient := bookClient
	compilerDistinct := false
	if compTok := config.ResolveGhostBookToken(config.RoleCompiler); compTok != "" && compTok != bookToken {
		cc := ghostbook.NewClient(wl.GhostbookURL, compTok)
		cc.SetAuthorName(config.DefaultRoleRegistry()[config.RoleCompiler].DisplayName)
		compilerBookClient = cc
		compilerDistinct = true
		logger.Info("per-role compiler ghostbook token configured", "role", string(config.RoleCompiler))
	}
	scoutWorker := scout.New(scoutBookClient, st, scout.Config{
		DailyBudgetUSD:   wl.DailyEnrichmentBudget,
		BrightDataAPIKey: config.SecretEnv("BRIGHTDATA_API_KEY"),
		BrightDataZone:   os.Getenv("BRIGHTDATA_ZONE"),
	})

	var ghAppProvider *builder.GitHubAppTokenProvider
	ghAppCfg := builder.GitHubAppConfigFromEnv()
	if ghAppCfg.Enabled() {
		p, aErr := builder.NewGitHubAppTokenProvider(ghAppCfg)
		if aErr != nil {
			logger.Warn("failed to initialize github app token provider; falling back to static token", "err", aErr)
		} else {
			ghAppProvider = p
			logger.Info("github app bot authentication enabled",
				"app_id", ghAppCfg.AppID,
				"installation_id", ghAppCfg.InstallationID,
			)
		}
	}

	var builderWorker builder.StagingWorker
	autoDeployStaging := envBool("BUILDER_AUTO_DEPLOY_STAGING", false)
	ghCfg := builder.GitHubConfig{
		Owner:             os.Getenv("BUILDER_GITHUB_OWNER"),
		Repo:              os.Getenv("BUILDER_GITHUB_REPO"),
		Token:             config.SecretEnv("BUILDER_GITHUB_TOKEN"),
		ReviewerToken:     config.SecretEnv("BUILDER_GITHUB_REVIEWER_TOKEN"),
		BaseBranch:        os.Getenv("BUILDER_BASE_BRANCH"),
		StagingTarget:     os.Getenv("BUILDER_STAGING_TARGET"),
		VerifyWorkflow:    os.Getenv("BUILDER_VERIFY_WORKFLOW"),
		DeployWorkflow:    os.Getenv("BUILDER_DEPLOY_WORKFLOW"),
		LiveSoakWorkflow:  os.Getenv("BUILDER_LIVE_SOAK_WORKFLOW"),
		AutoApprovePR:     envBool("BUILDER_AUTO_APPROVE_PR", false),
		AutoDeployStaging: autoDeployStaging,
	}
	if ghAppProvider != nil {
		ghCfg.TokenProvider = ghAppProvider.Token
	}
	if ghCfg.Enabled() {
		builderWorker = builder.NewGitHubWorker(ghCfg)
		logger.Info("github actions builder enabled",
			"repo", ghCfg.Owner+"/"+ghCfg.Repo,
			"staging_target", ghCfg.StagingTarget,
			"auto_approve_pr", ghCfg.AutoApprovePR,
			"auto_deploy_staging", ghCfg.AutoDeployStaging,
		)
	} else {
		bCfg := builder.Config{
			RepoPath:          os.Getenv("BUILDER_REPO_PATH"),
			BaseBranch:        os.Getenv("BUILDER_BASE_BRANCH"),
			StagingTarget:     os.Getenv("BUILDER_STAGING_TARGET"),
			AutoDeployStaging: autoDeployStaging,
		}
		if bCfg.Enabled() {
			builderWorker = builder.New(bCfg, nil)
			logger.Info("local builder staging worker enabled",
				"staging_target", bCfg.StagingTarget,
				"auto_deploy_staging", bCfg.AutoDeployStaging,
			)
		}
	}

	var gate orchestrator.DecisionGate
	var synth orchestrator.Synthesizer
	var compiler orchestrator.KnowledgeCompiler
	var selfImprove orchestrator.SelfImprovementPanel
	var prReviewer orchestrator.PRReviewPanel
	var agentLoop orchestrator.AgentLoopRunner
	var modelCatalog orchestrator.ModelCatalogClient
	vCfg := vertex.ConfigFromEnv()
	if vCfg.Enabled() {
		vClient := vertex.NewClient(vCfg)
		vClient.SetTelemetry(col, logger)
		vClient.SetUsageRecorder(st)
		modelCatalog = vClient
		vGate := vertex.NewDecisionGate(vClient)
		vGate.SetInvariants(wl.DomainInvariants)
		gate = vGate
		synth = vertex.NewSynthesizer(vClient, wl.GhostbookURL)
		comp := vertex.NewCompiler(vClient)
		if bookAuthor != "" {
			comp.SetAuthorName(bookAuthor)
		}
		comp.SetInvariants(wl.DomainInvariants)
		compiler = comp
		selfImprove = comp
		prReviewer = comp
		agentLoop = vertex.NewAgentRunner(vClient)
		logger.Info("vertex ai adapters enabled",
			"vertex_project", vCfg.VertexProject,
			"vertex_location", vCfg.VertexLocation,
			"decision_model", vCfg.DecisionModel,
			"neon_model", vCfg.NeonModel,
			"multi_turn_agent_loop", true,
		)
	} else {
		logger.Info("VERTEX_PROJECT and GEMINI_API_KEY unset; using deterministic offline gate, synthesizer, and compiler")
	}

	var mcpConfigs []mcp.ServerConfig
	mcpConfigs = append(mcpConfigs, wl.MCPServers...)
	if rawMCP := strings.TrimSpace(os.Getenv("MCP_SERVERS_JSON")); rawMCP != "" {
		var envServers []mcp.ServerConfig
		if err := json.Unmarshal([]byte(rawMCP), &envServers); err != nil {
			logger.Warn("failed to parse MCP_SERVERS_JSON", "err", err)
		} else {
			mcpConfigs = append(mcpConfigs, envServers...)
		}
	}
	var mcpRegistry *mcp.Registry
	if len(mcpConfigs) > 0 {
		mcpRegistry = mcp.NewRegistry(mcpConfigs)
		discCtx, cancelDisc := context.WithTimeout(context.Background(), 15*time.Second)
		tools, errs := mcpRegistry.DiscoverAll(discCtx)
		cancelDisc()
		logger.Info("external mcp servers discovered", "servers", len(mcpConfigs), "tools", len(tools), "errors", len(errs))
	}

	var recallClient *recall.Client
	rCfg := recall.Config{
		APIKey:        config.SecretEnv("RECALL_API_KEY"),
		Region:        os.Getenv("RECALL_REGION"),
		WebhookSecret: config.SecretEnv("RECALL_WEBHOOK_SECRET"),
		BotName:       os.Getenv("RECALL_BOT_NAME"),
		BaseURL:       cfg.RecallBaseURL,
	}
	if rCfg.Enabled() {
		recallClient = recall.NewClient(rCfg)
		logger.Info("recall meeting bot integration enabled", "region", rCfg.Region)
	}

	var recallPort recall.MeetingClient
	if recallClient != nil {
		recallPort = recallClient
	}

	var crRunner cloudrun.JobRunner
	crCfg := cloudrun.ConfigFromEnv()
	if crCfg.Enabled() {
		crRunner = cloudrun.NewClient(crCfg)
		logger.Info("cloud run worker job dispatch enabled", "job", crCfg.JobName, "region", crCfg.Region)
	} else if dCfg := cloudrun.DockerConfigFromEnv(); dCfg.Enabled() {
		crRunner = cloudrun.NewDockerJobRunner(dCfg)
		logger.Info("local docker sandbox worker enabled", "image", dCfg.Image, "results_dir", dCfg.ResultsDir)
	}

	var prGitHub orchestrator.PRGitHubClient
	var ciReader observability.WorkflowRunReader
	prToken := config.SecretEnv("GITHUB_PR_REVIEW_TOKEN")
	if prToken == "" {
		prToken = config.SecretEnv("BUILDER_GITHUB_TOKEN")
	}
	if prToken == "" {
		prToken = config.SecretEnv("GITHUB_TOKEN")
	}
	if ghAppProvider != nil || prToken != "" {
		prClient := builder.NewPRReviewClient(prToken, "")
		if ghAppProvider != nil {
			prClient.SetTokenProvider(ghAppProvider.Token)
		}
		prGitHub = prClient
		ciReader = prClient
		logger.Info("github 3-persona PR review gate enabled", "github_app", ghAppProvider != nil, "gemini_code_assist", wl.PRGeminiCodeAssist, "reviewers", wl.PRReviewers)
	}

	gcpProject := strings.TrimSpace(os.Getenv("VERTEX_PROJECT"))
	if gcpProject == "" {
		gcpProject = strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_PROJECT"))
	}
	var gcpLogTokens gcpauth.TokenSource
	if gcpProject != "" {
		gcpLogTokens = gcpauth.NewMetadataTokenProvider()
	}
	serviceObserver := observability.NewClient(observability.Options{
		GCPTokens:      gcpLogTokens,
		DefaultProject: gcpProject,
		CIClient:       ciReader,
	})

	mediaDir := strings.TrimSpace(os.Getenv("MEDIA_DIR"))
	if mediaDir == "" {
		mediaDir = filepath.Join(filepath.Dir(cfg.DBPath), "media")
	}

	orch := orchestrator.New(orchestrator.Dependencies{
		Whitelist:         wl,
		Store:             st,
		Policy:            pol,
		Telegram:          tgClient,
		VoiceDownloader:   tgClient,
		Email:             mailClient,
		GhostBook:         bookClient,
		ScoutGhostBook:    scoutBookClient,
		CompilerGhostBook: compilerBookClient,
		Scout:             scoutWorker,
		Builder:           builderWorker,
		CloudRun:          crRunner,
		Recall:            recallPort,
		MediaDir:          mediaDir,
		PublicBaseURL:     strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")),
		Gate:              gate,
		Synthesizer:       synth,
		Compiler:          compiler,
		SelfImprove:       selfImprove,
		PRReviewer:        prReviewer,
		PRGitHub:          prGitHub,
		AgentLoop:         agentLoop,
		MCPRegistry:       mcpRegistry,
		Telemetry:         col,
		Observer:          serviceObserver,
		ModelCatalog:      modelCatalog,
		Logger:            logger,
	})
	if n, err := orch.SeedInitialGaps(context.Background()); err == nil {
		logger.Info("seeded initial gaps", "count", n, "team_id", wl.TeamID)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if _, err := st.IsPaused(r.Context()); err != nil {
			http.Error(w, "db not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready"))
	})
	dashToken := config.SecretEnv("DASHBOARD_TOKEN")
	mux.HandleFunc("/internal/metrics", func(w http.ResponseWriter, r *http.Request) {
		if dashToken != "" {
			provided := extractBearer(r)
			if subtle.ConstantTimeCompare([]byte(provided), []byte(dashToken)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		} else if host, _, hErr := net.SplitHostPort(r.RemoteAddr); hErr != nil || !isLoopbackListenAddr(net.JoinHostPort(host, "0")) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		m, err := st.Metrics(r.Context())
		if err != nil {
			http.Error(w, "metrics error", http.StatusInternalServerError)
			return
		}
		snap := col.Snapshot()
		payload := map[string]any{
			"EventsTotal":       m.EventsTotal,
			"OpenTickets":       m.OpenTickets,
			"ConflictTickets":   m.ConflictTickets,
			"ResolvedTickets":   m.ResolvedTickets,
			"PendingApprovals":  m.PendingApprovals,
			"Trajectories":      m.Trajectories,
			"DynamicUsers":      m.DynamicUsers,
			"ScheduledMeetings": m.ScheduledMeetings,
			"Paused":            m.Paused,
			"uptime_sec":        snap.UptimeSec,
			"goroutines":        snap.Goroutines,
			"alloc_mib":         snap.AllocMiB,
			"heap_inuse_mib":    snap.HeapInuseMiB,
			"sys_mib":           snap.SysMiB,
			"gc_cycles":         snap.GCCycles,
			"pprof_addr":        snap.PprofAddr,
			"counters":          snap.Counters,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	})
	mux.Handle("/webhooks/resend", mailClient.WebhookHandler(orch.HandleInboundEmail))

	calFeedToken := config.SecretEnv("CALENDAR_FEED_TOKEN")
	mux.HandleFunc("/calendar.ics", func(w http.ResponseWriter, r *http.Request) {
		if calFeedToken == "" {
			http.Error(w, "calendar feed disabled", http.StatusNotFound)
			return
		}
		provided := strings.TrimSpace(r.URL.Query().Get("token"))
		if provided == "" {
			if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
				provided = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
			}
		}
		if subtle.ConstantTimeCompare([]byte(provided), []byte(calFeedToken)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		feed, err := orch.RenderCalendarFeed(r.Context())
		if err != nil {
			http.Error(w, "calendar feed error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
		_, _ = w.Write([]byte(feed))
	})

	dash := web.NewDashboard(dashToken, wl, st, orch)
	dash.SetTelemetry(col)
	dash.Register(mux)
	if dashToken != "" {
		logger.Info("web approval dashboard enabled at /")
	}

	registerMCPAndA2A(mux, wl, st, crRunner, strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")), orch)

	if workCtx == nil {
		workCtx = context.Background()
	}
	if startWorker == nil {
		startWorker = func(fn func()) { go fn() }
	}
	if (scoutDistinct || compilerDistinct) && strings.TrimSpace(wl.GhostbookURL) != "" {
		startWorker(func() {
			runRoleScopePreflight(workCtx, scoutBookClient, scoutDistinct, compilerBookClient, compilerDistinct, logger)
		})
	}

	audioIngestToken := config.SecretEnv("GHOSTTEAM_AUDIO_INGEST_TOKEN")
	resolveAudioOwner := func(w http.ResponseWriter, r *http.Request) (int64, bool) {
		provided := ""
		if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
			provided = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
		if provided != "" {
			if tokRec, tErr := st.VerifyUserAPIToken(r.Context(), provided, "audio_upload"); tErr == nil {
				return tokRec.UserID, true
			}
			if audioIngestToken != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(audioIngestToken)) == 1 {
				var ownerID int64
				if admins := wl.AdminUsers(); len(admins) > 0 {
					ownerID = admins[0].TelegramID
				}
				return ownerID, true
			}
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return 0, false
	}

	mux.HandleFunc("/api/audio/check", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ownerUserID, ok := resolveAudioOwner(w, r)
		if !ok {
			return
		}
		var req audiowatch.CheckRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, "invalid json payload", http.StatusBadRequest)
			return
		}
		dec, err := orch.CheckLocalAudioForUser(r.Context(), ownerUserID, req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(dec)
	})

	mux.HandleFunc("/api/audio/upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ownerUserID, ok := resolveAudioOwner(w, r)
		if !ok {
			return
		}
		sha := strings.ToLower(strings.TrimSpace(r.Header.Get(audiowatch.HeaderAudioSHA256)))
		uploadSHA := strings.ToLower(strings.TrimSpace(r.Header.Get(audiowatch.HeaderUploadSHA256)))
		reqMode := strings.ToLower(strings.TrimSpace(r.Header.Get(audiowatch.HeaderAudioMode)))
		reqUID := strings.TrimSpace(r.Header.Get(audiowatch.HeaderMeetingUID))
		device := strings.TrimSpace(r.Header.Get(audiowatch.HeaderDevice))
		title := strings.TrimSpace(r.Header.Get(audiowatch.HeaderTitle))
		durSec, _ := strconv.Atoi(strings.TrimSpace(r.Header.Get(audiowatch.HeaderDurationSec)))
		manual := strings.EqualFold(strings.TrimSpace(r.Header.Get(audiowatch.HeaderManual)), "true")

		resolvedMode, resolvedUID, vErr := orch.ValidateLocalAudioUploadForUser(r.Context(), ownerUserID, sha, reqMode, reqUID, manual)
		if vErr != nil {
			http.Error(w, vErr.Error(), http.StatusForbidden)
			return
		}

		// Stream MP3 directly to disk (quarantine strictly under /tmp outside SQLite/GCS backups).
		dstDir := filepath.Join(os.TempDir(), "ghostteam-quarantine")
		if resolvedMode == audiowatch.ModeMeeting && mediaDir != "" {
			dstDir = mediaDir
		}
		if err := os.MkdirAll(dstDir, 0o700); err != nil {
			http.Error(w, "prepare audio staging dir failed", http.StatusInternalServerError)
			return
		}
		tmpFile, err := os.CreateTemp(dstDir, fmt.Sprintf("audio-%s-*.mp3", sha[:12]))
		if err != nil {
			http.Error(w, "create staging file failed", http.StatusInternalServerError)
			return
		}
		_ = tmpFile.Chmod(0o600)
		tmpPath := tmpFile.Name()
		r.Body = http.MaxBytesReader(w, r.Body, audiowatch.MaxUploadBytes)
		hasher := sha256.New()
		written, copyErr := io.Copy(tmpFile, io.TeeReader(r.Body, hasher))
		closeErr := tmpFile.Close()
		if copyErr != nil || closeErr != nil || written == 0 {
			_ = os.Remove(tmpPath)
			http.Error(w, "failed reading mp3 body", http.StatusBadRequest)
			return
		}
		actualSHA := hex.EncodeToString(hasher.Sum(nil))
		// X-Audio-SHA256 identifies the pre-transcode source recording used for deduplication at /api/audio/check.
		// Verify transport integrity against X-Upload-SHA256 when provided by the client for the transcoded MP3 payload.
		if uploadSHA != "" && !strings.EqualFold(actualSHA, uploadSHA) {
			_ = os.Remove(tmpPath)
			http.Error(w, "sha256 mismatch between X-Upload-SHA256 header and uploaded bytes", http.StatusBadRequest)
			return
		}

		in := orchestrator.LocalAudioUploadInput{
			SHA256:      sha,
			Mode:        resolvedMode,
			MeetingUID:  resolvedUID,
			Device:      device,
			Title:       title,
			DurationSec: durSec,
			AudioPath:   tmpPath,
			AudioBytes:  written,
			Manual:      manual,
			OwnerUserID: ownerUserID,
		}
		startWorker(func() {
			jobCtx, cancel := context.WithTimeout(workCtx, 10*time.Minute)
			defer cancel()
			if _, iErr := orch.IngestLocalAudio(jobCtx, in); iErr != nil {
				logger.Warn("async local audio ingest failed", "sha", sha[:12], "mode", resolvedMode, "err", iErr)
			}
		})

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(audiowatch.UploadResponse{
			Status:     "accepted",
			SHA256:     sha,
			Mode:       resolvedMode,
			MeetingUID: resolvedUID,
		})
	})

	if recallClient != nil {
		mux.Handle("/webhooks/recall", recallClient.WebhookHandler(func(_ context.Context, ev recall.WebhookEvent) error {
			startWorker(func() {
				jobCtx, cancel := context.WithTimeout(workCtx, 25*time.Minute)
				defer cancel()
				if err := orch.HandleRecallWebhook(jobCtx, ev); err != nil {
					logger.Warn("async recall webhook processing failed", "bot_id", ev.BotID, "event", ev.Event, "err", err)
				}
			})
			return nil
		}))
	}

	return &Runtime{
		Whitelist:    wl,
		Store:        st,
		Policy:       pol,
		Orchestrator: orch,
		Telegram:     tgClient,
		Email:        mailClient,
		Recall:       recallClient,
		Telemetry:    col,
		Mux:          mux,
		Handler:      loggingMiddleware(col, logger, mux),
		Logger:       logger,
	}, nil
}

// RunServe boots the full HTTP server, background pollers, and graceful drain lifecycle until ctx is cancelled.
// If onReady is non-nil, it is called with the bound listener address once listening begins.
func RunServe(ctx context.Context, cfg ServerConfig, onReady func(addr string)) error {
	drainTimeout := cfg.DrainTimeout
	if drainTimeout <= 0 {
		drainTimeout = 75 * time.Second
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	workCtx, cancelWork := context.WithCancel(context.Background())
	defer cancelWork()

	var wg sync.WaitGroup
	var stopping atomic.Bool
	startWorker := func(fn func()) {
		if stopping.Load() {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}

	rt, err := BuildRuntime(cfg, workCtx, startWorker)
	if err != nil {
		return err
	}
	defer func() { _ = rt.Store.Close() }()

	if config.SecretEnv("TELEGRAM_BOT_TOKEN") != "" {
		startWorker(func() { pollTelegram(runCtx, workCtx, rt.Telegram, rt.Orchestrator, rt.Logger) })
	} else {
		rt.Logger.Info("TELEGRAM_BOT_TOKEN unset; running HTTP/webhook mode only")
	}

	if config.SecretEnv("RESEND_API_KEY") != "" && config.SecretEnv("RESEND_WEBHOOK_SECRET") == "" {
		startWorker(func() { pollResend(runCtx, workCtx, rt.Email, rt.Orchestrator, rt.Logger) })
		rt.Logger.Info("resend receiving poller enabled (10s interval; set RESEND_WEBHOOK_SECRET to switch to push webhooks)", "address", rt.Whitelist.EmailAddress)
	}

	if rt.Recall != nil {
		startWorker(func() { scheduleRecurringMeetings(runCtx, workCtx, rt.Orchestrator, rt.Logger) })
		startWorker(func() { reconcileRecallMeetings(runCtx, workCtx, rt.Orchestrator, rt.Logger) })
	}

	supervisorMinutes := envInt("SUPERVISOR_INTERVAL_MINUTES", 15)
	if supervisorMinutes > 0 {
		startWorker(func() {
			runGoalSupervisor(runCtx, workCtx, rt.Orchestrator, rt.Telemetry, time.Duration(supervisorMinutes)*time.Minute, rt.Logger)
		})
		startWorker(func() {
			runPRReviewGateLoop(runCtx, workCtx, rt.Orchestrator, rt.Telemetry, 15*time.Second, rt.Logger)
		})
		rt.Logger.Info("24/7 autonomous goal supervisor enabled", "interval_minutes", supervisorMinutes)
	}

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           rt.Handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	var pprofSrv *http.Server
	var pprofLn net.Listener
	if addr := strings.TrimSpace(cfg.PprofListenAddr); addr != "" && !strings.EqualFold(addr, "off") && !strings.EqualFold(addr, "disabled") {
		if !isLoopbackListenAddr(addr) {
			rt.Logger.Warn("refusing to bind pprof on non-loopback address (fail-closed)", "addr", addr)
		} else if lnPprof, pErr := net.Listen("tcp", addr); pErr != nil {
			rt.Logger.Warn("loopback pprof listener failed to bind", "addr", addr, "err", pErr)
		} else {
			pprofLn = lnPprof
			pprofSrv = &http.Server{
				Handler:           newPprofMux(),
				ReadHeaderTimeout: 10 * time.Second,
				IdleTimeout:       60 * time.Second,
			}
			rt.Telemetry.SetPprofAddr(pprofLn.Addr().String())
			rt.Logger.Info("loopback pprof diagnostics enabled", "addr", pprofLn.Addr().String())
			go func() {
				if err := pprofSrv.Serve(pprofLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
					rt.Logger.Warn("pprof server exited with error", "err", err)
				}
			}()
		}
	}

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		if pprofSrv != nil {
			_ = pprofSrv.Close()
		}
		stopping.Store(true)
		cancelRun()
		cancelWork()
		wg.Wait()
		return err
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		rt.Logger.Info("shutdown signal received; draining in-flight requests and workers", "drain_timeout", drainTimeout.String())
		cancelRun()
		shutCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		if pprofSrv != nil {
			_ = pprofSrv.Shutdown(shutCtx)
		}
		if err := srv.Shutdown(shutCtx); err != nil {
			rt.Logger.Warn("http server graceful shutdown timeout", "err", err)
		}
		stopping.Store(true)
		doneWorkers := make(chan struct{})
		go func() {
			wg.Wait()
			close(doneWorkers)
		}()
		select {
		case <-doneWorkers:
			rt.Logger.Info("all background workers drained cleanly")
		case <-shutCtx.Done():
			rt.Logger.Warn("background worker drain timed out; cancelling remaining work")
			cancelWork()
			<-doneWorkers
		}
	}()

	rt.Logger.Info("ghostteam listening", "addr", ln.Addr().String(), "team_id", rt.Whitelist.TeamID, "version", cfg.BuildVersion)
	if onReady != nil {
		onReady(ln.Addr().String())
	}
	err = srv.Serve(ln)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		stopping.Store(true)
		cancelRun()
		cancelWork()
		wg.Wait()
		return err
	}
	<-shutdownDone
	return nil
}

func pollTelegram(stopCtx, workCtx context.Context, cli *telegram.Client, orch *orchestrator.Orchestrator, log *slog.Logger) {
	var offset int64
	for {
		if stopCtx.Err() != nil {
			return
		}
		updates, err := cli.GetUpdates(stopCtx, offset, 25)
		if err != nil {
			if stopCtx.Err() != nil {
				return
			}
			log.Warn("telegram getUpdates error", "err", err)
			select {
			case <-stopCtx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			continue
		}
		for _, upd := range updates {
			if upd.UpdateID >= offset {
				offset = upd.UpdateID + 1
			}
			if err := orch.HandleTelegramUpdate(workCtx, upd); err != nil {
				log.Warn("handle telegram update error", "update_id", upd.UpdateID, "err", err)
			}
		}
	}
}

func pollResend(stopCtx, workCtx context.Context, cli *email.ResendClient, orch *orchestrator.Orchestrator, log *slog.Logger) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		if stopCtx.Err() != nil {
			return
		}
		if n, err := cli.PollReceivedOnce(workCtx, orch.HandleInboundEmail); err != nil {
			if workCtx.Err() != nil {
				return
			}
			log.Warn("resend receiving poll error", "err", err)
		} else if n > 0 {
			log.Info("resend receiving poll processed emails", "count", n)
		}
		select {
		case <-stopCtx.Done():
			return
		case <-ticker.C:
		}
	}
}

func scheduleRecurringMeetings(stopCtx, workCtx context.Context, orch *orchestrator.Orchestrator, log *slog.Logger) {
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	for {
		if stopCtx.Err() != nil {
			return
		}
		if n, err := orch.ScheduleUpcomingRecurringBots(workCtx, time.Now().UTC(), 48*time.Hour); err != nil {
			if workCtx.Err() != nil {
				return
			}
			log.Warn("recurring meeting scheduler error", "err", err)
		} else if n > 0 {
			log.Info("scheduled upcoming recurring meeting bots", "count", n)
		}
		select {
		case <-stopCtx.Done():
			return
		case <-ticker.C:
		}
	}
}

func reconcileRecallMeetings(stopCtx, workCtx context.Context, orch *orchestrator.Orchestrator, log *slog.Logger) {
	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-stopCtx.Done():
			return
		case <-ticker.C:
			if n, err := orch.ReconcileCompletedBots(workCtx, time.Now().UTC()); err != nil {
				if workCtx.Err() != nil {
					return
				}
				log.Warn("recall fallback reconciler error", "err", err)
			} else if n > 0 {
				log.Info("reconciled completed recall bots via fallback poll", "count", n)
			}
		}
	}
}

func runGoalSupervisor(stopCtx, workCtx context.Context, orch *orchestrator.Orchestrator, col *telemetry.Collector, interval time.Duration, log *slog.Logger) {
	select {
	case <-stopCtx.Done():
		return
	case <-time.After(30 * time.Second):
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if stopCtx.Err() != nil {
			return
		}
		res, err := orch.RunSupervisorTick(workCtx, time.Now().UTC())
		if err != nil {
			if workCtx.Err() != nil {
				return
			}
			if !errors.Is(err, policy.ErrSystemPaused) {
				log.Warn("goal supervisor tick error", "err", err)
			}
		} else {
			summary := fmt.Sprintf("goals=%d patches=%d digests=%d commits=%d auto_prs=%d decisions=%d", res.GoalsWorked, res.CompiledPatches, res.GroupDigests, res.BookCommits, res.AutonomousPRs, res.DecisionProposals)
			col.RecordSupervisorTick(summary)
			if res.GoalsWorked > 0 || res.PromptedForGoal || res.QueuedApprovals > 0 || res.CompiledPatches > 0 || res.BookCommits > 0 || res.PromotedGoals > 0 || res.GroupDigests > 0 || res.AutonomousPRs > 0 || res.DecisionProposals > 0 {
				log.Info("goal supervisor tick complete",
					"goals_worked", res.GoalsWorked,
					"prompted_for_goal", res.PromptedForGoal,
					"queued_approvals", res.QueuedApprovals,
					"compiled_patches", res.CompiledPatches,
					"book_commits", res.BookCommits,
					"promoted_goals", res.PromotedGoals,
					"group_digests", res.GroupDigests,
					"autonomous_prs", res.AutonomousPRs,
					"decision_proposals", res.DecisionProposals,
				)
			}
		}
		select {
		case <-stopCtx.Done():
			return
		case <-ticker.C:
		}
	}
}

func runPRReviewGateLoop(stopCtx, workCtx context.Context, orch *orchestrator.Orchestrator, col *telemetry.Collector, interval time.Duration, log *slog.Logger) {
	select {
	case <-stopCtx.Done():
		return
	case <-time.After(5 * time.Second):
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if stopCtx.Err() != nil {
			return
		}
		now := time.Now().UTC()
		jobsDone := orch.ReconcileCloudRunPRJobs(workCtx, now)
		if jobsDone > 0 && col != nil {
			col.RecordEvent("cloudrun_completed", true)
		}
		reviewsDone := orch.ReconcileOpenPRReviews(workCtx, time.Now().UTC())
		if jobsDone > 0 || reviewsDone > 0 {
			log.Info("pr review gate sweep complete", "cloudrun_reconciled", jobsDone, "pr_reviews_processed", reviewsDone)
		}
		select {
		case <-stopCtx.Done():
			return
		case <-ticker.C:
		}
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

func loggingMiddleware(col *telemetry.Collector, log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		var reqIDBytes [4]byte
		_, _ = rand.Read(reqIDBytes[:])
		reqID := hex.EncodeToString(reqIDBytes[:])
		w.Header().Set("X-Request-ID", reqID)

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		durMS := time.Since(start).Milliseconds()
		col.RecordHTTP(rec.status)

		if (r.URL.Path == "/healthz" || r.URL.Path == "/favicon.ico") && rec.status < 400 {
			return
		}
		if rec.status >= 500 {
			log.Warn("http request", "request_id", reqID, "method", r.Method, "path", r.URL.Path, "status", rec.status, "duration_ms", durMS)
		} else {
			log.Info("http request", "request_id", reqID, "method", r.Method, "path", r.URL.Path, "status", rec.status, "duration_ms", durMS)
		}
	})
}

func envInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	if n, err := strconv.Atoi(raw); err == nil {
		return n
	}
	return fallback
}

func newPprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	mux.Handle("/debug/pprof/goroutine", pprof.Handler("goroutine"))
	mux.Handle("/debug/pprof/heap", pprof.Handler("heap"))
	mux.Handle("/debug/pprof/allocs", pprof.Handler("allocs"))
	mux.Handle("/debug/pprof/block", pprof.Handler("block"))
	mux.Handle("/debug/pprof/mutex", pprof.Handler("mutex"))
	return mux
}

func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func envBool(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}
