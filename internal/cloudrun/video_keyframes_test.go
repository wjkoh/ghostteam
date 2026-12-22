package cloudrun

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDispatchVideoKeyframesValidationAndPayload(t *testing.T) {
	var gotPayload string
	var gotKind string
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
			t.Fatalf("decode: %v", err)
		}
		for _, kv := range body.Overrides.ContainerOverrides[0].Env {
			switch kv.Name {
			case "TASK_KIND":
				gotKind = kv.Value
			case "TASK_PAYLOAD_JSON":
				gotPayload = kv.Value
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"metadata":{"name":"projects/p/locations/us-west1/jobs/j/executions/exec-1"}}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		Project:      "test-proj",
		Region:       "us-west1",
		JobName:      "worker-job",
		ResultBucket: "test-bucket",
		BaseURL:      srv.URL,
	})
	cli.SetTokenSource(staticTokenSource{})

	// Valid video_keyframes dispatch succeeds.
	validPayload := `{"video_url":"https://media.recall.ai/recordings/demo.mp4","output_gcs_prefix":"gs://test-bucket/media/keyframes/bot_1","max_keyframes":12,"scene_threshold":0.25}`
	exec, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:       "kf_task_1",
		Kind:         "video_keyframes",
		PayloadJSON:  validPayload,
		ResultGCSURI: "gs://test-bucket/results/kf_task_1.json",
	})
	if err != nil {
		t.Fatalf("DispatchJob valid video_keyframes: %v", err)
	}
	if exec.Kind != "video_keyframes" || gotKind != "video_keyframes" {
		t.Fatalf("expected kind=video_keyframes, got exec=%q env=%q", exec.Kind, gotKind)
	}
	if gotPayload != validPayload {
		t.Fatalf("unexpected payload: %s", gotPayload)
	}

	// Fail-closed rejection of non-HTTPS, localhost, and private/loopback IPs.
	badPayloads := []string{
		`{"video_url":"http://media.recall.ai/demo.mp4","output_gcs_prefix":"gs://test-bucket/k"}`,
		`{"video_url":"https://localhost/demo.mp4","output_gcs_prefix":"gs://test-bucket/k"}`,
		`{"video_url":"https://127.0.0.1/demo.mp4","output_gcs_prefix":"gs://test-bucket/k"}`,
		`{"video_url":"https://169.254.169.254/latest/meta-data","output_gcs_prefix":"gs://test-bucket/k"}`,
		`{"video_url":"https://10.0.0.5/demo.mp4","output_gcs_prefix":"gs://test-bucket/k"}`,
		`{"video_url":"https://media.recall.ai/demo.mp4","output_gcs_prefix":"https://not-gcs"}`,
	}
	for _, p := range badPayloads {
		_, err := cli.DispatchJob(context.Background(), JobRequest{
			TaskID:      "kf_bad",
			Kind:        "video_keyframes",
			PayloadJSON: p,
		})
		if !errors.Is(err, ErrInvalidTask) {
			t.Fatalf("expected ErrInvalidTask for payload %s, got %v", p, err)
		}
	}
}
