package orchestrator

import (
	"context"
	"fmt"
	"strings"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type GuardianResult struct {
	CommitsInspected int
	ConflictsHalted  int
	ResolvedTickets  int
	PromotedGoals    int
	SyncedPatches    int
}

// RunBookGuardian polls GhostBook list_recent_changes (zero LLM cost when idle) and inspects any new human commits
// to catch invariant contradictions, auto-close answered /board gaps, propose cross-chapter syncs, and promote
// high-leverage ideas into concrete next tasks for Scout, Builder, Compiler, and Coordinator sub-agents.
func (o *Orchestrator) RunBookGuardian(ctx context.Context) (GuardianResult, error) {
	var res GuardianResult
	book := o.bookForScout()
	if book == nil {
		return res, nil
	}
	watcher, ok := book.(ghostbook.BookWatcher)
	if !ok {
		return res, nil
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return res, err
	} else if paused {
		return res, policy.ErrSystemPaused
	}

	commits, err := watcher.ListRecentChanges(ctx, 20)
	if err != nil || len(commits) == 0 {
		return res, err
	}
	latestSHA := strings.TrimSpace(commits[0].FullSHA)
	if latestSHA == "" {
		latestSHA = strings.TrimSpace(commits[0].CommitSHA)
	}
	if latestSHA == "" {
		return res, nil
	}

	lastSeen, seenExists, err := o.store.GetRuntimeValue(ctx, "last_seen_book_sha")
	if err != nil {
		return res, err
	}
	// First bootstrap records the head SHA without replaying historical commits.
	if !seenExists || strings.TrimSpace(lastSeen) == "" {
		_ = o.store.SetRuntimeValue(ctx, "last_seen_book_sha", latestSHA)
		return res, nil
	}
	if strings.EqualFold(strings.TrimSpace(lastSeen), latestSHA) {
		return res, nil
	}

	// Collect all unseen commits until lastSeen, reverse to chronological oldest-first,
	// and process up to 5 per tick while advancing last_seen_book_sha only to the last commit processed
	// so bursts of 6+ human commits drain completely on subsequent ticks without silent skips.
	var unseen []ghostbook.CommitSummary
	for _, c := range commits {
		sha := strings.TrimSpace(c.FullSHA)
		if sha == "" {
			sha = strings.TrimSpace(c.CommitSHA)
		}
		if strings.EqualFold(sha, strings.TrimSpace(lastSeen)) {
			break
		}
		unseen = append(unseen, c)
	}
	if len(unseen) == 0 {
		_ = o.store.SetRuntimeValue(ctx, "last_seen_book_sha", latestSHA)
		return res, nil
	}
	// Reverse to process chronologically (oldest unseen first).
	for i, j := 0, len(unseen)-1; i < j; i, j = i+1, j-1 {
		unseen[i], unseen[j] = unseen[j], unseen[i]
	}
	const maxCommitsPerTick = 5
	batch := unseen
	if len(batch) > maxCommitsPerTick {
		batch = batch[:maxCommitsPerTick]
	}

	lastProcessedSHA := ""
	for _, c := range batch {
		fullOrShort := strings.TrimSpace(c.FullSHA)
		if fullOrShort == "" {
			fullOrShort = strings.TrimSpace(c.CommitSHA)
		}
		if fullOrShort != "" {
			lastProcessedSHA = fullOrShort
		}
		// Prevent self-editing loops: skip commits authored by this agent.
		if strings.EqualFold(strings.TrimSpace(c.AuthorEmail), strings.TrimSpace(o.wl.EmailAddress)) ||
			strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.CommitMessage)), "ghostteam") {
			continue
		}
		sha := strings.TrimSpace(c.CommitSHA)
		if sha == "" {
			sha = strings.TrimSpace(c.FullSHA)
		}
		diff, dErr := watcher.GetCommitDiff(ctx, sha)
		if dErr != nil || strings.TrimSpace(diff) == "" {
			continue
		}
		res.CommitsInspected++

		chapters := strings.Join(c.FilesChanged, ", ")
		check, gErr := o.gate.CheckContradiction(ctx, chapters, diff)
		if gErr == nil && check.Conflict {
			_ = o.escalateConflict(ctx, config.User{DisplayName: "Master Book Guardian (" + c.AuthorName + ")"}, "", truncateRunes(diff, 800), check.Reason)
			res.ConflictsHalted++
			continue
		}

		rawContent := fmt.Sprintf("Author: %s <%s>\nCommit: %s (%s)\nFiles: %s\n\nUnified Diff:\n%s",
			c.AuthorName, c.AuthorEmail, sha, c.CommitMessage, chapters, truncateRunes(diff, 14000))
		cRes, cErr := o.CompileAndApply(ctx, "master_book_change", sha, 0, c.CommitMessage, rawContent)
		if cErr != nil {
			o.log.Warn("book guardian compile failed", "commit", sha, "err", cErr)
			continue
		}
		res.ResolvedTickets += cRes.ResolvedTickets
		res.PromotedGoals += cRes.NewGoals
		res.SyncedPatches += cRes.AutoPatched + cRes.QueuedPatches

		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			EventType:  "book_guardian_commit",
			BeforeText: fmt.Sprintf("%s by %s (%s)", sha, c.AuthorName, chapters),
			AfterText:  fmt.Sprintf("resolved=%d promoted_goals=%d synced_patches=%d", cRes.ResolvedTickets, cRes.NewGoals, cRes.AutoPatched+cRes.QueuedPatches),
			Decision:   "audited",
		})
		shareLink := o.chapterURL(firstChapterSlug(c.FilesChanged))
		if len(c.FilesChanged) > 1 {
			var extraLinks []string
			for _, f := range c.FilesChanged {
				if u := o.chapterURL(f); u != "" && u != o.wl.GhostbookURL {
					extraLinks = append(extraLinks, u)
				}
			}
			if len(extraLinks) > 0 {
				chapters += "\nRelated chapter URLs: " + strings.Join(extraLinks, ", ")
			}
		}
		o.NotifyInterestedTeammates(ctx, "master_book_change", "book:"+sha,
			fmt.Sprintf("Master Book updated: %s", c.CommitMessage),
			fmt.Sprintf("Author: %s <%s>\nFiles: %s\nChanges:\n%s", c.AuthorName, c.AuthorEmail, chapters, truncateRunes(diff, 1400)),
			shareLink)
	}

	if lastProcessedSHA != "" {
		_ = o.store.SetRuntimeValue(ctx, "last_seen_book_sha", lastProcessedSHA)
	} else {
		_ = o.store.SetRuntimeValue(ctx, "last_seen_book_sha", latestSHA)
	}
	return res, nil
}
