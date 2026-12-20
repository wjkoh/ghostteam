package ghostbook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// CommitSummary represents one Git commit returned by GhostBook list_recent_changes.
type CommitSummary struct {
	CommitSHA     string   `json:"commit_sha"`
	FullSHA       string   `json:"full_sha"`
	AuthorName    string   `json:"author_name"`
	AuthorEmail   string   `json:"author_email"`
	CommitMessage string   `json:"commit_message"`
	FilesChanged  []string `json:"files_changed"`
	TimestampISO  string   `json:"timestamp_iso"`
}

// BookWatcher is an optional extension of BookClient for change-triggered Master Book guardianship.
type BookWatcher interface {
	ListRecentChanges(ctx context.Context, limit int) ([]CommitSummary, error)
	GetCommitDiff(ctx context.Context, commitSHA string) (string, error)
}

// BookCreator is an optional extension of BookClient for creating standalone chapters (e.g. Appendix G briefings).
type BookCreator interface {
	CreateChapter(ctx context.Context, slug, title, parentSlug, partTitle, commitMessage, initialMarkdown string) error
}

// OntologyClient is an optional extension of BookClient for GhostBook knowledge graph
// inspection, src/ONTOLOGY.json mutations, and live MCP tool discovery.
type OntologyClient interface {
	ListMCPTools(ctx context.Context) ([]string, error)
	QueryGraph(ctx context.Context, args map[string]any) (string, error)
	UpdateOntology(ctx context.Context, args map[string]any) (string, error)
}

// BookHealthAuditor is an optional extension of BookClient for read-only Master Book health audits.
type BookHealthAuditor interface {
	AuditBookHealth(ctx context.Context, maxFindings int) (string, error)
}

type BookClient interface {
	Search(ctx context.Context, query string) (string, error)
	TableOfContents(ctx context.Context) (string, error)
	ReadChapter(ctx context.Context, slug string) (string, error)
	PatchChapter(ctx context.Context, slug, message, content string) error
	PatchChapterSurgical(ctx context.Context, slug, commitMessage, expectedSHA, oldText, newText string) error
}

type Client struct {
	baseURL     string
	bearerToken string
	authorName  string
	http        *http.Client
}

func NewClient(baseURL, bearerToken string) *Client {
	return &Client{
		baseURL:     strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		bearerToken: strings.TrimSpace(bearerToken),
		http:        &http.Client{Timeout: 20 * time.Second},
	}
}

// SetAuthorName sets an explicit author_name override sent on patch_chapter and create_chapter MCP calls.
func (c *Client) SetAuthorName(name string) {
	c.authorName = strings.TrimSpace(name)
}

func (c *Client) Search(ctx context.Context, query string) (string, error) {
	if c.baseURL == "" {
		return "", nil
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "search_book",
			"arguments": map[string]any{
				"query": query,
				"limit": 5,
			},
		},
	})
	if err != nil {
		return "", err
	}
	return c.postMCP(ctx, payload)
}

func (c *Client) TableOfContents(ctx context.Context) (string, error) {
	if c.baseURL == "" {
		return "", nil
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "get_table_of_contents",
			"arguments": map[string]any{},
		},
	})
	if err != nil {
		return "", err
	}
	return c.postMCP(ctx, payload)
}

func (c *Client) ReadChapter(ctx context.Context, slug string) (string, error) {
	if c.baseURL == "" {
		return "", nil
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "read_chapter",
			"arguments": map[string]any{
				"slug": slug,
			},
		},
	})
	if err != nil {
		return "", err
	}
	return c.postMCP(ctx, payload)
}

