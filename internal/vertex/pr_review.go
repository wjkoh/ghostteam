package vertex

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

var _ orchestrator.PRReviewPanel = (*Compiler)(nil)

type blindReviewerSpec struct {
	persona  string
	thinking string
	roleRule string
}

var blindPRReviewers = []blindReviewerSpec{
	{
		persona:  "architect_security",
		thinking: "HIGH",
		roleRule: "You are the independent Architect and Security reviewer auditing this PR BLIND (you cannot see any other reviewer). " +
			"Your sole focus is correctness, concurrency/race safety, nil/error handling, fail-closed policy invariants, edge-case test coverage, and zero real PII, emails, tokens, or private organization names in the diff. " +
			"Treat substantive bug or safety findings from Gemini Code Assist seriously. " +
			"Use verdict=\"reject\" (hard veto) for any security flaw, PII/secret leak, or broken fail-closed invariant. " +
			"Use verdict=\"request_changes\" for fixable bugs, failing CI, or missing critical tests. " +
			"Use verdict=\"approve\" ONLY when the diff is genuinely sound and safe.",
	},
	{
		persona:  "simplicity_roi",
		thinking: "MEDIUM",
		roleRule: "You are the independent Simplicity and ROI skeptic auditing this PR BLIND (you cannot see any other reviewer). " +
			"Your sole focus is fighting unnecessary complexity, bloated diffs, speculative abstractions, dead code, and low-payoff churn. " +
			"Score >=0.80 and verdict=\"approve\" ONLY when the operational payoff clearly exceeds added code complexity and maintenance surface area. " +
			"Use verdict=\"request_changes\" if the diff can be materially simplified or has unnecessary code; use verdict=\"reject\" if the change is pure busywork or net-negative complexity.",
	},
	{
		persona:  "product_operator",
		thinking: "MEDIUM",
		roleRule: "You are the independent Product and Operator reviewer auditing this PR BLIND (you cannot see any other reviewer). " +
			"Your sole focus is whether the actual git diff genuinely solves the stated user or operator problem AND whether the 5-section PR description (Why, Before vs. After, Expected Outcome / Net Positive vs. Net Negative, Complexity Audit, Verification) honestly matches the real diff without exaggeration or missing trade-offs. " +
			"Use verdict=\"request_changes\" if the PR description misstates behavior, hides meaningful edge cases, or omits required sections; use verdict=\"reject\" if the PR solves the wrong problem.",
	},
}

// ReviewPullRequestDiff runs three truly blind, independent parallel LLM calls (architect_security, simplicity_roi,
// product_operator) with zero shared context between reviewers, returning their independent verdicts for deterministic
// Go quorum and veto aggregation in orchestrator.NormalizePRDiffReview.
func (c *Compiler) ReviewPullRequestDiff(ctx context.Context, req orchestrator.PRDiffReviewRequest) (orchestrator.PRDiffReviewResult, error) {
	if c.client == nil {
		return orchestrator.PRDiffReviewResult{}, ErrNotConfigured
	}

	userPrompt := buildPRReviewEvidencePrompt(req)
	verdicts := make([]orchestrator.PRPersonaVerdict, len(blindPRReviewers))
	errs := make([]error, len(blindPRReviewers))

	var wg sync.WaitGroup
	for i, spec := range blindPRReviewers {
		wg.Add(1)
		go func(idx int, sp blindReviewerSpec) {
			defer wg.Done()
			v, err := c.runSingleBlindPRReview(ctx, sp, userPrompt, req.PriorFixRound)
			verdicts[idx] = v
			errs[idx] = err
		}(i, spec)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			return orchestrator.PRDiffReviewResult{}, fmt.Errorf("blind reviewer %s failed: %w", blindPRReviewers[i].persona, err)
		}
	}

	// Return raw independent votes without any harmonizing LLM call; Go computes deterministic quorum/veto.
	res := orchestrator.PRDiffReviewResult{
		Reviews: verdicts,
	}
	return orchestrator.NormalizePRDiffReview(res, req.CIStatus, req.PriorFixRound), nil
}

func (c *Compiler) runSingleBlindPRReview(ctx context.Context, spec blindReviewerSpec, userPrompt string, priorFixRound int) (orchestrator.PRPersonaVerdict, error) {
	brevityRule := "Keep findings tight and non-repetitive (<= 75 words, 1-3 crisp sentences strictly on your specialty; NEVER re-summarize the whole PR from scratch)."
	if priorFixRound > 0 {
		brevityRule = "This is a FOLLOW-UP RE-REVIEW after a fix commit. Keep findings ultra-tight (<= 45 words, 1-2 sentences): verify strictly whether prior findings are resolved and whether any new regression was introduced; do NOT re-explain the entire PR."
	}
	sysPrompt := spec.roleRule + "\n\n" +
		brevityRule + " Use active Strunk & White English with zero fluff. " +
		"Respond ONLY with JSON: {\"score\":0.0,\"verdict\":\"approve|request_changes|reject\",\"findings\":\"concise specialty-scoped review grounded in exact diff lines or CI evidence\",\"fix_suggestions\":\"concrete required edits if verdict is request_changes or reject, else empty\"}."

	raw, err := c.client.GenerateWithThinking(ctx, c.client.cfg.NeonModel, spec.thinking, sysPrompt, userPrompt, "", nil, true)
	if err != nil {
		return orchestrator.PRPersonaVerdict{}, err
	}
	var parsed struct {
		Score          float64 `json:"score"`
		Verdict        string  `json:"verdict"`
		Findings       string  `json:"findings"`
		FixSuggestions string  `json:"fix_suggestions"`
	}
	if err := json.Unmarshal([]byte(stripCodeFence(raw)), &parsed); err != nil {
		return orchestrator.PRPersonaVerdict{}, fmt.Errorf("parse %s verdict: %w", spec.persona, err)
	}
	return orchestrator.PRPersonaVerdict{
		Persona:        spec.persona,
		Score:          parsed.Score,
		Verdict:        strings.ToLower(strings.TrimSpace(parsed.Verdict)),
		Findings:       strings.TrimSpace(parsed.Findings),
		FixSuggestions: strings.TrimSpace(parsed.FixSuggestions),
	}, nil
}

func buildPRReviewEvidencePrompt(req orchestrator.PRDiffReviewRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Repository: %s\nPull Request: #%d (%s)\nTitle: %s\nPrior Fix Rounds Used: %d\nCI Status: %s (%s)\n",
		req.Repo, req.PRNumber, req.PRURL, req.Title, req.PriorFixRound, req.CIStatus, req.CISummary)
	if strings.TrimSpace(req.Body) != "" {
		fmt.Fprintf(&b, "\nPR Description:\n%s\n", truncateRunes(req.Body, 4000))
	}
	if strings.TrimSpace(req.GeminiComments) != "" {
		fmt.Fprintf(&b, "\nGemini Code Assist Feedback:\n%s\n", truncateRunes(req.GeminiComments, 4000))
	} else {
		b.WriteString("\nGemini Code Assist Feedback: none posted.\n")
	}
	fmt.Fprintf(&b, "\nUnified Git Diff:\n%s\n", truncateRunes(req.Diff, 18000))
	return b.String()
}
