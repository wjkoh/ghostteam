package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
)

type meetingJoinMeta struct {
	MeetingURL  string `json:"meeting_url"`
	RequestedBy int64  `json:"requested_by"`
}

func (o *Orchestrator) handleRunWorkerCommand(ctx context.Context, admin config.User, text string) error {
	if o.cloudrun == nil {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   "Cloud Run Job worker is not configured (set CLOUDRUN_JOB_NAME).",
		}, nil)
		return err
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return err
	} else if paused {
		return policy.ErrSystemPaused
	}
	parts := strings.Fields(strings.TrimSpace(text))
	kind := "ping"
	payloadJSON := "{}"
	if len(parts) >= 2 {
		kind = strings.ToLower(strings.TrimSpace(parts[1]))
	}
	if kind == "web_snapshot" && len(parts) >= 3 {
		b, _ := json.Marshal(map[string]string{"url": strings.TrimSpace(parts[2])})
		payloadJSON = string(b)
	}
	if (kind == "agent" || kind == "agent_task") && len(parts) >= 3 {
		kind = "agent_task"
		objective := strings.TrimSpace(strings.Join(parts[2:], " "))
		b, _ := json.Marshal(map[string]any{
			"objective": objective,
			"max_turns": 20,
		})
		payloadJSON = string(b)
	}
	exec, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		Kind:        kind,
		PayloadJSON: payloadJSON,
	})
	if err != nil {
		_, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   fmt.Sprintf("Cloud Run dispatch failed: %v", err),
		}, nil)
		return sErr
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   admin.TelegramID,
		EventType: "cloudrun_job_dispatched",
		AfterText: fmt.Sprintf("kind=%s exec=%s result=%s", exec.Kind, exec.Name, exec.ResultGCSURI),
		Decision:  "dispatched",
	})
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID:    admin.TelegramID,
		Kind:      policy.KindAdminControl,
		Text:      fmt.Sprintf("<b>Cloud Run Worker Dispatched</b>\n• Kind: <code>%s</code>\n• Task: <code>%s</code>\n• Execution: <code>%s</code>", html.EscapeString(exec.Kind), html.EscapeString(exec.TaskID), html.EscapeString(exec.Name)),
		ParseMode: "HTML",
	}, nil)
	return err
}

// handleSelfImproveCommand launches a PR-first Cloud Run coding sandbox targeting GhostBook or GhostTeam
// with strict guardrails: feature branch only, mandatory go vet + go test -race, zero PII, and no direct pushes to main.
func (o *Orchestrator) handleSelfImproveCommand(ctx context.Context, admin config.User, text string) error {
	if o.cloudrun == nil {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   "Self-improvement sandbox is not configured (set CLOUDRUN_JOB_NAME).",
		}, nil)
		return err
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return err
	} else if paused {
		return policy.ErrSystemPaused
	}
	parts := strings.Fields(strings.TrimSpace(text))
	if len(parts) < 3 {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   "Usage: /improve <owner/repo> <sanitized engineering task>",
		}, nil)
		return err
	}
	repo := normalizeRepoSlug(parts[1])
	if repo == "" || (!o.isAllowedSelfImproveRepo(repo) && !o.isAllowedGitHubIssueRepo(repo)) {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   fmt.Sprintf("Repository %q is not allowlisted in self_improve_repos or github_issue_repos.", strings.TrimSpace(parts[1])),
		}, nil)
		return err
	}
	taskDesc := strings.TrimSpace(strings.Join(parts[2:], " "))
	objective := fmt.Sprintf(
		"PR-FIRST SELF-IMPROVEMENT TASK for GitHub repository %s.\n"+
			"Objective: %s\n\n"+
			"Mandatory guardrails:\n"+
			"1. Clone https://github.com/%s.git into /workspace/repo on a new feature branch (agent/improve-...). NEVER push directly to main.\n"+
			"2. Implement minimal, idiomatic Go changes plus deterministic unit tests.\n"+
			"3. Run `gofmt -l .`, `go vet ./...`, and `go test -race -count=1 ./...` and confirm 100%% pass.\n"+
			"4. ZERO PII OR SECRETS: Verify no real private organization names, personal emails, Telegram IDs, or credentials exist in git diff.\n"+
			"5. NEVER weaken internal/policy or secret-handling guardrails.\n"+
			"6. If GITHUB_TOKEN is set in the environment, push the feature branch and open a Draft GitHub Pull Request (\"draft\": true) via the GitHub REST API so GhostTeam promotes it to Ready for Review only after CI and blind review pass (NEVER merge); otherwise save the verified `git diff` summary in the final report for human review.\n\n%s",
		repo, taskDesc, repo, o.prAuthorshipAndBodyRules(),
	)
	payloadBytes, _ := json.Marshal(map[string]any{
		"objective": objective,
		"repo":      repo,
		"mode":      "self_improve_pr",
		"max_turns": 25,
	})
	exec, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		Kind:        "agent_task",
		PayloadJSON: string(payloadBytes),
	})
	if err != nil {
		_, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   fmt.Sprintf("Self-improve dispatch failed: %v", err),
		}, nil)
		return sErr
	}
	o.trackCloudRunPRJob(ctx, exec, repo, truncateRunes(taskDesc, 100), "", time.Now().UTC())
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   admin.TelegramID,
		EventType: "self_improve_dispatched",
		AfterText: fmt.Sprintf("repo=%s exec=%s task=%s", repo, exec.Name, truncateRunes(taskDesc, 200)),
		Decision:  "dispatched_pr_sandbox",
	})
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID:    admin.TelegramID,
		Kind:      policy.KindAdminControl,
		Text:      fmt.Sprintf("<b>Self-Improvement Sandbox Dispatched</b>\n• Repo: <code>%s</code>\n• Mode: PR-first (never pushes to main)\n• Execution: <code>%s</code>", html.EscapeString(repo), html.EscapeString(exec.Name)),
		ParseMode: "HTML",
	}, nil)
	return err
}

