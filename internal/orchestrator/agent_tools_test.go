package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telemetry"
)

type fakeSandboxCloudRun struct {
	exec cloudrun.Execution
	err  error
	reqs []cloudrun.JobRequest
}

func (f *fakeSandboxCloudRun) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.reqs = append(f.reqs, req)
	if f.err != nil {
		return cloudrun.Execution{}, f.err
	}
	return f.exec, nil
}

func TestNormalizeRepoSlug(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "https with .git", in: "https://github.com/acme/demo.git", want: "acme/demo"},
		{name: "https without .git", in: "https://github.com/acme/demo", want: "acme/demo"},
		{name: "https trailing slash", in: "https://github.com/acme/demo/", want: "acme/demo"},
		{name: "http url", in: "http://github.com/acme/demo.git", want: "acme/demo"},
		{name: "https with embedded credentials", in: "https://x-access-token:fake-token@github.com/acme/demo.git", want: "acme/demo"},
		{name: "ssh scp syntax", in: "git@github.com:acme/demo.git", want: "acme/demo"},
		{name: "non-git ssh scp syntax", in: "deploy@github.com:acme/demo.git", want: "acme/demo"},
		{name: "credentialed scp syntax", in: "user:secret@github.com:acme/demo.git", want: "acme/demo"},
		{name: "malformed credentialed url fails closed", in: "https://user:bad%zz@github.com/acme/demo.git", want: ""},
		{name: "empty-host credentialed url fails closed", in: "https://user:secret@", want: ""},
		{name: "non-git credentialed url without scheme fails closed", in: "user:secret@github.com/acme/demo.git", want: ""},
		{name: "plain slug", in: "acme/demo", want: "acme/demo"},
		{name: "plain slug with .git", in: "acme/demo.git", want: "acme/demo"},
		{name: "empty", in: "   ", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeRepoSlug(tc.in); got != tc.want {
				t.Fatalf("normalizeRepoSlug(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestDispatchSandboxAgentTelemetryAndTrackingSuccess(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "sandbox_success.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	col := telemetry.NewCollector()
	cr := &fakeSandboxCloudRun{
		exec: cloudrun.Execution{
			TaskID:       "task-123",
			Name:         "projects/demo/locations/us-central1/jobs/worker/executions/exec-123",
			ResultGCSURI: "gs://demo-bucket/results/task-123.json",
		},
	}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		CloudRun:  cr,
		Telemetry: col,
	})

	ctx := context.Background()
	res, err := orch.executeAgentTool(ctx, false, config.User{TelegramID: 10001, Tier: config.TierPilotAdmin}, "dispatch_sandbox_agent", map[string]any{
		"objective": "Verify sandbox telemetry and GCS result tracking",
		"repo_url":  "https://github.com/acme/demo.git",
		"branch":    "agent/test-branch",
	})
	if err != nil {
		t.Fatalf("executeAgentTool: %v", err)
	}
	if res["task_id"] != "task-123" {
		t.Fatalf("expected task_id task-123, got %v", res["task_id"])
	}

	snap := col.Snapshot()
	if snap.Counters.CloudRunDispatches != 1 {
		t.Fatalf("expected CloudRunDispatches=1, got %d", snap.Counters.CloudRunDispatches)
	}
	if snap.Counters.CloudRunErrors != 0 {
		t.Fatalf("expected CloudRunErrors=0, got %d", snap.Counters.CloudRunErrors)
	}

	raw, ok, err := st.GetRuntimeValue(ctx, selfImprovePendingJobsKey)
	if err != nil || !ok {
		t.Fatalf("expected tracked pending job in runtime_state, ok=%v err=%v", ok, err)
	}
	var jobs []trackedWorkerJob
	if err := json.Unmarshal([]byte(raw), &jobs); err != nil {
		t.Fatalf("unmarshal tracked jobs: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("expected 1 tracked job, got %d", len(jobs))
	}
	if jobs[0].TaskID != "task-123" || jobs[0].Repo != "acme/demo" || jobs[0].Branch != "agent/test-branch" || jobs[0].ResultGCSURI != "gs://demo-bucket/results/task-123.json" {
		t.Fatalf("unexpected tracked job: %+v", jobs[0])
	}
}

func TestDispatchSandboxAgentTelemetryOnFailure(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "sandbox_failure.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	col := telemetry.NewCollector()
	cr := &fakeSandboxCloudRun{
		err: errors.New("simulated cloudrun dispatch failure"),
	}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		CloudRun:  cr,
		Telemetry: col,
	})

	ctx := context.Background()
	_, err = orch.executeAgentTool(ctx, false, config.User{TelegramID: 10001, Tier: config.TierPilotAdmin}, "dispatch_sandbox_agent", map[string]any{
		"objective": "Trigger dispatch failure",
		"repo_url":  "https://github.com/acme/demo.git",
	})
	if err == nil {
		t.Fatal("expected dispatch error, got nil")
	}

	snap := col.Snapshot()
	if snap.Counters.CloudRunDispatches != 1 {
		t.Fatalf("expected CloudRunDispatches=1, got %d", snap.Counters.CloudRunDispatches)
	}
	if snap.Counters.CloudRunErrors != 1 {
		t.Fatalf("expected CloudRunErrors=1, got %d", snap.Counters.CloudRunErrors)
	}

	if raw, ok, _ := st.GetRuntimeValue(ctx, selfImprovePendingJobsKey); ok && raw != "" {
		t.Fatalf("expected no tracked pending jobs on failure, got %s", raw)
	}
}
