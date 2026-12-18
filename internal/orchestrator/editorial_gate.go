package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/persona"
	"github.com/wjkoh/ghostteam/internal/store"
)

const editorialGateMinRunesForLowRisk = 600

func (o *Orchestrator) editorialReviewPanel() EditorialReviewPanel {
	if o.editorialReviewer != nil {
		return o.editorialReviewer
	}
	if p, ok := o.compiler.(EditorialReviewPanel); ok {
		return p
	}
	return nil
}

// shouldRunEditorialGate selectively enables the 2-persona blind editorial gate for high-impact
// Master Book mutations while letting small low-risk patches take the fast path.
func shouldRunEditorialGate(mode, risk, draftMD string, hasConflictOrSensitive bool) bool {
	if strings.EqualFold(strings.TrimSpace(mode), "new_chapter") {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(risk), "high") {
		return true
	}
	if hasConflictOrSensitive {
		return true
	}
	return utf8.RuneCountInString(strings.TrimSpace(draftMD)) > editorialGateMinRunesForLowRisk
}

type editorialGateResult struct {
	DraftMarkdown string
	OldText       string
	Proceed       bool
	Halted        bool
	Queued        bool
}

type editorialRevisionFunc func(feedback string) (revisedMD string, revisedOldText string, ok bool)

// runEditorialGate executes the configured Blind Editorial Gate ("off", "shadow", or "enforce")
// with at most one bounded Writer revision pass and fail-closed Approval Inbox escalation.
func (o *Orchestrator) runEditorialGate(
	ctx context.Context,
	req BookAuditRequest,
	citation string,
	ticketID string,
	ownerUserID int64,
	reviseFn editorialRevisionFunc,
) editorialGateResult {
	res := editorialGateResult{
		DraftMarkdown: req.DraftMarkdown,
		OldText:       req.OldText,
		Proceed:       true,
	}
	gateMode := strings.ToLower(strings.TrimSpace(o.wl.EditorialPersonaGateMode))
	if gateMode == "" || gateMode == config.EditorialGateOff {
		return res
	}
	panel := o.editorialReviewPanel()
	if panel == nil {
		return res
	}

	outcome, err := panel.AuditBookDraft(ctx, req)
	if gateMode == config.EditorialGateShadow {
		if err != nil {
			o.log.Warn("editorial gate shadow audit failed", "slug", req.Slug, "mode", req.Mode, "err", err)
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				ActorID:    ownerUserID,
				TicketID:   ticketID,
				EventType:  "editorial_gate_shadow",
				BeforeText: fmt.Sprintf("%s (%s)", req.Slug, req.Mode),
				AfterText:  truncateRunes("Shadow audit error: "+err.Error(), 400),
				Decision:   "shadow_error",
			})
			return res
		}
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			ActorID:    ownerUserID,
			TicketID:   ticketID,
			EventType:  "editorial_gate_shadow",
			BeforeText: fmt.Sprintf("%s (%s)", req.Slug, req.Mode),
			AfterText:  formatEditorialAuditLog(outcome, 1),
			Decision:   "shadow_would_" + string(outcome.Decision),
		})
		return res
	}

	// Enforce mode: fail closed on persistent audit transport/parse error by preserving the draft in Approval Inbox.
	if err != nil {
		o.log.Warn("editorial gate audit error under enforce mode; escalating draft to approval inbox", "slug", req.Slug, "err", err)
		reason := fmt.Sprintf("Editorial blind audit unavailable after retry: %s", truncateRunes(err.Error(), 240))
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		queued := o.escalateEditorialHaltedDraft(saveCtx, req, citation, ticketID, ownerUserID, reason)
		_, _ = o.store.RecordTrajectory(saveCtx, store.Trajectory{
			ActorID:    ownerUserID,
			TicketID:   ticketID,
			EventType:  "editorial_gate_halted",
			BeforeText: fmt.Sprintf("%s (%s)", req.Slug, req.Mode),
			AfterText:  reason,
			Decision:   "halted:audit_error",
		})
		return editorialGateResult{Proceed: false, Halted: true, Queued: queued}
	}

	if outcome.Decision == persona.DecisionApprove {
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			ActorID:    ownerUserID,
			TicketID:   ticketID,
			EventType:  "editorial_gate_passed",
			BeforeText: fmt.Sprintf("%s (%s)", req.Slug, req.Mode),
			AfterText:  formatEditorialAuditLog(outcome, 1),
			Decision:   "passed:round_1",
		})
		return res
	}

	// Bounded 1-round revision pass when auditors request fixable edits (never on hard veto).
	if outcome.Decision == persona.DecisionRequestFix && reviseFn != nil {
		feedback := strings.TrimSpace(outcome.FixInstructions)
		if feedback == "" {
			feedback = strings.TrimSpace(outcome.DissentSummary)
		}
		if revisedMD, revisedOld, ok := reviseFn(feedback); ok && strings.TrimSpace(revisedMD) != "" {
			req2 := req
			req2.DraftMarkdown = revisedMD
			req2.OldText = revisedOld
			req2.PriorFixRound = 1

			outcome2, err2 := panel.AuditBookDraft(ctx, req2)
			if err2 != nil {
				reason := fmt.Sprintf("Editorial Round 2 audit unavailable after retry: %s", truncateRunes(err2.Error(), 240))
				saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				queued := o.escalateEditorialHaltedDraft(saveCtx, req2, citation, ticketID, ownerUserID, reason)
				_, _ = o.store.RecordTrajectory(saveCtx, store.Trajectory{
					ActorID:    ownerUserID,
					TicketID:   ticketID,
					EventType:  "editorial_gate_halted",
					BeforeText: fmt.Sprintf("%s (%s)", req.Slug, req.Mode),
					AfterText:  reason,
					Decision:   "halted:round_2_error",
				})
				return editorialGateResult{Proceed: false, Halted: true, Queued: queued}
			}
			if outcome2.Decision == persona.DecisionApprove ||
				(!outcome2.HardVetoed && !outcome2.NeedsHumanDecision && outcome2.MinScore >= 0.90) {
				decisionTag := "revised_and_passed:round_2"
				if outcome2.Decision != persona.DecisionApprove {
					decisionTag = "revised_and_passed:round_2_high_score"
				}
				_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
					ActorID:    ownerUserID,
					TicketID:   ticketID,
					EventType:  "editorial_gate_revised",
					BeforeText: fmt.Sprintf("%s (%s)", req.Slug, req.Mode),
					AfterText:  formatEditorialAuditLog(outcome2, 2),
					Decision:   decisionTag,
				})
				return editorialGateResult{
					DraftMarkdown: revisedMD,
					OldText:       revisedOld,
					Proceed:       true,
				}
			}
			outcome = outcome2
			req = req2
		}
	}

	// Hard veto or Round 2 still blocked -> halt live write, preserve draft + critiques in private_notes + Approval Inbox.
	reason := formatEditorialAuditLog(outcome, req.PriorFixRound+1)
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	queued := o.escalateEditorialHaltedDraft(saveCtx, req, citation, ticketID, ownerUserID, reason)
	_, _ = o.store.RecordTrajectory(saveCtx, store.Trajectory{
		ActorID:    ownerUserID,
		TicketID:   ticketID,
		EventType:  "editorial_gate_halted",
		BeforeText: fmt.Sprintf("%s (%s)", req.Slug, req.Mode),
		AfterText:  reason,
		Decision:   "halted:" + string(outcome.Decision),
	})
	return editorialGateResult{Proceed: false, Halted: true, Queued: queued}
}

