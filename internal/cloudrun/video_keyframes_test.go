package cloudrun

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type kfTokenSource string

func (s kfTokenSource) Token(context.Context) (string, error) { return string(s), nil }

func TestDispatchJobVideoKeyframesValidationAndPayload(t *testing.T) {
	var gotEnv map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Overrides struct {
				ContainerOverrides []struct {
					Env []struct {
						Name  string `json:"name"`
						Value string `json:"value"`
					} `json:"env"`
				} `json:"containerOverrides"`
			} `json:"overrides"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		gotEnv = make(map[string]string)
		if len(body.Overrides.ContainerOverrides) > 0 {
			for _, e := range body.Overrides.ContainerOverrides[0].Env {
				gotEnv[e.Name] = e.Value
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"projects/p/locations/us-west1/jobs/j/executions/exec-1"}`))
	}))
	defer srv.Close()

	c := NewClient(Config{
		Project:      "test-proj",
		Region:       "us-west1",
		JobName:      "gd-worker",
		ResultBucket: "test-bucket",
		BaseURL:      srv.URL,
	})
	c.tokens = kfTokenSource("fake-token")

	// Reject non-HTTPS and private/loopback URLs fail-closed.
	badPayloads := []string{
		`{"video_url":"http://media.example.test/v.mp4","output_gcs_prefix":"gs://test-bucket/media/keyframes/b1"}`,
		`{"video_url":"https://127.0.0.1/v.mp4","output_gcs_prefix":"gs://test-bucket/media/keyframes/b1"}`,
		`{"video_url":"https://10.0.0.5/v.mp4","output_gcs_prefix":"gs://test-bucket/media/keyframes/b1"}`,
		`{"video_url":"https://localhost/v.mp4","output_gcs_prefix":"gs://test-bucket/media/keyframes/b1"}`,
		`{"video_url":"https://media.example.test/v.mp4","output_gcs_prefix":"http://not-gcs"}`,
	}
	for _, p := range badPayloads {
		_, err := c.DispatchJob(context.Background(), JobRequest{
			TaskID:      "vkf-bad",
			Kind:        "video_keyframes",
			PayloadJSON: p,
		})
		if !errors.Is(err, ErrInvalidTask) {
			t.Fatalf("expected ErrInvalidTask for payload %s, got %v", p, err)
		}
	}

	// Valid video_keyframes dispatch.
	validPayload := `{"video_url":"https://media.example.test/video/b1.mp4","output_gcs_prefix":"gs://test-bucket/media/keyframes/b1","max_keyframes":12,"scene_threshold":0.25}`
	exec, err := c.DispatchJob(context.Background(), JobRequest{
		TaskID:      "vkf-ok",
		Kind:        "video_keyframes",
		PayloadJSON: validPayload,
	})
	if err != nil {
		t.Fatalf("DispatchJob valid video_keyframes: %v", err)
	}
	if exec.TaskID != "vkf-ok" {
		t.Fatalf("unexpected task_id %q", exec.TaskID)
	}
	if gotEnv["TASK_KIND"] != "video_keyframes" {
		t.Fatalf("expected TASK_KIND=video_keyframes, got %q", gotEnv["TASK_KIND"])
	}
	if !strings.Contains(gotEnv["TASK_PAYLOAD_JSON"], "https://media.example.test/video/b1.mp4") {
		t.Fatalf("unexpected TASK_PAYLOAD_JSON: %q", gotEnv["TASK_PAYLOAD_JSON"])
	}
}
