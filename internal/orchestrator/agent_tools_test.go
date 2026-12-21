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
	"time"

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
		wl:        &config.Whitelist{SelfImproveRepos: []string{"acme/ghostteam"}},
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

func TestScheduleInboxTaskAdminOnlyInReadOnlyMode(t *testing.T) {
	ctx := context.Background()
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "schedule_readonly.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	admin := config.User{TelegramID: 10001, DisplayName: "Alice", Tier: config.TierPilotAdmin}
	nonAdmin := config.User{TelegramID: 10002, DisplayName: "Bob", Tier: config.TierProactivePilot}

	hasTool := func(specs []AgentToolSpec, name string) bool {
		for _, s := range specs {
			if s.Name == name {
				return true
			}
		}
		return false
	}

	// 1. Read-only tool definitions expose schedule_inbox_task ONLY to pilot_admin.
	adminSpecs := orch.buildAgentToolsForCaller(true, admin)
	if !hasTool(adminSpecs, "schedule_inbox_task") {
		t.Fatalf("expected schedule_inbox_task exposed to pilot_admin in read-only mode")
	}
	for _, blocked := range []string{"update_ontology", "save_private_note", "queue_teammate_outreach", "dispatch_sandbox_agent"} {
		if hasTool(adminSpecs, blocked) {
			t.Fatalf("expected write tool %q disabled in read-only mode even for admin", blocked)
		}
	}
	if hasTool(orch.buildAgentToolsForCaller(true, nonAdmin), "schedule_inbox_task") {
		t.Fatalf("expected schedule_inbox_task hidden from non-admin in read-only mode")
	}
	if hasTool(orch.buildAgentTools(true), "schedule_inbox_task") {
		t.Fatalf("expected schedule_inbox_task hidden from default buildAgentTools(true)")
	}

	// 2. Non-admin and unauthenticated callers are denied fail-closed at execution time.
	for _, u := range []config.User{nonAdmin, {}} {
		res, err := orch.executeAgentTool(ctx, true, u, "schedule_inbox_task", map[string]any{
			"title":        "Unauthorized task",
			"instructions": "Must be denied",
		})
		if err != nil {
			t.Fatalf("unexpected transport error: %v", err)
		}
		if res["error"] == nil {
			t.Fatalf("expected fail-closed error for tier=%q, got %+v", u.Tier, res)
		}
	}

	// 3. Authenticated pilot_admin can schedule an inbox task in read-only A2A/DM mode.
	adminRes, err := orch.executeAgentTool(ctx, true, admin, "schedule_inbox_task", map[string]any{
		"title":        "Admin A2A delegated task",
		"instructions": "Verify deployment readiness after release.",
		"source_ref":   "a2a:admin-test-1",
	})
	if err != nil {
		t.Fatalf("admin schedule_inbox_task error: %v", err)
	}
	if adminRes["created"] != true || adminRes["goal_id"] == "" {
		t.Fatalf("expected created inbox goal for admin, got %+v", adminRes)
	}

	// 4. Destructive/write tools remain blocked in read-only mode even for pilot_admin.
	ontRes, err := orch.executeAgentTool(ctx, true, admin, "update_ontology", map[string]any{
		"commit_message": "must fail",
	})
	if err != nil || ontRes["error"] == nil {
		t.Fatalf("expected update_ontology blocked in read-only mode for admin, got %+v err=%v", ontRes, err)
	}
}

func TestGetSystemTelemetryIncludesPersistentSpendAndGoldenEvalCount(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "telemetry_tool.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.RecordLLMUsage(ctx, time.Now().UTC(), "agent_turn", "gemini-4-neon", 100000, 10000, 5000, true); err != nil {
		t.Fatalf("RecordLLMUsage: %v", err)
	}
	if err := st.UpsertGoldenEvalTask(ctx, store.GoldenEvalTask{
		TaskID:           "pr_merge:acme/app#42",
		Category:         "pr_merge",
		Instruction:      "Fix bug",
		ReferenceOutcome: "Merged",
		BaselineModel:    "gemini-4-neon",
		Outcome:          "pass",
	}); err != nil {
		t.Fatalf("UpsertGoldenEvalTask: %v", err)
	}

	orch := &Orchestrator{
		log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:     st,
		telemetry: telemetry.NewCollector(),
	}
	admin := config.User{Tier: config.TierPilotAdmin}

	res, err := orch.executeAgentTool(ctx, true, admin, "get_system_telemetry", nil)
	if err != nil {
		t.Fatalf("get_system_telemetry: %v", err)
	}
	usage, ok := res["llm_usage_summary"].(store.LLMUsageSummary)
	if !ok {
		t.Fatalf("expected llm_usage_summary in telemetry output, got %T (%+v)", res["llm_usage_summary"], res)
	}
	if usage.TodayUSD <= 0 || usage.TodayCalls != 1 {
		t.Fatalf("unexpected llm_usage_summary: %+v", usage)
	}
	if gotCount, ok := res["golden_eval_tasks_count"].(int); !ok || gotCount != 1 {
		t.Fatalf("golden_eval_tasks_count = %v (%T), want 1", res["golden_eval_tasks_count"], res["golden_eval_tasks_count"])
	}
}
