package ghostbook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// CommitSummary represents one Git commit returned by Ghostbook list_recent_changes.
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
	http        *http.Client
}

func NewClient(baseURL, bearerToken string) *Client {
	return &Client{
		baseURL:     strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		bearerToken: strings.TrimSpace(bearerToken),
		http:        &http.Client{Timeout: 20 * time.Second},
	}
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
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "patch_chapter",
			"arguments": map[string]any{
				"slug":           slug,
				"commit_message": message,
				"new_text":       content,
			},
		},
	})
	if err != nil {
		return err
	}
	_, err = c.postMCP(ctx, payload)
	return err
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

func (c *Client) postMCP(ctx context.Context, body []byte) (string, error) {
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
		return "", fmt.Errorf("ghostbook mcp status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return unwrapMCPText(string(raw)), nil
}

func unwrapMCPText(raw string) string {
	body := strings.TrimSpace(raw)
	// Handle MCP Streamable HTTP SSE frames (event: message\ndata: {...}).
	if strings.Contains(body, "data:") {
		for _, line := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "data:") {
				candidate := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if strings.HasPrefix(candidate, "{") {
					body = candidate
					break
				}
			}
		}
	}
	var rpc struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &rpc); err == nil && len(rpc.Result.Content) > 0 {
		var parts []string
		for _, item := range rpc.Result.Content {
			if t := strings.TrimSpace(item.Text); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return body
}
