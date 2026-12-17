package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/email"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/mcp"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/scout"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
	"github.com/wjkoh/ghostteam/internal/vertex"
	"github.com/wjkoh/ghostteam/internal/web"
)

var (
	BuildVersion = "v0.1.0-dev"
	GitRevision  = "local"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		fmt.Printf("ghostteam %s (%s)\n", BuildVersion, GitRevision)
	case "validate-config":
		if err := runValidate(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "seed-gaps":
		if err := runSeedGaps(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "serve":
		if err := runServe(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "Usage: ghostteam <serve|validate-config|seed-gaps|version> [flags]")
}

func runValidate(args []string) error {
	fs := flag.NewFlagSet("validate-config", flag.ContinueOnError)
	wlPath := fs.String("whitelist", "", "Path to static whitelist JSON")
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
	fmt.Printf("OK team=%s bot=%s silent_groups=%d users=%d initial_gaps=%d\n",
		wl.TeamID, wl.BotHandle, len(wl.SilentGroupChats), len(wl.Users), len(wl.InitialGaps))
	return nil
}

func runSeedGaps(args []string) error {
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

func runServe(args []string) error {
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

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	wl, err := config.LoadWhitelist(*wlPath)
	if err != nil {
		return err
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	pol := policy.New(wl, st)
	tgToken := os.Getenv("TELEGRAM_BOT_TOKEN")
	resendKey := os.Getenv("RESEND_API_KEY")
	webhookSecret := os.Getenv("RESEND_WEBHOOK_SECRET")
	bookToken := os.Getenv("GHOSTBOOK_BEARER_TOKEN")

	tgClient := telegram.NewClient(tgToken, pol, st)
	mailClient := email.NewResendClient(resendKey, wl.EmailAddress, webhookSecret, pol, st)
	emailFromName := strings.TrimSpace(os.Getenv("EMAIL_FROM_NAME"))
	if emailFromName == "" {
		emailFromName = strings.TrimSpace(os.Getenv("RECALL_BOT_NAME"))
	}
	if emailFromName != "" {
		mailClient.SetFromName(emailFromName)
	}
	bookClient := ghostbook.NewClient(wl.GhostbookURL, bookToken)
	scoutWorker := scout.New(bookClient, st, scout.Config{
		DailyBudgetUSD:   wl.DailyEnrichmentBudget,
		BrightDataAPIKey: os.Getenv("BRIGHTDATA_API_KEY"),
		BrightDataZone:   os.Getenv("BRIGHTDATA_ZONE"),
	})

	var builderWorker builder.StagingWorker
	autoDeployStaging := envBool("BUILDER_AUTO_DEPLOY_STAGING", false)
	ghCfg := builder.GitHubConfig{
		Owner:             os.Getenv("BUILDER_GITHUB_OWNER"),
		Repo:              os.Getenv("BUILDER_GITHUB_REPO"),
		Token:             os.Getenv("BUILDER_GITHUB_TOKEN"),
		ReviewerToken:     os.Getenv("BUILDER_GITHUB_REVIEWER_TOKEN"),
		BaseBranch:        os.Getenv("BUILDER_BASE_BRANCH"),
		StagingTarget:     os.Getenv("BUILDER_STAGING_TARGET"),
		VerifyWorkflow:    os.Getenv("BUILDER_VERIFY_WORKFLOW"),
		DeployWorkflow:    os.Getenv("BUILDER_DEPLOY_WORKFLOW"),
		LiveSoakWorkflow:  os.Getenv("BUILDER_LIVE_SOAK_WORKFLOW"),
		AutoApprovePR:     envBool("BUILDER_AUTO_APPROVE_PR", false),
		AutoDeployStaging: autoDeployStaging,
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
	var agentLoop orchestrator.AgentLoopRunner
	vCfg := vertex.ConfigFromEnv()
	if vCfg.Enabled() {
		vClient := vertex.NewClient(vCfg)
		gate = vertex.NewDecisionGate(vClient)
		synth = vertex.NewSynthesizer(vClient, wl.GhostbookURL)
		compiler = vertex.NewCompiler(vClient)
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
		APIKey:        os.Getenv("RECALL_API_KEY"),
		Region:        os.Getenv("RECALL_REGION"),
		WebhookSecret: os.Getenv("RECALL_WEBHOOK_SECRET"),
		BotName:       os.Getenv("RECALL_BOT_NAME"),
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
	}

	mediaDir := strings.TrimSpace(os.Getenv("MEDIA_DIR"))
	if mediaDir == "" {
		mediaDir = filepath.Join(filepath.Dir(*dbPath), "media")
	}

	orch := orchestrator.New(orchestrator.Dependencies{
		Whitelist:       wl,
		Store:           st,
		Policy:          pol,
		Telegram:        tgClient,
		VoiceDownloader: tgClient,
		Email:           mailClient,
		GhostBook:       bookClient,
		Scout:           scoutWorker,
		Builder:         builderWorker,
		CloudRun:        crRunner,
		Recall:          recallPort,
		MediaDir:        mediaDir,
		PublicBaseURL:   strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")),
		Gate:            gate,
		Synthesizer:     synth,
		Compiler:        compiler,
		AgentLoop:       agentLoop,
		MCPRegistry:     mcpRegistry,
		Logger:          logger,
	})
	if n, err := orch.SeedInitialGaps(context.Background()); err == nil {
		logger.Info("seeded initial gaps", "count", n, "team_id", wl.TeamID)
	}

	mux := http.NewServeMux()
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
	mux.HandleFunc("/internal/metrics", func(w http.ResponseWriter, r *http.Request) {
		m, err := st.Metrics(r.Context())
		if err != nil {
			http.Error(w, "metrics error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(m)
	})
	mux.Handle("/webhooks/resend", mailClient.WebhookHandler(orch.HandleInboundEmail))

	calFeedToken := strings.TrimSpace(os.Getenv("CALENDAR_FEED_TOKEN"))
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

	dashToken := strings.TrimSpace(os.Getenv("DASHBOARD_TOKEN"))
	web.NewDashboard(dashToken, wl, st, orch).Register(mux)
	if dashToken != "" {
		logger.Info("web approval dashboard enabled at /")
	}

	srv := &http.Server{
		Addr:              *listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Graceful drain context: stops new polls immediately on SIGTERM/SIGINT while giving
	// in-flight HTTP webhooks, Telegram replies, MP3 downloads, and HIGH-thinking compilations
	// up to 45s to finish cleanly before SQLite closes.
	const drainTimeout = 75 * time.Second
	workCtx, cancelWork := context.WithCancel(context.Background())
	defer cancelWork()

	var wg sync.WaitGroup
	startWorker := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}

	if recallClient != nil {
		// Return HTTP 202 Accepted to Recall/Svix immediately after signature verification so
		// multi-minute MP3 downloads and Gemini 4 Neon GCS audio transcription never trigger
		// webhook HTTP timeouts or context cancellation.
		mux.Handle("/webhooks/recall", recallClient.WebhookHandler(func(_ context.Context, ev recall.WebhookEvent) error {
			startWorker(func() {
				jobCtx, cancel := context.WithTimeout(workCtx, 5*time.Minute)
				defer cancel()
				if err := orch.HandleRecallWebhook(jobCtx, ev); err != nil {
					logger.Warn("async recall webhook processing failed", "bot_id", ev.BotID, "event", ev.Event, "err", err)
				}
			})
			return nil
		}))
	}

	if tgToken != "" {
		startWorker(func() { pollTelegram(ctx, workCtx, tgClient, orch, logger) })
	} else {
		logger.Info("TELEGRAM_BOT_TOKEN unset; running HTTP/webhook mode only")
	}

	if resendKey != "" && webhookSecret == "" {
		startWorker(func() { pollResend(ctx, workCtx, mailClient, orch, logger) })
		logger.Info("resend receiving poller enabled (10s interval; set RESEND_WEBHOOK_SECRET to switch to push webhooks)", "address", wl.EmailAddress)
	}

	if recallClient != nil {
		startWorker(func() { scheduleRecurringMeetings(ctx, workCtx, orch, logger) })
		startWorker(func() { reconcileRecallMeetings(ctx, workCtx, orch, logger) })
	}

	supervisorMinutes := envInt("SUPERVISOR_INTERVAL_MINUTES", 15)
	if supervisorMinutes > 0 {
		startWorker(func() { runGoalSupervisor(ctx, workCtx, orch, time.Duration(supervisorMinutes)*time.Minute, logger) })
		logger.Info("24/7 autonomous goal supervisor enabled", "interval_minutes", supervisorMinutes)
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		logger.Info("shutdown signal received; draining in-flight requests and workers", "drain_timeout", drainTimeout.String())
		shutCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			logger.Warn("http server graceful shutdown timeout", "err", err)
		}
		doneWorkers := make(chan struct{})
		go func() {
			wg.Wait()
			close(doneWorkers)
		}()
		select {
		case <-doneWorkers:
			logger.Info("all background workers drained cleanly")
		case <-shutCtx.Done():
			logger.Warn("background worker drain timed out; cancelling remaining work")
			cancelWork()
			<-doneWorkers
		}
	}()

	logger.Info("ghostteam listening", "addr", *listen, "team_id", wl.TeamID, "version", BuildVersion)
	err = srv.ListenAndServe()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		stop()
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

func runGoalSupervisor(stopCtx, workCtx context.Context, orch *orchestrator.Orchestrator, interval time.Duration, log *slog.Logger) {
	// Wait 30 seconds after startup so seed-gaps and initial pollers settle before the first autonomous tick.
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
		} else if res.GoalsWorked > 0 || res.PromptedForGoal || res.QueuedApprovals > 0 || res.CompiledPatches > 0 || res.BookCommits > 0 || res.PromotedGoals > 0 || res.GroupDigests > 0 {
			log.Info("goal supervisor tick complete",
				"goals_worked", res.GoalsWorked,
				"prompted_for_goal", res.PromptedForGoal,
				"queued_approvals", res.QueuedApprovals,
				"compiled_patches", res.CompiledPatches,
				"book_commits", res.BookCommits,
				"promoted_goals", res.PromotedGoals,
				"group_digests", res.GroupDigests,
			)
		}
		select {
		case <-stopCtx.Done():
			return
		case <-ticker.C:
		}
	}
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
