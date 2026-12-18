package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/scout"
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
		in   string
		want string
	}{
		{name: "plain slug", in: "acme/ghostteam", want: "acme/ghostteam"},
		{name: "plain slug with dot git", in: "acme/ghostteam.git", want: "acme/ghostteam"},
		{name: "plain slug with spaces and slashes", in: "  /acme/ghostteam/  ", want: "acme/ghostteam"},
		{name: "https url", in: "https://github.com/acme/ghostteam.git", want: "acme/ghostteam"},
		{name: "https url with creds query fragment", in: "https://x-access-token:dummy_tok@github.com/acme/ghostteam.git?ref=main#readme", want: "acme/ghostteam"},
		{name: "ssh scp url", in: "git@github.com:acme/ghostteam.git", want: "acme/ghostteam"},
		{name: "ssh scp url with query", in: "git@github.com:acme/ghostteam.git?foo=bar#baz", want: "acme/ghostteam"},
		{name: "ssh scheme url", in: "ssh://git@github.com/acme/ghostteam.git", want: "acme/ghostteam"},
		{name: "slug with query string", in: "acme/ghostteam?ref=main", want: "acme/ghostteam"},
		{name: "empty", in: "", want: ""},
		{name: "whitespace only", in: "   ", want: ""},
		{name: "single segment", in: "acme", want: ""},
		{name: "extra path segment", in: "https://github.com/acme/ghostteam/tree/main", want: ""},
		{name: "traversal prefix", in: "../acme/ghostteam", want: ""},
		{name: "traversal middle", in: "acme/../ghostteam", want: ""},
		{name: "traversal repo", in: "acme/..", want: ""},
		{name: "double dot in segment", in: "acme/ghost..team", want: ""},
		{name: "space in segment", in: "acme/ghost team", want: ""},
		{name: "shell metacharacter", in: "acme/ghost;rm", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeRepoSlug(tc.in); got != tc.want {
				t.Fatalf("normalizeRepoSlug(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestDispatchSandboxAgentTelemetryAndGCSTracking(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "agent_tools.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	collector := telemetry.NewCollector()
	cr := &stubSandboxCloudRun{
		exec: cloudrun.Execution{
			TaskID:       "task_gcs_1",
			Name:         "projects/acme/locations/us-west1/jobs/worker/executions/exec-1",
			ResultGCSURI: "gs://acme-bucket/results/task_gcs_1.json",
		},
	}
	orch := &Orchestrator{
		log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:     st,
		cloudrun:  cr,
		telemetry: collector,
	}
	admin := config.User{Tier: config.TierPilotAdmin}

	// 1. Success with non-empty ResultGCSURI: records telemetry and tracks job with normalized repo slug.
	out, err := orch.executeAgentTool(ctx, false, admin, "dispatch_sandbox_agent", map[string]any{
		"objective": "Verify sandbox telemetry wiring",
		"repo_url":  "https://x-access-token:dummy_tok@github.com/acme/ghostteam.git?ref=main",
		"branch":    "agent/test-branch",
	})
	if err != nil {
		t.Fatalf("dispatch_sandbox_agent success: %v", err)
	}
	if out["task_id"] != "task_gcs_1" {
		t.Fatalf("unexpected task_id: %v", out["task_id"])
	}
	snap := collector.Snapshot()
	if snap.Counters.CloudRunDispatches != 1 || snap.Counters.CloudRunErrors != 0 {
		t.Fatalf("unexpected telemetry after success: dispatches=%d errors=%d", snap.Counters.CloudRunDispatches, snap.Counters.CloudRunErrors)
	}

	rawJobs, ok, err := st.GetRuntimeValue(ctx, selfImprovePendingJobsKey)
	if err != nil || !ok {
		t.Fatalf("expected tracked job in store, ok=%v err=%v", ok, err)
	}
	var jobs []trackedWorkerJob
	if err := json.Unmarshal([]byte(rawJobs), &jobs); err != nil {
		t.Fatalf("unmarshal tracked jobs: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("len(jobs) = %d, want 1", len(jobs))
	}
	if jobs[0].Repo != "acme/ghostteam" || jobs[0].Branch != "agent/test-branch" || jobs[0].TaskID != "task_gcs_1" || jobs[0].ResultGCSURI != "gs://acme-bucket/results/task_gcs_1.json" {
		t.Fatalf("unexpected tracked job: %+v", jobs[0])
	}

	// 2. Success with empty ResultGCSURI: records telemetry, does not append tracked job.
	cr.exec = cloudrun.Execution{
		TaskID:       "task_no_gcs",
		Name:         "projects/acme/locations/us-west1/jobs/worker/executions/exec-2",
		ResultGCSURI: "",
	}
	if _, err := orch.executeAgentTool(ctx, false, admin, "dispatch_sandbox_agent", map[string]any{
		"objective": "Run ephemeral check",
	}); err != nil {
		t.Fatalf("dispatch_sandbox_agent empty gcs: %v", err)
	}
	snap = collector.Snapshot()
	if snap.Counters.CloudRunDispatches != 2 || snap.Counters.CloudRunErrors != 0 {
		t.Fatalf("unexpected telemetry after second success: dispatches=%d errors=%d", snap.Counters.CloudRunDispatches, snap.Counters.CloudRunErrors)
	}
	rawJobs, _, _ = st.GetRuntimeValue(ctx, selfImprovePendingJobsKey)
	jobs = nil
	_ = json.Unmarshal([]byte(rawJobs), &jobs)
	if len(jobs) != 1 {
		t.Fatalf("expected no new tracked job for empty ResultGCSURI, got %d", len(jobs))
	}

	// 3. Failure: records cloudrun_dispatch failure telemetry and returns error.
	cr.err = errors.New("cloudrun unavailable")
	if _, err := orch.executeAgentTool(ctx, false, admin, "dispatch_sandbox_agent", map[string]any{
		"objective": "Failing dispatch",
	}); err == nil {
		t.Fatalf("expected error from failing DispatchJob")
	}
	snap = collector.Snapshot()
	if snap.Counters.CloudRunDispatches != 3 || snap.Counters.CloudRunErrors != 1 {
		t.Fatalf("unexpected telemetry after failure: dispatches=%d errors=%d", snap.Counters.CloudRunDispatches, snap.Counters.CloudRunErrors)
	}

	// 4. Nil telemetry: does not panic on failure or success.
	orch.telemetry = nil
	if _, err := orch.executeAgentTool(ctx, false, admin, "dispatch_sandbox_agent", map[string]any{
		"objective": "Nil telemetry failure",
	}); err == nil {
		t.Fatalf("expected error with nil telemetry")
	}
	cr.err = nil
	cr.exec = cloudrun.Execution{TaskID: "task_nil_tel", Name: "exec-3"}
	if _, err := orch.executeAgentTool(ctx, false, admin, "dispatch_sandbox_agent", map[string]any{
		"objective": "Nil telemetry success",
	}); err != nil {
		t.Fatalf("unexpected error with nil telemetry: %v", err)
	}
}

func TestLookupPublicRegistryToolExposedAndFailClosed(t *testing.T) {
	secSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"hits":{"total":{"value":1},"hits":[{"_source":{"display_names":["Acme Credit Partners LP"],"form":"D"}}]}}`))
	}))
	defer secSrv.Close()

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "reg.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sc := scout.New(&fakeBookClient{}, st, scout.Config{SECEndpoint: secSrv.URL})
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Scout:     sc,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	// 1. Exposed even in read-only DM mode.
	found := false
	for _, spec := range orch.buildAgentTools(true) {
		if spec.Name == "lookup_public_registry" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected lookup_public_registry in read-only agent tools when scout is configured")
	}

	ctx := context.Background()
	caller := config.User{TelegramID: 10002, DisplayName: "Bob", Tier: config.TierProactivePilot}

	// 2. Valid SEC lookup succeeds at $0.00 spend.
	res, err := orch.executeAgentTool(ctx, true, caller, "lookup_public_registry", map[string]any{
		"provider": "sec",
		"query":    "Acme Credit Partners",
	})
	if err != nil {
		t.Fatalf("lookup_public_registry sec: %v", err)
	}
	if res["provider"] != "sec" {
		t.Fatalf("unexpected provider in response: %+v", res)
	}
	findings, ok := res["findings"].([]scout.Finding)
	if !ok || len(findings) != 1 || findings[0].CostUSD != 0 {
		t.Fatalf("expected 1 free SEC finding, got %+v", res["findings"])
	}

	// 3. Disallowed provider (e.g. paid brightdata or unknown) fails closed.
	badRes, err := orch.executeAgentTool(ctx, true, caller, "lookup_public_registry", map[string]any{
		"provider": "brightdata",
		"query":    "Acme Credit Partners",
	})
	if err != nil {
		t.Fatalf("expected error map rather than transport error: %v", err)
	}
	if _, hasErr := badRes["error"]; !hasErr {
		t.Fatalf("expected fail-closed error for non-registry provider, got %+v", badRes)
	}
}
