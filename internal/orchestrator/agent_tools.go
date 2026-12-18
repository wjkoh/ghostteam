package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/scout"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telemetry"
)

// AgentToolSpec declares one callable tool exposed to the multi-turn gemini-4-neon function-calling loop.
type AgentToolSpec struct {
	Name        string
	Description string
	Parameters  map[string]any
}

// AgentToolExecutor executes a single tool call requested by gemini-4-neon and returns a JSON-serializable map.
type AgentToolExecutor func(ctx context.Context, name string, args map[string]any) (map[string]any, error)

// AgentLoopRequest configures one bounded multi-turn thinking and tool-calling session.
type AgentLoopRequest struct {
	Operation     string // Optional llm_usage_daily operation tag; defaults to "agent_turn".
	Model         string
	ThinkingLevel string // "LOW" | "HIGH"
	SystemPrompt  string
	UserPrompt    string
	MaxTurns      int
	Tools         []AgentToolSpec
	Execute       AgentToolExecutor
}

// AgentLoopResult captures the final grounded response plus telemetry for trajectory auditing.
type AgentLoopResult struct {
	Text      string
	TurnsUsed int
	ToolCalls []string
}

// AgentLoopRunner abstracts the multi-turn Vertex AI function-calling loop for hermetic offline testing.
type AgentLoopRunner interface {
	RunAgentLoop(ctx context.Context, req AgentLoopRequest) (AgentLoopResult, error)
}

