package vertex

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wjkoh/ghostteam/internal/gcpauth"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

func TestAgentRunnerMultiTurnToolCallingPreservesThoughtSignature(t *testing.T) {
	t.Parallel()
	var turn atomic.Int32
	var sawThoughtSig atomic.Bool
	var sawFnResponse atomic.Bool

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := turn.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		rawBytes, _ := json.Marshal(body)
		if n == 2 {
			if strings.Contains(string(rawBytes), `"sig_abc_123"`) {
				sawThoughtSig.Store(true)
			}
			if strings.Contains(string(rawBytes), `"functionResponse"`) && strings.Contains(string(rawBytes), `Direct wire confirmed`) {
				sawFnResponse.Store(true)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Need to search chapter 4"},{"thoughtSignature":"sig_abc_123","functionCall":{"name":"read_chapter","args":{"slug":"04-rails"}}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"<b>Direct Wire Confirmed</b>\n• Per Chapter 4, direct wires are verified."}]}}]}`))
	}))
	defer apiSrv.Close()

	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok_adc","expires_in":3600}`))
	}))
	defer metaSrv.Close()

	cli := NewClient(Config{
		VertexProject:  "acme-ai-project",
		VertexLocation: "global",
		BaseURL:        apiSrv.URL,
	})
	cli.SetHTTPClient(apiSrv.Client())
	cli.SetTokenSource(gcpauth.NewMetadataTokenProviderWithURL(metaSrv.URL, metaSrv.Client()))

	runner := NewAgentRunner(cli)
	res, err := runner.RunAgentLoop(context.Background(), orchestrator.AgentLoopRequest{
		SystemPrompt:  "Use tools to verify.",
		UserPrompt:    "Check chapter 4 wire rules.",
		ThinkingLevel: "HIGH",
		MaxTurns:      5,
		Tools: []orchestrator.AgentToolSpec{
			{
				Name:        "read_chapter",
				Description: "Read a Master Book chapter",
				Parameters: map[string]any{
					"type":       "OBJECT",
					"properties": map[string]any{"slug": map[string]any{"type": "STRING"}},
					"required":   []string{"slug"},
				},
			},
		},
		Execute: func(_ context.Context, name string, args map[string]any) (map[string]any, error) {
			if name == "read_chapter" && args["slug"] == "04-rails" {
				return map[string]any{"content": "Direct wire confirmed."}, nil
			}
			return map[string]any{"error": "unexpected tool"}, nil
		},
	})
	if err != nil {
		t.Fatalf("RunAgentLoop: %v", err)
	}
	if res.TurnsUsed != 2 || len(res.ToolCalls) != 1 || res.ToolCalls[0] != "read_chapter" {
		t.Fatalf("unexpected agent loop result: %+v", res)
	}
	if !sawThoughtSig.Load() || !sawFnResponse.Load() {
		t.Fatalf("expected thoughtSignature and functionResponse preserved on turn 2: sig=%v fnResp=%v", sawThoughtSig.Load(), sawFnResponse.Load())
	}
	if !strings.Contains(res.Text, "Direct Wire Confirmed") {
		t.Fatalf("unexpected final text: %q", res.Text)
	}
}
