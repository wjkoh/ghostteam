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

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }

func TestCloudRunDispatchJobAndFailClosed(t *testing.T) {
	t.Parallel()

	unconfigured := NewClient(Config{})
	if _, err := unconfigured.DispatchJob(context.Background(), JobRequest{Kind: "ping"}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("expected ErrNotConfigured, got %v", err)
	}

	var gotPath string
	var gotEnv map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok_run" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		gotPath = r.URL.Path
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
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		gotEnv = make(map[string]string)
		for _, kv := range body.Overrides.ContainerOverrides[0].Env {
			gotEnv[kv.Name] = kv.Value
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"projects/acme/locations/us-west1/operations/op1","metadata":{"name":"projects/acme/locations/us-west1/jobs/ghostteam-worker/executions/exec-1"}}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		Project:      "acme",
		Region:       "us-west1",
		JobName:      "ghostteam-worker",
		ResultBucket: "acme-backups",
		BaseURL:      srv.URL,
	})
	cli.SetHTTPClient(srv.Client())
	cli.SetTokenSource(staticToken("tok_run"))

	if _, err := cli.DispatchJob(context.Background(), JobRequest{Kind: "shell_exec"}); !errors.Is(err, ErrInvalidTask) {
		t.Fatalf("expected ErrInvalidTask for unsupported kind, got %v", err)
	}

	exec, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:      "task_ping_1",
		Kind:        "ping",
		PayloadJSON: `{}`,
	})
	if err != nil {
		t.Fatalf("DispatchJob: %v", err)
	}
	if gotPath != "/v2/projects/acme/locations/us-west1/jobs/ghostteam-worker:run" {
		t.Fatalf("unexpected endpoint path: %q", gotPath)
	}
	if gotEnv["TASK_ID"] != "task_ping_1" || gotEnv["TASK_KIND"] != "ping" || !strings.Contains(gotEnv["RESULT_GCS_URI"], "gs://acme-backups/worker-results/task_ping_1.json") {
		t.Fatalf("unexpected container env overrides: %+v", gotEnv)
	}
	if !strings.HasSuffix(exec.Name, "/executions/exec-1") {
		t.Fatalf("unexpected execution name: %+v", exec)
	}
	if cli.ResultBucket() != "acme-backups" {
		t.Fatalf("expected ResultBucket=acme-backups, got %q", cli.ResultBucket())
	}
}

func TestCloudRunConfigFromEnvAndGCSResultPolling(t *testing.T) {
	t.Setenv("VERTEX_PROJECT", "acme-proj")
	t.Setenv("CLOUDRUN_REGION", "us-west1")
	t.Setenv("CLOUDRUN_JOB_NAME", "ghostteam-worker")
	t.Setenv("MEDIA_GCS_BUCKET", "acme-media")
	cfg := ConfigFromEnv()
	if !cfg.Enabled() || cfg.Project != "acme-proj" || cfg.ResultBucket != "acme-media" {
		t.Fatalf("unexpected ConfigFromEnv: %+v", cfg)
	}

	attempts := 0
	gcsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok","slices":3}`))
	}))
	defer gcsSrv.Close()

	cli := NewClient(Config{
		Project:      "acme-proj",
		JobName:      "ghostteam-worker",
		ResultBucket: "acme-media",
		GCSBaseURL:   gcsSrv.URL,
	})
	cli.SetHTTPClient(gcsSrv.Client())
	cli.SetTokenSource(staticToken("tok_gcs"))

	raw, err := cli.WaitForResult(context.Background(), "gs://acme-media/worker-results/t1.json", 5*1e6, 2e9)
	if err != nil || !strings.Contains(string(raw), `"slices":3`) {
		t.Fatalf("WaitForResult failed: raw=%q err=%v", string(raw), err)
	}
	if attempts < 2 {
		t.Fatalf("expected poll retry after 404, got %d attempts", attempts)
	}
	if _, err := cli.ReadGCSResult(context.Background(), "https://not-gs"); err == nil {
		t.Fatal("expected error for non-gs:// URI")
	}
}

