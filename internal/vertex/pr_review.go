package vertex

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

var _ orchestrator.PRReviewPanel = (*Compiler)(nil)

// ReviewPullRequestDiff runs an independent 3-persona code review panel (architect_security, simplicity_roi,
// product_operator) against the live git diff, 5-section PR body, GitHub Actions CI status, and Gemini Code Assist
// feedback before escalating a PR to the human reviewer.
func (c *Compiler) ReviewPullRequestDiff(ctx context.Context, req orchestrator.PRDiffReviewRequest) (orchestrator.PRDiffReviewResult, error) {
	if c.client == nil {
		return orchestrator.PRDiffReviewResult{}, ErrNotConfigured
	}
	sysPrompt := "You are an independent three-persona GitHub Pull Request review panel performing a strict pre-merge audit before notifying a busy human reviewer. " +
		"Evaluate the ACTUAL unified git diff, PR description quality, CI status, and any Gemini Code Assist feedback. Do NOT rubber-stamp bugs, missing tests, PII leaks, or over-engineered code. " +
		"Return verdicts for ALL THREE exact personas:\n" +
		"1) architect_security: Audit correctness, concurrency/race safety, fail-closed policy invariants, error handling, edge cases, and zero real PII or secrets in the diff. Use verdict=\"reject\" for any security/PII violation or unfixable design flaw; use verdict=\"request_changes\" for fixable bugs, missing tests, or valid Gemini Code Assist bug findings.\n" +
		"2) simplicity_roi: Audit diff size, maintainability, and complexity vs. payoff. Flag unnecessary abstractions or dead code. Score <0.80 if added complexity is not justified.\n" +
		"3) product_operator: Audit whether the PR solves the real operational/user problem and whether the PR description clearly explains Why, Before vs. After, Expected Outcome / Net Positive vs. Net Negative, and Complexity Audit.\n" +
		"Rules:\n" +
		"- If CI status is \"failure\", do NOT recommend approve; return decision=\"request_fix\" (or \"reject\" if prior_fix_round >= 1) with concrete fix_instructions.\n" +
		"- Treat substantive bug or safety findings from Gemini Code Assist seriously; address them in findings and fix_instructions.\n" +
		"- Write concise, active Strunk & White English in summary, findings, and fix_instructions.\n" +
		"Respond ONLY with JSON: {\"reviews\":[{\"persona\":\"architect_security\",\"score\":0.0,\"verdict\":\"approve|request_changes|reject\",\"findings\":\"string\"}],\"decision\":\"recommend_approve|request_fix|reject\",\"summary\":\"1-2 sentence verdict\",\"fix_instructions\":\"exact concrete edits if decision is request_fix, else empty\"}."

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

	raw, err := c.client.GenerateWithThinking(ctx, c.client.cfg.NeonModel, "MEDIUM", sysPrompt, b.String(), "", nil, true)
	if err != nil {
		return orchestrator.PRDiffReviewResult{}, err
	}
	var res orchestrator.PRDiffReviewResult
	if err := json.Unmarshal([]byte(stripCodeFence(raw)), &res); err != nil {
		return orchestrator.PRDiffReviewResult{}, fmt.Errorf("vertex pr diff review parse: %w", err)
	}
	return res, nil
}