func (o *Orchestrator) buildAgentTools(readOnly bool) []AgentToolSpec {
	tools := []AgentToolSpec{
		{
			Name:        "search_book",
			Description: "Full-text BM25 and exact substring search across all chapters of the Master Book.",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"query": map[string]any{"type": "STRING", "description": "Keywords, topic, or exact phrase to find"},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "read_chapter",
			Description: "Read the full Markdown content, revision SHA, and live URL of a Master Book chapter (or STYLE_GUIDE) by slug.",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"slug": map[string]any{"type": "STRING", "description": "Chapter slug without .md, e.g. 04-settlement-rails or briefing-2026-12-15-acme-call"},
				},
				"required": []string{"slug"},
			},
		},
		{
			Name:        "list_recent_book_changes",
			Description: "List recent Git commits made to the Master Book with authors, commit messages, and changed files.",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"limit": map[string]any{"type": "INTEGER", "description": "Number of recent commits (1-15)"},
				},
			},
		},
		{
			Name:        "list_open_gaps",
			Description: "List all tracked /board gap tickets, their statuses, target chapters, and owners.",
			Parameters:  map[string]any{"type": "OBJECT", "properties": map[string]any{}},
		},
		{
			Name:        "list_recent_meetings",
			Description: "List recently captured meeting recordings, participants, summaries, and transcript excerpts.",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"limit": map[string]any{"type": "INTEGER", "description": "Maximum number of meetings (1-6)"},
				},
			},
		},
		{
			Name:        "list_private_notes",
			Description: "List recent working-memory notes stored in GhostTeam SQLite (strictly scoped to caller visibility).",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"limit": map[string]any{"type": "INTEGER", "description": "Maximum notes to return (1-10)"},
				},
			},
		},
		{
			Name:        "search_chat_history",
			Description: "Search across all historical Telegram group messages, group history backfills, working notes, and meeting transcripts by Korean or English keywords, speaker, or room name (strictly isolates private_only notes and other users' 1:1 DMs).",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"query": map[string]any{"type": "STRING", "description": "Keywords, person name, topic, or company to search for"},
					"room":  map[string]any{"type": "STRING", "description": "Optional substring filter on Telegram group name or meeting title"},
					"limit": map[string]any{"type": "INTEGER", "description": "Maximum hits to return (default 10, max 20)"},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "get_system_telemetry",
			Description: "Inspect GhostTeam's own runtime health, LLM token/error counters, recent warnings/errors, and recent slow tool calls for self-debugging (admin or supervisor only).",
			Parameters:  map[string]any{"type": "OBJECT", "properties": map[string]any{}},
		},
		{
			Name:        "get_service_observability",
			Description: "Inspect live health, /api/telemetry errors, Cloud Logging errors, and failed GitHub Actions CI runs across all monitored services and repositories.",
			Parameters:  map[string]any{"type": "OBJECT", "properties": map[string]any{}},
		},
	}

	if o.scout != nil {
		tools = append(tools, AgentToolSpec{
			Name:        "lookup_public_registry",
			Description: "Query free public financial and regulatory registries (sec for US SEC EDGAR Form D/filings, mas for Singapore MAS Financial Institutions Directory, acra for Singapore ACRA business registry, ofac for US Treasury OFAC sanctions).",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"provider": map[string]any{
						"type":        "STRING",
						"enum":        []string{scout.ProviderSEC, scout.ProviderMAS, scout.ProviderACRA, scout.ProviderOFAC},
						"description": "Public registry provider to query",
					},
					"query": map[string]any{"type": "STRING", "description": "Entity, fund, or institution name to verify"},
				},
				"required": []string{"provider", "query"},
			},
		})
	}
	if o.scout != nil && o.scout.BrightDataEnabled() {
		tools = append(tools, AgentToolSpec{
			Name:        "search_web_brightdata",
			Description: "Run a live open-web Google SERP search via Bright Data (strictly bounded by the daily USD budget cap).",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"query": map[string]any{"type": "STRING", "description": "Focused web search query"},
				},
				"required": []string{"query"},
			},
		})
	}
	if o.issueGitHub() != nil && len(o.allowedGitHubIssueRepos()) > 0 {
		tools = append(tools,
			AgentToolSpec{
				Name:        "list_github_issues",
				Description: "List GitHub issues across allowlisted repositories (strictly read-only; filters out pull requests).",
				Parameters: map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"repo":  map[string]any{"type": "STRING", "description": "Optional owner/repo slug from allowlisted repos; omit to list across all allowlisted repos"},
						"state": map[string]any{"type": "STRING", "enum": []string{"open", "closed", "all"}, "description": "Issue state filter (default open)"},
						"limit": map[string]any{"type": "INTEGER", "description": "Maximum issues per repo (1-20, default 10)"},
					},
				},
			},
			AgentToolSpec{
				Name:        "get_github_issue",
				Description: "Read the full body, labels, and discussion comments of a specific GitHub issue in an allowlisted repository.",
				Parameters: map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"repo":   map[string]any{"type": "STRING", "description": "Allowlisted owner/repo slug"},
						"number": map[string]any{"type": "INTEGER", "description": "GitHub issue number"},
					},
					"required": []string{"repo", "number"},
				},
			},
		)
	}
	if o.repoContentGitHub() != nil && len(o.allowedGitHubIssueRepos()) > 0 {
		tools = append(tools, AgentToolSpec{
			Name:        "read_github_repo_file",
			Description: "List a directory or read a text file from an allowlisted GitHub repository default branch to study real code structure before commenting or planning.",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"repo": map[string]any{"type": "STRING", "description": "Allowlisted owner/repo slug"},
					"path": map[string]any{"type": "STRING", "description": "Directory or file path inside the repo; leave empty for repository root listing"},
				},
				"required": []string{"repo"},
			},
		})
	}

	if !readOnly {
		tools = append(tools,
			AgentToolSpec{
				Name:        "save_private_note",
				Description: "Store a sensitive, early, or working-draft finding strictly in private GhostTeam SQLite memory (never published to Master Book).",
				Parameters: map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"sensitivity":  map[string]any{"type": "STRING", "enum": []string{"private_only", "working_draft", "candidate_for_book"}},
						"chapter_hint": map[string]any{"type": "STRING"},
						"content":      map[string]any{"type": "STRING"},
					},
					"required": []string{"content"},
				},
			},
			AgentToolSpec{
				Name:        "queue_teammate_outreach",
				Description: "Queue an approval-gated 1:1 Telegram DM draft in the Admin Approval Inbox for a proactive_pilot teammate. Never sends directly.",
				Parameters: map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"telegram_id": map[string]any{"type": "INTEGER", "description": "Numeric Telegram user ID of an eligible proactive_pilot teammate"},
						"title":       map[string]any{"type": "STRING"},
						"question":    map[string]any{"type": "STRING"},
					},
					"required": []string{"telegram_id", "title", "question"},
				},
			},
		)
		if o.cloudrun != nil {
			tools = append(tools, AgentToolSpec{
				Name:        "dispatch_sandbox_agent",
				Description: "Launch an isolated ephemeral Cloud Run Linux sandbox worker (4 vCPU, 8 GiB, Playwright Chromium, git, Node, Python, ffmpeg) for heavy coding or browser verification.",
				Parameters: map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"objective": map[string]any{"type": "STRING", "description": "Clear engineering or browser verification task"},
						"repo_url":  map[string]any{"type": "STRING", "description": "Optional https:// git repository URL to clone"},
						"branch":    map[string]any{"type": "STRING", "description": "Optional git branch name"},
					},
					"required": []string{"objective"},
				},
			})
		}
	}

	if o.mcp != nil {
		for _, t := range o.mcp.Tools(readOnly) {
			tools = append(tools, AgentToolSpec{
				Name:        t.FullName,
				Description: fmt.Sprintf("[MCP:%s] %s", t.ServerName, t.Description),
				Parameters:  t.Parameters,
			})
		}
	}
	return tools
}

