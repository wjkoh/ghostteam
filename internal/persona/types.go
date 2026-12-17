package persona

import "context"

// Decision is the deterministic routing outcome produced by EvaluateQuorum.
type Decision string

const (
	DecisionApprove    Decision = "approve"
	DecisionRequestFix Decision = "request_fix"
	DecisionReject     Decision = "reject"
	DecisionEscalate   Decision = "escalate"
)

// Caller abstracts the single-shot LLM backend so internal/persona stays decoupled from internal/vertex.
type Caller interface {
	InvokePersona(ctx context.Context, req InvokeRequest) (string, error)
}

// InvokeRequest describes one isolated, single-shot LLM invocation for a blind persona.
type InvokeRequest struct {
	Operation     string // Logged to llm_usage_daily, e.g. "persona:pr:architect_security"
	Model         string // Optional model override; empty selects backend default
	ThinkingLevel string // "LOW", "MEDIUM", or "HIGH"
	SystemPrompt  string
	UserPrompt    string
	JSONMode      bool
}

// EvidenceBuilder constructs a persona-specific user prompt slice so each auditor sees only relevant context.
type EvidenceBuilder func(personaID string) string

// Spec defines one isolated blind persona participating in a panel.
type Spec struct {
	ID            string          // Stable snake_case key, e.g. "architect_security"
	DisplayName   string          // Human label, e.g. "Architect and Security"
	Operation     string          // Telemetry and spend ledger key
	Model         string          // Optional model override
	ThinkingLevel string          // "LOW", "MEDIUM", or "HIGH"
	SystemPrompt  string          // Isolated specialty prompt
	Blocking      bool            // True if non-approval blocks majority quorum
	HardVetoCap   bool            // True if verdict "reject" triggers immediate rejection
	BuildEvidence EvidenceBuilder // Optional per-persona slice; falls back to shared evidence
}

// Vote captures one blind persona's parsed score, verdict, and structured critique.
type Vote struct {
	PersonaID          string   `json:"persona_id"`
	DisplayName        string   `json:"display_name"`
	Score              float64  `json:"score"`
	Verdict            string   `json:"verdict"` // "approve", "request_changes", "reject"
	Veto               bool     `json:"veto,omitempty"`
	Findings           string   `json:"findings"`
	FixSuggestions     string   `json:"fix_suggestions,omitempty"`
	NeedsHumanDecision bool     `json:"needs_human_decision,omitempty"`
	DecisionQuestion   string   `json:"decision_question,omitempty"`
	DecisionOptions    []string `json:"decision_options,omitempty"`
	Err                error    `json:"-"`
}

// QuorumPolicy configures deterministic Go aggregation for a blind persona panel.
// Zero values are fail-closed: AllowPartialVotes=false requires every persona to return a valid vote.
type QuorumPolicy struct {
	MinPassScore      float64 // Default 0.80; scores below force request_changes
	MinAvgScore       float64 // Optional average score floor, e.g. 0.85 for dev proposals
	MildDissentMin    float64 // Default 0.65; non-blocking dissent >= threshold passes when AllowMajorityPass is true
	MaxFixRounds      int     // Default 0; e.g. 2 for PR diff review, 1 for book editorial gate
	PriorFixRounds    int     // Prior fix rounds already executed before this audit
	AllowMajorityPass bool    // True allows majority pass when blocking roles approve and dissent is mild
	AllowPartialVotes bool    // False (default, fail-closed) aborts panel if any persona fails
	ExternalBlocker   bool    // True when a deterministic external check failed, e.g. CI failure
	ExternalBlockName string  // Clean label when ExternalBlocker is true, e.g. "CI Failed"
}

// Outcome is the deterministic aggregated decision and audit record for a blind panel run.
type Outcome struct {
	Decision           Decision
	QuorumLabel        string
	Summary            string
	Votes              []Vote
	ApproveCount       int
	TotalCount         int
	MinScore           float64
	AvgScore           float64
	HardVetoed         bool
	BlockingFailed     bool
	NeedsHumanDecision bool
	DecisionQuestion   string
	DecisionOptions    []string
	DissentSummary     string
	FixInstructions    string
}
