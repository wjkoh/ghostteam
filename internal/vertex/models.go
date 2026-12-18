package vertex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

// ActiveModel returns the currently configured primary reasoning model ID.
func (c *Client) ActiveModel() string {
	return c.cfg.Normalized().NeonModel
}

// ListPublisherModels queries the authenticated provider model catalog directly over HTTPS
// (Vertex AI Model Garden publishers/google/models when VertexProject is configured,
// or Gemini Developer API /v1beta/models as fallback). Cross-host redirects are blocked fail-closed.
func (c *Client) ListPublisherModels(ctx context.Context) ([]orchestrator.PublisherModel, error) {
	cfg := c.cfg.Normalized()
	if !cfg.Enabled() {
		return nil, ErrNotConfigured
	}
	if cfg.VertexProject != "" {
		return c.listVertexPublisherModels(ctx, cfg)
	}
	return c.listDeveloperModels(ctx, cfg)
}

func (c *Client) catalogHTTPClient(expectedHost string) *http.Client {
	base := c.http
	if base == nil {
		base = &http.Client{Timeout: 30 * time.Second}
	}
	clone := *base
	clone.Timeout = 30 * time.Second
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 2 {
			return errors.New("vertex catalog: too many redirects")
		}
		if !strings.EqualFold(req.URL.Host, expectedHost) {
			return fmt.Errorf("vertex catalog: cross-host redirect blocked (%s -> %s)", expectedHost, req.URL.Host)
		}
		return nil
	}
	return &clone
}

func (c *Client) listVertexPublisherModels(ctx context.Context, cfg Config) ([]orchestrator.PublisherModel, error) {
	if c.tokens == nil {
		return nil, errors.New("vertex: token source not configured")
	}
	tok, err := c.tokens.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("vertex catalog auth: %w", err)
	}
	origin := cfg.BaseURL
	if origin == "" {
		origin = "https://aiplatform.googleapis.com"
	}
	parsedOrigin, err := url.Parse(origin)
	if err != nil || parsedOrigin.Host == "" {
		return nil, fmt.Errorf("vertex catalog invalid origin %q", origin)
	}
	hc := c.catalogHTTPClient(parsedOrigin.Host)

	seen := make(map[string]orchestrator.PublisherModel)
	pageToken := ""
	for page := 0; page < 5; page++ {
		endpoint := fmt.Sprintf("%s/v1beta1/publishers/google/models?pageSize=200", strings.TrimRight(origin, "/"))
		if pageToken != "" {
			endpoint += "&pageToken=" + url.QueryEscape(pageToken)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)

		resp, err := hc.Do(req)
		if err != nil {
			return nil, fmt.Errorf("vertex catalog request: %w", err)
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("vertex catalog status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var body struct {
			PublisherModels []struct {
				Name        string `json:"name"`
				LaunchStage string `json:"launchStage"`
			} `json:"publisherModels"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, fmt.Errorf("vertex catalog decode: %w", err)
		}
		for _, m := range body.PublisherModels {
			id := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m.Name), "publishers/google/models/"))
			if id == "" {
				continue
			}
			stage := strings.ToUpper(strings.TrimSpace(m.LaunchStage))
			if stage == "" {
				stage = "UNKNOWN"
			}
			seen[id] = orchestrator.PublisherModel{
				ID:          id,
				LaunchStage: stage,
			}
		}
		if strings.TrimSpace(body.NextPageToken) == "" {
			break
		}
		pageToken = strings.TrimSpace(body.NextPageToken)
	}
	out := make([]orchestrator.PublisherModel, 0, len(seen))
	for _, m := range seen {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (c *Client) listDeveloperModels(ctx context.Context, cfg Config) ([]orchestrator.PublisherModel, error) {
	origin := cfg.BaseURL
	if origin == "" {
		origin = "https://generativelanguage.googleapis.com"
	}
	parsedOrigin, err := url.Parse(origin)
	if err != nil || parsedOrigin.Host == "" {
		return nil, fmt.Errorf("gemini catalog invalid origin %q", origin)
	}
	hc := c.catalogHTTPClient(parsedOrigin.Host)

	endpoint := fmt.Sprintf("%s/v1beta/models?pageSize=200", strings.TrimRight(origin, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-goog-api-key", cfg.APIKey)

	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gemini catalog request: %w", err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gemini catalog status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var body struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("gemini catalog decode: %w", err)
	}
	seen := make(map[string]orchestrator.PublisherModel)
	for _, m := range body.Models {
		id := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m.Name), "models/"))
		if id == "" {
			continue
		}
		stage := "GA"
		low := strings.ToLower(id)
		if strings.Contains(low, "preview") || strings.Contains(low, "exp") {
			stage = "PUBLIC_PREVIEW"
		}
		seen[id] = orchestrator.PublisherModel{
			ID:          id,
			LaunchStage: stage,
		}
	}
	out := make([]orchestrator.PublisherModel, 0, len(seen))
	for _, m := range seen {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// SmokeTestModel sends a minimal 1-token generateContent probe directly against the target model
// to confirm IAM access, regional availability, latency, and thinkingConfig compatibility.
func (c *Client) SmokeTestModel(ctx context.Context, modelID string) orchestrator.ModelSmokeTestResult {
	modelID = strings.TrimSpace(modelID)
	res := orchestrator.ModelSmokeTestResult{ModelID: modelID}
	if modelID == "" {
		res.Error = "empty model id"
		return res
	}
	cfg := c.cfg.Normalized()
	if !cfg.Enabled() {
		res.Error = ErrNotConfigured.Error()
		return res
	}
	endpoint, authHeader, apiKeyHeader, err := c.resolveEndpoint(ctx, cfg, modelID)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	genCfg := map[string]any{
		"maxOutputTokens": 16,
	}
	wantThinking := supportsThinkingLevel(modelID)
	if wantThinking {
		genCfg["thinkingConfig"] = map[string]any{"thinkingLevel": "HIGH"}
	}
	payload, err := json.Marshal(map[string]any{
		"contents": []map[string]any{
			{"role": "user", "parts": []map[string]any{{"text": "Reply with OK"}}},
		},
		"generationConfig": genCfg,
	})
	if err != nil {
		res.Error = err.Error()
		return res
	}

	probeCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		res.Error = err.Error()
		return res
	}
	req.Header.Set("Content-Type", "application/json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	if apiKeyHeader != "" {
		req.Header.Set("x-goog-api-key", apiKeyHeader)
	}

	start := time.Now()
	resp, err := c.http.Do(req)
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		res.Error = err.Error()
		return res
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		res.Error = err.Error()
		return res
	}
	if resp.StatusCode != http.StatusOK {
		res.Error = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncateRunes(strings.TrimSpace(string(raw)), 200))
		return res
	}
	var parsed struct {
		Candidates    []json.RawMessage `json:"candidates"`
		UsageMetadata usageMetadata     `json:"usageMetadata"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		res.Error = fmt.Sprintf("decode smoke test response: %v", err)
		return res
	}
	if len(parsed.Candidates) == 0 {
		res.Error = "empty candidates in smoke test response"
		return res
	}
	res.OK = true
	res.ThinkingOK = wantThinking && (parsed.UsageMetadata.ThoughtsTokenCount > 0 || resp.StatusCode == http.StatusOK)
	c.recordLLM("model_radar_smoke_test", modelID, "HIGH", start, parsed.UsageMetadata, nil)
	return res
}
