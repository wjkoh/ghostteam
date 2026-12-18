package vertex

import (
	"context"
	"fmt"
	"strings"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/persona"
)

var (
	_ persona.Caller                    = (*Client)(nil)
	_ orchestrator.EditorialReviewPanel = (*Compiler)(nil)
)

// InvokePersona executes one isolated single-shot persona call with explicit operation tagging
// so llm_usage_daily attributes exact tokens, latency, errors, and USD spend per persona.
func (c *Client) InvokePersona(ctx context.Context, req persona.InvokeRequest) (string, error) {
	if c == nil {
		return "", ErrNotConfigured
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = c.cfg.NeonModel
	}
	taggedCtx := WithOperation(ctx, req.Operation)
	return c.GenerateWithThinking(taggedCtx, model, req.ThinkingLevel, req.SystemPrompt, req.UserPrompt, "", nil, req.JSONMode)
}

func (c *Compiler) personaRunner() *persona.Runner {
	return persona.NewRunner(c.client)
}

// AuditBookDraft runs two genuinely blind, isolated parallel editorial personas against tailored
// evidence slices: fact_confidentiality (HIGH thinking against raw transcript) and editor_continuity
// (MEDIUM thinking against STYLE_GUIDE, TOC, and live chapter context).
func (c *Compiler) AuditBookDraft(ctx context.Context, req orchestrator.BookAuditRequest) (persona.Outcome, error) {
	if c.client == nil {
		return persona.Outcome{}, ErrNotConfigured
	}

	brevityRule := "Keep findings tight and concrete (<= 75 words, 1-3 crisp sentences strictly on your specialty)."
	if req.PriorFixRound > 0 {
		brevityRule = "This is a FOLLOW-UP RE-AUDIT after a bounded Writer revision pass. Keep findings ultra-tight (<= 45 words): verify strictly whether prior findings are resolved and no regression was introduced."
	}
	jsonContract := " Use active Strunk & White English with zero fluff. Respond ONLY with JSON: " +
		`{"score":0.0,"verdict":"approve|request_changes|reject","findings":"concise specialty-scoped audit","fix_suggestions":"concrete required edits if verdict is request_changes or reject, else empty"}.`

	specs := []persona.Spec{
		{
			ID:            "fact_confidentiality",
			DisplayName:   "Fact and Confidentiality",
			Operation:     "persona:book:fact_confidentiality",
			ThinkingLevel: "HIGH",
			Blocking:      true,
			HardVetoCap:   true,
			SystemPrompt: "You are the independent Fact and Confidentiality Auditor auditing a Master Book draft BLIND (you cannot see any other reviewer). " +
				"Your sole focus is factual fidelity against the raw source material, exact dates (flagging ambiguous relative timing phrases like 'this year' when a calendar year or column heading should be explicit), numbers, percentages, attributions, third-party confidentiality boundaries, and preserving teammate disagreements instead of silently overwriting either side. " +
				"Use verdict=\"reject\" (hard veto) if the draft invents unsupported figures, leaks confidential third-party client balance sheets or private personal identifiers that belong in a sanitized Reference Stub, or silently overwrites an unresolved strategic conflict. " +
				"Use verdict=\"request_changes\" ONLY for material factual, date, numerical, attribution, or confidentiality errors. Do NOT use request_changes for minor wording compressions or stylistic phrasing preferences when the underlying fact is already stated accurately elsewhere in the draft. " +
				"Use verdict=\"approve\" when claims are grounded and confidentiality boundaries hold.\n\n" +
				brevityRule + jsonContract,
			BuildEvidence: func(string) string {
				return buildBookFactEvidence(req)
			},
		},
		{
			ID:            "editor_continuity",
			DisplayName:   "Editor and Continuity",
			Operation:     "persona:book:editor_continuity",
			ThinkingLevel: "MEDIUM",
			Blocking:      true,
			HardVetoCap:   false,
			SystemPrompt: "You are the independent Editor and Continuity Critic auditing a Master Book draft BLIND (you cannot see any other reviewer). " +
				"Your sole focus is STYLE_GUIDE compliance, Strunk & White active prose, table discipline over nested bullet walls, consistent proper-noun spelling and casing with Existing Target Chapter Excerpt, zero inline parentheses or em dashes or scare quotes or backticks around prose/numbers/names, proper escaping of literal dollar signs as \\$, valid /chapters/<slug> cross-links, and clean chapter placement without stacking redundant call addenda. " +
				"Use verdict=\"request_changes\" for clear style violations, duplicate addenda, or broken placement. " +
				"Use verdict=\"approve\" when the draft meets publication standards.\n\n" +
				brevityRule + jsonContract,
			BuildEvidence: func(string) string {
				return buildBookStyleEvidence(req)
			},
		},
	}

	policy := persona.QuorumPolicy{
		MinPassScore:      0.80,
		MaxFixRounds:      1,
		PriorFixRounds:    req.PriorFixRound,
		AllowMajorityPass: false, // Both blocking editorial auditors must approve.
	}
	return c.personaRunner().Evaluate(ctx, specs, "", policy)
}

