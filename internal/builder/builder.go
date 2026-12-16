package builder

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

var (
	ErrNotConfigured          = errors.New("builder: repository path or staging target not configured")
	ErrInvalidBranchName      = errors.New("builder: staging branch must match staging/* or agent/*")
	ErrStagingTargetMismatch  = errors.New("builder: deploy target does not match configured staging host")
	ErrVerificationGateFailed = errors.New("builder: automated verification gate failed")
)

var safeBranchRE = regexp.MustCompile(`^(staging|agent)/[a-zA-Z0-9._-]{2,80}$`)

// GateCommand defines one mandatory verification step before staging promotion.
type GateCommand struct {
	Name string
	Cmd  string
	Args []string
}

// DefaultGates returns the mandatory four-gate staging verification sequence.
func DefaultGates() []GateCommand {
	return []GateCommand{
		{Name: "eval:fast", Cmd: "direnv", Args: []string{"exec", ".", "task", "eval:fast"}},
		{Name: "check:coverage", Cmd: "direnv", Args: []string{"exec", ".", "task", "check:coverage"}},
		{Name: "verify:e2e", Cmd: "direnv", Args: []string{"exec", ".", "task", "verify:e2e"}},
		{Name: "audit:ui", Cmd: "direnv", Args: []string{"exec", ".", "task", "audit:ui"}},
	}
}

// CommandRunner abstracts subprocess execution for hermetic offline testing.
type CommandRunner interface {
	Run(ctx context.Context, dir, name string, args ...string) ([]byte, error)
}

// ExecRunner runs real local commands inside a target repository directory.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	return cmd.CombinedOutput()
}

// Config configures the Builder worker for a downstream repository and isolated staging target.
type Config struct {
	RepoPath      string
	BaseBranch    string
	StagingTarget string
	Gates         []GateCommand
	DeployCmd     string
	DeployArgs    []string
}

func (c Config) normalized() Config {
	c.RepoPath = strings.TrimSpace(c.RepoPath)
	c.BaseBranch = strings.TrimSpace(c.BaseBranch)
	if c.BaseBranch == "" {
		c.BaseBranch = "main"
	}
	c.StagingTarget = strings.TrimSpace(c.StagingTarget)
	if len(c.Gates) == 0 {
		c.Gates = DefaultGates()
	}
	if strings.TrimSpace(c.DeployCmd) == "" {
		c.DeployCmd = "direnv"
		c.DeployArgs = []string{"exec", ".", "task", "deploy:staging"}
	}
	return c
}

// Enabled reports whether the Builder worker has both a repo path and a locked staging target.
func (c Config) Enabled() bool {
	return strings.TrimSpace(c.RepoPath) != "" && strings.TrimSpace(c.StagingTarget) != ""
}

// ProposalRequest asks Builder to prepare and verify a staging branch for a ticket.
type ProposalRequest struct {
	TicketID   string
	BranchName string
	TargetHost string
	Summary    string
}

// GateResult records the outcome of one verification gate.
type GateResult struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Output string `json:"output,omitempty"`
}

// ProposalResult captures full gate verification results prior to admin staging promotion.
type ProposalResult struct {
	TicketID          string       `json:"ticket_id"`
	BranchName        string       `json:"branch_name"`
	TargetHost        string       `json:"target_host"`
	Passed            bool         `json:"passed"`
	ReadyForPromotion bool         `json:"ready_for_promotion"`
	FailedGate        string       `json:"failed_gate,omitempty"`
	GateResults       []GateResult `json:"gate_results"`
}

// StagingWorker defines the orchestrator port for verified staging proposals and deployments.
type StagingWorker interface {
	PrepareStagingBranch(ctx context.Context, req ProposalRequest) (ProposalResult, error)
	DeployStaging(ctx context.Context, branchName, targetHost string) error
}

var _ StagingWorker = (*Worker)(nil)

// Worker executes staging branch preparation, four-gate verification, and staging-only deploys.
type Worker struct {
	cfg    Config
	runner CommandRunner
}

// New constructs a Builder worker with the provided config and optional CommandRunner.
func New(cfg Config, runner CommandRunner) *Worker {
	if runner == nil {
		runner = ExecRunner{}
	}
	return &Worker{
		cfg:    cfg.normalized(),
		runner: runner,
	}
}

// PrepareStagingBranch opens a staging/* or agent/* branch and runs all mandatory verification gates.
func (w *Worker) PrepareStagingBranch(ctx context.Context, req ProposalRequest) (ProposalResult, error) {
	res := ProposalResult{
		TicketID:   strings.TrimSpace(req.TicketID),
		BranchName: strings.TrimSpace(req.BranchName),
		TargetHost: strings.TrimSpace(req.TargetHost),
	}
	if !w.cfg.Enabled() {
		return res, ErrNotConfigured
	}
	if !safeBranchRE.MatchString(res.BranchName) {
		return res, fmt.Errorf("%w: %q", ErrInvalidBranchName, res.BranchName)
	}
	if res.TargetHost != w.cfg.StagingTarget {
		return res, fmt.Errorf("%w: got %q want %q", ErrStagingTargetMismatch, res.TargetHost, w.cfg.StagingTarget)
	}

	if out, err := w.runner.Run(ctx, w.cfg.RepoPath, "git", "checkout", "-B", res.BranchName, w.cfg.BaseBranch); err != nil {
		return res, fmt.Errorf("git checkout staging branch %q: %w (%s)", res.BranchName, err, trimOutput(out))
	}

	for _, gate := range w.cfg.Gates {
		out, err := w.runner.Run(ctx, w.cfg.RepoPath, gate.Cmd, gate.Args...)
		gr := GateResult{
			Name:   gate.Name,
			Passed: err == nil,
			Output: trimOutput(out),
		}
		res.GateResults = append(res.GateResults, gr)
		if err != nil {
			res.Passed = false
			res.ReadyForPromotion = false
			res.FailedGate = gate.Name
			return res, fmt.Errorf("%w: %s: %v", ErrVerificationGateFailed, gate.Name, err)
		}
	}

	res.Passed = true
	res.ReadyForPromotion = true
	return res, nil
}

// DeployStaging deploys a verified staging branch strictly to the configured StagingTarget.
func (w *Worker) DeployStaging(ctx context.Context, branchName, targetHost string) error {
	if !w.cfg.Enabled() {
		return ErrNotConfigured
	}
	branchName = strings.TrimSpace(branchName)
	targetHost = strings.TrimSpace(targetHost)
	if !safeBranchRE.MatchString(branchName) {
		return fmt.Errorf("%w: %q", ErrInvalidBranchName, branchName)
	}
	if targetHost != w.cfg.StagingTarget {
		return fmt.Errorf("%w: got %q want %q", ErrStagingTargetMismatch, targetHost, w.cfg.StagingTarget)
	}
	if out, err := w.runner.Run(ctx, w.cfg.RepoPath, w.cfg.DeployCmd, w.cfg.DeployArgs...); err != nil {
		return fmt.Errorf("staging deploy to %s failed: %w (%s)", targetHost, err, trimOutput(out))
	}
	return nil
}

func trimOutput(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 400 {
		return s[len(s)-400:]
	}
	return s
}