func (o *Orchestrator) executeAgentTool(ctx context.Context, readOnly bool, caller config.User, name string, args map[string]any) (res map[string]any, err error) {
	start := time.Now()
	defer func() {
		durMS := time.Since(start).Milliseconds()
		tr := telemetry.ToolCallTrace{
			Tool:       name,
			DurationMS: durMS,
			OK:         err == nil,
		}
		if err != nil {
			tr.Error = truncateRunes(err.Error(), 240)
		}
		if o.telemetry != nil {
			o.telemetry.RecordToolCall(tr)
		}
		if err != nil {
			o.log.Warn("agent tool failed", "tool", name, "duration_ms", durMS, "err", err)
		} else {
			o.log.Info("agent tool executed", "tool", name, "duration_ms", durMS)
		}
	}()
	strArg := func(k string) string {
		if v, ok := args[k].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	intArg := func(k string, def int) int {
		switch v := args[k].(type) {
		case float64:
			if int(v) > 0 {
				return int(v)
			}
		case int:
			if v > 0 {
				return v
			}
		case int64:
			if int(v) > 0 {
				return int(v)
			}
		}
		return def
	}

	switch name {
	case "search_book":
		if o.book == nil {
			return map[string]any{"error": "ghostbook client not configured"}, nil
		}
		q := strArg("query")
		if q == "" {
			return map[string]any{"error": "query is required"}, nil
		}
		res, err := o.book.Search(ctx, q)
		if err != nil {
			return nil, err
		}
		return map[string]any{"matches": truncateRunes(strings.TrimSpace(res), 6000)}, nil

	case "read_chapter":
		if o.book == nil {
			return map[string]any{"error": "ghostbook client not configured"}, nil
		}
		slug := normalizeChapterSlug(strArg("slug"))
		if slug == "" && strings.EqualFold(strArg("slug"), "STYLE_GUIDE") {
			slug = "STYLE_GUIDE"
		}
		if slug == "" {
			return map[string]any{"error": "valid chapter slug is required"}, nil
		}
		raw, err := o.book.ReadChapter(ctx, slug)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"slug":     slug,
			"live_url": o.chapterURL(slug),
			"content":  truncateRunes(extractChapterMarkdown(raw), 10000),
		}, nil

	case "list_recent_book_changes":
		watcher, ok := o.book.(ghostbook.BookWatcher)
		if !ok || o.book == nil {
			return map[string]any{"commits": []any{}}, nil
		}
		lim := intArg("limit", 8)
		if lim > 15 {
			lim = 15
		}
		commits, err := watcher.ListRecentChanges(ctx, lim)
		if err != nil {
			return nil, err
		}
		return map[string]any{"commits": commits}, nil

	case "list_open_gaps":
		tickets, err := o.store.ListAllTickets(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"tickets": tickets}, nil

	case "list_recent_meetings":
		lim := intArg("limit", 4)
		if lim > 6 {
			lim = 6
		}
		arts, err := o.store.ListRecentMeetingArtifacts(ctx, lim)
		if err != nil {
			return nil, err
		}
		rows := make([]map[string]any, 0, len(arts))
		for _, a := range arts {
			rows = append(rows, map[string]any{
				"bot_id":       a.BotID,
				"title":        a.Title,
				"participants": a.Participants,
				"summary":      truncateRunes(a.Summary, 1000),
				"excerpt":      truncateRunes(a.Transcript, 1600),
				"updated_at":   a.UpdatedAt.UTC().Format(time.RFC3339),
			})
		}
		return map[string]any{"meetings": rows}, nil

	case "list_private_notes":
		lim := intArg("limit", 6)
		if lim > 10 {
			lim = 10
		}
		isAdmin := caller.Tier == config.TierPilotAdmin || (!readOnly && caller.TelegramID == 0)
		notes, err := o.store.ListPrivateNotesForUser(ctx, caller.TelegramID, isAdmin, lim)
		if err != nil {
			return nil, err
		}
		return map[string]any{"notes": notes}, nil

	case "search_chat_history":
		q := strArg("query")
		room := strArg("room")
		if q == "" && room == "" {
			return map[string]any{"error": "query or room is required"}, nil
		}
		lim := intArg("limit", 10)
		if lim > 20 {
			lim = 20
		}
		hits, err := o.store.SearchHistory(ctx, store.HistorySearchRequest{
			Query:             q,
			Room:              room,
			ViewerUserID:      caller.TelegramID,
			IncludeTeamDrafts: true,
			Limit:             lim,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"hits": hits, "count": len(hits)}, nil

	case "get_system_telemetry":
		isAdmin := caller.Tier == config.TierPilotAdmin || (!readOnly && caller.TelegramID == 0)
		if !isAdmin {
			return map[string]any{"error": "restricted to pilot_admin or autonomous supervisor"}, nil
		}
		if o.telemetry == nil {
			return map[string]any{"status": "telemetry collector not attached"}, nil
		}
		snap := o.telemetry.Snapshot()
		if len(snap.RecentErrors) > 15 {
			snap.RecentErrors = snap.RecentErrors[:15]
		}
		if len(snap.RecentLLMCalls) > 15 {
			snap.RecentLLMCalls = snap.RecentLLMCalls[:15]
		}
		if len(snap.RecentToolCalls) > 15 {
			snap.RecentToolCalls = snap.RecentToolCalls[:15]
		}
		snap.RecentLogs = nil
		return map[string]any{"telemetry": snap}, nil

	case "lookup_public_registry":
		if o.scout == nil {
			return map[string]any{"error": "scout registry lookups not enabled"}, nil
		}
		provider := strings.ToLower(strArg("provider"))
		switch provider {
		case scout.ProviderSEC, scout.ProviderMAS, scout.ProviderACRA, scout.ProviderOFAC:
		default:
			return map[string]any{"error": "provider must be one of sec, mas, acra, or ofac"}, nil
		}
		q := strArg("query")
		if q == "" {
			return map[string]any{"error": "query is required"}, nil
		}
		dossier, err := o.scout.PrecheckAndEnrich(ctx, q, []string{provider})
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"provider": provider,
			"findings": dossier.Findings,
		}, nil

	case "search_web_brightdata":
		if o.scout == nil || !o.scout.BrightDataEnabled() {
			return map[string]any{"error": "brightdata search not enabled"}, nil
		}
		q := strArg("query")
		if q == "" {
			return map[string]any{"error": "query is required"}, nil
		}
		dossier, err := o.scout.PrecheckAndEnrich(ctx, q, []string{scout.ProviderBrightData})
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"findings":         dossier.Findings,
			"daily_spend_usd":  dossier.DailySpendUSD,
			"budget_exhausted": dossier.BudgetExhausted,
		}, nil

	case "save_private_note":
		if readOnly {
			return map[string]any{"error": "not allowed in read-only mode"}, nil
		}
		content := strArg("content")
		if content == "" {
			return map[string]any{"error": "content is required"}, nil
		}
		sens := strArg("sensitivity")
		if sens == "" {
			sens = "working_draft"
		}
		id, err := o.store.CreatePrivateNote(ctx, store.PrivateNote{
			OwnerUserID: caller.TelegramID,
			SourceKind:  "agent_loop",
			SourceRef:   "supervisor",
			Sensitivity: sens,
			ChapterHint: strArg("chapter_hint"),
			Content:     content,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"note_id": id, "status": "saved"}, nil

	case "queue_teammate_outreach":
		if readOnly {
			return map[string]any{"error": "not allowed in read-only mode"}, nil
		}
		targetID := int64(intArg("telegram_id", 0))
		user, ok := o.wl.LookupUser(targetID)
		if !ok || user.Tier == config.TierNeverDM || user.Tier == config.TierPilotAdmin || user.Tier != config.TierProactivePilot {
			return map[string]any{"error": "recipient is not eligible for proactive_pilot outreach"}, nil
		}
		title := strArg("title")
		question := strArg("question")
		if title == "" || question == "" {
			return map[string]any{"error": "title and question are required"}, nil
		}
		impScore, impOK := o.checkOutreachImportance(ctx, "agent_outreach_dm", user.DisplayName, formatUserRoleProfile(user), title, question)
		if !impOK {
			return map[string]any{
				"status":           "skipped_low_importance",
				"importance_score": impScore,
				"threshold":        o.outreachThreshold(),
				"reason":           "Below outreach_importance_threshold; do not interrupt teammate with low-priority outreach.",
			}, nil
		}
		draft := o.draftGapOutreach(ctx, user, store.Ticket{Title: title, Question: question}, "", "")
		metaBytes, _ := json.Marshal(ProactiveDMMeta{
			Options:        draft.Options,
			RelevanceScore: impScore,
			Rationale:      fmt.Sprintf("High-importance supervisor outreach (decision score p=%.2f >= %.2f).", impScore, o.outreachThreshold()),
		})
		aprID, err := o.store.CreateApproval(ctx, store.Approval{
			Kind:         "proactive_dm",
			TargetUserID: targetID,
			Body:         draft.Message,
			MetadataJSON: string(metaBytes),
		})
		if err != nil {
			return nil, err
		}
		o.notifyAdminsApproval(ctx, aprID, fmt.Sprintf("Agent Outreach Draft (p=%.2f) -> %s", impScore, user.DisplayName), draft.Message)
		return map[string]any{"approval_id": aprID, "importance_score": impScore, "status": "queued_for_admin_approval"}, nil

	case "dispatch_sandbox_agent":
		if readOnly {
			return map[string]any{"error": "not allowed in read-only mode"}, nil
		}
		if o.cloudrun == nil {
			return map[string]any{"error": "cloud run worker not configured"}, nil
		}
		obj := strArg("objective")
		if obj == "" {
			return map[string]any{"error": "objective is required"}, nil
		}
		repoURL := strArg("repo_url")
		branch := strArg("branch")
		payloadMap := map[string]any{"objective": obj, "max_turns": 20}
		if repoURL != "" {
			payloadMap["repo_url"] = repoURL
		}
		if branch != "" {
			payloadMap["branch"] = branch
		}
		pBytes, _ := json.Marshal(payloadMap)
		exec, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
			Kind:        "agent_task",
			PayloadJSON: string(pBytes),
		})
		if o.telemetry != nil {
			o.telemetry.RecordEvent("cloudrun_dispatch", err == nil)
		}
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(exec.ResultGCSURI) != "" {
			o.trackCloudRunPRJob(ctx, exec, normalizeRepoSlug(repoURL), truncateRunes(obj, 100), branch, time.Now().UTC())
		}
		return map[string]any{
			"task_id":        exec.TaskID,
			"execution":      exec.Name,
			"result_gcs_uri": exec.ResultGCSURI,
		}, nil

	case "list_github_issues":
		gh := o.issueGitHub()
		if gh == nil {
			return map[string]any{"error": "github issue client not configured"}, nil
		}
		allowed := o.allowedGitHubIssueRepos()
		if len(allowed) == 0 {
			return map[string]any{"error": "no allowlisted github issue repositories configured"}, nil
		}
		reqRepo := normalizeRepoSlug(strArg("repo"))
		targetRepos := allowed
		if reqRepo != "" {
			if !o.isAllowedGitHubIssueRepo(reqRepo) {
				return map[string]any{"error": fmt.Sprintf("repository %q is not allowlisted", reqRepo)}, nil
			}
			targetRepos = []string{reqRepo}
		}
		state := strings.ToLower(strArg("state"))
		if state == "" {
			state = "open"
		}
		lim := intArg("limit", 10)
		if lim > 20 {
			lim = 20
		}
		var rows []map[string]any
		for _, slug := range targetRepos {
			owner, repoName, ok := splitRepoSlug(slug)
			if !ok {
				continue
			}
			issues, err := gh.ListIssues(ctx, owner, repoName, state, time.Time{}, lim)
			if err != nil {
				return nil, err
			}
			for _, iss := range issues {
				rows = append(rows, map[string]any{
					"repo":       slug,
					"number":     iss.Number,
					"title":      iss.Title,
					"state":      iss.State,
					"author":     iss.Author,
					"labels":     iss.Labels,
					"url":        iss.URL,
					"updated_at": iss.UpdatedAt.UTC().Format(time.RFC3339),
					"excerpt":    truncateRunes(iss.Body, 400),
				})
			}
		}
		return map[string]any{"issues": rows, "count": len(rows)}, nil

	case "get_github_issue":
		gh := o.issueGitHub()
		if gh == nil {
			return map[string]any{"error": "github issue client not configured"}, nil
		}
		reqRepo := normalizeRepoSlug(strArg("repo"))
		if reqRepo == "" {
			if allowed := o.allowedGitHubIssueRepos(); len(allowed) == 1 {
				reqRepo = allowed[0]
			}
		}
		if !o.isAllowedGitHubIssueRepo(reqRepo) {
			return map[string]any{"error": fmt.Sprintf("repository %q is not allowlisted", reqRepo)}, nil
		}
		num := intArg("number", 0)
		if num <= 0 {
			return map[string]any{"error": "positive issue number is required"}, nil
		}
		owner, repoName, ok := splitRepoSlug(reqRepo)
		if !ok {
			return map[string]any{"error": "invalid repository slug"}, nil
		}
		iss, err := gh.GetIssue(ctx, owner, repoName, num)
		if err != nil {
			return nil, err
		}
		comments := make([]map[string]any, 0, len(iss.Comments))
		for _, c := range iss.Comments {
			comments = append(comments, map[string]any{
				"author":     c.Author,
				"created_at": c.CreatedAt.UTC().Format(time.RFC3339),
				"body":       truncateRunes(c.Body, 1200),
			})
		}
		return map[string]any{
			"repo":       reqRepo,
			"number":     iss.Number,
			"title":      iss.Title,
			"state":      iss.State,
			"author":     iss.Author,
			"labels":     iss.Labels,
			"assignees":  iss.Assignees,
			"url":        iss.URL,
			"updated_at": iss.UpdatedAt.UTC().Format(time.RFC3339),
			"body":       truncateRunes(iss.Body, 8000),
			"comments":   comments,
		}, nil

	case "get_service_observability":
		reps := o.latestObservabilityReports(ctx)
		if len(reps) == 0 && o.observer != nil {
			now := time.Now().UTC()
			for _, svc := range o.effectiveMonitoredServices() {
				reps = append(reps, o.observer.ProbeService(ctx, svc, now))
			}
		}
		return map[string]any{
			"services": reps,
			"count":    len(reps),
		}, nil

	case "read_github_repo_file":
		rc := o.repoContentGitHub()
		if rc == nil {
			return map[string]any{"error": "github repo content reader not configured"}, nil
		}
		reqRepo := normalizeRepoSlug(strArg("repo"))
		if !o.isAllowedGitHubIssueRepo(reqRepo) {
			return map[string]any{"error": fmt.Sprintf("repository %q is not allowlisted", reqRepo)}, nil
		}
		owner, repoName, ok := splitRepoSlug(reqRepo)
		if !ok {
			return map[string]any{"error": "invalid repository slug"}, nil
		}
		content, err := rc.GetRepoContent(ctx, owner, repoName, strArg("path"))
		if err != nil {
			return nil, err
		}
		if content.Kind == "dir" {
			return map[string]any{
				"repo":    reqRepo,
				"path":    content.Path,
				"kind":    "dir",
				"entries": content.Entries,
			}, nil
		}
		return map[string]any{
			"repo":    reqRepo,
			"path":    content.Path,
			"kind":    "file",
			"content": truncateRunes(content.Content, 12000),
		}, nil
	}

	if strings.HasPrefix(name, "mcp_") && o.mcp != nil {
		out, err := o.mcp.Call(ctx, name, args, readOnly)
		if err != nil {
			return nil, err
		}
		return map[string]any{"result": truncateRunes(out, 8000)}, nil
	}
	return map[string]any{"error": fmt.Sprintf("unknown tool %q", name)}, nil
}

