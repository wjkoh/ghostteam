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

func makeToolTurn(toolName string, resp map[string]any) map[string]any {
	return map[string]any{
		"role": "user",
		"parts": []map[string]any{
			{
				"functionResponse": map[string]any{
					"name":     toolName,
					"response": resp,
				},
			},
		},
	}
}

func extractFnResp(t *testing.T, entry any) map[string]any {
	t.Helper()
	m := entry.(map[string]any)
	parts := m["parts"].([]map[string]any)
	fr := parts[0]["functionResponse"].(map[string]any)
	return fr["response"].(map[string]any)
}

func TestCompactAgentContentsTurnThreshold(t *testing.T) {
	t.Parallel()
	bigBody := strings.Repeat("chapter markdown content ", 120)
	contents := []any{
		map[string]any{
			"role":  "user",
			"parts": []map[string]any{{"text": "Initial user prompt must stay verbatim."}},
		},
	}
	for i := 1; i <= 5; i++ {
		contents = append(contents,
			json.RawMessage(`{"role":"model","parts":[{"thoughtSignature":"sig_keep","functionCall":{"name":"read_chapter","args":{"slug":"ch"}}}]}`),
			makeToolTurn("read_chapter", map[string]any{
				"slug":    "0" + string(rune('0'+i)) + "-chapter",
				"content": bigBody,
			}),
		)
	}

	// At turn 6 (not exceeding threshold) with small token count: nothing compacted.
	compactAgentContents(contents, "sys", 6)
	if r1 := extractFnResp(t, contents[2]); r1["compacted"] != nil {
		t.Fatalf("expected no compaction at turn 6, got %+v", r1)
	}

	// At turn 7 (> 6): older 3 tool turns compact; most recent 2 tool turns stay verbatim.
	compactAgentContents(contents, "sys", 7)

	// Initial user prompt preserved verbatim.
	initParts := contents[0].(map[string]any)["parts"].([]map[string]any)
	if initParts[0]["text"] != "Initial user prompt must stay verbatim." {
		t.Fatalf("initial user prompt modified: %+v", initParts[0]["text"])
	}
	// Model turns (with thoughtSignature) preserved verbatim.
	if !strings.Contains(string(contents[1].(json.RawMessage)), `"sig_keep"`) {
		t.Fatalf("model turn thoughtSignature not preserved")
	}
	// Older 3 tool turns (indices 2, 4, 6) compacted with key identifiers and bounded summary.
	for _, idx := range []int{2, 4, 6} {
		r := extractFnResp(t, contents[idx])
		if r["compacted"] != true || r["tool"] != "read_chapter" || r["status"] != "ok" {
			t.Fatalf("expected compacted metadata at idx %d, got %+v", idx, r)
		}
		if slug, _ := r["slug"].(string); !strings.HasSuffix(slug, "-chapter") {
			t.Fatalf("expected slug identifier preserved at idx %d, got %+v", idx, r)
		}
		summary, _ := r["summary"].(string)
		if summary == "" || len([]rune(summary)) > compactionMaxSummaryChars {
			t.Fatalf("expected bounded summary (<=%d runes) at idx %d, got len=%d", compactionMaxSummaryChars, idx, len([]rune(summary)))
		}
		if _, hasContent := r["content"]; hasContent {
			t.Fatalf("expected raw large content removed after compaction at idx %d", idx)
		}
	}
	// Most recent 2 tool turns (indices 8, 10) kept verbatim.
	for _, idx := range []int{8, 10} {
		r := extractFnResp(t, contents[idx])
		if r["compacted"] != nil || r["content"] != bigBody {
			t.Fatalf("expected recent tool turn at idx %d kept verbatim, got compacted=%v", idx, r["compacted"])
		}
	}
}

func TestCompactAgentContentsTokenThreshold(t *testing.T) {
	t.Parallel()
	// 3 tool turns with ~100KB each (~75,000+ estimated tokens > 60,000 threshold).
	hugeBody := strings.Repeat("x", 100000)
	contents := []any{
		map[string]any{
			"role":  "user",
			"parts": []map[string]any{{"text": "Inspect repo files."}},
		},
		json.RawMessage(`{"role":"model","parts":[{"functionCall":{"name":"read_github_repo_file","args":{"path":"a.go"}}}]}`),
		makeToolTurn("read_github_repo_file", map[string]any{"repo": "acme/repo", "path": "a.go", "content": hugeBody}),
		json.RawMessage(`{"role":"model","parts":[{"functionCall":{"name":"read_github_repo_file","args":{"path":"b.go"}}}]}`),
		makeToolTurn("read_github_repo_file", map[string]any{"repo": "acme/repo", "path": "b.go", "content": hugeBody}),
		json.RawMessage(`{"role":"model","parts":[{"functionCall":{"name":"read_github_repo_file","args":{"path":"c.go"}}}]}`),
		makeToolTurn("read_github_repo_file", map[string]any{"repo": "acme/repo", "path": "c.go", "content": hugeBody}),
	}

	// Even at turn 4 (<= 6), token threshold triggers compaction of oldest turn only.
	compactAgentContents(contents, "sys", 4)

	rOld := extractFnResp(t, contents[2])
	if rOld["compacted"] != true || rOld["repo"] != "acme/repo" || rOld["path"] != "a.go" {
		t.Fatalf("expected oldest turn compacted with repo/path preserved, got %+v", rOld)
	}
	for _, idx := range []int{4, 6} {
		rRecent := extractFnResp(t, contents[idx])
		if rRecent["compacted"] != nil || rRecent["content"] != hugeBody {
			t.Fatalf("expected recent turn at idx %d kept verbatim", idx)
		}
	}
}

type fallbackTestTokenSource struct{}

func (fallbackTestTokenSource) Token(_ context.Context) (string, error) { return "test-token", nil }

func TestAgentRunnerFallbackModelOnPrimaryFailure(t *testing.T) {
	t.Parallel()
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if strings.Contains(r.URL.Path, "gemini-4-neon") {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"overloaded"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"<b>Helium Fallback OK</b>"}]}}]}`))
	}))
	t.Cleanup(srv.Close)

	cli := NewClient(Config{
		VertexProject: "demo-proj",
		NeonModel:     "gemini-4-neon",
		HeliumModel:   "gemini-helium",
		BaseURL:       srv.URL,
	})
	cli.SetTokenSource(fallbackTestTokenSource{})
	cli.SetHTTPClient(srv.Client())

	runner := NewAgentRunner(cli)
	if runner.HeliumModel() != "gemini-helium" {
		t.Fatalf("HeliumModel() = %q, want gemini-helium", runner.HeliumModel())
	}
	res, err := runner.RunAgentLoop(context.Background(), orchestrator.AgentLoopRequest{
		Model:         "gemini-4-neon",
		FallbackModel: "gemini-helium",
		UserPrompt:    "Test fallback",
		MaxTurns:      2,
	})
	if err != nil {
		t.Fatalf("RunAgentLoop fallback failed: %v", err)
	}
	if res.Text != "<b>Helium Fallback OK</b>" {
		t.Fatalf("unexpected fallback text: %q", res.Text)
	}
	if len(paths) != 2 || !strings.Contains(paths[0], "gemini-4-neon") || !strings.Contains(paths[1], "gemini-helium") {
		t.Fatalf("expected primary neon then fallback helium call, got %v", paths)
	}
}