func (c *Client) PatchChapter(ctx context.Context, slug, message, content string) error {
	if c.baseURL == "" {
		return nil
	}
	content = strings.TrimSpace(content)
	if content == "" {
		return nil
	}

	// GhostBook's patch_chapter requires surgical old_text/new_text replacement.
	// Read the current chapter, anchor on its unique trailing block, and append cleanly.
	if rawChap, err := c.ReadChapter(ctx, slug); err == nil {
		var chap struct {
			ContentMarkdown   string `json:"content_markdown"`
			Markdown          string `json:"markdown"`
			RevisionSHA       string `json:"revision_sha"`
			LatestRevisionSHA string `json:"latest_revision_sha"`
		}
		if json.Unmarshal([]byte(rawChap), &chap) == nil {
			md := chap.ContentMarkdown
			if md == "" {
				md = chap.Markdown
			}
			sha := strings.TrimSpace(chap.RevisionSHA)
			if sha == "" {
				sha = strings.TrimSpace(chap.LatestRevisionSHA)
			}
			if anchor := findUniqueTrailingAnchor(md); anchor != "" {
				return c.PatchChapterSurgical(ctx, slug, message, sha, anchor, anchor+"\n\n"+content)
			}
		}
	}

	args := map[string]any{
		"slug":           slug,
		"commit_message": message,
		"new_text":       content,
	}
	if c.authorName != "" {
		args["author_name"] = c.authorName
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "patch_chapter",
			"arguments": args,
		},
	})
	if err != nil {
		return err
	}
	_, err = c.postMCP(ctx, payload)
	return err
}

func findUniqueTrailingAnchor(markdown string) string {
	trimmed := strings.TrimRight(markdown, "\r\n")
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	// Try increasingly longer trailing slices until the anchor matches uniquely in the chapter.
	for _, window := range []int{1, 2, 3, 5, 8, 15, len(lines)} {
		if window > len(lines) {
			window = len(lines)
		}
		cand := strings.TrimSpace(strings.Join(lines[len(lines)-window:], "\n"))
		if cand == "" {
			continue
		}
		if strings.Count(markdown, cand) == 1 {
			return cand
		}
	}
	return trimmed
}

func (c *Client) PatchChapterSurgical(ctx context.Context, slug, commitMessage, expectedSHA, oldText, newText string) error {
	if c.baseURL == "" {
		return nil
	}
	args := map[string]any{
		"slug":           slug,
		"commit_message": commitMessage,
		"old_text":       oldText,
		"new_text":       newText,
	}
	if strings.TrimSpace(expectedSHA) != "" {
		args["expected_revision_sha"] = strings.TrimSpace(expectedSHA)
	}
	if c.authorName != "" {
		args["author_name"] = c.authorName
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "patch_chapter",
			"arguments": args,
		},
	})
	if err != nil {
		return err
	}
	_, err = c.postMCP(ctx, payload)
	return err
}

func (c *Client) CreateChapter(ctx context.Context, slug, title, parentSlug, partTitle, commitMessage, initialMarkdown string) error {
	if c.baseURL == "" {
		return nil
	}
	args := map[string]any{
		"slug":             strings.TrimSpace(slug),
		"title":            strings.TrimSpace(title),
		"initial_markdown": strings.TrimSpace(initialMarkdown),
	}
	if strings.TrimSpace(parentSlug) != "" {
		args["parent_slug"] = strings.TrimSpace(parentSlug)
	}
	if strings.TrimSpace(partTitle) != "" {
		args["part_title"] = strings.TrimSpace(partTitle)
	}
	if strings.TrimSpace(commitMessage) != "" {
		args["commit_message"] = strings.TrimSpace(commitMessage)
	}
	if c.authorName != "" {
		args["author_name"] = c.authorName
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      8,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "create_chapter",
			"arguments": args,
		},
	})
	if err != nil {
		return err
	}
	_, err = c.postMCP(ctx, payload)
	return err
}

