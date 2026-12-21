package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"strings"
	"sync"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/store"
)

type a2aCallerCtxKey struct{}

type a2aCaller struct {
	UserID int64
	Scopes []string
}

func (c a2aCaller) hasScope(need string) bool {
	for _, s := range c.Scopes {
		if s == need || s == "*" {
			return true
		}
	}
	return false
}

func (c a2aCaller) hasAnyScope(needs ...string) bool {
	for _, n := range needs {
		if c.hasScope(n) {
			return true
		}
	}
	return false
}

type ghostTeamA2AExecutor struct {
	wl            *config.Whitelist
	store         *store.Store
	peer          mcpAgentPeer
	submitDevTask func(ctx context.Context, ownerID int64, repo, objective string) (store.DevTask, error)
}

func toPlainJSONValue(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return map[string]any{}
	}
	return out
}

func extractA2AMessageText(msg *a2a.Message) string {
	if msg == nil {
		return ""
	}
	var parts []string
	for _, p := range msg.Parts {
		if p == nil {
			continue
		}
		if t := strings.TrimSpace(p.Text()); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func lookupMetaString(maps ...map[string]any) func(string) string {
	return func(key string) string {
		for _, m := range maps {
			if m == nil {
				continue
			}
			if raw, ok := m[key]; ok {
				if s, okStr := raw.(string); okStr && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		}
		return ""
	}
}

func (e *ghostTeamA2AExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		caller, ok := ctx.Value(a2aCallerCtxKey{}).(a2aCaller)
		if !ok || caller.UserID <= 0 {
			yield(nil, errors.New("unauthorized: missing verified A2A caller"))
			return
		}

		if execCtx.StoredTask == nil {
			if !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
				return
			}
		}
		if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil), nil) {
			return
		}

		failTask := func(msg string) {
			errMsg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(strings.TrimSpace(msg)))
			yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateFailed, errMsg), nil)
		}

		var msgMeta map[string]any
		if execCtx.Message != nil {
			msgMeta = execCtx.Message.Metadata
		}
		metaStr := lookupMetaString(msgMeta, execCtx.Metadata)
		text := extractA2AMessageText(execCtx.Message)
		skill := strings.ToLower(metaStr("skill"))
		repo := metaStr("repo")

		// Natural command shortcuts for ergonomic `a2a send` CLI usage:
		//   - "dev <owner/repo> <objective>" -> code_development
		//   - "status <dev_task_id>" or "tasks" -> caller's dev_tasks lookup
		lowerText := strings.ToLower(strings.TrimSpace(text))
		if skill == "" && repo == "" {
			switch {
			case strings.HasPrefix(lowerText, "dev "):
				fields := strings.Fields(text)
				if len(fields) >= 3 && strings.Contains(fields[1], "/") {
					skill = "code_development"
					repo = strings.TrimSpace(fields[1])
					text = strings.TrimSpace(strings.Join(fields[2:], " "))
				}
			case lowerText == "tasks" || lowerText == "list tasks" || strings.HasPrefix(lowerText, "status "):
				if !caller.hasScope("dev_task") {
					failTask("forbidden: dev_task scope is required to inspect dev tasks")
					return
				}
				fields := strings.Fields(text)
				var payload any
				var summary string
				if len(fields) >= 2 && strings.EqualFold(fields[0], "status") {
					t, err := e.store.GetDevTask(ctx, strings.TrimSpace(fields[1]))
					if err != nil || t.OwnerUserID != caller.UserID {
						failTask("dev task not found")
						return
					}
					payload = t
					summary = fmt.Sprintf("Task %s (%s): status=%s", t.ID, t.Repo, t.Status)
					if t.PRURL != "" {
						summary += "\nPR: " + t.PRURL
					}
					if t.Summary != "" {
						summary += "\n" + t.Summary
					}
				} else {
					tasks, err := e.store.ListDevTasks(ctx, caller.UserID, 10)
					if err != nil {
						failTask("failed listing dev tasks: " + err.Error())
						return
					}
					payload = tasks
					if len(tasks) == 0 {
						summary = "No dev tasks recorded yet."
					} else {
						var b strings.Builder
						for _, t := range tasks {
							fmt.Fprintf(&b, "- %s [%s] %s: %s", t.ID, t.Status, t.Repo, t.Objective)
							if t.PRURL != "" {
								fmt.Fprintf(&b, " (%s)", t.PRURL)
							}
							b.WriteByte('\n')
						}
						summary = strings.TrimSpace(b.String())
					}
				}
				artEv := a2a.NewArtifactEvent(execCtx, a2a.NewTextPart(summary), a2a.NewDataPart(toPlainJSONValue(payload)))
				artEv.Artifact.Name = "dev_tasks"
				if !yield(artEv, nil) {
					return
				}
				doneMsg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(summary))
				yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, doneMsg), nil)
				return
			}
		}

		// Skill 1: code_development (autonomous PR worker delegation)
		if skill == "code_development" || repo != "" {
			if !caller.hasScope("dev_task") {
				failTask("forbidden: missing dev_task scope")
				return
			}
			task, err := e.submitDevTask(ctx, caller.UserID, repo, text)
			if err != nil {
				failTask(err.Error())
				return
			}
			summary := fmt.Sprintf("Dispatched dev task %s for %s (status: %s).", task.ID, task.Repo, task.Status)
			if task.ExecutionName != "" {
				summary += fmt.Sprintf(" Execution: %s.", task.ExecutionName)
			}
			summary += fmt.Sprintf("\nCheck progress later with: status %s", task.ID)
			artEv := a2a.NewArtifactEvent(execCtx, a2a.NewTextPart(summary), a2a.NewDataPart(toPlainJSONValue(task)))
			artEv.Artifact.Name = "dev_task"
			if !yield(artEv, nil) {
				return
			}
			doneMsg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(summary))
			yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, doneMsg), nil)
			return
		}

		// Skill 2: knowledge_query (default grounded Q&A across Master Book, team chats, and accessible notes)
		if !caller.hasAnyScope("agent_query", "dev_task") {
			failTask("forbidden: missing agent_query scope")
			return
		}
		if strings.TrimSpace(text) == "" {
			failTask("empty prompt: send a question or use `dev <owner/repo> <objective>`")
			return
		}
		if e.peer == nil {
			failTask("knowledge query engine unavailable")
			return
		}
		ans, err := e.peer.AnswerExternalAgentQuery(ctx, caller.UserID, text)
		if err != nil {
			failTask(err.Error())
			return
		}
		artEv := a2a.NewArtifactEvent(execCtx, a2a.NewTextPart(ans))
		artEv.Artifact.Name = "answer"
		if !yield(artEv, nil) {
			return
		}
		doneMsg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(ans))
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, doneMsg), nil)
	}
}

