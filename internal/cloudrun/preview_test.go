package cloudrun

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type staticTokenSource struct{ tok string }

func (s staticTokenSource) Token(context.Context) (string, error) { return s.tok, nil }

func TestDeployAndRemovePRPreview(t *testing.T) {
	t.Parallel()

	var (
		buildSubmitted bool
		serviceCreated bool
		iamSet         bool
		cleanupPatched bool
		currentTraffic []map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/projects/acme-proj/locations/us-west1/builds":
			buildSubmitted = true
			_, _ = w.Write([]byte(`{"metadata":{"build":{"id":"bld-123"}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects/acme-proj/locations/us-west1/builds/bld-123":
			_, _ = w.Write([]byte(`{"status":"SUCCESS","logUrl":"https://console.cloud.google.com/cloud-build/builds/bld-123"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v2/projects/acme-proj/locations/us-west1/services/book-pr-preview":
			if !serviceCreated {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uri":     "https://book-pr-preview-abc-uw.a.run.app",
				"traffic": currentTraffic,
				"trafficStatuses": []map[string]any{
					{"tag": "pr-2", "uri": "https://pr-2---book-pr-preview-abc-uw.a.run.app"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v2/projects/acme-proj/locations/us-west1/services":
			serviceCreated = true
			var body struct {
				Traffic []map[string]any `json:"traffic"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			currentTraffic = body.Traffic
			_, _ = w.Write([]byte(`{"name":"projects/acme-proj/locations/us-west1/operations/op-1","done":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v2/projects/acme-proj/locations/us-west1/services/book-pr-preview:setIamPolicy":
			iamSet = true
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/v2/projects/acme-proj/locations/us-west1/services/book-pr-preview":
			var body struct {
				Traffic []map[string]any `json:"traffic"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			currentTraffic = body.Traffic
			if r.URL.Query().Get("updateMask") == "traffic" {
				cleanupPatched = true
			}
			_, _ = w.Write([]byte(`{"name":"projects/acme-proj/locations/us-west1/operations/op-2","done":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		Project: "acme-proj",
		Region:  "us-west1",
		JobName: "worker",
		BaseURL: srv.URL,
	})
	cli.SetHTTPClient(srv.Client())
	cli.SetTokenSource(staticTokenSource{tok: "test-token"})

	res, err := cli.DeployPRPreview(context.Background(), PRPreviewRequest{
		Repo:            "acme/book",
		PRNumber:        2,
		Branch:          "agent/dev-123",
		HeadSHA:         "abcdef1234567890",
		CloudRunService: "book-pr-preview",
		ArtifactRepo:    "us-west1-docker.pkg.dev/acme-proj/repo",
		Public:          true,
		ContainerPort:   8090,
		ContainerArgs:   []string{"demo", "--addr=0.0.0.0:8090"},
	})
	if err != nil {
		t.Fatalf("DeployPRPreview: %v", err)
	}
	if !buildSubmitted || !serviceCreated || !iamSet {
		t.Fatalf("expected build, service create, and public IAM set: build=%v svc=%v iam=%v", buildSubmitted, serviceCreated, iamSet)
	}
	if res.Tag != "pr-2" || res.URL != "https://pr-2---book-pr-preview-abc-uw.a.run.app" || !strings.HasSuffix(res.RevisionName, "pr-2-abcdef1") {
		t.Fatalf("unexpected preview result: %+v", res)
	}

	if err := cli.RemovePRPreviewTag(context.Background(), PRPreviewCleanupRequest{
		PRNumber:        2,
		CloudRunService: "book-pr-preview",
	}); err != nil {
		t.Fatalf("RemovePRPreviewTag: %v", err)
	}
	if !cleanupPatched {
		t.Fatalf("expected cleanup traffic patch to remove pr-2 tag")
	}
	for _, tr := range currentTraffic {
		if tr["tag"] == "pr-2" {
			t.Fatalf("expected pr-2 tag removed from traffic, got %+v", currentTraffic)
		}
	}
}
