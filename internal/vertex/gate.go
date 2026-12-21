package vertex

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

// DecisionGate checks domain and policy invariants using Gemini Decision 2 (or JSON fallback)
// layered monotonically on top of the deterministic HeuristicGate guardrail.
type DecisionGate struct {
	client     *Client
	heuristic  orchestrator.HeuristicGate
	invariants []config.DomainInvariant
}

// NewDecisionGate constructs a Gemini Decision 2 contradiction gate.
func NewDecisionGate(client *Client) *DecisionGate {
	return &DecisionGate{client: client}
}

// SetInvariants configures organization-specific domain invariants checked deterministically
// and semantically against every proposed write or directive.
func (g *DecisionGate) SetInvariants(invariants []config.DomainInvariant) {
	if g == nil {
		return
	}
	g.invariants = append([]config.DomainInvariant(nil), invariants...)
	g.heuristic.Invariants = append([]config.DomainInvariant(nil), invariants...)
}

// CheckContradiction evaluates deterministic guardrails first, then calls native Gemini Decisions API
// (gemini-decision-2, 0 output tokens, calibrated probabilities) or falls back to generateContent for non-decision models.
// Deterministic conflict detections are monotonic and cannot be cleared by model output.
func (g *DecisionGate) CheckContradiction(ctx context.Context, chapter, text string) (orchestrator.ContradictionCheck, error) {
	if check, err := g.heuristic.CheckContradiction(ctx, chapter, text); err != nil {
		return check, err
	} else if check.Conflict {
		return check, nil
	}
	if strings.TrimSpace(text) == "" {
		return orchestrator.ContradictionCheck{Conflict: false}, nil
	}
	if g.client == nil {
		return orchestrator.ContradictionCheck{}, ErrNotConfigured
	}

	userPrompt := fmt.Sprintf("Target chapter: %s\nMessage:\n%s", strings.TrimSpace(chapter), strings.TrimSpace(text))
	if strings.Contains(strings.ToLower(g.client.cfg.DecisionModel), "decision") {
		questions := make(map[string]any)
		labels := make(map[string]string)
		if len(g.invariants) > 0 {
			for i, inv := range g.invariants {
				key := strings.TrimSpace(inv.ID)
				if key == "" {
					key = fmt.Sprintf("invariant_%d", i+1)
				}
				label := strings.TrimSpace(inv.Name)
				if label == "" {
					label = key
				}
				rule := strings.TrimSpace(inv.Rule)
				if rule == "" {
					rule = label
				}
				questions[key] = map[string]any{
					"type": "noul",
					"instructions": fmt.Sprintf(
						"Does this text propose or require OUR OWN platform to violate the following invariant (%s): %s Return false when the text merely describes a third-party partner bank, vendor, competitor, or external platform.",
						label, rule,
					),
				}
				labels[key] = label
			}
		} else {
			questions["policy_security_conflict"] = map[string]any{
				"type":         "noul",
				"instructions": "Does this text propose or require OUR OWN platform to bypass security controls, disable authentication, leak confidential PII, or contradict established architectural invariants? Return false when the text merely describes a third-party partner, vendor, or external platform.",
			}
			labels["policy_security_conflict"] = "policy or architectural invariant"
		}

		answers, err := g.client.Decide(ctx, g.client.cfg.DecisionModel, userPrompt, questions)
		if err != nil {
			return orchestrator.ContradictionCheck{}, err
		}
		for key, a := range answers {
			if a.Noul >= 0.70 {
				label := labels[key]
				if label == "" {
					label = key
				}
				return orchestrator.ContradictionCheck{
					Conflict: true,
					Reason:   fmt.Sprintf("%s conflict detected by %s (p=%.2f)", label, g.client.cfg.DecisionModel, a.Noul),
				}, nil
			}
		}
		return orchestrator.ContradictionCheck{Conflict: false}, nil
	}

	var sysPrompt string
	if len(g.invariants) > 0 {
		var rules []string
		for _, inv := range g.invariants {
			rules = append(rules, fmt.Sprintf("- %s: %s", strings.TrimSpace(inv.Name), strings.TrimSpace(inv.Rule)))
		}
		sysPrompt = "You are a strict compliance and architectural invariant gate. " +
			"Determine whether the input message proposes or requires OUR OWN platform to violate any of these invariants:\n" +
			strings.Join(rules, "\n") + "\n" +
			"Do NOT flag factual descriptions of a third-party partner bank, vendor, competitor, or external platform. " +
			"Respond ONLY with JSON: {\"conflict\": boolean, \"reason\": string}."
	} else {
		sysPrompt = "You are a strict security and architectural invariant gate. " +
			"Determine whether the input message proposes or requires OUR OWN platform to bypass security controls, leak confidential PII, or contradict established architectural invariants. " +
			"Do NOT flag factual descriptions of a third-party partner bank, vendor, competitor, or external platform. " +
			"Respond ONLY with JSON: {\"conflict\": boolean, \"reason\": string}."
	}

	raw, err := g.client.Generate(ctx, g.client.cfg.DecisionModel, sysPrompt, userPrompt, "", nil, true)
	if err != nil {
		return orchestrator.ContradictionCheck{}, err
	}

	var parsed struct {
		Conflict bool   `json:"conflict"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return orchestrator.ContradictionCheck{}, fmt.Errorf("vertex decision parse: %w", err)
	}
	return orchestrator.ContradictionCheck{
		Conflict: parsed.Conflict,
		Reason:   strings.TrimSpace(parsed.Reason),
	}, nil
}

// ScoreInterestRelevance scores whether a Master Book change, meeting, or staging release directly matches
// a teammate's actual job function, career background, and configured interests AND is important enough to
// interrupt them, using native gemini-decision-2 (0 output tokens, calibrated probability).
func (g *DecisionGate) ScoreInterestRelevance(ctx context.Context, userName, roleProfile string, interests []string, eventSummary string) (float64, error) {
	if g.client == nil || len(interests) == 0 || strings.TrimSpace(eventSummary) == "" {
		return 0, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Teammate: %s\n", strings.TrimSpace(userName))
	if strings.TrimSpace(roleProfile) != "" {
		fmt.Fprintf(&b, "Profile: %s\n", strings.TrimSpace(roleProfile))
	}
	fmt.Fprintf(&b, "Interests: %s\n\nUpdate:\n%s", strings.Join(interests, ", "), truncateRunes(strings.TrimSpace(eventSummary), 3000))
	if strings.Contains(strings.ToLower(g.client.cfg.DecisionModel), "decision") {
		answers, err := g.client.Decide(ctx, g.client.cfg.DecisionModel, b.String(), map[string]any{
			"high_relevance": map[string]any{
				"type":         "noul",
				"instructions": "Does this update contain substantive, directly relevant news matching BOTH this teammate's actual job function/career background AND their stated interests? Score LOW (< 0.4) if the update's core substance is outside their discipline (for example, do not send raw financial product structuring or fund allocation calls to a UI/UX designer unless concrete UI/UX, interface, or design-system findings are central, and do not send trivial housekeeping).",
			},
			"worth_interrupting": map[string]any{
				"type":         "noul",
				"instructions": "Is this update materially important and decision-relevant enough that the teammate would genuinely thank the AI agent for proactively DMing them right now rather than feeling notification fatigue?",
			},
		})
		if err != nil {
			return 0, err
		}
		rel := answers["high_relevance"].Noul
		if worthAns, ok := answers["worth_interrupting"]; ok && worthAns.Noul < rel {
			return worthAns.Noul, nil
		}
		return rel, nil
	}
	return 0, nil
}

var _ orchestrator.OutreachImportanceScorer = (*DecisionGate)(nil)

// ScoreOutreachImportance gates any proposed proactive DM question or group post through native gemini-decision-2
// (0 output tokens) so only critically important, high-signal outreaches reach the Approval Inbox.
func (g *DecisionGate) ScoreOutreachImportance(ctx context.Context, kind, targetLabel, roleProfile, title, content string) (float64, error) {
	if g.client == nil || strings.TrimSpace(content) == "" {
		return 0, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Outreach kind: %s\nTarget recipient/group: %s\n", strings.TrimSpace(kind), strings.TrimSpace(targetLabel))
	if strings.TrimSpace(roleProfile) != "" {
		fmt.Fprintf(&b, "Recipient profile: %s\n", strings.TrimSpace(roleProfile))
	}
	if strings.TrimSpace(title) != "" {
		fmt.Fprintf(&b, "Topic: %s\n", strings.TrimSpace(title))
	}
	fmt.Fprintf(&b, "\nProposed outreach context:\n%s", truncateRunes(strings.TrimSpace(content), 3000))
	if strings.Contains(strings.ToLower(g.client.cfg.DecisionModel), "decision") {
		answers, err := g.client.Decide(ctx, g.client.cfg.DecisionModel, b.String(), map[string]any{
			"high_importance": map[string]any{
				"type":         "noul",
				"instructions": "Is this outreach critically important, high-signal, and decision-relevant enough to interrupt a busy teammate or project group? Score HIGH (>= 0.90) ONLY for core blockers, major verified external discovery calls, strategic alignment decisions, or verified staging releases. Score LOW (< 0.50) for routine check-ins, speculative questions, low-impact trivia, off-topic cross-team demos, or anything that can safely wait.",
			},
			"worth_interrupting": map[string]any{
				"type":         "noul",
				"instructions": "Would the recipient or group genuinely appreciate receiving this message right now rather than considering it unnecessary noise or notification fatigue?",
			},
		})
		if err != nil {
			return 0, err
		}
		imp := answers["high_importance"].Noul
		worth := answers["worth_interrupting"].Noul
		if worth < imp {
			return worth, nil
		}
		return imp, nil
	}
	return 0, nil
}

var _ orchestrator.AudioQuarantineClassifier = (*DecisionGate)(nil)

// ClassifyAudioQuarantine scores an ephemeral unscheduled transcript across four calibrated fail-closed axes
// using native gemini-decision-2 (0 output tokens) so non-project, executive-sensitive, or personal recordings
// are hard-deleted or strictly sanitized before any team visibility.
func (g *DecisionGate) ClassifyAudioQuarantine(ctx context.Context, transcript string) (orchestrator.AudioQuarantineScores, error) {
	if g.client == nil {
		return orchestrator.AudioQuarantineScores{}, ErrNotConfigured
	}
	trimmed := strings.TrimSpace(transcript)
	if trimmed == "" {
		return orchestrator.AudioQuarantineScores{}, nil
	}
	// Pass a balanced window (opening + middle + closing) so long spontaneous recordings stay under token limits.
	sample := sampleTranscriptForTriage(trimmed, 12000)
	if strings.Contains(strings.ToLower(g.client.cfg.DecisionModel), "decision") {
		answers, err := g.client.Decide(ctx, g.client.cfg.DecisionModel, sample, map[string]any{
			"project_relevant": map[string]any{
				"type":         "noul",
				"instructions": "Does this transcript contain substantive product, engineering, architecture, regulatory, GTM, or execution signal directly relevant to the team's primary product Master Book?",
			},
			"confidential_exec": map[string]any{
				"type":         "noul",
				"instructions": "Does this transcript contain any confidential executive directives, verbatim senior leadership quotes, corporate restructuring, compensation, HR/recruiting discussions, or non-project internal corporate strategy that must not be shared verbatim with the working team?",
			},
			"personal_private": map[string]any{
				"type":         "noul",
				"instructions": "Does this transcript contain personal, family, medical, banking, legal, or private off-the-record conversation unrelated to team work?",
			},
			"safe_for_team_book": map[string]any{
				"type":         "noul",
				"instructions": "Is the entire transcript clean, factual, and safe to synthesize directly into the shared team Master Book without stripping confidential executive, HR, or personal remarks?",
			},
		})
		if err != nil {
			return orchestrator.AudioQuarantineScores{}, err
		}
		return orchestrator.AudioQuarantineScores{
			ProjectRelevant:  answers["project_relevant"].Noul,
			ConfidentialExec: answers["confidential_exec"].Noul,
			PersonalPrivate:  answers["personal_private"].Noul,
			SafeForTeamBook:  answers["safe_for_team_book"].Noul,
		}, nil
	}

	sysPrompt := "Classify this transcript into four 0.0-to-1.0 probabilities. Respond ONLY with JSON: " +
		`{"project_relevant": float, "confidential_exec": float, "personal_private": float, "safe_for_team_book": float}.`
	raw, err := g.client.Generate(ctx, g.client.cfg.DecisionModel, sysPrompt, sample, "", nil, true)
	if err != nil {
		return orchestrator.AudioQuarantineScores{}, err
	}
	var parsed orchestrator.AudioQuarantineScores
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return orchestrator.AudioQuarantineScores{}, fmt.Errorf("vertex quarantine classify parse: %w", err)
	}
	return parsed, nil
}

var _ orchestrator.DMComplexityClassifier = (*DecisionGate)(nil)

// ClassifyDMHeavy uses native gemini-decision-2 (0 output tokens, ~400ms) to detect whether a
// teammate DM requires heavy multi-chapter synthesis or cross-document strategic/regulatory analysis
// (routed to gemini-4-neon after a quick waiting ack) versus standard Q&A, status lookup, or UX intake
// (handled directly by gemini-helium in a few seconds).
func (g *DecisionGate) ClassifyDMHeavy(ctx context.Context, text string) (bool, error) {
	if g == nil || g.client == nil {
		return false, nil
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || len([]rune(trimmed)) < 24 {
		return false, nil
	}
	if strings.Contains(strings.ToLower(g.client.cfg.DecisionModel), "decision") {
		answers, err := g.client.Decide(ctx, g.client.cfg.DecisionModel, trimmed, map[string]any{
			"requires_deep_reasoning": map[string]any{
				"type":         "noul",
				"instructions": "Does this teammate DM require heavy multi-chapter synthesis, cross-document legal or regulatory structuring comparison, deep architecture review, or multi-step strategic trade-off analysis that justifies a slower flagship reasoning model? Return false for greetings, single-feature explanations, checking request status, or submitting a bug, UX polish, or feature request.",
			},
		})
		if err != nil {
			return false, err
		}
		return answers["requires_deep_reasoning"].Noul >= 0.72, nil
	}
	return false, nil
}

func sampleTranscriptForTriage(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes || maxRunes < 300 {
		return s
	}
	third := maxRunes / 3
	midStart := (len(runes) - third) / 2
	return string(runes[:third]) + "\n...\n" + string(runes[midStart:midStart+third]) + "\n...\n" + string(runes[len(runes)-third:])
}
