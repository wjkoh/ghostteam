package cloudrun

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type vkfTokenSource struct{ tok string }

func (s vkfTokenSource) Token(context.Context) (string, error) { return s.tok, nil }

func TestValidateMediaURLFailClosed(t *testing.T) {
	blocked := []string{
		"",
		"http://cdn.example.com/video.mp4",
		"file:///etc/passwd",
		"https://user:pass@cdn.example.com/video.mp4",
		"https://localhost/video.mp4",
		"https://localhost./video.mp4",
		"https://sub.localhost/video.mp4",
		"https://metadata/computeMetadata/v1/",
		"https://metadata./computeMetadata/v1/",
		"https://metadata.google.internal/computeMetadata/v1/",
		"https://metadata.google.internal./computeMetadata/v1/",
		"https://printer.local/video.mp4",
		"https://127.0.0.1/video.mp4",
		"https://169.254.169.254/latest/meta-data/",
		"https://10.0.0.1/video.mp4",
		"https://192.168.1.1/video.mp4",
		"https://100.64.0.1/video.mp4",
		"https://[::1]/video.mp4",
		"https://[::ffff:127.0.0.1]/video.mp4",
	}
	for _, u := range blocked {
		if err := ValidateMediaURL(u); err == nil {
			t.Errorf("ValidateMediaURL(%q) = nil, want error", u)
		}
	}

	allowed := []string{
		"https://recallai-us-west-2-production.s3.amazonaws.com/video.mp4?sig=abc",
		"https://cdn.example.com/media/meeting.mp4",
	}
	for _, u := range allowed {
		if err := ValidateMediaURL(u); err != nil {
			t.Errorf("ValidateMediaURL(%q) = %v, want nil", u, err)
		}
	}
}

func TestDispatchVideoKeyframesValidationAndSuccess(t *testing.T) {
	var called bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"metadata":{"name":"projects/p/locations/us-west1/jobs/j/executions/exec-1"}}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		Project:      "test-proj",
		Region:       "us-west1",
		JobName:      "gd-worker",
		ResultBucket: "test-bucket",
		BaseURL:      srv.URL,
	})
	cli.SetTokenSource(vkfTokenSource{tok: "tok"})
	cli.SetHTTPClient(srv.Client())

	// Rejects SSRF video_url before making any HTTP call.
	if _, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:      "vkf_bad",
		Kind:        "video_keyframes",
		PayloadJSON: `{"video_url":"https://metadata.google.internal./v1","output_gcs_prefix":"gs://test-bucket/media/keyframes/b1"}`,
	}); err == nil {
		t.Fatalf("expected error for blocked metadata URL")
	}
	if called {
		t.Fatalf("expected zero HTTP calls when payload validation fails")
	}

	// Rejects empty output_gcs_prefix before making any HTTP call.
	if _, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:      "vkf_empty_prefix",
		Kind:        "video_keyframes",
		PayloadJSON: `{"video_url":"https://cdn.example.com/meeting.mp4","output_gcs_prefix":""}`,
	}); err == nil {
		t.Fatalf("expected error for empty output_gcs_prefix")
	}
	if called {
		t.Fatalf("expected zero HTTP calls when output_gcs_prefix is empty")
	}

	// Dispatches valid video_keyframes job.
	exec, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:      "vkf_ok",
		Kind:        "video_keyframes",
		PayloadJSON: `{"video_url":"https://cdn.example.com/meeting.mp4","output_gcs_prefix":"gs://test-bucket/media/keyframes/b1","max_keyframes":12,"scene_threshold":0.25}`,
	})
	if err != nil {
		t.Fatalf("DispatchJob valid video_keyframes: %v", err)
	}
	if !called || !strings.Contains(exec.Name, "exec-1") {
		t.Fatalf("unexpected execution: called=%v exec=%+v", called, exec)
	}
}

func TestWorkerEntrypointVideoKeyframesSyntax(t *testing.T) {
	scriptPath := filepath.Join("..", "..", "deploy", "worker", "entrypoint.sh")
	raw, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read entrypoint.sh: %v", err)
	}
	if _, err := exec.LookPath("bash"); err == nil {
		out, err := exec.Command("bash", "-n", scriptPath).CombinedOutput()
		if err != nil {
			t.Fatalf("bash -n entrypoint.sh failed: %v\n%s", err, string(out))
		}
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	// Compile every <<'PY' ... PY heredoc block in entrypoint.sh.
	lines := strings.Split(string(raw), "\n")
	var block []string
	inBlock := false
	blockCount := 0
	for _, line := range lines {
		if !inBlock && strings.Contains(line, "<<'PY'") {
			inBlock = true
			block = block[:0]
			continue
		}
		if inBlock && strings.TrimSpace(line) == "PY" {
			inBlock = false
			blockCount++
			tmpPy := filepath.Join(t.TempDir(), "block.py")
			if err := os.WriteFile(tmpPy, []byte(strings.Join(block, "\n")+"\n"), 0o600); err != nil {
				t.Fatalf("write temp python block: %v", err)
			}
			out, err := exec.Command("python3", "-m", "py_compile", tmpPy).CombinedOutput()
			if err != nil {
				t.Fatalf("python3 py_compile failed on heredoc #%d: %v\n%s", blockCount, err, string(out))
			}
			continue
		}
		if inBlock {
			block = append(block, line)
		}
	}
	if blockCount == 0 {
		t.Fatalf("expected at least one <<'PY' heredoc block in entrypoint.sh")
	}
}
