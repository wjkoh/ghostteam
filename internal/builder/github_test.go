package builder

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestGitHubWorkerAutoApproveDeployAndLiveSoak(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var events []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		events = append(events, r.Method+" "+r.URL.Path)
		mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/pulls":
			if r.Header.Get("Authorization") != "Bearer gh_author_tok" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/acme/app/pull/42"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/pulls/42/reviews":
			if r.Header.Get("Authorization") != "Bearer gh_reviewer_tok" {
				http.Error(w, "reviewer token required", http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":9001,"state":"APPROVED"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/dispatches"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if ref, _ := body["ref"].(string); ref != "staging/t1-001" {
				http.Error(w, "bad ref", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	w := NewGitHubWorker(GitHubConfig{
		Owner:             "acme",
		Repo:              "app",
		Token:             "gh_author_tok",
		ReviewerToken:     "gh_reviewer_tok",
		StagingTarget:     "staging.example.com",
		AutoApprovePR:     true,
		AutoDeployStaging: true,
		APIBase:           srv.URL,
	})
	w.SetHTTPClient(srv.Client())

	ctx := context.Background()

	// Refuse production target host fail-closed.
	if _, err := w.PrepareStagingBranch(ctx, ProposalRequest{
		TicketID:   "T1-001",
		BranchName: "staging/t1-001",
		TargetHost: "prod.example.com",
	}); !errors.Is(err, ErrStagingTargetMismatch) {
		t.Fatalf("expected ErrStagingTargetMismatch, got %v", err)
	}

	// Open PR -> Auto-approve via separate reviewer token -> Dispatch CI verify workflow.
	res, err := w.PrepareStagingBranch(ctx, ProposalRequest{
		TicketID:   "T1-001",
		BranchName: "staging/t1-001",
		TargetHost: "staging.example.com",
		Summary:    "Confirm settlement rail update",
	})
	if err != nil || !res.Passed || !res.PRAutoApproved || res.PRNumber != 42 {
		t.Fatalf("PrepareStagingBranch failed: res=%+v err=%v", res, err)
	}

	// Auto-deploy strictly to staging host.
	if err := w.DeployStaging(ctx, "staging/t1-001", "staging.example.com"); err != nil {
		t.Fatalf("DeployStaging: %v", err)
	}

	// Run live E2E + soak workflow against staging host.
	post, err := w.VerifyStagingLive(ctx, "staging/t1-001", "staging.example.com")
	if err != nil || !post.Passed || !post.LivePassed || !post.SoakPassed {
		t.Fatalf("VerifyStagingLive failed: post=%+v err=%v", post, err)
	}

	mu.Lock()
	got := append([]string(nil), events...)
	mu.Unlock()
	if len(got) != 5 {
		t.Fatalf("expected 5 GitHub API calls (PR, approve, verify, deploy, live+soak), got %d: %v", len(got), got)
	}
}
