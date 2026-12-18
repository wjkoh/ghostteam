package app

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/store"
)

// RunTokenCLI provisions or revokes SHA-256 hashed per-user API tokens directly in SQLite.
func RunTokenCLI(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: ghostteam token <mint|revoke> [flags]")
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	fs := flag.NewFlagSet("token-"+sub, flag.ContinueOnError)
	dbPath := fs.String("db", "./ghostteam.db", "path to SQLite database")
	switch sub {
	case "mint":
		userID := fs.Int64("user-id", 0, "owner Telegram user ID")
		label := fs.String("label", "", "device or client label")
		scopesCSV := fs.String("scopes", "audio_upload,mcp_read,dev_task", "comma-separated scopes")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *userID <= 0 {
			return errors.New("--user-id is required and must be > 0")
		}
		st, err := store.Open(*dbPath)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		raw, rec, err := st.MintUserAPIToken(context.Background(), *userID, *label, strings.Split(*scopesCSV, ","))
		if err != nil {
			return err
		}
		fmt.Printf("TOKEN=%s\nHASH_PREFIX=%s\nUSER_ID=%d\nSCOPES=%s\n", raw, rec.TokenHash[:12], rec.UserID, strings.Join(rec.Scopes, ","))
		return nil
	case "revoke":
		hashPrefix := fs.String("hash", "", "at least 8 hex chars of token SHA-256 hash")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		st, err := store.Open(*dbPath)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		n, err := st.RevokeUserAPIToken(context.Background(), *hashPrefix)
		if err != nil {
			return err
		}
		fmt.Printf("REVOKED=%d\n", n)
		return nil
	default:
		return fmt.Errorf("unknown token subcommand %q (want mint or revoke)", sub)
	}
}

type jsonRPCReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type jsonRPCResp struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Result  any    `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func writeJSONRPCResult(w http.ResponseWriter, id any, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(jsonRPCResp{JSONRPC: "2.0", ID: id, Result: result})
}

func writeJSONRPCError(w http.ResponseWriter, id any, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(jsonRPCResp{
		JSONRPC: "2.0",
		ID:      id,
		Error: &struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}{Code: code, Message: msg},
	})
}

func extractBearer(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	return ""
}

type mcpAgentPeer interface {
	SubmitDevTask(ctx context.Context, ownerUserID int64, repo, objective string) (store.DevTask, error)
	AnswerExternalAgentQuery(ctx context.Context, callerUserID int64, question string) (string, error)
}

func registerMCPAndA2A(mux *http.ServeMux, wl *config.Whitelist, st *store.Store, runner cloudrun.JobRunner, publicBaseURL string, peers ...mcpAgentPeer) {
	var peer mcpAgentPeer
	if len(peers) > 0 {
		peer = peers[0]
	}
	baseURL := strings.TrimRight(strings.TrimSpace(publicBaseURL), "/")

	isAllowedRepo := func(repo string) bool {
		clean := strings.TrimSpace(repo)
		for _, allowed := range wl.SelfImproveRepos {
			if strings.EqualFold(strings.TrimSpace(allowed), clean) {
				return true
			}
		}
		return false
	}

	lookupCallerEmails := func(userID int64) []string {
		if u, ok := wl.LookupUser(userID); ok {
			return append([]string(nil), u.Emails...)
		}
		return nil
	}

	submitDevTask := func(ctx context.Context, ownerID int64, repo, objective string) (store.DevTask, error) {
		if peer != nil {
			return peer.SubmitDevTask(ctx, ownerID, repo, objective)
		}
		if paused, _ := st.IsPaused(ctx); paused {
			return store.DevTask{}, errors.New("system is paused; dev task submission blocked fail-closed")
		}
		repo = strings.TrimSpace(repo)
		objective = strings.TrimSpace(objective)
		if repo == "" || objective == "" {
			return store.DevTask{}, errors.New("repo and objective are required")
		}
		if !isAllowedRepo(repo) {
			return store.DevTask{}, fmt.Errorf("repository %q is not in self_improve_repos allowlist", repo)
		}
		task, err := st.CreateDevTask(ctx, store.DevTask{
			OwnerUserID: ownerID,
			Repo:        repo,
			Objective:   objective,
			Status:      "submitted",
		})
		if err != nil {
			return store.DevTask{}, err
		}
		if runner != nil {
			payload, _ := json.Marshal(map[string]any{
				"repo":      repo,
				"objective": objective,
				"task_id":   task.ID,
				"mode":      "external_dev_task",
				"max_turns": 20,
			})
			exec, dErr := runner.DispatchJob(ctx, cloudrun.JobRequest{
				TaskID:      task.ID,
				Kind:        "agent_task",
				PayloadJSON: string(payload),
			})
			if dErr != nil {
				task, _ = st.UpdateDevTask(ctx, store.DevTask{ID: task.ID, Status: "failed", Summary: dErr.Error()})
				return task, dErr
			}
			task, _ = st.UpdateDevTask(ctx, store.DevTask{ID: task.ID, Status: "working", ExecutionName: exec.Name})
		}
		return task, nil
	}

	// 1. Public A2A Discovery Agent Card (zero PII or internal credentials).
	mux.HandleFunc("/.well-known/agent.json", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		endpoint := "/a2a"
		if baseURL != "" {
			endpoint = baseURL + "/a2a"
		}
		card := map[string]any{
			"name":        "GhostTeam Autonomous Agent",
			"description": "Async autonomous software engineering and knowledge compilation agent with fail-closed policy guardrails and blind multi-persona reviews.",
			"url":         endpoint,
			"version":     "0.2.0",
			"capabilities": map[string]any{
				"streaming":              false,
				"pushNotifications":      false,
				"stateTransitionHistory": true,
			},
			"authentication": map[string]any{
				"schemes": []string{"Bearer"},
			},
			"skills": []map[string]any{
				{
					"id":          "code_development",
					"name":        "Autonomous Pull Request Development",
					"description": "Accepts scoped coding objectives for allowlisted repositories, runs isolated sandbox verification, opens Ready-for-Review PRs, and enforces blind 3-persona diff reviews.",
				},
				{
					"id":          "knowledge_query",
					"name":        "Grounded Knowledge & Memory Query",
					"description": "Answers scoped questions grounded in Master Book chapters, past team discussions, and caller-accessible working notes.",
				},
				{
					"id":          "knowledge_export",
					"name":        "Scoped Private Meeting and Note Export",
					"description": "Exports owner-scoped meeting transcripts and private working-memory notes via /mcp.",
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(card)
	})

	// 2. Thin A2A JSON-RPC 2.0 Facade (tasks/send, tasks/get, tasks/cancel).
	mux.HandleFunc("/a2a", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		tokRec, err := st.VerifyUserAPIToken(r.Context(), extractBearer(r), "dev_task")
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req jsonRPCReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
			writeJSONRPCError(w, nil, -32700, "invalid JSON-RPC payload")
			return
		}
		toA2ATask := func(t store.DevTask) map[string]any {
			var artifacts []map[string]any
			if t.PRURL != "" {
				artifacts = append(artifacts, map[string]any{"name": "pull_request", "parts": []map[string]any{{"type": "text", "text": t.PRURL}}})
			}
			if t.Summary != "" {
				artifacts = append(artifacts, map[string]any{"name": "summary", "parts": []map[string]any{{"type": "text", "text": t.Summary}}})
			}
			return map[string]any{
				"id": t.ID,
				"status": map[string]any{
					"state":     t.Status,
					"timestamp": t.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
				},
				"metadata":  map[string]any{"repo": t.Repo, "question": t.Question},
				"artifacts": artifacts,
			}
		}

		switch req.Method {
		case "tasks/send":
			var p struct {
				Repo      string `json:"repo"`
				Skill     string `json:"skill"`
				Objective string `json:"objective"`
				Message   struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"message"`
				Metadata map[string]string `json:"metadata"`
			}
			_ = json.Unmarshal(req.Params, &p)
			repo := strings.TrimSpace(p.Repo)
			skill := strings.ToLower(strings.TrimSpace(p.Skill))
			if p.Metadata != nil {
				if repo == "" {
					repo = strings.TrimSpace(p.Metadata["repo"])
				}
				if skill == "" {
					skill = strings.ToLower(strings.TrimSpace(p.Metadata["skill"]))
				}
			}
			obj := strings.TrimSpace(p.Objective)
			if obj == "" {
				var texts []string
				for _, part := range p.Message.Parts {
					if t := strings.TrimSpace(part.Text); t != "" {
						texts = append(texts, t)
					}
				}
				obj = strings.Join(texts, "\n")
			}
			if (skill == "knowledge_query" || (repo == "" && skill == "")) && peer != nil && obj != "" {
				ans, qErr := peer.AnswerExternalAgentQuery(r.Context(), tokRec.UserID, obj)
				if qErr != nil {
					writeJSONRPCError(w, req.ID, -32000, qErr.Error())
					return
				}
				writeJSONRPCResult(w, req.ID, map[string]any{
					"id": "qry_" + strings.ReplaceAll(strings.TrimSpace(fmt.Sprintf("%v", req.ID)), " ", ""),
					"status": map[string]any{
						"state": "completed",
					},
					"artifacts": []map[string]any{
						{"name": "answer", "parts": []map[string]any{{"type": "text", "text": ans}}},
					},
				})
				return
			}
			task, sErr := submitDevTask(r.Context(), tokRec.UserID, repo, obj)
			if sErr != nil {
				writeJSONRPCError(w, req.ID, -32000, sErr.Error())
				return
			}
			writeJSONRPCResult(w, req.ID, toA2ATask(task))
		case "tasks/get":
			var p struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(req.Params, &p)
			task, gErr := st.GetDevTask(r.Context(), p.ID)
			if gErr != nil || task.OwnerUserID != tokRec.UserID {
				writeJSONRPCError(w, req.ID, -32004, "task not found")
				return
			}
			writeJSONRPCResult(w, req.ID, toA2ATask(task))
		case "tasks/cancel":
			var p struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(req.Params, &p)
			task, gErr := st.GetDevTask(r.Context(), p.ID)
			if gErr != nil || task.OwnerUserID != tokRec.UserID {
				writeJSONRPCError(w, req.ID, -32004, "task not found")
				return
			}
			updated, uErr := st.UpdateDevTask(r.Context(), store.DevTask{ID: task.ID, Status: "canceled"})
			if uErr != nil {
				writeJSONRPCError(w, req.ID, -32000, uErr.Error())
				return
			}
			writeJSONRPCResult(w, req.ID, toA2ATask(updated))
		default:
			writeJSONRPCError(w, req.ID, -32601, "method not found: "+req.Method)
		}
	})

	// 3. Scoped Streamable HTTP MCP Endpoint (Personal/Team Export + Async Dev Task Delegation).
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		tokRec, err := st.VerifyUserAPIToken(r.Context(), extractBearer(r), "")
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		hasScope := func(need string) bool {
			for _, s := range tokRec.Scopes {
				if s == need || s == "*" {
					return true
				}
			}
			return false
		}
		var req jsonRPCReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
			writeJSONRPCError(w, nil, -32700, "invalid JSON-RPC payload")
			return
		}

		switch req.Method {
		case "initialize":
			writeJSONRPCResult(w, req.ID, map[string]any{
				"protocolVersion": "2025-03-26",
				"serverInfo":      map[string]any{"name": "ghostteam", "version": "0.2.0"},
				"capabilities":    map[string]any{"tools": map[string]any{}},
			})
		case "tools/list":
			isCallerAdmin := false
			if u, ok := wl.LookupUser(tokRec.UserID); ok && u.Tier == config.TierPilotAdmin {
				isCallerAdmin = true
			}
			tools := []map[string]any{}
			if hasScope("mcp_read") {
				tools = append(tools,
					map[string]any{
						"name":        "ask_ghostteam",
						"description": "Ask GhostTeam a grounded question across Master Book chapters, past team chats, and caller-accessible working notes.",
						"inputSchema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"question": map[string]any{"type": "string", "description": "Question to ask GhostTeam"}},
							"required":   []string{"question"},
						},
					},
					map[string]any{
						"name":        "list_my_meetings",
						"description": "List meetings and personal uploads accessible strictly to the authenticated caller.",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
					map[string]any{
						"name":        "get_my_meeting_bundle",
						"description": "Fetch full verbatim transcript and metadata for one authorized meeting artifact.",
						"inputSchema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"bot_id": map[string]any{"type": "string", "description": "Meeting artifact bot_id"}},
							"required":   []string{"bot_id"},
						},
					},
					map[string]any{
						"name":        "list_my_private_notes",
						"description": "List private working-memory notes owned strictly by the caller.",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
					map[string]any{
						"name":        "ack_private_export",
						"description": "Acknowledge local export and optionally scrub server-side raw transcript for caller-owned artifacts.",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"bot_id":    map[string]any{"type": "string", "description": "Meeting artifact bot_id"},
								"purge_raw": map[string]any{"type": "boolean", "description": "If true, scrub raw transcript and audio path after export"},
							},
							"required": []string{"bot_id"},
						},
					},
				)
				if isCallerAdmin {
					tools = append(tools, map[string]any{
						"name":        "list_pending_approvals",
						"description": "List pending Approval Inbox items (pilot_admin only).",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					})
				}
			}
			if hasScope("dev_task") {
				tools = append(tools,
					map[string]any{
						"name":        "submit_dev_task",
						"description": "Submit an async autonomous PR coding task for an allowlisted repository.",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"repo":      map[string]any{"type": "string", "description": "Allowlisted repository slug (owner/repo)"},
								"objective": map[string]any{"type": "string", "description": "Clear engineering objective and acceptance criteria"},
							},
							"required": []string{"repo", "objective"},
						},
					},
					map[string]any{
						"name":        "get_dev_task_status",
						"description": "Fetch status and PR artifacts for one caller-owned dev task.",
						"inputSchema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"task_id": map[string]any{"type": "string", "description": "Dev task ID"}},
							"required":   []string{"task_id"},
						},
					},
					map[string]any{
						"name":        "reply_dev_task",
						"description": "Reply to an input-required dev task.",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"task_id": map[string]any{"type": "string", "description": "Dev task ID"},
								"answer":  map[string]any{"type": "string", "description": "Clarification answer"},
							},
							"required": []string{"task_id", "answer"},
						},
					},
					map[string]any{
						"name":        "cancel_dev_task",
						"description": "Cancel a caller-owned dev task.",
						"inputSchema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"task_id": map[string]any{"type": "string", "description": "Dev task ID"}},
							"required":   []string{"task_id"},
						},
					},
					map[string]any{
						"name":        "list_dev_tasks",
						"description": "List recent dev tasks owned by the caller.",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
				)
			}
			writeJSONRPCResult(w, req.ID, map[string]any{"tools": tools})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				writeJSONRPCError(w, req.ID, -32602, "invalid tools/call params")
				return
			}
			replyTool := func(obj any, toolErr error) {
				if toolErr != nil {
					writeJSONRPCResult(w, req.ID, map[string]any{
						"isError": true,
						"content": []map[string]any{{"type": "text", "text": toolErr.Error()}},
					})
					return
				}
				raw, _ := json.Marshal(obj)
				writeJSONRPCResult(w, req.ID, map[string]any{
					"content": []map[string]any{{"type": "text", "text": string(raw)}},
				})
			}
			strArg := func(k string) string {
				if p.Arguments == nil {
					return ""
				}
				if s, ok := p.Arguments[k].(string); ok {
					return strings.TrimSpace(s)
				}
				return ""
			}
			callerEmails := lookupCallerEmails(tokRec.UserID)
			switch p.Name {
			case "ask_ghostteam":
				if !hasScope("mcp_read") {
					replyTool(nil, errors.New("forbidden: missing mcp_read scope"))
					return
				}
				if peer == nil {
					replyTool(nil, errors.New("knowledge query engine unavailable"))
					return
				}
				ans, qErr := peer.AnswerExternalAgentQuery(r.Context(), tokRec.UserID, strArg("question"))
				replyTool(map[string]any{"answer": ans}, qErr)
			case "list_pending_approvals":
				if !hasScope("mcp_read") {
					replyTool(nil, errors.New("forbidden: missing mcp_read scope"))
					return
				}
				u, ok := wl.LookupUser(tokRec.UserID)
				if !ok || u.Tier != config.TierPilotAdmin {
					replyTool(nil, errors.New("forbidden: pilot_admin required"))
					return
				}
				aprs, aErr := st.ListApprovals(r.Context(), "pending", 25)
				replyTool(aprs, aErr)
			case "list_my_meetings":
				if !hasScope("mcp_read") {
					replyTool(nil, errors.New("forbidden: missing mcp_read scope"))
					return
				}
				items, lErr := st.ListAccessibleMeetingArtifacts(r.Context(), tokRec.UserID, callerEmails, 20)
				replyTool(items, lErr)
			case "get_my_meeting_bundle":
				if !hasScope("mcp_read") {
					replyTool(nil, errors.New("forbidden: missing mcp_read scope"))
					return
				}
				art, gErr := st.GetAccessibleMeetingArtifact(r.Context(), strArg("bot_id"), tokRec.UserID, callerEmails)
				replyTool(art, gErr)
			case "list_my_private_notes":
				if !hasScope("mcp_read") {
					replyTool(nil, errors.New("forbidden: missing mcp_read scope"))
					return
				}
				notes, nErr := st.ListPrivateNotesForUser(r.Context(), tokRec.UserID, false, 20)
				replyTool(notes, nErr)
			case "ack_private_export":
				if !hasScope("mcp_read") {
					replyTool(nil, errors.New("forbidden: missing mcp_read scope"))
					return
				}
				purge, _ := p.Arguments["purge_raw"].(bool)
				art, aErr := st.AckAndScrubMeetingArtifact(r.Context(), strArg("bot_id"), tokRec.UserID, callerEmails, purge)
				replyTool(art, aErr)
			case "submit_dev_task":
				if !hasScope("dev_task") {
					replyTool(nil, errors.New("forbidden: missing dev_task scope"))
					return
				}
				task, sErr := submitDevTask(r.Context(), tokRec.UserID, strArg("repo"), strArg("objective"))
				replyTool(task, sErr)
			case "get_dev_task_status":
				if !hasScope("dev_task") {
					replyTool(nil, errors.New("forbidden: missing dev_task scope"))
					return
				}
				task, gErr := st.GetDevTask(r.Context(), strArg("task_id"))
				if gErr != nil || task.OwnerUserID != tokRec.UserID {
					replyTool(nil, errors.New("task not found"))
					return
				}
				replyTool(task, nil)
			case "reply_dev_task":
				if !hasScope("dev_task") {
					replyTool(nil, errors.New("forbidden: missing dev_task scope"))
					return
				}
				task, gErr := st.GetDevTask(r.Context(), strArg("task_id"))
				if gErr != nil || task.OwnerUserID != tokRec.UserID {
					replyTool(nil, errors.New("task not found"))
					return
				}
				updated, uErr := st.UpdateDevTask(r.Context(), store.DevTask{ID: task.ID, Status: "working", Answer: strArg("answer")})
				replyTool(updated, uErr)
			case "cancel_dev_task":
				if !hasScope("dev_task") {
					replyTool(nil, errors.New("forbidden: missing dev_task scope"))
					return
				}
				task, gErr := st.GetDevTask(r.Context(), strArg("task_id"))
				if gErr != nil || task.OwnerUserID != tokRec.UserID {
					replyTool(nil, errors.New("task not found"))
					return
				}
				updated, uErr := st.UpdateDevTask(r.Context(), store.DevTask{ID: task.ID, Status: "canceled"})
				replyTool(updated, uErr)
			case "list_dev_tasks":
				if !hasScope("dev_task") {
					replyTool(nil, errors.New("forbidden: missing dev_task scope"))
					return
				}
				tasks, lErr := st.ListDevTasks(r.Context(), tokRec.UserID, 20)
				replyTool(tasks, lErr)
			default:
				writeJSONRPCError(w, req.ID, -32601, "unknown tool: "+p.Name)
			}
		default:
			writeJSONRPCError(w, req.ID, -32601, "method not found: "+req.Method)
		}
	})
}
