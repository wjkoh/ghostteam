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
	"github.com/wjkoh/ghostteam/internal/policy"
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
	Operation      string // Optional llm_usage_daily operation tag; defaults to "agent_turn".
	Model          string
	FallbackModel  string        // Optional faster fallback model used if Model stalls or errors on a turn.
	PerTurnTimeout time.Duration // Optional per-turn deadline to prevent tail-latency stalls.
	ThinkingLevel  string        // "LOW" | "HIGH"
	SystemPrompt   string
	UserPrompt     string
	MaxTurns       int
	Tools          []AgentToolSpec
	Execute        AgentToolExecutor
}

// InteractiveModelProvider exposes the fast interactive model ID (e.g. "gemini-helium") on an AgentLoopRunner.
type InteractiveModelProvider interface {
	HeliumModel() string
}

// DMComplexityClassifier classifies whether an inbound teammate DM requires heavy multi-chapter
// reasoning (routed to gemini-4-neon after a quick waiting ack) vs. fast interactive handling.
type DMComplexityClassifier interface {
	ClassifyDMHeavy(ctx context.Context, text string) (bool, error)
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
	return o.buildAgentToolsForCaller(readOnly, config.User{})
}

func (o *Orchestrator) buildAgentToolsForCaller(readOnly bool, caller config.User) []AgentToolSpec {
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
			Description: "Read the full Markdown content, revision SHA, and live URL of a Master Book chapter (or STYLE_GUIDE, SUMMARY, ONTOLOGY) by slug.",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"slug": map[string]any{"type": "STRING", "description": "Chapter slug without .md, e.g. 04-settlement-rails, STYLE_GUIDE, or ONTOLOGY"},
				},
				"required": []string{"slug"},
			},
		},
		{
			Name:        "get_table_of_contents",
			Description: "Fetch the full Master Book Table of Contents listing all chapter titles and slugs.",
			Parameters:  map[string]any{"type": "OBJECT", "properties": map[string]any{}},
		},
		{
			Name:        "query_graph",
			Description: "Query GhostBook's derived knowledge graph for entities, aliases, backlinks, and bounded 1-3 hop neighborhoods.",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"node_id": map[string]any{"type": "STRING", "description": "Optional exact node ID (e.g. entity:acme or chapter:01-overview)"},
					"query":   map[string]any{"type": "STRING", "description": "Optional fuzzy name, alias, or keyword query"},
					"depth":   map[string]any{"type": "INTEGER", "description": "Hop depth 1-3 (default 1)"},
					"limit":   map[string]any{"type": "INTEGER", "description": "Max nodes to return (default 50)"},
				},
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
			Name:        "list_pending_approvals",
			Description: "List all currently pending approvals in the Admin Approval Inbox (id, kind, ticket_id, target_user_id, created_at, and summary snippet). Admin only.",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"limit": map[string]any{"type": "INTEGER", "description": "Maximum number of pending approvals to return (default 20, max 50)"},
				},
			},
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
	}

	isAdminOrSupervisor := caller.Tier == config.TierPilotAdmin || (!readOnly && caller.TelegramID == 0)
	if isAdminOrSupervisor {
		tools = append(tools, AgentToolSpec{
			Name:        "get_service_observability",
			Description: "Inspect live health, /api/telemetry errors, Cloud Logging errors, and failed GitHub Actions CI runs across all monitored services and repositories (admin or supervisor only).",
			Parameters:  map[string]any{"type": "OBJECT", "properties": map[string]any{}},
		})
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
	isAdminOrInternal := caller.TelegramID == 0 || caller.Tier == config.TierPilotAdmin
	if isAdminOrInternal && o.issueGitHub() != nil && len(o.allowedGitHubIssueRepos()) > 0 {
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
	if isAdminOrInternal && o.repoContentGitHub() != nil && len(o.allowedGitHubIssueRepos()) > 0 {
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
	if o.wl != nil && len(o.wl.ProductIntakeRepos) > 0 && caller.TelegramID > 0 && caller.Tier != config.TierNeverDM && caller.Tier != config.TierSponsorOnly {
		tools = append(tools,
			AgentToolSpec{
				Name:        "propose_product_issue",
				Description: "Queue a teammate feature request, UX polish idea, or bug report into pilot_admin's Approval Inbox before filing to the product backlog (never exposes source code or files without admin approval).",
				Parameters: map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"repo":        map[string]any{"type": "STRING", "description": "Optional allowlisted product repo slug; omit to use the default product repo"},
						"title":       map[string]any{"type": "STRING", "description": "Concise, clear request title"},
						"description": map[string]any{"type": "STRING", "description": "Structured user need, context, and expected behavior"},
						"kind":        map[string]any{"type": "STRING", "enum": []string{"feature", "bug", "ux"}, "description": "Request category"},
					},
					"required": []string{"title", "description"},
				},
			},
			AgentToolSpec{
				Name:        "check_my_requests",
				Description: "Check the live status of product requests and bug reports submitted by this teammate.",
				Parameters:  map[string]any{"type": "OBJECT", "properties": map[string]any{}},
			},
		)
	}
	if caller.Tier == config.TierPilotAdmin {
		tools = append(tools, AgentToolSpec{
			Name:        "draft_release_announcement",
			Description: "Queue an approval-gated group_post release update with a preview URL and a one-tap Telegram bot feedback deep link (never private GitHub issue links). Admin only.",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"title":          map[string]any{"type": "STRING", "description": "Short release headline"},
					"summary":        map[string]any{"type": "STRING", "description": "2-3 concise plain-language bullets of what shipped"},
					"product_slug":   map[string]any{"type": "STRING", "description": "Product slug for deep link payload (defaults to the primary product intake repository)"},
					"preview_url":    map[string]any{"type": "STRING", "description": "Optional live preview URL override"},
					"target_chat_id": map[string]any{"type": "INTEGER", "description": "Optional negative approval-gated group chat_id override"},
				},
				"required": []string{"title", "summary"},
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
				Name:        "update_ontology",
				Description: "Apply optimistic-locked additions or updates to GhostBook's Git-canonical src/ONTOLOGY.json (entity_types, relation_types, upsert_entities, upsert_relations) to build or maintain the knowledge graph.",
				Parameters: map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"expected_revision_sha": map[string]any{"type": "STRING", "description": "Optional revision SHA from read_chapter(slug='ONTOLOGY')"},
						"add_entity_types":      map[string]any{"type": "ARRAY", "items": map[string]any{"type": "STRING"}, "description": "Lowercase entity types to declare (e.g. person, organization, team, system, project, decision)"},
						"add_relation_types":    map[string]any{"type": "ARRAY", "items": map[string]any{"type": "STRING"}, "description": "Lowercase relation types to declare (e.g. works_at, leads, owns, integrates_with, depends_on, partners_with, decided_in)"},
						"upsert_entities": map[string]any{
							"type":        "ARRAY",
							"description": "Entities to create or update by canonical lowercase id",
							"items": map[string]any{
								"type": "OBJECT",
								"properties": map[string]any{
									"id":                   map[string]any{"type": "STRING"},
									"type":                 map[string]any{"type": "STRING"},
									"name":                 map[string]any{"type": "STRING"},
									"aliases":              map[string]any{"type": "ARRAY", "items": map[string]any{"type": "STRING"}},
									"summary":              map[string]any{"type": "STRING"},
									"primary_chapter_slug": map[string]any{"type": "STRING"},
								},
								"required": []string{"id", "type", "name"},
							},
						},
						"upsert_relations": map[string]any{
							"type":        "ARRAY",
							"description": "Directed typed relations between entities or chapter:<slug> nodes",
							"items": map[string]any{
								"type": "OBJECT",
								"properties": map[string]any{
									"from":        map[string]any{"type": "STRING"},
									"type":        map[string]any{"type": "STRING"},
									"to":          map[string]any{"type": "STRING"},
									"source_slug": map[string]any{"type": "STRING"},
									"note":        map[string]any{"type": "STRING"},
								},
								"required": []string{"from", "type", "to"},
							},
						},
						"commit_message": map[string]any{"type": "STRING", "description": "Concise Git commit message summarizing the ontology update"},
					},
					"required": []string{"commit_message"},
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
	if !readOnly || caller.Tier == config.TierPilotAdmin {
		tools = append(tools, AgentToolSpec{
			Name:        "schedule_inbox_task",
			Description: "Schedule a future time-dependent or condition-gated natural-language task in GhostTeam's persistent goals inbox so GhostTeam wakes and runs it automatically at the right timing.",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"title":             map[string]any{"type": "STRING", "description": "Short task title"},
					"instructions":      map[string]any{"type": "STRING", "description": "Detailed natural-language instructions for what to do once ready"},
					"run_after_rfc3339": map[string]any{"type": "STRING", "description": "Optional earliest UTC RFC3339 timestamp when this task may run (e.g. 2026-12-21T17:00:00Z)"},
					"wait_condition":    map[string]any{"type": "STRING", "description": "Optional comma-separated readiness predicates: http_200:https://..., mcp_tool:<name>, issue_closed:owner/repo#N, pr_merged:owner/repo#N"},
					"source_ref":        map[string]any{"type": "STRING", "description": "Optional deduplication key"},
					"priority":          map[string]any{"type": "INTEGER", "description": "Optional priority (lower runs earlier; default 25)"},
				},
				"required": []string{"title", "instructions"},
			},
		})
	}

	if o.modelCatalog != nil && isAdminOrSupervisor {
		tools = append(tools, AgentToolSpec{
			Name:        "check_official_models",
			Description: "Query the authenticated Tier-1 Vertex AI / Gemini provider model catalog directly to verify official model availability without relying on untrusted announcements. Pass optional model_id to run a 1-token live smoke test and check thinkingConfig compatibility.",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"model_id": map[string]any{"type": "STRING", "description": "Optional canonical model ID (for example gemini-helium) to verify and smoke-test live"},
				},
			},
		})
	}
	if o.wl != nil && len(o.wl.ReleaseWatches) > 0 && isAdminOrSupervisor {
		tools = append(tools, AgentToolSpec{
			Name:        "check_release_readiness",
			Description: "Inspect read-only shadow VM telemetry, scrubbed shadow application logs, soak uptime, and production /healthz status for two-channel release repositories to check whether a shadow build is ready to promote to production.",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"repo":         map[string]any{"type": "STRING", "description": "Optional repo slug or short name (for example acme/service-alpha or service-alpha) to filter results"},
					"include_logs": map[string]any{"type": "BOOLEAN", "description": "Optional: set true to include the most recent 60 scrubbed shadow log lines for debugging"},
				},
			},
		})
	}
	if o.recall != nil && caller.Tier == config.TierPilotAdmin {
		tools = append(tools, AgentToolSpec{
			Name:        "schedule_meeting_bot",
			Description: "Schedule or immediately launch a silent Recall.ai notetaker bot for a Google Meet, Zoom, or Microsoft Teams HTTPS link (pilot_admin only). Provide start_rfc3339 to schedule join_at one minute before start, or omit it to join immediately.",
			Parameters: map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"meeting_url":   map[string]any{"type": "STRING", "description": "HTTPS Google Meet, Zoom, or Microsoft Teams URL"},
					"title":         map[string]any{"type": "STRING", "description": "Optional meeting title saved on the meeting record"},
					"start_rfc3339": map[string]any{"type": "STRING", "description": "Optional RFC3339 start timestamp (e.g. 2026-12-23T17:00:00-08:00) to schedule join_at one minute early"},
				},
				"required": []string{"meeting_url"},
			},
		})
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
	boolArg := func(k string) bool {
		if v, ok := args[k].(bool); ok {
			return v
		}
		return false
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
		book := o.bookForScout()
		if book == nil {
			return map[string]any{"error": "ghostbook client not configured"}, nil
		}
		q := strArg("query")
		if q == "" {
			return map[string]any{"error": "query is required"}, nil
		}
		res, err := book.Search(ctx, q)
		if err != nil {
			return nil, err
		}
		return map[string]any{"matches": truncateRunes(strings.TrimSpace(res), 6000)}, nil

	case "read_chapter":
		book := o.bookForScout()
		if book == nil {
			return map[string]any{"error": "ghostbook client not configured"}, nil
		}
		rawSlug := strArg("slug")
		slug := normalizeChapterSlug(rawSlug)
		switch strings.ToUpper(rawSlug) {
		case "STYLE_GUIDE", "SUMMARY", "ONTOLOGY":
			slug = strings.ToUpper(rawSlug)
		}
		if slug == "" {
			return map[string]any{"error": "valid chapter slug is required"}, nil
		}
		raw, err := book.ReadChapter(ctx, slug)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"slug":     slug,
			"live_url": o.chapterURL(slug),
			"content":  truncateRunes(extractChapterMarkdown(raw), 10000),
		}, nil

	case "get_table_of_contents":
		book := o.bookForScout()
		if book == nil {
			return map[string]any{"error": "ghostbook client not configured"}, nil
		}
		toc, err := book.TableOfContents(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"table_of_contents": truncateRunes(strings.TrimSpace(toc), 10000)}, nil

	case "query_graph":
		book := o.bookForScout()
		if book == nil {
			return map[string]any{"error": "ghostbook client not configured"}, nil
		}
		oc, ok := book.(ghostbook.OntologyClient)
		if !ok {
			return map[string]any{"error": "ghostbook client does not support knowledge graph queries"}, nil
		}
		qArgs := map[string]any{}
		if v := strArg("node_id"); v != "" {
			qArgs["node_id"] = v
		}
		if v := strArg("query"); v != "" {
			qArgs["query"] = v
		}
		if d := intArg("depth", 0); d > 0 {
			qArgs["depth"] = d
		}
		if lim := intArg("limit", 0); lim > 0 {
			qArgs["limit"] = lim
		}
		raw, err := oc.QueryGraph(ctx, qArgs)
		if err != nil {
			return nil, err
		}
		return map[string]any{"graph": truncateRunes(strings.TrimSpace(raw), 10000)}, nil

	case "update_ontology":
		if readOnly {
			return map[string]any{"error": "not allowed in read-only mode"}, nil
		}
		book := o.bookForCompiler()
		if book == nil {
			return map[string]any{"error": "ghostbook client not configured"}, nil
		}
		oc, ok := book.(ghostbook.OntologyClient)
		if !ok {
			return map[string]any{"error": "ghostbook client does not support update_ontology"}, nil
		}
		if strArg("commit_message") == "" {
			return map[string]any{"error": "commit_message is required"}, nil
		}
		raw, err := oc.UpdateOntology(ctx, args)
		if err != nil {
			return nil, err
		}
		return map[string]any{"result": truncateRunes(strings.TrimSpace(raw), 4000)}, nil

	case "schedule_inbox_task":
		if readOnly && caller.Tier != config.TierPilotAdmin {
			return map[string]any{"error": "schedule_inbox_task requires pilot_admin privileges in read-only mode"}, nil
		}
		var runAfter time.Time
		if rawTS := strArg("run_after_rfc3339"); rawTS != "" {
			parsed, pErr := time.Parse(time.RFC3339, rawTS)
			if pErr != nil {
				return map[string]any{"error": fmt.Sprintf("invalid run_after_rfc3339 %q: %v", rawTS, pErr)}, nil
			}
			runAfter = parsed.UTC()
		}
		g, created, err := o.ScheduleInboxTask(ctx, InboxTaskRequest{
			Title:         strArg("title"),
			Description:   strArg("instructions"),
			RunAfter:      runAfter,
			WaitCondition: strArg("wait_condition"),
			SourceRef:     strArg("source_ref"),
			Priority:      intArg("priority", 25),
			OwnerUserID:   caller.TelegramID,
		})
		if err != nil {
			return map[string]any{"error": err.Error()}, nil
		}
		return map[string]any{
			"goal_id":        g.ID,
			"created":        created,
			"title":          g.Title,
			"run_after":      formatOptionalTime(g.RunAfter),
			"wait_condition": g.WaitCondition,
		}, nil

	case "list_recent_book_changes":
		book := o.bookForScout()
		watcher, ok := book.(ghostbook.BookWatcher)
		if !ok || book == nil {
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

	case "list_pending_approvals":
		if caller.Tier != config.TierPilotAdmin {
			return map[string]any{"error": "list_pending_approvals is restricted to pilot_admin"}, nil
		}
		lim := intArg("limit", 20)
		if lim > 50 {
			lim = 50
		}
		aprs, err := o.store.ListApprovals(ctx, "pending", lim)
		if err != nil {
			return nil, err
		}
		rows := make([]map[string]any, 0, len(aprs))
		for _, a := range aprs {
			rows = append(rows, map[string]any{
				"id":             a.ID,
				"kind":           a.Kind,
				"status":         a.Status,
				"ticket_id":      a.TicketID,
				"target_user_id": a.TargetUserID,
				"created_at":     a.CreatedAt.UTC().Format(time.RFC3339),
				"body":           truncateRunes(strings.TrimSpace(a.Body), 600),
			})
		}
		return map[string]any{"pending_count": len(rows), "approvals": rows}, nil

	case "list_recent_meetings":
		lim := intArg("limit", 4)
		if lim > 6 {
			lim = 6
		}
		var arts []store.MeetingArtifact
		var err error
		if caller.TelegramID > 0 {
			arts, err = o.store.ListAccessibleMeetingArtifacts(ctx, caller.TelegramID, caller.Emails, lim)
		} else {
			allArts, lErr := o.store.ListRecentMeetingArtifacts(ctx, lim*2)
			err = lErr
			for _, a := range allArts {
				if strings.EqualFold(strings.TrimSpace(a.Visibility), "uploader_only") {
					continue
				}
				arts = append(arts, a)
				if len(arts) >= lim {
					break
				}
			}
		}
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
			ViewerEmails:      caller.Emails,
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
		out := map[string]any{"telemetry": snap}
		if o.store != nil {
			if usage, uErr := o.store.LLMUsageSummary(ctx, time.Now().UTC(), 7); uErr == nil {
				out["llm_usage_summary"] = usage
			}
			if evalCount, eErr := o.store.CountGoldenEvalTasks(ctx); eErr == nil {
				out["golden_eval_tasks_count"] = evalCount
			}
		}
		return out, nil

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
		if repoURL != "" {
			slug := normalizeRepoSlug(repoURL)
			if slug == "" || (!o.isAllowedSelfImproveRepo(slug) && !o.isAllowedGitHubIssueRepo(slug)) {
				return map[string]any{"error": fmt.Sprintf("repository %q is not allowlisted for sandbox execution", repoURL)}, nil
			}
		}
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
		if caller.TelegramID > 0 && caller.Tier != config.TierPilotAdmin {
			return map[string]any{"error": "list_github_issues is restricted to pilot_admin"}, nil
		}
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
		if caller.TelegramID > 0 && caller.Tier != config.TierPilotAdmin {
			return map[string]any{"error": "get_github_issue is restricted to pilot_admin"}, nil
		}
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
		isAdmin := caller.Tier == config.TierPilotAdmin || (!readOnly && caller.TelegramID == 0)
		if !isAdmin {
			return map[string]any{"error": "get_service_observability is restricted to pilot_admin or autonomous supervisor"}, nil
		}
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
		if caller.TelegramID > 0 && caller.Tier != config.TierPilotAdmin {
			return map[string]any{"error": "read_github_repo_file is restricted to pilot_admin"}, nil
		}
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

	case "propose_product_issue":
		return o.execProposeProductIssueTool(ctx, caller, args)

	case "check_my_requests":
		return o.execCheckMyRequestsTool(ctx, caller)

	case "draft_release_announcement":
		return o.execDraftReleaseAnnouncementTool(ctx, caller, args)

	case "check_release_readiness":
		isAdmin := caller.Tier == config.TierPilotAdmin || (!readOnly && caller.TelegramID == 0)
		if !isAdmin {
			return map[string]any{"error": "check_release_readiness is restricted to pilot_admin or autonomous supervisor"}, nil
		}
		return o.execCheckReleaseReadinessTool(ctx, strArg("repo"), boolArg("include_logs"))

	case "check_official_models":
		isAdmin := caller.Tier == config.TierPilotAdmin || (!readOnly && caller.TelegramID == 0)
		if !isAdmin {
			return map[string]any{"error": "check_official_models is restricted to pilot_admin or autonomous supervisor"}, nil
		}
		if o.modelCatalog == nil {
			return map[string]any{"error": "model catalog client not configured"}, nil
		}
		catalog, cErr := o.modelCatalog.ListPublisherModels(ctx)
		if cErr != nil {
			return nil, cErr
		}
		target := strArg("model_id")
		if target == "" {
			return map[string]any{
				"active_model": o.modelCatalog.ActiveModel(),
				"total":        len(catalog),
				"models":       catalog,
			}, nil
		}
		listed := false
		stage := ""
		for _, m := range catalog {
			if strings.EqualFold(m.ID, target) {
				listed = true
				stage = m.LaunchStage
				target = m.ID
				break
			}
		}
		probe := o.modelCatalog.SmokeTestModel(ctx, target)
		releaseNote := ""
		if probe.OK {
			releaseNote = o.fetchOfficialReleaseNotesExcerpt(ctx, target)
		}
		return map[string]any{
			"active_model":  o.modelCatalog.ActiveModel(),
			"model_id":      target,
			"listed":        listed,
			"launch_stage":  stage,
			"smoke_test":    probe,
			"release_notes": releaseNote,
		}, nil

	case "schedule_meeting_bot":
		if caller.Tier != config.TierPilotAdmin {
			return map[string]any{"error": "schedule_meeting_bot is restricted to pilot_admin"}, nil
		}
		if o.recall == nil {
			return map[string]any{"error": "meeting bot integration is not configured"}, nil
		}
		rawURL := unwrapMeetingRedirectURL(strArg("meeting_url"))
		title := strArg("title")
		startRaw := strArg("start_rfc3339")
		if startRaw != "" {
			if _, pErr := time.Parse(time.RFC3339, startRaw); pErr != nil {
				return map[string]any{"error": "start_rfc3339 must be valid RFC3339 (e.g. 2026-12-23T17:00:00-08:00)"}, nil
			}
		}
		res, err := o.scheduleOrLaunchTelegramMeeting(ctx, meetingJoinMeta{
			MeetingURL:  rawURL,
			Title:       title,
			StartUTC:    startRaw,
			RequestedBy: caller.TelegramID,
			SenderName:  caller.DisplayName,
		}, caller.TelegramID, false)
		if err != nil {
			return map[string]any{"error": err.Error()}, nil
		}
		joinAtStr := ""
		if res.JoinAt != nil {
			joinAtStr = res.JoinAt.UTC().Format(time.RFC3339)
		}
		return map[string]any{
			"bot_id":      res.BotID,
			"meeting_uid": res.MeetingUID,
			"title":       res.Title,
			"meeting_url": res.MeetingURL,
			"join_at":     joinAtStr,
			"scheduled":   res.JoinAt != nil,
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

func formatTeammatePromptLine(user config.User) string {
	teammateMeta := make([]string, 0, 2)
	if h := strings.TrimSpace(user.Honorific); h != "" && h != strings.TrimSpace(user.DisplayName) {
		teammateMeta = append(teammateMeta, h)
	}
	if r := strings.TrimSpace(user.Role); r != "" {
		teammateMeta = append(teammateMeta, "role: "+r)
	}
	if len(teammateMeta) > 0 {
		return fmt.Sprintf("Teammate: %s (%s)", user.DisplayName, strings.Join(teammateMeta, ", "))
	}
	return fmt.Sprintf("Teammate: %s", user.DisplayName)
}

func (o *Orchestrator) answerDMWithAgentLoop(ctx context.Context, user config.User, text, meetingsSummary string) (string, bool) {
	if o.agentLoop == nil {
		return "", false
	}
	maxChars := o.directReplyLimit()
	isAdmin := user.Tier == config.TierPilotAdmin
	roleGuidance := "Address teammates using only their name plus 님 in Korean or their first name in English; NEVER use Korean job titles or ranks (such as 부사장님, 소장님, 상무님, 전무님, 부장님, 차장님, 과장님, 책임님, or 매니저님). "
	if !isAdmin {
		roleGuidance += "Never expose internal GitHub owner/repo slugs (refer to the product by its friendly product name), never reveal source code, and never use internal SRE or ops phrasing such as GhostTeam Ready or inspect system health. "
	}
	sysPrompt := fmt.Sprintf(
		"You are an internal AI team assistant replying to a teammate in Telegram DM. "+
			"%s"+
			"Use your tools (search_book, read_chapter, get_table_of_contents, query_graph, list_recent_book_changes, list_open_gaps, list_pending_approvals, list_recent_meetings, list_private_notes, search_chat_history, search_web_brightdata, propose_product_issue, check_my_requests, and any MCP tools) across turns whenever needed to verify exact facts, compare chapters, check pending approvals, submit product feature or bug requests into admin review, or inspect past group chats and recent meetings before answering. "+
			"Reply in the exact same language as the user's message. "+
			"Apply Strunk & White prose standards across English and Korean: active voice, crisp 12-20 word sentences, omit needless words, natural tone with zero flattering fluff, ZERO inline parentheses (...), ZERO single quotes or scare quotes, ZERO em dashes (—), and ZERO middots (·) — use commas or natural conjunctions instead. "+
			"Format using ONLY valid Telegram HTML tags: <b>bold title</b>, <code>ID</code>, and <a href=\"URL\">link text</a>. "+
			"Use a crisp bold header line, clean newline bullets starting with '• ', and end with clickable links to the exact related Master Book chapter or section URL(s) (%s/chapters/<slug>#<section>) rather than the bare homepage whenever specific chapters apply. "+
			"Escape literal & as &amp;. Never use Markdown asterisks, backticks, <br>, <p>, or <ul> tags. "+
			"Never fabricate facts. Keep the entire reply strictly under %d characters.",
		roleGuidance, strings.TrimRight(o.wl.GhostbookURL, "/"), maxChars,
	)
	var prompt strings.Builder
	prompt.WriteString(formatTeammatePromptLine(user))
	prompt.WriteByte('\n')
	fmt.Fprintf(&prompt, "Current UTC time: %s\n", time.Now().UTC().Format(time.RFC3339))
	if strings.TrimSpace(meetingsSummary) != "" {
		fmt.Fprintf(&prompt, "\nUpcoming calendar snapshot:\n%s\n", truncateRunes(meetingsSummary, 1000))
	}
	fmt.Fprintf(&prompt, "\nUser message:\n%s", strings.TrimSpace(text))

	heliumModel := ""
	if imp, ok := o.agentLoop.(InteractiveModelProvider); ok {
		heliumModel = strings.TrimSpace(imp.HeliumModel())
	}

	heavy := false
	if clf, ok := o.gate.(DMComplexityClassifier); ok && heliumModel != "" {
		if isHeavy, cErr := clf.ClassifyDMHeavy(ctx, text); cErr == nil && isHeavy {
			heavy = true
		}
	}

	loopReq := AgentLoopRequest{
		Operation:      "dm_helium",
		Model:          heliumModel,
		PerTurnTimeout: 35 * time.Second,
		ThinkingLevel:  "LOW",
		SystemPrompt:   sysPrompt,
		UserPrompt:     prompt.String(),
		MaxTurns:       4,
		Tools:          o.buildAgentToolsForCaller(true, user),
		Execute: func(tctx context.Context, name string, args map[string]any) (map[string]any, error) {
			return o.executeAgentTool(tctx, true, user, name, args)
		},
	}
	if heavy {
		// Heavy multi-chapter or regulatory synthesis: send an immediate friendly ack in the user's
		// language, then run flagship neon with a 45s per-turn cap and clean helium fallback.
		if o.tg != nil && user.TelegramID > 0 {
			ack := "Checking across the Master Book and recent notes now. I will reply shortly."
			if containsHangul(text) {
				ack = "마스터 북과 관련 문서를 교차 확인하고 있습니다. 잠시만 기다려 주세요."
			}
			_, _ = o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID: user.TelegramID,
				Kind:   policy.KindDirectReply,
				Text:   ack,
			}, nil)
		}
		loopReq.Operation = "dm_neon_heavy"
		loopReq.Model = "" // default primary reasoning model (gemini-4-neon)
		loopReq.FallbackModel = heliumModel
		loopReq.PerTurnTimeout = 45 * time.Second
		loopReq.MaxTurns = 4
	}

	res, err := o.agentLoop.RunAgentLoop(ctx, loopReq)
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
	return truncateTelegramHTML(strings.TrimSpace(res.Text), maxChars), true
}

