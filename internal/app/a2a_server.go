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

	"github.com/wjkoh/ghostteam/internal/a2ui"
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

func (c a2aCaller) hasWriteScope() bool {
	for _, sc := range c.Scopes {
		switch strings.ToLower(strings.TrimSpace(sc)) {
		case "*", "mcp_write", "admin_write", "dev_task":
			return true
		}
	}
	return false
}

func ghostTeamA2UIExtension() *a2a.AgentExtension {
	return &a2a.AgentExtension{
		URI:         a2ui.ExtensionURI,
		Description: "Streams optional A2UI v0.9 Basic Catalog surfaces for dev tasks, pending approvals, and opinion reconciliations.",
		Required:    false,
		Params: map[string]any{
			"supportedCatalogIds":   []string{a2ui.BasicCatalogID},
			"acceptsInlineCatalogs": false,
		},
	}
}

func devTaskViewFromStore(t store.DevTask) a2ui.DevTaskView {
	return a2ui.DevTaskView{
		ID:            t.ID,
		Repo:          t.Repo,
		Objective:     t.Objective,
		Status:        t.Status,
		PRURL:         t.PRURL,
		Summary:       t.Summary,
		ExecutionName: t.ExecutionName,
	}
}

func approvalViewFromStore(a store.Approval) a2ui.ApprovalView {
	return a2ui.ApprovalView{
		ID:             a.ID,
		Kind:           a.Kind,
		Status:         a.Status,
		Body:           a.Body,
		TargetUserID:   a.TargetUserID,
		TargetEmail:    a.TargetEmail,
		TicketID:       a.TicketID,
		DecisionReason: a.DecisionReason,
	}
}

func approvalGroupViews(wl *config.Whitelist) []a2ui.GroupChoiceView {
	if wl == nil {
		return nil
	}
	groups := wl.ApprovalGroups()
	out := make([]a2ui.GroupChoiceView, 0, len(groups))
	for _, g := range groups {
		out = append(out, a2ui.GroupChoiceView{
			ChatID:   g.ChatID,
			Name:     g.Name,
			Audience: g.Audience,
		})
	}
	return out
}

func isCallerPilotAdmin(wl *config.Whitelist, userID int64) bool {
	if wl == nil || userID <= 0 {
		return false
	}
	u, ok := wl.LookupUser(userID)
	return ok && u.Tier == config.TierPilotAdmin
}

func extractA2UIClientAction(msg *a2a.Message) (*a2ui.ClientAction, bool) {
	if msg == nil {
		return nil, false
	}
	for _, p := range msg.Parts {
		if p == nil || p.Data() == nil {
			continue
		}
		if act, ok := a2ui.ParseClientAction(p.Data()); ok {
			return act, true
		}
	}
	return nil, false
}

func requestedExtensionURIs(ctx context.Context, execCtx *a2asrv.ExecutorContext) []string {
	var uris []string
	if exts, ok := a2asrv.ExtensionsFrom(ctx); ok && exts != nil {
		uris = append(uris, exts.RequestedURIs()...)
	}
	if execCtx != nil && execCtx.ServiceParams != nil {
		if vals, ok := execCtx.ServiceParams.Get(a2a.SvcParamExtensions); ok {
			uris = append(uris, vals...)
		}
		if vals, ok := execCtx.ServiceParams.Get("X-" + a2a.SvcParamExtensions); ok {
			uris = append(uris, vals...)
		}
	}
	return uris
}

func negotiateA2UI(ctx context.Context, execCtx *a2asrv.ExecutorContext, msgMeta map[string]any, forceIfNoConflict bool) bool {
	reqURIs := requestedExtensionURIs(ctx, execCtx)
	res := a2ui.Negotiate(reqURIs, msgMeta, execCtx.Metadata)
	if !res.Active && forceIfNoConflict {
		// Interactive A2UI action messages imply A2UI support unless the client explicitly
		// declared incompatible supportedCatalogIds.
		res = a2ui.Negotiate([]string{a2ui.ExtensionURI}, msgMeta, execCtx.Metadata)
	}
	if res.Active {
		if exts, ok := a2asrv.ExtensionsFrom(ctx); ok && exts != nil {
			exts.Activate(ghostTeamA2UIExtension())
		}
	}
	return res.Active
}

