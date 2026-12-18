package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
)

const (
	prPreviewDeployedSHAPrefix = "pr_preview_sha:"
	prPreviewCommentMarker     = "<!-- ghostteam-pr-preview -->"
)

var defaultPreviewUIPathIndicators = []string{
	"internal/renderer/",
	"internal/server/",
	"internal/web/",
	"internal/engine/demo.go",
	"web/",
	"frontend/",
	".html",
	".css",
	".js",
	".tsx",
	".jsx",
	".svg",
}

func (o *Orchestrator) prPreviewClient() PRPreviewClient {
	if o == nil || o.cloudrun == nil {
		return nil
	}
	p, ok := o.cloudrun.(PRPreviewClient)
	if !ok {
		return nil
	}
	return p
}

func (o *Orchestrator) prPreviewConfigForRepo(repo string) (config.PRPreviewConfig, bool) {
	if o == nil || o.wl == nil {
		return config.PRPreviewConfig{}, false
	}
	norm := normalizeRepoSlug(repo)
	if norm == "" {
		return config.PRPreviewConfig{}, false
	}
	for _, cfg := range o.wl.PRPreviewConfigs {
		if strings.EqualFold(normalizeRepoSlug(cfg.Repo), norm) &&
			strings.TrimSpace(cfg.CloudRunService) != "" &&
			strings.TrimSpace(cfg.ArtifactRepo) != "" {
			return cfg, true
		}
	}
	return config.PRPreviewConfig{}, false
}

// MatchesPreviewUIPaths checks whether a unified git diff touches any UI, template, static asset,
// or configured path prefix so pure backend PRs skip ephemeral preview builds.
func MatchesPreviewUIPaths(rawDiff string, configuredPrefixes []string) bool {
	if !strings.Contains(rawDiff, "diff --git ") {
		return false
	}
	indicators := configuredPrefixes
	if len(indicators) == 0 {
		indicators = defaultPreviewUIPathIndicators
	}
	parts := strings.Split(rawDiff, "diff --git ")
	for _, sec := range parts[1:] {
		firstLine, _, _ := strings.Cut(sec, "\n")
		fields := strings.Fields(firstLine)
		if len(fields) < 2 {
			continue
		}
		filePath := strings.ToLower(strings.TrimPrefix(fields[1], "b/"))
		for _, ind := range indicators {
			clean := strings.ToLower(strings.TrimSpace(ind))
			if clean == "" {
				continue
			}
			if strings.HasPrefix(clean, ".") {
				if strings.HasSuffix(filePath, clean) {
					return true
				}
			} else if strings.HasPrefix(filePath, clean) || strings.Contains(filePath, "/"+clean) {
				return true
			}
		}
	}
	return false
}

// maybeDeployPRPreview deploys or refreshes an isolated Cloud Run tagged preview (`pr-<N>`)
// when a PR touches UI paths for a repo configured in whitelist.pr_preview_configs.
func (o *Orchestrator) maybeDeployPRPreview(ctx context.Context, item trackedPRReview, snap builder.PRSnapshot, rawDiff string) (string, bool) {
	previewer := o.prPreviewClient()
	if previewer == nil {
		return "", false
	}
	cfg, ok := o.prPreviewConfigForRepo(item.Repo)
	if !ok {
		return "", false
	}
	if !MatchesPreviewUIPaths(rawDiff, cfg.UIPathPrefixes) {
		return "", false
	}
	headSHA := strings.TrimSpace(snap.HeadSHA)
	if headSHA == "" {
		return "", false
	}
	dedupKey := fmt.Sprintf("%s%s#%d", prPreviewDeployedSHAPrefix, strings.ToLower(item.Repo), item.PRNumber)
	if prevSHA, exists, _ := o.store.GetRuntimeValue(ctx, dedupKey); exists && prevSHA == headSHA {
		return "", false
	}
	branch := strings.TrimSpace(snap.HeadRef)
	if branch == "" {
		branch = strings.TrimSpace(item.Branch)
	}
	res, err := previewer.DeployPRPreview(ctx, cloudrun.PRPreviewRequest{
		Repo:            item.Repo,
		PRNumber:        item.PRNumber,
		Branch:          branch,
		HeadSHA:         headSHA,
		CloudRunService: cfg.CloudRunService,
		GCPProject:      cfg.GCPProject,
		Region:          cfg.Region,
		ArtifactRepo:    cfg.ArtifactRepo,
		Public:          cfg.Public,
		ContainerPort:   cfg.ContainerPort,
		ContainerArgs:   cfg.ContainerArgs,
	})
	if err != nil {
		o.log.Warn("pr preview deployment failed", "repo", item.Repo, "pr", item.PRNumber, "err", err)
		return "", false
	}
	_ = o.store.SetRuntimeValue(ctx, dedupKey, headSHA)

	if o.prGitHub != nil && strings.TrimSpace(res.URL) != "" {
		shortSHA := headSHA
		if len(shortSHA) > 7 {
			shortSHA = shortSHA[:7]
		}
		var b strings.Builder
		fmt.Fprintf(&b, "### Live PR Preview Ready\n\n")
		fmt.Fprintf(&b, "- **Preview URL:** %s\n", res.URL)
		if len(cfg.PreviewRoutes) > 0 {
			var links []string
			for _, rt := range cfg.PreviewRoutes {
				cleanRt := "/" + strings.TrimLeft(strings.TrimSpace(rt), "/")
				links = append(links, fmt.Sprintf("[`%s`](%s%s)", cleanRt, res.URL, cleanRt))
			}
			fmt.Fprintf(&b, "- **Quick Links:** %s\n", strings.Join(links, " | "))
		}
		fmt.Fprintf(&b, "- **Commit & Revision:** `%s` (`%s`, scales to zero when idle and auto-removed when this PR closes)\n\n%s",
			shortSHA, res.RevisionName, prPreviewCommentMarker)
		if pErr := o.prGitHub.PostIssueComment(ctx, item.Owner, item.RepoName, item.PRNumber, b.String()); pErr != nil {
			o.log.Warn("failed posting live PR preview comment", "repo", item.Repo, "pr", item.PRNumber, "err", pErr)
		}
	}
	o.log.Info("pr preview deployed", "repo", item.Repo, "pr", item.PRNumber, "tag", res.Tag, "url", res.URL)
	return res.URL, true
}

// cleanupPRPreviewIfConfigured removes the `pr-<N>` traffic tag when a PR merges or closes.
func (o *Orchestrator) cleanupPRPreviewIfConfigured(ctx context.Context, repo string, prNumber int) {
	previewer := o.prPreviewClient()
	if previewer == nil || prNumber <= 0 {
		return
	}
	cfg, ok := o.prPreviewConfigForRepo(repo)
	if !ok {
		return
	}
	cleanCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := previewer.RemovePRPreviewTag(cleanCtx, cloudrun.PRPreviewCleanupRequest{
		PRNumber:        prNumber,
		CloudRunService: cfg.CloudRunService,
		GCPProject:      cfg.GCPProject,
		Region:          cfg.Region,
	}); err != nil {
		o.log.Warn("pr preview tag cleanup failed", "repo", repo, "pr", prNumber, "err", err)
		return
	}
	o.log.Info("pr preview tag removed on PR close", "repo", repo, "pr", prNumber, "service", cfg.CloudRunService)
}
