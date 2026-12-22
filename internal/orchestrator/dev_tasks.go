package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

func (o *Orchestrator) isAllowedDevRepo(repo string) bool {
	if o.wl == nil {
		return false
	}
	clean := normalizeRepoSlug(repo)
	if clean == "" {
		return false
	}
	for _, allowed := range o.wl.SelfImproveRepos {
		if strings.EqualFold(normalizeRepoSlug(allowed), clean) {
			return true
		}
	}
	return false
}

// SubmitDevTask creates a persistent dev_tasks record, dispatches an isolated PR-first Cloud Run or
// Docker sandbox worker with full authorship and leak-guard rules, and registers it for GCS result
// reconciliation and blind 3-persona PR review gating.
func (o *Orchestrator) SubmitDevTask(ctx context.Context, ownerUserID int64, repo, objective string) (store.DevTask, error) {
	return o.submitDevTask(ctx, ownerUserID, repo, objective)
}

func (o *Orchestrator) submitDevTask(ctx context.Context, ownerUserID int64, repo, objective string, explicitLinkedIssues ...int) (store.DevTask, error) {
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return store.DevTask{}, err
	} else if paused {
		return store.DevTask{}, policy.ErrSystemPaused
	}
	normRepo := normalizeRepoSlug(repo)
	objective = strings.TrimSpace(objective)
	if normRepo == "" || objective == "" {
		return store.DevTask{}, errors.New("repo (owner/name) and objective are required")
	}
	if !o.isAllowedDevRepo(normRepo) {
		return store.DevTask{}, fmt.Errorf("repository %q is not in self_improve_repos allowlist", normRepo)
	}

	task, err := o.store.CreateDevTask(ctx, store.DevTask{
		OwnerUserID: ownerUserID,
		Repo:        normRepo,
		Objective:   objective,
		Status:      "submitted",
	})
	if err != nil {
		return store.DevTask{}, err
	}

	if o.cloudrun == nil {
		return task, nil
	}

	now := time.Now().UTC()
	branchName := fmt.Sprintf("agent/dev-%s", strings.TrimPrefix(task.ID, "dev_"))
	if len(branchName) > 48 {
		branchName = branchName[:48]
	}
	var linkedIssues []int
	if len(explicitLinkedIssues) > 0 {
		linkedIssues = mergeUniqueInts(explicitLinkedIssues)
	} else {
		linkedIssues = subtractInts(
			builder.ExtractIssueNumbers(normRepo, objective),
			builder.ExtractDependencyIssueNumbers(normRepo, objective),
		)
	}
	issueCloseNote := ""
	if closes := formatClosesLines(linkedIssues); closes != "" {
		issueCloseNote = fmt.Sprintf("\n9) Include these exact closing lines in the Pull Request body so GitHub links and auto-closes the issue on merge:\n%s\n", closes)
	}
	taskPrompt := fmt.Sprintf(
		"Human-triggered PR-FIRST engineering task for GitHub repository https://github.com/%s.git.\n"+
			"Task ID: %s\n"+
			"Objective: %s\n\n"+
			"STRICT RULES:\n"+
			"1) Shallow-clone https://x-access-token:${GITHUB_TOKEN}@github.com/%s.git into /workspace/repo.\n"+
			"2) Create feature branch %s (NEVER commit or push to main, NEVER merge).\n"+
			"3) Implement minimal, idiomatic changes plus deterministic unit tests with zero real PII, emails, tokens, or private organization names.\n"+
			"4) NEVER weaken internal/policy or secret-handling guardrails.\n"+
			"5) Run full repository verification (gofmt, go vet, go test -race, static build or repo verify scripts) and verify green.\n"+
			"6) UI VISUAL QA & SCREENSHOTS: Whenever your changes touch HTML templates, CSS, JS, SVG, or web routes, start the local server on 127.0.0.1 in the background, run `playwright_inspect` across desktop light, desktop dark (`dark_mode=true`), and mobile (`viewport=\"mobile\"`) with `vision_check=true` on every touched route, fix any CSP violations, console/network errors, horizontal overflow, or visual defects, then upload the PNG screenshots via `github_pr(action=\"upload_screenshot\", pr_number=...)` and attach a compact Visual QA screenshot table to the PR body or comment.\n"+
			"7) Push branch %s and open a Draft GitHub Pull Request (`github_pr` with action `create`, `draft: true`) so it stays marked Draft while GhostTeam runs CI and 3-persona blind review, then auto-promotes to Ready for Review on GO.\n"+
			"8) Include the exact created GitHub Pull Request URL (https://github.com/%s/pull/<number>) verbatim in your final answer.%s\n\n%s",
		normRepo, task.ID, objective, normRepo, branchName, branchName, normRepo, issueCloseNote, o.prAuthorshipAndBodyRules(),
	)

	payloadMap := map[string]any{
		"repo":      normRepo,
		"branch":    branchName,
		"task_id":   task.ID,
		"objective": taskPrompt,
		"mode":      "self_improve_pr",
		"max_turns": 75,
	}
	if authorName, authorEmail := parseNameEmail(o.wl.PRCommitAuthor); authorName != "" && authorEmail != "" {
		payloadMap["git_author_name"] = authorName
		payloadMap["git_author_email"] = authorEmail
	}
	payloadBytes, _ := json.Marshal(payloadMap)
	exec, dErr := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		TaskID:      task.ID,
		Kind:        "agent_task",
		PayloadJSON: string(payloadBytes),
	})
	if o.telemetry != nil {
		o.telemetry.RecordEvent("cloudrun_dispatch", dErr == nil)
	}
	if dErr != nil {
		updated, _ := o.store.UpdateDevTask(ctx, store.DevTask{
			ID:      task.ID,
			Status:  "failed",
			Summary: truncateRunes(dErr.Error(), 400),
		})
		return updated, dErr
	}

	o.trackCloudRunPRJobWithDevTask(ctx, exec, normRepo, truncateRunes(objective, 100), branchName, task.ID, now, linkedIssues...)
	o.notifyIssuesDevStarted(ctx, normRepo, linkedIssues, task.ID, branchName)
	updated, uErr := o.store.UpdateDevTask(ctx, store.DevTask{
		ID:            task.ID,
		Status:        "working",
		ExecutionName: exec.Name,
	})
	if uErr == nil {
		task = updated
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:    ownerUserID,
		TicketID:   task.ID,
		EventType:  "dev_task_dispatched",
		BeforeText: fmt.Sprintf("%s (%s)", normRepo, branchName),
		AfterText:  truncateRunes(objective, 240),
		Decision:   "working",
	})
	return task, nil
}

