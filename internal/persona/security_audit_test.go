package persona

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type stubSecurityCaller struct {
	fn func(req InvokeRequest) (string, error)
}

func (s stubSecurityCaller) InvokePersona(_ context.Context, req InvokeRequest) (string, error) {
	return s.fn(req)
}

func TestSecurityAuditSevereDissentRejectsAndBlockingErrorFailsClosed(t *testing.T) {
	specs := []Spec{
		{ID: "architect_security", DisplayName: "Architect and Security", Blocking: true},
		{ID: "simplicity_roi", DisplayName: "Simplicity and ROI"},
		{ID: "product_operator", DisplayName: "Product and Operator"},
	}

	// 1. Severe dissent (0.20 < MildDissentMin 0.65) after MaxFixRounds exhausted MUST reject (never approve).
	votes := []Vote{
		{PersonaID: "architect_security", Score: 0.90, Verdict: "approve", Findings: "Clean"},
		{PersonaID: "simplicity_roi", Score: 0.88, Verdict: "approve", Findings: "Clean"},
		{PersonaID: "product_operator", Score: 0.20, Verdict: "request_changes", Findings: "Severe UX regression"},
	}
	policy := QuorumPolicy{
		AllowMajorityPass: true,
		MildDissentMin:    0.65,
		PriorFixRounds:    2,
		MaxFixRounds:      2,
	}
	out := EvaluateQuorum(specs, votes, policy)
	if out.Decision != DecisionReject {
		t.Fatalf("expected DecisionReject for unresolved severe dissent after MaxFixRounds, got %s (%s)", out.Decision, out.QuorumLabel)
	}

	// 2. Even with AllowPartialVotes=true, a failing Blocking persona MUST abort fail-closed.
	runner := &Runner{
		Caller: stubSecurityCaller{
			fn: func(req InvokeRequest) (string, error) {
				if strings.Contains(req.Operation, "architect_security") {
					return "", errors.New("upstream 503")
				}
				return `{"score":0.95,"verdict":"approve","findings":"ok"}`, nil
			},
		},
		MaxAttempts:  1,
		RetryBackoff: time.Millisecond,
	}
	_, err := runner.Evaluate(context.Background(), specs, "diff", QuorumPolicy{AllowPartialVotes: true})
	if err == nil {
		t.Fatal("expected blocking persona failure to fail closed even when AllowPartialVotes=true")
	}
}
