package orchestrator

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/store"
)

// InboxTaskRequest schedules a natural-language future or condition-gated autonomous task
// inside GhostTeam's persistent goals inbox.
type InboxTaskRequest struct {
	Title         string
	Description   string
	RunAfter      time.Time
	WaitCondition string
	SourceRef     string
	Priority      int
	OwnerUserID   int64
}

// isInboxGoal reports whether a goal represents an unstructured or condition/time-gated inbox task.
func isInboxGoal(g store.Goal) bool {
	low := strings.ToLower(strings.TrimSpace(g.Title))
	return strings.HasPrefix(low, "[inbox]") ||
		strings.TrimSpace(g.WaitCondition) != "" ||
		!g.RunAfter.IsZero() ||
		strings.TrimSpace(g.SourceRef) != ""
}

// validateWaitCondition checks that every comma-separated readiness predicate uses a supported scheme.
func validateWaitCondition(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	for _, part := range strings.Split(trimmed, ",") {
		clause := strings.TrimSpace(part)
		if clause == "" {
			continue
		}
		switch {
		case strings.HasPrefix(clause, "http_200:"), strings.HasPrefix(clause, "http_ok:"):
			target := strings.TrimSpace(clause[strings.IndexByte(clause, ':')+1:])
			u, err := url.Parse(target)
			if err != nil || u.Host == "" {
				return fmt.Errorf("invalid http wait_condition %q", clause)
			}
			host := strings.ToLower(u.Hostname())
			isLoopback := host == "127.0.0.1" || host == "localhost"
			if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback) {
				return fmt.Errorf("http wait_condition must use https:// (got %q)", target)
			}
		case strings.HasPrefix(clause, "mcp_tool:"):
			if strings.TrimSpace(strings.TrimPrefix(clause, "mcp_tool:")) == "" {
				return fmt.Errorf("empty mcp_tool name in wait_condition %q", clause)
			}
		case strings.HasPrefix(clause, "issue_closed:"):
			if _, _, _, ok := parseRepoRefClause(strings.TrimPrefix(clause, "issue_closed:")); !ok {
				return fmt.Errorf("invalid issue_closed wait_condition %q (want owner/repo#N)", clause)
			}
		case strings.HasPrefix(clause, "pr_merged:"):
			if _, _, _, ok := parseRepoRefClause(strings.TrimPrefix(clause, "pr_merged:")); !ok {
				return fmt.Errorf("invalid pr_merged wait_condition %q (want owner/repo#N)", clause)
			}
		default:
			return fmt.Errorf("unsupported wait_condition clause %q (supported: http_200:, mcp_tool:, issue_closed:, pr_merged:)", clause)
		}
	}
	return nil
}

func parseRepoRefClause(raw string) (owner, repo string, number int, ok bool) {
	raw = strings.TrimSpace(raw)
	idx := strings.LastIndexByte(raw, '#')
	if idx <= 0 || idx >= len(raw)-1 {
		return "", "", 0, false
	}
	owner, repo, slugOK := splitRepoSlug(raw[:idx])
	if !slugOK {
		return "", "", 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw[idx+1:]))
	if err != nil || n <= 0 {
		return "", "", 0, false
	}
	return owner, repo, n, true
}

// ScheduleInboxTask persists an idempotent, natural-language task into GhostTeam's internal goals inbox
// with optional time gating (RunAfter) and readiness conditions (WaitCondition).
func (o *Orchestrator) ScheduleInboxTask(ctx context.Context, req InboxTaskRequest) (store.Goal, bool, error) {
	title := strings.TrimSpace(req.Title)
	if title == "" {
		return store.Goal{}, false, fmt.Errorf("inbox task title is required")
	}
	if err := validateWaitCondition(req.WaitCondition); err != nil {
		return store.Goal{}, false, err
	}
	sourceRef := strings.TrimSpace(req.SourceRef)
	if sourceRef != "" {
		if existing, found, err := o.store.FindGoalBySourceRef(ctx, sourceRef); err == nil && found {
			return existing, false, nil
		}
	}
	if !strings.HasPrefix(title, "[") {
		title = "[inbox] " + title
	}
	priority := req.Priority
	if priority <= 0 {
		priority = 25
	}
	ownerID := req.OwnerUserID
	if ownerID == 0 && o.wl != nil {
		if admins := o.wl.AdminUsers(); len(admins) > 0 {
			ownerID = admins[0].TelegramID
		}
	}
	goal := store.Goal{
		Title:         title,
		Description:   strings.TrimSpace(req.Description),
		Priority:      priority,
		Status:        "active",
		OwnerUserID:   ownerID,
		RunAfter:      req.RunAfter.UTC(),
		WaitCondition: strings.TrimSpace(req.WaitCondition),
		SourceRef:     sourceRef,
	}
	id, err := o.store.UpsertGoal(ctx, goal)
	if err != nil {
		return store.Goal{}, false, err
	}
	goal.ID = id
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:    ownerID,
		EventType:  "inbox_task_scheduled",
		BeforeText: truncateRunes(title, 120),
		AfterText:  fmt.Sprintf("id=%s run_after=%s wait_condition=%s source_ref=%s", id, formatOptionalTime(goal.RunAfter), goal.WaitCondition, sourceRef),
		Decision:   "queued",
	})
	return goal, true, nil
}

