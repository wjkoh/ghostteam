package vertex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/gcpauth"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/telemetry"
)

const (
	defaultLocation      = "global"
	defaultDecisionModel = "gemini-decision-2"
	defaultHeliumModel   = "gemini-helium"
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
	_ orchestrator.SelfImprovementPanel    = (*Compiler)(nil)
	_ orchestrator.ModelCatalogClient      = (*Client)(nil)
)

const inlineAudioThresholdBytes = 12 << 20 // 12 MiB inlineData cap; larger MP3s upload to GCS fileData

// Config configures keyless GCP Vertex AI workload identity and optional Gemini Developer API fallback.
type Config struct {
	APIKey         string
	VertexProject  string
	VertexLocation string
	DecisionModel  string
	HeliumModel    string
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
		APIKey:         config.SecretEnv("GEMINI_API_KEY"),
		VertexProject:  project,
		VertexLocation: strings.TrimSpace(os.Getenv("VERTEX_LOCATION")),
		DecisionModel:  strings.TrimSpace(os.Getenv("GEMINI_DECISION_MODEL")),
		HeliumModel:    strings.TrimSpace(os.Getenv("GEMINI_HELIUM_MODEL")),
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
	c.HeliumModel = strings.TrimSpace(c.HeliumModel)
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
	if c.HeliumModel == "" {
		c.HeliumModel = defaultHeliumModel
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
type TokenSource = gcpauth.TokenSource

// MetadataTokenProvider caches short-lived OAuth2 Bearer tokens from the GCE metadata server.
type MetadataTokenProvider = gcpauth.MetadataTokenProvider

// NewMetadataTokenProvider constructs a keyless GCE workload-identity token provider.
func NewMetadataTokenProvider() *MetadataTokenProvider {
	return gcpauth.NewMetadataTokenProvider()
}

// UsageRecorder persists daily LLM token and USD spend metrics across process restarts.
type UsageRecorder interface {
	RecordLLMUsage(ctx context.Context, now time.Time, op, model string, promptTokens, outputTokens, thoughtsTokens int, ok bool) error
}

// Client invokes Gemini models on keyless Vertex AI (preferred when VertexProject is set) or Developer API.
type Client struct {
	cfg       Config
	http      *http.Client
	tokens    TokenSource
	telemetry *telemetry.Collector
	usage     UsageRecorder
	log       *slog.Logger
}

// NewClient constructs a Vertex AI / Gemini HTTP client with GCE workload-identity tokens.
func NewClient(cfg Config) *Client {
	return &Client{
		cfg:    cfg.Normalized(),
		http:   &http.Client{Timeout: 180 * time.Second},
		tokens: NewMetadataTokenProvider(),
	}
}

// SetTelemetry attaches a telemetry collector and structured logger for LLM latency and token accounting.
func (c *Client) SetTelemetry(col *telemetry.Collector, lg *slog.Logger) {
	c.telemetry = col
	c.log = lg
}

type operationContextKey struct{}

// WithOperation tags a context with an explicit telemetry and llm_usage_daily operation name
// (for example "persona:pr:architect_security").
func WithOperation(ctx context.Context, op string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	op = strings.TrimSpace(op)
	if op == "" {
		return ctx
	}
	return context.WithValue(ctx, operationContextKey{}, op)
}

func operationFromContext(ctx context.Context, fallback string) string {
	if ctx != nil {
		if v, ok := ctx.Value(operationContextKey{}).(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return fallback
}

// SetUsageRecorder attaches a persistent daily token and USD spend ledger (e.g. SQLite Store).
func (c *Client) SetUsageRecorder(rec UsageRecorder) {
	c.usage = rec
}

type usageMetadata struct {
	PromptTokenCount     int `json:"promptTokenCount"`
	CandidatesTokenCount int `json:"candidatesTokenCount"`
	ThoughtsTokenCount   int `json:"thoughtsTokenCount"`
}

func (c *Client) recordLLM(op, model, thinking string, start time.Time, usage usageMetadata, callErr error) {
	durMS := time.Since(start).Milliseconds()
	tr := telemetry.LLMCallTrace{
		Op:               op,
		Model:            model,
		ThinkingLevel:    thinking,
		DurationMS:       durMS,
		PromptTokens:     usage.PromptTokenCount,
		CandidatesTokens: usage.CandidatesTokenCount,
		ThoughtsTokens:   usage.ThoughtsTokenCount,
		OK:               callErr == nil,
	}
	if callErr != nil {
		tr.Error = truncateRunes(callErr.Error(), 240)
	}
	if c.telemetry != nil {
		c.telemetry.RecordLLMCall(tr)
	}
	if c.usage != nil {
		uCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = c.usage.RecordLLMUsage(uCtx, time.Now().UTC(), op, model, usage.PromptTokenCount, usage.CandidatesTokenCount, usage.ThoughtsTokenCount, callErr == nil)
		cancel()
	}
	if c.log != nil {
		if callErr != nil {
			c.log.Warn("vertex llm call failed", "op", op, "model", model, "thinking", thinking, "duration_ms", durMS, "err", callErr)
		} else {
			c.log.Info("vertex llm call complete", "op", op, "model", model, "thinking", thinking, "duration_ms", durMS,
				"prompt_tokens", usage.PromptTokenCount, "output_tokens", usage.CandidatesTokenCount, "thoughts_tokens", usage.ThoughtsTokenCount)
		}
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

// supportsThinkingLevel reports whether a Gemini model supports thinkingConfig.thinkingLevel.
func supportsThinkingLevel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return false
	}
	for _, excluded := range []string{"image", "tts", "transcribe", "translate", "decision", "embedding", "live"} {
		if strings.Contains(m, excluded) {
			return false
		}
	}
	for _, family := range []string{"helium", "neon", "carbon", "hydrogen", "argon", "gemini-4", "gemini-3"} {
		if strings.Contains(m, family) {
			return true
		}
	}
	return false
}

// Generate invokes the specified model with default thinking level (LOW for reasoning models), optional system instructions, and inline multimodal payload.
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

// UploadMediaToGeminiFiles uploads large (>12 MiB) binary media via the cloud-agnostic Gemini Developer Files API
// using GEMINI_API_KEY so non-GCP deployments work without a GCS bucket.
func (c *Client) UploadMediaToGeminiFiles(ctx context.Context, displayName, mimeType string, data []byte) (string, error) {
	cfg := c.cfg.Normalized()
	if cfg.APIKey == "" {
		return "", errors.New("vertex: GEMINI_API_KEY required for Gemini Files API upload")
	}
	if len(data) == 0 {
		return "", errors.New("vertex: empty media payload")
	}
	origin := cfg.BaseURL
	if origin == "" {
		origin = "https://generativelanguage.googleapis.com"
	}
	if strings.TrimSpace(mimeType) == "" {
		mimeType = "application/octet-stream"
	}
	endpoint := fmt.Sprintf("%s/upload/v1beta/files?uploadType=media", origin)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("x-goog-api-key", cfg.APIKey)
	req.Header.Set("Content-Type", mimeType)
	if strings.TrimSpace(displayName) != "" {
		req.Header.Set("X-Goog-Upload-File-Name", strings.TrimSpace(displayName))
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("vertex gemini files upload: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("vertex gemini files upload status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		File struct {
			URI string `json:"uri"`
		} `json:"file"`
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("vertex gemini files parse: %w", err)
	}
	uri := strings.TrimSpace(parsed.File.URI)
	if uri == "" {
		uri = strings.TrimSpace(parsed.URI)
	}
	if uri == "" {
		return "", errors.New("vertex gemini files upload returned empty uri")
	}
	return uri, nil
}

// MediaPart represents a single multimodal attachment (GCS fileData or inlineData) with an optional text caption.
type MediaPart struct {
	MimeType    string
	FileURI     string
	InlineBytes []byte
	Caption     string
}

// GenerateWithMediaParts invokes a Gemini model with a user prompt plus multiple multimodal parts (e.g. image/jpeg keyframes).
func (c *Client) GenerateWithMediaParts(
	ctx context.Context,
	model string,
	systemPrompt string,
	userPrompt string,
	mediaParts []MediaPart,
	jsonMode bool,
) (string, error) {
	parts := []map[string]any{{"text": userPrompt}}
	for _, mp := range mediaParts {
		mime := strings.TrimSpace(mp.MimeType)
		if mime == "" {
			continue
		}
		if cap := strings.TrimSpace(mp.Caption); cap != "" {
			parts = append(parts, map[string]any{"text": cap})
		}
		if uri := strings.TrimSpace(mp.FileURI); uri != "" {
			parts = append(parts, map[string]any{
				"fileData": map[string]any{
					"mimeType": mime,
					"fileUri":  uri,
				},
			})
		} else if len(mp.InlineBytes) > 0 {
			parts = append(parts, map[string]any{
				"inlineData": map[string]any{
					"mimeType": mime,
					"data":     base64.StdEncoding.EncodeToString(mp.InlineBytes),
				},
			})
		}
	}
	return c.generateWithParts(ctx, model, "LOW", systemPrompt, parts, jsonMode)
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
	return c.generateWithParts(ctx, model, thinkingLevel, systemPrompt, parts, jsonMode)
}

func (c *Client) generateWithParts(
	ctx context.Context,
	model string,
	thinkingLevel string,
	systemPrompt string,
	parts []map[string]any,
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

	genCfg := map[string]any{}
	if supportsThinkingLevel(model) {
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

	op := operationFromContext(ctx, "generate")
	start := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		retErr := fmt.Errorf("%w: %v", ErrUpstream, err)
		c.recordLLM(op, model, thinkingLevel, start, usageMetadata{}, retErr)
		return "", retErr
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		c.recordLLM(op, model, thinkingLevel, start, usageMetadata{}, err)
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		retErr := fmt.Errorf("%w: status %d: %s", ErrUpstream, resp.StatusCode, strings.TrimSpace(string(rawResp)))
		c.recordLLM(op, model, thinkingLevel, start, usageMetadata{}, retErr)
		return "", retErr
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
		UsageMetadata usageMetadata `json:"usageMetadata"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil || len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
		retErr := fmt.Errorf("%w: empty model response", ErrUpstream)
		c.recordLLM(op, model, thinkingLevel, start, parsed.UsageMetadata, retErr)
		return "", retErr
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
		retErr := fmt.Errorf("%w: blank candidate text", ErrUpstream)
		c.recordLLM(op, model, thinkingLevel, start, parsed.UsageMetadata, retErr)
		return "", retErr
	}
	c.recordLLM(op, model, thinkingLevel, start, parsed.UsageMetadata, nil)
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
	start := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		retErr := fmt.Errorf("%w: %v", ErrUpstream, err)
		c.recordLLM("decide", model, "", start, usageMetadata{}, retErr)
		return nil, retErr
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		c.recordLLM("decide", model, "", start, usageMetadata{}, err)
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		retErr := fmt.Errorf("%w: decisions status %d: %s", ErrUpstream, resp.StatusCode, strings.TrimSpace(string(rawResp)))
		c.recordLLM("decide", model, "", start, usageMetadata{}, retErr)
		return nil, retErr
	}
	var parsed struct {
		Answers       map[string]DecisionAnswer `json:"answers"`
		Decisions     map[string]DecisionAnswer `json:"decisions"`
		UsageMetadata usageMetadata             `json:"usageMetadata"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		retErr := fmt.Errorf("vertex decisions parse: %w", err)
		c.recordLLM("decide", model, "", start, parsed.UsageMetadata, retErr)
		return nil, retErr
	}
	if len(parsed.Answers) > 0 {
		c.recordLLM("decide", model, "", start, parsed.UsageMetadata, nil)
		return parsed.Answers, nil
	}
	if len(parsed.Decisions) > 0 {
		c.recordLLM("decide", model, "", start, parsed.UsageMetadata, nil)
		return parsed.Decisions, nil
	}
	retErr := fmt.Errorf("%w: empty decisions response", ErrUpstream)
	c.recordLLM("decide", model, "", start, parsed.UsageMetadata, retErr)
	return nil, retErr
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