func (o *Orchestrator) answerDMWithAgentLoop(ctx context.Context, user config.User, text, meetingsSummary string) (string, bool) {
	if o.agentLoop == nil {
		return "", false
	}
	maxChars := o.directReplyLimit()
	sysPrompt := fmt.Sprintf(
		"You are GhostTeam, an autonomous internal AI agent team replying to a teammate in Telegram DM. "+
			"Use your tools (search_book, read_chapter, list_recent_book_changes, list_open_gaps, list_recent_meetings, list_private_notes, search_chat_history, search_web_brightdata, and any MCP tools) across multiple turns whenever needed to verify exact facts, compare chapters, or inspect past group chats and recent meetings before answering. "+
			"Reply in the exact same language as the user's message. "+
			"Apply Strunk & White prose standards across English and Korean: active voice, crisp 12-20 word sentences, omit needless words, natural honorifics with zero flattering fluff, ZERO inline parentheses (...), ZERO single quotes or scare quotes, ZERO em dashes (—), and ZERO middots (·) — use commas or natural conjunctions instead. "+
			"Format using ONLY valid Telegram HTML tags: <b>bold title</b>, <code>ID</code>, and <a href=\"URL\">link text</a>. "+
			"Use a crisp bold header line, clean newline bullets starting with '• ', and end with clickable links to the exact related Master Book chapter or section URL(s) (%s/chapters/<slug>#<section>) rather than the bare homepage whenever specific chapters apply. "+
			"Escape literal & as &amp;. Never use Markdown asterisks, backticks, <br>, <p>, or <ul> tags. "+
			"Never fabricate facts. Keep the entire reply strictly under %d characters.",
		strings.TrimRight(o.wl.GhostbookURL, "/"), maxChars,
	)
	var prompt strings.Builder
	fmt.Fprintf(&prompt, "Teammate: %s (%s, role: %s)\n", user.DisplayName, user.Honorific, user.Role)
	fmt.Fprintf(&prompt, "Current UTC time: %s\n", time.Now().UTC().Format(time.RFC3339))
	if strings.TrimSpace(meetingsSummary) != "" {
		fmt.Fprintf(&prompt, "\nUpcoming calendar snapshot:\n%s\n", truncateRunes(meetingsSummary, 1000))
	}
	fmt.Fprintf(&prompt, "\nUser message:\n%s", strings.TrimSpace(text))

	res, err := o.agentLoop.RunAgentLoop(ctx, AgentLoopRequest{
		ThinkingLevel: "LOW",
		SystemPrompt:  sysPrompt,
		UserPrompt:    prompt.String(),
		MaxTurns:      6,
		Tools:         o.buildAgentTools(true),
		Execute: func(tctx context.Context, name string, args map[string]any) (map[string]any, error) {
			return o.executeAgentTool(tctx, true, user, name, args)
		},
	})
	if err != nil || strings.TrimSpace(res.Text) == "" {
		if err != nil {
			o.log.Warn("multi-turn DM agent loop fallback", "err", err)
		}
		return "", false
	}
	if len(res.ToolCalls) > 0 {
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			ActorID:    user.TelegramID,
			EventType:  "dm_agent_loop",
			BeforeText: truncateRunes(text, 240),
			AfterText:  fmt.Sprintf("turns=%d tools=%s", res.TurnsUsed, strings.Join(res.ToolCalls, ",")),
			Decision:   "replied",
		})
	}
	return truncateRunes(strings.TrimSpace(res.Text), maxChars), true
}

