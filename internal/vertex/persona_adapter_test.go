package vertex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/persona"
)

type recordingUsage struct {
	mu  sync.Mutex
	ops []string
}

func (r *recordingUsage) RecordLLMUsage(_ context.Context, _ time.Time, op, _ string, _, _, _ int, _ bool) error {
	r.mu.Lock()
	r.ops = append(r.ops, op)
	r.mu.Unlock()
	return nil
}

func (r *recordingUsage) hasOp(want string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, op := range r.ops {
		if op == want {
			return true
		}
	}
	return false
}

func TestClientOperationContextAttribution(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})
	cli.SetHTTPClient(srv.Client())
	rec := &recordingUsage{}
	cli.SetUsageRecorder(rec)

	if _, err := cli.GenerateWithThinking(context.Background(), cli.cfg.NeonModel, "LOW", "sys", "hello", "", nil, false); err != nil {
		t.Fatalf("untagged GenerateWithThinking: %v", err)
	}
	if _, err := cli.GenerateWithThinking(WithOperation(context.Background(), "persona:book:fact_confidentiality"), cli.cfg.NeonModel, "HIGH", "sys", "hello", "", nil, false); err != nil {
		t.Fatalf("tagged GenerateWithThinking: %v", err)
	}
	if !rec.hasOp("generate") || !rec.hasOp("persona:book:fact_confidentiality") {
		t.Fatalf("expected both default generate and explicit persona op recorded, got %+v", rec.ops)
	}
}

func TestEvaluateProposalBlindFourCallsAndUsageOps(t *testing.T) {
	t.Parallel()
	var total atomic.Int32
	var archHigh atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		total.Add(1)
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		var respObj map[string]any
		switch {
		case strings.Contains(body, "Product Value reviewer evaluating a proposed autonomous PR BLIND"):
			respObj = map[string]any{"score": 0.90, "verdict": "approve", "critique": "Real telemetry fix."}
		case strings.Contains(body, "Architect and Security reviewer evaluating a proposed autonomous PR BLIND"):
			if strings.Contains(body, `"thinkingLevel":"HIGH"`) {
				archHigh.Store(true)
			}
			respObj = map[string]any{"score": 0.92, "verdict": "approve", "critique": "Fail-closed and race-safe."}
		case strings.Contains(body, "Simplicity and ROI skeptic evaluating a proposed autonomous PR BLIND"):
			respObj = map[string]any{"score": 0.88, "verdict": "approve", "critique": "Minimal diff."}
		case strings.Contains(body, "Strategic Alignment reviewer evaluating a proposed autonomous PR BLIND"):
			respObj = map[string]any{
				"score":                0.85,
				"verdict":              "approve",
				"needs_human_decision": true,
				"decision_question":    "승인 전 자동 병합 정책을 유지할까요?",
				"decision_options":     []string{"수동 병합 유지", "자동 병합 허용", "보류"},
				"critique":             "Human policy choice needed.",
			}
		default:
			http.Error(w, "unexpected prompt", http.StatusBadRequest)
			return
		}
		vBytes, _ := json.Marshal(respObj)
		outer, _ := json.Marshal(map[string]any{
			"candidates": []map[string]any{
				{"content": map[string]any{"parts": []map[string]any{{"text": string(vBytes)}}}},
			},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(outer)
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})
	cli.SetHTTPClient(srv.Client())
	rec := &recordingUsage{}
	cli.SetUsageRecorder(rec)

	comp := NewCompiler(cli)
	eval, err := comp.EvaluateProposal(context.Background(), orchestrator.ImprovementProposal{
		Repo:            "acme/ghostteam",
		Title:           "Add spend telemetry",
		ProblemEvidence: "Missing per-persona spend",
		ProposedChange:  "Tag Vertex ops",
		TriggerSource:   "Telemetry",
		Risk:            "low",
	}, "TOC")
	if err != nil {
		t.Fatalf("EvaluateProposal: %v", err)
	}
	if total.Load() != 4 || !archHigh.Load() {
		t.Fatalf("expected 4 blind parallel calls with HIGH thinking on architect_security, total=%d archHigh=%v", total.Load(), archHigh.Load())
	}
	if !eval.NeedsHumanDecision || len(eval.DecisionOptions) != 3 || len(eval.Reviews) != 4 {
		t.Fatalf("expected escalated human decision preserved across blind calls: %+v", eval)
	}
	for _, wantOp := range []string{
		"persona:proposal:product_value",
		"persona:proposal:architect_security",
		"persona:proposal:simplicity_roi",
		"persona:proposal:strategic_alignment",
	} {
		if !rec.hasOp(wantOp) {
			t.Fatalf("missing recorded usage op %q in %+v", wantOp, rec.ops)
		}
	}
}

