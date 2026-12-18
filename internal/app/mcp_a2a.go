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
		scopesCSV := fs.String("scopes", "audio_upload,mcp_read,dev_task,agent_query", "comma-separated scopes")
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

	// 1. Official A2A v1.0 Server (github.com/a2aproject/a2a-go/v2):
	//    Agent Card at /.well-known/agent-card.json (+ /.well-known/agent.json alias) and JSON-RPC + SSE at /a2a.
	registerOfficialA2A(mux, wl, st, runner, baseURL, peer, submitDevTask)

	// 2. Scoped Streamable HTTP MCP Endpoint (Deterministic Data & Private Export Tools ONLY).
	//    Autonomous agent delegation (code_development) and reasoning (knowledge_query) live cleanly on /a2a.
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		tokRec, err := st.VerifyUserAPIToken(r.Context(), extractBearer(r), "mcp_read")
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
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
				"serverInfo":      map[string]any{"name": "ghostteam", "version": "0.3.0"},
				"capabilities":    map[string]any{"tools": map[string]any{}},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			isCallerAdmin := false
			if u, ok := wl.LookupUser(tokRec.UserID); ok && u.Tier == config.TierPilotAdmin {
				isCallerAdmin = true
			}
			tools := []map[string]any{
				{
					"name":        "list_my_meetings",
					"description": "List meetings and personal uploads accessible strictly to the authenticated caller.",
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
				},
				{
					"name":        "get_my_meeting_bundle",
					"description": "Fetch full verbatim transcript and metadata for one authorized meeting artifact.",
					"inputSchema": map[string]any{
						"type":       "object",
						"properties": map[string]any{"bot_id": map[string]any{"type": "string", "description": "Meeting artifact bot_id"}},
						"required":   []string{"bot_id"},
					},
				},
				{
					"name":        "list_my_private_notes",
					"description": "List private working-memory notes owned strictly by the caller.",
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
				},
				{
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
			}
			if isCallerAdmin {
				tools = append(tools, map[string]any{
					"name":        "list_pending_approvals",
					"description": "List pending Approval Inbox items (pilot_admin only).",
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
				})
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
			case "list_my_meetings":
				items, lErr := st.ListAccessibleMeetingArtifacts(r.Context(), tokRec.UserID, callerEmails, 20)
				replyTool(items, lErr)
			case "get_my_meeting_bundle":
				art, gErr := st.GetAccessibleMeetingArtifact(r.Context(), strArg("bot_id"), tokRec.UserID, callerEmails)
				replyTool(art, gErr)
			case "list_my_private_notes":
				notes, nErr := st.ListPrivateNotesForUser(r.Context(), tokRec.UserID, false, 20)
				replyTool(notes, nErr)
			case "ack_private_export":
				purge, _ := p.Arguments["purge_raw"].(bool)
				art, aErr := st.AckAndScrubMeetingArtifact(r.Context(), strArg("bot_id"), tokRec.UserID, callerEmails, purge)
				replyTool(art, aErr)
			case "list_pending_approvals":
				u, ok := wl.LookupUser(tokRec.UserID)
				if !ok || u.Tier != config.TierPilotAdmin {
					replyTool(nil, errors.New("forbidden: pilot_admin required"))
					return
				}
				aprs, aErr := st.ListApprovals(r.Context(), "pending", 25)
				replyTool(aprs, aErr)
			default:
				writeJSONRPCError(w, req.ID, -32601, "unknown tool: "+p.Name)
			}
		default:
			writeJSONRPCError(w, req.ID, -32601, "method not found: "+req.Method)
		}
	})
}