func formatOptionalTime(t time.Time) string {
	if t.IsZero() {
		return "immediate"
	}
	return t.UTC().Format(time.RFC3339)
}

type inboxReadinessCache struct {
	mcpLoaded bool
	mcpTools  map[string]bool
	httpOK    map[string]bool
}

// evaluateGoalReadiness checks whether a goal's RunAfter timestamp and all WaitCondition clauses are satisfied.
// Returns (true, "") when ready to execute, or (false, reason) when the goal must stay parked at $0.00 LLM spend.
func (o *Orchestrator) evaluateGoalReadiness(ctx context.Context, g store.Goal, now time.Time, cache *inboxReadinessCache) (bool, string) {
	if !g.RunAfter.IsZero() && now.Before(g.RunAfter) {
		return false, "waiting_until:" + g.RunAfter.UTC().Format(time.RFC3339)
	}
	cond := strings.TrimSpace(g.WaitCondition)
	if cond == "" {
		return true, ""
	}
	if cache == nil {
		cache = &inboxReadinessCache{}
	}
	for _, part := range strings.Split(cond, ",") {
		clause := strings.TrimSpace(part)
		if clause == "" {
			continue
		}
		switch {
		case strings.HasPrefix(clause, "http_200:"), strings.HasPrefix(clause, "http_ok:"):
			target := strings.TrimSpace(clause[strings.IndexByte(clause, ':')+1:])
			if !o.probeHTTP200(ctx, target, cache) {
				return false, "waiting_" + clause
			}
		case strings.HasPrefix(clause, "mcp_tool:"):
			toolName := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(clause, "mcp_tool:")))
			if !o.probeMCPTool(ctx, toolName, cache) {
				return false, "waiting_" + clause
			}
		case strings.HasPrefix(clause, "issue_closed:"):
			owner, repoName, num, ok := parseRepoRefClause(strings.TrimPrefix(clause, "issue_closed:"))
			if !ok || o.isDependencyBlockerOpen(ctx, owner, repoName, num) {
				return false, "waiting_" + clause
			}
		case strings.HasPrefix(clause, "pr_merged:"):
			owner, repoName, num, ok := parseRepoRefClause(strings.TrimPrefix(clause, "pr_merged:"))
			if !ok || o.prGitHub == nil {
				return false, "waiting_" + clause
			}
			pr, err := o.prGitHub.GetPullRequest(ctx, owner, repoName, num)
			if err != nil || !pr.Merged {
				return false, "waiting_" + clause
			}
		default:
			o.log.Warn("unknown goal wait_condition clause; failing closed", "goal_id", g.ID, "clause", clause)
			return false, "waiting_unknown:" + clause
		}
	}
	return true, ""
}

func (o *Orchestrator) probeHTTP200(ctx context.Context, rawURL string, cache *inboxReadinessCache) bool {
	if cache.httpOK != nil {
		if ok, seen := cache.httpOK[rawURL]; seen {
			return ok
		}
	} else {
		cache.httpOK = make(map[string]bool)
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		cache.httpOK[rawURL] = false
		return false
	}
	host := strings.ToLower(u.Hostname())
	isLoopback := host == "127.0.0.1" || host == "localhost"
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback) {
		cache.httpOK[rawURL] = false
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		cache.httpOK[rawURL] = false
		return false
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		cache.httpOK[rawURL] = false
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	_ = resp.Body.Close()
	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	cache.httpOK[rawURL] = ok
	return ok
}

