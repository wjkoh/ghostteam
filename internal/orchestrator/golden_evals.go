package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/store"
)

func (o *Orchestrator) activeModelID() string {
	if o != nil && o.modelCatalog != nil {
		if m := strings.TrimSpace(o.modelCatalog.ActiveModel()); m != "" {
			return m
		}
	}
	return "unknown"
}

// recordGoldenPRMergeEval persists a scrubbed golden evaluation record when an autonomous PR
// is merged by a human without revert.
func (o *Orchestrator) recordGoldenPRMergeEval(
	ctx context.Context,
	repo string,
	prNumber int,
	prTitle string,
	prBody string,
	summary string,
	enqueuedAt time.Time,
	now time.Time,
) {
	if o == nil || o.store == nil || prNumber <= 0 {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var latencyMS int64
	if !enqueuedAt.IsZero() && now.After(enqueuedAt) {
		latencyMS = now.Sub(enqueuedAt).Milliseconds()
	}

	var inst strings.Builder
	if t := strings.TrimSpace(prTitle); t != "" {
		inst.WriteString(t)
	}
	detail := strings.TrimSpace(summary)
	if detail == "" {
		detail = strings.TrimSpace(prBody)
	}
	if detail != "" {
		if inst.Len() > 0 {
			inst.WriteString("\n\n")
		}
		inst.WriteString(truncateRunes(detail, 1200))
	}

	taskID := fmt.Sprintf("pr:%s:%d", strings.ToLower(strings.TrimSpace(repo)), prNumber)
	outcome := fmt.Sprintf("merged: %s", truncateRunes(strings.TrimSpace(prTitle), 240))
	_, err := o.store.SaveGoldenEvalTask(ctx, store.GoldenEvalTask{
		TaskID:            taskID,
		Category:          "autonomous_pr",
		Instruction:       inst.String(),
		ExpectedTools:     []string{"read_github_repo_file", "run_tests", "submit_pr"},
		ReferenceOutcome:  outcome,
		BaselineModel:     o.activeModelID(),
		BaselineLatencyMS: latencyMS,
		PassOutcome:       true,
		SourceRef:         taskID,
		CreatedAt:         now.UTC(),
	})
	if err != nil && o.log != nil {
		o.log.Warn("golden eval capture failed for merged PR", "repo", repo, "pr", prNumber, "err", err)
	}
}

// recordGoldenInboxEval persists a scrubbed golden evaluation record when an inbox or
// compilation workflow completes cleanly.
func (o *Orchestrator) recordGoldenInboxEval(
	ctx context.Context,
	goal store.Goal,
	tools []string,
	outcome string,
	latencyMS int64,
	now time.Time,
) {
	if o == nil || o.store == nil || strings.TrimSpace(goal.ID) == "" {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cleanTitle := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(goal.Title), "[inbox]"))
	var inst strings.Builder
	if cleanTitle != "" {
		inst.WriteString(cleanTitle)
	}
	if desc := strings.TrimSpace(goal.Description); desc != "" {
		if inst.Len() > 0 {
			inst.WriteString("\n\n")
		}
		inst.WriteString(truncateRunes(desc, 1200))
	}
	taskID := fmt.Sprintf("inbox:%s", strings.TrimSpace(goal.ID))
	_, err := o.store.SaveGoldenEvalTask(ctx, store.GoldenEvalTask{
		TaskID:            taskID,
		Category:          "inbox_workflow",
		Instruction:       inst.String(),
		ExpectedTools:     tools,
		ReferenceOutcome:  truncateRunes(strings.TrimSpace(outcome), 400),
		BaselineModel:     o.activeModelID(),
		BaselineLatencyMS: latencyMS,
		PassOutcome:       true,
		SourceRef:         strings.TrimSpace(goal.SourceRef),
		CreatedAt:         now.UTC(),
	})
	if err != nil && o.log != nil {
		o.log.Warn("golden eval capture failed for inbox workflow", "goal_id", goal.ID, "err", err)
	}
}
