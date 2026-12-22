package a2ui

import (
	"fmt"
	"strings"
)

// DevTaskView is the decoupled view model for rendering an autonomous dev task over A2UI.
type DevTaskView struct {
	ID            string
	Repo          string
	Objective     string
	Status        string
	PRURL         string
	Summary       string
	ExecutionName string
}

// ApprovalView is the decoupled view model for rendering a pending or decided approval over A2UI.
type ApprovalView struct {
	ID             string
	Kind           string
	Status         string
	Body           string
	TargetUserID   int64
	TargetEmail    string
	TicketID       string
	DecisionReason string
}

// GroupChoiceView describes one approval-gated group available for delivery routing.
type GroupChoiceView struct {
	ChatID   int64
	Name     string
	Audience string
}

func safeSurfaceSuffix(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return strings.TrimSpace(string(r[:max-1])) + "…"
}

func actionDisplayLabel(action string) string {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "approve":
		return "Approve"
	case "reject":
		return "Reject"
	case "redraft":
		return "Redraft"
	case "adopt_a":
		return "Adopt A"
	case "adopt_b":
		return "Adopt B"
	case "adopt_synthesis":
		return "Adopt Synthesis"
	case "record_open":
		return "Record Open"
	case "ask_both":
		return "Ask Both"
	default:
		return strings.TrimSpace(action)
	}
}

func actionButtonVariant(action string) string {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "approve", "adopt_synthesis":
		return "primary"
	default:
		return "secondary"
	}
}

