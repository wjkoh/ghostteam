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
		for _, env := range body.Overrides.ContainerOverrides[0].Env {
			switch env.Name {
			case "TASK_KIND":
				gotKind = env.Value
			case "TASK_PAYLOAD_JSON":
				gotPayload = env.Value
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"metadata":{"name":"projects/acme/locations/us-west1/jobs/worker/executions/exec-kf-1"}}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		Project:      "acme-proj",
		Region:       "us-west1",
		JobName:      "ghostteam-worker",
		ResultBucket: "acme-media",
		BaseURL:      srv.URL,
	})
	cli.SetHTTPClient(srv.Client())
	cli.SetTokenSource(staticToken("tok_kf"))

	// Reject non-HTTPS, localhost, private/loopback IPs, and non-gs:// output prefixes fail-closed.
	badPayloads := []string{
		`{"video_url":"http://media.recall.ai/a.mp4","output_gcs_prefix":"gs://acme-media/media/keyframes/bot1"}`,
		`{"video_url":"https://localhost/a.mp4","output_gcs_prefix":"gs://acme-media/media/keyframes/bot1"}`,
		`{"video_url":"https://127.0.0.1/a.mp4","output_gcs_prefix":"gs://acme-media/media/keyframes/bot1"}`,
		`{"video_url":"https://10.0.0.5/a.mp4","output_gcs_prefix":"gs://acme-media/media/keyframes/bot1"}`,
		`{"video_url":"https://169.254.169.254/latest","output_gcs_prefix":"gs://acme-media/media/keyframes/bot1"}`,
		`{"video_url":"https://media.recall.ai/a.mp4","output_gcs_prefix":"/tmp/local"}`,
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

	validPayload := `{"video_url":"https://media.recall.ai/recordings/bot1.mp4","output_gcs_prefix":"gs://acme-media/media/keyframes/bot1","max_keyframes":12,"scene_threshold":0.25}`
	exec, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:      "kf_ok",
		Kind:        "video_keyframes",
		PayloadJSON: validPayload,
	})
	if err != nil {
		t.Fatalf("DispatchJob valid video_keyframes: %v", err)
	}
	if exec.Name == "" || gotKind != "video_keyframes" || gotPayload != validPayload {
		t.Fatalf("unexpected dispatch result: exec=%+v kind=%q payload=%q", exec, gotKind, gotPayload)
	}
}
