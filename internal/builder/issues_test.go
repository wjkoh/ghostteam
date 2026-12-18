package builder

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPRReviewClientListGetAndCloseIssues(t *testing.T) {
	t.Parallel()

	var gotSince string
	var gotState string
	var patchBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ghostteam/issues":
			gotSince = r.URL.Query().Get("since")
			gotState = r.URL.Query().Get("state")
			_, _ = w.Write([]byte(`[
				{
					"number": 12,
					"html_url": "https://github.com/acme/ghostteam/issues/12",
					"title": "Support GitHub issue ingestion",
					"body": "Ingest repository issues into working memory.",
					"state": "open",
					"created_at": "2026-12-17T10:00:00Z",
					"updated_at": "2026-12-17T12:00:00Z",
					"user": {"login": "alice"},
					"labels": [{"name": "enhancement"}, {"name": "ghostteam"}],
					"assignees": [{"login": "bob"}]
				},
				{
					"number": 13,
					"html_url": "https://github.com/acme/ghostteam/pull/13",
					"title": "Some pull request returned by /issues",
					"state": "open",
					"pull_request": {"url": "https://api.github.com/repos/acme/ghostteam/pulls/13"},
					"user": {"login": "bob"}
				}
			]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ghostteam/issues/12":
			_, _ = w.Write([]byte(`{
				"number": 12,
				"html_url": "https://github.com/acme/ghostteam/issues/12",
				"title": "Support GitHub issue ingestion",
				"body": "Ingest repository issues into working memory.",
				"state": "open",
				"created_at": "2026-12-17T10:00:00Z",
				"updated_at": "2026-12-17T12:00:00Z",
				"user": {"login": "alice"},
				"labels": [{"name": "enhancement"}]
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ghostteam/issues/12/comments":
			_, _ = w.Write([]byte(`[
				{
					"id": 901,
					"body": "Also link the PR and close on merge.",
					"created_at": "2026-12-17T12:15:00Z",
					"user": {"login": "bob"}
				}
			]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ghostteam/issues/13":
			_, _ = w.Write([]byte(`{
				"number": 13,
				"title": "PR masquerading as issue",
				"state": "open",
				"pull_request": {"url": "https://api.github.com/repos/acme/ghostteam/pulls/13"}
			}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/ghostteam/issues/12":
			_ = json.NewDecoder(r.Body).Decode(&patchBody)
			_, _ = w.Write([]byte(`{"number": 12, "state": "closed"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewPRReviewClient("test-token", srv.URL)
	client.SetHTTPClient(srv.Client())

	since := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	issues, err := client.ListIssues(context.Background(), "acme", "ghostteam", "all", since, 10)
	if err != nil {
		t.Fatalf("ListIssues: %v", err)
	}
	if gotState != "all" || gotSince != "2026-12-17T00:00:00Z" {
		t.Fatalf("unexpected query params state=%q since=%q", gotState, gotSince)
	}
	if len(issues) != 1 {
		t.Fatalf("expected 1 standalone issue (PR filtered out), got %d", len(issues))
	}
	if issues[0].Number != 12 || issues[0].Author != "alice" || len(issues[0].Labels) != 2 || len(issues[0].Assignees) != 1 {
		t.Fatalf("unexpected issue snapshot: %+v", issues[0])
	}

	got, err := client.GetIssue(context.Background(), "acme", "ghostteam", 12)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if len(got.Comments) != 1 || got.Comments[0].Author != "bob" || !strings.Contains(got.Comments[0].Body, "close on merge") {
		t.Fatalf("expected issue comments hydrated, got %+v", got.Comments)
	}

	if _, err := client.GetIssue(context.Background(), "acme", "ghostteam", 13); err == nil {
		t.Fatalf("expected GetIssue to reject pull request #13")
	}

	if err := client.CloseIssue(context.Background(), "acme", "ghostteam", 12, "completed"); err != nil {
		t.Fatalf("CloseIssue: %v", err)
	}
	if patchBody["state"] != "closed" || patchBody["state_reason"] != "completed" {
		t.Fatalf("unexpected close payload: %+v", patchBody)
	}
}

func TestPRReviewClientCreateAndLabelIssues(t *testing.T) {
	t.Parallel()

	var createdReq map[string]any
	var addedLabels map[string]any
	var removedPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/ghostteam/issues":
			_ = json.NewDecoder(r.Body).Decode(&createdReq)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{
				"number": 31,
				"html_url": "https://github.com/acme/ghostteam/issues/31",
				"title": "Harden webhook timeout handling",
				"body": "Evidence and plan.",
				"state": "open",
				"labels": [{"name": "agent-proposal"}]
			}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/ghostteam/issues/31/labels":
			_ = json.NewDecoder(r.Body).Decode(&addedLabels)
			_, _ = w.Write([]byte(`[{"name": "agent-proposal"}, {"name": "in-progress"}]`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/repos/acme/ghostteam/issues/31/labels/"):
			removedPath = r.URL.Path
			w.WriteHeader(http.StatusNotFound) // 404 must be treated idempotently as success
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewPRReviewClient("test-token", srv.URL)
	client.SetHTTPClient(srv.Client())

	created, err := client.CreateIssue(context.Background(), "acme", "ghostteam", "Harden webhook timeout handling", "Evidence and plan.", []string{"agent-proposal"})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	if created.Number != 31 || created.URL != "https://github.com/acme/ghostteam/issues/31" {
		t.Fatalf("unexpected created issue: %+v", created)
	}
	if createdReq["title"] != "Harden webhook timeout handling" {
		t.Fatalf("unexpected create payload: %+v", createdReq)
	}

	if err := client.AddIssueLabels(context.Background(), "acme", "ghostteam", 31, []string{"in-progress"}); err != nil {
		t.Fatalf("AddIssueLabels: %v", err)
	}
	if labels, ok := addedLabels["labels"].([]any); !ok || len(labels) != 1 || labels[0] != "in-progress" {
		t.Fatalf("unexpected added labels: %+v", addedLabels)
	}

	if err := client.RemoveIssueLabel(context.Background(), "acme", "ghostteam", 31, "ghostteam"); err != nil {
		t.Fatalf("RemoveIssueLabel (404 idempotent): %v", err)
	}
	if !strings.HasSuffix(removedPath, "/labels/ghostteam") {
		t.Fatalf("unexpected removed path: %s", removedPath)
	}
}

func TestPRReviewClientGetRepoContent(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo-v0/contents":
			_, _ = w.Write([]byte(`[
				{"name": "README.md", "path": "README.md", "type": "file"},
				{"name": "src", "path": "src", "type": "dir"}
			]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo-v0/contents/README.md":
			// base64("Hello Onboarding") = "SGVsbG8gT25ib2FyZGluZw=="
			_, _ = w.Write([]byte(`{
				"path": "README.md",
				"type": "file",
				"encoding": "base64",
				"content": "SGVsbG8gT25ib2FyZGluZw==\n"
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewPRReviewClient("test-token", srv.URL)
	client.SetHTTPClient(srv.Client())

	dir, err := client.GetRepoContent(context.Background(), "acme", "demo-v0", "")
	if err != nil {
		t.Fatalf("GetRepoContent root: %v", err)
	}
	if dir.Kind != "dir" || len(dir.Entries) != 2 || dir.Entries[1] != "src/" {
		t.Fatalf("unexpected directory listing: %+v", dir)
	}

	file, err := client.GetRepoContent(context.Background(), "acme", "demo-v0", "README.md")
	if err != nil {
		t.Fatalf("GetRepoContent file: %v", err)
	}
	if file.Kind != "file" || file.Content != "Hello Onboarding" {
		t.Fatalf("unexpected file content: %+v", file)
	}

	if _, err := client.GetRepoContent(context.Background(), "acme", "demo-v0", "../etc/passwd"); err == nil {
		t.Fatalf("expected path traversal rejection")
	}
}

func TestPRReviewClientWorkflowRunsAndHeadSHA(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo-v0/actions/runs":
			_, _ = w.Write([]byte(`{
				"workflow_runs": [
					{"id": 203, "name": "Close External PRs", "head_branch": "agent/dev-123", "head_sha": "bbb", "conclusion": "startup_failure", "html_url": "https://github.com/acme/demo-v0/actions/runs/203"},
					{"id": 201, "name": "CI", "head_branch": "main", "head_sha": "aaa", "conclusion": "success", "html_url": "https://github.com/acme/demo-v0/actions/runs/201"},
					{"id": 200, "name": "CI", "head_branch": "main", "head_sha": "old", "conclusion": "failure", "html_url": "https://github.com/acme/demo-v0/actions/runs/200"},
					{"id": 202, "name": "Deploy", "head_branch": "main", "head_sha": "aaa", "conclusion": "failure", "html_url": "https://github.com/acme/demo-v0/actions/runs/202"}
				]
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo-v0":
			_, _ = w.Write([]byte(`{"default_branch": "main"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo-v0/commits/main":
			_, _ = w.Write([]byte(`{"sha": "deadbeef123456"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewPRReviewClient("test-token", srv.URL)
	client.SetHTTPClient(srv.Client())

	// Empty branch resolves default_branch ("main") and filters out feature-branch failures (203) and superseded failures (200).
	failed, err := client.ListFailedWorkflowRuns(context.Background(), "acme", "demo-v0", "", 10)
	if err != nil {
		t.Fatalf("ListFailedWorkflowRuns: %v", err)
	}
	if len(failed) != 1 || failed[0].ID != 202 || failed[0].Name != "Deploy" {
		t.Fatalf("expected only latest failing default-branch workflow Deploy#202, got %+v", failed)
	}

	branch, sha, err := client.GetDefaultBranchHeadSHA(context.Background(), "acme", "demo-v0")
	if err != nil {
		t.Fatalf("GetDefaultBranchHeadSHA: %v", err)
	}
	if branch != "main" || sha != "deadbeef123456" {
		t.Fatalf("unexpected default branch head: %s@%s", branch, sha)
	}
}

func TestIssueRefExtractionHelpers(t *testing.T) {
	t.Parallel()

	owner, repo, num, ok := ParseIssueURL("https://github.com/acme/ghostteam/issues/42")
	if !ok || owner != "acme" || repo != "ghostteam" || num != 42 {
		t.Fatalf("ParseIssueURL unexpected: %s/%s#%d ok=%v", owner, repo, num, ok)
	}
	if _, _, _, ok := ParseIssueURL("https://github.com/acme/ghostteam/pull/42"); ok {
		t.Fatalf("ParseIssueURL must reject pull request URLs")
	}

	got := ExtractIssueNumbers("acme/ghostteam", "Fix #7, address acme/ghostteam#12, see https://github.com/acme/ghostteam/issues/19 and ignore https://github.com/other/repo/issues/99 and #fff")
	want := []int{7, 12, 19}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExtractIssueNumbers got %v, want %v", got, want)
	}

	closing := ExtractClosingIssueNumbers("acme/ghostteam", "Summary mentioning #5 only.\n\nCloses #12\nFixes acme/ghostteam#19\nResolves https://github.com/acme/ghostteam/issues/23\nCloses other/repo#88")
	wantClosing := []int{12, 19, 23}
	if !reflect.DeepEqual(closing, wantClosing) {
		t.Fatalf("ExtractClosingIssueNumbers got %v, want %v", closing, wantClosing)
	}

	deps := ExtractDependencyIssueNumbers("acme/ghostbook", strings.Join([]string{
		"Improve graph layout after initial merge.",
		"Depends on #2",
		"Blocked by: PR #4, issue #6 and acme/ghostbook#9",
		"Waiting on https://github.com/acme/ghostbook/pull/11",
		"After https://github.com/acme/ghostbook/issues/14",
		"Depends on other/repo#99",
		"After merging the UI cleanup, see #50 for unrelated inspiration.",
		"Unrelated mention of #77 in prose.",
	}, "\n"))
	wantDeps := []int{2, 4, 6, 9, 11, 14}
	if !reflect.DeepEqual(deps, wantDeps) {
		t.Fatalf("ExtractDependencyIssueNumbers got %v, want %v", deps, wantDeps)
	}
	if none := ExtractDependencyIssueNumbers("acme/ghostbook", "No dependency directives here; references #3 only."); len(none) != 0 {
		t.Fatalf("expected no dependencies, got %v", none)
	}
}

func TestIsRepoPrivate(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/acme/private-app":
			_, _ = w.Write([]byte(`{"private": true}`))
		case "/repos/acme/public-book":
			_, _ = w.Write([]byte(`{"private": false}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}
	}))
	defer srv.Close()

	client := NewPRReviewClient("test-token", srv.URL)
	client.SetHTTPClient(srv.Client())

	if priv, err := client.IsRepoPrivate(context.Background(), "acme", "private-app"); err != nil || !priv {
		t.Fatalf("expected private-app=true, got priv=%v err=%v", priv, err)
	}
	if priv, err := client.IsRepoPrivate(context.Background(), "acme", "public-book"); err != nil || priv {
		t.Fatalf("expected public-book=false, got priv=%v err=%v", priv, err)
	}
	if priv, err := client.IsRepoPrivate(context.Background(), "acme", "missing"); err == nil || priv {
		t.Fatalf("expected error + fail-closed false for missing repo, got priv=%v err=%v", priv, err)
	}
}