func (e *ghostTeamA2AExecutor) Cancel(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

func registerOfficialA2A(
	mux *http.ServeMux,
	wl *config.Whitelist,
	st *store.Store,
	runner cloudrun.JobRunner,
	baseURL string,
	peer mcpAgentPeer,
	submitDevTask func(ctx context.Context, ownerID int64, repo, objective string) (store.DevTask, error),
) {
	endpoint := "/a2a"
	if baseURL != "" {
		endpoint = baseURL + "/a2a"
	}

	card := &a2a.AgentCard{
		Name:        "GhostTeam Autonomous Agent",
		Description: "Autonomous software engineering and grounded team knowledge agent with fail-closed policy guardrails and blind multi-persona reviews.",
		Version:     "1.0.0",
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface(endpoint, a2a.TransportProtocolJSONRPC),
		},
		DefaultInputModes:  []string{"text/plain", "application/json"},
		DefaultOutputModes: []string{"text/plain", "application/json"},
		Capabilities: a2a.AgentCapabilities{
			Streaming:         true,
			PushNotifications: false,
		},
		SecuritySchemes: a2a.NamedSecuritySchemes{
			a2a.SecuritySchemeName("bearerAuth"): a2a.HTTPAuthSecurityScheme{
				Scheme:      "Bearer",
				Description: "Scoped user API token minted via `ghostteam token mint`.",
			},
		},
		SecurityRequirements: a2a.SecurityRequirementsOptions{
			{
				a2a.SecuritySchemeName("bearerAuth"): {},
			},
		},
		Skills: []a2a.AgentSkill{
			{
				ID:          "knowledge_query",
				Name:        "Grounded Knowledge & Memory Query",
				Description: "Answers questions grounded in Master Book chapters, past team discussions, and caller-accessible working notes.",
				Tags:        []string{"knowledge", "search", "memory", "briefings"},
				Examples: []string{
					"Summarize the latest committee sync decisions and action items.",
					"What is our settlement architecture boundary in Chapter 4?",
				},
			},
			{
				ID:          "code_development",
				Name:        "Autonomous Pull Request Development",
				Description: "Accepts `dev <owner/repo> <objective>` or metadata.repo for allowlisted repositories, runs isolated sandbox tests and leak guards, opens Ready-for-Review PRs, and enforces blind 3-persona diff reviews.",
				Tags:        []string{"engineering", "pull-request", "code", "ci"},
				Examples: []string{
					"dev owner/repo Add readiness latency counter with race tests",
					"tasks",
					"status dev_123456",
				},
			},
		},
	}

	cardHandler := a2asrv.NewStaticAgentCardHandler(card)
	// Serve A2A v1.0 standard path (/.well-known/agent-card.json) plus legacy v0.2 alias (/.well-known/agent.json).
	mux.Handle(a2asrv.WellKnownAgentCardPath, cardHandler)
	mux.Handle("/.well-known/agent.json", cardHandler)

	exec := &ghostTeamA2AExecutor{
		wl:            wl,
		store:         st,
		peer:          peer,
		submitDevTask: submitDevTask,
	}
	reqHandler := a2asrv.NewHandler(exec, a2asrv.WithTaskStore(newUserIsolatedTaskStore(1000)))
	rpcHandler := a2asrv.NewJSONRPCHandler(reqHandler)

	_ = runner // runner is captured inside submitDevTask closure
	mux.HandleFunc("/a2a", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		tokRec, err := st.VerifyUserAPIToken(r.Context(), extractBearer(r), "")
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "unauthorized"})
			return
		}
		caller := a2aCaller{UserID: tokRec.UserID, Scopes: tokRec.Scopes}
		if !caller.hasAnyScope("agent_query", "dev_task", "mcp_read") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "forbidden: token lacks A2A scope"})
			return
		}
		ctx := context.WithValue(r.Context(), a2aCallerCtxKey{}, caller)
		rpcHandler.ServeHTTP(w, r.WithContext(ctx))
	})
}

