package cloudrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/gcpauth"
)

const (
	defaultRegion    = "us-west1"
	maxResponseBytes = 1 << 20
)

var (
	ErrNotConfigured = errors.New("cloudrun: CLOUDRUN_JOB_NAME or VERTEX_PROJECT not configured")
	ErrInvalidTask   = errors.New("cloudrun: invalid job task request")
)

// Config configures keyless GCP Cloud Run Jobs v2 dispatch via GCE workload identity.
type Config struct {
	Project      string
	Region       string
	JobName      string
	ResultBucket string
	BaseURL      string // Optional override for hermetic HTTP tests.
	GCSBaseURL   string // Optional GCS JSON API override for hermetic HTTP tests.
}

// ConfigFromEnv loads Cloud Run Jobs configuration from environment variables.
func ConfigFromEnv() Config {
	project := strings.TrimSpace(os.Getenv("CLOUDRUN_PROJECT"))
	if project == "" {
		project = strings.TrimSpace(os.Getenv("VERTEX_PROJECT"))
	}
	if project == "" {
		project = strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_PROJECT"))
	}
	region := strings.TrimSpace(os.Getenv("CLOUDRUN_REGION"))
	if region == "" {
		region = defaultRegion
	}
	bucket := strings.TrimSpace(os.Getenv("MEDIA_GCS_BUCKET"))
	return Config{
		Project:      project,
		Region:       region,
		JobName:      strings.TrimSpace(os.Getenv("CLOUDRUN_JOB_NAME")),
		ResultBucket: strings.TrimRight(strings.TrimPrefix(bucket, "gs://"), "/"),
	}.normalized()
}

func (c Config) normalized() Config {
	c.Project = strings.TrimSpace(c.Project)
	c.Region = strings.TrimSpace(c.Region)
	if c.Region == "" {
		c.Region = defaultRegion
	}
	c.JobName = strings.TrimSpace(c.JobName)
	c.ResultBucket = strings.TrimRight(strings.TrimPrefix(strings.TrimSpace(c.ResultBucket), "gs://"), "/")
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if c.BaseURL == "" {
		c.BaseURL = "https://run.googleapis.com"
	}
	c.GCSBaseURL = strings.TrimRight(strings.TrimSpace(c.GCSBaseURL), "/")
	if c.GCSBaseURL == "" {
		c.GCSBaseURL = "https://storage.googleapis.com"
	}
	return c
}

// Enabled reports whether a Cloud Run Job is configured for isolated execution dispatch.
func (c Config) Enabled() bool {
	return c.Project != "" && c.JobName != ""
}

// JobRequest describes an isolated ephemeral worker execution.
type JobRequest struct {
	TaskID       string
	Kind         string // "ping" | "audio_slice" | "web_snapshot" | "agent_task"
	PayloadJSON  string
	ResultGCSURI string
}

// Execution represents a dispatched Cloud Run Job execution.
type Execution struct {
	Name         string `json:"name"`
	TaskID       string `json:"task_id"`
	Kind         string `json:"kind"`
	ResultGCSURI string `json:"result_gcs_uri,omitempty"`
}

// JobRunner abstracts ephemeral Cloud Run Job dispatch for hermetic tests.
type JobRunner interface {
	DispatchJob(ctx context.Context, req JobRequest) (Execution, error)
}

var _ JobRunner = (*Client)(nil)

// TokenSource mints OAuth2 Bearer tokens for keyless GCP API calls.
type TokenSource = gcpauth.TokenSource

// Client dispatches Cloud Run Jobs v2 via keyless GCE workload identity.
type Client struct {
	cfg    Config
	http   *http.Client
	tokens TokenSource
}

// NewClient constructs a keyless Cloud Run Jobs v2 client.
func NewClient(cfg Config) *Client {
	return &Client{
		cfg:    cfg.normalized(),
		http:   &http.Client{Timeout: 25 * time.Second},
		tokens: gcpauth.NewMetadataTokenProvider(),
	}
}

// SetHTTPClient overrides the HTTP client (for hermetic tests).
func (c *Client) SetHTTPClient(hc *http.Client) {
	if hc != nil {
		c.http = hc
	}
}

