package persona

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeCaller struct {
	mu      sync.Mutex
	calls   []InvokeRequest
	handler func(ctx context.Context, req InvokeRequest, attempt int) (string, error)
	counts  map[string]int
}

func (f *fakeCaller) InvokePersona(ctx context.Context, req InvokeRequest) (string, error) {
	f.mu.Lock()
	if f.counts == nil {
		f.counts = make(map[string]int)
	}
	f.counts[req.Operation]++
	attempt := f.counts[req.Operation]
	f.calls = append(f.calls, req)
	h := f.handler
	f.mu.Unlock()
	return h(ctx, req, attempt)
}

func TestRunnerBlindParallelIsolation(t *testing.T) {
	t.Parallel()

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	readyCh := make(chan struct{})
	var arrived atomic.Int32

	caller := &fakeCaller{
		handler: func(ctx context.Context, req InvokeRequest, _ int) (string, error) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			if arrived.Add(1) == 2 {
				close(readyCh)
			}
			select {
			case <-readyCh:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			switch req.Operation {
			case "persona:book:fact_confidentiality":
				if !strings.Contains(req.UserPrompt, "RAW_TRANSCRIPT_ONLY") || strings.Contains(req.UserPrompt, "STYLE_GUIDE_ONLY") {
					t.Errorf("fact_confidentiality saw wrong evidence slice: %s", req.UserPrompt)
				}
				return `{"score":0.91,"verdict":"approve","findings":"All numbers match raw transcript."}`, nil
			case "persona:book:editor_continuity":
				if !strings.Contains(req.UserPrompt, "STYLE_GUIDE_ONLY") || strings.Contains(req.UserPrompt, "RAW_TRANSCRIPT_ONLY") {
					t.Errorf("editor_continuity saw wrong evidence slice: %s", req.UserPrompt)
				}
				return "```json\n{\"score\":0.89,\"verdict\":\"approve\",\"findings\":\"Follows STYLE_GUIDE.\"}\n```", nil
			default:
				t.Errorf("unexpected op: %s", req.Operation)
				return "", errors.New("unexpected op")
			}
		},
	}

	runner := NewRunner(caller)
	runner.RetryBackoff = time.Millisecond
	specs := []Spec{
		{
			ID:            "fact_confidentiality",
			DisplayName:   "Fact and Confidentiality",
			Operation:     "persona:book:fact_confidentiality",
			ThinkingLevel: "HIGH",
			SystemPrompt:  "Audit facts strictly.",
			Blocking:      true,
			HardVetoCap:   true,
			BuildEvidence: func(string) string { return "RAW_TRANSCRIPT_ONLY" },
		},
		{
			ID:            "editor_continuity",
			DisplayName:   "Editor and Continuity",
			Operation:     "persona:book:editor_continuity",
			ThinkingLevel: "MEDIUM",
			SystemPrompt:  "Audit style strictly.",
			Blocking:      true,
			BuildEvidence: func(string) string { return "STYLE_GUIDE_ONLY" },
		},
	}

	out, err := runner.Evaluate(context.Background(), specs, "SHARED_UNUSED", QuorumPolicy{MinPassScore: 0.80, MaxFixRounds: 1})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected true concurrent execution (>=2 in flight), got %d", maxInFlight.Load())
	}
	if out.Decision != DecisionApprove || out.ApproveCount != 2 || out.QuorumLabel != "2-of-2 Unanimous Approve" {
		t.Fatalf("unexpected outcome: %+v", out)
	}
}

