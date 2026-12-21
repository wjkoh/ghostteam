package vertex

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/persona"
)

var _ orchestrator.SelfImprovementPanel = (*Compiler)(nil)

// DiscoverImprovements inspects concrete fresh signals (Master Book updates, runtime errors, group/meeting notes,
// and open gaps) and proposes 0 to 3 high-leverage code changes. Strongly prefers returning [] when no concrete
// high-impact trigger warrants code churn.
func (c *Compiler) DiscoverImprovements(ctx context.Context, req orchestrator.SelfImproveDiscoveryRequest) ([]orchestrator.ImprovementProposal, error) {
	if c.client == nil {
		return nil, ErrNotConfigured
	}
	sysPrompt := "You are the autonomous engineering discovery lead for an internal AI agent team managing the configured repositories: " +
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

// EvaluateProposal runs four truly blind, isolated parallel persona calls via internal/persona.Runner
// (product_value, architect_security, simplicity_roi, strategic_alignment) with zero shared context
// so pre-code scores cannot anchor on one another.
func (c *Compiler) EvaluateProposal(ctx context.Context, proposal orchestrator.ImprovementProposal, bookTOC string) (orchestrator.PersonaPanelEvaluation, error) {
	if c.client == nil {
		return orchestrator.PersonaPanelEvaluation{}, ErrNotConfigured
	}
	userPrompt := fmt.Sprintf(
		"Repository: %s\nTitle: %s\nTrigger source: %s\nRisk: %s\nEvidence: %s\nProposed change: %s\n\nMaster Book TOC:\n%s",
		proposal.Repo, proposal.Title, proposal.TriggerSource, proposal.Risk, proposal.ProblemEvidence, proposal.ProposedChange, truncateRunes(bookTOC, 2000),
	)

	baseJSON := ` Keep critique <= 60 words in active Strunk & White English. Respond ONLY with JSON: {"score":0.0,"verdict":"approve|request_changes|reject","veto":false,"needs_human_decision":false,"critique":"concise specialty-scoped critique"}.`
	specs := []persona.Spec{
		{
			ID:            "product_value",
			DisplayName:   "Product Value",
			Operation:     "persona:proposal:product_value",
			ThinkingLevel: "MEDIUM",
			SystemPrompt: "You are the independent Product Value reviewer evaluating a proposed autonomous PR BLIND (you cannot see any other reviewer). " +
				"Assess strictly whether this solves a real user or operator pain point backed by concrete evidence rather than cosmetic churn. Be skeptical and calibrated." + baseJSON,
		},
		{
			ID:            "architect_security",
			DisplayName:   "Architect and Security",
			Operation:     "persona:proposal:architect_security",
			ThinkingLevel: "HIGH",
			Blocking:      true,
			HardVetoCap:   true,
			SystemPrompt: "You are the independent Architect and Security reviewer evaluating a proposed autonomous PR BLIND (you cannot see any other reviewer). " +
				"Assess strictly whether the design is clean, fail-closed, race-safe, zero-PII, well-tested, and reversible. Set veto=true and verdict=\"reject\" for any security, PII, or invariant risk." + baseJSON,
		},
		{
			ID:            "simplicity_roi",
			DisplayName:   "Simplicity and ROI",
			Operation:     "persona:proposal:simplicity_roi",
			ThinkingLevel: "MEDIUM",
			HardVetoCap:   true,
			SystemPrompt: "You are the independent Simplicity and ROI skeptic evaluating a proposed autonomous PR BLIND (you cannot see any other reviewer). " +
				"Assess strictly whether operational payoff clearly exceeds added code complexity and maintenance burden. Score <0.75 if over-engineered; set veto=true for pure busywork." + baseJSON,
		},
		{
			ID:            "strategic_alignment",
			DisplayName:   "Strategic Alignment",
			Operation:     "persona:proposal:strategic_alignment",
			ThinkingLevel: "MEDIUM",
			SystemPrompt: "You are the independent Strategic Alignment reviewer evaluating a proposed autonomous PR BLIND (you cannot see any other reviewer). " +
				c.strategicAlignmentRule() +
				"If needs_human_decision is true, also provide a crisp decision_question (Strunk & White, zero parentheses, single quotes, em dashes, or middots) and 3 short decision_options (<=18 chars each). " +
				`Respond ONLY with JSON: {"score":0.0,"verdict":"approve|request_changes|reject","veto":false,"needs_human_decision":false,"decision_question":"","decision_options":[],"critique":"concise specialty-scoped critique"}.`,
		},
	}

	outcome, err := c.personaRunner().Evaluate(ctx, specs, userPrompt, persona.QuorumPolicy{
		MinPassScore: 0.80,
		MinAvgScore:  0.85,
		MaxFixRounds: 0,
	})
	if err != nil {
		return orchestrator.PersonaPanelEvaluation{}, err
	}

	reviews := make([]orchestrator.PersonaReview, len(outcome.Votes))
	for i, v := range outcome.Votes {
		reviews[i] = orchestrator.PersonaReview{
			Persona:            v.PersonaID,
			Score:              v.Score,
			Veto:               v.Veto,
			NeedsHumanDecision: v.NeedsHumanDecision,
			Critique:           v.Findings,
		}
	}
	eval := orchestrator.PersonaPanelEvaluation{
		Reviews:            reviews,
		MinScore:           outcome.MinScore,
		AvgScore:           outcome.AvgScore,
		Vetoed:             outcome.HardVetoed,
		NeedsHumanDecision: outcome.NeedsHumanDecision,
		DecisionQuestion:   outcome.DecisionQuestion,
		DecisionOptions:    outcome.DecisionOptions,
		Summary:            outcome.Summary,
	}
	if outcome.HardVetoed {
		eval.VetoReason = outcome.DissentSummary
	}
	return eval, nil
}

func (c *Compiler) strategicAlignmentRule() string {
	if len(c.invariants) == 0 {
		return "Assess strictly whether this aligns with established architectural, security, and product invariants, or whether a genuine human product trade-off requires direction before coding. "
	}
	parts := make([]string, 0, len(c.invariants))
	for _, inv := range c.invariants {
		name := strings.TrimSpace(inv.Name)
		rule := strings.TrimSpace(inv.Rule)
		if name != "" && rule != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", name, rule))
		} else if name != "" {
			parts = append(parts, name)
		} else if rule != "" {
			parts = append(parts, rule)
		}
	}
	return "Assess strictly whether this aligns with configured project invariants [" + strings.Join(parts, "; ") + "], or whether a genuine human product trade-off requires direction before coding. "
}