func TestAuditBookDraftTailoredEvidenceSlices(t *testing.T) {
	t.Parallel()
	var factCalls, styleCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		var respObj map[string]any
		switch {
		case strings.Contains(body, "Fact and Confidentiality Auditor auditing a Master Book draft BLIND"):
			factCalls.Add(1)
			if !strings.Contains(body, "RAW_SOURCE_SECRET_TOKEN_MARKER") {
				t.Errorf("fact_confidentiality missing raw source evidence")
			}
			if strings.Contains(body, "STYLE_GUIDE_UNIQUE_MARKER") {
				t.Errorf("fact_confidentiality should not receive STYLE_GUIDE bloat")
			}
			if !strings.Contains(body, `"thinkingLevel":"HIGH"`) {
				t.Errorf("fact_confidentiality must use HIGH thinking")
			}
			respObj = map[string]any{"score": 0.93, "verdict": "approve", "findings": "Every figure matches raw transcript."}
		case strings.Contains(body, "Editor and Continuity Critic auditing a Master Book draft BLIND"):
			styleCalls.Add(1)
			if !strings.Contains(body, "STYLE_GUIDE_UNIQUE_MARKER") {
				t.Errorf("editor_continuity missing STYLE_GUIDE evidence")
			}
			if strings.Contains(body, "RAW_SOURCE_SECRET_TOKEN_MARKER") {
				t.Errorf("editor_continuity should not receive raw transcript noise")
			}
			respObj = map[string]any{"score": 0.89, "verdict": "approve", "findings": "Clean tables and cross-links."}
		default:
			http.Error(w, "unexpected prompt", http.StatusBadRequest)
			return
		}
		vBytes, _ := json.Marshal(respObj)
		outer, _ := json.Marshal(map[string]any{
			"candidates": []map[string]any{
				{"content": map[string]any{"parts": []map[string]any{{"text": string(vBytes)}}}},
			},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(outer)
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})
	cli.SetHTTPClient(srv.Client())
	rec := &recordingUsage{}
	cli.SetUsageRecorder(rec)

	comp := NewCompiler(cli)
	outcome, err := comp.AuditBookDraft(context.Background(), orchestrator.BookAuditRequest{
		Mode:          "new_chapter",
		Slug:          "briefing-2026-12-17-acme",
		Title:         "Briefing: Dec 17 Acme Sync",
		Risk:          "high",
		DraftMarkdown: "# Briefing: Dec 17 Acme Sync\n\nTarget allocation is 33 percent.",
		RawContent:    "RAW_SOURCE_SECRET_TOKEN_MARKER: Alice noted 33 percent allocation.",
		StyleGuide:    "STYLE_GUIDE_UNIQUE_MARKER: Use active voice.",
		BookTOC:       "- 01-overview",
	})
	if err != nil {
		t.Fatalf("AuditBookDraft: %v", err)
	}
	if factCalls.Load() != 1 || styleCalls.Load() != 1 || outcome.Decision != persona.DecisionApprove {
		t.Fatalf("expected 2 isolated editorial calls approving, fact=%d style=%d outcome=%+v", factCalls.Load(), styleCalls.Load(), outcome)
	}
	if !rec.hasOp("persona:book:fact_confidentiality") || !rec.hasOp("persona:book:editor_continuity") {
		t.Fatalf("expected per-persona book usage ops recorded, got %+v", rec.ops)
	}
}
