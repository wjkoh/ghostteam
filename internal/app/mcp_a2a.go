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

type mcpApprovalReviewer interface {
	ReviewApprovalWithOptions(ctx context.Context, aprID, action, editedBody string, editedOptions []string, reason string, actorID int64) (store.Approval, error)
	ReviewOutreachApprovalWithMention(ctx context.Context, aprID, action, editedBody string, editedOptions []string, deliveryChatID int64, includeMention bool, reason string, actorID int64) (store.Approval, error)
	ReviewGroupPostApproval(ctx context.Context, aprID, action, editedBody string, targetChatID int64, reason string, actorID int64) (store.Approval, error)
	ResolveOpinionReconciliation(ctx context.Context, aprID, action, editedBody, reason string, actorID int64) (store.Approval, error)
	RedraftApproval(ctx context.Context, aprID, extraGuidance string) (store.Approval, error)
}

func allowedApprovalActions(kind string) []string {
	switch kind {
	case "opinion_reconciliation":
		return []string{"adopt_a", "adopt_b", "adopt_synthesis", "record_open", "ask_both", "reject"}
	case "proactive_dm", "group_post":
		return []string{"approve", "reject", "redraft"}
	default:
		return []string{"approve", "reject"}
	}
}

func int64Arg(args map[string]any, key string) (int64, bool) {
	if args == nil {
		return 0, false
	}
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}

