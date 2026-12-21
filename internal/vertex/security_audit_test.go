package vertex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

func TestSecurityAuditVertexGateZeroWorthStyleAndFallbackThinking(t *testing.T) {
	// 1. ScoreInterestRelevance must return 0.0 when worth_interrupting is 0.0.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/decisions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{"high_relevance":{"type":"noul","noul":0.92},"worth_interrupting":{"type":"noul","noul":0.0}}}`))
			return
		}
		if strings.Contains(r.URL.Path, "gemini-4-neon") {
			http.Error(w, "primary overloaded", http.StatusServiceUnavailable)
			return
		}
		// Fallback non-thinking model must NOT receive thinkingConfig.
		if strings.Contains(string(body), "thinkingConfig") {
			http.Error(w, "thinkingConfig unsupported on fallback model", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"candidates": []map[string]any{
				{"content": map[string]any{"role": "model", "parts": []map[string]any{{"text": "Fallback ok"}}}},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIKey:        "test-key",
		BaseURL:       srv.URL,
		DecisionModel: "gemini-decision-2",
		NeonModel:     "gemini-4-neon",
	})
	cli.SetHTTPClient(srv.Client())

	gate := NewDecisionGate(cli)
	score, err := gate.ScoreInterestRelevance(context.Background(), "Bob", "Engineer", []string{"Go"}, "Minor note")
	if err != nil {
		t.Fatalf("ScoreInterestRelevance: %v", err)
	}
	if score != 0.0 {
		t.Fatalf("expected 0.0 when worth_interrupting=0.0, got %v", score)
	}

	// 2. AgentRunner strips thinkingConfig when falling back to a model that does not support thinkingLevel.
	runner := NewAgentRunner(cli)
	res, err := runner.RunAgentLoop(context.Background(), orchestrator.AgentLoopRequest{
		Operation:     "test_fallback",
		Model:         "gemini-4-neon",
		FallbackModel: "gemini-2.0-flash",
		ThinkingLevel: "HIGH",
		UserPrompt:    "hello",
		MaxTurns:      2,
	})
	if err != nil {
		t.Fatalf("RunAgentLoop fallback failed: %v", err)
	}
	if res.Text != "Fallback ok" {
		t.Fatalf("unexpected fallback reply: %q", res.Text)
	}

	// 3. SanitizeTelegramStyle cleans prose inside '< ... >' math comparisons instead of treating them as HTML tags.
	got := SanitizeTelegramStyle("Fee < 5% (net) — low > 1% and <b>kept</b>")
	if strings.Contains(got, "—") || strings.Contains(got, "(net)") {
		t.Fatalf("SanitizeTelegramStyle skipped prose inside < ... > comparison: %q", got)
	}
	if !strings.Contains(got, "<b>kept</b>") {
		t.Fatalf("SanitizeTelegramStyle mangled valid <b> tag: %q", got)
	}
}