// AnswerExternalAgentQuery answers a grounded knowledge question from an authenticated MCP or A2A
// peer agent strictly scoped to the caller's user tier, private notes, and Master Book permissions.
func (o *Orchestrator) AnswerExternalAgentQuery(ctx context.Context, callerUserID int64, question string) (string, error) {
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return "", err
	} else if paused {
		return "", policy.ErrSystemPaused
	}
	question = strings.TrimSpace(question)
	if question == "" {
		return "", errors.New("question is required")
	}

	user, ok := o.wl.LookupUser(callerUserID)
	if !ok && o.store != nil {
		if du, found, err := o.store.GetDynamicUser(ctx, callerUserID); err == nil && found {
			user = config.User{
				TelegramID:  du.TelegramID,
				Handle:      du.Handle,
				DisplayName: du.DisplayName,
				Emails:      []string{du.Email},
				Tier:        config.Tier(du.Tier),
				Timezone:    du.Timezone,
			}
			ok = true
		}
	}
	if !ok {
		return "", errors.New("caller user is not authorized")
	}
	if user.Tier == config.TierNeverDM {
		return "", policy.ErrUserNeverDM
	}

	if answer, used := o.answerDMWithAgentLoop(ctx, user, question, ""); used && strings.TrimSpace(answer) != "" {
		return stripTelegramHTMLForEmail(answer), nil
	}

	// Deterministic offline fallback grounded strictly in Master Book + caller-accessible private notes.
	var parts []string
	if book := o.bookForScout(); book != nil {
		if hits, err := book.Search(ctx, question); err == nil && strings.TrimSpace(hits) != "" {
			parts = append(parts, "Master Book matches:\n"+truncateRunes(strings.TrimSpace(hits), 1500))
		}
	}
	if o.store != nil {
		if notes, err := o.store.ListPrivateNotesForUser(ctx, callerUserID, user.Tier == config.TierPilotAdmin, 5); err == nil && len(notes) > 0 {
			var nb strings.Builder
			nb.WriteString("Accessible working notes:")
			for _, n := range notes {
				fmt.Fprintf(&nb, "\n- [%s] %s", n.Sensitivity, truncateRunes(strings.TrimSpace(n.Content), 240))
			}
			parts = append(parts, nb.String())
		}
	}
	if len(parts) == 0 {
		return "No matching Master Book passages or working notes found for that query.", nil
	}
	return strings.Join(parts, "\n\n"), nil
}
