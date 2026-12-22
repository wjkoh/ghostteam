package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

func (o *Orchestrator) ResolveOpinionReconciliation(ctx context.Context, aprID, choice, editedBody, reason string, actorID int64) (store.Approval, error) {
	apr, err := o.store.GetApproval(ctx, aprID)
	if err != nil {
		return store.Approval{}, err
	}
	if apr.Kind != "opinion_reconciliation" {
		return apr, fmt.Errorf("approval %s is not an opinion_reconciliation", aprID)
	}
	var meta OpinionReconciliationMeta
	_ = json.Unmarshal([]byte(apr.MetadataJSON), &meta)

	choice = strings.ToLower(strings.TrimSpace(choice))
	if choice == "reject" {
		return o.ReviewApproval(ctx, aprID, "reject", editedBody, reason, actorID)
	}

	decisionNote := strings.TrimSpace(reason)
	if decisionNote == "" {
		decisionNote = "choice=" + choice
	} else {
		decisionNote = fmt.Sprintf("choice=%s | %s", choice, decisionNote)
	}

	switch choice {
	case "adopt_a", "adopt_b", "adopt_synthesis":
		resolved := strings.TrimSpace(editedBody)
		if resolved == "" {
			switch choice {
			case "adopt_a":
				resolved = fmt.Sprintf("### Reconciled Decision: %s\n\nAdopted position from %s: %s", meta.Topic, meta.SourceA, meta.PositionA)
			case "adopt_b":
				resolved = fmt.Sprintf("### Reconciled Decision: %s\n\nAdopted position from %s: %s", meta.Topic, meta.SourceB, meta.PositionB)
			default:
				resolved = fmt.Sprintf("### Reconciled Decision: %s\n\n%s", meta.Topic, meta.Synthesis)
			}
		} else if !strings.HasPrefix(resolved, "#") {
			resolved = fmt.Sprintf("### Reconciled Decision: %s\n\n%s", meta.Topic, resolved)
		}

		chapter := strings.TrimSpace(meta.Chapter)
		if chapter != "" && o.bookForCompiler() != nil {
			check, gErr := o.gate.CheckContradiction(ctx, chapter, resolved)
			if gErr != nil {
				return apr, gErr
			}
			if check.Conflict {
				return apr, fmt.Errorf("reconciled decision blocked by policy invariant: %s", check.Reason)
			}
			patch := ChapterPatchProposal{
				Chapter: chapter,
				Risk:    "high",
				Summary: "Reconcile team alignment on " + meta.Topic,
				NewText: resolved,
			}
			if err := o.applyPatchToGhostbook(ctx, patch, meta.SourceRef); err != nil {
				return apr, err
			}
		}
		if err := o.store.DecideApprovalFull(ctx, aprID, "approved", actorID, resolved, "", decisionNote); err != nil {
			return apr, err
		}
		apr.Status = "approved"
		apr.Body = resolved
		apr.DecisionReason = decisionNote
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			TicketID:   apr.TicketID,
			ActorID:    actorID,
			EventType:  "opinion_reconciled",
			BeforeText: meta.Topic,
			AfterText:  truncateRunes(resolved, 500),
			Decision:   choice,
		})
		return apr, nil

	case "record_open":
		openDoc := strings.TrimSpace(editedBody)
		if openDoc == "" || openDoc == strings.TrimSpace(apr.Body) {
			askQ := strings.TrimSpace(meta.AskQuestion)
			if askQ == "" {
				askQ = fmt.Sprintf("Leadership alignment required to reconcile %s.", meta.Topic)
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "### Open Alignment Question: %s\n\n", meta.Topic)
			fmt.Fprintf(&sb, "Status: Open for leadership alignment.\n\n")
			fmt.Fprintf(&sb, "- **Position A, %s:** %s\n", strings.TrimSpace(meta.SourceA), strings.TrimSpace(meta.PositionA))
			fmt.Fprintf(&sb, "- **Position B, %s:** %s\n", strings.TrimSpace(meta.SourceB), strings.TrimSpace(meta.PositionB))
			fmt.Fprintf(&sb, "- **Open Decision:** %s", askQ)
			openDoc = sb.String()
		} else if !strings.HasPrefix(openDoc, "#") {
			openDoc = fmt.Sprintf("### Open Alignment Question: %s\n\n%s", meta.Topic, openDoc)
		}

		chapter := strings.TrimSpace(meta.Chapter)
		if chapter != "" && o.bookForCompiler() != nil {
			patch := ChapterPatchProposal{
				Chapter: chapter,
				Risk:    "low",
				Summary: "Document open alignment question on " + meta.Topic,
				NewText: openDoc,
			}
			if err := o.applyPatchToGhostbook(ctx, patch, meta.SourceRef); err != nil {
				return apr, err
			}
		}

		// Track an open /board gap ticket so the unresolved alignment item stays visible to leadership.
		ticketID := strings.TrimSpace(apr.TicketID)
		if ticketID == "" || strings.HasPrefix(ticketID, "conflict:") {
			ticketID = "OPEN-" + strings.ToUpper(strings.TrimPrefix(aprID, "apr_"))
		}
		var owners []int64
		for _, u := range o.matchStakeholdersByName(meta.UserA, meta.UserB, meta.SourceA, meta.SourceB) {
			if u.Tier != config.TierNeverDM {
				owners = append(owners, u.TelegramID)
			}
		}
		if len(owners) == 0 && actorID != 0 {
			owners = []int64{actorID}
		}
		askQ := strings.TrimSpace(meta.AskQuestion)
		if askQ == "" {
			askQ = meta.Topic
		}
		_ = o.store.UpsertTicket(ctx, store.Ticket{
			ID:       ticketID,
			Title:    "Open Alignment: " + meta.Topic,
			Chapter:  chapter,
			Owners:   owners,
			Question: askQ,
			Status:   "open",
		})

		note := fmt.Sprintf("%s (ticket=%s)", decisionNote, ticketID)
		if err := o.store.DecideApprovalFull(ctx, aprID, "approved", actorID, openDoc, "", note); err != nil {
			return apr, err
		}
		apr.Status = "approved"
		apr.Body = openDoc
		apr.DecisionReason = note
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			TicketID:   ticketID,
			ActorID:    actorID,
			EventType:  "opinion_recorded_open",
			BeforeText: meta.Topic,
			AfterText:  truncateRunes(openDoc, 500),
			Decision:   "record_open:" + ticketID,
		})
		return apr, nil

	case "ask_both":
		question := strings.TrimSpace(editedBody)
		if question == "" {
			question = strings.TrimSpace(meta.AskQuestion)
		}
		if question == "" {
			question = fmt.Sprintf("%s 건에 대해 두 관점(%s vs %s)이 확인되어 정렬이 필요합니다. 선호하시는 방향을 알려주실 수 있을까요?",
				meta.Topic, truncateRunes(meta.PositionA, 60), truncateRunes(meta.PositionB, 60))
		}
		targets := o.matchStakeholdersByName(meta.UserA, meta.UserB, meta.SourceA, meta.SourceB)
		queued := 0
		for _, u := range targets {
			if u.Tier == config.TierNeverDM || u.Tier == config.TierPilotAdmin {
				continue
			}
			opts := []string{"A안 지지", "B안 지지", "절충안 동의"}
			dmMeta, _ := json.Marshal(ProactiveDMMeta{
				Options:   opts,
				Rationale: fmt.Sprintf("Clarifying team alignment conflict on %s", meta.Topic),
			})
			msg := truncateRunes(question, o.wl.MaxTelegramChars)
			if o.canAutoSendProactiveDM(u) {
				if _, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
					ChatID:          u.TelegramID,
					Kind:            policy.KindProactiveQuestion,
					Text:            msg,
					AdminPreApprove: true,
				}, buildOutreachMarkup(aprID, opts)); sErr == nil {
					queued++
				}
			} else if _, cErr := o.store.CreateApproval(ctx, store.Approval{
				Kind:         "proactive_dm",
				TargetUserID: u.TelegramID,
				TicketID:     fmt.Sprintf("%s:u%d", apr.TicketID, u.TelegramID),
				Body:         msg,
				MetadataJSON: string(dmMeta),
			}); cErr == nil {
				queued++
			}
		}
		note := fmt.Sprintf("%s (stakeholders_contacted=%d)", decisionNote, queued)
		if err := o.store.DecideApprovalFull(ctx, aprID, "approved", actorID, question, "", note); err != nil {
			return apr, err
		}
		apr.Status = "approved"
		apr.Body = question
		apr.DecisionReason = note
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			TicketID:   apr.TicketID,
			ActorID:    actorID,
			EventType:  "opinion_reconciliation_ask_both",
			BeforeText: meta.Topic,
			AfterText:  note,
			Decision:   "ask_both",
		})
		return apr, nil

	default:
		return apr, fmt.Errorf("unsupported reconciliation choice: %q", choice)
	}
}

func (o *Orchestrator) matchStakeholdersByName(hints ...string) []config.User {
	seen := make(map[int64]bool)
	var out []config.User
	for _, raw := range hints {
		h := strings.ToLower(strings.TrimSpace(raw))
		if h == "" {
			continue
		}
		for _, u := range o.wl.Users {
			if seen[u.TelegramID] {
				continue
			}
			dn := strings.ToLower(strings.TrimSpace(u.DisplayName))
			hn := strings.ToLower(strings.TrimSpace(u.Honorific))
			handle := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(u.Handle), "@"))
			if (dn != "" && (strings.Contains(h, dn) || strings.Contains(dn, h))) ||
				(hn != "" && strings.Contains(h, hn)) ||
				(handle != "" && strings.Contains(h, handle)) {
				seen[u.TelegramID] = true
				out = append(out, u)
			}
		}
	}
	return out
}

func (o *Orchestrator) canAutoSendProactiveDM(user config.User) bool {
	return o.wl != nil && o.wl.AutoSendWorkingLevelDMs &&
		user.Tier == config.TierProactivePilot && !user.RequireAdminApproval
}
