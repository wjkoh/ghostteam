package orchestrator

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakePreviewCloudRun struct {
	*fakeDevTaskCloudRun
	deployed []cloudrun.PRPreviewRequest
	cleaned  []cloudrun.PRPreviewCleanupRequest
}

func (f *fakePreviewCloudRun) DeployPRPreview(_ context.Context, req cloudrun.PRPreviewRequest) (cloudrun.PRPreviewResult, error) {
	f.deployed = append(f.deployed, req)
	return cloudrun.PRPreviewResult{
		Tag:          cloudrun.PreviewTagName(req.PRNumber),
		RevisionName: "book-pr-preview-pr-2-abcdef1",
		Image:        req.ArtifactRepo + "/book-pr-preview:pr-2-abcdef1",
		URL:          "https://pr-2---book-pr-preview-xyz-uw.a.run.app",
	}, nil
}

func (f *fakePreviewCloudRun) RemovePRPreviewTag(_ context.Context, req cloudrun.PRPreviewCleanupRequest) error {
	f.cleaned = append(f.cleaned, req)
	return nil
}

func TestPRPreviewUIPathFilterDeployAndCleanup(t *testing.T) {
	t.Parallel()

	backendDiff := "diff --git a/internal/store/sqlite.go b/internal/store/sqlite.go\n+func noop() {}\n"
	uiDiff := "diff --git a/internal/renderer/templates/graph.html b/internal/renderer/templates/graph.html\n+<canvas id=\"graph\"></canvas>\n"
	if MatchesPreviewUIPaths(backendDiff, nil) {
		t.Fatalf("backend-only diff must not trigger UI preview")
	}
	if !MatchesPreviewUIPaths(uiDiff, nil) {
		t.Fatalf("template diff must trigger UI preview")
	}

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.PRPreviewConfigs = []config.PRPreviewConfig{
		{
			Repo:            "acme/ghostbook",
			CloudRunService: "ghostbook-pr-preview",
			ArtifactRepo:    "us-west1-docker.pkg.dev/acme-proj/repo",
			Public:          true,
			PreviewRoutes:   []string{"/", "/graph"},
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	gh := newFakeGitHubIssueClient()
	cr := &fakePreviewCloudRun{fakeDevTaskCloudRun: &fakeDevTaskCloudRun{results: map[string][]byte{}}}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		PRGitHub:  gh,
		CloudRun:  cr,
	})

	item := trackedPRReview{
		Repo:     "acme/ghostbook",
		Owner:    "acme",
		RepoName: "ghostbook",
		PRNumber: 2,
		Branch:   "agent/dev-2",
	}
	snap := builder.PRSnapshot{
		Owner:   "acme",
		Repo:    "ghostbook",
		Number:  2,
		HeadRef: "agent/dev-2",
		HeadSHA: "abcdef1234567890",
	}

	// Backend diff skips preview cleanly.
	if _, ok := orch.maybeDeployPRPreview(context.Background(), item, snap, backendDiff); ok || len(cr.deployed) != 0 {
		t.Fatalf("expected backend diff to skip preview deploy")
	}

	// UI diff deploys preview and posts Live Preview comment.
	url, ok := orch.maybeDeployPRPreview(context.Background(), item, snap, uiDiff)
	if !ok || url != "https://pr-2---book-pr-preview-xyz-uw.a.run.app" || len(cr.deployed) != 1 {
		t.Fatalf("expected UI diff preview deployed, got ok=%v url=%q deployed=%d", ok, url, len(cr.deployed))
	}
	if len(gh.issueComments[2]) != 1 || !strings.Contains(gh.issueComments[2][0], "Live PR Preview Ready") || !strings.Contains(gh.issueComments[2][0], "/graph") {
		t.Fatalf("expected live preview comment with /graph quick link, got %+v", gh.issueComments[2])
	}

	// Same SHA is idempotent (no duplicate deploy).
	if _, ok := orch.maybeDeployPRPreview(context.Background(), item, snap, uiDiff); ok || len(cr.deployed) != 1 {
		t.Fatalf("expected same HeadSHA to skip duplicate preview deploy")
	}

	// Cleanup removes tag on close/merge.
	orch.cleanupPRPreviewIfConfigured(context.Background(), "acme/ghostbook", 2)
	if len(cr.cleaned) != 1 || cr.cleaned[0].PRNumber != 2 {
		t.Fatalf("expected pr-2 tag cleaned up, got %+v", cr.cleaned)
	}
}
