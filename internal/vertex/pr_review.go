package vertex

import (
	"context"
	"fmt"
	"strings"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/persona"
)

var _ orchestrator.PRReviewPanel = (*Compiler)(nil)

type blindReviewerSpec struct {
	persona     string
	displayName string
	thinking    string
	blocking    bool
	roleRule    string
}

var blindPRReviewers = []blindReviewerSpec{
	{
		persona:     "architect_security",
		displayName: "Architect and Security",
		thinking:    "HIGH",
		blocking:    true,
		roleRule: "You are the independent Architect and Security reviewer auditing this PR BLIND (you cannot see any other reviewer). " +
			"Your sole focus is correctness, concurrency/race safety, nil/error handling, fail-closed policy invariants, edge-case test coverage, and zero real PII, emails, tokens, or private organization names in the diff. " +
			"Treat substantive bug or safety findings from Gemini Code Assist seriously. " +
			"Use verdict=\"reject\" (hard veto) for any security flaw, PII/secret leak, or broken fail-closed invariant. " +
			"Use verdict=\"request_changes\" for fixable bugs, failing CI, or missing critical tests. " +
			"Use verdict=\"approve\" ONLY when the diff is genuinely sound and safe.",
	},
	{
		persona:     "simplicity_roi",
		displayName: "Simplicity and ROI",
		thinking:    "MEDIUM",
		blocking:    false,
		roleRule: "You are the independent Simplicity and ROI skeptic auditing this PR BLIND (you cannot see any other reviewer). " +
			"Your sole focus is fighting unnecessary complexity, bloated diffs, speculative abstractions, dead code, and low-payoff churn. " +
			"Score >=0.80 and verdict=\"approve\" ONLY when the operational payoff clearly exceeds added code complexity and maintenance surface area. " +
			"Use verdict=\"request_changes\" if the diff can be materially simplified or has unnecessary code; use verdict=\"reject\" if the change is pure busywork or net-negative complexity.",
	},
	{
		persona:     "product_operator",
		displayName: "Product and Operator",
		thinking:    "MEDIUM",
		blocking:    false,
		roleRule: "You are the independent Product and Operator reviewer auditing this PR BLIND (you cannot see any other reviewer). " +
			"Your sole focus is whether the actual git diff genuinely solves the stated user or operator problem AND whether the 5-section PR description (Why, Before and After, Impact and Trade-Offs, Complexity Audit, Verification) honestly matches the real diff without exaggeration or missing trade-offs. " +
			"Use verdict=\"request_changes\" if the PR description misstates behavior, hides meaningful edge cases, or omits required sections; use verdict=\"reject\" if the PR solves the wrong problem.",
	},
}

// ReviewPullRequestDiff runs three truly blind, independent parallel LLM calls via internal/persona.Runner
// with zero shared context between reviewers, returning their independent verdicts and deterministic Go quorum.
func (c *Compiler) ReviewPullRequestDiff(ctx context.Context, req orchestrator.PRDiffReviewRequest) (orchestrator.PRDiffReviewResult, error) {
	if c.client == nil {
		return orchestrator.PRDiffReviewResult{}, ErrNotConfigured
	}

	userPrompt := buildPRReviewEvidencePrompt(req)
	brevityRule := "Keep findings tight and non-repetitive (<= 75 words, 1-3 crisp sentences strictly on your specialty; NEVER re-summarize the whole PR from scratch)."
	if req.PriorFixRound > 0 {
		brevityRule = "This is a FOLLOW-UP RE-REVIEW after a fix commit. Keep findings ultra-tight (<= 45 words, 1-2 sentences): verify strictly whether prior findings are resolved and whether any new regression was introduced; do NOT re-explain the entire PR."
	}
	jsonContract := " Use active Strunk & White English with zero fluff. " +
		`Respond ONLY with JSON: {"score":0.0,"verdict":"approve|request_changes|reject","findings":"concise specialty-scoped review grounded in exact diff lines or CI evidence","fix_suggestions":"concrete required edits if verdict is request_changes or reject, else empty"}.`

	specs := make([]persona.Spec, len(blindPRReviewers))
	for i, sp := range blindPRReviewers {
		specs[i] = persona.Spec{
			ID:            sp.persona,
			DisplayName:   sp.displayName,
			Operation:     "persona:pr:" + sp.persona,
			ThinkingLevel: sp.thinking,
			Blocking:      sp.blocking,
			HardVetoCap:   true,
			SystemPrompt:  sp.roleRule + "\n\n" + brevityRule + jsonContract,
		}
	}

	policy := persona.QuorumPolicy{
		MinPassScore:      0.80,
		MildDissentMin:    0.65,
		MaxFixRounds:      2,
		PriorFixRounds:    req.PriorFixRound,
		AllowMajorityPass: true,
		ExternalBlocker:   strings.EqualFold(strings.TrimSpace(req.CIStatus), "failure"),
		ExternalBlockName: "CI Failed",
	}

	outcome, err := c.personaRunner().Evaluate(ctx, specs, userPrompt, policy)
	if err != nil {
		return orchestrator.PRDiffReviewResult{}, err
	}

	verdicts := make([]orchestrator.PRPersonaVerdict, len(outcome.Votes))
	for i, v := range outcome.Votes {
		verdicts[i] = orchestrator.PRPersonaVerdict{
			Persona:        v.PersonaID,
			Score:          v.Score,
			Verdict:        v.Verdict,
			Findings:       v.Findings,
			FixSuggestions: v.FixSuggestions,
		}
	}
	res := orchestrator.PRDiffReviewResult{
		Reviews: verdicts,
	}
	return orchestrator.NormalizePRDiffReview(res, req.CIStatus, req.PriorFixRound), nil
}

