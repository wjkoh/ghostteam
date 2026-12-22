package a2ui

import (
	"strings"
	"testing"
)

func TestNegotiate(t *testing.T) {
	t.Run("plain client without extension or metadata stays inactive", func(t *testing.T) {
		res := Negotiate(nil, nil)
		if res.Active {
			t.Fatalf("expected inactive negotiation, got %+v", res)
		}
	})

	t.Run("A2A extension header activates Basic Catalog", func(t *testing.T) {
		res := Negotiate([]string{"https://example.com/other, " + ExtensionURI})
		if !res.Active || res.CatalogID != BasicCatalogID {
			t.Fatalf("expected active Basic Catalog, got %+v", res)
		}
	})

	t.Run("client capabilities metadata with Basic Catalog activates", func(t *testing.T) {
		meta := map[string]any{
			MetadataClientCapabilitiesKey: map[string]any{
				Version: map[string]any{
					"supportedCatalogIds": []any{BasicCatalogID},
				},
			},
		}
		res := Negotiate(nil, meta)
		if !res.Active || res.CatalogID != BasicCatalogID {
			t.Fatalf("expected active Basic Catalog from metadata, got %+v", res)
		}
	})

	t.Run("unsupported catalog list fails safe to plain text", func(t *testing.T) {
		meta := map[string]any{
			MetadataClientCapabilitiesKey: map[string]any{
				Version: map[string]any{
					"supportedCatalogIds": []any{"https://example.com/custom-only/catalog.json"},
				},
			},
		}
		res := Negotiate([]string{ExtensionURI}, meta)
		if res.Active {
			t.Fatalf("expected inactive fallback when Basic Catalog is unsupported, got %+v", res)
		}
	})
}

func TestParseClientAction(t *testing.T) {
	act, ok := ParseClientAction(map[string]any{
		"version": Version,
		"action": map[string]any{
			"name":              "approval_decide",
			"surfaceId":         "approval_apr_123",
			"sourceComponentId": "btn_approve",
			"timestamp":         "2026-12-21T18:00:00Z",
			"context": map[string]any{
				"approvalId": "apr_123",
				"decision":   "approve",
			},
		},
	})
	if !ok || act == nil {
		t.Fatalf("expected valid parsed client action")
	}
	if act.Name != "approval_decide" || act.SurfaceID != "approval_apr_123" || act.Context["approvalId"] != "apr_123" {
		t.Fatalf("unexpected parsed action: %+v", act)
	}

	if _, ok := ParseClientAction(map[string]any{"version": "v0.8", "action": map[string]any{"name": "approval_decide"}}); ok {
		t.Fatalf("expected wrong protocol version to be rejected")
	}
	if _, ok := ParseClientAction(map[string]any{"version": Version, "action": map[string]any{"name": "   "}}); ok {
		t.Fatalf("expected blank action name to be rejected")
	}
}

func TestValidateMessagesRejectsInvalidStructures(t *testing.T) {
	cases := []struct {
		name string
		msgs []ServerMessage
		want string
	}{
		{
			name: "empty list",
			msgs: nil,
			want: "empty",
		},
		{
			name: "wrong version",
			msgs: []ServerMessage{{Version: "v0.8", DeleteSurface: &DeleteSurface{SurfaceID: "s1"}}},
			want: "version",
		},
		{
			name: "multiple operations",
			msgs: []ServerMessage{{
				Version:       Version,
				CreateSurface: &CreateSurface{SurfaceID: "s1", CatalogID: BasicCatalogID},
				DeleteSurface: &DeleteSurface{SurfaceID: "s1"},
			}},
			want: "exactly one operation",
		},
		{
			name: "disallowed component",
			msgs: []ServerMessage{{
				Version: Version,
				UpdateComponents: &UpdateComponents{
					SurfaceID: "s1",
					Components: []Component{
						{ID: "root", Component: "ScriptTag"},
					},
				},
			}},
			want: "disallowed component",
		},
		{
			name: "missing root",
			msgs: []ServerMessage{{
				Version: Version,
				UpdateComponents: &UpdateComponents{
					SurfaceID: "s1",
					Components: []Component{
						{ID: "not_root", Component: "Text", Text: "hello"},
					},
				},
			}},
			want: "missing root",
		},
		{
			name: "dangling child reference",
			msgs: []ServerMessage{{
				Version: Version,
				UpdateComponents: &UpdateComponents{
					SurfaceID: "s1",
					Components: []Component{
						{ID: "root", Component: "Column", Children: []string{"missing_child"}},
					},
				},
			}},
			want: "missing child",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateMessages(tc.msgs)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestSurfaceBuildersProduceValidV09Payloads(t *testing.T) {
	listMsgs, err := BuildDevTaskListSurface([]DevTaskView{
		{ID: "dev_1", Repo: "acme/ghostteam", Status: "working", Objective: "Add A2UI extension", PRURL: "https://github.com/acme/ghostteam/pull/1"},
	})
	if err != nil || len(listMsgs) != 3 {
		t.Fatalf("BuildDevTaskListSurface failed: len=%d err=%v", len(listMsgs), err)
	}

	detailMsgs, err := BuildDevTaskDetailSurface(DevTaskView{
		ID: "dev_1", Repo: "acme/ghostteam", Status: "completed", Objective: "Add A2UI extension", ExecutionName: "exec-dev_1", Summary: "Merged cleanly",
	})
	if err != nil || len(detailMsgs) != 3 {
		t.Fatalf("BuildDevTaskDetailSurface failed: len=%d err=%v", len(detailMsgs), err)
	}

	inboxMsgs, err := BuildApprovalListSurface([]ApprovalView{
		{ID: "apr_1", Kind: "proactive_dm", Status: "pending", Body: "Hello Alice"},
	})
	if err != nil || len(inboxMsgs) != 3 {
		t.Fatalf("BuildApprovalListSurface failed: len=%d err=%v", len(inboxMsgs), err)
	}

	reviewMsgs, err := BuildApprovalDetailSurface(
		ApprovalView{ID: "apr_2", Kind: "opinion_reconciliation", Status: "pending", Body: "Option A vs Option B"},
		[]string{"adopt_a", "adopt_b", "adopt_synthesis", "record_open", "ask_both", "reject"},
		[]GroupChoiceView{{ChatID: -1001, Name: "Core Team", Audience: "internal"}},
	)
	if err != nil || len(reviewMsgs) != 3 {
		t.Fatalf("BuildApprovalDetailSurface failed: len=%d err=%v", len(reviewMsgs), err)
	}
	if !reviewMsgs[0].CreateSurface.SendDataModel {
		t.Fatalf("expected approval review surface to enable sendDataModel for form state")
	}

	resMsgs, err := BuildApprovalResultSurface(
		ApprovalView{ID: "apr_2", Kind: "opinion_reconciliation", Status: "approved", DecisionReason: "Consensus reached"},
		"Approval apr_2 updated to approved.",
	)
	if err != nil || len(resMsgs) != 3 {
		t.Fatalf("BuildApprovalResultSurface failed: len=%d err=%v", len(resMsgs), err)
	}
}