// handleDevCommand submits a human-triggered PR engineering task via SubmitDevTask,
// enforcing /pause, self_improve_repos allowlist, and full dev_tasks tracking.
func (o *Orchestrator) handleDevCommand(ctx context.Context, admin config.User, text string) error {
	parts := strings.Fields(strings.TrimSpace(text))
	if len(parts) < 3 {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   "Usage: /dev <owner/repo> <engineering objective>",
		}, nil)
		return err
	}
	repo := strings.TrimSpace(parts[1])
	objective := strings.TrimSpace(strings.Join(parts[2:], " "))
	task, err := o.SubmitDevTask(ctx, admin.TelegramID, repo, objective)
	if err != nil {
		_, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   fmt.Sprintf("Dev task rejected: %v", err),
		}, nil)
		return sErr
	}
	msg := fmt.Sprintf("<b>Dev Task Dispatched</b>\n• Task: <code>%s</code>\n• Repo: <code>%s</code>\n• Status: <code>%s</code>\n• Objective: %s",
		html.EscapeString(task.ID), html.EscapeString(task.Repo), html.EscapeString(task.Status), html.EscapeString(truncateRunes(task.Objective, 220)))
	if task.ExecutionName != "" {
		msg += fmt.Sprintf("\n• Execution: <code>%s</code>", html.EscapeString(task.ExecutionName))
	}
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID:    admin.TelegramID,
		Kind:      policy.KindAdminControl,
		Text:      msg,
		ParseMode: "HTML",
	}, nil)
	return err
}

func (o *Orchestrator) handleAskCommand(ctx context.Context, admin config.User, text string) error {
	parts := strings.Fields(strings.TrimSpace(text))
	if len(parts) < 2 {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   "Usage: /ask <ticket_id>",
		}, nil)
		return err
	}
	t, err := o.store.GetTicket(ctx, parts[1])
	if err != nil {
		_, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   fmt.Sprintf("Ticket %s not found.", parts[1]),
		}, nil)
		return sErr
	}
	if len(t.Owners) == 0 {
		_, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   fmt.Sprintf("Ticket %s has no configured owner.", t.ID),
		}, nil)
		return sErr
	}
	status, err := o.DispatchGapQuestion(ctx, t.ID, t.Owners[0])
	if err != nil {
		_, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: admin.TelegramID,
			Kind:   policy.KindAdminControl,
			Text:   fmt.Sprintf("Dispatch %s blocked: %v", t.ID, err),
		}, nil)
		return sErr
	}
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID: admin.TelegramID,
		Kind:   policy.KindAdminControl,
		Text:   fmt.Sprintf("Dispatched %s -> %s", t.ID, status),
	}, nil)
	return err
}

