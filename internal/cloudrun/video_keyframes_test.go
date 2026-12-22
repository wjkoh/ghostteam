package cloudrun

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidateVideoURLFailClosed(t *testing.T) {
	bad := []string{
		"",
		"http://cdn.example.test/video.mp4",
		"file:///tmp/video.mp4",
		"https://localhost/video.mp4",
		"https://127.0.0.1/video.mp4",
		"https://10.0.0.5/video.mp4",
		"https://169.254.169.254/latest/meta-data",
		"https://192.168.1.10/video.mp4",
		"https://[::1]/video.mp4",
	}
	for _, u := range bad {
		if err := ValidateVideoURL(u); !errors.Is(err, ErrInvalidTask) {
			t.Errorf("ValidateVideoURL(%q) = %v, want ErrInvalidTask", u, err)
		}
	}
	if err := ValidateVideoURL("https://recallai-prod-media.s3.amazonaws.com/video/bot-1.mp4"); err != nil {
		t.Errorf("ValidateVideoURL valid https failed: %v", err)
	}
}

func TestDispatchVideoKeyframesJob(t *testing.T) {
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Fatalf("decode: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"metadata":{"name":"projects/p/locations/us-west1/jobs/worker/executions/exec-kf-1"}}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		Project:      "demo-project",
		Region:       "us-west1",
		JobName:      "demo-worker",
		ResultBucket: "demo-bucket",
		BaseURL:      srv.URL,
	})
	cli.tokens = staticToken("test-token")
	cli.http = srv.Client()

	// Reject private IP fail-closed.
	if _, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:      "keyframes_bad",
		Kind:        "video_keyframes",
		PayloadJSON: `{"video_url":"https://127.0.0.1/video.mp4","output_gcs_prefix":"gs://demo-bucket/media/keyframes/bot-1"}`,
	}); !errors.Is(err, ErrInvalidTask) {
		t.Fatalf("expected ErrInvalidTask for loopback IP, got %v", err)
	}

	// Valid video_keyframes dispatch.
	exec, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:      "keyframes_bot1",
		Kind:        "video_keyframes",
		PayloadJSON: `{"video_url":"https://cdn.example.test/video/bot-1.mp4","output_gcs_prefix":"gs://demo-bucket/media/keyframes/bot-1","max_keyframes":12,"scene_threshold":0.25}`,
	})
	if err != nil {
		t.Fatalf("DispatchJob video_keyframes: %v", err)
	}
	if exec.Name == "" || exec.ResultGCSURI != "gs://demo-bucket/worker-results/keyframes_bot1.json" {
		t.Fatalf("unexpected execution: %+v", exec)
	}
}