// SetTokenSource overrides the Bearer token provider (for hermetic tests).
func (c *Client) SetTokenSource(ts TokenSource) {
	if ts != nil {
		c.tokens = ts
	}
}

// ResultBucket returns the configured GCS bucket name used for worker outputs.
func (c *Client) ResultBucket() string {
	return c.cfg.normalized().ResultBucket
}

// DispatchJob launches one ephemeral Cloud Run Job container with structured env overrides.
func (c *Client) DispatchJob(ctx context.Context, req JobRequest) (Execution, error) {
	cfg := c.cfg.normalized()
	if !cfg.Enabled() {
		return Execution{}, ErrNotConfigured
	}
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	switch kind {
	case "ping", "audio_slice", "web_snapshot", "agent_task", "video_keyframes":
	default:
		return Execution{}, fmt.Errorf("%w: unsupported kind %q", ErrInvalidTask, req.Kind)
	}
	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		taskID = fmt.Sprintf("task_%d", time.Now().UTC().UnixNano())
	}
	payloadJSON := strings.TrimSpace(req.PayloadJSON)
	if payloadJSON == "" {
		payloadJSON = "{}"
	}
	if kind == "video_keyframes" {
		if err := validateVideoKeyframesPayload(payloadJSON); err != nil {
			return Execution{}, fmt.Errorf("%w: %v", ErrInvalidTask, err)
		}
	}
	resultURI := strings.TrimSpace(req.ResultGCSURI)
	if resultURI == "" && cfg.ResultBucket != "" {
		resultURI = fmt.Sprintf("gs://%s/worker-results/%s.json", cfg.ResultBucket, taskID)
	}

	tok, err := c.tokens.Token(ctx)
	if err != nil {
		return Execution{}, fmt.Errorf("cloudrun auth: %w", err)
	}

	envVars := []map[string]string{
		{"name": "TASK_ID", "value": taskID},
		{"name": "TASK_KIND", "value": kind},
		{"name": "TASK_PAYLOAD_JSON", "value": payloadJSON},
	}
	if resultURI != "" {
		envVars = append(envVars, map[string]string{"name": "RESULT_GCS_URI", "value": resultURI})
	}
	body, err := json.Marshal(map[string]any{
		"overrides": map[string]any{
			"containerOverrides": []map[string]any{
				{"env": envVars},
			},
			"taskCount": 1,
		},
	})
	if err != nil {
		return Execution{}, err
	}

	endpoint := fmt.Sprintf("%s/v2/projects/%s/locations/%s/jobs/%s:run",
		cfg.BaseURL, cfg.Project, cfg.Region, cfg.JobName)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return Execution{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+tok)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return Execution{}, fmt.Errorf("cloudrun dispatch: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return Execution{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Execution{}, fmt.Errorf("cloudrun dispatch status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var op struct {
		Name     string `json:"name"`
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}
	_ = json.Unmarshal(raw, &op)
	execName := strings.TrimSpace(op.Metadata.Name)
	if execName == "" {
		execName = strings.TrimSpace(op.Name)
	}
	return Execution{
		Name:         execName,
		TaskID:       taskID,
		Kind:         kind,
		ResultGCSURI: resultURI,
	}, nil
}