func (o *Orchestrator) escalateEditorialHaltedDraft(
	ctx context.Context,
	req BookAuditRequest,
	citation string,
	ticketID string,
	ownerUserID int64,
	auditReason string,
) bool {
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
	}
	if ownerUserID == 0 {
		if admins := o.wl.AdminUsers(); len(admins) > 0 {
			ownerUserID = admins[0].TelegramID
		}
	}
	_, _ = o.store.CreatePrivateNote(ctx, store.PrivateNote{
		OwnerUserID: ownerUserID,
		SourceKind:  "editorial_gate_halted",
		SourceRef:   req.Slug,
		Sensitivity: "working_draft",
		ChapterHint: req.Slug,
		Content:     fmt.Sprintf("[Editorial Gate Halted: %s]\n%s\n\nDraft excerpt:\n%s", req.Slug, auditReason, truncateRunes(req.DraftMarkdown, 1800)),
	})

	metaBytes, _ := json.Marshal(bookPatchMeta{
		Chapter:  strings.TrimSpace(req.Slug),
		Citation: citation,
		OldText:  strings.TrimSpace(req.OldText),
		NewText:  strings.TrimSpace(req.DraftMarkdown),
		Summary:  fmt.Sprintf("Editorial gate review needed: %s", truncateRunes(auditReason, 320)),
		TicketID: strings.TrimSpace(ticketID),
	})
	body := fmt.Sprintf("Chapter %s (%s): Blind editorial gate halted autonomous write.\n\nAuditor Findings:\n%s\n\nSource: %s",
		req.Slug, req.Mode, auditReason, citation)
	aprID, err := o.store.CreateApproval(ctx, store.Approval{
		Kind:         "book_patch",
		TicketID:     strings.TrimSpace(ticketID),
		Body:         body,
		MetadataJSON: string(metaBytes),
	})
	if err != nil {
		o.log.Warn("failed queueing editorial-halted approval card", "slug", req.Slug, "err", err)
		return false
	}
	o.notifyAdminsApproval(ctx, aprID, "Editorial Gate Review ("+req.Slug+")", truncateRunes(auditReason, 220))
	return true
}

func formatEditorialAuditLog(outcome persona.Outcome, round int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Round %d %s, min %.2f, avg %.2f", round, outcome.QuorumLabel, outcome.MinScore, outcome.AvgScore)
	for _, v := range outcome.Votes {
		fmt.Fprintf(&b, "\n- %s %.2f %s: %s", v.DisplayName, v.Score, v.Verdict, truncateRunes(strings.TrimSpace(v.Findings), 500))
		if strings.TrimSpace(v.FixSuggestions) != "" {
			fmt.Fprintf(&b, " Fix: %s", truncateRunes(strings.TrimSpace(v.FixSuggestions), 400))
		}
	}
	return strings.TrimSpace(b.String())
}
