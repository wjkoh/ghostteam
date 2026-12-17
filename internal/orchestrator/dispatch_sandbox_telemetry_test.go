package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telemetry"
)

type failingCloudRun struct {
	err error
}

func (f *failingCloudRun) DispatchJob(_ context.Context, _ cloudrun.JobRequest) (cloudrun.Execution, error) {
	return cloudrun.Execution{}, f.err
}

func TestDispatchSandboxAgentTelemetryAndGCSTracking(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "sandbox_telemetry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	cr := &fakeCloudRunFeedbackAndBackup{results: make(map[string][]byte)}
	col := telemetry.NewCollector()
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		CloudRun:  cr,
		Telemetry: col,
	})
	ctx := context.Background()

	res, err := orch.executeAgentTool(ctx, false, config.User{TelegramID: 10001, Tier: config.TierPilotAdmin}, "dispatch_sandbox_agent", map[string]any{
		"objective": "Verify staging dashboard renders cleanly",
		"repo_url":  "https://github.com/acme/demo-v0.git",
		"branch":    "agent/verify-dashboard",
	})
	if err != nil {
		t.Fatalf("dispatch_sandbox_agent: %v", err)
	}
	if res["task_id"] != "task_pr_001" {
		t.Fatalf("expected task_id task_pr_001, got %v", res["task_id"])
	}

	snap := col.Snapshot()
	if snap.Counters.CloudRunDispatches != 1 {
		t.Fatalf("expected cloudrun_dispatches=1, got %d", snap.Counters.CloudRunDispatches)
	}

	raw, ok, err := st.GetRuntimeValue(ctx, selfImprovePendingJobsKey)
	if err != nil || !ok {
		t.Fatalf("expected tracked pending job in store, ok=%v err=%v", ok, err)
	}
	var jobs []trackedWorkerJob
	if err := json.Unmarshal([]byte(raw), &jobs); err != nil {
		t.Fatalf("unmarshal tracked jobs: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("expected 1 tracked job, got %d", len(jobs))
	}
	if jobs[0].TaskID != "task_pr_001" || jobs[0].ResultGCSURI != "gs://acme-bucket/worker-results/task_pr_001.json" {
		t.Fatalf("unexpected tracked job: %+v", jobs[0])
	}
	if jobs[0].Repo != "https://github.com/acme/demo-v0.git" || jobs[0].Branch != "agent/verify-dashboard" {
		t.Fatalf("unexpected tracked repo/branch: %+v", jobs[0])
	}

	// ReconcileCloudRunPRJobs should ingest the GCS result once published.
	t0 := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	cr.results["gs://acme-bucket/worker-results/task_pr_001.json"] = []byte(`{"status":"ok","summary":"Dashboard verified cleanly. Opened https://github.com/acme/demo-v0/pull/99"}`)
	if n := orch.ReconcileCloudRunPRJobs(ctx, t0); n != 1 {
		t.Fatalf("expected 1 reconciled sandbox job, got %d", n)
	}
	if len(tg.sent) == 0 || !strings.Contains(tg.sent[len(tg.sent)-1].Text, "https://github.com/acme/demo-v0/pull/99") {
		t.Fatalf("expected admin notification with PR link, got %+v", tg.sent)
	}
}

func TestDispatchSandboxAgentFailureRecordsTelemetryWithoutTracking(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "sandbox_fail.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	col := telemetry.NewCollector()
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		CloudRun:  &failingCloudRun{err: errors.New("quota exceeded")},
		Telemetry: col,
	})
	ctx := context.Background()

	_, err = orch.executeAgentTool(ctx, false, config.User{TelegramID: 10001, Tier: config.TierPilotAdmin}, "dispatch_sandbox_agent", map[string]any{
		"objective": "Run nightly check",
	})
	if err == nil {
		t.Fatalf("expected dispatch error, got nil")
	}

	snap := col.Snapshot()
	if snap.Counters.CloudRunDispatches != 1 {
		t.Fatalf("expected cloudrun_dispatches=1 on failure, got %d", snap.Counters.CloudRunDispatches)
	}

	raw, ok, err := st.GetRuntimeValue(ctx, selfImprovePendingJobsKey)
	if err != nil {
		t.Fatalf("GetRuntimeValue: %v", err)
	}
	if ok && strings.TrimSpace(raw) != "" && strings.TrimSpace(raw) != "[]" {
		t.Fatalf("expected no tracked jobs on failed dispatch, got %q", raw)
	}
}
