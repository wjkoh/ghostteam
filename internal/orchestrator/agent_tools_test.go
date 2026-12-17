package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telemetry"
)

type stubSandboxCloudRun struct {
	exec cloudrun.Execution
	err  error
}

func (s *stubSandboxCloudRun) DispatchJob(_ context.Context, _ cloudrun.JobRequest) (cloudrun.Execution, error) {
	if s.err != nil {
		return cloudrun.Execution{}, s.err
	}
	return s.exec, nil
}

func TestNormalizeRepoSlug(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: "", want: ""},
		{name: "whitespace", raw: "   ", want: ""},
		{name: "clean slug", raw: "acme/ghostteam", want: "acme/ghostteam"},
		{name: "slug with dot git", raw: "acme/ghostteam.git", want: "acme/ghostteam"},
		{name: "https url", raw: "https://github.com/acme/ghostteam", want: "acme/ghostteam"},
		{name: "https url dot git", raw: "https://github.com/acme/ghostteam.git", want: "acme/ghostteam"},
		{name: "https url subpath", raw: "https://github.com/acme/ghostteam/tree/main", want: "acme/ghostteam"},
		{name: "https url with token credentials", raw: "https://x-access-token:tok_example_secret@github.com/acme/ghostteam.git", want: "acme/ghostteam"},
		{name: "https url with user pass", raw: "https://bot:pass123@github.com/acme/ghostteam", want: "acme/ghostteam"},
		{name: "ssh scp style", raw: "git@github.com:acme/ghostteam.git", want: "acme/ghostteam"},
		{name: "ssh scheme", raw: "ssh://git@github.com/acme/ghostteam.git", want: "acme/ghostteam"},
		{name: "single segment fails closed", raw: "ghostteam", want: ""},
		{name: "https single path segment fails closed", raw: "https://github.com/acme", want: ""},
		{name: "credentials only fails closed", raw: "https://user:secret@", want: ""},
		{name: "bare credentials fails closed", raw: "user:pass@github.com", want: ""},
		{name: "query string on bare slug fails closed", raw: "acme/ghostteam?token=secret", want: ""},
		{name: "path traversal owner fails closed", raw: "../ghostteam", want: ""},
		{name: "path traversal repo fails closed", raw: "acme/..", want: ""},
		{name: "malformed token credential prefix fails closed", raw: "x-access-token:tok_example_secret/acme/ghostteam", want: ""},
		{name: "malformed user pass prefix fails closed", raw: "user:pass123/repo", want: ""},
		{name: "host port without scheme fails closed", raw: "github.com:443/acme/ghostteam", want: ""},
		{name: "scheme-less host path fails closed", raw: "github.com/acme/ghostteam", want: ""},
		{name: "bare slug with extra segment fails closed", raw: "acme/ghostteam/extra", want: ""},
		{name: "non-allowlisted ftp scheme fails closed", raw: "ftp://github.com/acme/ghostteam", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeRepoSlug(tc.raw)
			if got != tc.want {
				t.Fatalf("normalizeRepoSlug(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestDispatchSandboxAgentTelemetryAndTracking(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	col := telemetry.NewCollector()
	cr := &stubSandboxCloudRun{
		exec: cloudrun.Execution{
			TaskID:       "task-sandbox-1",
			Name:         "projects/acme/locations/us-west1/jobs/worker/executions/exec-1",
			ResultGCSURI: "gs://acme-sandbox-results/task-sandbox-1.json",
		},
	}
	o := &Orchestrator{
		store:     st,
		cloudrun:  cr,
		telemetry: col,
		log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	// 1. Success with ResultGCSURI and credentialed repo_url.
	res, err := o.executeAgentTool(ctx, false, config.User{}, "dispatch_sandbox_agent", map[string]any{
		"objective": "Run offline unit tests and report status",
		"repo_url":  "https://x-access-token:tok_example_secret@github.com/acme/ghostteam.git",
		"branch":    "agent/test-branch",
	})
	if err != nil {
		t.Fatalf("dispatch_sandbox_agent success failed: %v", err)
	}
	if res["task_id"] != "task-sandbox-1" {
		t.Fatalf("unexpected task_id: %v", res["task_id"])
	}

	snap := col.Snapshot()
	if snap.Counters.CloudRunDispatches != 1 || snap.Counters.CloudRunErrors != 0 {
		t.Fatalf("unexpected counters after success: dispatches=%d errors=%d", snap.Counters.CloudRunDispatches, snap.Counters.CloudRunErrors)
	}

	rawJobs, ok, err := st.GetRuntimeValue(ctx, selfImprovePendingJobsKey)
	if err != nil || !ok {
		t.Fatalf("expected tracked job in runtime_state, ok=%v err=%v", ok, err)
	}
	if strings.Contains(rawJobs, "tok_example_secret") {
		t.Fatalf("raw credentials leaked into tracked job state: %s", rawJobs)
	}
	var jobs []trackedWorkerJob
	if err := json.Unmarshal([]byte(rawJobs), &jobs); err != nil {
		t.Fatalf("unmarshal tracked jobs: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("expected 1 tracked job, got %d", len(jobs))
	}
	if jobs[0].TaskID != "task-sandbox-1" || jobs[0].Repo != "acme/ghostteam" || jobs[0].Branch != "agent/test-branch" || jobs[0].ResultGCSURI != "gs://acme-sandbox-results/task-sandbox-1.json" {
		t.Fatalf("unexpected tracked job: %+v", jobs[0])
	}

	// 2. Success without ResultGCSURI should record telemetry but skip tracking.
	cr.exec = cloudrun.Execution{
		TaskID: "task-sandbox-2",
		Name:   "projects/acme/locations/us-west1/jobs/worker/executions/exec-2",
	}
	if _, err := o.executeAgentTool(ctx, false, config.User{}, "dispatch_sandbox_agent", map[string]any{
		"objective": "Quick check without GCS result",
	}); err != nil {
		t.Fatalf("dispatch_sandbox_agent without GCS failed: %v", err)
	}
	snap = col.Snapshot()
	if snap.Counters.CloudRunDispatches != 2 || snap.Counters.CloudRunErrors != 0 {
		t.Fatalf("unexpected counters after 2nd success: dispatches=%d errors=%d", snap.Counters.CloudRunDispatches, snap.Counters.CloudRunErrors)
	}
	rawJobs, _, _ = st.GetRuntimeValue(ctx, selfImprovePendingJobsKey)
	jobs = nil
	_ = json.Unmarshal([]byte(rawJobs), &jobs)
	if len(jobs) != 1 {
		t.Fatalf("expected still 1 tracked job when ResultGCSURI is empty, got %d", len(jobs))
	}

	// 3. Failure should increment both CloudRunDispatches and CloudRunErrors.
	cr.err = errors.New("cloudrun unavailable")
	if _, err := o.executeAgentTool(ctx, false, config.User{}, "dispatch_sandbox_agent", map[string]any{
		"objective": "Trigger dispatch failure",
	}); err == nil {
		t.Fatalf("expected dispatch error, got nil")
	}
	snap = col.Snapshot()
	if snap.Counters.CloudRunDispatches != 3 || snap.Counters.CloudRunErrors != 1 {
		t.Fatalf("unexpected counters after failure: dispatches=%d errors=%d", snap.Counters.CloudRunDispatches, snap.Counters.CloudRunErrors)
	}

	// 4. Nil telemetry must remain safe on both failure and success.
	o.telemetry = nil
	if _, err := o.executeAgentTool(ctx, false, config.User{}, "dispatch_sandbox_agent", map[string]any{
		"objective": "Nil telemetry failure check",
	}); err == nil {
		t.Fatalf("expected error with nil telemetry")
	}
	cr.err = nil
	cr.exec = cloudrun.Execution{TaskID: "task-sandbox-3", Name: "exec-3"}
	if _, err := o.executeAgentTool(ctx, false, config.User{}, "dispatch_sandbox_agent", map[string]any{
		"objective": "Nil telemetry success check",
	}); err != nil {
		t.Fatalf("unexpected error with nil telemetry: %v", err)
	}
}
