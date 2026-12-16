package builder

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeRunner struct {
	calls     []string
	failMatch string
}

func (f *fakeRunner) Run(_ context.Context, _, name string, args ...string) ([]byte, error) {
	line := strings.TrimSpace(name + " " + strings.Join(args, " "))
	f.calls = append(f.calls, line)
	if f.failMatch != "" && strings.Contains(line, f.failMatch) {
		return []byte("gate failure detail"), errors.New("exit status 1")
	}
	return []byte("ok"), nil
}

func TestBuilderEnforcesGatesAndStagingOnlyTarget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runner := &fakeRunner{}
	w := New(Config{
		RepoPath:      "/tmp/acme-app",
		StagingTarget: "staging.example.com",
	}, runner)

	// Reject non-staging branch names (e.g. main).
	if _, err := w.PrepareStagingBranch(ctx, ProposalRequest{
		TicketID:   "T1-001",
		BranchName: "main",
		TargetHost: "staging.example.com",
	}); !errors.Is(err, ErrInvalidBranchName) {
		t.Fatalf("expected ErrInvalidBranchName for main, got %v", err)
	}

	// Reject production target host.
	if _, err := w.PrepareStagingBranch(ctx, ProposalRequest{
		TicketID:   "T1-001",
		BranchName: "staging/t1-001",
		TargetHost: "prod.example.com",
	}); !errors.Is(err, ErrStagingTargetMismatch) {
		t.Fatalf("expected ErrStagingTargetMismatch for prod host, got %v", err)
	}

	// Passing run executes checkout + all 4 mandatory gates.
	res, err := w.PrepareStagingBranch(ctx, ProposalRequest{
		TicketID:   "T1-001",
		BranchName: "staging/t1-001",
		TargetHost: "staging.example.com",
	})
	if err != nil || !res.Passed || !res.ReadyForPromotion || len(res.GateResults) != 4 {
		t.Fatalf("expected 4 passing gates, got res=%+v err=%v", res, err)
	}
	wantSubstrings := []string{"git checkout -B staging/t1-001 main", "task eval:fast", "task check:coverage", "task verify:e2e", "task audit:ui"}
	if len(runner.calls) != len(wantSubstrings) {
		t.Fatalf("expected %d commands, got %v", len(wantSubstrings), runner.calls)
	}
	for i, sub := range wantSubstrings {
		if !strings.Contains(runner.calls[i], sub) {
			t.Fatalf("call[%d]=%q missing %q", i, runner.calls[i], sub)
		}
	}

	// Staging deploy succeeds for staging host and fails closed for prod host.
	if err := w.DeployStaging(ctx, "staging/t1-001", "prod.example.com"); !errors.Is(err, ErrStagingTargetMismatch) {
		t.Fatalf("expected ErrStagingTargetMismatch on prod deploy, got %v", err)
	}
	if err := w.DeployStaging(ctx, "staging/t1-001", "staging.example.com"); err != nil {
		t.Fatalf("DeployStaging failed: %v", err)
	}

	// Post-deploy live E2E and soak verification runs strictly against staging host.
	post, err := w.VerifyStagingLive(ctx, "staging/t1-001", "staging.example.com")
	if err != nil || !post.Passed || !post.LivePassed || !post.SoakPassed || len(post.Checks) != 2 {
		t.Fatalf("VerifyStagingLive failed: post=%+v err=%v", post, err)
	}
	if _, err := w.VerifyStagingLive(ctx, "staging/t1-001", "prod.example.com"); !errors.Is(err, ErrStagingTargetMismatch) {
		t.Fatalf("expected ErrStagingTargetMismatch on prod live test, got %v", err)
	}

	// Failing gate halts immediately and marks ReadyForPromotion=false.
	failRunner := &fakeRunner{failMatch: "verify:e2e"}
	wf := New(Config{RepoPath: "/tmp/acme-app", StagingTarget: "staging.example.com"}, failRunner)
	failRes, err := wf.PrepareStagingBranch(ctx, ProposalRequest{
		TicketID:   "T1-002",
		BranchName: "agent/t1-002",
		TargetHost: "staging.example.com",
	})
	if !errors.Is(err, ErrVerificationGateFailed) || failRes.Passed || failRes.ReadyForPromotion || failRes.FailedGate != "verify:e2e" {
		t.Fatalf("expected verify:e2e failure halt, got res=%+v err=%v", failRes, err)
	}
}
