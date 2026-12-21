package persona

import (
	"fmt"
	"strings"
)

const (
	defaultMinPassScore   = 0.80
	defaultMildDissentMin = 0.65
)

// EvaluateQuorum computes deterministic server-side quorum and veto outcomes directly in Go
// from blind independent votes with zero harmonizing LLM calls.
func EvaluateQuorum(specs []Spec, votes []Vote, policy QuorumPolicy) Outcome {
	minPass := policy.MinPassScore
	if minPass <= 0 {
		minPass = defaultMinPassScore
	}
	mildMin := policy.MildDissentMin
	if mildMin <= 0 {
		mildMin = defaultMildDissentMin
	}

	total := len(votes)
	out := Outcome{
		TotalCount: total,
		Votes:      make([]Vote, total),
	}
	if total == 0 {
		out.Decision = DecisionReject
		out.HardVetoed = true
		out.QuorumLabel = "0-of-0 Approved: Missing Reviews"
		out.Summary = "Missing blind persona verdicts."
		return out
	}

	specByID := make(map[string]Spec, len(specs))
	for _, sp := range specs {
		specByID[strings.ToLower(strings.TrimSpace(sp.ID))] = sp
	}

	minS := 1.0
	var sum float64
	approveCount := 0
	hardVeto := false
	blockingFailed := false
	blockingName := ""
	minDissentScore := 1.0
	var dissentNotes []string
	var fixItems []string

	for i := range votes {
		v := votes[i]
		if v.Score < 0 {
			v.Score = 0
		}
		if v.Score > 1 {
			v.Score = 1
		}
		if v.Score < minS {
			minS = v.Score
		}
		sum += v.Score

		sp, hasSpec := specByID[strings.ToLower(strings.TrimSpace(v.PersonaID))]
		if v.DisplayName == "" && hasSpec {
			v.DisplayName = displayNameOrID(sp)
		}
		if v.DisplayName == "" {
			v.DisplayName = strings.TrimSpace(v.PersonaID)
		}

		v.Verdict = strings.ToLower(strings.TrimSpace(v.Verdict))
		if v.Veto {
			v.Verdict = "reject"
		}
		switch v.Verdict {
		case "reject":
			if !hasSpec || sp.HardVetoCap {
				hardVeto = true
			}
			v.Veto = true
		case "request_changes":
		case "approve":
			if v.Score < minPass {
				// Score below approval bar deterministically overrides a casual approve label.
				v.Verdict = "request_changes"
			}
		default:
			v.Verdict = "request_changes"
		}

		if v.NeedsHumanDecision {
			out.NeedsHumanDecision = true
			if out.DecisionQuestion == "" && strings.TrimSpace(v.DecisionQuestion) != "" {
				out.DecisionQuestion = strings.TrimSpace(v.DecisionQuestion)
			}
			if len(out.DecisionOptions) == 0 && len(v.DecisionOptions) > 0 {
				out.DecisionOptions = append([]string(nil), v.DecisionOptions...)
			}
		}

		if v.Verdict == "approve" && v.Score >= minPass {
			approveCount++
		} else {
			if hasSpec && sp.Blocking {
				blockingFailed = true
				if blockingName == "" {
					blockingName = blockLabelForPersona(sp)
				}
			}
			if v.Score < minDissentScore {
				minDissentScore = v.Score
			}
			dissentNotes = append(dissentNotes, fmt.Sprintf("%s %.2f %s: %s", v.PersonaID, v.Score, v.Verdict, truncateRunes(strings.TrimSpace(v.Findings), 180)))
			fixNote := strings.TrimSpace(v.FixSuggestions)
			if fixNote == "" {
				fixNote = strings.TrimSpace(v.Findings)
			}
			if fixNote != "" {
				fixItems = append(fixItems, fmt.Sprintf("- [%s] %s", v.PersonaID, fixNote))
			}
		}
		out.Votes[i] = v
	}

	out.MinScore = minS
	out.AvgScore = sum / float64(total)
	out.ApproveCount = approveCount
	out.HardVetoed = hardVeto
	out.BlockingFailed = blockingFailed
	out.DissentSummary = strings.Join(dissentNotes, "; ")
	if len(fixItems) > 0 {
		out.FixInstructions = strings.Join(fixItems, "\n")
	}

	// 1. Hard veto immediately rejects regardless of peer scores or fix budget.
	if hardVeto {
		out.Decision = DecisionReject
		out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Hard Veto", approveCount, total)
		out.Summary = fmt.Sprintf("Hard veto triggered during blind review: %s", truncateRunes(out.DissentSummary, 220))
		return out
	}

	// 2. Strategic or product trade-off requiring human direction routes to DecisionEscalate.
	if out.NeedsHumanDecision && out.DecisionQuestion != "" {
		out.Decision = DecisionEscalate
		out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Human Decision Required", approveCount, total)
		out.Summary = fmt.Sprintf("Human decision required before proceeding: %s", truncateRunes(out.DecisionQuestion, 200))
		return out
	}

	// 3. External blocker (e.g. CI failed), blocking persona non-approval, or below majority quorum.
	majorityMin := (total / 2) + 1
	avgTooLow := policy.MinAvgScore > 0 && out.AvgScore < policy.MinAvgScore
	if policy.ExternalBlocker || blockingFailed || approveCount < majorityMin || (avgTooLow && !policy.AllowMajorityPass) {
		if policy.PriorFixRounds >= policy.MaxFixRounds {
			out.Decision = DecisionReject
			if policy.MaxFixRounds > 0 {
				out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Rejected After Fix Rounds", approveCount, total)
			} else if blockingFailed {
				out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: %s", approveCount, total, blockingName)
			} else if avgTooLow {
				out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Below Average Bar", approveCount, total)
			} else {
				out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Below Quorum", approveCount, total)
			}
		} else {
			out.Decision = DecisionRequestFix
			if policy.ExternalBlocker {
				lbl := strings.TrimSpace(policy.ExternalBlockName)
				if lbl == "" {
					lbl = "External Blocker"
				}
				out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: %s, Auto-Fix", approveCount, total, lbl)
			} else if blockingFailed {
				out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: %s, Auto-Fix", approveCount, total, blockingName)
			} else {
				out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Below Quorum, Auto-Fix", approveCount, total)
			}
		}
		if policy.ExternalBlocker {
			lbl := strings.TrimSpace(policy.ExternalBlockName)
			if lbl == "" {
				lbl = "External check failed"
			}
			out.Summary = fmt.Sprintf("%s with %d-of-%d blind approvals.", lbl, approveCount, total)
		} else {
			out.Summary = fmt.Sprintf("%s: %s", out.QuorumLabel, truncateRunes(out.DissentSummary, 220))
		}
		return out
	}

	// 4. Partial approval (majority approved, blocking roles approved, no external blocker).
	if approveCount < total {
		if !policy.AllowMajorityPass {
			if policy.PriorFixRounds < policy.MaxFixRounds {
				out.Decision = DecisionRequestFix
				out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Unanimity Required, Auto-Fix", approveCount, total)
			} else {
				out.Decision = DecisionReject
				out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Unanimity Not Reached", approveCount, total)
			}
			out.Summary = fmt.Sprintf("%s: %s", out.QuorumLabel, truncateRunes(out.DissentSummary, 220))
			return out
		}
		if minDissentScore < mildMin {
			if policy.PriorFixRounds < policy.MaxFixRounds {
				out.Decision = DecisionRequestFix
				out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Severe Dissent, Auto-Fix", approveCount, total)
				out.Summary = fmt.Sprintf("%d-of-%d approved, but dissenting reviewer raised a severe concern at %.2f: %s", approveCount, total, minDissentScore, truncateRunes(out.DissentSummary, 200))
			} else {
				out.Decision = DecisionReject
				out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Severe Dissent Unresolved", approveCount, total)
				out.Summary = fmt.Sprintf("%d-of-%d approved, but severe dissenting concern at %.2f remained unresolved after %d fix rounds: %s", approveCount, total, minDissentScore, policy.PriorFixRounds, truncateRunes(out.DissentSummary, 200))
			}
			return out
		}
		if avgTooLow {
			if policy.PriorFixRounds < policy.MaxFixRounds {
				out.Decision = DecisionRequestFix
				out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Below Average Bar, Auto-Fix", approveCount, total)
			} else {
				out.Decision = DecisionReject
				out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Below Average Bar", approveCount, total)
			}
			out.Summary = fmt.Sprintf("Average score %.2f is below %.2f floor.", out.AvgScore, policy.MinAvgScore)
			return out
		}
		out.Decision = DecisionApprove
		out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved with Dissent", approveCount, total)
		out.Summary = fmt.Sprintf("Blocking reviewers and majority approved %d-of-%d with one non-blocking dissent: %s", approveCount, total, truncateRunes(out.DissentSummary, 200))
		return out
	}

	// 5. Unanimous approval; verify optional average bar.
	if avgTooLow {
		if policy.PriorFixRounds < policy.MaxFixRounds {
			out.Decision = DecisionRequestFix
			out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Below Average Bar, Auto-Fix", approveCount, total)
		} else {
			out.Decision = DecisionReject
			out.QuorumLabel = fmt.Sprintf("%d-of-%d Approved: Below Average Bar", approveCount, total)
		}
		out.Summary = fmt.Sprintf("Average score %.2f is below %.2f floor.", out.AvgScore, policy.MinAvgScore)
		return out
	}

	out.Decision = DecisionApprove
	out.QuorumLabel = fmt.Sprintf("%d-of-%d Unanimous Approve", approveCount, total)
	out.Summary = fmt.Sprintf("All %d blind reviewers approved independently, min %.2f, avg %.2f.", total, out.MinScore, out.AvgScore)
	return out
}

func blockLabelForPersona(sp Spec) string {
	switch strings.ToLower(strings.TrimSpace(sp.ID)) {
	case "architect_security":
		return "Security Blocked"
	case "fact_confidentiality":
		return "Fact Audit Blocked"
	case "editor_continuity":
		return "Editorial Audit Blocked"
	default:
		if dn := strings.TrimSpace(sp.DisplayName); dn != "" {
			return dn + " Blocked"
		}
		return "Blocking Reviewer Failed"
	}
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