// ReadGCSResult downloads a worker output JSON file from gs://bucket/object via keyless GCS JSON API.
func (c *Client) ReadGCSResult(ctx context.Context, gsURI string) ([]byte, error) {
	rest := strings.TrimPrefix(strings.TrimSpace(gsURI), "gs://")
	slash := strings.IndexByte(rest, '/')
	if !strings.HasPrefix(strings.TrimSpace(gsURI), "gs://") || slash <= 0 || slash >= len(rest)-1 {
		return nil, fmt.Errorf("cloudrun: invalid gs uri %q", gsURI)
	}
	bucket := rest[:slash]
	obj := rest[slash+1:]
	tok, err := c.tokens.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("cloudrun gcs auth: %w", err)
	}
	gcsBase := c.cfg.normalized().GCSBaseURL
	endpoint := fmt.Sprintf("%s/storage/v1/b/%s/o/%s?alt=media",
		gcsBase, url.PathEscape(bucket), url.PathEscape(obj))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusNotFound {
		return nil, os.ErrNotExist
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("cloudrun gcs read status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

// UploadGCSObject uploads raw bytes to the configured ResultBucket at objectPath via keyless GCE workload identity.
func (c *Client) UploadGCSObject(ctx context.Context, objectPath, contentType string, data []byte) (string, error) {
	cfg := c.cfg.normalized()
	if cfg.ResultBucket == "" {
		return "", errors.New("cloudrun: ResultBucket is not configured")
	}
	objectPath = strings.TrimLeft(strings.TrimSpace(objectPath), "/")
	if objectPath == "" {
		return "", errors.New("cloudrun: object path is required")
	}
	if strings.TrimSpace(contentType) == "" {
		contentType = "application/octet-stream"
	}
	tok, err := c.tokens.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("cloudrun gcs upload auth: %w", err)
	}
	endpoint := fmt.Sprintf("%s/upload/storage/v1/b/%s/o?uploadType=media&name=%s",
		cfg.GCSBaseURL, url.PathEscape(cfg.ResultBucket), url.QueryEscape(objectPath))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", contentType)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return "", fmt.Errorf("cloudrun gcs upload status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return fmt.Sprintf("gs://%s/%s", cfg.ResultBucket, objectPath), nil
}

// WaitForResult polls a worker's GCS result object until it appears or timeout expires.
func (c *Client) WaitForResult(ctx context.Context, gsURI string, pollInterval, timeout time.Duration) ([]byte, error) {
	if pollInterval <= 0 {
		pollInterval = 5 * time.Second
	}
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	for {
		data, err := c.ReadGCSResult(ctx, gsURI)
		if err == nil {
			return data, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("cloudrun: timed out waiting for %s", gsURI)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// ValidateMediaURL enforces fail-closed HTTPS SSRF validation for remote media URLs
// dispatched to ephemeral Cloud Run workers.
func ValidateMediaURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return errors.New("invalid media URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return errors.New("media URL must use https")
	}
	if u.User != nil {
		return errors.New("media URL must not include userinfo")
	}
	host := strings.TrimRight(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" {
		return errors.New("media URL missing host")
	}
	if host == "localhost" || host == "metadata" || host == "metadata.google.internal" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".arpa") {
		return fmt.Errorf("media URL host %q is blocked", host)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
			addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
			addr.IsMulticast() || addr.IsUnspecified() ||
			cgnatPrefix.Contains(addr) {
			return fmt.Errorf("media URL IP %q is not globally routable", host)
		}
	}
	return nil
}

func validateVideoKeyframesPayload(payloadJSON string) error {
	var p struct {
		VideoURL        string  `json:"video_url"`
		OutputGCSPrefix string  `json:"output_gcs_prefix"`
		MaxKeyframes    int     `json:"max_keyframes"`
		SceneThreshold  float64 `json:"scene_threshold"`
	}
	if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
		return fmt.Errorf("invalid video_keyframes payload JSON: %w", err)
	}
	if err := ValidateMediaURL(p.VideoURL); err != nil {
		return err
	}
	trimmed := strings.TrimSpace(p.OutputGCSPrefix)
	if trimmed == "" {
		return errors.New("output_gcs_prefix is required")
	}
	if !strings.HasPrefix(trimmed, "gs://") {
		return errors.New("output_gcs_prefix must start with gs://")
	}
	rest := strings.TrimPrefix(trimmed, "gs://")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return errors.New("output_gcs_prefix must include bucket and prefix")
	}
	if strings.Contains(trimmed, "..") {
		return errors.New("output_gcs_prefix must not contain path traversal")
	}
	if p.MaxKeyframes < 0 || p.MaxKeyframes > 24 {
		return fmt.Errorf("max_keyframes %d out of range [0, 24]", p.MaxKeyframes)
	}
	if p.SceneThreshold < 0 || p.SceneThreshold > 1 {
		return fmt.Errorf("scene_threshold %v out of range [0, 1]", p.SceneThreshold)
	}
	return nil
}