func buildArtifactParts(summary string, rawPayload any, uiMsgs []a2ui.ServerMessage) []*a2a.Part {
	parts := []*a2a.Part{a2a.NewTextPart(summary)}
	if rawPayload != nil {
		parts = append(parts, a2a.NewDataPart(toPlainJSONValue(rawPayload)))
	}
	for _, m := range uiMsgs {
		plain, err := a2ui.ToPlainJSON(m)
		if err != nil {
			continue
		}
		p := a2a.NewDataPart(plain)
		p.MediaType = a2ui.MimeType
		parts = append(parts, p)
	}
	return parts
}

func actionString(key string, maps ...map[string]any) string {
	for _, m := range maps {
		if m == nil {
			continue
		}
		if v, ok := m[key]; ok {
			if s, okStr := v.(string); okStr {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func actionInt64(key string, maps ...map[string]any) (int64, bool) {
	for _, m := range maps {
		if n, ok := int64Arg(m, key); ok {
			return n, true
		}
	}
	return 0, false
}

func actionStringSlice(key string, maps ...map[string]any) []string {
	for _, m := range maps {
		if s := strSliceArg(m, key); len(s) > 0 {
			return s
		}
	}
	return nil
}

func actionBoolDefault(key string, def bool, maps ...map[string]any) bool {
	for _, m := range maps {
		if m == nil {
			continue
		}
		if raw, ok := m[key]; ok {
			if b, okBool := raw.(bool); okBool {
				return b
			}
		}
	}
	return def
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

		completeWithSurface := func(artifactName, summary string, rawPayload any, uiMsgs []a2ui.ServerMessage) {
			artEv := a2a.NewArtifactEvent(execCtx, buildArtifactParts(summary, rawPayload, uiMsgs)...)
			artEv.Artifact.Name = artifactName
			if !yield(artEv, nil) {
				return
			}
			doneMsg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(summary))
			yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, doneMsg), nil)
		}

		if act, ok := extractA2UIClientAction(execCtx.Message); ok {
			useA2UI := negotiateA2UI(ctx, execCtx, msgMeta, true)
			e.executeA2UIAction(ctx, caller, act, msgMeta, execCtx.Metadata, useA2UI, completeWithSurface, failTask)
			return
		}

		useA2UI := negotiateA2UI(ctx, execCtx, msgMeta, false)
		metaStr := lookupMetaString(msgMeta, execCtx.Metadata)
		text := extractA2AMessageText(execCtx.Message)
		skill := strings.ToLower(metaStr("skill"))
		repo := metaStr("repo")

		// Natural command shortcuts for ergonomic `a2a send` CLI usage:
		//   - "dev <owner/repo> <objective>" -> code_development
		//   - "status <dev_task_id>" or "tasks" -> caller's dev_tasks lookup
		//   - "approvals", "list approvals", or "approval <id>" -> pilot_admin Approval Inbox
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
				if len(fields) >= 2 && strings.EqualFold(fields[0], "status") {
					e.respondDevTaskDetail(ctx, caller, strings.TrimSpace(fields[1]), useA2UI, completeWithSurface, failTask)
				} else {
					e.respondDevTaskList(ctx, caller, useA2UI, completeWithSurface, failTask)
				}
				return
			case lowerText == "approvals" || lowerText == "list approvals" || strings.HasPrefix(lowerText, "approval "):
				fields := strings.Fields(text)
				if len(fields) >= 2 && strings.EqualFold(fields[0], "approval") {
					e.respondApprovalDetail(ctx, caller, strings.TrimSpace(fields[1]), useA2UI, completeWithSurface, failTask)
				} else {
					e.respondApprovalList(ctx, caller, useA2UI, completeWithSurface, failTask)
				}
				return
			}
		}

		if skill == "approval_inbox" || skill == "approvals" {
			if aprID := metaStr("approval_id"); aprID != "" {
				e.respondApprovalDetail(ctx, caller, aprID, useA2UI, completeWithSurface, failTask)
			} else {
				e.respondApprovalList(ctx, caller, useA2UI, completeWithSurface, failTask)
			}
			return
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
			var uiMsgs []a2ui.ServerMessage
			if useA2UI {
				uiMsgs, _ = a2ui.BuildDevTaskDetailSurface(devTaskViewFromStore(task))
			}
			completeWithSurface("dev_task", summary, task, uiMsgs)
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

func (e *ghostTeamA2AExecutor) respondDevTaskList(
	ctx context.Context,
	caller a2aCaller,
	useA2UI bool,
	complete func(artifactName, summary string, rawPayload any, uiMsgs []a2ui.ServerMessage),
	failTask func(string),
) {
	tasks, err := e.store.ListDevTasks(ctx, caller.UserID, 10)
	if err != nil {
		failTask("failed listing dev tasks: " + err.Error())
		return
	}
	var summary string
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
	var uiMsgs []a2ui.ServerMessage
	if useA2UI {
		views := make([]a2ui.DevTaskView, 0, len(tasks))
		for _, t := range tasks {
			views = append(views, devTaskViewFromStore(t))
		}
		uiMsgs, _ = a2ui.BuildDevTaskListSurface(views)
	}
	complete("dev_tasks", summary, tasks, uiMsgs)
}

func (e *ghostTeamA2AExecutor) respondDevTaskDetail(
	ctx context.Context,
	caller a2aCaller,
	taskID string,
	useA2UI bool,
	complete func(artifactName, summary string, rawPayload any, uiMsgs []a2ui.ServerMessage),
	failTask func(string),
) {
	t, err := e.store.GetDevTask(ctx, strings.TrimSpace(taskID))
	if err != nil || t.OwnerUserID != caller.UserID {
		failTask("dev task not found")
		return
	}
	summary := fmt.Sprintf("Task %s (%s): status=%s", t.ID, t.Repo, t.Status)
	if t.PRURL != "" {
		summary += "\nPR: " + t.PRURL
	}
	if t.Summary != "" {
		summary += "\n" + t.Summary
	}
	var uiMsgs []a2ui.ServerMessage
	if useA2UI {
		uiMsgs, _ = a2ui.BuildDevTaskDetailSurface(devTaskViewFromStore(t))
	}
	complete("dev_tasks", summary, t, uiMsgs)
}

func (e *ghostTeamA2AExecutor) respondApprovalList(
	ctx context.Context,
	caller a2aCaller,
	useA2UI bool,
	complete func(artifactName, summary string, rawPayload any, uiMsgs []a2ui.ServerMessage),
	failTask func(string),
) {
	if !isCallerPilotAdmin(e.wl, caller.UserID) {
		failTask("forbidden: pilot_admin required")
		return
	}
	aprs, err := e.store.ListApprovals(ctx, "pending", 25)
	if err != nil {
		failTask("failed listing pending approvals: " + err.Error())
		return
	}
	var summary string
	if len(aprs) == 0 {
		summary = "No pending approvals in the queue."
	} else {
		var b strings.Builder
		for _, a := range aprs {
			fmt.Fprintf(&b, "- %s [%s]: %s\n", a.ID, a.Kind, strings.TrimSpace(a.Body))
		}
		summary = strings.TrimSpace(b.String())
	}
	var uiMsgs []a2ui.ServerMessage
	if useA2UI {
		views := make([]a2ui.ApprovalView, 0, len(aprs))
		for _, a := range aprs {
			views = append(views, approvalViewFromStore(a))
		}
		uiMsgs, _ = a2ui.BuildApprovalListSurface(views)
	}
	complete("approvals", summary, aprs, uiMsgs)
}

func (e *ghostTeamA2AExecutor) respondApprovalDetail(
	ctx context.Context,
	caller a2aCaller,
	aprID string,
	useA2UI bool,
	complete func(artifactName, summary string, rawPayload any, uiMsgs []a2ui.ServerMessage),
	failTask func(string),
) {
	if !isCallerPilotAdmin(e.wl, caller.UserID) {
		failTask("forbidden: pilot_admin required")
		return
	}
	aprID = strings.TrimSpace(aprID)
	if aprID == "" {
		failTask("approval_id is required")
		return
	}
	apr, err := e.store.GetApproval(ctx, aprID)
	if err != nil {
		failTask("approval not found: " + err.Error())
		return
	}
	allowed := allowedApprovalActions(apr.Kind)
	groups := approvalGroupViews(e.wl)
	summary := fmt.Sprintf("Approval %s [%s] (%s)\n%s", apr.ID, apr.Kind, apr.Status, strings.TrimSpace(apr.Body))
	payload := map[string]any{
		"approval":        apr,
		"allowed_actions": allowed,
		"approval_groups": groups,
	}
	var uiMsgs []a2ui.ServerMessage
	if useA2UI {
		uiMsgs, _ = a2ui.BuildApprovalDetailSurface(approvalViewFromStore(apr), allowed, groups)
	}
	complete("approval", summary, payload, uiMsgs)
}

func (e *ghostTeamA2AExecutor) executeA2UIAction(
	ctx context.Context,
	caller a2aCaller,
	act *a2ui.ClientAction,
	msgMeta map[string]any,
	reqMeta map[string]any,
	useA2UI bool,
	complete func(artifactName, summary string, rawPayload any, uiMsgs []a2ui.ServerMessage),
	failTask func(string),
) {
	dm := a2ui.ExtractClientDataModel(act.SurfaceID, msgMeta, reqMeta)
	switch act.Name {
	case "dev_task_list_refresh":
		if !caller.hasScope("dev_task") {
			failTask("forbidden: dev_task scope is required to inspect dev tasks")
			return
		}
		e.respondDevTaskList(ctx, caller, useA2UI, complete, failTask)
	case "dev_task_refresh":
		if !caller.hasScope("dev_task") {
			failTask("forbidden: dev_task scope is required to inspect dev tasks")
			return
		}
		taskID := actionString("taskId", act.Context, dm)
		if taskID == "" {
			taskID = actionString("task_id", act.Context, dm)
		}
		if taskID == "" {
			failTask("taskId is required")
			return
		}
		e.respondDevTaskDetail(ctx, caller, taskID, useA2UI, complete, failTask)
	case "approval_list_refresh":
		e.respondApprovalList(ctx, caller, useA2UI, complete, failTask)
	case "approval_open":
		aprID := actionString("approvalId", act.Context, dm)
		if aprID == "" {
			aprID = actionString("approval_id", act.Context, dm)
		}
		e.respondApprovalDetail(ctx, caller, aprID, useA2UI, complete, failTask)
	case "approval_redraft":
		if !isCallerPilotAdmin(e.wl, caller.UserID) {
			failTask("forbidden: pilot_admin required")
			return
		}
		if !caller.hasWriteScope() {
			failTask("forbidden: write scope required for approval_redraft")
			return
		}
		reviewer, ok := e.peer.(mcpApprovalReviewer)
		if !ok || reviewer == nil {
			failTask("approval reviewer not configured")
			return
		}
		aprID := actionString("approvalId", act.Context, dm)
		if aprID == "" {
			aprID = actionString("approval_id", act.Context, dm)
		}
		if aprID == "" {
			failTask("approvalId is required")
			return
		}
		guidance := actionString("extraGuidance", act.Context, dm)
		if guidance == "" {
			guidance = actionString("reason", act.Context, dm)
		}
		updated, err := reviewer.RedraftApproval(ctx, aprID, guidance)
		if err != nil {
			failTask(err.Error())
			return
		}
		allowed := allowedApprovalActions(updated.Kind)
		groups := approvalGroupViews(e.wl)
		summary := fmt.Sprintf("Redrafted approval %s [%s]\n%s", updated.ID, updated.Kind, strings.TrimSpace(updated.Body))
		var uiMsgs []a2ui.ServerMessage
		if useA2UI {
			uiMsgs, _ = a2ui.BuildApprovalDetailSurface(approvalViewFromStore(updated), allowed, groups)
		}
		complete("approval", summary, updated, uiMsgs)
	case "approval_decide":
		if !isCallerPilotAdmin(e.wl, caller.UserID) {
			failTask("forbidden: pilot_admin required")
			return
		}
		if !caller.hasWriteScope() {
			failTask("forbidden: write scope required for approval_decide")
			return
		}
		reviewer, ok := e.peer.(mcpApprovalReviewer)
		if !ok || reviewer == nil {
			failTask("approval reviewer not configured")
			return
		}
		aprID := actionString("approvalId", act.Context, dm)
		if aprID == "" {
			aprID = actionString("approval_id", act.Context, dm)
		}
		if aprID == "" {
			failTask("approvalId is required")
			return
		}
		decision := strings.ToLower(actionString("decision", act.Context, dm))
		if decision == "" {
			decision = strings.ToLower(actionString("action", act.Context, dm))
		}
		editedBody := actionString("editedBody", act.Context, dm)
		if editedBody == "" {
			editedBody = actionString("edited_body", act.Context, dm)
		}
		reason := actionString("reason", act.Context, dm)
		editedOpts := actionStringSlice("editedOptions", act.Context, dm)
		if len(editedOpts) == 0 {
			editedOpts = actionStringSlice("edited_options", act.Context, dm)
		}

		var decided store.Approval
		var err error
		switch decision {
		case "adopt_a", "adopt_b", "adopt_synthesis", "record_open", "ask_both":
			decided, err = reviewer.ResolveOpinionReconciliation(ctx, aprID, decision, editedBody, reason, caller.UserID)
		case "approve", "reject":
			if targetChatID, hasTarget := actionInt64("targetChatId", act.Context, dm); hasTarget && targetChatID < 0 {
				decided, err = reviewer.ReviewGroupPostApproval(ctx, aprID, decision, editedBody, targetChatID, reason, caller.UserID)
			} else if deliveryChatID, hasDelivery := actionInt64("deliveryChatId", act.Context, dm); hasDelivery && deliveryChatID < 0 {
				includeMention := actionBoolDefault("includeMention", true, act.Context, dm)
				decided, err = reviewer.ReviewOutreachApprovalWithMention(ctx, aprID, decision, editedBody, editedOpts, deliveryChatID, includeMention, reason, caller.UserID)
			} else {
				decided, err = reviewer.ReviewApprovalWithOptions(ctx, aprID, decision, editedBody, editedOpts, reason, caller.UserID)
			}
		default:
			failTask(fmt.Sprintf("invalid approval decision %q", decision))
			return
		}
		if err != nil {
			failTask(err.Error())
			return
		}
		summary := fmt.Sprintf("Approval %s [%s] updated to %s.", decided.ID, decided.Kind, decided.Status)
		var uiMsgs []a2ui.ServerMessage
		if useA2UI {
			uiMsgs, _ = a2ui.BuildApprovalResultSurface(approvalViewFromStore(decided), summary)
		}
		complete("approval_decision", summary, decided, uiMsgs)
	default:
		failTask("unsupported a2ui action: " + act.Name)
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
		DefaultInputModes:  []string{"text/plain", "application/json", a2ui.MimeType},
		DefaultOutputModes: []string{"text/plain", "application/json", a2ui.MimeType},
		Capabilities: a2a.AgentCapabilities{
			Streaming:         true,
			PushNotifications: false,
			Extensions:        []a2a.AgentExtension{*ghostTeamA2UIExtension()},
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
			{
				ID:          "approval_inbox",
				Name:        "Policy-Gated Approval Inbox",
				Description: "Lists, inspects, redrafts, and decides pending approvals (`approvals`, `approval <id>`, or A2UI v0.9 actions) strictly for pilot_admin callers through internal/policy.Engine.",
				Tags:        []string{"approvals", "governance", "a2ui", "policy"},
				Examples: []string{
					"approvals",
					"approval apr_123456",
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
		if !caller.hasAnyScope("agent_query", "dev_task", "mcp_read", "mcp_write", "admin_write") {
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