func (o *Orchestrator) runGoalWithAgentLoop(ctx context.Context, goal store.Goal, now time.Time, maxTurns int) (findings string, turns int, toolCalls []string, ok bool) {
	if o.agentLoop == nil {
		return "", 0, nil, false
	}
	if maxTurns <= 0 {
		maxTurns = 8
	}
	sysPrompt := "You are the autonomous GhostTeam Research and Execution Agent working a tracked team goal in a bounded multi-turn tool loop. " +
		"Investigate the goal thoroughly using search_book, read_chapter, list_recent_meetings, list_open_gaps, list_private_notes, search_chat_history, lookup_public_registry, search_web_brightdata, and any configured MCP tools. " +
		"You may store early/sensitive findings via save_private_note, launch heavy coding/Playwright checks via dispatch_sandbox_agent when genuinely needed, or queue an approval-gated teammate question via queue_teammate_outreach only when a concrete human binary decision is required. " +
		"Return a crisp, citation-backed synthesis of verified facts discovered in this cycle so the Knowledge Compiler can decide whether Master Book chapters need updates."

	prompt := fmt.Sprintf("Current UTC time: %s\nGoal ID: %s\nPriority: %d\nLinked Ticket: %s\nTitle: %s\nDescription: %s\nPrior notes: %s",
		now.UTC().Format(time.RFC3339), goal.ID, goal.Priority, goal.TicketID, goal.Title, goal.Description, goal.Notes)

	res, err := o.agentLoop.RunAgentLoop(ctx, AgentLoopRequest{
		ThinkingLevel: "HIGH",
		SystemPrompt:  sysPrompt,
		UserPrompt:    prompt,
		MaxTurns:      maxTurns,
		Tools:         o.buildAgentTools(false),
		Execute: func(tctx context.Context, name string, args map[string]any) (map[string]any, error) {
			return o.executeAgentTool(tctx, false, config.User{Tier: config.TierPilotAdmin}, name, args)
		},
	})
	if err != nil {
		o.log.Warn("goal agent loop fallback", "goal_id", goal.ID, "err", err)
		return "", 0, nil, false
	}
	return strings.TrimSpace(res.Text), res.TurnsUsed, res.ToolCalls, true
}