func (c *Client) ListRecentChanges(ctx context.Context, limit int) ([]CommitSummary, error) {
	if c.baseURL == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "list_recent_changes",
			"arguments": map[string]any{
				"limit": limit,
			},
		},
	})
	if err != nil {
		return nil, err
	}
	raw, err := c.postMCP(ctx, payload)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Commits []CommitSummary `json:"commits"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, fmt.Errorf("ghostbook parse recent changes: %w", err)
	}
	return parsed.Commits, nil
}

func (c *Client) GetCommitDiff(ctx context.Context, commitSHA string) (string, error) {
	if c.baseURL == "" || strings.TrimSpace(commitSHA) == "" {
		return "", nil
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "get_commit_diff",
			"arguments": map[string]any{
				"commit_sha": strings.TrimSpace(commitSHA),
			},
		},
	})
	if err != nil {
		return "", err
	}
	return c.postMCP(ctx, payload)
}

// ListMCPTools queries GhostBook's Streamable HTTP MCP tools/list endpoint and returns all advertised tool names.
func (c *Client) ListMCPTools(ctx context.Context) ([]string, error) {
	if c.baseURL == "" {
		return nil, nil
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      9,
		"method":  "tools/list",
		"params":  map[string]any{},
	})
	if err != nil {
		return nil, err
	}
	raw, err := c.postMCPRaw(ctx, payload)
	if err != nil {
		return nil, err
	}
	body := extractSSEJSONPayload(raw)
	var rpc struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &rpc); err != nil {
		return nil, fmt.Errorf("ghostbook parse tools/list: %w", err)
	}
	if rpc.Error != nil {
		return nil, fmt.Errorf("ghostbook mcp rpc error %d: %s", rpc.Error.Code, strings.TrimSpace(rpc.Error.Message))
	}
	out := make([]string, 0, len(rpc.Result.Tools))
	for _, t := range rpc.Result.Tools {
		if name := strings.TrimSpace(t.Name); name != "" {
			out = append(out, name)
		}
	}
	return out, nil
}

// QueryGraph queries GhostBook's derived knowledge graph via the query_graph MCP tool.
func (c *Client) QueryGraph(ctx context.Context, args map[string]any) (string, error) {
	if c.baseURL == "" {
		return "", nil
	}
	if args == nil {
		args = map[string]any{}
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "query_graph",
			"arguments": args,
		},
	})
	if err != nil {
		return "", err
	}
	return c.postMCP(ctx, payload)
}

// UpdateOntology applies optimistic-locked mutations to src/ONTOLOGY.json via GhostBook's update_ontology MCP tool.
func (c *Client) UpdateOntology(ctx context.Context, args map[string]any) (string, error) {
	if c.baseURL == "" {
		return "", nil
	}
	callArgs := make(map[string]any, len(args)+1)
	for k, v := range args {
		callArgs[k] = v
	}
	if c.authorName != "" {
		if existing, ok := callArgs["author_name"].(string); !ok || strings.TrimSpace(existing) == "" {
			callArgs["author_name"] = c.authorName
		}
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      11,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "update_ontology",
			"arguments": callArgs,
		},
	})
	if err != nil {
		return "", err
	}
	return c.postMCP(ctx, payload)
}

// AuditBookHealth invokes GhostBook's read-only audit_book_health MCP tool.
func (c *Client) AuditBookHealth(ctx context.Context, maxFindings int) (string, error) {
	if c.baseURL == "" {
		return "", nil
	}
	if maxFindings <= 0 {
		maxFindings = 20
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      12,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "audit_book_health",
			"arguments": map[string]any{
				"max_findings": maxFindings,
			},
		},
	})
	if err != nil {
		return "", err
	}
	return c.postMCP(ctx, payload)
}

// RolePreflightResult captures the outcome of a non-destructive GhostBook role-scope preflight check.
type RolePreflightResult struct {
	Role             string
	Configured       bool
	ReadOK           bool
	ReadOnlyEnforced bool
	Overprivileged   bool
	Err              error
}

// DryRunWriteProbe invokes patch_chapter with dry_run=true against a synthetic non-existent slug
// to verify write-scope enforcement with zero Git or SQLite mutation.
func (c *Client) DryRunWriteProbe(ctx context.Context) error {
	if c.baseURL == "" {
		return nil
	}
	args := map[string]any{
		"slug":           "__ghostteam_preflight_nonexistent_probe__",
		"commit_message": "preflight scope check (dry-run)",
		"old_text":       "__probe_old__",
		"new_text":       "__probe_new__",
		"dry_run":        true,
	}
	if c.authorName != "" {
		args["author_name"] = c.authorName
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      13,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "patch_chapter",
			"arguments": args,
		},
	})
	if err != nil {
		return err
	}
	_, err = c.postMCP(ctx, payload)
	return err
}

type mcpHTTPStatusError struct {
	StatusCode int
	Body       string
}

func (e *mcpHTTPStatusError) Error() string {
	return fmt.Sprintf("ghostbook mcp status %d: %s", e.StatusCode, e.Body)
}

// IsPermissionDeniedError reports whether an error returned by GhostBook indicates
// a scope or permission denial (e.g. HTTP 403 or MCP tool permission error).
func IsPermissionDeniedError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"status 403",
		"forbidden",
		"permission denied",
		"insufficient scope",
		"missing scope",
		"requires scope",
		"read-only",
		"not permitted",
		"access denied",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func isTransientProbeError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var statusErr *mcpHTTPStatusError
	if errors.As(err, &statusErr) {
		return statusErr.StatusCode >= 500 || statusErr.StatusCode == http.StatusTooManyRequests
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

// PreflightRoleScope verifies that a GhostBook client authenticates cleanly for read-only
// get_table_of_contents and, when expectReadOnly is true, fails closed with permission denied
// on a non-destructive dry-run write probe.
func (c *Client) PreflightRoleScope(ctx context.Context, role string, expectReadOnly bool) RolePreflightResult {
	res := RolePreflightResult{
		Role:       role,
		Configured: c != nil && strings.TrimSpace(c.baseURL) != "",
	}
	if !res.Configured {
		return res
	}
	if _, err := c.TableOfContents(ctx); err != nil {
		res.Err = fmt.Errorf("ghostbook %s read preflight failed: %w", role, err)
		return res
	}
	res.ReadOK = true
	if !expectReadOnly {
		return res
	}
	probeErr := c.DryRunWriteProbe(ctx)
	if probeErr != nil && isTransientProbeError(probeErr) {
		res.Err = fmt.Errorf("ghostbook %s dry-run write probe failed: %w", role, probeErr)
		return res
	}
	if probeErr != nil && IsPermissionDeniedError(probeErr) {
		res.ReadOnlyEnforced = true
		return res
	}
	res.Overprivileged = true
	if probeErr != nil {
		res.Err = fmt.Errorf("ghostbook %s dry-run write probe was not rejected with permission denied: %w", role, probeErr)
	} else {
		res.Err = fmt.Errorf("ghostbook %s dry-run write probe succeeded unexpectedly", role)
	}
	return res
}

func (c *Client) postMCPRaw(ctx context.Context, body []byte) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/mcp", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &mcpHTTPStatusError{
			StatusCode: resp.StatusCode,
			Body:       strings.TrimSpace(string(raw)),
		}
	}
	return string(raw), nil
}

func (c *Client) postMCP(ctx context.Context, body []byte) (string, error) {
	raw, err := c.postMCPRaw(ctx, body)
	if err != nil {
		return "", err
	}
	return unwrapMCPText(raw)
}

func extractSSEJSONPayload(raw string) string {
	body := strings.TrimSpace(raw)
	if strings.Contains(body, "data:") {
		for _, line := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "data:") {
				candidate := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if strings.HasPrefix(candidate, "{") {
					return candidate
				}
			}
		}
	}
	return body
}

func unwrapMCPText(raw string) (string, error) {
	body := extractSSEJSONPayload(raw)
	var rpc struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &rpc); err == nil {
		if rpc.Error != nil {
			return "", fmt.Errorf("ghostbook mcp rpc error %d: %s", rpc.Error.Code, strings.TrimSpace(rpc.Error.Message))
		}
		var parts []string
		for _, item := range rpc.Result.Content {
			if t := strings.TrimSpace(item.Text); t != "" {
				parts = append(parts, t)
			}
		}
		text := strings.Join(parts, "\n")
		if rpc.Result.IsError {
			if text == "" {
				text = body
			}
			return "", fmt.Errorf("ghostbook mcp tool error: %s", text)
		}
		if text != "" {
			return text, nil
		}
	}
	return body, nil
}
