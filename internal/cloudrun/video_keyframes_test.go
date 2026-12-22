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
	t.Parallel()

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
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotEnv = make(map[string]string)
		for _, co := range body.Overrides.ContainerOverrides {
			for _, e := range co.Env {
				gotEnv[e.Name] = e.Value
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"metadata":{"name":"exec-kf-1"}}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		Project:      "demo-proj",
		Region:       "us-west1",
		JobName:      "ghostteam-worker",
		ResultBucket: "demo-media",
		BaseURL:      srv.URL,
	})
	cli.SetHTTPClient(srv.Client())
	cli.SetTokenSource(staticToken("tok_test"))

	// Reject non-HTTPS, localhost, internal, and private/loopback IP URLs fail-closed.
	badURLs := []string{
		"",
		"http://media.example.test/video.mp4",
		"https://localhost/video.mp4",
		"https://metadata.google.internal/video.mp4",
		"https://127.0.0.1/video.mp4",
		"https://10.0.0.5/video.mp4",
		"https://169.254.169.254/latest/meta-data",
	}
	for _, u := range badURLs {
		payload, _ := json.Marshal(map[string]any{
			"video_url":         u,
			"output_gcs_prefix": "gs://demo-media/media/keyframes/bot1",
		})
		if _, err := cli.DispatchJob(context.Background(), JobRequest{
			TaskID:      "kf-bad",
			Kind:        "video_keyframes",
			PayloadJSON: string(payload),
		}); !errors.Is(err, ErrInvalidTask) {
			t.Fatalf("expected ErrInvalidTask for video_url=%q, got %v", u, err)
		}
	}

	// Accept valid HTTPS URL and dispatch payload.
	goodPayload := `{"video_url":"https://media.example.test/video.mp4","output_gcs_prefix":"gs://demo-media/media/keyframes/bot1","max_keyframes":12,"scene_threshold":0.25}`
	exec, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:      "kf-bot1",
		Kind:        "video_keyframes",
		PayloadJSON: goodPayload,
	})
	if err != nil {
		t.Fatalf("DispatchJob video_keyframes failed: %v", err)
	}
	if exec.Name != "exec-kf-1" {
		t.Fatalf("unexpected execution name: %+v", exec)
	}
	if gotEnv["TASK_KIND"] != "video_keyframes" || gotEnv["TASK_PAYLOAD_JSON"] != goodPayload {
		t.Fatalf("unexpected worker env: %+v", gotEnv)
	}
}