// normalizeRepoSlug extracts a clean "owner/repo" slug from a plain slug, HTTPS URL, or SSH URL.
// It fails closed by returning "" for empty, traversal, or malformed inputs, and strips credentials,
// query strings, fragments, and trailing ".git" suffixes.
func normalizeRepoSlug(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return ""
		}
		s = u.Path
	} else if idx := strings.Index(s, ":"); idx >= 0 {
		s = s[idx+1:]
	} else if at := strings.Index(s, "@"); at >= 0 {
		if slash := strings.Index(s, "/"); slash < 0 || at < slash {
			u, err := url.Parse("https://" + s)
			if err != nil {
				return ""
			}
			s = u.Path
		}
	}
	if q := strings.IndexAny(s, "?#"); q >= 0 {
		s = s[:q]
	}
	s = strings.Trim(s, "/")
	s = strings.TrimSuffix(s, ".git")
	s = strings.Trim(s, "/")
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return ""
	}
	if !isValidRepoSlugPart(parts[0]) || !isValidRepoSlugPart(parts[1]) {
		return ""
	}
	return parts[0] + "/" + parts[1]
}

func isValidRepoSlugPart(part string) bool {
	if part == "" || part == "." || part == ".." || strings.Contains(part, "..") {
		return false
	}
	for _, r := range part {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}
