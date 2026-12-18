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
}
