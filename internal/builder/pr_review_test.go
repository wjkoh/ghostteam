package builder

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParsePRURL(t *testing.T) {
	owner, repo, num, ok := ParsePRURL("https://github.com/acme/ghostteam/pull/42?w=1")
	if !ok || owner != "acme" || repo != "ghostteam" || num != 42 {
		t.Fatalf("unexpected ParsePRURL result: owner=%q repo=%q num=%d ok=%v", owner, repo, num, ok)
	}
	if _, _, _, ok := ParsePRURL("https://github.com/acme/ghostteam/issues/42"); ok {
		t.Fatalf("expected issue URL to be rejected by ParsePRURL")
	}
	if _, _, _, ok := ParsePRURL("not-a-url"); ok {
		t.Fatalf("expected invalid URL to fail ParsePRURL")
	}
}

func TestPRReviewClientEndToEnd(t *testing.T) {
	var requestedReviewers []string
	var postedComment string
	var closedState string
	reviewerCalls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer gh-test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ghostteam/pulls/7":
			if strings.Contains(r.Header.Get("Accept"), "v3.diff") {
				_, _ = w.Write([]byte("diff --git a/main.go b/main.go\n+func ok() {}\n"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   7,
				"html_url": "https://github.com/acme/ghostteam/pull/7",
				"title":    "Tighten telemetry redaction",
				"body":     "## 1. Why\nFix leak.",
				"state":    "open",
				"merged":   false,
				"draft":    false,
				"user":     map[string]any{"login": "alice"},
				"head":     map[string]any{"ref": "agent/pr-7", "sha": "abc123"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ghostteam/commits/abc123/check-runs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"check_runs": []map[string]any{
					{"name": "test", "status": "completed", "conclusion": "success"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ghostteam/issues/7/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"body": "Summary looks clean.", "user": map[string]any{"login": "gemini-code-assist[bot]"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ghostteam/pulls/7/reviews":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"body": "High-level review: good error checks.", "user": map[string]any{"login": "gemini-code-assist[bot]"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ghostteam/pulls/7/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"body": "Consider normalizing repoLabel.", "path": "agent_tools.go", "line": 495, "user": map[string]any{"login": "gemini-code-assist[bot]"}},
				{"body": "Nit: add edge test.", "path": "agent_tools.go", "line": 497, "user": map[string]any{"login": "coderabbitai[bot]"}},
				{"body": "Human note.", "path": "agent_tools.go", "line": 496, "user": map[string]any{"login": "bob"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/ghostteam/pulls/7/requested_reviewers":
			reviewerCalls++
			var body struct {
				Reviewers []string `json:"reviewers"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			requestedReviewers = body.Reviewers
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/ghostteam/issues/7/comments":
			var body struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			postedComment = body.Body
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/ghostteam/pulls/7":
			var body struct {
				State string `json:"state"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			closedState = body.State
			_, _ = w.Write([]byte(`{"state":"closed"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewPRReviewClient("gh-test-token", srv.URL)
	ctx := context.Background()

	snap, err := client.GetPullRequest(ctx, "acme", "ghostteam", 7)
	if err != nil {
		t.Fatalf("GetPullRequest: %v", err)
	}
	if snap.CIStatus != "success" || snap.HeadSHA != "abc123" || !strings.Contains(snap.Diff, "func ok()") {
		t.Fatalf("unexpected PR snapshot: %+v", snap)
	}
	if len(snap.Comments) != 5 || len(snap.GeminiComments) != 4 {
		t.Fatalf("expected 5 total comments and 4 automated AI reviewer comments, got total=%d ai=%d", len(snap.Comments), len(snap.GeminiComments))
	}

	// Filtering self-author skips HTTP call cleanly (prevents GitHub 422 on PAT-authored PRs).
	skipped, err := client.RequestReviewers(ctx, "acme", "ghostteam", 7, "alice", []string{"@alice"})
	if err != nil || len(skipped) != 0 || reviewerCalls != 0 {
		t.Fatalf("expected self-author reviewer request to be skipped cleanly, got skipped=%v calls=%d err=%v", skipped, reviewerCalls, err)
	}

	// Non-author reviewers are requested cleanly with @ stripped.
	reqd, err := client.RequestReviewers(ctx, "acme", "ghostteam", 7, "alice", []string{"@alice", "@bob", "bob"})
	if err != nil || len(reqd) != 1 || reqd[0] != "bob" || len(requestedReviewers) != 1 || requestedReviewers[0] != "bob" {
		t.Fatalf("unexpected reviewer request result: reqd=%v sent=%v err=%v", reqd, requestedReviewers, err)
	}

	if err := client.PostIssueComment(ctx, "acme", "ghostteam", 7, "3-Persona verdict"); err != nil || postedComment != "3-Persona verdict" {
		t.Fatalf("PostIssueComment failed: comment=%q err=%v", postedComment, err)
	}
	if err := client.ClosePullRequest(ctx, "acme", "ghostteam", 7); err != nil || closedState != "closed" {
		t.Fatalf("ClosePullRequest failed: state=%q err=%v", closedState, err)
	}
}

func TestPRReviewClientActionsRunsCIFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ghostteam/pulls/9":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   9,
				"html_url": "https://github.com/acme/ghostteam/pull/9",
				"title":    "CI fallback check",
				"state":    "open",
				"head":     map[string]any{"ref": "agent/pr-9", "sha": "sha999"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ghostteam/commits/sha999/check-runs":
			// Simulate PAT without Checks: Read permission.
			http.Error(w, "forbidden", http.StatusForbidden)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ghostteam/actions/runs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"workflow_runs": []map[string]any{
					{"name": "CI", "status": "completed", "conclusion": "success"},
				},
			})
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	client := NewPRReviewClient("gh-tok", srv.URL)
	snap, err := client.GetPullRequest(context.Background(), "acme", "ghostteam", 9)
	if err != nil {
		t.Fatalf("GetPullRequest: %v", err)
	}
	if snap.CIStatus != "success" || !strings.Contains(snap.CISummary, "CI: success") {
		t.Fatalf("expected /actions/runs fallback to report CI success, got status=%q summary=%q", snap.CIStatus, snap.CISummary)
	}
}

func TestPRReviewClientUpdatePullRequestBody(t *testing.T) {
	var patchedBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/ghostteam/pulls/12" {
			var payload struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			patchedBody = payload.Body
			_, _ = w.Write([]byte(`{"number":12}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	client := NewPRReviewClient("gh-tok", srv.URL)
	want := "<!-- ghostteam-pr-status:start -->\nstatus\n<!-- ghostteam-pr-status:end -->\n\n## 1. Why\nBody"
	if err := client.UpdatePullRequestBody(context.Background(), "acme", "ghostteam", 12, want); err != nil {
		t.Fatalf("UpdatePullRequestBody: %v", err)
	}
	if patchedBody != want {
		t.Fatalf("unexpected patched body:\ngot:  %q\nwant: %q", patchedBody, want)
	}
	if err := client.UpdatePullRequestBody(context.Background(), "", "ghostteam", 12, want); err == nil {
		t.Fatalf("expected error for empty owner")
	}
	if err := client.UpdatePullRequestBody(context.Background(), "acme", "ghostteam", 99, want); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("expected non-2xx HTTP error for unknown PR, got: %v", err)
	}
	disabled := NewPRReviewClient("", srv.URL)
	if err := disabled.UpdatePullRequestBody(context.Background(), "acme", "ghostteam", 12, want); err == nil {
		t.Fatalf("expected ErrNotConfigured when client is disabled")
	}
}

func TestPRReviewClientMarkPullRequestReady(t *testing.T) {
	var seenNodeIDs []string
	returnGQLError := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ghostteam/pulls/21":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"node_id":  "PR_kwDOtest21",
				"number":   21,
				"html_url": "https://github.com/acme/ghostteam/pull/21",
				"title":    "Draft PR",
				"state":    "open",
				"draft":    true,
				"head":     map[string]any{"ref": "agent/pr-21", "sha": "sha21"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			var req struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if !strings.Contains(req.Query, "markPullRequestReadyForReview") {
				http.Error(w, "unexpected graphql query", http.StatusBadRequest)
				return
			}
			if id, ok := req.Variables["id"].(string); ok {
				seenNodeIDs = append(seenNodeIDs, id)
			}
			if returnGQLError {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errors": []map[string]any{{"message": "Pull request is not a draft"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"markPullRequestReadyForReview": map[string]any{
						"pullRequest": map[string]any{"isDraft": false},
					},
				},
			})
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	client := NewPRReviewClient("gh-tok", srv.URL)
	ctx := context.Background()

	snap, err := client.GetPullRequest(ctx, "acme", "ghostteam", 21)
	if err != nil {
		t.Fatalf("GetPullRequest: %v", err)
	}
	if snap.NodeID != "PR_kwDOtest21" || !snap.Draft {
		t.Fatalf("expected Draft=true and NodeID=PR_kwDOtest21, got draft=%v nodeID=%q", snap.Draft, snap.NodeID)
	}

	// Direct promotion with explicit node_id.
	if err := client.MarkPullRequestReady(ctx, "acme", "ghostteam", 21, snap.NodeID); err != nil {
		t.Fatalf("MarkPullRequestReady explicit node_id: %v", err)
	}
	// Fallback promotion fetching node_id via GET /pulls/21.
	if err := client.MarkPullRequestReady(ctx, "acme", "ghostteam", 21, ""); err != nil {
		t.Fatalf("MarkPullRequestReady auto-fetched node_id: %v", err)
	}
	if len(seenNodeIDs) != 2 || seenNodeIDs[0] != "PR_kwDOtest21" || seenNodeIDs[1] != "PR_kwDOtest21" {
		t.Fatalf("expected 2 GraphQL promotions for PR_kwDOtest21, got %v", seenNodeIDs)
	}

	// GraphQL errors array returns a descriptive error.
	returnGQLError = true
	if err := client.MarkPullRequestReady(ctx, "acme", "ghostteam", 21, "PR_kwDOtest21"); err == nil || !strings.Contains(err.Error(), "not a draft") {
		t.Fatalf("expected GraphQL error to propagate, got %v", err)
	}
}
