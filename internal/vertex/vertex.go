package vertex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/email"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

const (
	defaultLocation      = "global"
	defaultDecisionModel = "gemini-decision-2"
	defaultNeonModel     = "gemini-4-neon"
	defaultMetadataURL   = "http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/token"
	maxResponseBytes     = 2 << 20
)

var (
	ErrNotConfigured = errors.New("vertex: neither VERTEX_PROJECT nor GEMINI_API_KEY is configured")
	ErrUpstream      = errors.New("vertex: upstream model request failed")
)

// Compile-time interface assertions against orchestrator ports.
var (
	_ orchestrator.DecisionGate            = (*DecisionGate)(nil)
	_ orchestrator.RelevanceScorer         = (*DecisionGate)(nil)
	_ orchestrator.Synthesizer             = (*Synthesizer)(nil)
	_ orchestrator.MeetingAudioTranscriber = (*Synthesizer)(nil)
	_ orchestrator.KnowledgeCompiler       = (*Compiler)(nil)
)

const inlineAudioThresholdBytes = 12 << 20 // 12 MiB inlineData cap; larger MP3s upload to GCS fileData

// Config configures keyless GCP Vertex AI workload identity and optional Gemini Developer API fallback.
type Config struct {
	APIKey         string
	VertexProject  string
	VertexLocation string
	DecisionModel  string
	NeonModel      string
	MediaBucket    string // Optional GCS bucket for large (>12 MiB) multimodal MP3 fileData URIs.
	BaseURL        string // Optional origin override for hermetic HTTP tests.
	GCSBaseURL     string // Optional GCS upload origin override for hermetic HTTP tests.
}

// ConfigFromEnv loads Vertex AI and Gemini configuration from process environment variables.
func ConfigFromEnv() Config {
	project := strings.TrimSpace(os.Getenv("VERTEX_PROJECT"))
	if project == "" {
		project = strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_PROJECT"))
	}
	return Config{
		APIKey:         strings.TrimSpace(os.Getenv("GEMINI_API_KEY")),
		VertexProject:  project,
		VertexLocation: strings.TrimSpace(os.Getenv("VERTEX_LOCATION")),
		DecisionModel:  strings.TrimSpace(os.Getenv("GEMINI_DECISION_MODEL")),
		NeonModel:      strings.TrimSpace(os.Getenv("GEMINI_NEON_MODEL")),
		MediaBucket:    strings.TrimSpace(os.Getenv("MEDIA_GCS_BUCKET")),
	}.Normalized()
}

// Normalized fills safe defaults for empty fields.
func (c Config) Normalized() Config {
	c.APIKey = strings.TrimSpace(c.APIKey)
	c.VertexProject = strings.TrimSpace(c.VertexProject)
	c.VertexLocation = strings.TrimSpace(c.VertexLocation)
	c.DecisionModel = strings.TrimSpace(c.DecisionModel)
	c.NeonModel = strings.TrimSpace(c.NeonModel)
	c.MediaBucket = strings.TrimPrefix(strings.TrimSpace(c.MediaBucket), "gs://")
	c.MediaBucket = strings.TrimRight(c.MediaBucket, "/")
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	c.GCSBaseURL = strings.TrimRight(strings.TrimSpace(c.GCSBaseURL), "/")

	if c.VertexLocation == "" {
		c.VertexLocation = defaultLocation
	}
	if c.DecisionModel == "" {
		c.DecisionModel = defaultDecisionModel
	}
	if c.NeonModel == "" {
		c.NeonModel = defaultNeonModel
	}
	return c
}

// Enabled reports whether either keyless Vertex AI or API-key Gemini access is configured.
func (c Config) Enabled() bool {
	return c.VertexProject != "" || c.APIKey != ""
}

// TokenSource mints OAuth2 Bearer tokens for keyless Vertex AI calls.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// MetadataTokenProvider caches short-lived OAuth2 Bearer tokens from the GCE metadata server.
type MetadataTokenProvider struct {
	mu      sync.Mutex
	token   string
	expiry  time.Time
	client  *http.Client
	metaURL string
	now     func() time.Time
}

// NewMetadataTokenProvider constructs a keyless GCE workload-identity token provider.
func NewMetadataTokenProvider() *MetadataTokenProvider {
	return &MetadataTokenProvider{
		client:  &http.Client{Timeout: 3 * time.Second},
		metaURL: defaultMetadataURL,
		now:     time.Now,
	}
}

// Token returns a cached or freshly minted GCE metadata Bearer token.
func (p *MetadataTokenProvider) Token(ctx context.Context) (string, error) {
	nowFn := p.now
	if nowFn == nil {
		nowFn = time.Now
	}
	p.mu.Lock()
	if p.token != "" && nowFn().Add(2*time.Minute).Before(p.expiry) {
		tok := p.token
		p.mu.Unlock()
		return tok, nil
	}
	p.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.metaURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")

	client := p.client
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("gce metadata token fetch: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gce metadata status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return "", err
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || strings.TrimSpace(parsed.AccessToken) == "" {
		return "", errors.New("invalid gce metadata token payload")
	}

	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	p.mu.Lock()
	p.token = strings.TrimSpace(parsed.AccessToken)
	p.expiry = nowFn().Add(ttl)
	p.mu.Unlock()
	return p.token, nil
}

// Client invokes Gemini models on keyless Vertex AI (preferred when VertexProject is set) or Developer API.
type Client struct {
	cfg    Config
	http   *http.Client
	tokens TokenSource
}

// NewClient constructs a Vertex AI / Gemini HTTP client with GCE workload-identity tokens.
func NewClient(cfg Config) *Client {
	return &Client{
		cfg:    cfg.Normalized(),
		http:   &http.Client{Timeout: 180 * time.Second},
		tokens: NewMetadataTokenProvider(),
	}
}

// SetHTTPClient overrides the underlying HTTP client (primarily for hermetic tests).
func (c *Client) SetHTTPClient(hc *http.Client) {
	if hc != nil {
		c.http = hc
	}
}

// SetTokenSource overrides the Bearer token provider (primarily for hermetic tests).
func (c *Client) SetTokenSource(ts TokenSource) {
	if ts != nil {
		c.tokens = ts
	}
}

// Config returns the normalized client configuration.
func (c *Client) Config() Config {
	return c.cfg
}

// Generate invokes the specified model with default thinking level (LOW for neon), optional system instructions, and inline multimodal payload.
func (c *Client) Generate(
	ctx context.Context,
	model string,
	systemPrompt string,
	userPrompt string,
	inlineMime string,
	inlineBytes []byte,
	jsonMode bool,
) (string, error) {
	return c.GenerateWithThinking(ctx, model, "", systemPrompt, userPrompt, inlineMime, inlineBytes, jsonMode)
}

// GenerateWithThinking invokes the specified model with an explicit thinkingLevel override (e.g. "LOW" or "HIGH" on neon).
func (c *Client) GenerateWithThinking(
	ctx context.Context,
	model string,
	thinkingLevel string,
	systemPrompt string,
	userPrompt string,
	inlineMime string,
	inlineBytes []byte,
	jsonMode bool,
) (string, error) {
	return c.generateWithMedia(ctx, model, thinkingLevel, systemPrompt, userPrompt, inlineMime, inlineBytes, "", jsonMode)
}

// UploadMediaToGCS uploads binary media (e.g. a 1-hour meeting MP3) to GCS using keyless GCE workload identity
// and returns the gs://bucket/object URI for Vertex AI fileData multimodal ingestion.
func (c *Client) UploadMediaToGCS(ctx context.Context, bucket, objectName, mimeType string, data []byte) (string, error) {
	bucket = strings.TrimPrefix(strings.TrimSpace(bucket), "gs://")
	bucket = strings.TrimRight(bucket, "/")
	objectName = strings.TrimLeft(strings.TrimSpace(objectName), "/")
	if bucket == "" || objectName == "" || len(data) == 0 {
		return "", errors.New("vertex: invalid gcs upload arguments")
	}
	if c.tokens == nil {
		return "", errors.New("vertex: token source not configured for gcs upload")
	}
	tok, err := c.tokens.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("vertex gcs auth: %w", err)
	}
	origin := c.cfg.Normalized().GCSBaseURL
	if origin == "" {
		origin = "https://storage.googleapis.com"
	}
	endpoint := fmt.Sprintf("%s/upload/storage/v1/b/%s/o?uploadType=media&name=%s",
		origin, url.PathEscape(bucket), url.QueryEscape(objectName))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if strings.TrimSpace(mimeType) == "" {
		mimeType = "application/octet-stream"
	}
	req.Header.Set("Content-Type", mimeType)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("vertex gcs upload: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return "", fmt.Errorf("vertex gcs upload status %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	return fmt.Sprintf("gs://%s/%s", bucket, objectName), nil
}

func (c *Client) generateWithMedia(
	ctx context.Context,
	model string,
	thinkingLevel string,
	systemPrompt string,
	userPrompt string,
	mediaMime string,
	inlineBytes []byte,
	fileURI string,
	jsonMode bool,
) (string, error) {
	cfg := c.cfg.Normalized()
	if !cfg.Enabled() {
		return "", ErrNotConfigured
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model = cfg.NeonModel
	}

	parts := []map[string]any{{"text": userPrompt}}
	if strings.TrimSpace(mediaMime) != "" {
		if strings.TrimSpace(fileURI) != "" {
			parts = append(parts, map[string]any{
				"fileData": map[string]any{
					"mimeType": strings.TrimSpace(mediaMime),
					"fileUri":  strings.TrimSpace(fileURI),
				},
			})
		} else if len(inlineBytes) > 0 {
			parts = append(parts, map[string]any{
				"inlineData": map[string]any{
					"mimeType": strings.TrimSpace(mediaMime),
					"data":     base64.StdEncoding.EncodeToString(inlineBytes),
				},
			})
		}
	}

	genCfg := map[string]any{}
	if strings.Contains(strings.ToLower(model), "neon") {
		level := strings.ToUpper(strings.TrimSpace(thinkingLevel))
		if level == "" {
			level = "LOW"
		}
		genCfg["thinkingConfig"] = map[string]any{
			"thinkingLevel": level,
		}
	}
	if jsonMode {
		genCfg["responseMimeType"] = "application/json"
	}

	bodyObj := map[string]any{
		"contents": []map[string]any{
			{"role": "user", "parts": parts},
		},
		"generationConfig": genCfg,
	}
	if strings.TrimSpace(systemPrompt) != "" {
		bodyObj["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": systemPrompt}},
		}
	}

	payload, err := json.Marshal(bodyObj)
	if err != nil {
		return "", err
	}

	endpoint, authHeader, apiKeyHeader, err := c.resolveEndpoint(ctx, cfg, model)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	if apiKeyHeader != "" {
		req.Header.Set("x-goog-api-key", apiKeyHeader)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUpstream, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: status %d: %s", ErrUpstream, resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}

	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text    string `json:"text"`
					Thought bool   `json:"thought"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil || len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
		return "", fmt.Errorf("%w: empty model response", ErrUpstream)
	}

	var out strings.Builder
	for _, p := range parsed.Candidates[0].Content.Parts {
		if p.Thought {
			continue
		}
		out.WriteString(p.Text)
	}
	text := strings.TrimSpace(out.String())
	if jsonMode {
		text = stripCodeFence(text)
	}
	if text == "" {
		return "", fmt.Errorf("%w: blank candidate text", ErrUpstream)
	}
	return text, nil
}

// DecisionAnswer holds a calibrated answer returned by the native Gemini Decisions API (/decisions, 0 output tokens).
type DecisionAnswer struct {
	Type       string  `json:"type"`
	Noul       float64 `json:"noul"`
	Choice     string  `json:"choice"`
	Confidence float64 `json:"confidence"`
}

// Decide calls the native Gemini Decisions API (POST .../decisions) with zero output tokens and calibrated probabilities.
func (c *Client) Decide(ctx context.Context, model, input string, questions map[string]any) (map[string]DecisionAnswer, error) {
	cfg := c.cfg.Normalized()
	if !cfg.Enabled() {
		return nil, ErrNotConfigured
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model = cfg.DecisionModel
	}
	payload, err := json.Marshal(map[string]any{
		"model":     model,
		"input":     input,
		"questions": questions,
	})
	if err != nil {
		return nil, err
	}
	endpoint, authHeader, apiKeyHeader, err := c.resolveDecisionsEndpoint(ctx, cfg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	if apiKeyHeader != "" {
		req.Header.Set("x-goog-api-key", apiKeyHeader)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUpstream, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: decisions status %d: %s", ErrUpstream, resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}
	var parsed struct {
		Answers   map[string]DecisionAnswer `json:"answers"`
		Decisions map[string]DecisionAnswer `json:"decisions"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return nil, fmt.Errorf("vertex decisions parse: %w", err)
	}
	if len(parsed.Answers) > 0 {
		return parsed.Answers, nil
	}
	if len(parsed.Decisions) > 0 {
		return parsed.Decisions, nil
	}
	return nil, fmt.Errorf("%w: empty decisions response", ErrUpstream)
}

