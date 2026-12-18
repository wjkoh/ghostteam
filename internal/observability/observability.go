package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/gcpauth"
)

const defaultCloudLoggingBase = "https://logging.googleapis.com"

// WorkflowRunReader abstracts GitHub Actions failed workflow listing.
type WorkflowRunReader interface {
	ListFailedWorkflowRuns(ctx context.Context, owner, repo, branch string, limit int) ([]builder.WorkflowRunSummary, error)
}

// ServiceReport summarizes one point-in-time read-only observability check for a monitored service or repository.
type ServiceReport struct {
	Name            string                       `json:"name"`
	Repo            string                       `json:"repo"`
	CheckedAt       time.Time                    `json:"checked_at"`
	HealthStatus    string                       `json:"health_status"` // "ok" | "degraded" | "down" | "unchecked"
	HealthLatencyMS int64                        `json:"health_latency_ms,omitempty"`
	HealthError     string                       `json:"health_error,omitempty"`
	TelemetryErrors []string                     `json:"telemetry_errors,omitempty"`
	LogErrors       []string                     `json:"log_errors,omitempty"`
	FailedCIRuns    []builder.WorkflowRunSummary `json:"failed_ci_runs,omitempty"`
}

// HasIssues reports whether this service currently has downtime, telemetry errors, log errors, or failing CI.
func (r ServiceReport) HasIssues() bool {
	return r.HealthStatus == "down" || r.HealthStatus == "degraded" ||
		len(r.TelemetryErrors) > 0 || len(r.LogErrors) > 0 || len(r.FailedCIRuns) > 0
}

// Client performs bounded, read-only health, /api/telemetry, Cloud Logging, and GitHub Actions CI checks.
type Client struct {
	http            *http.Client
	gcpTokens       gcpauth.TokenSource
	defaultProject  string
	cloudLoggingURL string
	ciClient        WorkflowRunReader
}

// Options configures an observability Client.
type Options struct {
	HTTPClient      *http.Client
	GCPTokens       gcpauth.TokenSource
	DefaultProject  string
	CloudLoggingURL string
	CIClient        WorkflowRunReader
}

// NewClient constructs a read-only multi-service observability client.
func NewClient(opts Options) *Client {
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	logBase := strings.TrimRight(strings.TrimSpace(opts.CloudLoggingURL), "/")
	if logBase == "" {
		logBase = defaultCloudLoggingBase
	}
	return &Client{
		http:            hc,
		gcpTokens:       opts.GCPTokens,
		defaultProject:  strings.TrimSpace(opts.DefaultProject),
		cloudLoggingURL: logBase,
		ciClient:        opts.CIClient,
	}
}

// ProbeService executes read-only health, telemetry, Cloud Logging, and CI checks for a single MonitoredService.
func (c *Client) ProbeService(ctx context.Context, svc config.MonitoredService, now time.Time) ServiceReport {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	name := strings.TrimSpace(svc.Name)
	if name == "" {
		name = strings.TrimSpace(svc.Repo)
	}
	rep := ServiceReport{
		Name:         name,
		Repo:         strings.TrimSpace(svc.Repo),
		CheckedAt:    now.UTC(),
		HealthStatus: "unchecked",
	}

	if u := strings.TrimSpace(svc.HealthURL); u != "" {
		status, latency, errMsg := c.checkHealth(ctx, u)
		rep.HealthStatus = status
		rep.HealthLatencyMS = latency
		rep.HealthError = errMsg
	}

	if u := strings.TrimSpace(svc.TelemetryURL); u != "" {
		token := ""
		if envName := strings.TrimSpace(svc.AuthTokenEnv); envName != "" {
			token = config.SecretEnv(envName)
		}
		errs, fetchErr := c.fetchTelemetryErrors(ctx, u, token)
		if fetchErr != nil {
			rep.TelemetryErrors = append(rep.TelemetryErrors, "telemetry probe failed: "+fetchErr.Error())
			if rep.HealthStatus == "ok" || rep.HealthStatus == "unchecked" {
				rep.HealthStatus = "degraded"
			}
		} else {
			rep.TelemetryErrors = append(rep.TelemetryErrors, errs...)
			if len(errs) > 0 && rep.HealthStatus == "ok" {
				rep.HealthStatus = "degraded"
			}
		}
	}

	project := strings.TrimSpace(svc.GCPProject)
	if project == "" {
		project = c.defaultProject
	}
	if project != "" && c.gcpTokens != nil && (strings.TrimSpace(svc.CloudRunService) != "" || strings.TrimSpace(svc.LogFilter) != "") {
		filter := strings.TrimSpace(svc.LogFilter)
		if filter == "" {
			filter = fmt.Sprintf(`resource.type="cloud_run_revision" AND resource.labels.service_name=%q`, strings.TrimSpace(svc.CloudRunService))
		}
		if logErrs, lErr := c.fetchCloudLogErrors(ctx, project, filter, now.Add(-4*time.Hour), 8); lErr == nil {
			rep.LogErrors = append(rep.LogErrors, logErrs...)
			if len(logErrs) > 0 && rep.HealthStatus == "ok" {
				rep.HealthStatus = "degraded"
			}
		}
	}

	if c.ciClient != nil && rep.Repo != "" {
		parts := strings.Split(strings.TrimSpace(rep.Repo), "/")
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			if failed, err := c.ciClient.ListFailedWorkflowRuns(ctx, parts[0], parts[1], "", 10); err == nil {
				rep.FailedCIRuns = failed
			}
		}
	}

	return rep
}

func validateHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

func (c *Client) checkHealth(ctx context.Context, rawURL string) (status string, latencyMS int64, errMsg string) {
	if !validateHTTPURL(rawURL) {
		return "down", 0, "invalid health URL"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "down", 0, err.Error()
	}
	start := time.Now()
	resp, err := c.http.Do(req)
	latencyMS = time.Since(start).Milliseconds()
	if err != nil {
		return "down", latencyMS, truncateStr(err.Error(), 180)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return "ok", latencyMS, ""
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return "down", latencyMS, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncateStr(strings.TrimSpace(string(body)), 140))
}

func (c *Client) fetchTelemetryErrors(ctx context.Context, rawURL, bearerToken string) ([]string, error) {
	if !validateHTTPURL(rawURL) {
		return nil, fmt.Errorf("invalid telemetry URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if strings.TrimSpace(bearerToken) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(bearerToken))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncateStr(strings.TrimSpace(string(raw)), 140))
	}

	var parsed struct {
		Counters struct {
			HTTPErrors int64 `json:"http_errors"`
			LLMErrors  int64 `json:"llm_errors"`
			ToolErrors int64 `json:"tool_errors"`
		} `json:"counters"`
		RecentErrors []struct {
			Time  string `json:"time"`
			Level string `json:"level"`
			Msg   string `json:"msg"`
		} `json:"recent_errors"`
		Errors []string `json:"errors"`
		Error  string   `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode telemetry json: %w", err)
	}
	var out []string
	for i, e := range parsed.RecentErrors {
		if i >= 8 {
			break
		}
		msg := strings.TrimSpace(e.Msg)
		if msg == "" {
			continue
		}
		out = append(out, fmt.Sprintf("[%s] %s: %s", e.Level, e.Time, truncateStr(msg, 180)))
	}
	for _, s := range parsed.Errors {
		if len(out) >= 8 {
			break
		}
		if clean := strings.TrimSpace(s); clean != "" {
			out = append(out, truncateStr(clean, 180))
		}
	}
	if clean := strings.TrimSpace(parsed.Error); clean != "" && len(out) < 8 {
		out = append(out, truncateStr(clean, 180))
	}
	if len(out) == 0 && (parsed.Counters.HTTPErrors > 0 || parsed.Counters.LLMErrors > 0 || parsed.Counters.ToolErrors > 0) {
		out = append(out, fmt.Sprintf("error counters: http=%d llm=%d tool=%d",
			parsed.Counters.HTTPErrors, parsed.Counters.LLMErrors, parsed.Counters.ToolErrors))
	}
	return out, nil
}

func (c *Client) fetchCloudLogErrors(ctx context.Context, project, extraFilter string, since time.Time, limit int) ([]string, error) {
	if c.gcpTokens == nil || strings.TrimSpace(project) == "" {
		return nil, nil
	}
	tok, err := c.gcpTokens.Token(ctx)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 8
	}
	fullFilter := fmt.Sprintf(`severity>=ERROR AND timestamp>=%q AND (%s)`, since.UTC().Format(time.RFC3339), extraFilter)
	payload, _ := json.Marshal(map[string]any{
		"resourceNames": []string{"projects/" + strings.TrimSpace(project)},
		"filter":        fullFilter,
		"orderBy":       "timestamp desc",
		"pageSize":      limit,
	})
	endpoint := c.cloudLoggingURL + "/v2/entries:list"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(tok))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("cloud logging status %d: %s", resp.StatusCode, truncateStr(strings.TrimSpace(string(raw)), 140))
	}

	var listResp struct {
		Entries []struct {
			Timestamp   string         `json:"timestamp"`
			Severity    string         `json:"severity"`
			TextPayload string         `json:"textPayload"`
			JSONPayload map[string]any `json:"jsonPayload"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		return nil, err
	}
	var out []string
	for _, entry := range listResp.Entries {
		msg := strings.TrimSpace(entry.TextPayload)
		if msg == "" && len(entry.JSONPayload) > 0 {
			for _, k := range []string{"message", "msg", "error", "err"} {
				if v, ok := entry.JSONPayload[k]; ok {
					msg = strings.TrimSpace(fmt.Sprint(v))
					break
				}
			}
			if msg == "" {
				if b, mErr := json.Marshal(entry.JSONPayload); mErr == nil {
					msg = string(b)
				}
			}
		}
		if msg == "" {
			continue
		}
		out = append(out, fmt.Sprintf("[%s] %s: %s", entry.Severity, entry.Timestamp, truncateStr(msg, 200)))
	}
	return out, nil
}

func truncateStr(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	return string(r[:maxRunes]) + "..."
}