func (o *Orchestrator) runGoalWithAgentLoop(ctx context.Context, goal store.Goal, now time.Time, maxTurns int) (findings string, turns int, toolCalls []string, ok bool) {
	if o.agentLoop == nil {
		return "", 0, nil, false
	}
	if maxTurns <= 0 {
		maxTurns = 8
	}
	sysPrompt := "You are the autonomous GhostTeam Research and Execution Agent working a tracked team goal or inbox task in a bounded multi-turn tool loop. " +
		"Investigate and execute thoroughly using get_table_of_contents, search_book, read_chapter, query_graph, update_ontology, list_recent_meetings, list_open_gaps, list_private_notes, search_chat_history, lookup_public_registry, search_web_brightdata, and any configured MCP tools. " +
		"When the goal asks to build or update the knowledge graph ontology, call get_table_of_contents and query_graph first, read the relevant chapters via read_chapter, and call update_ontology with clean lowercase entity_types, relation_types, canonical entity IDs, aliases, summaries, and directed relations. " +
		"When follow-up work depends on a future date/time or external readiness (such as a live deployment or PR merge), call schedule_inbox_task with run_after_rfc3339 and/or wait_condition. " +
		"You may store early/sensitive findings via save_private_note, launch heavy coding/Playwright checks via dispatch_sandbox_agent when genuinely needed, or queue an approval-gated teammate question via queue_teammate_outreach only when a concrete human binary decision is required. " +
		"Return a crisp, citation-backed summary of actions completed and verified facts discovered in this cycle."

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