func (c *Client) resolveDecisionsEndpoint(ctx context.Context, cfg Config) (endpoint, authHeader, apiKeyHeader string, err error) {
	if cfg.VertexProject != "" {
		if c.tokens == nil {
			return "", "", "", errors.New("vertex: token source not configured")
		}
		tok, err := c.tokens.Token(ctx)
		if err != nil {
			return "", "", "", fmt.Errorf("vertex auth: %w", err)
		}
		origin := cfg.BaseURL
		if origin == "" {
			if cfg.VertexLocation == "global" {
				origin = "https://aiplatform.googleapis.com"
			} else {
				origin = fmt.Sprintf("https://%s-aiplatform.googleapis.com", cfg.VertexLocation)
			}
		}
		endpoint = fmt.Sprintf("%s/v1/projects/%s/locations/%s/decisions", origin, cfg.VertexProject, cfg.VertexLocation)
		return endpoint, "Bearer " + tok, "", nil
	}
	origin := cfg.BaseURL
	if origin == "" {
		origin = "https://generativelanguage.googleapis.com"
	}
	endpoint = fmt.Sprintf("%s/v1beta/decisions", origin)
	return endpoint, "", cfg.APIKey, nil
}

func (c *Client) resolveEndpoint(ctx context.Context, cfg Config, model string) (endpoint, authHeader, apiKeyHeader string, err error) {
	// Prefer keyless GCP Vertex AI workload identity whenever VertexProject is configured.
	if cfg.VertexProject != "" {
		if c.tokens == nil {
			return "", "", "", errors.New("vertex: token source not configured")
		}
		tok, err := c.tokens.Token(ctx)
		if err != nil {
			return "", "", "", fmt.Errorf("vertex auth: %w", err)
		}
		origin := cfg.BaseURL
		if origin == "" {
			if cfg.VertexLocation == "global" {
				origin = "https://aiplatform.googleapis.com"
			} else {
				origin = fmt.Sprintf("https://%s-aiplatform.googleapis.com", cfg.VertexLocation)
			}
		}
		endpoint = fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/google/models/%s:generateContent",
			origin, cfg.VertexProject, cfg.VertexLocation, model)
		return endpoint, "Bearer " + tok, "", nil
	}

	origin := cfg.BaseURL
	if origin == "" {
		origin = "https://generativelanguage.googleapis.com"
	}
	endpoint = fmt.Sprintf("%s/v1beta/models/%s:generateContent", origin, model)
	return endpoint, "", cfg.APIKey, nil
}

// DecisionGate implements orchestrator.DecisionGate using Gemini Decision 2 over keyless Vertex AI,
// layered monotonically on top of the deterministic HeuristicGate guardrail.
type DecisionGate struct {
	client    *Client
	heuristic orchestrator.HeuristicGate
}

// NewDecisionGate constructs a Gemini Decision 2 contradiction gate.
func NewDecisionGate(client *Client) *DecisionGate {
	return &DecisionGate{client: client}
}

