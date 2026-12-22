package cloudrun

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type vkTokenSource string

func (s vkTokenSource) Token(context.Context) (string, error) { return string(s), nil }

func TestDispatchVideoKeyframesValidationAndPayload(t *testing.T) {
	var dispatchedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&dispatchedBody); err != nil {
			t.Fatalf("decode dispatch body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"metadata":{"name":"projects/p/locations/us-west1/jobs/w/executions/exec-1"}}`))
	}))
	defer srv.Close()

	c := NewClient(Config{
		Project:      "demo-project",
		Region:       "us-west1",
		JobName:      "ghostteam-worker",
		ResultBucket: "demo-media",
		BaseURL:      srv.URL,
	})
	c.SetTokenSource(vkTokenSource("fake-token"))

	// Reject non-HTTPS, localhost, private IP, and invalid GCS prefix fail-closed.
	badPayloads := []string{
		`{"video_url":"http://cdn.example.test/v.mp4","output_gcs_prefix":"gs://demo-media/keyframes/b1"}`,
		`{"video_url":"https://localhost/v.mp4","output_gcs_prefix":"gs://demo-media/keyframes/b1"}`,
		`{"video_url":"https://127.0.0.1/v.mp4","output_gcs_prefix":"gs://demo-media/keyframes/b1"}`,
		`{"video_url":"https://10.0.0.5/v.mp4","output_gcs_prefix":"gs://demo-media/keyframes/b1"}`,
		`{"video_url":"https://169.254.169.254/latest","output_gcs_prefix":"gs://demo-media/keyframes/b1"}`,
		`{"video_url":"https://cdn.example.test/v.mp4","output_gcs_prefix":"http://not-gcs/prefix"}`,
	}
	for _, p := range badPayloads {
		_, err := c.DispatchJob(context.Background(), JobRequest{
			TaskID:      "vk_bad",
			Kind:        "video_keyframes",
			PayloadJSON: p,
		})
		if !errors.Is(err, ErrInvalidTask) {
			t.Fatalf("expected ErrInvalidTask for payload %s, got %v", p, err)
		}
	}

	// Valid payload succeeds and dispatches with TASK_KIND=video_keyframes.
	exec, err := c.DispatchJob(context.Background(), JobRequest{
		TaskID:      "vk_bot_1",
		Kind:        "video_keyframes",
		PayloadJSON: `{"video_url":"https://cdn.example.test/video.mp4","output_gcs_prefix":"gs://demo-media/media/keyframes/bot_1","max_keyframes":12,"scene_threshold":0.25}`,
	})
	if err != nil {
		t.Fatalf("DispatchJob video_keyframes: %v", err)
	}
	if exec.Kind != "video_keyframes" || exec.ResultGCSURI != "gs://demo-media/worker-results/vk_bot_1.json" {
		t.Fatalf("unexpected execution: %+v", exec)
	}
	if dispatchedBody == nil {
		t.Fatalf("expected Cloud Run dispatch request body")
	}
}
