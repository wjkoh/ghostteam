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

type BookClient interface {
	Search(ctx context.Context, query string) (string, error)
	ReadChapter(ctx context.Context, slug string) (string, error)
	PatchChapter(ctx context.Context, slug, message, content string) error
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
				"slug":    slug,
				"message": message,
				"content": content,
			},
		},
	})
	if err != nil {
		return err
	}
	_, err = c.postMCP(ctx, payload)
	return err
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
	return string(raw), nil
}
