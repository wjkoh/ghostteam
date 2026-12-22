package cloudrun

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidateVideoURLFailClosed(t *testing.T) {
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
		"https://service.internal/video.mp4",
		"https://printer.local/video.mp4",
		"https://127.0.0.1/video.mp4",
		"https://10.0.0.5/video.mp4",
		"https://169.254.169.254/latest/meta-data/",
		"https://100.64.0.1/video.mp4",
		"https://[::1]/video.mp4",
		"https://[::ffff:127.0.0.1]/video.mp4",
		"https://[::ffff:169.254.169.254]/latest/meta-data/",
	}
	for _, u := range blocked {
		if err := ValidateVideoURL(u); err == nil {
			t.Errorf("expected ValidateVideoURL(%q) to fail, got nil", u)
		}
	}

	allowed := []string{
		"https://cdn.example.com/recordings/video.mp4?sig=abc",
		"https://us-west-2.recall.ai/media/video_mixed.mp4",
	}
	for _, u := range allowed {
		if err := ValidateVideoURL(u); err != nil {
			t.Errorf("expected ValidateVideoURL(%q) to succeed, got %v", u, err)
		}
	}
}

func TestDispatchJobVideoKeyframes(t *testing.T) {
	var dispatched bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatched = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"metadata":{"name":"projects/p/locations/us-west1/jobs/j/executions/e1"}}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		Project:      "test-proj",
		Region:       "us-west1",
		JobName:      "test-job",
		ResultBucket: "test-bucket",
		BaseURL:      srv.URL,
	})
	cli.tokens = &videoTestTokenSource{}

	// Reject SSRF URL in payload.
	badPayload, _ := json.Marshal(map[string]any{
		"video_url":         "https://metadata.google.internal./v1",
		"output_gcs_prefix": "gs://test-bucket/media/keyframes/bot-1",
		"max_keyframes":     12,
		"scene_threshold":   0.25,
	})
	if _, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:      "kf-bad",
		Kind:        "video_keyframes",
		PayloadJSON: string(badPayload),
	}); err == nil {
		t.Fatalf("expected error for SSRF video_url")
	}

	// Accept valid payload.
	goodPayload, _ := json.Marshal(map[string]any{
		"video_url":         "https://cdn.example.com/video_mixed.mp4",
		"output_gcs_prefix": "gs://test-bucket/media/keyframes/bot-1",
		"max_keyframes":     12,
		"scene_threshold":   0.25,
	})
	exec, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:      "kf-good",
		Kind:        "video_keyframes",
		PayloadJSON: string(goodPayload),
	})
	if err != nil {
		t.Fatalf("DispatchJob valid video_keyframes: %v", err)
	}
	if !dispatched || exec.Name == "" {
		t.Fatalf("expected dispatched execution, got dispatched=%v exec=%+v", dispatched, exec)
	}
}

type videoTestTokenSource struct{}

func (*videoTestTokenSource) Token(context.Context) (string, error) { return "tok", nil }
