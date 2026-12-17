package vertex

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

var _ orchestrator.SelfImprovementPanel = (*Compiler)(nil)

// DiscoverImprovements inspects concrete fresh signals (Master Book updates, runtime errors, group/meeting notes,
// and open gaps) and proposes 0 to 3 high-leverage code changes. Strongly prefers returning [] when no concrete
// high-impact trigger warrants code churn.
func (c *Compiler) DiscoverImprovements(ctx context.Context, req orchestrator.SelfImproveDiscoveryRequest) ([]orchestrator.ImprovementProposal, error) {
	if c.client == nil {
		return nil, ErrNotConfigured
	}
	sysPrompt := "You are the autonomous engineering discovery lead for an internal AI agent team managing three codebases: " +
		strings.Join(req.AllowedRepos, ", ") + ". " +
		"CRITICAL ANTI-BUSYWORK RULE: Returning an empty array {\"proposals\":[]} is the PREFERRED default whenever no concrete runtime error, explicit Master Book spec change, or verified user pain point requires a code change. " +
		"It is completely fine to propose ZERO PRs for multiple days when nothing substantive changed. " +
		"Never invent cosmetic refactors, speculative tweaks, or duplicate previously rejected proposals. " +
		"Only propose concrete, testable changes strictly targeting one of the allowed repos. " +
		"Respond ONLY with JSON: {\"proposals\":[{\"repo\":\"owner/repo\",\"title\":\"short title\",\"problem_evidence\":\"exact evidence from inputs\",\"proposed_change\":\"concrete minimal change\",\"trigger_source\":\"exact source such as Master Book commit or Telemetry error\",\"risk\":\"low|medium|high\",\"needs_human_decision\":false}]}."

	var b strings.Builder
	fmt.Fprintf(&b, "Allowed repositories: %s\n", strings.Join(req.AllowedRepos, ", "))
	if strings.TrimSpace(req.RecentBookDiffs) != "" {
		fmt.Fprintf(&b, "\nRecent Master Book commits:\n%s\n", truncateRunes(req.RecentBookDiffs, 2500))
	}
	if strings.TrimSpace(req.RecentErrors) != "" {
		fmt.Fprintf(&b, "\nRecent runtime telemetry warnings/errors:\n%s\n", truncateRunes(req.RecentErrors, 2500))
	}
	if strings.TrimSpace(req.RecentNotes) != "" {
		fmt.Fprintf(&b, "\nRecent team meeting and group chat notes:\n%s\n", truncateRunes(req.RecentNotes, 3000))
	}
	if strings.TrimSpace(req.OpenTickets) != "" {
		fmt.Fprintf(&b, "\nOpen /board gap tickets:\n%s\n", truncateRunes(req.OpenTickets, 1500))
	}
	if strings.TrimSpace(req.PreviousProposal) != "" {
		fmt.Fprintf(&b, "\nPreviously rejected or evaluated proposals (DO NOT repeat):\n%s\n", truncateRunes(req.PreviousProposal, 2000))
	}
	if strings.TrimSpace(req.BookTOC) != "" {
		fmt.Fprintf(&b, "\nMaster Book TOC context:\n%s\n", truncateRunes(req.BookTOC, 2500))
	}

	raw, err := c.client.GenerateWithThinking(ctx, c.client.cfg.NeonModel, "HIGH", sysPrompt, b.String(), "", nil, true)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Proposals []orchestrator.ImprovementProposal `json:"proposals"`
	}
	if err := json.Unmarshal([]byte(stripCodeFence(raw)), &parsed); err != nil {
		return nil, fmt.Errorf("vertex self-improve discovery parse: %w", err)
	}
	return parsed.Proposals, nil
}

// EvaluateProposal runs a strict four-persona critique panel (product_value, architect_security,
// simplicity_roi, strategic_alignment) to decide whether a proposal should auto-ship as a PR,
// be escalated for a human team decision, or be dropped silently.
func (c *Compiler) EvaluateProposal(ctx context.Context, proposal orchestrator.ImprovementProposal, bookTOC string) (orchestrator.PersonaPanelEvaluation, error) {
	if c.client == nil {
		return orchestrator.PersonaPanelEvaluation{}, ErrNotConfigured
	}
	sysPrompt := "You are an independent four-persona review panel evaluating a proposed autonomous PR. Be rigorous, skeptical, and calibrated — DO NOT rubber-stamp busywork. " +
		"Return reviews for ALL FOUR exact personas: " +
		"1) product_value: Does this solve a real user or team pain point backed by concrete evidence rather than cosmetic churn? " +
		"2) architect_security: Is the design clean, fail-closed, zero-PII, well-tested, and reversible? Set veto=true for any security, PII, or invariant risk. " +
		"3) simplicity_roi: Does the value clearly exceed added code complexity and maintenance burden? Score <0.75 if over-engineered. " +
		"4) strategic_alignment: Does this align with zero-custody and non-advisory invariants, or is there a genuine human product trade-off? Set needs_human_decision=true when humans should choose direction before coding. " +
		"If needs_human_decision is true, also provide a crisp Korean decision_question (obeying Strunk & White, zero parentheses/single quotes/em dashes/middots) and 3 short decision_options (<=18 chars each). " +
		"Respond ONLY with JSON: {\"reviews\":[{\"persona\":\"product_value\",\"score\":0.0,\"veto\":false,\"needs_human_decision\":false,\"critique\":\"string\"}],\"needs_human_decision\":false,\"decision_question\":\"\",\"decision_options\":[],\"summary\":\"1-sentence verdict\"}."

	userPrompt := fmt.Sprintf(
		"Repository: %s\nTitle: %s\nTrigger source: %s\nRisk: %s\nEvidence: %s\nProposed change: %s\n\nMaster Book TOC:\n%s",
		proposal.Repo, proposal.Title, proposal.TriggerSource, proposal.Risk, proposal.ProblemEvidence, proposal.ProposedChange, truncateRunes(bookTOC, 2000),
	)

	raw, err := c.client.GenerateWithThinking(ctx, c.client.cfg.NeonModel, "MEDIUM", sysPrompt, userPrompt, "", nil, true)
	if err != nil {
		return orchestrator.PersonaPanelEvaluation{}, err
	}
	var eval orchestrator.PersonaPanelEvaluation
	if err := json.Unmarshal([]byte(stripCodeFence(raw)), &eval); err != nil {
		return orchestrator.PersonaPanelEvaluation{}, fmt.Errorf("vertex self-improve panel parse: %w", err)
	}
	return eval, nil
}