func strSliceArg(args map[string]any, key string) []string {
	if args == nil {
		return nil
	}
	raw, ok := args[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
	}
	return out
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
				tools = append(tools,
					map[string]any{
						"name":        "list_pending_approvals",
						"description": "List pending Approval Inbox items (pilot_admin only).",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
					map[string]any{
						"name":        "get_approval",
						"description": "Fetch full details, parsed metadata, allowed actions, and available approval-gated groups for one Approval Inbox item (pilot_admin only).",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"approval_id": map[string]any{"type": "string", "description": "Approval ID (e.g. apr_xxxxxxxx)"},
							},
							"required": []string{"approval_id"},
						},
					},
					map[string]any{
						"name":        "review_approval",
						"description": "Approve, reject, edit, route, or reconcile a pending Approval Inbox item through the fail-closed policy engine (pilot_admin only). Always elicit explicit confirmation from the user before calling.",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"approval_id": map[string]any{"type": "string", "description": "Approval ID (e.g. apr_xxxxxxxx)"},
								"action": map[string]any{
									"type":        "string",
									"enum":        []string{"approve", "reject", "adopt_a", "adopt_b", "adopt_synthesis", "record_open", "ask_both"},
									"description": "Decision action (use approve/reject for standard cards; adopt_a/adopt_b/adopt_synthesis/record_open/ask_both/reject for opinion_reconciliation)",
								},
								"edited_body":      map[string]any{"type": "string", "description": "Optional edited message body or reconciliation note"},
								"edited_options":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional custom one-tap reply buttons for proactive_dm cards"},
								"target_chat_id":   map[string]any{"type": "integer", "description": "Optional negative approval-gated group chat_id override for group_post cards"},
								"delivery_chat_id": map[string]any{"type": "integer", "description": "Optional negative approval-gated group chat_id to deliver a proactive_dm card into a group"},
								"include_mention":  map[string]any{"type": "boolean", "description": "When delivering proactive_dm to a group, whether to prepend the recipient @handle (default true)"},
								"reason":           map[string]any{"type": "string", "description": "Optional feedback reason recorded on rejection or reconciliation"},
							},
							"required": []string{"approval_id", "action"},
						},
					},
					map[string]any{
						"name":        "redraft_approval",
						"description": "Regenerate a pending proactive_dm or group_post approval draft using the configured LLM with optional guidance (pilot_admin only).",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"approval_id":    map[string]any{"type": "string", "description": "Approval ID (e.g. apr_xxxxxxxx)"},
								"extra_guidance": map[string]any{"type": "string", "description": "Optional instructions for revising the draft tone, angle, or facts"},
							},
							"required": []string{"approval_id"},
						},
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
			hasWriteScope := func() bool {
				for _, sc := range tokRec.Scopes {
					switch strings.ToLower(strings.TrimSpace(sc)) {
					case "*", "mcp_write", "admin_write", "dev_task":
						return true
					}
				}
				return false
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
				if purge && !hasWriteScope() {
					replyTool(nil, errors.New("forbidden: mcp_write or dev_task scope required for purge_raw"))
					return
				}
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
			case "get_approval":
				u, ok := wl.LookupUser(tokRec.UserID)
				if !ok || u.Tier != config.TierPilotAdmin {
					replyTool(nil, errors.New("forbidden: pilot_admin required"))
					return
				}
				aprID := strArg("approval_id")
				if aprID == "" {
					replyTool(nil, errors.New("approval_id is required"))
					return
				}
				apr, gErr := st.GetApproval(r.Context(), aprID)
				if gErr != nil {
					replyTool(nil, gErr)
					return
				}
				var parsedMeta any
				if strings.TrimSpace(apr.MetadataJSON) != "" {
					_ = json.Unmarshal([]byte(apr.MetadataJSON), &parsedMeta)
				}
				groups := wl.ApprovalGroups()
				groupChoices := make([]map[string]any, 0, len(groups))
				for _, g := range groups {
					groupChoices = append(groupChoices, map[string]any{
						"chat_id":  g.ChatID,
						"name":     g.Name,
						"audience": g.Audience,
					})
				}
				replyTool(map[string]any{
					"approval":                   apr,
					"metadata":                   parsedMeta,
					"allowed_actions":            allowedApprovalActions(apr.Kind),
					"approval_groups":            groupChoices,
					"requires_user_confirmation": true,
				}, nil)
			case "review_approval":
				u, ok := wl.LookupUser(tokRec.UserID)
				if !ok || u.Tier != config.TierPilotAdmin {
					replyTool(nil, errors.New("forbidden: pilot_admin required"))
					return
				}
				if !hasWriteScope() {
					replyTool(nil, errors.New("forbidden: write scope required for review_approval"))
					return
				}
				reviewer, ok := peer.(mcpApprovalReviewer)
				if !ok || reviewer == nil {
					replyTool(nil, errors.New("approval reviewer not configured"))
					return
				}
				aprID := strArg("approval_id")
				action := strings.ToLower(strArg("action"))
				if aprID == "" {
					replyTool(nil, errors.New("approval_id is required"))
					return
				}
				editedBody := strArg("edited_body")
				editedOpts := strSliceArg(p.Arguments, "edited_options")
				reason := strArg("reason")
				switch action {
				case "adopt_a", "adopt_b", "adopt_synthesis", "record_open", "ask_both":
					decided, rErr := reviewer.ResolveOpinionReconciliation(r.Context(), aprID, action, editedBody, reason, tokRec.UserID)
					replyTool(decided, rErr)
				case "approve", "reject":
					if targetChatID, hasTarget := int64Arg(p.Arguments, "target_chat_id"); hasTarget && targetChatID < 0 {
						decided, rErr := reviewer.ReviewGroupPostApproval(r.Context(), aprID, action, editedBody, targetChatID, reason, tokRec.UserID)
						replyTool(decided, rErr)
					} else if deliveryChatID, hasDelivery := int64Arg(p.Arguments, "delivery_chat_id"); hasDelivery && deliveryChatID < 0 {
						includeMention := true
						if rawMention, exists := p.Arguments["include_mention"]; exists {
							if b, ok := rawMention.(bool); ok {
								includeMention = b
							}
						}
						decided, rErr := reviewer.ReviewOutreachApprovalWithMention(r.Context(), aprID, action, editedBody, editedOpts, deliveryChatID, includeMention, reason, tokRec.UserID)
						replyTool(decided, rErr)
					} else {
						decided, rErr := reviewer.ReviewApprovalWithOptions(r.Context(), aprID, action, editedBody, editedOpts, reason, tokRec.UserID)
						replyTool(decided, rErr)
					}
				default:
					replyTool(nil, fmt.Errorf("invalid action %q", action))
				}
			case "redraft_approval":
				u, ok := wl.LookupUser(tokRec.UserID)
				if !ok || u.Tier != config.TierPilotAdmin {
					replyTool(nil, errors.New("forbidden: pilot_admin required"))
					return
				}
				if !hasWriteScope() {
					replyTool(nil, errors.New("forbidden: write scope required for redraft_approval"))
					return
				}
				reviewer, ok := peer.(mcpApprovalReviewer)
				if !ok || reviewer == nil {
					replyTool(nil, errors.New("approval reviewer not configured"))
					return
				}
				aprID := strArg("approval_id")
				if aprID == "" {
					replyTool(nil, errors.New("approval_id is required"))
					return
				}
				updated, rErr := reviewer.RedraftApproval(r.Context(), aprID, strArg("extra_guidance"))
				replyTool(updated, rErr)
			default:
				writeJSONRPCError(w, req.ID, -32601, "unknown tool: "+p.Name)
			}
		default:
			writeJSONRPCError(w, req.ID, -32601, "method not found: "+req.Method)
		}
	})
}
