package cloudrun

import (
	"bytes"
	"context"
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
)

const (
	defaultRegion      = "us-west1"
	defaultMetadataURL = "http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/token"
	maxResponseBytes   = 1 << 20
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
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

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
		tokens: &metadataTokenProvider{client: &http.Client{Timeout: 3 * time.Second}, metaURL: defaultMetadataURL},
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
	case "ping", "audio_slice", "web_snapshot", "agent_task":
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
	endpoint := fmt.Sprintf("https://storage.googleapis.com/storage/v1/b/%s/o/%s?alt=media",
		url.PathEscape(bucket), url.PathEscape(obj))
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

type metadataTokenProvider struct {
	mu      sync.Mutex
	token   string
	expiry  time.Time
	client  *http.Client
	metaURL string
}

func (p *metadataTokenProvider) Token(ctx context.Context) (string, error) {
	p.mu.Lock()
	if p.token != "" && time.Now().Add(2*time.Minute).Before(p.expiry) {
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
	resp, err := p.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata token status %d", resp.StatusCode)
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&parsed); err != nil || parsed.AccessToken == "" {
		return "", errors.New("invalid metadata token payload")
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	p.mu.Lock()
	p.token = parsed.AccessToken
	p.expiry = time.Now().Add(ttl)
	p.mu.Unlock()
	return parsed.AccessToken, nil
}