func (o *Orchestrator) handleJoinMeetingCommand(ctx context.Context, user config.User, text string) error {
	if o.recall == nil {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   "Meeting bot integration is not configured.",
		}, nil)
		return err
	}
	parts := strings.Fields(strings.TrimSpace(text))
	if len(parts) < 2 {
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   "Usage: /join https://meet.google.com/...",
		}, nil)
		return err
	}
	meetingURL, err := recall.ValidateMeetingURL(parts[1])
	if err != nil {
		_, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   "Unsupported meeting URL. Use a Google Meet, Zoom, or Teams HTTPS link.",
		}, nil)
		return sErr
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return err
	} else if paused {
		return policy.ErrSystemPaused
	}

	if user.Tier != config.TierPilotAdmin {
		metaBytes, _ := json.Marshal(meetingJoinMeta{
			MeetingURL:  meetingURL,
			RequestedBy: user.TelegramID,
		})
		aprID, err := o.store.CreateApproval(ctx, store.Approval{
			Kind:         "meeting_join",
			TargetUserID: user.TelegramID,
			Body:         fmt.Sprintf("%s requested silent bot join: %s", user.DisplayName, meetingURL),
			MetadataJSON: string(metaBytes),
		})
		if err != nil {
			return err
		}
		o.notifyAdminsApproval(ctx, aprID, "Meeting Bot Join", fmt.Sprintf("%s -> %s", user.DisplayName, meetingURL))
		_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   "Queued for pilot admin approval before joining the meeting.",
		}, nil)
		return err
	}

	bot, err := o.recall.CreateBot(ctx, recall.BotRequest{
		MeetingURL:   meetingURL,
		CaptureVideo: o.wl != nil && o.wl.EnableMeetingVideoScreenshots,
		Metadata: map[string]string{
			"team_id":      o.wl.TeamID,
			"requested_by": fmt.Sprintf("%d", user.TelegramID),
		},
	})
	if err != nil {
		return err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   user.TelegramID,
		EventType: "meeting_bot_launched",
		AfterText: fmt.Sprintf("bot_id=%s url=%s", bot.ID, meetingURL),
		Decision:  "launched",
	})
	_, err = o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID: user.TelegramID,
		Kind:   policy.KindAdminControl,
		Text:   truncateRunes(fmt.Sprintf("Silent meeting bot launched (id=%s).", bot.ID), o.wl.MaxTelegramChars),
	}, nil)
	return err
}

func (o *Orchestrator) executeMeetingJoinApproval(ctx context.Context, apr store.Approval, adminID int64) error {
	if o.recall == nil {
		return recall.ErrNotConfigured
	}
	var meta meetingJoinMeta
	if err := json.Unmarshal([]byte(apr.MetadataJSON), &meta); err != nil {
		return err
	}
	bot, err := o.recall.CreateBot(ctx, recall.BotRequest{
		MeetingURL:   meta.MeetingURL,
		CaptureVideo: o.wl != nil && o.wl.EnableMeetingVideoScreenshots,
		Metadata: map[string]string{
			"team_id":      o.wl.TeamID,
			"requested_by": fmt.Sprintf("%d", meta.RequestedBy),
			"approved_by":  fmt.Sprintf("%d", adminID),
		},
	})
	if err != nil {
		return err
	}
	_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
		ActorID:   adminID,
		EventType: "meeting_bot_launched",
		AfterText: fmt.Sprintf("bot_id=%s url=%s", bot.ID, meta.MeetingURL),
		Decision:  "approved_and_launched",
	})
	if meta.RequestedBy > 0 {
		_, _ = o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: meta.RequestedBy,
			Kind:   policy.KindDirectReply,
			Text:   truncateRunes(fmt.Sprintf("Approved. Silent meeting bot joining (id=%s).", bot.ID), o.wl.MaxTelegramChars),
		}, nil)
	}
	return nil
}
