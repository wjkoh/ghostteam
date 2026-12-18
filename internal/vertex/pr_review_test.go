package vertex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wjkoh/ghostteam/internal/gcpauth"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

func TestBlindParallelPRReviewersIndependentCallsAndSplitVote(t *testing.T) {
	t.Parallel()
	var totalCalls atomic.Int32
	var archCalls, simpCalls, prodCalls atomic.Int32

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalCalls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)

		var verdict map[string]any
		switch {
		case strings.Contains(body, "Architect and Security reviewer auditing this PR BLIND"):
			archCalls.Add(1)
			if !strings.Contains(body, `"thinkingLevel":"HIGH"`) {
				t.Errorf("expected architect_security to use HIGH thinking, body=%s", body)
			}
			verdict = map[string]any{
				"score":    0.92,
				"verdict":  "approve",
				"findings": "Nil guards and error paths are sound with zero PII.",
			}
		case strings.Contains(body, "Simplicity and ROI skeptic auditing this PR BLIND"):
			simpCalls.Add(1)
			// Dissents mildly on complexity, demonstrating real 2-of-3 split without anchoring.
			verdict = map[string]any{
				"score":           0.72,
				"verdict":         "request_changes",
				"findings":        "Helper wrapper adds 20 extra lines that could be inlined.",
				"fix_suggestions": "Inline single-use wrapper helper.",
			}
		case strings.Contains(body, "Product and Operator reviewer auditing this PR BLIND"):
			prodCalls.Add(1)
			verdict = map[string]any{
				"score":    0.90,
				"verdict":  "approve",
				"findings": "PR solves telemetry gap and all 5 description sections match the diff.",
			}
		default:
			t.Errorf("unexpected blind reviewer prompt: %s", body)
			http.Error(w, "unknown prompt", http.StatusBadRequest)
			return
		}

		vJSON, _ := json.Marshal(verdict)
		resp, _ := json.Marshal(map[string]any{
			"candidates": []map[string]any{
				{"content": map[string]any{"parts": []map[string]any{{"text": string(vJSON)}}}},
			},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(resp)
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

	comp := NewCompiler(cli)
	res, err := comp.ReviewPullRequestDiff(context.Background(), orchestrator.PRDiffReviewRequest{
		Repo:      "acme/ghostteam",
		PRNumber:  99,
		PRURL:     "https://github.com/acme/ghostteam/pull/99",
		Title:     "Add telemetry counter",
		Body:      "## 1. Why\nClose telemetry blind spot.",
		Diff:      "+o.telemetry.RecordEvent(\"cloudrun_dispatch\", true)",
		CIStatus:  "success",
		CISummary: "test: success",
	})
	if err != nil {
		t.Fatalf("ReviewPullRequestDiff: %v", err)
	}
	if totalCalls.Load() != 3 || archCalls.Load() != 1 || simpCalls.Load() != 1 || prodCalls.Load() != 1 {
		t.Fatalf("expected 3 separate blind parallel LLM calls (1 per persona), got total=%d arch=%d simp=%d prod=%d",
			totalCalls.Load(), archCalls.Load(), simpCalls.Load(), prodCalls.Load())
	}
	if res.Decision != "recommend_approve" || res.ApproveCount != 2 || res.TotalReviewers != 3 {
		t.Fatalf("expected 2-of-3 recommend_approve with mild non-security dissent, got %+v", res)
	}
	if res.QuorumLabel != "2-of-3 Approved with Dissent" || !strings.Contains(res.DissentSummary, "simplicity_roi") {
		t.Fatalf("expected explicit dissent metadata, got quorum=%q dissent=%q", res.QuorumLabel, res.DissentSummary)
	}
}

func TestFilterGeneratedDiffSections(t *testing.T) {
	t.Parallel()
	raw := "diff --git a/gen/book/v1/book.pb.go b/gen/book/v1/book.pb.go\n--- a/gen/book/v1/book.pb.go\n+++ b/gen/book/v1/book.pb.go\n+generated line 1\n+generated line 2\ndiff --git a/internal/engine/ontology.go b/internal/engine/ontology.go\n--- /dev/null\n+++ b/internal/engine/ontology.go\n+func ValidateOntology() error { return nil }\n"
	got := filterGeneratedDiffSections(raw)
	if strings.Contains(got, "+generated line 1") {
		t.Fatalf("expected generated protobuf lines omitted, got:\n%s", got)
	}
	if !strings.Contains(got, "gen/book/v1/book.pb.go (+2/-0 generated lines omitted)") {
		t.Fatalf("expected generated file summary line, got:\n%s", got)
	}
	if !strings.Contains(got, "func ValidateOntology() error") {
		t.Fatalf("expected handwritten Go code preserved, got:\n%s", got)
	}
}
