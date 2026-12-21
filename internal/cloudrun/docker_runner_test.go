package cloudrun

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDockerJobRunnerDispatchAndResultRead(t *testing.T) {
	resultsDir := t.TempDir()
	t.Setenv("GEMINI_API_KEY", "test-gem-key")
	t.Setenv("PUBLIC_REPO_DENY_PATTERNS", "SecretOrg")

	runner := NewDockerJobRunner(DockerConfig{
		Image:      "ghcr.io/example/ghostteam-worker:latest",
		ResultsDir: resultsDir,
		DockerBin:  "docker",
	})

	var mu sync.Mutex
	var gotArgs []string
	var gotEnvContent string
	done := make(chan struct{})
	runner.runFunc = func(_ context.Context, _ string, args []string) error {
		mu.Lock()
		gotArgs = append([]string(nil), args...)
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--env-file" {
				if raw, rErr := os.ReadFile(args[i+1]); rErr == nil {
					gotEnvContent = string(raw)
				}
			}
		}
		mu.Unlock()
		_ = os.WriteFile(filepath.Join(resultsDir, "task-docker-1.json"), []byte(`{"status":"ok"}`), 0o600)
		close(done)
		return nil
	}

	exec, err := runner.DispatchJob(context.Background(), JobRequest{
		TaskID:      "task-docker-1",
		Kind:        "agent_task",
		PayloadJSON: `{"objective":"Run unit tests"}`,
	})
	if err != nil {
		t.Fatalf("DispatchJob: %v", err)
	}
	if !strings.HasPrefix(exec.ResultGCSURI, "file://") {
		t.Fatalf("expected file:// result URI, got %q", exec.ResultGCSURI)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for docker runner func")
	}
	// Poll briefly for state transition after runFunc returns.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runner.ExecutionState(exec.Name) == "succeeded" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st := runner.ExecutionState(exec.Name); st != "succeeded" {
		t.Fatalf("expected succeeded state, got %q", st)
	}
	mu.Lock()
	joined := strings.Join(gotArgs, " ")
	envBody := gotEnvContent
	mu.Unlock()
	if strings.Contains(joined, "test-gem-key") || strings.Contains(joined, "SecretOrg") {
		t.Fatalf("secrets must never appear in docker argv: %s", joined)
	}
	if !strings.Contains(joined, "--env-file") ||
		!strings.Contains(joined, "--cap-drop=ALL") ||
		!strings.Contains(joined, "--security-opt=no-new-privileges:true") {
		t.Fatalf("missing expected docker hardening args: %s", joined)
	}
	if !strings.Contains(envBody, "GEMINI_API_KEY=test-gem-key") || !strings.Contains(envBody, "PUBLIC_REPO_DENY_PATTERNS=SecretOrg") {
		t.Fatalf("expected secrets inside 0600 env-file, got %q", envBody)
	}
	raw, err := runner.ReadLocalResult(exec.ResultGCSURI)
	if err != nil || string(raw) != `{"status":"ok"}` {
		t.Fatalf("ReadLocalResult: raw=%q err=%v", string(raw), err)
	}

	// Reject path traversal task IDs and escape URIs fail-closed.
	if _, err := runner.DispatchJob(context.Background(), JobRequest{
		TaskID:      "../escape",
		Kind:        "agent_task",
		PayloadJSON: `{}`,
	}); err == nil {
		t.Fatal("expected traversal task_id to be rejected")
	}
	if _, err := runner.ReadLocalResult("file:///etc/passwd"); err == nil {
		t.Fatal("expected ReadLocalResult path escape to be rejected")
	}
}