func TestRunnerTransientRetryThenSuccessAndFailClosedOnPersistentError(t *testing.T) {
	t.Parallel()

	// 1. Transient error on attempt 1 succeeds on attempt 2.
	retryCaller := &fakeCaller{
		handler: func(_ context.Context, req InvokeRequest, attempt int) (string, error) {
			if req.Operation == "persona:a" && attempt == 1 {
				return "", errors.New("vertex 503 unavailable")
			}
			return `{"score":0.90,"verdict":"approve","findings":"Clean."}`, nil
		},
	}
	r := NewRunner(retryCaller)
	r.RetryBackoff = time.Millisecond
	specs := []Spec{
		{ID: "a", Operation: "persona:a", Blocking: true},
		{ID: "b", Operation: "persona:b", Blocking: true},
	}
	out, err := r.Evaluate(context.Background(), specs, "diff", QuorumPolicy{})
	if err != nil || out.Decision != DecisionApprove {
		t.Fatalf("expected transient retry to recover, err=%v out=%+v", err, out)
	}

	// 2. Persistent error on 1 of 2 personas fails closed (never approves on partial quorum).
	failCaller := &fakeCaller{
		handler: func(_ context.Context, req InvokeRequest, _ int) (string, error) {
			if req.Operation == "persona:a" {
				return "", errors.New("persistent timeout")
			}
			return `{"score":0.95,"verdict":"approve","findings":"Clean."}`, nil
		},
	}
	r2 := NewRunner(failCaller)
	r2.RetryBackoff = time.Millisecond
	if _, err := r2.Evaluate(context.Background(), specs, "diff", QuorumPolicy{}); err == nil || !strings.Contains(err.Error(), "blind persona a failed") {
		t.Fatalf("expected fail-closed error attributed to persona a, got err=%v", err)
	}
}

func TestRunnerMalformedJSONFailsClosed(t *testing.T) {
	t.Parallel()
	caller := &fakeCaller{
		handler: func(_ context.Context, _ InvokeRequest, _ int) (string, error) {
			return `{"score": 0.9, "findings": `, nil
		},
	}
	r := NewRunner(caller)
	r.RetryBackoff = time.Millisecond
	_, err := r.Evaluate(context.Background(), []Spec{{ID: "sec", Operation: "persona:sec"}}, "diff", QuorumPolicy{})
	if err == nil || !strings.Contains(err.Error(), "sec") {
		t.Fatalf("expected malformed JSON to fail closed with persona ID, got %v", err)
	}

	// Missing required score field must also fail closed instead of silently decoding 0.0.
	callerMissing := &fakeCaller{
		handler: func(_ context.Context, _ InvokeRequest, _ int) (string, error) {
			return `{"verdict":"approve","findings":"no score"}`, nil
		},
	}
	rMissing := NewRunner(callerMissing)
	if _, err := rMissing.Evaluate(context.Background(), []Spec{{ID: "sec"}}, "diff", QuorumPolicy{}); err == nil {
		t.Fatalf("expected missing score field to fail closed")
	}
}