// CheckContradiction evaluates deterministic guardrails first, then calls native Gemini Decisions API
// (gemini-decision-2, 0 output tokens, calibrated probabilities) or falls back to generateContent for non-decision models.
// Deterministic conflict detections are monotonic and cannot be cleared by model output.
func (g *DecisionGate) CheckContradiction(ctx context.Context, chapter, text string) (orchestrator.ContradictionCheck, error) {
	if check, err := g.heuristic.CheckContradiction(ctx, chapter, text); err != nil {
		return check, err
	} else if check.Conflict {
		return check, nil
	}
	if strings.TrimSpace(text) == "" {
		return orchestrator.ContradictionCheck{Conflict: false}, nil
	}
	if g.client == nil {
		return orchestrator.ContradictionCheck{}, ErrNotConfigured
	}

	userPrompt := fmt.Sprintf("Target chapter: %s\nMessage:\n%s", strings.TrimSpace(chapter), strings.TrimSpace(text))
	if strings.Contains(strings.ToLower(g.client.cfg.DecisionModel), "decision") {
		answers, err := g.client.Decide(ctx, g.client.cfg.DecisionModel, userPrompt, map[string]any{
			"custody_conflict": map[string]any{
				"type":         "noul",
				"instructions": "Does this text contradict a zero-custody direct-wire architecture by requiring platform custody of client funds or mandatory private bank product registration that blocks external direct wires?",
			},
			"advisory_conflict": map[string]any{
				"type":         "noul",
				"instructions": "Does this text contradict non-advisory regulatory boundaries by proposing bespoke investment recommendations, licensed financial advice, or retail fund solicitation?",
			},
		})
		if err != nil {
			return orchestrator.ContradictionCheck{}, err
		}
		if a, ok := answers["custody_conflict"]; ok && a.Noul >= 0.70 {
			return orchestrator.ContradictionCheck{
				Conflict: true,
				Reason:   fmt.Sprintf("zero-custody invariant conflict detected by %s (p=%.2f)", g.client.cfg.DecisionModel, a.Noul),
			}, nil
		}
		if a, ok := answers["advisory_conflict"]; ok && a.Noul >= 0.70 {
			return orchestrator.ContradictionCheck{
				Conflict: true,
				Reason:   fmt.Sprintf("non-advisory boundary conflict detected by %s (p=%.2f)", g.client.cfg.DecisionModel, a.Noul),
			}, nil
		}
		return orchestrator.ContradictionCheck{Conflict: false}, nil
	}

	sysPrompt := "You are a strict compliance and specification invariant gate. " +
		"Determine whether the input message contradicts zero-custody architecture, non-advisory regulatory boundaries, " +
		"or direct settlement rail assumptions. Respond ONLY with JSON: {\"conflict\": boolean, \"reason\": string}."

	raw, err := g.client.Generate(ctx, g.client.cfg.DecisionModel, sysPrompt, userPrompt, "", nil, true)
	if err != nil {
		return orchestrator.ContradictionCheck{}, err
	}

	var parsed struct {
		Conflict bool   `json:"conflict"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return orchestrator.ContradictionCheck{}, fmt.Errorf("vertex decision parse: %w", err)
	}
	return orchestrator.ContradictionCheck{
		Conflict: parsed.Conflict,
		Reason:   strings.TrimSpace(parsed.Reason),
	}, nil
}

// ScoreInterestRelevance scores whether a Master Book change, meeting, or staging release directly matches
// a teammate's actual job function, career background, and configured interests AND is important enough to
// interrupt them, using native gemini-decision-2 (0 output tokens, calibrated probability).
func (g *DecisionGate) ScoreInterestRelevance(ctx context.Context, userName, roleProfile string, interests []string, eventSummary string) (float64, error) {
	if g.client == nil || len(interests) == 0 || strings.TrimSpace(eventSummary) == "" {
		return 0, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Teammate: %s\n", strings.TrimSpace(userName))
	if strings.TrimSpace(roleProfile) != "" {
		fmt.Fprintf(&b, "Profile: %s\n", strings.TrimSpace(roleProfile))
	}
	fmt.Fprintf(&b, "Interests: %s\n\nUpdate:\n%s", strings.Join(interests, ", "), truncateRunes(strings.TrimSpace(eventSummary), 3000))
	if strings.Contains(strings.ToLower(g.client.cfg.DecisionModel), "decision") {
		answers, err := g.client.Decide(ctx, g.client.cfg.DecisionModel, b.String(), map[string]any{
			"high_relevance": map[string]any{
				"type":         "noul",
				"instructions": "Does this update contain substantive, directly relevant news matching BOTH this teammate's actual job function/career background AND their stated interests? Score LOW (< 0.4) if the update's core substance is outside their discipline (for example, do not send raw financial product structuring or fund allocation calls to a UI/UX designer unless concrete UI/UX, interface, or design-system findings are central, and do not send trivial housekeeping).",
			},
			"worth_interrupting": map[string]any{
				"type":         "noul",
				"instructions": "Is this update materially important and decision-relevant enough that the teammate would genuinely thank the AI agent for proactively DMing them right now rather than feeling notification fatigue?",
			},
		})
		if err != nil {
			return 0, err
		}
		rel := answers["high_relevance"].Noul
		worth := answers["worth_interrupting"].Noul
		if worth > 0 && worth < rel {
			return worth, nil
		}
		return rel, nil
	}
	return 0, nil
}

var _ orchestrator.OutreachImportanceScorer = (*DecisionGate)(nil)

// ScoreOutreachImportance gates any proposed proactive DM question or group post through native gemini-decision-2
// (0 output tokens) so only critically important, high-signal outreaches reach the Approval Inbox.
func (g *DecisionGate) ScoreOutreachImportance(ctx context.Context, kind, targetLabel, roleProfile, title, content string) (float64, error) {
	if g.client == nil || strings.TrimSpace(content) == "" {
		return 0, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Outreach kind: %s\nTarget recipient/group: %s\n", strings.TrimSpace(kind), strings.TrimSpace(targetLabel))
	if strings.TrimSpace(roleProfile) != "" {
		fmt.Fprintf(&b, "Recipient profile: %s\n", strings.TrimSpace(roleProfile))
	}
	if strings.TrimSpace(title) != "" {
		fmt.Fprintf(&b, "Topic: %s\n", strings.TrimSpace(title))
	}
	fmt.Fprintf(&b, "\nProposed outreach context:\n%s", truncateRunes(strings.TrimSpace(content), 3000))
	if strings.Contains(strings.ToLower(g.client.cfg.DecisionModel), "decision") {
		answers, err := g.client.Decide(ctx, g.client.cfg.DecisionModel, b.String(), map[string]any{
			"high_importance": map[string]any{
				"type":         "noul",
				"instructions": "Is this outreach critically important, high-signal, and decision-relevant enough to interrupt a busy teammate or project group? Score HIGH (>= 0.90) ONLY for core blockers, major verified external discovery calls, strategic alignment decisions, or verified staging releases. Score LOW (< 0.50) for routine check-ins, speculative questions, low-impact trivia, off-topic cross-team demos, or anything that can safely wait.",
			},
			"worth_interrupting": map[string]any{
				"type":         "noul",
				"instructions": "Would the recipient or group genuinely appreciate receiving this message right now rather than considering it unnecessary noise or notification fatigue?",
			},
		})
		if err != nil {
			return 0, err
		}
		imp := answers["high_importance"].Noul
		worth := answers["worth_interrupting"].Noul
		if worth < imp {
			return worth, nil
		}
		return imp, nil
	}
	return 0, nil
}

// Synthesizer implements orchestrator.Synthesizer using Gemini 4 Neon over keyless Vertex AI.
type Synthesizer struct {
	client  *Client
	bookURL string
}

// NewSynthesizer constructs a Gemini 4 Neon multimodal synthesizer for email summaries and voice transcription.
func NewSynthesizer(client *Client, bookURL string) *Synthesizer {
	return &Synthesizer{
		client:  client,
		bookURL: strings.TrimSpace(bookURL),
	}
}

// SummarizeEmail generates a concise 3-line summary bounded strictly by maxChars runes,
// passing the first PDF attachment inline to Gemini 4 Neon when present.
func (s *Synthesizer) SummarizeEmail(ctx context.Context, msg email.InboundEmail, maxChars int) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	if maxChars <= 0 {
		maxChars = 300
	}

	const maxInlinePDFBytes = 8 << 20
	var inlineMime string
	var inlineBytes []byte
	attNames := make([]string, 0, len(msg.Attachments))
	for _, a := range msg.Attachments {
		if name := strings.TrimSpace(a.Filename); name != "" {
			attNames = append(attNames, name)
		}
		if inlineMime == "" && strings.TrimSpace(a.Content) != "" &&
			(strings.Contains(strings.ToLower(a.ContentType), "application/pdf") ||
				strings.HasSuffix(strings.ToLower(strings.TrimSpace(a.Filename)), ".pdf")) {
			if decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(a.Content)); err == nil &&
				len(decoded) > 0 && len(decoded) <= maxInlinePDFBytes {
				inlineMime = "application/pdf"
				inlineBytes = decoded
			}
		}
	}

	sysPrompt := fmt.Sprintf(
		"Write a crisp 3-line summary numbered 1), 2), 3) in the same language as the email. "+
			"Keep the entire output strictly under %d characters. No markdown formatting, no filler.",
		maxChars,
	)
	var b strings.Builder
	fmt.Fprintf(&b, "Subject: %s\n", strings.TrimSpace(msg.Subject))
	if len(attNames) > 0 {
		fmt.Fprintf(&b, "Attachments: %s\n", strings.Join(attNames, ", "))
	}
	if s.bookURL != "" {
		fmt.Fprintf(&b, "Reference URL: %s\n", s.bookURL)
	}
	fmt.Fprintf(&b, "Body:\n%s", truncateRunes(strings.TrimSpace(msg.Text), 4000))

	out, err := s.client.Generate(ctx, s.client.cfg.NeonModel, sysPrompt, b.String(), inlineMime, inlineBytes, false)
	if err != nil {
		return "", err
	}
	return truncateRunes(strings.TrimSpace(out), maxChars), nil
}

// TelegramStyleRules defines the shared Strunk & White style guide enforced across every GhostTeam Telegram prompt.
const TelegramStyleRules = "Apply Strunk & White prose standards across both English and Korean: active voice, crisp 12-20 word sentences, omit needless words, positive form, and plain builder language over consultant fluff. " +
	"In Korean, use respectful honorifics with zero flattering adjectives or defensive preambles (never use 꼼꼼히, 무척, 귀중한, 이미 잘 알고 계시겠지만, or 관심 있으실 만한). " +
	"STRICT PUNCTUATION HYGIENE: ZERO inline parentheses (...), ZERO single quotes or scare quotes, ZERO em dashes (—), and ZERO middots (·) — use natural commas or conjunctions instead. Never mix Korean and English mid-sentence with parenthetical glosses. " +
	"Never expose internal ticket IDs or raw Markdown asterisks/backticks."

// TelegramHTMLRules enforces scannable mobile-first Telegram HTML layout across group recaps, summaries, and DM replies.
const TelegramHTMLRules = "Format using ONLY valid Telegram HTML tags: <b>, <i>, <code>, <blockquote>, and <a href=\"URL\">link text</a>. " +
	"DESIGN FOR MOBILE SCANNING: " +
	"1) Start with a short bold title on line 1 (<b>Title</b>), optionally followed on line 2 by a short italic date and participant line (<i>...</i>). " +
	"2) Insert a blank line between EVERY section so paragraphs never collapse into a dense wall of text. " +
	"3) Put each section lead-in on its own bold line followed by a newline and 1 to 2 crisp sentences (under 75 Korean characters or 25 English words per section). " +
	"4) In Korean, write natural numeric ranges with a tilde (50~60%, 2~3%, 2~3년) instead of clunky 50에서 60%. " +
	"5) When Master Book links apply, separate them with a blank line and a bold header (<b>Master Book 업데이트</b> or <b>Master Book Updates</b>), then wrap them inside one <blockquote> with strictly ONE clickable link per line (• <a href=\"URL\">Label</a>). Never place two links on the same line. " +
	"Escape literal ampersands as &amp;. Never use Markdown asterisks, backticks, <br>, <p>, or <ul> tags."

// SanitizeTelegramStyle deterministically enforces Telegram punctuation hygiene (no em dashes, no middots,
// no scare single quotes, and no inline parentheses) on prose segments while preserving HTML tags and URLs intact.
func SanitizeTelegramStyle(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	var out strings.Builder
	out.Grow(len(text))
	i := 0
	for i < len(text) {
		if text[i] == '<' {
			if end := strings.IndexByte(text[i:], '>'); end > 0 {
				out.WriteString(text[i : i+end+1])
				i += end + 1
				continue
			}
		}
		if strings.HasPrefix(text[i:], "https://") || strings.HasPrefix(text[i:], "http://") {
			end := i
			for end < len(text) && !strings.ContainsRune(" \t\r\n<>\"'", rune(text[end])) {
				end++
			}
			out.WriteString(text[i:end])
			i = end
			continue
		}
		next := i + 1
		for next < len(text) {
			if text[next] == '<' || strings.HasPrefix(text[next:], "https://") || strings.HasPrefix(text[next:], "http://") {
				break
			}
			next++
		}
		out.WriteString(cleanTelegramProseChunk(text[i:next]))
		i = next
	}
	lines := strings.Split(out.String(), "\n")
	for idx, line := range lines {
		lines[idx] = strings.TrimRight(line, " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func cleanTelegramProseChunk(s string) string {
	replacer := strings.NewReplacer(
		" — ", ", ",
		"—", ", ",
		" – ", ", ",
		" · ", ", ",
		"·", ", ",
		"ㆍ", ", ",
		"‘", "",
		"’", "'",
		"“", "",
		"”", "",
	)
	s = replacer.Replace(s)
	s = strings.ReplaceAll(s, " (", ", ")
	s = strings.ReplaceAll(s, "(", ", ")
	s = strings.ReplaceAll(s, ")", "")

	runes := []rune(s)
	var b strings.Builder
	b.Grow(len(s))
	for i, r := range runes {
		if r == '\'' {
			prevLetter := i > 0 && ((runes[i-1] >= 'a' && runes[i-1] <= 'z') || (runes[i-1] >= 'A' && runes[i-1] <= 'Z'))
			nextLetter := i+1 < len(runes) && ((runes[i+1] >= 'a' && runes[i+1] <= 'z') || (runes[i+1] >= 'A' && runes[i+1] <= 'Z'))
			if prevLetter && nextLetter {
				b.WriteRune(r)
			}
			continue
		}
		b.WriteRune(r)
	}
	out := b.String()
	for strings.Contains(out, "  ") {
		out = strings.ReplaceAll(out, "  ", " ")
	}
	for _, pair := range [][2]string{
		{", ,", ","},
		{",,", ","},
		{" ,", ","},
		{",.", "."},
		{",:", ":"},
		{": ,", ":"},
		{"\n, ", "\n"},
	} {
		out = strings.ReplaceAll(out, pair[0], pair[1])
	}
	out = strings.TrimPrefix(out, ", ")
	return out
}

// ReplyDM answers a teammate's Telegram DM directly in their language using clean Telegram HTML formatting,
// grounded strictly in live GhostBook search results, open /board gap tickets, and scheduled meetings.
func (s *Synthesizer) ReplyDM(ctx context.Context, req orchestrator.DMReplyRequest, maxChars int) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	if maxChars <= 0 {
		maxChars = 1200
	}
	sysPrompt := fmt.Sprintf(
		"You are an internal AI agent team replying to a teammate in Telegram DM. "+
			"Reply in the exact same language as the user message (Korean or English) with crisp, scannable formatting. "+
			"%s %s "+
			"Link directly to the exact related Master Book chapter page(s) (<MasterBookURL>/chapters/<slug>) found in the search context or tickets rather than the bare homepage whenever specific chapters apply. "+
			"Answer using ONLY the provided open gap tickets, scheduled meetings, and Master Book context. Never fabricate facts. "+
			"Keep the entire reply strictly under %d characters.",
		TelegramStyleRules,
		TelegramHTMLRules,
		maxChars,
	)
	var b strings.Builder
	if req.Honorific != "" {
		fmt.Fprintf(&b, "Teammate: %s (%s)\n", req.UserName, req.Honorific)
	} else if req.UserName != "" {
		fmt.Fprintf(&b, "Teammate: %s\n", req.UserName)
	}
	fmt.Fprintf(&b, "Message: %s\n\n", strings.TrimSpace(req.Message))
	if strings.TrimSpace(req.TicketsSummary) != "" {
		fmt.Fprintf(&b, "Tracked /board gaps:\n%s\n", req.TicketsSummary)
	}
	if strings.TrimSpace(req.MeetingsSummary) != "" {
		fmt.Fprintf(&b, "Scheduled meetings:\n%s\n", req.MeetingsSummary)
	}
	if strings.TrimSpace(req.GhostbookContext) != "" {
		fmt.Fprintf(&b, "Master Book context:\n%s\n", truncateRunes(req.GhostbookContext, 4500))
	}
	if req.GhostbookURL != "" {
		fmt.Fprintf(&b, "Master Book URL: %s\n", req.GhostbookURL)
	}

	out, err := s.client.Generate(ctx, s.client.cfg.NeonModel, sysPrompt, b.String(), "", nil, false)
	if err != nil {
		return "", err
	}
	return truncateRunes(SanitizeTelegramStyle(out), maxChars), nil
}

// DraftOutreach writes a natural, polite, context-aware Telegram DM draft plus 3 tailored one-tap
// multiple-choice button options grounded in Master Book context, Scout findings, recent meetings, and admin feedback.
func (s *Synthesizer) DraftOutreach(ctx context.Context, req orchestrator.OutreachDraftRequest, maxChars int) (orchestrator.OutreachDraftResult, error) {
	if s.client == nil {
		return orchestrator.OutreachDraftResult{}, ErrNotConfigured
	}
	if maxChars <= 0 {
		maxChars = 200
	}
	var sysPrompt string
	if req.Purpose == "interest_share" {
		sysPrompt = fmt.Sprintf(
			"You are drafting a short, personalized proactive Telegram heads-up plus 3 fixed one-tap reply buttons from an internal AI project assistant to a teammate. "+
				"Match the recipient's natural working language. "+
				TelegramStyleRules+" "+
				"Rules: "+
				"1) Open warmly with their honorific and IMMEDIATELY include a customized, personalized rationale explaining specifically WHY this update matters to THEIR exact focus areas and work. "+
				"2) Summarize the concrete takeaway in 1 crisp sentence and include the share URL if provided. "+
				"3) NEVER include internal ticket codes, markdown asterisks, bullet lists, inline parentheses, single quotes, em dashes, middots, or robotic boilerplate. "+
				"4) Provide 3 short one-tap feedback buttons in `options` (each <= 20 chars, in the recipient's language). "+
				"5) Also return a concise 1-sentence `rationale` summarizing why this specific teammate was chosen for the admin review card. "+
				"6) Honor any past admin feedback or extra guidance strictly. "+
				"7) Keep `message` strictly under %d characters. "+
				"Respond ONLY with JSON: {\"message\": \"string\", \"rationale\": \"string\", \"options\": [\"opt1\", \"opt2\", \"opt3\"]}.",
			maxChars,
		)
	} else {
		sysPrompt = fmt.Sprintf(
			"You are drafting a short, natural, polite Telegram DM plus 3 fixed one-tap multiple-choice reply buttons from an internal AI project assistant to a teammate. "+
				"Match the exact language of the question. "+
				TelegramStyleRules+" "+
				"Rules: "+
				"1) Open warmly with their honorific. "+
				"2) Give brief context showing we already reviewed existing project notes, then ask ONE crisp, concrete question. "+
				"3) Mention they can tap one of the buttons below or leave a quick voice or text note. "+
				"4) NEVER include internal ticket codes, markdown asterisks, bullet lists, inline parentheses, single quotes, em dashes, middots, or robotic boilerplate. "+
				"5) Provide 3 concrete, mutually clear one-tap button labels in `options` (each <= 20 chars, in the same language). "+
				"6) EPISTEMIC HUMILITY: NEVER assume a meeting, call, or external milestone has already occurred unless the provided Master Book context or captured meeting transcripts explicitly confirm it happened with a date. "+
				"7) Honor any past admin feedback or extra guidance strictly. "+
				"8) Keep `message` strictly under %d characters. "+
				"Respond ONLY with JSON: {\"message\": \"string\", \"options\": [\"opt1\", \"opt2\", \"opt3\"]}.",
			maxChars,
		)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Recipient: %s (Honorific: %s, Role: %s)\n", req.RecipientName, req.Honorific, req.SeniorityNote)
	if len(req.RecipientInterests) > 0 {
		fmt.Fprintf(&b, "Recipient's configured focus areas / interests: %s\n", strings.Join(req.RecipientInterests, ", "))
	}
	if strings.TrimSpace(req.ShareLink) != "" {
		fmt.Fprintf(&b, "Share link URL: %s\n", strings.TrimSpace(req.ShareLink))
	}
	if strings.TrimSpace(req.CurrentTime) != "" {
		fmt.Fprintf(&b, "Current UTC time: %s\n", strings.TrimSpace(req.CurrentTime))
	}
	if strings.TrimSpace(req.UpcomingMeetings) != "" {
		fmt.Fprintf(&b, "Upcoming scheduled meetings (NOT yet finished):\n%s\n", req.UpcomingMeetings)
	}
	if strings.TrimSpace(req.TicketTitle) != "" {
		fmt.Fprintf(&b, "Topic: %s (chapter %s)\n", strings.TrimSpace(req.TicketTitle), strings.TrimSpace(req.Chapter))
	}
	fmt.Fprintf(&b, "Core question to confirm: %s\n", strings.TrimSpace(req.TicketQuestion))
	if strings.TrimSpace(req.GhostbookContext) != "" {
		fmt.Fprintf(&b, "\nExisting Master Book context:\n%s\n", truncateRunes(req.GhostbookContext, 2000))
	}
	if strings.TrimSpace(req.ScoutFindings) != "" {
		fmt.Fprintf(&b, "\nScout research findings:\n%s\n", truncateRunes(req.ScoutFindings, 1000))
	}
	if strings.TrimSpace(req.RecentMeetings) != "" {
		fmt.Fprintf(&b, "\nRecent meeting notes:\n%s\n", truncateRunes(req.RecentMeetings, 800))
	}
	if strings.TrimSpace(req.AdminFeedback) != "" {
		fmt.Fprintf(&b, "\nPast admin style feedback (follow strictly):\n%s\n", truncateRunes(req.AdminFeedback, 800))
	}
	if strings.TrimSpace(req.ExtraGuidance) != "" {
		fmt.Fprintf(&b, "\nSpecific guidance for this draft:\n%s\n", strings.TrimSpace(req.ExtraGuidance))
	}

	raw, err := s.client.Generate(ctx, s.client.cfg.NeonModel, sysPrompt, b.String(), "", nil, true)
	if err != nil {
		return orchestrator.OutreachDraftResult{}, err
	}
	var parsed orchestrator.OutreachDraftResult
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		// Graceful fallback if model returned plain text instead of JSON.
		return orchestrator.OutreachDraftResult{
			Message: truncateRunes(SanitizeTelegramStyle(raw), maxChars),
		}, nil
	}
	parsed.Message = truncateRunes(SanitizeTelegramStyle(parsed.Message), maxChars)
	cleanOpts := make([]string, 0, len(parsed.Options))
	for _, opt := range parsed.Options {
		if t := truncateRunes(strings.TrimSpace(opt), 32); t != "" {
			cleanOpts = append(cleanOpts, t)
		}
		if len(cleanOpts) >= 4 {
			break
		}
	}
	parsed.Options = cleanOpts
	return parsed, nil
}

// SummarizeMeeting generates a concise Telegram HTML recap of a completed meeting grounded in its
// speaker-attributed transcript, in-meeting chat messages, participants, and saved audio status.
func (s *Synthesizer) SummarizeMeeting(ctx context.Context, req orchestrator.MeetingSummaryRequest, maxChars int) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	if maxChars <= 0 {
		maxChars = 1200
	}
	sysPrompt := fmt.Sprintf(
		"You are an internal AI agent team sending a post-meeting recap to the pilot admin on Telegram. "+
			"Write in the primary language spoken in the meeting (Korean or English; bilingual if mixed). "+
			"%s %s "+
			"Cover clearly spaced sections for: "+
			"1) key decisions and takeaways, 2) action items with owners if mentioned, 3) any links or notes shared in meeting chat, and 4) confirmation that audio and transcript are archived. "+
			"Use ONLY facts from the provided transcript and chat log. Keep the entire recap strictly under %d characters.",
		TelegramStyleRules,
		TelegramHTMLRules,
		maxChars,
	)
	var b strings.Builder
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "Meeting " + req.BotID
	}
	fmt.Fprintf(&b, "Meeting: %s (bot_id=%s)\n", title, req.BotID)
	if len(req.Participants) > 0 {
		fmt.Fprintf(&b, "Participants: %s\n", strings.Join(req.Participants, ", "))
	}
	fmt.Fprintf(&b, "Audio MP3 archived on server: %v (%d KB)\n", req.AudioSaved, (req.AudioBytes+1023)/1024)
	if strings.TrimSpace(req.Transcript) != "" {
		fmt.Fprintf(&b, "\nTranscript:\n%s\n", truncateRunes(strings.TrimSpace(req.Transcript), 12000))
	}
	if len(req.ChatMessages) > 0 {
		b.WriteString("\nIn-meeting chat messages:\n")
		for _, c := range req.ChatMessages {
			fmt.Fprintf(&b, "- %s: %s\n", c.Sender, c.Text)
		}
	}
	bookURL := req.GhostbookURL
	if bookURL == "" {
		bookURL = s.bookURL
	}
	if bookURL != "" {
		fmt.Fprintf(&b, "\nMaster Book URL: %s\n", bookURL)
	}

	out, err := s.client.Generate(ctx, s.client.cfg.NeonModel, sysPrompt, b.String(), "", nil, false)
	if err != nil {
		return "", err
	}
	return truncateRunes(SanitizeTelegramStyle(out), maxChars), nil
}

var _ orchestrator.GroupRecapRouter = (*Synthesizer)(nil)

// RouteGroupRecap chooses the single best approval-gated Telegram group (or chat_id=0 if private/test/unrelated)
// for a meeting recap or staging release, and drafts a clean group-ready Telegram HTML update plus routing rationale.
func (s *Synthesizer) RouteGroupRecap(ctx context.Context, req orchestrator.GroupRouteRequest, maxChars int) (orchestrator.GroupRouteResult, error) {
	if s.client == nil {
		return orchestrator.GroupRouteResult{}, ErrNotConfigured
	}
	if len(req.Groups) == 0 {
		return orchestrator.GroupRouteResult{}, nil
	}
	if maxChars <= 0 {
		maxChars = 1100
	}
	sysPrompt := fmt.Sprintf(
		"You are routing a meeting note or staging release update to the single most appropriate internal Telegram group chat. "+
			"Inspect the meeting title, participants, summary, and the candidate group chats (with their exact numeric chat_id and audience). "+
			"Rules: "+
			"1) Pick the single best candidate `chat_id` matching the scope and audience of this update. If this is a solo test call, private 1:1, or cross-team platform/tooling adoption demo that does NOT belong in any listed business project group, return `chat_id: 0`. "+
			"2) Write `rationale`: 1 crisp sentence explaining WHY this specific room fits (or why none fits). "+
			"3) Write `message`: a clean, highly scannable Telegram HTML recap for the whole group obeying these style and layout rules strictly: %s %s Match the meeting language; link directly to the specific related Master Book chapter page URL(s) provided, and omit the Master Book section if Share link URL is empty; keep strictly under %d characters. "+
			"4) Honor any extra admin guidance strictly. "+
			"Respond ONLY with JSON: {\"chat_id\": -123456, \"rationale\": \"string\", \"message\": \"string\"}.",
		TelegramStyleRules,
		TelegramHTMLRules,
		maxChars,
	)

	var b strings.Builder
	fmt.Fprintf(&b, "Source: %s\nTitle: %s\n", strings.TrimSpace(req.SourceKind), strings.TrimSpace(req.Title))
	if len(req.Participants) > 0 {
		fmt.Fprintf(&b, "Participants: %s\n", strings.Join(req.Participants, ", "))
	}
	if strings.TrimSpace(req.LinkURL) != "" {
		fmt.Fprintf(&b, "Share link URL: %s\n", strings.TrimSpace(req.LinkURL))
	}
	b.WriteString("\nCandidate Telegram groups (choose EXACT chat_id or 0 for none):\n")
	for _, g := range req.Groups {
		fmt.Fprintf(&b, "- chat_id=%d | name=%s | audience=%s\n", g.ChatID, g.Name, g.Audience)
	}
	fmt.Fprintf(&b, "\nContent summary:\n%s\n", truncateRunes(strings.TrimSpace(req.Summary), 3200))
	if strings.TrimSpace(req.ExtraGuidance) != "" {
		fmt.Fprintf(&b, "\nAdmin guidance: %s\n", strings.TrimSpace(req.ExtraGuidance))
	}

	raw, err := s.client.Generate(ctx, s.client.cfg.NeonModel, sysPrompt, b.String(), "", nil, true)
	if err != nil {
		return orchestrator.GroupRouteResult{}, err
	}
	var parsed orchestrator.GroupRouteResult
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return orchestrator.GroupRouteResult{}, fmt.Errorf("vertex route group parse: %w", err)
	}
	parsed.Rationale = strings.TrimSpace(parsed.Rationale)
	parsed.Message = truncateRunes(SanitizeTelegramStyle(parsed.Message), maxChars)
	return parsed, nil
}

// TranscribeMeetingAudio ingests the raw mixed meeting MP3 directly into Gemini 4 Neon
// (using inlineData for recordings <= 12 MiB and keyless GCS fileData URIs for longer calls or pre-sliced chunks)
// anchored by Recall's speaker-diarized draft and participant names for maximum Korean/English accuracy.
func (s *Synthesizer) TranscribeMeetingAudio(ctx context.Context, req orchestrator.MeetingAudioRequest) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	if len(req.AudioBytes) == 0 && strings.TrimSpace(req.AudioGCSURI) == "" {
		return "", errors.New("vertex: empty meeting audio payload")
	}
	mimeType := strings.TrimSpace(req.MimeType)
	if mimeType == "" {
		mimeType = "audio/mpeg"
	}

	var inlineBytes []byte
	fileURI := strings.TrimSpace(req.AudioGCSURI)
	if fileURI == "" {
		if len(req.AudioBytes) <= inlineAudioThresholdBytes {
			inlineBytes = req.AudioBytes
		} else {
			bucket := s.client.cfg.Normalized().MediaBucket
			if bucket == "" {
				return "", fmt.Errorf("vertex: meeting audio (%d bytes) exceeds 12 MiB inline limit and MEDIA_GCS_BUCKET is unset", len(req.AudioBytes))
			}
			objName := fmt.Sprintf("media/%s.mp3", strings.TrimSpace(req.BotID))
			u, err := s.client.UploadMediaToGCS(ctx, bucket, objName, mimeType, req.AudioBytes)
			if err != nil {
				return "", err
			}
			fileURI = u
		}
	}

	sysPrompt := "You are transcribing a real business meeting directly from its raw MP3 audio recording. " +
		"Treat the raw audio as the single source of truth for exact spoken words, mixed Korean/English terminology, company names, financial terms, and numbers. " +
		"Use the provided meeting title, participant list, Master Book table of contents (domain glossary), and Recall streaming draft ONLY to identify speaker names and proper-noun spelling. " +
		"Fix any streaming STT mishearings based on what is actually spoken in the audio. " +
		"Output ONLY a clean, faithful speaker-attributed transcript formatted as 'Speaker Name: utterance' lines in the exact spoken language(s), with no preamble or commentary."

	var b strings.Builder
	if strings.TrimSpace(req.Title) != "" {
		fmt.Fprintf(&b, "Meeting title: %s\n", strings.TrimSpace(req.Title))
	}
	if len(req.Participants) > 0 {
		fmt.Fprintf(&b, "Participants: %s\n", strings.Join(req.Participants, ", "))
	}
	if strings.TrimSpace(req.BookTOC) != "" {
		fmt.Fprintf(&b, "\nProject domain glossary (Master Book TOC):\n%s\n", truncateRunes(strings.TrimSpace(req.BookTOC), 1800))
	}
	if strings.TrimSpace(req.PriorContext) != "" {
		fmt.Fprintf(&b, "\nImmediately preceding audio slice transcript (continue speaker attribution seamlessly without repeating earlier lines):\n%s\n", truncateRunes(strings.TrimSpace(req.PriorContext), 1500))
	}
	if strings.TrimSpace(req.RecallTranscript) != "" {
		fmt.Fprintf(&b, "\nRecall streaming diarization draft (for speaker attribution reference only; trust the raw audio over any STT mistakes):\n%s\n", truncateRunes(strings.TrimSpace(req.RecallTranscript), 32000))
	}
	b.WriteString("\nProduce the accurate speaker-attributed transcript from the attached audio recording.")

	out, err := s.client.generateWithMedia(ctx, s.client.cfg.NeonModel, "LOW", sysPrompt, b.String(), mimeType, inlineBytes, fileURI, false)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// UploadMeetingAudio uploads a meeting MP3 to GCS and returns its gs:// URI for Cloud Run audio_slice fallback.
func (s *Synthesizer) UploadMeetingAudio(ctx context.Context, botID, mimeType string, data []byte) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	bucket := s.client.cfg.Normalized().MediaBucket
	if bucket == "" {
		return "", errors.New("vertex: MEDIA_GCS_BUCKET not configured")
	}
	objName := fmt.Sprintf("media/%s.mp3", strings.TrimSpace(botID))
	return s.client.UploadMediaToGCS(ctx, bucket, objName, mimeType, data)
}

// TranscribeVoice transcribes a Telegram voice note (e.g. 20-second Korean or English audio) using Gemini 4 Neon.
func (s *Synthesizer) TranscribeVoice(ctx context.Context, audio []byte, mimeType string) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	if len(audio) == 0 {
		return "", errors.New("vertex: empty audio payload")
	}
	mimeType = strings.TrimSpace(mimeType)
	if mimeType == "" {
		mimeType = "audio/ogg"
	}

	sysPrompt := "Transcribe the spoken audio faithfully in its original language (Korean or English). " +
		"Return only the plain transcript with no timestamps, prefixes, or commentary."
	out, err := s.client.Generate(ctx, s.client.cfg.NeonModel, sysPrompt, "Transcribe this voice note.", mimeType, audio, false)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

var _ orchestrator.AttachmentAnalyzer = (*Synthesizer)(nil)

// AnalyzeAttachment inspects a PDF, image/screenshot, or audio file shared in a Telegram group
// using Gemini 4 Neon multimodal (inlineData up to 12 MiB, or GCS fileData for larger files up to 20 MiB)
// and returns a dense, factual extraction grounded strictly in the file contents.
func (s *Synthesizer) AnalyzeAttachment(ctx context.Context, data []byte, mimeType, fileName, caption string) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	if len(data) == 0 {
		return "", errors.New("vertex: empty attachment payload")
	}
	mimeType = strings.TrimSpace(mimeType)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	sysPrompt := "You are extracting factual knowledge from an attachment shared in an internal team Telegram group. " +
		"Write a concise, dense, factual summary in the document's primary language (Korean or English) capturing: " +
		"1) document title/type and author/organization if shown, 2) exact key numbers, dates, percentages, fees, timelines, and decisions, " +
		"3) main table or slide takeaways, and 4) any open questions or action items. " +
		"Never fabricate details not visible in the file. Keep strictly under 2400 characters."
	userPrompt := fmt.Sprintf("File name: %s\nMessage caption: %s\n\nExtract the factual content from this attachment.", strings.TrimSpace(fileName), strings.TrimSpace(caption))

	var (
		out string
		err error
	)
	bucket := s.client.cfg.Normalized().MediaBucket
	if len(data) > inlineAudioThresholdBytes && bucket != "" {
		safeName := strings.NewReplacer("/", "_", "\\", "_", " ", "_").Replace(strings.TrimSpace(fileName))
		if safeName == "" {
			safeName = "attachment"
		}
		objName := fmt.Sprintf("attachments/%d-%s", time.Now().UTC().UnixNano(), safeName)
		gcsURI, upErr := s.client.UploadMediaToGCS(ctx, bucket, objName, mimeType, data)
		if upErr != nil {
			return "", fmt.Errorf("vertex: upload attachment to gcs: %w", upErr)
		}
		out, err = s.client.generateWithMedia(ctx, s.client.cfg.NeonModel, "MEDIUM", sysPrompt, userPrompt, mimeType, nil, gcsURI, false)
	} else {
		out, err = s.client.generateWithMedia(ctx, s.client.cfg.NeonModel, "MEDIUM", sysPrompt, userPrompt, mimeType, data, "", false)
	}
	if err != nil {
		return "", err
	}
	return truncateRunes(strings.TrimSpace(out), 2500), nil
}

// Compiler implements orchestrator.KnowledgeCompiler using Gemini 4 Neon at HIGH thinking level
// to separate mature Master Book chapter updates from private or early working-memory notes.
type Compiler struct {
	client *Client
}

// NewCompiler constructs a Gemini 4 Neon HIGH-thinking Knowledge Compiler.
func NewCompiler(client *Client) *Compiler {
	return &Compiler{client: client}
}

var (
	_ orchestrator.EditorialWriter     = (*Compiler)(nil)
	_ orchestrator.SurgicalPatchWriter = (*Compiler)(nil)
)

// CompileKnowledge analyzes raw meeting transcripts, chats, or Scout dossiers at HIGH thinking
// and emits a structured editorial plan: standalone Appendix G briefings, surgical thematic chapter patches,
// private working-memory notes, newly resolved tickets, and promoted sub-agent goals.
func (c *Compiler) CompileKnowledge(ctx context.Context, req orchestrator.CompileKnowledgeRequest) (orchestrator.CompilationResult, error) {
	if c.client == nil {
		return orchestrator.CompilationResult{}, ErrNotConfigured
	}
	if strings.TrimSpace(req.RawContent) == "" {
		return orchestrator.CompilationResult{}, nil
	}
	sysPrompt := "You are the Knowledge Compiler and Master Book Guardian for an internal AI agent team. " +
		"Analyze the provided full meeting transcript, chat log, research dossier, or Master Book human commit diff against STYLE_GUIDE, the Master Book table of contents, and open /board gaps. " +
		"Responsibilities: " +
		"1) Standalone Meeting Briefings (new_chapters): For any substantive project discovery call, strategy sync, or partner review that belongs in the Master Book (skip solo tests or strictly confidential internal HR/HQ demos), propose ONE dedicated briefing chapter under parent_slug='appendix-g-alignment-and-archive-log' with slug 'briefing-YYYY-MM-DD-<short-topic>' and concise title 'Briefing: Mon DD <Topic>'. Put a brief structured outline in content (Pass 2 will expand it to full STYLE_GUIDE native Markdown). " +
		"2) Thematic Chapter Patches (book_patches): Maintain Master Book neatness by folding new verified facts cleanly INTO existing tables and narrative rather than stacking repetitive call addenda at the bottom. If the TOC includes a dedicated platform or agent-adoption appendix (such as an adoption or rollout appendix), route cross-team tooling, context-layer, or AI-agent rollout updates strictly into that adoption appendix instead of core business chapters. Emit surgical book_patches ONLY for verified factual additions, cross-chapter consistency syncs, or answering open /board gaps. When a standalone briefing chapter is also created, keep thematic book_patches concise and cross-link the briefing. Tag risk='low' for routine factual notes/dates; risk='high' for architectural, regulatory, or commercial updates. " +
		"3) Cross-Briefing Continuity: Compare the new source against the provided latest Appendix G briefing. Explicitly connect follow-ups or surface meaningful strategic tensions in opinion_conflicts. " +
		"4) Strictly follow STYLE_GUIDE prose standards: Strunk & White active voice, 12-20 word sentences, Markdown tables over nested bullets, zero inline parentheses, zero em dashes, zero scare quotes, zero backticks around prose/numbers/names. " +
		"5) Keep immature, trivial, or strictly confidential internal organizational items OUT of new_chapters and book_patches; store them in private_notes. " +
		"6) Opinion Conflicts (opinion_conflicts): If this source reveals a meaningful strategic, product, or GTM disagreement between two teammates or against an existing Master Book stance or the latest briefing (even when neither violates hard compliance invariants), emit an opinion_conflicts entry with both positions, exact sources, stakeholder names, a neutral recommended synthesis, and a short clarifying question instead of silently overwriting either side. " +
		"7) If the input definitively answers any open /board ticket ID, list that exact ticket ID in resolved_tickets. " +
		"8) Promote ONLY concrete, high-leverage next tasks into promoted_tasks assigned to 'scout', 'builder', 'compiler', or 'coordinator'. " +
		"Respond ONLY with JSON matching: " +
		"{\"new_chapters\":[{\"slug\":\"briefing-2026-12-16-topic\",\"title\":\"Briefing: Dec 16 Topic\",\"parent_slug\":\"appendix-g-alignment-and-archive-log\",\"part_title\":\"\",\"risk\":\"low|high\",\"citation\":\"string\",\"summary\":\"string\",\"content\":\"string\",\"ticket_id\":\"\"}]," +
		"\"book_patches\":[{\"chapter\":\"slug\",\"risk\":\"low|high\",\"citation\":\"string\",\"old_text\":\"\",\"new_text\":\"string\",\"summary\":\"string\",\"ticket_id\":\"\"}]," +
		"\"private_notes\":[{\"sensitivity\":\"private_only|working_draft|candidate_for_book\",\"chapter_hint\":\"\",\"content\":\"string\"}]," +
		"\"opinion_conflicts\":[{\"topic\":\"string\",\"chapter\":\"slug\",\"position_a\":\"string\",\"source_a\":\"string\",\"user_a\":\"name\",\"position_b\":\"string\",\"source_b\":\"string\",\"user_b\":\"name\",\"synthesis\":\"string\",\"ask_question\":\"string\"}]," +
		"\"resolved_tickets\":[\"T1-001\"]," +
		"\"promoted_tasks\":[{\"role\":\"scout|builder|compiler|coordinator\",\"title\":\"string\",\"description\":\"string\",\"priority\":30}]," +
		"\"new_goals\":[]}. If nothing actionable exists, return empty arrays."

	var b strings.Builder
	fmt.Fprintf(&b, "Source: %s (%s)\n", strings.TrimSpace(req.SourceKind), strings.TrimSpace(req.SourceRef))
	if strings.TrimSpace(req.Title) != "" {
		fmt.Fprintf(&b, "Title: %s\n", strings.TrimSpace(req.Title))
	}
	if strings.TrimSpace(req.EventDate) != "" {
		fmt.Fprintf(&b, "Exact event date (MUST use this exact date in briefing slug and prose; never guess a different date): %s\n", strings.TrimSpace(req.EventDate))
	}
	if len(req.Participants) > 0 {
		fmt.Fprintf(&b, "Meeting participants: %s\n", strings.Join(req.Participants, ", "))
	}
	if strings.TrimSpace(req.StyleGuide) != "" {
		fmt.Fprintf(&b, "\nMaster Book STYLE_GUIDE (obey strictly):\n%s\n", truncateRunes(strings.TrimSpace(req.StyleGuide), 5000))
	}
	if strings.TrimSpace(req.BookTOC) != "" {
		fmt.Fprintf(&b, "\nMaster Book Table of Contents:\n%s\n", req.BookTOC)
	}
	if strings.TrimSpace(req.RecentBriefing) != "" {
		fmt.Fprintf(&b, "\nMost Recent Appendix G Briefing (reconcile continuity and surface strategic tensions):\n%s\n", truncateRunes(strings.TrimSpace(req.RecentBriefing), 4500))
	}
	if strings.TrimSpace(req.TicketsSummary) != "" {
		fmt.Fprintf(&b, "\nOpen /board gap tickets:\n%s\n", req.TicketsSummary)
	}
	if strings.TrimSpace(req.ExistingDrafts) != "" {
		fmt.Fprintf(&b, "\nExisting private working-memory notes:\n%s\n", req.ExistingDrafts)
	}
	fmt.Fprintf(&b, "\nRaw content:\n%s", truncateRunes(strings.TrimSpace(req.RawContent), 120000))

	raw, err := c.client.GenerateWithThinking(ctx, c.client.cfg.NeonModel, "HIGH", sysPrompt, b.String(), "", nil, true)
	if err != nil {
		return orchestrator.CompilationResult{}, err
	}
	var res orchestrator.CompilationResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		return orchestrator.CompilationResult{}, fmt.Errorf("vertex compiler parse: %w", err)
	}
	return res, nil
}

// DraftChapterMarkdown executes Pass 2 of the editorial Compiler in pure native Markdown (never JSON-escaped)
// at HIGH thinking level, obeying STYLE_GUIDE and grounded in the full transcript plus live target chapter.
func (c *Compiler) DraftChapterMarkdown(ctx context.Context, req orchestrator.EditorialDraftRequest) (string, error) {
	if c.client == nil {
		return "", ErrNotConfigured
	}
	var sysPrompt string
	if req.Mode == "new_chapter" {
		sysPrompt = "You are writing a complete, publication-grade Master Book briefing chapter in pure Markdown. " +
			"Strictly obey the provided Master Book STYLE_GUIDE and Strunk & White prose standards: " +
			"active voice, crisp 12-20 word sentences, plain builder English, no consultant fluff, " +
			"Markdown tables for multi-attribute comparisons, numbers, portfolio splits, criteria, and action items, " +
			"bold lead-ins for bullets and first-column table labels only, " +
			"ZERO inline parentheses (...), ZERO em dashes (—), ZERO scare quotes, ZERO inline backticks around prose, numbers, percentages, currencies, dates, or names, and ZERO body horizontal rules (---). " +
			"Escape literal dollar signs in prose and tables as \\$ (for example \\$2M, \\$0.01) so KaTeX math rendering never triggers. " +
			"Structure cleanly with: # Title, ONE single-line metadata header directly under the title (format: 'Weekday, Month DD, YYYY · Participants: Name 1, Name 2 · Author: Barbell AI Agent'; NEVER use a Call Overview metadata table), ## 1. Executive Summary, structured analytical sections with Markdown tables, outbound relative Markdown links (/chapters/<slug>) to relevant Master Book chapters from the TOC, explicit connection to the most recent briefing where relevant, and a closing section containing a Markdown Action Items table with columns | Action Item | Owner | Timing & Scope |. " +
			"Ground EVERY number, name, and claim strictly in the provided source transcript. Output ONLY the finished Markdown with no code fence wrapper."
	} else {
		sysPrompt = "You are writing a concise, publication-grade Markdown section to append cleanly to an existing Master Book chapter. " +
			"Read the existing chapter excerpt carefully so your heading level, tone, numbering, and cross-links match seamlessly without duplicating existing content. " +
			"Strictly obey the provided Master Book STYLE_GUIDE and Strunk & White prose standards: " +
			"active voice, crisp 12-20 word sentences, Markdown tables over nested bullet walls, " +
			"bold lead-ins for bullets and first-column table labels only, " +
			"ZERO inline parentheses (...), ZERO em dashes (—), ZERO scare quotes, ZERO inline backticks around prose/numbers/names, and ZERO body horizontal rules (---). " +
			"Escape literal dollar signs in prose and tables as \\$ (for example \\$2M, \\$0.01) so KaTeX math rendering never triggers. " +
			"Start with a clear descriptive ## or ### section heading (used as the deep-link anchor), include any provided related briefing link cleanly, cite the source once in plain prose (no duplicate Source: footer), and output ONLY the Markdown section with no code fence wrapper."
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Target chapter slug: %s\nTitle: %s\n", strings.TrimSpace(req.Slug), strings.TrimSpace(req.Title))
	if strings.TrimSpace(req.EventDate) != "" {
		fmt.Fprintf(&b, "Exact event date (MUST match this date): %s\n", strings.TrimSpace(req.EventDate))
	}
	if len(req.Participants) > 0 {
		fmt.Fprintf(&b, "Meeting participants: %s\n", strings.Join(req.Participants, ", "))
	}
	if strings.TrimSpace(req.Summary) != "" {
		fmt.Fprintf(&b, "Editorial intent: %s\n", strings.TrimSpace(req.Summary))
	}
	if strings.TrimSpace(req.Citation) != "" {
		fmt.Fprintf(&b, "Citation: %s\n", strings.TrimSpace(req.Citation))
	}
	if len(req.RelatedLinks) > 0 {
		fmt.Fprintf(&b, "Related Master Book URLs to cross-link: %s\n", strings.Join(req.RelatedLinks, ", "))
	}
	if strings.TrimSpace(req.StyleGuide) != "" {
		fmt.Fprintf(&b, "\nMaster Book STYLE_GUIDE (obey every rule strictly):\n%s\n", truncateRunes(strings.TrimSpace(req.StyleGuide), 6000))
	}
	if strings.TrimSpace(req.BookTOC) != "" {
		fmt.Fprintf(&b, "\nMaster Book Table of Contents (use valid /chapters/<slug> links):\n%s\n", truncateRunes(strings.TrimSpace(req.BookTOC), 3500))
	}
	if strings.TrimSpace(req.RecentBriefing) != "" {
		fmt.Fprintf(&b, "\nMost Recent Appendix G Briefing (connect relevant strategic threads):\n%s\n", truncateRunes(strings.TrimSpace(req.RecentBriefing), 3500))
	}
	if strings.TrimSpace(req.ExistingChapter) != "" {
		fmt.Fprintf(&b, "\nExisting target chapter excerpt (match style and avoid duplication):\n%s\n", truncateRunes(strings.TrimSpace(req.ExistingChapter), 9000))
	}
	if strings.TrimSpace(req.DraftSeed) != "" {
		fmt.Fprintf(&b, "\nPass-1 structured outline / seed:\n%s\n", truncateRunes(strings.TrimSpace(req.DraftSeed), 4000))
	}
	fmt.Fprintf(&b, "\nFull verified source material:\n%s", truncateRunes(strings.TrimSpace(req.RawContent), 120000))

	out, err := c.client.GenerateWithThinking(ctx, c.client.cfg.NeonModel, "HIGH", sysPrompt, b.String(), "", nil, false)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(stripCodeFence(out)), nil
}

// DraftSurgicalPatch integrates newly verified facts directly into an existing Master Book chapter's live
// tables or narrative via an exact verbatim old_text -> new_text replacement (only falling back to empty old_text
// append when no existing section or table can absorb the update cleanly).
func (c *Compiler) DraftSurgicalPatch(ctx context.Context, req orchestrator.EditorialDraftRequest) (orchestrator.SurgicalPatchResult, error) {
	if c.client == nil {
		return orchestrator.SurgicalPatchResult{}, ErrNotConfigured
	}
	sysPrompt := "You are a senior technical editor integrating newly verified field evidence into an existing Master Book chapter. " +
		"PREFER surgical in-place integration over stacking a new subsection at the bottom: locate the exact existing table, bullet list, or narrative paragraph in ExistingChapter where the new evidence belongs, copy that verbatim contiguous block into old_text, and write the cleanly updated block (preserving existing verified facts while adding the new signal and relative /chapters/... cross-link) in new_text. " +
		"Only leave old_text empty (appending a concise new ### section) if no existing section in the chapter fits the update. " +
		"Strictly obey STYLE_GUIDE: Strunk & White active voice, 12-20 word sentences, bold lead-ins only, zero inline parentheses, zero em dashes, zero scare quotes, zero inline backticks around prose/numbers/names, escape literal dollar signs as \\$ (e.g. \\$2M), and no duplicate Source: footer. " +
		"Respond ONLY with JSON: {\"old_text\":\"verbatim excerpt from ExistingChapter or empty string\",\"new_text\":\"updated Markdown replacement\"}."

	var b strings.Builder
	fmt.Fprintf(&b, "Target chapter slug: %s\nSource title: %s\n", strings.TrimSpace(req.Slug), strings.TrimSpace(req.Title))
	if strings.TrimSpace(req.EventDate) != "" {
		fmt.Fprintf(&b, "Exact event date: %s\n", strings.TrimSpace(req.EventDate))
	}
	if strings.TrimSpace(req.Summary) != "" {
		fmt.Fprintf(&b, "Editorial intent: %s\n", strings.TrimSpace(req.Summary))
	}
	if len(req.RelatedLinks) > 0 {
		fmt.Fprintf(&b, "Related Master Book URLs to cross-link: %s\n", strings.Join(req.RelatedLinks, ", "))
	}
	if strings.TrimSpace(req.StyleGuide) != "" {
		fmt.Fprintf(&b, "\nSTYLE_GUIDE:\n%s\n", truncateRunes(strings.TrimSpace(req.StyleGuide), 4500))
	}
	if strings.TrimSpace(req.ExistingChapter) != "" {
		fmt.Fprintf(&b, "\nExistingChapter (copy old_text verbatim from here when editing in place):\n%s\n", truncateRunes(strings.TrimSpace(req.ExistingChapter), 18000))
	}
	if strings.TrimSpace(req.DraftSeed) != "" {
		fmt.Fprintf(&b, "\nPass-1 proposed update:\n%s\n", truncateRunes(strings.TrimSpace(req.DraftSeed), 3000))
	}
	fmt.Fprintf(&b, "\nVerified source material:\n%s", truncateRunes(strings.TrimSpace(req.RawContent), 80000))

	raw, err := c.client.GenerateWithThinking(ctx, c.client.cfg.NeonModel, "HIGH", sysPrompt, b.String(), "", nil, true)
	if err != nil {
		return orchestrator.SurgicalPatchResult{}, err
	}
	var parsed orchestrator.SurgicalPatchResult
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return orchestrator.SurgicalPatchResult{}, fmt.Errorf("vertex surgical patch parse: %w", err)
	}
	parsed.OldText = strings.TrimSpace(parsed.OldText)
	parsed.NewText = strings.TrimSpace(stripCodeFence(parsed.NewText))
	return parsed, nil
}

func stripCodeFence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[idx+1:]
	}
	if idx := strings.LastIndex(s, "```"); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(s)
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	if max <= 3 {
		return string(runes[:max])
	}
	return string(runes[:max-3]) + "..."
}