type isolatedTaskEntry struct {
	ownerID int64
	stored  *taskstore.StoredTask
}

// userIsolatedTaskStore enforces per-caller ownership on A2A tasks/get, tasks/update, and tasks/list
// while bounding memory growth with FIFO eviction.
type userIsolatedTaskStore struct {
	mu      sync.RWMutex
	maxSize int
	order   []a2a.TaskID
	entries map[a2a.TaskID]*isolatedTaskEntry
}

func newUserIsolatedTaskStore(maxSize int) *userIsolatedTaskStore {
	if maxSize <= 0 {
		maxSize = 1000
	}
	return &userIsolatedTaskStore{
		maxSize: maxSize,
		entries: make(map[a2a.TaskID]*isolatedTaskEntry),
	}
}

func callerUserIDFromCtx(ctx context.Context) (int64, bool) {
	c, ok := ctx.Value(a2aCallerCtxKey{}).(a2aCaller)
	return c.UserID, ok && c.UserID > 0
}

func (s *userIsolatedTaskStore) Create(ctx context.Context, task *a2a.Task) (taskstore.TaskVersion, error) {
	ownerID, ok := callerUserIDFromCtx(ctx)
	if !ok {
		return taskstore.TaskVersionMissing, errors.New("unauthorized: missing a2a caller")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.entries[task.ID]; exists {
		return taskstore.TaskVersionMissing, taskstore.ErrTaskAlreadyExists
	}
	for len(s.order) >= s.maxSize {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.entries, oldest)
	}
	clone := *task
	ver := taskstore.TaskVersion(1)
	s.entries[task.ID] = &isolatedTaskEntry{
		ownerID: ownerID,
		stored: &taskstore.StoredTask{
			Task:    &clone,
			Version: ver,
		},
	}
	s.order = append(s.order, task.ID)
	return ver, nil
}

func (s *userIsolatedTaskStore) Update(ctx context.Context, req *taskstore.UpdateRequest) (taskstore.TaskVersion, error) {
	ownerID, ok := callerUserIDFromCtx(ctx)
	if !ok {
		return taskstore.TaskVersionMissing, a2a.ErrTaskNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, exists := s.entries[req.Task.ID]
	if !exists || entry.ownerID != ownerID {
		return taskstore.TaskVersionMissing, a2a.ErrTaskNotFound
	}
	if req.PrevVersion != taskstore.TaskVersionMissing && entry.stored.Version != req.PrevVersion {
		return taskstore.TaskVersionMissing, taskstore.ErrConcurrentModification
	}
	clone := *req.Task
	nextVer := entry.stored.Version + 1
	entry.stored = &taskstore.StoredTask{
		Task:    &clone,
		Version: nextVer,
	}
	return nextVer, nil
}

func (s *userIsolatedTaskStore) Get(ctx context.Context, taskID a2a.TaskID) (*taskstore.StoredTask, error) {
	ownerID, ok := callerUserIDFromCtx(ctx)
	if !ok {
		return nil, a2a.ErrTaskNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, exists := s.entries[taskID]
	if !exists || entry.ownerID != ownerID {
		return nil, a2a.ErrTaskNotFound
	}
	clone := *entry.stored.Task
	return &taskstore.StoredTask{
		Task:    &clone,
		Version: entry.stored.Version,
	}, nil
}

func (s *userIsolatedTaskStore) List(ctx context.Context, _ *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	ownerID, ok := callerUserIDFromCtx(ctx)
	if !ok {
		return &a2a.ListTasksResponse{}, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var tasks []*a2a.Task
	for _, id := range s.order {
		if entry, exists := s.entries[id]; exists && entry.ownerID == ownerID {
			clone := *entry.stored.Task
			tasks = append(tasks, &clone)
		}
	}
	return &a2a.ListTasksResponse{Tasks: tasks, TotalSize: len(tasks)}, nil
}