func TestCloudRunUploadGCSObject(t *testing.T) {
	t.Parallel()
	var gotAuth, gotCT, gotPath string
	var gotBody []byte
	failNext := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNext {
			http.Error(w, "storage unavailable", http.StatusInternalServerError)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		gotPath = r.URL.RequestURI()
		buf := make([]byte, 1024)
		n, _ := r.Body.Read(buf)
		gotBody = buf[:n]
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"backups/acme/ghostteam.db.gz"}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		Project:      "acme-proj",
		JobName:      "ghostteam-worker",
		ResultBucket: "acme-backups",
		GCSBaseURL:   srv.URL,
	})
	cli.SetHTTPClient(srv.Client())
	cli.SetTokenSource(staticToken("tok_up"))

	uri, err := cli.UploadGCSObject(context.Background(), "backups/acme/ghostteam.db.gz", "application/gzip", []byte("gz-payload"))
	if err != nil {
		t.Fatalf("UploadGCSObject: %v", err)
	}
	if uri != "gs://acme-backups/backups/acme/ghostteam.db.gz" || gotAuth != "Bearer tok_up" || gotCT != "application/gzip" || string(gotBody) != "gz-payload" {
		t.Fatalf("unexpected upload details: uri=%q auth=%q ct=%q body=%q path=%q", uri, gotAuth, gotCT, string(gotBody), gotPath)
	}

	failNext = true
	if _, err := cli.UploadGCSObject(context.Background(), "backups/acme/fail.db.gz", "", []byte("x")); err == nil {
		t.Fatal("expected error on GCS 500 response")
	}

	noBucket := NewClient(Config{Project: "acme"})
	if _, err := noBucket.UploadGCSObject(context.Background(), "a.gz", "", []byte("x")); err == nil {
		t.Fatal("expected error when ResultBucket empty")
	}
}

func TestCloudRunVideoKeyframesDispatchAndURLValidation(t *testing.T) {
	badURLs := []string{
		"",
		"http://cdn.recall.ai/video.mp4",
		"https://localhost/video.mp4",
		"https://127.0.0.1/video.mp4",
		"https://10.0.0.5/video.mp4",
		"https://169.254.169.254/latest/meta-data",
		"https://worker.internal/video.mp4",
	}
	for _, u := range badURLs {
		if err := ValidateVideoURL(u); err == nil {
			t.Errorf("expected ValidateVideoURL(%q) to fail", u)
		}
	}
	if err := ValidateVideoURL("https://media.recall.ai/recordings/bot_1/video.mp4"); err != nil {
		t.Fatalf("expected valid https Recall URL to pass, got %v", err)
	}

	var gotKind, gotPayload string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		overrides, _ := body["overrides"].(map[string]any)
		co, _ := overrides["containerOverrides"].([]any)
		if len(co) > 0 {
			m, _ := co[0].(map[string]any)
			envs, _ := m["env"].([]any)
			for _, e := range envs {
				em, _ := e.(map[string]any)
				switch em["name"] {
				case "TASK_KIND":
					gotKind, _ = em["value"].(string)
				case "TASK_PAYLOAD_JSON":
					gotPayload, _ = em["value"].(string)
				}
			}
		}
		_, _ = w.Write([]byte(`{"name":"projects/p/locations/us-west1/jobs/j/executions/exec_kf_1"}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		Project:      "demo-proj",
		Region:       "us-west1",
		JobName:      "ghostteam-worker",
		ResultBucket: "demo-bucket",
		BaseURL:      srv.URL,
	})
	cli.SetHTTPClient(srv.Client())
	cli.SetTokenSource(staticToken("tok_kf"))

	if _, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:      "kf_bad",
		Kind:        "video_keyframes",
		PayloadJSON: `{"video_url":"http://insecure.example/video.mp4","output_gcs_prefix":"gs://demo-bucket/media/keyframes/bot_1"}`,
	}); !errors.Is(err, ErrInvalidTask) {
		t.Fatalf("expected ErrInvalidTask for non-HTTPS video_url, got %v", err)
	}

	exec, err := cli.DispatchJob(context.Background(), JobRequest{
		TaskID:       "kf_ok_1",
		Kind:         "video_keyframes",
		PayloadJSON:  `{"video_url":"https://media.recall.ai/rec/video.mp4","output_gcs_prefix":"gs://demo-bucket/media/keyframes/bot_1","max_keyframes":12,"scene_threshold":0.25}`,
		ResultGCSURI: "gs://demo-bucket/results/kf_ok_1.json",
	})
	if err != nil {
		t.Fatalf("DispatchJob video_keyframes failed: %v", err)
	}
	if exec.Name == "" || gotKind != "video_keyframes" {
		t.Fatalf("unexpected dispatch result: exec=%+v kind=%q", exec, gotKind)
	}
	if !strings.Contains(gotPayload, "https://media.recall.ai/rec/video.mp4") || !strings.Contains(gotPayload, "gs://demo-bucket/media/keyframes/bot_1") {
		t.Fatalf("unexpected video_keyframes payload: %s", gotPayload)
	}
}
