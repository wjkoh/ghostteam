package cloudrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
)

// DockerConfig configures a cloud-agnostic local Docker sandbox worker implementing JobRunner
// so non-GCP deployments (laptops, Hetzner, AWS, Fly) can run autonomous PR jobs without Cloud Run.
type DockerConfig struct {
	Image      string
	ResultsDir string
	DockerBin  string
}

// DockerConfigFromEnv loads optional local Docker worker settings from environment variables.
func DockerConfigFromEnv() DockerConfig {
	dir := strings.TrimSpace(os.Getenv("GHOSTTEAM_DOCKER_RESULTS_DIR"))
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "ghostteam-docker-results")
	}
	return DockerConfig{
		Image:      strings.TrimSpace(os.Getenv("GHOSTTEAM_DOCKER_WORKER_IMAGE")),
		ResultsDir: dir,
		DockerBin:  "docker",
	}
}

// Enabled reports whether a local Docker worker image is configured.
func (c DockerConfig) Enabled() bool {
	return strings.TrimSpace(c.Image) != ""
}

// DockerJobRunner implements JobRunner by launching ephemeral `docker run --rm` containers.
type DockerJobRunner struct {
	cfg     DockerConfig
	runFunc func(ctx context.Context, bin string, args []string) error

	mu     sync.Mutex
	states map[string]string // execName -> "running" | "succeeded" | "failed"
}

var _ JobRunner = (*DockerJobRunner)(nil)

// NewDockerJobRunner constructs a local Docker sandbox JobRunner.
func NewDockerJobRunner(cfg DockerConfig) *DockerJobRunner {
	if strings.TrimSpace(cfg.DockerBin) == "" {
		cfg.DockerBin = "docker"
	}
	if strings.TrimSpace(cfg.ResultsDir) == "" {
		cfg.ResultsDir = filepath.Join(os.TempDir(), "ghostteam-docker-results")
	}
	return &DockerJobRunner{
		cfg:    cfg,
		states: make(map[string]string),
		runFunc: func(ctx context.Context, bin string, args []string) error {
			cmd := exec.CommandContext(ctx, bin, args...)
			return cmd.Run()
		},
	}
}

// DispatchJob launches an isolated ephemeral Docker container in the background and returns immediately.
func (d *DockerJobRunner) DispatchJob(_ context.Context, req JobRequest) (Execution, error) {
	if !d.cfg.Enabled() {
		return Execution{}, ErrNotConfigured
	}
	kind := strings.TrimSpace(req.Kind)
	if kind == "" {
		return Execution{}, fmt.Errorf("%w: empty kind", ErrInvalidTask)
	}
	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		taskID = fmt.Sprintf("docker-%s-%d", kind, time.Now().UTC().UnixNano())
	}
	if !isSafeDockerTaskID(taskID) {
		return Execution{}, fmt.Errorf("%w: unsafe task_id %q", ErrInvalidTask, taskID)
	}
	payload := strings.TrimSpace(req.PayloadJSON)
	if payload == "" {
		payload = "{}"
	}
	if !json.Valid([]byte(payload)) {
		return Execution{}, fmt.Errorf("%w: invalid payload_json", ErrInvalidTask)
	}
	if err := os.MkdirAll(d.cfg.ResultsDir, 0o700); err != nil {
		return Execution{}, fmt.Errorf("docker runner mkdir results: %w", err)
	}

	resultFile := filepath.Join(d.cfg.ResultsDir, taskID+".json")
	execName := "docker://local/" + taskID
	var envLines []string
	for _, key := range []string{
		"GEMINI_API_KEY",
		"GITHUB_TOKEN",
		"BUILDER_GITHUB_TOKEN",
		"GITHUB_APP_ID",
		"GITHUB_APP_INSTALLATION_ID",
		"GITHUB_APP_PRIVATE_KEY",
		"PUBLIC_REPO_DENY_PATTERNS",
	} {
		if v := config.SecretEnv(key); v != "" {
			targetKey := key
			if key == "BUILDER_GITHUB_TOKEN" && config.SecretEnv("GITHUB_TOKEN") == "" {
				targetKey = "GITHUB_TOKEN"
			}
			// Encode multiline PEM secrets safely so docker --env-file keeps one KEY=VALUE per line.
			v = strings.ReplaceAll(v, "\r\n", "\n")
			v = strings.ReplaceAll(v, "\n", `\n`)
			envLines = append(envLines, targetKey+"="+v)
		}
	}
	var envFilePath string
	if len(envLines) > 0 {
		ef, eErr := os.CreateTemp(d.cfg.ResultsDir, ".env-"+taskID+"-*")
		if eErr != nil {
			return Execution{}, fmt.Errorf("docker runner create env file: %w", eErr)
		}
		_ = ef.Chmod(0o600)
		envFilePath = ef.Name()
		_, wErr := ef.WriteString(strings.Join(envLines, "\n") + "\n")
		cErr := ef.Close()
		if wErr != nil || cErr != nil {
			_ = os.Remove(envFilePath)
			return Execution{}, fmt.Errorf("docker runner write env file: %w", wErr)
		}
	}

	args := []string{
		"run", "--rm",
		"--security-opt=no-new-privileges:true",
		"--cap-drop=ALL",
		"--pids-limit=256",
		"-v", d.cfg.ResultsDir + ":/out",
		"-e", "TASK_ID=" + taskID,
		"-e", "TASK_KIND=" + kind,
		"-e", "TASK_PAYLOAD_JSON=" + payload,
		"-e", "LOCAL_RESULT_FILE=/out/" + taskID + ".json",
	}
	if envFilePath != "" {
		args = append(args, "--env-file", envFilePath)
	}
	args = append(args, d.cfg.Image)

	d.mu.Lock()
	d.states[execName] = "running"
	d.mu.Unlock()

	go func() {
		if envFilePath != "" {
			defer func() { _ = os.Remove(envFilePath) }()
		}
		runCtx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		err := d.runFunc(runCtx, d.cfg.DockerBin, args)
		d.mu.Lock()
		if err != nil {
			d.states[execName] = "failed"
		} else {
			d.states[execName] = "succeeded"
		}
		d.mu.Unlock()
	}()

	return Execution{
		Name:         execName,
		TaskID:       taskID,
		Kind:         kind,
		ResultGCSURI: "file://" + resultFile,
	}, nil
}

// ExecutionState returns the tracked state ("running", "succeeded", "failed", or "").
func (d *DockerJobRunner) ExecutionState(execName string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.states[execName]
}

// ReadLocalResult reads the output artifact written by the Docker worker.
func (d *DockerJobRunner) ReadLocalResult(uri string) ([]byte, error) {
	if !strings.HasPrefix(uri, "file://") {
		return nil, errors.New("docker runner: expected file:// result uri")
	}
	clean := filepath.Clean(strings.TrimPrefix(uri, "file://"))
	base := filepath.Clean(d.cfg.ResultsDir) + string(os.PathSeparator)
	if !strings.HasPrefix(clean, base) {
		return nil, errors.New("docker runner: result path escapes results dir")
	}
	return os.ReadFile(clean)
}

func isSafeDockerTaskID(id string) bool {
	if id == "" || len(id) > 128 || strings.Contains(id, "..") {
		return false
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}