// BuildDevTaskListSurface builds an A2UI v0.9 surface displaying caller-owned dev tasks.
func BuildDevTaskListSurface(tasks []DevTaskView) ([]ServerMessage, error) {
	const surfaceID = "dev_tasks_list"
	rootChildren := []string{"header_row"}
	comps := []Component{
		{ID: "header_row", Component: "Row", Children: []string{"title_text", "refresh_btn"}},
		{ID: "title_text", Component: "Text", Text: "Dev Tasks", Variant: "h2"},
		{ID: "refresh_btn_label", Component: "Text", Text: "Refresh"},
		{
			ID:        "refresh_btn",
			Component: "Button",
			Child:     "refresh_btn_label",
			Variant:   "secondary",
			Action: &ComponentAction{
				Event: &ActionEvent{Name: "dev_task_list_refresh"},
			},
		},
	}

	taskModels := make([]map[string]any, 0, len(tasks))
	if len(tasks) == 0 {
		rootChildren = append(rootChildren, "empty_text")
		comps = append(comps, Component{
			ID:        "empty_text",
			Component: "Text",
			Text:      "No dev tasks recorded yet.",
			Variant:   "body",
		})
	} else {
		for idx, t := range tasks {
			pfx := fmt.Sprintf("task_%d", idx)
			cardID := pfx + "_card"
			colID := pfx + "_col"
			headID := pfx + "_head"
			objID := pfx + "_obj"
			btnID := pfx + "_btn"
			btnLabelID := pfx + "_btn_label"

			colChildren := []string{headID, objID}
			comps = append(comps,
				Component{ID: cardID, Component: "Card", Child: colID},
				Component{ID: headID, Component: "Text", Text: fmt.Sprintf("%s · %s · %s", t.ID, t.Status, t.Repo), Variant: "h3"},
				Component{ID: objID, Component: "Text", Text: truncateRunes(t.Objective, 200), Variant: "body"},
			)
			if strings.TrimSpace(t.PRURL) != "" {
				prID := pfx + "_pr"
				colChildren = append(colChildren, prID)
				comps = append(comps, Component{ID: prID, Component: "Text", Text: "PR: " + t.PRURL, Variant: "caption"})
			}
			colChildren = append(colChildren, btnID)
			comps = append(comps,
				Component{ID: colID, Component: "Column", Children: colChildren},
				Component{ID: btnLabelID, Component: "Text", Text: "Inspect Status"},
				Component{
					ID:        btnID,
					Component: "Button",
					Child:     btnLabelID,
					Variant:   "secondary",
					Action: &ComponentAction{
						Event: &ActionEvent{
							Name:    "dev_task_refresh",
							Context: map[string]any{"taskId": t.ID},
						},
					},
				},
			)
			rootChildren = append(rootChildren, cardID)
			taskModels = append(taskModels, map[string]any{
				"id":        t.ID,
				"repo":      t.Repo,
				"status":    t.Status,
				"objective": t.Objective,
				"prUrl":     t.PRURL,
			})
		}
	}

	allComps := make([]Component, 0, len(comps)+1)
	allComps = append(allComps, Component{ID: "root", Component: "Column", Children: rootChildren})
	allComps = append(allComps, comps...)

	msgs := []ServerMessage{
		{
			Version: Version,
			CreateSurface: &CreateSurface{
				SurfaceID:     surfaceID,
				CatalogID:     BasicCatalogID,
				SendDataModel: false,
			},
		},
		{
			Version: Version,
			UpdateDataModel: &UpdateDataModel{
				SurfaceID: surfaceID,
				Path:      "/",
				Value: map[string]any{
					"count": len(tasks),
					"tasks": taskModels,
				},
			},
		},
		{
			Version: Version,
			UpdateComponents: &UpdateComponents{
				SurfaceID:  surfaceID,
				Components: allComps,
			},
		},
	}
	if err := ValidateMessages(msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// BuildDevTaskDetailSurface builds an A2UI v0.9 detail card for a single dev task.
func BuildDevTaskDetailSurface(task DevTaskView) ([]ServerMessage, error) {
	surfaceID := "dev_task_" + safeSurfaceSuffix(task.ID)
	cardChildren := []string{"task_title", "task_status", "task_objective"}
	comps := []Component{
		{ID: "root", Component: "Column", Children: []string{"task_card"}},
		{ID: "task_card", Component: "Card", Child: "task_col"},
		{ID: "task_title", Component: "Text", Text: fmt.Sprintf("Dev Task %s", task.ID), Variant: "h2"},
		{ID: "task_status", Component: "Text", Text: fmt.Sprintf("Repository: %s · Status: %s", task.Repo, task.Status), Variant: "h3"},
		{ID: "task_objective", Component: "Text", Text: DataBinding{Path: "/objective"}, Variant: "body"},
	}
	if strings.TrimSpace(task.ExecutionName) != "" {
		cardChildren = append(cardChildren, "task_exec")
		comps = append(comps, Component{ID: "task_exec", Component: "Text", Text: "Execution: " + task.ExecutionName, Variant: "caption"})
	}
	if strings.TrimSpace(task.PRURL) != "" {
		cardChildren = append(cardChildren, "task_pr")
		comps = append(comps, Component{ID: "task_pr", Component: "Text", Text: "PR: " + task.PRURL, Variant: "caption"})
	}
	if strings.TrimSpace(task.Summary) != "" {
		cardChildren = append(cardChildren, "task_summary")
		comps = append(comps, Component{ID: "task_summary", Component: "Text", Text: DataBinding{Path: "/summary"}, Variant: "body"})
	}
	cardChildren = append(cardChildren, "actions_row")
	comps = append(comps,
		Component{ID: "task_col", Component: "Column", Children: cardChildren},
		Component{ID: "actions_row", Component: "Row", Children: []string{"refresh_btn", "list_btn"}},
		Component{ID: "refresh_btn_label", Component: "Text", Text: "Refresh Status"},
		Component{
			ID:        "refresh_btn",
			Component: "Button",
			Child:     "refresh_btn_label",
			Variant:   "primary",
			Action: &ComponentAction{
				Event: &ActionEvent{
					Name:    "dev_task_refresh",
					Context: map[string]any{"taskId": task.ID},
				},
			},
		},
		Component{ID: "list_btn_label", Component: "Text", Text: "All Dev Tasks"},
		Component{
			ID:        "list_btn",
			Component: "Button",
			Child:     "list_btn_label",
			Variant:   "secondary",
			Action: &ComponentAction{
				Event: &ActionEvent{Name: "dev_task_list_refresh"},
			},
		},
	)

	msgs := []ServerMessage{
		{
			Version: Version,
			CreateSurface: &CreateSurface{
				SurfaceID:     surfaceID,
				CatalogID:     BasicCatalogID,
				SendDataModel: false,
			},
		},
		{
			Version: Version,
			UpdateDataModel: &UpdateDataModel{
				SurfaceID: surfaceID,
				Path:      "/",
				Value: map[string]any{
					"taskId":        task.ID,
					"repo":          task.Repo,
					"status":        task.Status,
					"objective":     task.Objective,
					"prUrl":         task.PRURL,
					"executionName": task.ExecutionName,
					"summary":       task.Summary,
				},
			},
		},
		{
			Version: Version,
			UpdateComponents: &UpdateComponents{
				SurfaceID:  surfaceID,
				Components: comps,
			},
		},
	}
	if err := ValidateMessages(msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// BuildApprovalListSurface builds an A2UI v0.9 inbox surface for pending approvals.
func BuildApprovalListSurface(approvals []ApprovalView) ([]ServerMessage, error) {
	const surfaceID = "approvals_inbox"
	rootChildren := []string{"header_row"}
	comps := []Component{
		{ID: "header_row", Component: "Row", Children: []string{"inbox_title", "refresh_btn"}},
		{ID: "inbox_title", Component: "Text", Text: fmt.Sprintf("Pending Approvals (%d)", len(approvals)), Variant: "h2"},
		{ID: "refresh_btn_label", Component: "Text", Text: "Refresh"},
		{
			ID:        "refresh_btn",
			Component: "Button",
			Child:     "refresh_btn_label",
			Variant:   "secondary",
			Action: &ComponentAction{
				Event: &ActionEvent{Name: "approval_list_refresh"},
			},
		},
	}

	items := make([]map[string]any, 0, len(approvals))
	if len(approvals) == 0 {
		rootChildren = append(rootChildren, "empty_inbox")
		comps = append(comps, Component{
			ID:        "empty_inbox",
			Component: "Text",
			Text:      "No pending approvals in the queue.",
			Variant:   "body",
		})
	} else {
		for idx, apr := range approvals {
			pfx := fmt.Sprintf("apr_%d", idx)
			cardID := pfx + "_card"
			colID := pfx + "_col"
			headID := pfx + "_head"
			bodyID := pfx + "_body"
			openBtnID := pfx + "_open_btn"
			openLabelID := pfx + "_open_label"

			comps = append(comps,
				Component{ID: cardID, Component: "Card", Child: colID},
				Component{ID: colID, Component: "Column", Children: []string{headID, bodyID, openBtnID}},
				Component{ID: headID, Component: "Text", Text: fmt.Sprintf("%s · %s", apr.ID, apr.Kind), Variant: "h3"},
				Component{ID: bodyID, Component: "Text", Text: truncateRunes(apr.Body, 240), Variant: "body"},
				Component{ID: openLabelID, Component: "Text", Text: "Review Card"},
				Component{
					ID:        openBtnID,
					Component: "Button",
					Child:     openLabelID,
					Variant:   "primary",
					Action: &ComponentAction{
						Event: &ActionEvent{
							Name:    "approval_open",
							Context: map[string]any{"approvalId": apr.ID},
						},
					},
				},
			)
			rootChildren = append(rootChildren, cardID)
			items = append(items, map[string]any{
				"id":     apr.ID,
				"kind":   apr.Kind,
				"status": apr.Status,
				"body":   apr.Body,
			})
		}
	}

	allComps := make([]Component, 0, len(comps)+1)
	allComps = append(allComps, Component{ID: "root", Component: "Column", Children: rootChildren})
	allComps = append(allComps, comps...)

	msgs := []ServerMessage{
		{
			Version: Version,
			CreateSurface: &CreateSurface{
				SurfaceID:     surfaceID,
				CatalogID:     BasicCatalogID,
				SendDataModel: false,
			},
		},
		{
			Version: Version,
			UpdateDataModel: &UpdateDataModel{
				SurfaceID: surfaceID,
				Path:      "/",
				Value: map[string]any{
					"count":     len(approvals),
					"approvals": items,
				},
			},
		},
		{
			Version: Version,
			UpdateComponents: &UpdateComponents{
				SurfaceID:  surfaceID,
				Components: allComps,
			},
		},
	}
	if err := ValidateMessages(msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// BuildApprovalDetailSurface builds an interactive A2UI v0.9 review card for one approval.
func BuildApprovalDetailSurface(apr ApprovalView, allowedActions []string, approvalGroups []GroupChoiceView) ([]ServerMessage, error) {
	surfaceID := "approval_" + safeSurfaceSuffix(apr.ID)
	colChildren := []string{"apr_title", "apr_meta", "draft_field", "reason_field", "divider_1", "actions_row"}
	comps := []Component{
		{ID: "root", Component: "Column", Children: []string{"apr_card"}},
		{ID: "apr_card", Component: "Card", Child: "apr_col"},
		{ID: "apr_title", Component: "Text", Text: fmt.Sprintf("Approval %s · %s", apr.ID, apr.Kind), Variant: "h2"},
		{ID: "apr_meta", Component: "Text", Text: fmt.Sprintf("Status: %s", apr.Status), Variant: "caption"},
		{
			ID:        "draft_field",
			Component: "TextField",
			Label:     "Draft Body",
			Value:     DataBinding{Path: "/editedBody"},
			Variant:   "longText",
		},
		{
			ID:        "reason_field",
			Component: "TextField",
			Label:     "Feedback or Redraft Guidance",
			Value:     DataBinding{Path: "/reason"},
			Variant:   "shortText",
		},
		{ID: "divider_1", Component: "Divider"},
	}

	actionBtnIDs := make([]string, 0, len(allowedActions)+1)
	for _, rawAct := range allowedActions {
		act := strings.ToLower(strings.TrimSpace(rawAct))
		if act == "" {
			continue
		}
		btnID := "btn_" + safeSurfaceSuffix(act)
		labelID := btnID + "_label"
		actionBtnIDs = append(actionBtnIDs, btnID)

		eventName := "approval_decide"
		ctxMap := map[string]any{
			"approvalId": apr.ID,
			"decision":   act,
			"editedBody": DataBinding{Path: "/editedBody"},
			"reason":     DataBinding{Path: "/reason"},
		}
		if act == "redraft" {
			eventName = "approval_redraft"
			ctxMap = map[string]any{
				"approvalId":    apr.ID,
				"extraGuidance": DataBinding{Path: "/reason"},
			}
		}
		comps = append(comps,
			Component{ID: labelID, Component: "Text", Text: actionDisplayLabel(act)},
			Component{
				ID:        btnID,
				Component: "Button",
				Child:     labelID,
				Variant:   actionButtonVariant(act),
				Action: &ComponentAction{
					Event: &ActionEvent{
						Name:    eventName,
						Context: ctxMap,
					},
				},
			},
		)
	}

	actionBtnIDs = append(actionBtnIDs, "btn_back_inbox")
	comps = append(comps,
		Component{ID: "btn_back_inbox_label", Component: "Text", Text: "Pending Inbox"},
		Component{
			ID:        "btn_back_inbox",
			Component: "Button",
			Child:     "btn_back_inbox_label",
			Variant:   "secondary",
			Action: &ComponentAction{
				Event: &ActionEvent{Name: "approval_list_refresh"},
			},
		},
		Component{ID: "actions_row", Component: "Row", Children: actionBtnIDs},
		Component{ID: "apr_col", Component: "Column", Children: colChildren},
	)

	groupModels := make([]map[string]any, 0, len(approvalGroups))
	for _, g := range approvalGroups {
		groupModels = append(groupModels, map[string]any{
			"chatId":   g.ChatID,
			"name":     g.Name,
			"audience": g.Audience,
		})
	}

	msgs := []ServerMessage{
		{
			Version: Version,
			CreateSurface: &CreateSurface{
				SurfaceID:     surfaceID,
				CatalogID:     BasicCatalogID,
				SendDataModel: true,
			},
		},
		{
			Version: Version,
			UpdateDataModel: &UpdateDataModel{
				SurfaceID: surfaceID,
				Path:      "/",
				Value: map[string]any{
					"approvalId":     apr.ID,
					"kind":           apr.Kind,
					"status":         apr.Status,
					"editedBody":     apr.Body,
					"reason":         "",
					"targetUserId":   apr.TargetUserID,
					"targetEmail":    apr.TargetEmail,
					"ticketId":       apr.TicketID,
					"approvalGroups": groupModels,
				},
			},
		},
		{
			Version: Version,
			UpdateComponents: &UpdateComponents{
				SurfaceID:  surfaceID,
				Components: comps,
			},
		},
	}
	if err := ValidateMessages(msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// BuildApprovalResultSurface builds an A2UI v0.9 confirmation card after an approval decision.
func BuildApprovalResultSurface(apr ApprovalView, summary string) ([]ServerMessage, error) {
	surfaceID := "approval_" + safeSurfaceSuffix(apr.ID)
	comps := []Component{
		{ID: "root", Component: "Column", Children: []string{"result_card"}},
		{ID: "result_card", Component: "Card", Child: "result_col"},
		{ID: "result_col", Component: "Column", Children: []string{"result_title", "result_summary", "inbox_btn"}},
		{ID: "result_title", Component: "Text", Text: fmt.Sprintf("Approval %s · %s", apr.ID, apr.Status), Variant: "h2"},
		{ID: "result_summary", Component: "Text", Text: DataBinding{Path: "/summary"}, Variant: "body"},
		{ID: "inbox_btn_label", Component: "Text", Text: "Back to Pending Inbox"},
		{
			ID:        "inbox_btn",
			Component: "Button",
			Child:     "inbox_btn_label",
			Variant:   "primary",
			Action: &ComponentAction{
				Event: &ActionEvent{Name: "approval_list_refresh"},
			},
		},
	}

	msgs := []ServerMessage{
		{
			Version: Version,
			CreateSurface: &CreateSurface{
				SurfaceID:     surfaceID,
				CatalogID:     BasicCatalogID,
				SendDataModel: false,
			},
		},
		{
			Version: Version,
			UpdateDataModel: &UpdateDataModel{
				SurfaceID: surfaceID,
				Path:      "/",
				Value: map[string]any{
					"approvalId":     apr.ID,
					"kind":           apr.Kind,
					"status":         apr.Status,
					"decisionReason": apr.DecisionReason,
					"summary":        summary,
				},
			},
		},
		{
			Version: Version,
			UpdateComponents: &UpdateComponents{
				SurfaceID:  surfaceID,
				Components: comps,
			},
		},
	}
	if err := ValidateMessages(msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}
