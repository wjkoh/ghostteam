package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/store"
)

func (o *Orchestrator) activeEvalModel() string {
	if o != nil && o.modelCatalog != nil {
		if m := strings.TrimSpace(o.modelCatalog.ActiveModel()); m != "" {
			return m
		}
	}
	return "gemini-4-neon"
}

// recordGoldenPRMergeEval scrubs and persists a verified golden benchmark task when a human merges a PR.
// ScrubEvalText runs strictly BEFORE truncation so PEM private key footers or secrets cannot slip past regex guards.
func (o *Orchestrator) recordGoldenPRMergeEval(ctx context.Context, repoSlug string, prNum int, prTitle, prBody string, diffPaths []string, now time.Time) {
	if o == nil || o.store == nil || repoSlug == "" || prNum <= 0 {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cleanTitle := truncateRunes(store.ScrubEvalText(prTitle), 200)
	cleanBody := truncateRunes(store.ScrubEvalText(prBody), 1200)

	var instruction strings.Builder
	fmt.Fprintf(&instruction, "Repository %s: %s", repoSlug, cleanTitle)
	if cleanBody != "" {
		fmt.Fprintf(&instruction, "\n\n%s", cleanBody)
	}
	outcomeSummary := fmt.Sprintf("PR %s#%d merged after CI and 3-persona review", repoSlug, prNum)
	if len(diffPaths) > 0 {
		limit := len(diffPaths)
		if limit > 8 {
			limit = 8
		}
		outcomeSummary += fmt.Sprintf(" (files: %s)", strings.Join(diffPaths[:limit], ", "))
	}

	task := store.GoldenEvalTask{
		TaskID:           fmt.Sprintf("pr_merge:%s#%d", strings.ToLower(strings.TrimSpace(repoSlug)), prNum),
		Category:         "pr_merge",
		Instruction:      instruction.String(),
		ExpectedTools:    []string{"read_github_repo_file", "dispatch_sandbox_agent"},
		ReferenceOutcome: outcomeSummary,
		BaselineModel:    o.activeEvalModel(),
		Outcome:          "pass",
		CreatedAt:        now.UTC(),
	}
	if err := o.store.UpsertGoldenEvalTask(ctx, task); err != nil {
		o.log.Warn("failed to record golden pr_merge eval task", "task_id", task.TaskID, "err", err)
	}
}

// recordGoldenInboxEval scrubs and persists a verified golden benchmark task when an inbox workflow completes cleanly.
// ScrubEvalText runs strictly BEFORE truncation so PEM private keys or JSON secrets are always redacted.
func (o *Orchestrator) recordGoldenInboxEval(ctx context.Context, goal store.Goal, summary string, toolsUsed []string, latencyMS int64, now time.Time) {
	if o == nil || o.store == nil || strings.TrimSpace(goal.ID) == "" {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cleanTitle := truncateRunes(store.ScrubEvalText(goal.Title), 200)
	cleanDesc := truncateRunes(store.ScrubEvalText(goal.Description), 1200)
	cleanSummary := truncateRunes(store.ScrubEvalText(summary), 1200)

	instruction := cleanTitle
	if cleanDesc != "" {
		instruction += "\n\n" + cleanDesc
	}
	task := store.GoldenEvalTask{
		TaskID:            "inbox_goal:" + strings.TrimSpace(goal.ID),
		Category:          "inbox_workflow",
		Instruction:       instruction,
		ExpectedTools:     toolsUsed,
		ReferenceOutcome:  cleanSummary,
		BaselineModel:     o.activeEvalModel(),
		BaselineLatencyMS: latencyMS,
		Outcome:           "pass",
		CreatedAt:         now.UTC(),
	}
	if err := o.store.UpsertGoldenEvalTask(ctx, task); err != nil {
		o.log.Warn("failed to record golden inbox eval task", "task_id", task.TaskID, "err", err)
	}
}
