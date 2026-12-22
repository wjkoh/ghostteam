package cloudrun

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidateVideoURLAndVideoKeyframesDispatch(t *testing.T) {
	badURLs := []string{
		"",
		"http://media.example.test/video.mp4",
		"https://localhost/video.mp4",
		"https://127.0.0.1/video.mp4",
		"https://10.0.0.5/video.mp4",
		"https://169.254.169.254/latest/meta-data",
		"https://metadata.google.internal/computeMetadata/v1/",
	}
	for _, u := range badURLs {
		if err := ValidateVideoURL(u); err == nil {
			t.Errorf("expected ValidateVideoURL(%q) to fail, got nil", u)
		}
	}
	if err := ValidateVideoURL("https://recall-media.example.test/recordings/bot-1.mp4"); err != nil {
		t.Fatalf("expected valid https video URL to pass, got %v", err)
	}

	var dispatchedPayload string
	var dispatchedKind string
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
			t.Fatalf("decode dispatch body: %v", err)
		}
		for _, env := range body.Overrides.ContainerOverrides[0].Env {
			switch env.Name {
			case "TASK_KIND":
				dispatchedKind = env.Value
			case "TASK_PAYLOAD_JSON":
				dispatchedPayload = env.Value
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"metadata":{"name":"projects/p/locations/us-west1/jobs/j/executions/exec-1"}}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		Project:      "demo-proj",
		Region:       "us-west1",
		JobName:      "ghostteam-worker",
		ResultBucket: "demo-bucket",
		BaseURL:      srv.URL,
	})
	cli.tokens = kfStaticTokenSource("test-token")

	// Reject non-HTTPS video_url fail-closed.
	if _, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:      "kf-bad",
		Kind:        "video_keyframes",
		PayloadJSON: `{"video_url":"http://127.0.0.1/v.mp4","output_gcs_prefix":"gs://demo-bucket/media/keyframes/bot-1"}`,
	}); err == nil {
		t.Fatalf("expected non-HTTPS loopback video_url to be rejected")
	}

	// Valid video_keyframes dispatch succeeds.
	payload := `{"video_url":"https://recall-media.example.test/v.mp4","output_gcs_prefix":"gs://demo-bucket/media/keyframes/bot-1","max_keyframes":12,"scene_threshold":0.25}`
	exec, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:      "kf-1",
		Kind:        "video_keyframes",
		PayloadJSON: payload,
	})
	if err != nil {
		t.Fatalf("DispatchJob video_keyframes: %v", err)
	}
	if exec.Name == "" || dispatchedKind != "video_keyframes" || dispatchedPayload != payload {
		t.Fatalf("unexpected dispatch result: exec=%+v kind=%q payload=%q", exec, dispatchedKind, dispatchedPayload)
	}
}

type kfStaticTokenSource string

func (s kfStaticTokenSource) Token(_ context.Context) (string, error) {
	return string(s), nil
}