func TestQuorumMatrixAndInvariants(t *testing.T) {
	t.Parallel()

	prSpecs := []Spec{
		{ID: "architect_security", DisplayName: "Architect and Security", Blocking: true, HardVetoCap: true},
		{ID: "simplicity_roi", DisplayName: "Simplicity and ROI", HardVetoCap: true},
		{ID: "product_operator", DisplayName: "Product and Operator", HardVetoCap: true},
	}

	// 1. 0 votes -> reject
	empty := EvaluateQuorum(prSpecs, nil, QuorumPolicy{})
	if empty.Decision != DecisionReject || !empty.HardVetoed {
		t.Fatalf("expected empty votes to reject: %+v", empty)
	}

	// 2. 3-of-3 unanimous
	unanimous := EvaluateQuorum(prSpecs, []Vote{
		{PersonaID: "architect_security", Score: 0.92, Verdict: "approve", Findings: "Safe"},
		{PersonaID: "simplicity_roi", Score: 0.88, Verdict: "approve", Findings: "Minimal"},
		{PersonaID: "product_operator", Score: 0.90, Verdict: "approve", Findings: "Clear"},
	}, QuorumPolicy{MinPassScore: 0.80, MildDissentMin: 0.65, MaxFixRounds: 2, AllowMajorityPass: true})
	if unanimous.Decision != DecisionApprove || unanimous.QuorumLabel != "3-of-3 Unanimous Approve" {
		t.Fatalf("unexpected unanimous outcome: %+v", unanimous)
	}

	// 3. 2-of-3 mild non-security dissent >= 0.65 -> approve with dissent
	mild := EvaluateQuorum(prSpecs, []Vote{
		{PersonaID: "architect_security", Score: 0.91, Verdict: "approve", Findings: "Safe"},
		{PersonaID: "simplicity_roi", Score: 0.72, Verdict: "request_changes", Findings: "Could inline helper"},
		{PersonaID: "product_operator", Score: 0.89, Verdict: "approve", Findings: "Clear"},
	}, QuorumPolicy{MinPassScore: 0.80, MildDissentMin: 0.65, MaxFixRounds: 2, AllowMajorityPass: true})
	if mild.Decision != DecisionApprove || mild.QuorumLabel != "2-of-3 Approved with Dissent" {
		t.Fatalf("unexpected mild dissent outcome: %+v", mild)
	}

	// 4. 2-of-3 severe dissent < 0.65 on round 0 -> request_fix
	severe := EvaluateQuorum(prSpecs, []Vote{
		{PersonaID: "architect_security", Score: 0.91, Verdict: "approve", Findings: "Safe"},
		{PersonaID: "simplicity_roi", Score: 0.55, Verdict: "request_changes", Findings: "Bloated", FixSuggestions: "Remove dead helper"},
		{PersonaID: "product_operator", Score: 0.89, Verdict: "approve", Findings: "Clear"},
	}, QuorumPolicy{MinPassScore: 0.80, MildDissentMin: 0.65, MaxFixRounds: 2, PriorFixRounds: 0, AllowMajorityPass: true})
	if severe.Decision != DecisionRequestFix || !strings.Contains(severe.FixInstructions, "Remove dead helper") {
		t.Fatalf("unexpected severe dissent outcome: %+v", severe)
	}

	// 5. Blocking role cannot be outvoted by 2-of-3
	secBlocked := EvaluateQuorum(prSpecs, []Vote{
		{PersonaID: "architect_security", Score: 0.70, Verdict: "approve", Findings: "Missing nil guard"},
		{PersonaID: "simplicity_roi", Score: 0.99, Verdict: "approve", Findings: "Tiny"},
		{PersonaID: "product_operator", Score: 0.99, Verdict: "approve", Findings: "Great"},
	}, QuorumPolicy{MinPassScore: 0.80, MildDissentMin: 0.65, MaxFixRounds: 2, PriorFixRounds: 0, AllowMajorityPass: true})
	if secBlocked.Decision != DecisionRequestFix || !secBlocked.BlockingFailed || !strings.Contains(secBlocked.QuorumLabel, "Security Blocked") {
		t.Fatalf("blocking role must not be outvoted and score < 0.80 must override approve: %+v", secBlocked)
	}

	// 6. Hard veto rejects immediately on round 0
	hardVeto := EvaluateQuorum(prSpecs, []Vote{
		{PersonaID: "architect_security", Score: 0.10, Verdict: "reject", Findings: "PII token leaked"},
		{PersonaID: "simplicity_roi", Score: 0.95, Verdict: "approve", Findings: "Tiny"},
		{PersonaID: "product_operator", Score: 0.95, Verdict: "approve", Findings: "Great"},
	}, QuorumPolicy{MinPassScore: 0.80, MaxFixRounds: 2, PriorFixRounds: 0, AllowMajorityPass: true})
	if hardVeto.Decision != DecisionReject || !hardVeto.HardVetoed {
		t.Fatalf("expected hard veto immediate reject: %+v", hardVeto)
	}

	// 7. External blocker (CI failed) triggers request_fix then reject once exhausted
	ciFailFix := EvaluateQuorum(prSpecs, []Vote{
		{PersonaID: "architect_security", Score: 0.92, Verdict: "approve", Findings: "Safe"},
		{PersonaID: "simplicity_roi", Score: 0.90, Verdict: "approve", Findings: "Clean"},
		{PersonaID: "product_operator", Score: 0.90, Verdict: "approve", Findings: "Good"},
	}, QuorumPolicy{MinPassScore: 0.80, MaxFixRounds: 2, PriorFixRounds: 0, AllowMajorityPass: true, ExternalBlocker: true, ExternalBlockName: "CI Failed"})
	if ciFailFix.Decision != DecisionRequestFix || !strings.Contains(ciFailFix.QuorumLabel, "CI Failed") {
		t.Fatalf("expected external blocker request_fix: %+v", ciFailFix)
	}
	ciFailExhausted := EvaluateQuorum(prSpecs, []Vote{
		{PersonaID: "architect_security", Score: 0.92, Verdict: "approve", Findings: "Safe"},
		{PersonaID: "simplicity_roi", Score: 0.90, Verdict: "approve", Findings: "Clean"},
		{PersonaID: "product_operator", Score: 0.90, Verdict: "approve", Findings: "Good"},
	}, QuorumPolicy{MinPassScore: 0.80, MaxFixRounds: 2, PriorFixRounds: 2, AllowMajorityPass: true, ExternalBlocker: true, ExternalBlockName: "CI Failed"})
	if ciFailExhausted.Decision != DecisionReject {
		t.Fatalf("expected external blocker exhausted to reject: %+v", ciFailExhausted)
	}

	// 8. Proposal MinAvgScore >= 0.85 floor and DecisionEscalate precedence
	propSpecs := []Spec{
		{ID: "product_value"},
		{ID: "architect_security", Blocking: true, HardVetoCap: true},
		{ID: "simplicity_roi", HardVetoCap: true},
		{ID: "strategic_alignment"},
	}
	belowAvg := EvaluateQuorum(propSpecs, []Vote{
		{PersonaID: "product_value", Score: 0.81, Verdict: "approve"},
		{PersonaID: "architect_security", Score: 0.82, Verdict: "approve"},
		{PersonaID: "simplicity_roi", Score: 0.81, Verdict: "approve"},
		{PersonaID: "strategic_alignment", Score: 0.82, Verdict: "approve"},
	}, QuorumPolicy{MinPassScore: 0.80, MinAvgScore: 0.85})
	if belowAvg.Decision != DecisionReject || !strings.Contains(belowAvg.QuorumLabel, "Below Average Bar") {
		t.Fatalf("expected avg < 0.85 to reject: %+v", belowAvg)
	}

	escalate := EvaluateQuorum(propSpecs, []Vote{
		{PersonaID: "product_value", Score: 0.88, Verdict: "approve"},
		{PersonaID: "architect_security", Score: 0.90, Verdict: "approve"},
		{PersonaID: "simplicity_roi", Score: 0.86, Verdict: "approve"},
		{
			PersonaID:          "strategic_alignment",
			Score:              0.85,
			Verdict:            "approve",
			NeedsHumanDecision: true,
			DecisionQuestion:   "Should we prioritize speed or strict schema checks?",
			DecisionOptions:    []string{"Strict schema", "Fast path", "Defer"},
		},
	}, QuorumPolicy{MinPassScore: 0.80, MinAvgScore: 0.85})
	if escalate.Decision != DecisionEscalate || !escalate.NeedsHumanDecision || len(escalate.DecisionOptions) != 3 {
		t.Fatalf("expected DecisionEscalate precedence: %+v", escalate)
	}

	// 9. Clean punctuation invariant across every generated QuorumLabel (zero middots, em dashes, or parentheses).
	for _, o := range []Outcome{empty, unanimous, mild, severe, secBlocked, hardVeto, ciFailFix, ciFailExhausted, belowAvg, escalate} {
		if strings.ContainsAny(o.QuorumLabel, "·—()") {
			t.Fatalf("QuorumLabel must not contain middots, em dashes, or parentheses: %q", o.QuorumLabel)
		}
	}
}
