package vertex

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type staticTokenSource string

func (s staticTokenSource) Token(_ context.Context) (string, error) {
	return string(s), nil
}

func TestSupportsThinkingLevel(t *testing.T) {
	t.Parallel()
	wantTrue := []string{
		"gemini-helium",
		"gemini-4-neon",
		"gemini-4-carbon",
		"gemini-4-hydrogen",
		"gemini-4-argon",
		"gemini-3.5-flash",
	}
	for _, m := range wantTrue {
		if !supportsThinkingLevel(m) {
			t.Fatalf("expected supportsThinkingLevel(%q) = true", m)
		}
	}
	wantFalse := []string{
		"",
		"gemini-decision-2",
		"gemini-3.1-flash-image",
		"gemini-3.8-flash-tts",
		"gemini-3.5-transcribe",
		"gemini-4-live-translate",
		"text-embedding-005",
	}
	for _, m := range wantFalse {
		if supportsThinkingLevel(m) {
			t.Fatalf("expected supportsThinkingLevel(%q) = false", m)
		}
	}
}

func TestListPublisherModelsAndSmokeTestVertex(t *testing.T) {
	var seenThinking string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-iam-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta1/publishers/google/models":
			if r.URL.Query().Get("pageToken") == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"publisherModels": []map[string]any{
						{"name": "publishers/google/models/gemini-4-neon", "launchStage": "GA"},
					},
					"nextPageToken": "page-2",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"publisherModels": []map[string]any{
					{"name": "publishers/google/models/gemini-helium", "launchStage": "GA"},
				},
			})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/models/gemini-helium:generateContent"):
			var req struct {
				GenerationConfig struct {
					ThinkingConfig struct {
						ThinkingLevel string `json:"thinkingLevel"`
					} `json:"thinkingConfig"`
				} `json:"generationConfig"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			seenThinking = req.GenerationConfig.ThinkingConfig.ThinkingLevel
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{"content": map[string]any{"parts": []map[string]any{{"text": "OK"}}}},
				},
				"usageMetadata": map[string]any{
					"promptTokenCount":     12,
					"candidatesTokenCount": 2,
					"thoughtsTokenCount":   8,
				},
			})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/models/gemini-4-helium:generateContent"):
			http.Error(w, "not found", http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		VertexProject:  "acme-proj",
		VertexLocation: "global",
		NeonModel:      "gemini-4-neon",
		BaseURL:        srv.URL,
	})
	cli.SetTokenSource(staticTokenSource("test-iam-token"))

	models, err := cli.ListPublisherModels(context.Background())
	if err != nil {
		t.Fatalf("ListPublisherModels: %v", err)
	}
	if len(models) != 2 || models[0].ID != "gemini-4-neon" || models[1].ID != "gemini-helium" || models[1].LaunchStage != "GA" {
		t.Fatalf("unexpected catalog models: %+v", models)
	}

	okProbe := cli.SmokeTestModel(context.Background(), "gemini-helium")
	if !okProbe.OK || !okProbe.ThinkingOK || seenThinking != "HIGH" {
		t.Fatalf("expected gemini-helium smoke test with thinkingLevel=HIGH to pass, got %+v thinking=%q", okProbe, seenThinking)
	}

	failProbe := cli.SmokeTestModel(context.Background(), "gemini-4-helium")
	if failProbe.OK || !strings.Contains(failProbe.Error, "404") {
		t.Fatalf("expected 404 smoke test failure for gemini-4-helium, got %+v", failProbe)
	}
}

func TestListPublisherModelsBlocksCrossHostRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com/v1beta1/publishers/google/models", http.StatusFound)
	}))
	defer srv.Close()

	cli := NewClient(Config{
		VertexProject: "acme-proj",
		BaseURL:       srv.URL,
	})
	cli.SetTokenSource(staticTokenSource("tok"))
	_, err := cli.ListPublisherModels(context.Background())
	if err == nil || !strings.Contains(err.Error(), "cross-host redirect blocked") {
		t.Fatalf("expected cross-host redirect to be blocked fail-closed, got %v", err)
	}
}