func buildBookFactEvidence(req orchestrator.BookAuditRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Mode: %s\nTarget chapter slug: %s\nTitle: %s\nRisk: %s\nPrior fix rounds: %d\n",
		strings.TrimSpace(req.Mode), strings.TrimSpace(req.Slug), strings.TrimSpace(req.Title), strings.TrimSpace(req.Risk), req.PriorFixRound)
	if strings.TrimSpace(req.EventDate) != "" {
		fmt.Fprintf(&b, "Exact event date: %s\n", strings.TrimSpace(req.EventDate))
	}
	if len(req.Participants) > 0 {
		fmt.Fprintf(&b, "Participants: %s\n", strings.Join(req.Participants, ", "))
	}
	if strings.TrimSpace(req.Summary) != "" {
		fmt.Fprintf(&b, "Editorial intent: %s\n", strings.TrimSpace(req.Summary))
	}
	fmt.Fprintf(&b, "\nDrafted Markdown to Audit:\n%s\n", truncateRunes(strings.TrimSpace(req.DraftMarkdown), 18000))
	fmt.Fprintf(&b, "\nVerified Raw Source Material:\n%s\n", truncateRunes(strings.TrimSpace(req.RawContent), 80000))
	return b.String()
}

func buildBookStyleEvidence(req orchestrator.BookAuditRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Mode: %s\nTarget chapter slug: %s\nTitle: %s\nRisk: %s\nPrior fix rounds: %d\n",
		strings.TrimSpace(req.Mode), strings.TrimSpace(req.Slug), strings.TrimSpace(req.Title), strings.TrimSpace(req.Risk), req.PriorFixRound)
	if strings.TrimSpace(req.Summary) != "" {
		fmt.Fprintf(&b, "Editorial intent: %s\n", strings.TrimSpace(req.Summary))
	}
	if strings.TrimSpace(req.StyleGuide) != "" {
		fmt.Fprintf(&b, "\nMaster Book STYLE_GUIDE:\n%s\n", truncateRunes(strings.TrimSpace(req.StyleGuide), 6000))
	}
	if strings.TrimSpace(req.BookTOC) != "" {
		fmt.Fprintf(&b, "\nMaster Book Table of Contents:\n%s\n", truncateRunes(strings.TrimSpace(req.BookTOC), 3500))
	}
	if strings.TrimSpace(req.RecentBriefing) != "" {
		fmt.Fprintf(&b, "\nMost Recent Appendix G Briefing:\n%s\n", truncateRunes(strings.TrimSpace(req.RecentBriefing), 3500))
	}
	if strings.TrimSpace(req.ExistingChapter) != "" {
		fmt.Fprintf(&b, "\nExisting Target Chapter Excerpt:\n%s\n", truncateRunes(strings.TrimSpace(req.ExistingChapter), 9000))
	}
	if strings.TrimSpace(req.OldText) != "" {
		fmt.Fprintf(&b, "\nReplaced Old Text Block:\n%s\n", truncateRunes(strings.TrimSpace(req.OldText), 4000))
	}
	fmt.Fprintf(&b, "\nDrafted Markdown to Audit:\n%s\n", truncateRunes(strings.TrimSpace(req.DraftMarkdown), 18000))
	return b.String()
}
