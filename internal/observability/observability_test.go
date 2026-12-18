package observability

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/config"
)

type staticTokenSource string

func (s staticTokenSource) Token(_ context.Context) (string, error) {
	return string(s), nil
}

type fakeWorkflowReader struct {
	runs []builder.WorkflowRunSummary
}

func (f fakeWorkflowReader) ListFailedWorkflowRuns(_ context.Context, _, _, _ string, _ int) ([]builder.WorkflowRunSummary, error) {
	return f.runs, nil
}

func TestProbeServiceHealthTelemetryCloudLogsAndCI(t *testing.T) {
	var gotLogFilter string
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		case "/api/telemetry":
			gotAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{
				"counters": {"http_errors": 2},
				"recent_errors": [
					{"time": "2026-12-17T10:00:00Z", "level": "ERROR", "msg": "patch_chapter revision conflict on ch04"}
				]
			}`))
		case "/v2/entries:list":
			if r.Header.Get("Authorization") != "Bearer gcp-test-tok" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			var req struct {
				Filter string `json:"filter"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotLogFilter = req.Filter
			_, _ = w.Write([]byte(`{
				"entries": [
					{"timestamp": "2026-12-17T10:05:00Z", "severity": "ERROR", "textPayload": "panic: nil pointer in export handler"}
				]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("TEST_MON_TOKEN", "secret-123")
	cli := NewClient(Options{
		HTTPClient:      srv.Client(),
		GCPTokens:       staticTokenSource("gcp-test-tok"),
		DefaultProject:  "acme-proj",
		CloudLoggingURL: srv.URL,
		CIClient: fakeWorkflowReader{
			runs: []builder.WorkflowRunSummary{
				{ID: 77, Name: "CI", Branch: "main", Conclusion: "failure", URL: "https://github.com/acme/ghostbook/actions/runs/77"},
			},
		},
	})

	rep := cli.ProbeService(context.Background(), config.MonitoredService{
		Name:            "ghostbook",
		Repo:            "acme/ghostbook",
		HealthURL:       srv.URL + "/healthz",
		TelemetryURL:    srv.URL + "/api/telemetry",
		AuthTokenEnv:    "TEST_MON_TOKEN",
		CloudRunService: "ghostbook-prod",
	}, time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC))

	if rep.HealthStatus != "degraded" || !rep.HasIssues() {
		t.Fatalf("expected degraded status with issues, got %+v", rep)
	}
	if gotAuth != "Bearer secret-123" {
		t.Fatalf("expected bearer token passed to telemetry endpoint, got %q", gotAuth)
	}
	if len(rep.TelemetryErrors) != 1 || !strings.Contains(rep.TelemetryErrors[0], "revision conflict") {
		t.Fatalf("expected telemetry error captured, got %+v", rep.TelemetryErrors)
	}
	if len(rep.LogErrors) != 1 || !strings.Contains(rep.LogErrors[0], "panic: nil pointer") {
		t.Fatalf("expected Cloud Logging error captured, got %+v", rep.LogErrors)
	}
	if !strings.Contains(gotLogFilter, `service_name="ghostbook-prod"`) {
		t.Fatalf("expected cloud_run_revision filter, got %q", gotLogFilter)
	}
	if len(rep.FailedCIRuns) != 1 || rep.FailedCIRuns[0].ID != 77 {
		t.Fatalf("expected failed CI run captured, got %+v", rep.FailedCIRuns)
	}
}