func isGeneratedDiffPath(path string) bool {
	p := strings.ToLower(strings.TrimSpace(path))
	switch {
	case strings.HasSuffix(p, ".pb.go"),
		strings.HasSuffix(p, ".connect.go"),
		strings.HasSuffix(p, "_connect.go"),
		strings.HasSuffix(p, ".min.js"),
		strings.HasSuffix(p, ".min.css"),
		strings.HasSuffix(p, "/go.sum"), p == "go.sum",
		strings.HasSuffix(p, "/flake.lock"), p == "flake.lock",
		strings.HasSuffix(p, "/package-lock.json"), p == "package-lock.json",
		strings.HasSuffix(p, "/pnpm-lock.yaml"), p == "pnpm-lock.yaml",
		strings.HasSuffix(p, "/yarn.lock"), p == "yarn.lock":
		return true
	default:
		return false
	}
}

// filterGeneratedDiffSections omits bulky generated files (such as protobuf stubs and lockfiles)
// from unified PR diffs while preserving a 1-line line-delta summary so blind reviewers spend
// their context budget on handwritten code rather than truncating inside generated files.
func filterGeneratedDiffSections(rawDiff string) string {
	if !strings.Contains(rawDiff, "diff --git ") {
		return rawDiff
	}
	parts := strings.Split(rawDiff, "diff --git ")
	var handWritten strings.Builder
	var omitted []string
	if prefix := strings.TrimSpace(parts[0]); prefix != "" {
		handWritten.WriteString(prefix)
		handWritten.WriteByte('\n')
	}
	for _, sec := range parts[1:] {
		firstLine, _, _ := strings.Cut(sec, "\n")
		fields := strings.Fields(firstLine)
		filePath := ""
		if len(fields) >= 2 {
			filePath = strings.TrimPrefix(fields[1], "b/")
		}
		if isGeneratedDiffPath(filePath) {
			adds, dels := 0, 0
			for _, ln := range strings.Split(sec, "\n") {
				if strings.HasPrefix(ln, "+") && !strings.HasPrefix(ln, "+++") {
					adds++
				} else if strings.HasPrefix(ln, "-") && !strings.HasPrefix(ln, "---") {
					dels++
				}
			}
			omitted = append(omitted, fmt.Sprintf("- %s (+%d/-%d generated lines omitted)", filePath, adds, dels))
			continue
		}
		handWritten.WriteString("diff --git ")
		handWritten.WriteString(sec)
	}
	if len(omitted) == 0 {
		return rawDiff
	}
	var out strings.Builder
	out.WriteString("Generated files omitted from diff:\n")
	out.WriteString(strings.Join(omitted, "\n"))
	out.WriteString("\n\n")
	out.WriteString(handWritten.String())
	return out.String()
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
	fmt.Fprintf(&b, "\nUnified Git Diff:\n%s\n", truncateRunes(filterGeneratedDiffSections(req.Diff), 48000))
	return b.String()
}
