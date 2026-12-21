package builder

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	githubIssueLinkRE  = regexp.MustCompile(`https://github\.com/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/issues/([1-9][0-9]*)`)
	githubRepoIssueRE  = regexp.MustCompile(`\b([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#([1-9][0-9]*)\b`)
	githubClosingRefRE = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?|issue)\s+#([1-9][0-9]*)\b`)
	githubBareIssueRE  = regexp.MustCompile(`(?:^|[\s(\[,:])#([1-9][0-9]{0,5})\b`)
	githubDepClauseRE  = regexp.MustCompile(
		`(?i)\b(?:depends?\s+on|blocked\s+by|waiting\s+on|after)\s*:?\s*` +
			`((?:(?:(?:pr|pull\s+request|issue)\s+)?(?:https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/(?:issues|pull)/[1-9][0-9]*|[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+#[1-9][0-9]*|#[1-9][0-9]*))` +
			`(?:\s*(?:,|&|\band\b)\s*(?:(?:pr|pull\s+request|issue)\s+)?(?:https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/(?:issues|pull)/[1-9][0-9]*|[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+#[1-9][0-9]*|#[1-9][0-9]*))*)`,
	)
	githubDepRefAtomRE = regexp.MustCompile(
		`https://github\.com/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/(?:issues|pull)/([1-9][0-9]*)|([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#([1-9][0-9]*)|#([1-9][0-9]*)`,
	)
)

// IssueSnapshot captures a GitHub issue's metadata, body, labels, and discussion comments.
type IssueSnapshot struct {
	Owner     string      `json:"owner"`
	Repo      string      `json:"repo"`
	Number    int         `json:"number"`
	URL       string      `json:"url"`
	Title     string      `json:"title"`
	Body      string      `json:"body"`
	State     string      `json:"state"` // "open" | "closed"
	Author    string      `json:"author"`
	Labels    []string    `json:"labels,omitempty"`
	Assignees []string    `json:"assignees,omitempty"`
	CreatedAt time.Time   `json:"created_at"`
	UpdatedAt time.Time   `json:"updated_at"`
	Comments  []PRComment `json:"comments,omitempty"`
}

// ParseIssueURL extracts owner, repo, and issue number from a GitHub issue URL.
func ParseIssueURL(rawURL string) (owner, repo string, number int, ok bool) {
	m := githubIssueLinkRE.FindStringSubmatch(strings.TrimSpace(rawURL))
	if len(m) != 4 {
		return "", "", 0, false
	}
	num, err := strconv.Atoi(m[3])
	if err != nil || num <= 0 {
		return "", "", 0, false
	}
	return m[1], m[2], num, true
}