func (o *Orchestrator) probeMCPTool(ctx context.Context, wantTool string, cache *inboxReadinessCache) bool {
	if wantTool == "" || o.book == nil {
		return false
	}
	if !cache.mcpLoaded {
		cache.mcpLoaded = true
		cache.mcpTools = make(map[string]bool)
		if oc, ok := o.book.(ghostbook.OntologyClient); ok {
			probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			tools, err := oc.ListMCPTools(probeCtx)
			cancel()
			if err == nil {
				for _, t := range tools {
					cache.mcpTools[strings.ToLower(strings.TrimSpace(t))] = true
				}
			}
		}
	}
	return cache.mcpTools[wantTool]
}

// reconcileGoalsOnPRMerge closes stale active goals tied to a merged PR or its closed issues,
// and enqueues condition-gated follow-up inbox tasks when a foundational capability merges
// (such as GhostBook knowledge graph support waiting on live deployment before initial backfill).
func (o *Orchestrator) reconcileGoalsOnPRMerge(ctx context.Context, owner, repoName string, prNum int, prTitle, prBody string, closedIssues []int, primaryAdminID int64, now time.Time) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	repoSlug := strings.ToLower(strings.TrimSpace(owner + "/" + repoName))

	// 1. Auto-complete active goals directly referencing the merged PR or closed issues.
	if activeGoals, err := o.store.ListGoals(ctx, "active"); err == nil {
		var refs []string
		if prNum > 0 {
			refs = append(refs, fmt.Sprintf("%s#%d", repoSlug, prNum))
		}
		for _, num := range closedIssues {
			if num > 0 {
				refs = append(refs, fmt.Sprintf("%s#%d", repoSlug, num))
			}
		}
		for _, g := range activeGoals {
			if isInboxGoal(g) {
				continue
			}
			haystack := strings.ToLower(g.Title + "\n" + g.Description)
			matched := false
			for _, ref := range refs {
				if strings.Contains(haystack, ref) {
					matched = true
					break
				}
			}
			if !matched && prTitle != "" && isDuplicateIssueTitle(g.Title, prTitle) {
				matched = true
			}
			if matched {
				note := fmt.Sprintf("auto-completed after merge of %s#%d", repoSlug, prNum)
				_ = o.store.UpdateGoalProgress(ctx, g.ID, "completed", note, now)
			}
		}
	}

	// 2. If a GhostBook ontology/graph PR merged and GhostBook URL is configured, enqueue a
	// condition-gated natural-language inbox task that fires automatically once the upgraded
	// GhostBook binary is live (/graph HTTP 200 and MCP update_ontology advertised).
	combined := strings.ToLower(prTitle + "\n" + prBody)
	isGraphPR := strings.EqualFold(repoName, "ghostbook") &&
		(strings.Contains(combined, "ontology") || strings.Contains(combined, "knowledge graph") || strings.Contains(combined, "update_ontology"))
	if isGraphPR && o.wl != nil && strings.TrimSpace(o.wl.GhostbookURL) != "" {
		baseURL := strings.TrimRight(strings.TrimSpace(o.wl.GhostbookURL), "/")
		waitCond := fmt.Sprintf("http_200:%s/graph,mcp_tool:update_ontology", baseURL)
		sourceRef := fmt.Sprintf("pr_merged:%s#%d:backfill_graph", repoSlug, prNum)
		desc := fmt.Sprintf(
			"After %s#%d merged and %s/graph is live, read the Master Book table of contents (get_table_of_contents), "+
				"inspect existing graph state (query_graph), read all key chapters (read_chapter), extract canonical people, "+
				"organizations, teams, projects, systems, and key decisions with their aliases and typed relationships, "+
				"and populate src/ONTOLOGY.json via update_ontology in clean batches with a clear commit_message.",
			repoSlug, prNum, baseURL,
		)
		if g, created, err := o.ScheduleInboxTask(ctx, InboxTaskRequest{
			Title:         "[inbox] Build initial knowledge graph ontology on Master Book",
			Description:   desc,
			WaitCondition: waitCond,
			SourceRef:     sourceRef,
			Priority:      20,
			OwnerUserID:   primaryAdminID,
		}); err == nil && created {
			o.log.Info("enqueued post-merge condition-gated graph backfill inbox task",
				"goal_id", g.ID, "wait_condition", waitCond, "source_ref", sourceRef)
		}
	}
}
