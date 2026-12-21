package builder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var githubPRLinkRE = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/pull/([0-9]+)(?:[/?#].*)?$`)

// ParsePRURL extracts owner, repo, and pull request number from a GitHub pull request URL.
func ParsePRURL(rawURL string) (owner, repo string, number int, ok bool) {
	m := githubPRLinkRE.FindStringSubmatch(strings.TrimSpace(rawURL))
	if len(m) != 4 {
		return "", "", 0, false
	}
	num, err := strconv.Atoi(m[3])
	if err != nil || num <= 0 {
		return "", "", 0, false
	}
	return m[1], m[2], num, true
}

// PRComment represents a GitHub issue comment, review body, or inline review comment on a PR.
type PRComment struct {
	ID        int64
	Author    string
	State     string // Optional review state, e.g. "CHANGES_REQUESTED", "APPROVED", "COMMENTED"
	Body      string
	Path      string
	Line      int
	CreatedAt time.Time
}

// PRSnapshot captures the live GitHub state of a pull request for multi-persona diff review.
type PRSnapshot struct {
	Owner          string
	Repo           string
	Number         int
	NodeID         string
	URL            string
	Title          string
	Body           string
	State          string // "open" | "closed"
	Merged         bool
	Draft          bool
	MergeableState string // "clean" | "dirty" | "behind" | "unstable" | "unknown"
	UpdatedAt      time.Time
	Author         string
	HeadRef        string
	HeadSHA        string
	Diff           string
	CIStatus       string // "success" | "failure" | "pending" | "none"
	CISummary      string
	Comments       []PRComment
	GeminiComments []PRComment
}

// PRReviewClient interacts with the GitHub REST API across any allowlisted owner/repo to inspect PR diffs,
// CI check runs, Gemini Code Assist comments, request reviewers, post consolidated reviews, and close rejected PRs.
type PRReviewClient struct {
	token         string
	tokenProvider func(context.Context) (string, error)
	apiBase       string
	http          *http.Client
}

// NewPRReviewClient constructs a GitHub REST client for multi-repo PR inspection and review posting.
func NewPRReviewClient(token, apiBase string) *PRReviewClient {
	base := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if base == "" {
		base = defaultGitHubAPIBase
	}
	return &PRReviewClient{
		token:   strings.TrimSpace(token),
		apiBase: base,
		http:    &http.Client{Timeout: 25 * time.Second},
	}
}

// SetTokenProvider installs a dynamic token provider (for example, GitHubAppTokenProvider.Token)
// that takes precedence over a static PAT token.
func (c *PRReviewClient) SetTokenProvider(fn func(context.Context) (string, error)) {
	if c != nil {
		c.tokenProvider = fn
	}
}

// SetHTTPClient overrides the underlying HTTP client for hermetic testing.
func (c *PRReviewClient) SetHTTPClient(hc *http.Client) {
	if hc != nil {
		c.http = hc
	}
}

// Enabled reports whether a dynamic token provider or static GitHub bearer token is configured.
func (c *PRReviewClient) Enabled() bool {
	return c != nil && (c.tokenProvider != nil || strings.TrimSpace(c.token) != "")
}

// GetPullRequest fetches metadata, unified diff (capped at 60 KiB), check runs, issue comments, and review comments.
func (c *PRReviewClient) GetPullRequest(ctx context.Context, owner, repo string, number int) (PRSnapshot, error) {
	var snap PRSnapshot
	if !c.Enabled() {
		return snap, ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	if owner == "" || repo == "" || number <= 0 {
		return snap, fmt.Errorf("invalid pull request reference %s/%s#%d", owner, repo, number)
	}

	prURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", c.apiBase, owner, repo, number)
	status, raw, err := c.do(ctx, http.MethodGet, prURL, "application/vnd.github+json", nil, 256<<10)
	if err != nil {
		return snap, err
	}
	if status < 200 || status >= 300 {
		return snap, fmt.Errorf("github get PR %s/%s#%d status %d: %s", owner, repo, number, status, strings.TrimSpace(string(raw)))
	}
	var prResp struct {
		Number         int       `json:"number"`
		NodeID         string    `json:"node_id"`
		HTMLURL        string    `json:"html_url"`
		Title          string    `json:"title"`
		Body           string    `json:"body"`
		State          string    `json:"state"`
		Merged         bool      `json:"merged"`
		Draft          bool      `json:"draft"`
		MergeableState string    `json:"mergeable_state"`
		UpdatedAt      time.Time `json:"updated_at"`
		User           struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := json.Unmarshal(raw, &prResp); err != nil {
		return snap, fmt.Errorf("decode PR %s/%s#%d: %w", owner, repo, number, err)
	}
	snap = PRSnapshot{
		Owner:          owner,
		Repo:           repo,
		Number:         prResp.Number,
		NodeID:         strings.TrimSpace(prResp.NodeID),
		URL:            strings.TrimSpace(prResp.HTMLURL),
		Title:          strings.TrimSpace(prResp.Title),
		Body:           prResp.Body,
		State:          strings.ToLower(strings.TrimSpace(prResp.State)),
		Merged:         prResp.Merged,
		Draft:          prResp.Draft,
		MergeableState: strings.ToLower(strings.TrimSpace(prResp.MergeableState)),
		UpdatedAt:      prResp.UpdatedAt,
		Author:         strings.TrimSpace(prResp.User.Login),
		HeadRef:        strings.TrimSpace(prResp.Head.Ref),
		HeadSHA:        strings.TrimSpace(prResp.Head.SHA),
	}
	if snap.URL == "" {
		snap.URL = fmt.Sprintf("https://github.com/%s/%s/pull/%d", owner, repo, number)
	}

	// Fetch unified diff (capped at 256 KiB before generated-file filtering; fail closed on fetch error).
	dStatus, dRaw, dErr := c.do(ctx, http.MethodGet, prURL, "application/vnd.github.v3.diff", nil, 256<<10)
	if dErr != nil {
		return PRSnapshot{}, fmt.Errorf("builder: fetch PR diff: %w", dErr)
	}
	if dStatus < 200 || dStatus >= 300 {
		return PRSnapshot{}, fmt.Errorf("builder: fetch PR diff HTTP %d", dStatus)
	}
	snap.Diff = string(dRaw)

	// Fetch GitHub Actions check runs for HeadSHA.
	snap.CIStatus, snap.CISummary = c.fetchCIStatus(ctx, owner, repo, snap.HeadSHA)

	// Fetch issue comments, review summaries, and inline PR review comments.
	snap.Comments = c.fetchAllComments(ctx, owner, repo, number)
	for _, cm := range snap.Comments {
		if isGeminiReviewerLogin(cm.Author) {
			snap.GeminiComments = append(snap.GeminiComments, cm)
		}
	}
	return snap, nil
}

// RequestReviewers requests GitHub PR reviews while filtering out the PR author so PAT-authored PRs never 422.
func (c *PRReviewClient) RequestReviewers(ctx context.Context, owner, repo string, number int, author string, reviewers []string) ([]string, error) {
	if !c.Enabled() {
		return nil, ErrNotConfigured
	}
	var filtered []string
	seen := make(map[string]struct{}, len(reviewers))
	authorNorm := strings.ToLower(strings.TrimSpace(author))
	for _, r := range reviewers {
		clean := strings.TrimPrefix(strings.TrimSpace(r), "@")
		if clean == "" {
			continue
		}
		low := strings.ToLower(clean)
		if low == authorNorm {
			continue
		}
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		filtered = append(filtered, clean)
	}
	if len(filtered) == 0 {
		return nil, nil
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/requested_reviewers", c.apiBase, owner, repo, number)
	status, raw, err := c.do(ctx, http.MethodPost, endpoint, "application/vnd.github+json", map[string]any{
		"reviewers": filtered,
	}, 64<<10)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("github request reviewers %s/%s#%d status %d: %s", owner, repo, number, status, strings.TrimSpace(string(raw)))
	}
	return filtered, nil
}

// PostIssueComment adds a consolidated review or status comment to a GitHub pull request.
func (c *PRReviewClient) PostIssueComment(ctx context.Context, owner, repo string, number int, body string) error {
	if !c.Enabled() {
		return ErrNotConfigured
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return fmt.Errorf("comment body is required")
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", c.apiBase, owner, repo, number)
	status, raw, err := c.do(ctx, http.MethodPost, endpoint, "application/vnd.github+json", map[string]any{
		"body": body,
	}, 64<<10)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("github post PR comment %s/%s#%d status %d: %s", owner, repo, number, status, strings.TrimSpace(string(raw)))
	}
	return nil
}

// UpdatePullRequestBody updates the description body of a GitHub pull request via REST PATCH.
func (c *PRReviewClient) UpdatePullRequestBody(ctx context.Context, owner, repo string, number int, body string) error {
	if !c.Enabled() {
		return ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	if owner == "" || repo == "" || number <= 0 {
		return fmt.Errorf("invalid pull request reference %s/%s#%d", owner, repo, number)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", c.apiBase, owner, repo, number)
	status, raw, err := c.do(ctx, http.MethodPatch, endpoint, "application/vnd.github+json", map[string]any{
		"body": body,
	}, 64<<10)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("github update PR body %s/%s#%d status %d: %s", owner, repo, number, status, strings.TrimSpace(string(raw)))
	}
	return nil
}

// MarkPullRequestReady promotes a Draft GitHub Pull Request to Ready for Review via GitHub GraphQL.
func (c *PRReviewClient) MarkPullRequestReady(ctx context.Context, owner, repo string, number int, nodeID string) error {
	if !c.Enabled() {
		return ErrNotConfigured
	}
	id := strings.TrimSpace(nodeID)
	if id == "" {
		prURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", c.apiBase, owner, repo, number)
		status, raw, err := c.do(ctx, http.MethodGet, prURL, "application/vnd.github+json", nil, 128<<10)
		if err != nil {
			return err
		}
		if status < 200 || status >= 300 {
			return fmt.Errorf("github fetch PR node_id %s/%s#%d status %d: %s", owner, repo, number, status, strings.TrimSpace(string(raw)))
		}
		var prResp struct {
			NodeID string `json:"node_id"`
			Draft  bool   `json:"draft"`
		}
		if err := json.Unmarshal(raw, &prResp); err != nil {
			return fmt.Errorf("decode PR node_id %s/%s#%d: %w", owner, repo, number, err)
		}
		if !prResp.Draft {
			return nil
		}
		id = strings.TrimSpace(prResp.NodeID)
	}
	if id == "" {
		return fmt.Errorf("missing GraphQL node_id for %s/%s#%d", owner, repo, number)
	}
	gqlURL := strings.TrimRight(c.apiBase, "/") + "/graphql"
	payload := map[string]any{
		"query": `mutation($id: ID!) { markPullRequestReadyForReview(input: { pullRequestId: $id }) { pullRequest { isDraft } } }`,
		"variables": map[string]any{
			"id": id,
		},
	}
	status, raw, err := c.do(ctx, http.MethodPost, gqlURL, "application/json", payload, 64<<10)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("github mark PR ready %s/%s#%d status %d: %s", owner, repo, number, status, strings.TrimSpace(string(raw)))
	}
	var gqlResp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(raw, &gqlResp) == nil && len(gqlResp.Errors) > 0 {
		return fmt.Errorf("github graphql mark PR ready %s/%s#%d: %s", owner, repo, number, strings.TrimSpace(gqlResp.Errors[0].Message))
	}
	return nil
}

// ClosePullRequest transitions an agent-rejected pull request to closed without deleting its branch.
func (c *PRReviewClient) ClosePullRequest(ctx context.Context, owner, repo string, number int) error {
	if !c.Enabled() {
		return ErrNotConfigured
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", c.apiBase, owner, repo, number)
	status, raw, err := c.do(ctx, http.MethodPatch, endpoint, "application/vnd.github+json", map[string]any{
		"state": "closed",
	}, 64<<10)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("github close PR %s/%s#%d status %d: %s", owner, repo, number, status, strings.TrimSpace(string(raw)))
	}
	return nil
}

func (c *PRReviewClient) fetchCIStatus(ctx context.Context, owner, repo, sha string) (string, string) {
	if strings.TrimSpace(sha) == "" {
		return "none", "no head sha"
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s/check-runs", c.apiBase, owner, repo, sha)
	status, raw, err := c.do(ctx, http.MethodGet, endpoint, "application/vnd.github+json", nil, 256<<10)
	if err == nil && status >= 200 && status < 300 {
		var resp struct {
			CheckRuns []struct {
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
			} `json:"check_runs"`
		}
		if json.Unmarshal(raw, &resp) == nil && len(resp.CheckRuns) > 0 {
			return summarizeCIChecks(resp.CheckRuns)
		}
	}
	// Fallback to GitHub Actions workflow runs (works with Workflows: Read PATs even without Checks: Read).
	runsURL := fmt.Sprintf("%s/repos/%s/%s/actions/runs?head_sha=%s&per_page=20", c.apiBase, owner, repo, sha)
	rStatus, rRaw, rErr := c.do(ctx, http.MethodGet, runsURL, "application/vnd.github+json", nil, 256<<10)
	if rErr != nil || rStatus < 200 || rStatus >= 300 {
		return "none", "check runs unavailable"
	}
	var runsResp struct {
		WorkflowRuns []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"workflow_runs"`
	}
	if err := json.Unmarshal(rRaw, &runsResp); err != nil || len(runsResp.WorkflowRuns) == 0 {
		return "none", "no CI runs reported"
	}
	return summarizeCIChecks(runsResp.WorkflowRuns)
}

func summarizeCIChecks(runs []struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}) (string, string) {
	pending := 0
	failed := 0
	passed := 0
	var parts []string
	for _, run := range runs {
		st := strings.ToLower(strings.TrimSpace(run.Status))
		conc := strings.ToLower(strings.TrimSpace(run.Conclusion))
		if st != "completed" {
			pending++
			parts = append(parts, fmt.Sprintf("%s: %s", run.Name, st))
			continue
		}
		switch conc {
		case "success", "neutral", "skipped":
			passed++
		default:
			failed++
		}
		parts = append(parts, fmt.Sprintf("%s: %s", run.Name, conc))
	}
	summary := strings.Join(parts, "; ")
	if failed > 0 {
		return "failure", summary
	}
	if pending > 0 {
		return "pending", summary
	}
	if passed > 0 {
		return "success", summary
	}
	return "none", summary
}

func (c *PRReviewClient) fetchAllComments(ctx context.Context, owner, repo string, number int) []PRComment {
	var out []PRComment

	// 1. Issue comments (general conversation comments).
	issueURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments?per_page=30", c.apiBase, owner, repo, number)
	if st, raw, err := c.do(ctx, http.MethodGet, issueURL, "application/vnd.github+json", nil, 256<<10); err == nil && st >= 200 && st < 300 {
		var items []struct {
			ID        int64     `json:"id"`
			Body      string    `json:"body"`
			CreatedAt time.Time `json:"created_at"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if json.Unmarshal(raw, &items) == nil {
			for _, it := range items {
				if strings.TrimSpace(it.Body) != "" {
					out = append(out, PRComment{
						ID:        it.ID,
						Author:    strings.TrimSpace(it.User.Login),
						Body:      strings.TrimSpace(it.Body),
						CreatedAt: it.CreatedAt,
					})
				}
			}
		}
	}

	// 2. Pull request reviews (top-level review bodies, e.g., Gemini Code Assist or human reviewers).
	revURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews?per_page=30", c.apiBase, owner, repo, number)
	if st, raw, err := c.do(ctx, http.MethodGet, revURL, "application/vnd.github+json", nil, 256<<10); err == nil && st >= 200 && st < 300 {
		var items []struct {
			ID          int64     `json:"id"`
			State       string    `json:"state"`
			Body        string    `json:"body"`
			SubmittedAt time.Time `json:"submitted_at"`
			User        struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if json.Unmarshal(raw, &items) == nil {
			for _, it := range items {
				if strings.TrimSpace(it.Body) != "" || strings.EqualFold(strings.TrimSpace(it.State), "CHANGES_REQUESTED") {
					out = append(out, PRComment{
						ID:        it.ID,
						Author:    strings.TrimSpace(it.User.Login),
						State:     strings.ToUpper(strings.TrimSpace(it.State)),
						Body:      strings.TrimSpace(it.Body),
						CreatedAt: it.SubmittedAt,
					})
				}
			}
		}
	}

	// 3. Inline pull request review comments (line-level suggestions from Gemini Code Assist or humans).
	inlineURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/comments?per_page=30", c.apiBase, owner, repo, number)
	if st, raw, err := c.do(ctx, http.MethodGet, inlineURL, "application/vnd.github+json", nil, 256<<10); err == nil && st >= 200 && st < 300 {
		var items []struct {
			ID        int64     `json:"id"`
			Body      string    `json:"body"`
			Path      string    `json:"path"`
			Line      int       `json:"line"`
			CreatedAt time.Time `json:"created_at"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if json.Unmarshal(raw, &items) == nil {
			for _, it := range items {
				if strings.TrimSpace(it.Body) != "" {
					out = append(out, PRComment{
						ID:        it.ID,
						Author:    strings.TrimSpace(it.User.Login),
						Body:      strings.TrimSpace(it.Body),
						Path:      strings.TrimSpace(it.Path),
						Line:      it.Line,
						CreatedAt: it.CreatedAt,
					})
				}
			}
		}
	}

	return out
}

func isGeminiReviewerLogin(login string) bool {
	low := strings.ToLower(strings.TrimSpace(login))
	for _, bot := range []string{
		"gemini-code-assist",
		"google-code-assist",
		"coderabbitai",
		"copilot-pull-request-reviewer",
		"greptile",
		"cursor[bot]",
		"claude[bot]",
	} {
		if strings.Contains(low, bot) {
			return true
		}
	}
	return false
}

func (c *PRReviewClient) bearerToken(ctx context.Context) (string, error) {
	if c.tokenProvider != nil {
		tok, err := c.tokenProvider(ctx)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(tok) != "" {
			return strings.TrimSpace(tok), nil
		}
	}
	if strings.TrimSpace(c.token) == "" {
		return "", ErrNotConfigured
	}
	return strings.TrimSpace(c.token), nil
}

func (c *PRReviewClient) do(ctx context.Context, method, endpoint, accept string, body any, maxBytes int64) (int, []byte, error) {
	tok, err := c.bearerToken(ctx)
	if err != nil {
		return 0, nil, err
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, raw, nil
}

// DispatchWorkflow triggers a GitHub Actions workflow_dispatch event on an allowlisted repository.
func (c *PRReviewClient) DispatchWorkflow(ctx context.Context, owner, repo, workflowFile, ref string, inputs map[string]string) error {
	if !c.Enabled() {
		return ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	workflowFile = strings.TrimSpace(workflowFile)
	ref = strings.TrimSpace(ref)
	if ref == "" {
		ref = "main"
	}
	if owner == "" || repo == "" || workflowFile == "" {
		return fmt.Errorf("invalid workflow dispatch target %s/%s:%s", owner, repo, workflowFile)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/actions/workflows/%s/dispatches", c.apiBase, owner, repo, url.PathEscape(workflowFile))
	payload := map[string]any{
		"ref":    ref,
		"inputs": inputs,
	}
	status, raw, err := c.do(ctx, http.MethodPost, endpoint, "application/vnd.github+json", payload, 16<<10)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("github workflow_dispatch %s/%s/%s HTTP %d: %s", owner, repo, workflowFile, status, strings.TrimSpace(string(raw)))
	}
	return nil
}

// CommitCompareFile represents one changed file returned by GitHub's commit compare API.
type CommitCompareFile struct {
	Filename string
	Status   string
	Patch    string
}

// CommitCompareSnapshot captures the base/head SHAs, commit messages, and changed files between two refs.
type CommitCompareSnapshot struct {
	BaseSHA        string
	HeadSHA        string
	CommitMessages []string
	Files          []CommitCompareFile
}

// CompareCommits fetches changed files, patches, and commit messages between base and head refs.
func (c *PRReviewClient) CompareCommits(ctx context.Context, owner, repo, base, head string) (CommitCompareSnapshot, error) {
	var out CommitCompareSnapshot
	if !c.Enabled() {
		return out, ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	base = strings.TrimSpace(base)
	head = strings.TrimSpace(head)
	if owner == "" || repo == "" || base == "" || head == "" {
		return out, fmt.Errorf("invalid compare target %s/%s %s...%s", owner, repo, base, head)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/compare/%s...%s", c.apiBase, owner, repo, url.PathEscape(base), url.PathEscape(head))
	status, raw, err := c.do(ctx, http.MethodGet, endpoint, "application/vnd.github+json", nil, 512<<10)
	if err != nil {
		return out, err
	}
	if status < 200 || status >= 300 {
		return out, fmt.Errorf("github compare %s/%s %s...%s HTTP %d: %s", owner, repo, base, head, status, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		BaseCommit struct {
			SHA string `json:"sha"`
		} `json:"base_commit"`
		Commits []struct {
			SHA    string `json:"sha"`
			Commit struct {
				Message string `json:"message"`
			} `json:"commit"`
		} `json:"commits"`
		Files []struct {
			Filename string `json:"filename"`
			Status   string `json:"status"`
			Patch    string `json:"patch"`
		} `json:"files"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return out, fmt.Errorf("decode compare response: %w", err)
	}
	out.BaseSHA = strings.TrimSpace(parsed.BaseCommit.SHA)
	if n := len(parsed.Commits); n > 0 {
		out.HeadSHA = strings.TrimSpace(parsed.Commits[n-1].SHA)
		out.CommitMessages = make([]string, 0, n)
		for _, cm := range parsed.Commits {
			if msg := strings.TrimSpace(cm.Commit.Message); msg != "" {
				out.CommitMessages = append(out.CommitMessages, msg)
			}
		}
	}
	out.Files = make([]CommitCompareFile, 0, len(parsed.Files))
	for _, f := range parsed.Files {
		out.Files = append(out.Files, CommitCompareFile{
			Filename: strings.TrimSpace(f.Filename),
			Status:   strings.TrimSpace(f.Status),
			Patch:    f.Patch,
		})
	}
	return out, nil
}