// ExtractIssueNumbers finds unique sorted GitHub issue numbers referenced in text for targetRepo (owner/name).
// It matches full issue URLs, explicit owner/repo#N refs, keyword refs (Fixes/Closes/Resolves/Issue #N),
// and bare #N refs when targetRepo is provided.
func ExtractIssueNumbers(targetRepo, text string) []int {
	targetNorm := strings.ToLower(strings.TrimSpace(targetRepo))
	seen := make(map[int]struct{})
	add := func(raw string) {
		n, err := strconv.Atoi(raw)
		if err == nil && n > 0 {
			seen[n] = struct{}{}
		}
	}

	for _, m := range githubIssueLinkRE.FindAllStringSubmatch(text, -1) {
		if len(m) != 4 {
			continue
		}
		refRepo := strings.ToLower(m[1] + "/" + m[2])
		if targetNorm == "" || refRepo == targetNorm {
			add(m[3])
		}
	}
	for _, m := range githubRepoIssueRE.FindAllStringSubmatch(text, -1) {
		if len(m) != 3 {
			continue
		}
		if targetNorm == "" || strings.EqualFold(m[1], targetNorm) {
			add(m[2])
		}
	}
	for _, m := range githubClosingRefRE.FindAllStringSubmatch(text, -1) {
		if len(m) == 2 {
			add(m[1])
		}
	}
	for _, m := range githubBareIssueRE.FindAllStringSubmatch(text, -1) {
		if len(m) == 2 {
			add(m[1])
		}
	}

	if len(seen) == 0 {
		return nil
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

var (
	closingURLRE   = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s+https://github\.com/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/issues/([1-9][0-9]*)`)
	closingRepoRE  = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s+([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#([1-9][0-9]*)\b`)
	closingLocalRE = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s+#([1-9][0-9]*)\b`)
)

// ExtractClosingIssueNumbers extracts only explicit closing references (Closes/Fixes/Resolves #N)
// or full GitHub issue URLs paired with closing keywords from a pull request body.
func ExtractClosingIssueNumbers(targetRepo, text string) []int {
	targetNorm := strings.ToLower(strings.TrimSpace(targetRepo))
	seen := make(map[int]struct{})
	add := func(raw string) {
		n, err := strconv.Atoi(raw)
		if err == nil && n > 0 {
			seen[n] = struct{}{}
		}
	}

	for _, m := range closingURLRE.FindAllStringSubmatch(text, -1) {
		if len(m) == 4 && (targetNorm == "" || strings.EqualFold(m[1]+"/"+m[2], targetNorm)) {
			add(m[3])
		}
	}
	for _, m := range closingRepoRE.FindAllStringSubmatch(text, -1) {
		if len(m) == 3 && (targetNorm == "" || strings.EqualFold(m[1], targetNorm)) {
			add(m[2])
		}
	}
	for _, m := range closingLocalRE.FindAllStringSubmatch(text, -1) {
		if len(m) == 2 {
			add(m[1])
		}
	}

	if len(seen) == 0 {
		return nil
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

// ExtractDependencyIssueNumbers extracts explicit prerequisite issue or PR numbers referenced by
// dependency directives such as "Depends on #2", "Blocked by PR #2", "Waiting on #1, #2",
// "After owner/repo#2", or full GitHub issue/PR URLs for targetRepo (owner/name).
func ExtractDependencyIssueNumbers(targetRepo, text string) []int {
	targetNorm := strings.ToLower(strings.TrimSpace(targetRepo))
	seen := make(map[int]struct{})
	add := func(raw string) {
		n, err := strconv.Atoi(raw)
		if err == nil && n > 0 {
			seen[n] = struct{}{}
		}
	}

	for _, clause := range githubDepClauseRE.FindAllStringSubmatch(text, -1) {
		if len(clause) < 2 {
			continue
		}
		for _, atom := range githubDepRefAtomRE.FindAllStringSubmatch(clause[1], -1) {
			switch {
			case atom[3] != "":
				refRepo := strings.ToLower(atom[1] + "/" + atom[2])
				if targetNorm == "" || refRepo == targetNorm {
					add(atom[3])
				}
			case atom[5] != "":
				if targetNorm == "" || strings.EqualFold(atom[4], targetNorm) {
					add(atom[5])
				}
			case atom[6] != "":
				add(atom[6])
			}
		}
	}

	if len(seen) == 0 {
		return nil
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

type githubIssuePayload struct {
	Number      int             `json:"number"`
	HTMLURL     string          `json:"html_url"`
	Title       string          `json:"title"`
	Body        string          `json:"body"`
	State       string          `json:"state"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	PullRequest json.RawMessage `json:"pull_request,omitempty"`
	User        struct {
		Login string `json:"login"`
	} `json:"user"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Assignees []struct {
		Login string `json:"login"`
	} `json:"assignees"`
}

func decodeIssueSnapshot(owner, repo string, p githubIssuePayload) IssueSnapshot {
	snap := IssueSnapshot{
		Owner:     owner,
		Repo:      repo,
		Number:    p.Number,
		URL:       strings.TrimSpace(p.HTMLURL),
		Title:     strings.TrimSpace(p.Title),
		Body:      strings.TrimSpace(p.Body),
		State:     strings.ToLower(strings.TrimSpace(p.State)),
		Author:    strings.TrimSpace(p.User.Login),
		CreatedAt: p.CreatedAt,
		UpdatedAt: p.UpdatedAt,
	}
	if snap.URL == "" && p.Number > 0 {
		snap.URL = fmt.Sprintf("https://github.com/%s/%s/issues/%d", owner, repo, p.Number)
	}
	for _, lb := range p.Labels {
		if name := strings.TrimSpace(lb.Name); name != "" {
			snap.Labels = append(snap.Labels, name)
		}
	}
	for _, as := range p.Assignees {
		if login := strings.TrimSpace(as.Login); login != "" {
			snap.Assignees = append(snap.Assignees, login)
		}
	}
	return snap
}

// ListIssues lists standalone GitHub issues (filtering out pull requests) sorted by updated_at descending.
func (c *PRReviewClient) ListIssues(ctx context.Context, owner, repo, state string, since time.Time, limit int) ([]IssueSnapshot, error) {
	if !c.Enabled() {
		return nil, ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	if owner == "" || repo == "" {
		return nil, fmt.Errorf("owner and repo are required")
	}
	st := strings.ToLower(strings.TrimSpace(state))
	switch st {
	case "", "open", "closed", "all":
		if st == "" {
			st = "open"
		}
	default:
		st = "open"
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}

	params := url.Values{}
	params.Set("state", st)
	params.Set("sort", "updated")
	params.Set("direction", "desc")
	params.Set("per_page", strconv.Itoa(limit))
	if !since.IsZero() {
		params.Set("since", since.UTC().Format(time.RFC3339))
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues?%s", c.apiBase, owner, repo, params.Encode())
	status, raw, err := c.do(ctx, http.MethodGet, endpoint, "application/vnd.github+json", nil, 512<<10)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("github list issues %s/%s status %d: %s", owner, repo, status, strings.TrimSpace(string(raw)))
	}
	var items []githubIssuePayload
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("decode issues %s/%s: %w", owner, repo, err)
	}
	var out []IssueSnapshot
	for _, it := range items {
		// GitHub's /issues endpoint includes pull requests with a non-empty pull_request field.
		if len(it.PullRequest) > 0 && strings.TrimSpace(string(it.PullRequest)) != "null" {
			continue
		}
		out = append(out, decodeIssueSnapshot(owner, repo, it))
	}
	return out, nil
}

// GetIssue fetches a single standalone GitHub issue plus its conversation comments.
func (c *PRReviewClient) GetIssue(ctx context.Context, owner, repo string, number int) (IssueSnapshot, error) {
	var snap IssueSnapshot
	if !c.Enabled() {
		return snap, ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	if owner == "" || repo == "" || number <= 0 {
		return snap, fmt.Errorf("invalid issue reference %s/%s#%d", owner, repo, number)
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d", c.apiBase, owner, repo, number)
	status, raw, err := c.do(ctx, http.MethodGet, endpoint, "application/vnd.github+json", nil, 256<<10)
	if err != nil {
		return snap, err
	}
	if status < 200 || status >= 300 {
		return snap, fmt.Errorf("github get issue %s/%s#%d status %d: %s", owner, repo, number, status, strings.TrimSpace(string(raw)))
	}
	var payload githubIssuePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return snap, fmt.Errorf("decode issue %s/%s#%d: %w", owner, repo, number, err)
	}
	if len(payload.PullRequest) > 0 && strings.TrimSpace(string(payload.PullRequest)) != "null" {
		return snap, fmt.Errorf("%s/%s#%d is a pull request, not an issue", owner, repo, number)
	}
	snap = decodeIssueSnapshot(owner, repo, payload)
	snap.Comments = c.fetchIssueComments(ctx, owner, repo, number)
	return snap, nil
}

func (c *PRReviewClient) fetchIssueComments(ctx context.Context, owner, repo string, number int) []PRComment {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments?per_page=30", c.apiBase, owner, repo, number)
	status, raw, err := c.do(ctx, http.MethodGet, endpoint, "application/vnd.github+json", nil, 256<<10)
	if err != nil || status < 200 || status >= 300 {
		return nil
	}
	var items []struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	var out []PRComment
	for _, it := range items {
		if strings.TrimSpace(it.Body) == "" {
			continue
		}
		out = append(out, PRComment{
			ID:        it.ID,
			Author:    strings.TrimSpace(it.User.Login),
			Body:      strings.TrimSpace(it.Body),
			CreatedAt: it.CreatedAt,
		})
	}
	return out
}

// CloseIssue transitions an open GitHub issue to closed with the given state_reason ("completed" or "not_planned").
func (c *PRReviewClient) CloseIssue(ctx context.Context, owner, repo string, number int, reason string) error {
	if !c.Enabled() {
		return ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	if owner == "" || repo == "" || number <= 0 {
		return fmt.Errorf("invalid issue reference %s/%s#%d", owner, repo, number)
	}
	stateReason := strings.ToLower(strings.TrimSpace(reason))
	if stateReason != "not_planned" {
		stateReason = "completed"
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d", c.apiBase, owner, repo, number)
	status, raw, err := c.do(ctx, http.MethodPatch, endpoint, "application/vnd.github+json", map[string]any{
		"state":        "closed",
		"state_reason": stateReason,
	}, 64<<10)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("github close issue %s/%s#%d status %d: %s", owner, repo, number, status, strings.TrimSpace(string(raw)))
	}
	return nil
}

// CreateIssue opens a new standalone GitHub issue with optional labels and returns its snapshot.
func (c *PRReviewClient) CreateIssue(ctx context.Context, owner, repo, title, body string, labels []string) (IssueSnapshot, error) {
	var snap IssueSnapshot
	if !c.Enabled() {
		return snap, ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	title = strings.TrimSpace(title)
	if owner == "" || repo == "" || title == "" {
		return snap, fmt.Errorf("owner, repo, and title are required")
	}
	reqBody := map[string]any{
		"title": title,
		"body":  strings.TrimSpace(body),
	}
	var cleanLabels []string
	for _, lb := range labels {
		if trimmed := strings.TrimSpace(lb); trimmed != "" {
			cleanLabels = append(cleanLabels, trimmed)
		}
	}
	if len(cleanLabels) > 0 {
		reqBody["labels"] = cleanLabels
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues", c.apiBase, owner, repo)
	status, raw, err := c.do(ctx, http.MethodPost, endpoint, "application/vnd.github+json", reqBody, 256<<10)
	if err != nil {
		return snap, err
	}
	if status < 200 || status >= 300 {
		return snap, fmt.Errorf("github create issue %s/%s status %d: %s", owner, repo, status, strings.TrimSpace(string(raw)))
	}
	var payload githubIssuePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return snap, fmt.Errorf("decode created issue %s/%s: %w", owner, repo, err)
	}
	return decodeIssueSnapshot(owner, repo, payload), nil
}

// AddIssueLabels applies one or more labels to a GitHub issue (creating missing labels if needed).
func (c *PRReviewClient) AddIssueLabels(ctx context.Context, owner, repo string, number int, labels []string) error {
	if !c.Enabled() {
		return ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	if owner == "" || repo == "" || number <= 0 {
		return fmt.Errorf("invalid issue reference %s/%s#%d", owner, repo, number)
	}
	var clean []string
	for _, lb := range labels {
		if trimmed := strings.TrimSpace(lb); trimmed != "" {
			clean = append(clean, trimmed)
		}
	}
	if len(clean) == 0 {
		return nil
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/labels", c.apiBase, owner, repo, number)
	status, raw, err := c.do(ctx, http.MethodPost, endpoint, "application/vnd.github+json", map[string]any{
		"labels": clean,
	}, 64<<10)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("github add labels %s/%s#%d status %d: %s", owner, repo, number, status, strings.TrimSpace(string(raw)))
	}
	return nil
}

// RemoveIssueLabel removes a single label from a GitHub issue; a 404 (label already absent) is treated as success.
func (c *PRReviewClient) RemoveIssueLabel(ctx context.Context, owner, repo string, number int, label string) error {
	if !c.Enabled() {
		return ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	label = strings.TrimSpace(label)
	if owner == "" || repo == "" || number <= 0 || label == "" {
		return fmt.Errorf("invalid issue label removal %s/%s#%d %q", owner, repo, number, label)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/labels/%s", c.apiBase, owner, repo, number, url.PathEscape(label))
	status, raw, err := c.do(ctx, http.MethodDelete, endpoint, "application/vnd.github+json", nil, 64<<10)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound || (status >= 200 && status < 300) {
		return nil
	}
	return fmt.Errorf("github remove label %q on %s/%s#%d status %d: %s", label, owner, repo, number, status, strings.TrimSpace(string(raw)))
}

// RepoContent represents either a directory listing or decoded text file fetched from a GitHub repository.
type RepoContent struct {
	Path    string   `json:"path"`
	Kind    string   `json:"kind"` // "file" | "dir"
	Entries []string `json:"entries,omitempty"`
	Content string   `json:"content,omitempty"`
}

// GetRepoContent fetches a directory listing or UTF-8 text file (capped at 16 KiB) from a repository's default branch.
func (c *PRReviewClient) GetRepoContent(ctx context.Context, owner, repo, filePath string) (RepoContent, error) {
	var out RepoContent
	if !c.Enabled() {
		return out, ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	if owner == "" || repo == "" {
		return out, fmt.Errorf("owner and repo are required")
	}
	cleanPath := strings.Trim(strings.TrimSpace(filePath), "/")
	if strings.Contains(cleanPath, "..") {
		return out, fmt.Errorf("invalid repository path %q", filePath)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/contents", c.apiBase, owner, repo)
	if cleanPath != "" {
		var escaped []string
		for _, seg := range strings.Split(cleanPath, "/") {
			if seg != "" {
				escaped = append(escaped, url.PathEscape(seg))
			}
		}
		endpoint += "/" + strings.Join(escaped, "/")
	}
	status, raw, err := c.do(ctx, http.MethodGet, endpoint, "application/vnd.github+json", nil, 256<<10)
	if err != nil {
		return out, err
	}
	if status < 200 || status >= 300 {
		return out, fmt.Errorf("github get content %s/%s:%s status %d: %s", owner, repo, cleanPath, status, strings.TrimSpace(string(raw)))
	}

	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "[") {
		var items []struct {
			Name string `json:"name"`
			Path string `json:"path"`
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &items); err != nil {
			return out, fmt.Errorf("decode directory %s/%s:%s: %w", owner, repo, cleanPath, err)
		}
		entries := make([]string, 0, len(items))
		for _, it := range items {
			label := it.Path
			if label == "" {
				label = it.Name
			}
			if it.Type == "dir" {
				label += "/"
			}
			entries = append(entries, label)
		}
		return RepoContent{
			Path:    cleanPath,
			Kind:    "dir",
			Entries: entries,
		}, nil
	}

	var fileResp struct {
		Path     string `json:"path"`
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(raw, &fileResp); err != nil {
		return out, fmt.Errorf("decode file %s/%s:%s: %w", owner, repo, cleanPath, err)
	}
	decoded := fileResp.Content
	if strings.EqualFold(strings.TrimSpace(fileResp.Encoding), "base64") {
		cleanB64 := strings.ReplaceAll(strings.ReplaceAll(fileResp.Content, "\n", ""), "\r", "")
		if b, dErr := base64.StdEncoding.DecodeString(cleanB64); dErr == nil {
			decoded = string(b)
		}
	}
	const maxFileBytes = 16 << 10
	if len(decoded) > maxFileBytes {
		decoded = decoded[:maxFileBytes] + "\n... (truncated)"
	}
	return RepoContent{
		Path:    fileResp.Path,
		Kind:    "file",
		Content: decoded,
	}, nil
}

// WorkflowRunSummary captures a completed GitHub Actions workflow run for CI health monitoring.
type WorkflowRunSummary struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Branch     string    `json:"branch"`
	HeadSHA    string    `json:"head_sha"`
	Conclusion string    `json:"conclusion"`
	URL        string    `json:"url"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// ListFailedWorkflowRuns returns recent failed or timed-out GitHub Actions workflow runs on the target branch
// (or the repository's default branch when branch is empty). Requires only Actions: Read permission.
func (c *PRReviewClient) ListFailedWorkflowRuns(ctx context.Context, owner, repo, branch string, limit int) ([]WorkflowRunSummary, error) {
	if !c.Enabled() {
		return nil, ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	if owner == "" || repo == "" {
		return nil, fmt.Errorf("owner and repo are required")
	}
	if limit <= 0 {
		limit = 10
	}
	if limit > 30 {
		limit = 30
	}
	targetBranch := strings.TrimSpace(branch)
	if targetBranch == "" {
		targetBranch = c.fetchDefaultBranch(ctx, owner, repo)
	}
	params := url.Values{}
	params.Set("status", "completed")
	params.Set("per_page", strconv.Itoa(limit))
	if targetBranch != "" {
		params.Set("branch", targetBranch)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/actions/runs?%s", c.apiBase, owner, repo, params.Encode())
	status, raw, err := c.do(ctx, http.MethodGet, endpoint, "application/vnd.github+json", nil, 256<<10)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("github list workflow runs %s/%s status %d: %s", owner, repo, status, strings.TrimSpace(string(raw)))
	}
	var resp struct {
		WorkflowRuns []struct {
			ID         int64     `json:"id"`
			Name       string    `json:"name"`
			HeadBranch string    `json:"head_branch"`
			HeadSHA    string    `json:"head_sha"`
			Conclusion string    `json:"conclusion"`
			HTMLURL    string    `json:"html_url"`
			UpdatedAt  time.Time `json:"updated_at"`
		} `json:"workflow_runs"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode workflow runs %s/%s: %w", owner, repo, err)
	}
	// Only report failures on the latest run per workflow name on targetBranch so already-fixed workflows
	// and temporary feature/PR branches do not produce false-positive CI outage alerts.
	latestByWorkflow := make(map[string]bool)
	var failed []WorkflowRunSummary
	for _, r := range resp.WorkflowRuns {
		if targetBranch != "" && !strings.EqualFold(strings.TrimSpace(r.HeadBranch), targetBranch) {
			continue
		}
		wfKey := strings.ToLower(strings.TrimSpace(r.Name))
		if latestByWorkflow[wfKey] {
			continue
		}
		latestByWorkflow[wfKey] = true
		conc := strings.ToLower(strings.TrimSpace(r.Conclusion))
		if conc == "failure" || conc == "timed_out" || conc == "startup_failure" {
			failed = append(failed, WorkflowRunSummary{
				ID:         r.ID,
				Name:       strings.TrimSpace(r.Name),
				Branch:     strings.TrimSpace(r.HeadBranch),
				HeadSHA:    strings.TrimSpace(r.HeadSHA),
				Conclusion: conc,
				URL:        strings.TrimSpace(r.HTMLURL),
				UpdatedAt:  r.UpdatedAt,
			})
		}
	}
	return failed, nil
}

func (c *PRReviewClient) fetchDefaultBranch(ctx context.Context, owner, repo string) string {
	repoURL := fmt.Sprintf("%s/repos/%s/%s", c.apiBase, owner, repo)
	status, raw, err := c.do(ctx, http.MethodGet, repoURL, "application/vnd.github+json", nil, 128<<10)
	if err == nil && status >= 200 && status < 300 {
		var repoResp struct {
			DefaultBranch string `json:"default_branch"`
		}
		if json.Unmarshal(raw, &repoResp) == nil && strings.TrimSpace(repoResp.DefaultBranch) != "" {
			return strings.TrimSpace(repoResp.DefaultBranch)
		}
	}
	return "main"
}

// IsRepoPrivate reports whether the GitHub repository is private.
// Callers should fail closed and treat errors as public.
func (c *PRReviewClient) IsRepoPrivate(ctx context.Context, owner, repo string) (bool, error) {
	if !c.Enabled() {
		return false, ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	if owner == "" || repo == "" {
		return false, fmt.Errorf("owner and repo are required")
	}
	repoURL := fmt.Sprintf("%s/repos/%s/%s", c.apiBase, owner, repo)
	status, raw, err := c.do(ctx, http.MethodGet, repoURL, "application/vnd.github+json", nil, 128<<10)
	if err != nil {
		return false, err
	}
	if status < 200 || status >= 300 {
		return false, fmt.Errorf("github get repo visibility %s/%s status %d: %s", owner, repo, status, strings.TrimSpace(string(raw)))
	}
	var repoResp struct {
		Private bool `json:"private"`
	}
	if err := json.Unmarshal(raw, &repoResp); err != nil {
		return false, fmt.Errorf("decode repo visibility %s/%s: %w", owner, repo, err)
	}
	return repoResp.Private, nil
}

// GetDefaultBranchHeadSHA returns the repository's default branch name and its current HEAD commit SHA.
func (c *PRReviewClient) GetDefaultBranchHeadSHA(ctx context.Context, owner, repo string) (branch string, sha string, err error) {
	if !c.Enabled() {
		return "", "", ErrNotConfigured
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	if owner == "" || repo == "" {
		return "", "", fmt.Errorf("owner and repo are required")
	}
	repoURL := fmt.Sprintf("%s/repos/%s/%s", c.apiBase, owner, repo)
	status, raw, err := c.do(ctx, http.MethodGet, repoURL, "application/vnd.github+json", nil, 128<<10)
	if err != nil {
		return "", "", err
	}
	if status < 200 || status >= 300 {
		return "", "", fmt.Errorf("github get repo %s/%s status %d: %s", owner, repo, status, strings.TrimSpace(string(raw)))
	}
	var repoResp struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(raw, &repoResp); err != nil {
		return "", "", fmt.Errorf("decode repo %s/%s: %w", owner, repo, err)
	}
	branch = strings.TrimSpace(repoResp.DefaultBranch)
	if branch == "" {
		branch = "main"
	}
	commitURL := fmt.Sprintf("%s/repos/%s/%s/commits/%s", c.apiBase, owner, repo, url.PathEscape(branch))
	cStatus, cRaw, cErr := c.do(ctx, http.MethodGet, commitURL, "application/vnd.github+json", nil, 128<<10)
	if cErr != nil {
		return branch, "", cErr
	}
	if cStatus < 200 || cStatus >= 300 {
		return branch, "", fmt.Errorf("github get head commit %s/%s@%s status %d: %s", owner, repo, branch, cStatus, strings.TrimSpace(string(cRaw)))
	}
	var commitResp struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(cRaw, &commitResp); err != nil {
		return branch, "", fmt.Errorf("decode head commit %s/%s@%s: %w", owner, repo, branch, err)
	}
	return branch, strings.TrimSpace(commitResp.SHA), nil
}
