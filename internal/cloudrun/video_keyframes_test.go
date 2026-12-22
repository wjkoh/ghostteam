package cloudrun

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type videoTestTokenSource struct{ tok string }

func (s videoTestTokenSource) Token(_ context.Context) (string, error) { return s.tok, nil }

func TestValidateMediaURLFailClosed(t *testing.T) {
	valid := []string{
		"https://media.example.com/recall/video_mixed.mp4?sig=abc",
		"https://storage.googleapis.com/bucket/video.mp4",
	}
	for _, u := range valid {
		if _, err := ValidateMediaURL(u); err != nil {
			t.Errorf("expected valid URL %q, got err=%v", u, err)
		}
	}

	invalid := []string{
		"",
		"http://media.example.com/video.mp4",
		"file:///etc/passwd",
		"https://localhost/video.mp4",
		"https://127.0.0.1/video.mp4",
		"https://10.0.0.5/video.mp4",
		"https://169.254.169.254/computeMetadata/v1/",
		"https://metadata.google.internal/computeMetadata/v1/",
		"https://[::1]/video.mp4",
	}
	for _, u := range invalid {
		if _, err := ValidateMediaURL(u); err == nil {
			t.Errorf("expected invalid URL %q to be rejected fail-closed", u)
		}
	}
}

func TestDispatchJobVideoKeyframesValidationAndPayload(t *testing.T) {
	var dispatchedBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatchedBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"projects/p/locations/us-west1/jobs/worker/executions/exec-1"}`))
	}))
	defer srv.Close()

	client := NewClient(Config{
		Project:      "demo-proj",
		Region:       "us-west1",
		JobName:      "worker",
		ResultBucket: "demo-bucket",
		BaseURL:      srv.URL,
	})
	client.tokens = videoTestTokenSource{tok: "test-token"}

	// Reject non-HTTPS video_url fail-closed.
	_, err := client.DispatchJob(context.Background(), JobRequest{
		TaskID:      "keyframes_bad",
		Kind:        "video_keyframes",
		PayloadJSON: `{"video_url":"http://127.0.0.1/a.mp4","output_gcs_prefix":"gs://demo-bucket/media/keyframes/b1"}`,
	})
	if !errors.Is(err, ErrInvalidTask) {
		t.Fatalf("expected ErrInvalidTask for non-HTTPS video_url, got %v", err)
	}

	// Valid video_keyframes dispatch.
	payload, _ := json.Marshal(map[string]any{
		"video_url":         "https://media.example.com/mixed.mp4",
		"output_gcs_prefix": "gs://demo-bucket/media/keyframes/bot_1",
		"max_keyframes":     12,
		"scene_threshold":   0.25,
	})
	exec, err := client.DispatchJob(context.Background(), JobRequest{
		TaskID:      "keyframes_bot_1",
		Kind:        "video_keyframes",
		PayloadJSON: string(payload),
	})
	if err != nil {
		t.Fatalf("DispatchJob video_keyframes failed: %v", err)
	}
	if exec.TaskID != "keyframes_bot_1" || !strings.HasPrefix(exec.ResultGCSURI, "gs://demo-bucket/worker-results/") {
		t.Fatalf("unexpected execution: %+v", exec)
	}
	if !strings.Contains(string(dispatchedBody), `"video_keyframes"`) || !strings.Contains(string(dispatchedBody), "media.example.com/mixed.mp4") {
		t.Fatalf("expected video_keyframes payload in dispatch body, got %s", string(dispatchedBody))
	}
}
