package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/a2aproject/a2a-go/v2/a2aext"

	"github.com/wjkoh/ghostteam/internal/a2ui"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/store"
)

func extractA2UIMessagesFromTask(t *testing.T, task *a2a.Task) []a2ui.ServerMessage {
	t.Helper()
	var msgs []a2ui.ServerMessage
	for _, art := range task.Artifacts {
		for _, p := range art.Parts {
			if p == nil || p.MediaType != a2ui.MimeType {
				continue
			}
			raw, err := json.Marshal(p.Data())
			if err != nil {
				t.Fatalf("marshal a2ui part: %v", err)
			}
			var m a2ui.ServerMessage
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatalf("unmarshal a2ui part %s: %v", string(raw), err)
			}
			msgs = append(msgs, m)
		}
	}
	return msgs
}

func TestA2UIExtensionNegotiationSurfacesAndFailClosedActions(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	st, err := store.Open(filepath.Join(t.TempDir(), "a2ui.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	aliceFullTok, _, err := st.MintUserAPIToken(ctx, 10001, "alice-a2ui", []string{"mcp_read", "dev_task", "agent_query"})
	if err != nil {
		t.Fatalf("Mint alice full: %v", err)
	}
	aliceReadOnlyTok, _, err := st.MintUserAPIToken(ctx, 10001, "alice-ro", []string{"mcp_read"})
	if err != nil {
		t.Fatalf("Mint alice ro: %v", err)
	}
	bobTok, _, err := st.MintUserAPIToken(ctx, 10002, "bob-a2ui", []string{"agent_query", "dev_task"})
	if err != nil {
		t.Fatalf("Mint bob: %v", err)
	}

	dmAprID, err := st.CreateApproval(ctx, store.Approval{
		Kind:         "proactive_dm",
		TargetUserID: 10002,
		Body:         "Initial outreach draft for Bob",
	})
	if err != nil {
		t.Fatalf("CreateApproval dm: %v", err)
	}
	recAprID, err := st.CreateApproval(ctx, store.Approval{
		Kind: "opinion_reconciliation",
		Body: "Position A vs Position B",
	})
	if err != nil {
		t.Fatalf("CreateApproval rec: %v", err)
	}

	runner := &fakeTaskJobRunner{}
	peer := &fakePeerAgent{runner: runner, wl: wl, st: st}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	registerMCPAndA2A(mux, wl, st, runner, srv.URL, peer)

	// 1. Agent Card advertises optional A2UI v0.9 extension and Basic Catalog.
	card, err := agentcard.NewResolver(srv.Client()).Resolve(ctx, srv.URL)
	if err != nil {
		t.Fatalf("Resolve AgentCard: %v", err)
	}
	foundExt := false
	for _, ext := range card.Capabilities.Extensions {
		if ext.URI == a2ui.ExtensionURI {
			foundExt = true
			if ext.Required {
				t.Fatalf("A2UI extension must remain optional (required=false)")
			}
		}
	}
	if !foundExt {
		t.Fatalf("expected AgentCard to advertise A2UI extension %q, got %+v", a2ui.ExtensionURI, card.Capabilities.Extensions)
	}

	// 2. Plain client (without A2UI activation) receives zero application/a2ui+json parts.
	plainClient, err := a2aclient.NewFromCard(ctx, card, a2aclient.WithJSONRPCTransport(&http.Client{
		Transport: &bearerTransport{token: aliceFullTok, base: srv.Client().Transport},
	}))
	if err != nil {
		t.Fatalf("plain client: %v", err)
	}
	plainResp, err := plainClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("approvals")),
	})
	if err != nil {
		t.Fatalf("plain approvals: %v", err)
	}
	plainTask := plainResp.(*a2a.Task)
	if plainTask.Status.State != a2a.TaskStateCompleted {
		t.Fatalf("expected completed plain approvals task, got %#v", plainTask)
	}
	if got := extractA2UIMessagesFromTask(t, plainTask); len(got) != 0 {
		t.Fatalf("plain client must not receive A2UI parts, got %d", len(got))
	}

	// 3. A2UI-activated client using official a2aext.NewActivator(a2ui.ExtensionURI).
	a2uiClient, err := a2aclient.NewFromCard(ctx, card,
		a2aclient.WithJSONRPCTransport(&http.Client{
			Transport: &bearerTransport{token: aliceFullTok, base: srv.Client().Transport},
		}),
		a2aclient.WithCallInterceptors(a2aext.NewActivator(a2ui.ExtensionURI)),
	)
	if err != nil {
		t.Fatalf("a2ui client: %v", err)
	}

	// 3a. Dev task dispatch and list emit validated A2UI v0.9 surfaces.
	devResp, err := a2uiClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("dev acme/ghostteam Add A2UI metrics")),
	})
	if err != nil {
		t.Fatalf("a2ui dev dispatch: %v", err)
	}
	devTask := devResp.(*a2a.Task)
	devMsgs := extractA2UIMessagesFromTask(t, devTask)
	if len(devMsgs) != 3 {
		t.Fatalf("expected 3 A2UI messages for dev task detail, got %d", len(devMsgs))
	}
	if err := a2ui.ValidateMessages(devMsgs); err != nil {
		t.Fatalf("invalid A2UI dev task surface: %v", err)
	}
	aliceTasks, _ := st.ListDevTasks(ctx, 10001, 5)
	if len(aliceTasks) == 0 {
		t.Fatalf("expected persisted dev task for Alice")
	}
	createdTaskID := aliceTasks[0].ID

	tasksResp, err := a2uiClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("tasks")),
	})
	if err != nil {
		t.Fatalf("a2ui tasks: %v", err)
	}
	tasksMsgs := extractA2UIMessagesFromTask(t, tasksResp.(*a2a.Task))
	if err := a2ui.ValidateMessages(tasksMsgs); err != nil || tasksMsgs[0].CreateSurface.SurfaceID != "dev_tasks_list" {
		t.Fatalf("invalid dev_tasks_list surface: err=%v msgs=%+v", err, tasksMsgs)
	}

	// 3b. Pending approvals inbox emits interactive approval cards.
	aprListResp, err := a2uiClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("approvals")),
	})
	if err != nil {
		t.Fatalf("a2ui approvals: %v", err)
	}
	aprListMsgs := extractA2UIMessagesFromTask(t, aprListResp.(*a2a.Task))
	if err := a2ui.ValidateMessages(aprListMsgs); err != nil || aprListMsgs[0].CreateSurface.SurfaceID != "approvals_inbox" {
		t.Fatalf("invalid approvals_inbox surface: err=%v msgs=%+v", err, aprListMsgs)
	}

	// 3c. Interactive A2UI action: approval_open.
	openPart := a2a.NewDataPart(map[string]any{
		"version": a2ui.Version,
		"action": map[string]any{
			"name":              "approval_open",
			"surfaceId":         "approvals_inbox",
			"sourceComponentId": "apr_0_open_btn",
			"context":           map[string]any{"approvalId": dmAprID},
		},
	})
	openPart.MediaType = a2ui.MimeType
	openResp, err := a2uiClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, openPart),
	})
	if err != nil {
		t.Fatalf("a2ui approval_open: %v", err)
	}
	openMsgs := extractA2UIMessagesFromTask(t, openResp.(*a2a.Task))
	if err := a2ui.ValidateMessages(openMsgs); err != nil || !strings.HasPrefix(openMsgs[0].CreateSurface.SurfaceID, "approval_") {
		t.Fatalf("invalid approval review surface: err=%v msgs=%+v", err, openMsgs)
	}

	// 3d. Interactive A2UI action: approval_redraft reading guidance from a2uiClientDataModel.
	redraftPart := a2a.NewDataPart(map[string]any{
		"version": a2ui.Version,
		"action": map[string]any{
			"name":              "approval_redraft",
			"surfaceId":         "approval_" + dmAprID,
			"sourceComponentId": "btn_redraft",
			"context":           map[string]any{"approvalId": dmAprID},
		},
	})
	redraftPart.MediaType = a2ui.MimeType
	redraftMsg := a2a.NewMessage(a2a.MessageRoleUser, redraftPart)
	redraftMsg.Metadata = map[string]any{
		a2ui.MetadataClientDataModelKey: map[string]any{
			"surfaces": map[string]any{
				"approval_" + dmAprID: map[string]any{
					"reason": "Shorten to two sentences",
				},
			},
		},
	}
	redraftResp, err := a2uiClient.SendMessage(ctx, &a2a.SendMessageRequest{Message: redraftMsg})
	if err != nil {
		t.Fatalf("a2ui approval_redraft: %v", err)
	}
	redraftTask := redraftResp.(*a2a.Task)
	if redraftTask.Status.State != a2a.TaskStateCompleted || peer.lastRedraftGuide != "Shorten to two sentences" {
		t.Fatalf("expected redraft completion with guidance, got state=%v guide=%q", redraftTask.Status.State, peer.lastRedraftGuide)
	}

	// 3e. Interactive A2UI action: approval_decide (approve with editedBody) routes through mcpApprovalReviewer.
	decidePart := a2a.NewDataPart(map[string]any{
		"version": a2ui.Version,
		"action": map[string]any{
			"name":              "approval_decide",
			"surfaceId":         "approval_" + dmAprID,
			"sourceComponentId": "btn_approve",
			"context": map[string]any{
				"approvalId": dmAprID,
				"decision":   "approve",
				"editedBody": "Final concise outreach for Bob",
			},
		},
	})
	decidePart.MediaType = a2ui.MimeType
	decideResp, err := a2uiClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, decidePart),
	})
	if err != nil {
		t.Fatalf("a2ui approval_decide: %v", err)
	}
	decideTask := decideResp.(*a2a.Task)
	if decideTask.Status.State != a2a.TaskStateCompleted || peer.lastReviewAction != "approve" || peer.lastReviewActorID != 10001 {
		t.Fatalf("expected approved decision via reviewer, got task=%#v action=%q actor=%d", decideTask, peer.lastReviewAction, peer.lastReviewActorID)
	}
	updatedDM, err := st.GetApproval(ctx, dmAprID)
	if err != nil || updatedDM.Status != "approved" || updatedDM.Body != "Final concise outreach for Bob" {
		t.Fatalf("unexpected persisted approval after A2UI approve: %+v err=%v", updatedDM, err)
	}

	// 3f. Opinion reconciliation decision over A2UI.
	recPart := a2a.NewDataPart(map[string]any{
		"version": a2ui.Version,
		"action": map[string]any{
			"name":              "approval_decide",
			"surfaceId":         "approval_" + recAprID,
			"sourceComponentId": "btn_adopt_synthesis",
			"context": map[string]any{
				"approvalId": recAprID,
				"decision":   "adopt_synthesis",
				"editedBody": "Combined consensus",
				"reason":     "Aligned in weekly sync",
			},
		},
	})
	recPart.MediaType = a2ui.MimeType
	recResp, err := a2uiClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, recPart),
	})
	if err != nil {
		t.Fatalf("a2ui reconciliation decide: %v", err)
	}
	if recResp.(*a2a.Task).Status.State != a2a.TaskStateCompleted || peer.lastReviewAction != "adopt_synthesis" {
		t.Fatalf("expected completed adopt_synthesis, got %#v action=%q", recResp, peer.lastReviewAction)
	}

	// 4. Unsupported catalog list degrades gracefully to plain text.
	unsupportedMsg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("tasks"))
	unsupportedMsg.Metadata = map[string]any{
		a2ui.MetadataClientCapabilitiesKey: map[string]any{
			a2ui.Version: map[string]any{
				"supportedCatalogIds": []any{"https://example.com/unsupported/catalog.json"},
			},
		},
	}
	unsupportedResp, err := a2uiClient.SendMessage(ctx, &a2a.SendMessageRequest{Message: unsupportedMsg})
	if err != nil {
		t.Fatalf("unsupported catalog call: %v", err)
	}
	if got := extractA2UIMessagesFromTask(t, unsupportedResp.(*a2a.Task)); len(got) != 0 {
		t.Fatalf("expected plain-text fallback when client omits Basic Catalog, got %d A2UI parts", len(got))
	}

	// 5. Fail-closed authorization and unknown action checks.
	bobClient, err := a2aclient.NewFromCard(ctx, card,
		a2aclient.WithJSONRPCTransport(&http.Client{
			Transport: &bearerTransport{token: bobTok, base: srv.Client().Transport},
		}),
		a2aclient.WithCallInterceptors(a2aext.NewActivator(a2ui.ExtensionURI)),
	)
	if err != nil {
		t.Fatalf("bob a2ui client: %v", err)
	}
	bobAprResp, err := bobClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("approvals")),
	})
	if err != nil {
		t.Fatalf("bob approvals err: %v", err)
	}
	if bobTask := bobAprResp.(*a2a.Task); bobTask.Status.State != a2a.TaskStateFailed {
		t.Fatalf("non-admin Bob must fail closed on approvals, got %#v", bobTask)
	}

	// Cross-user dev_task_refresh fails closed.
	crossRefresh := a2a.NewDataPart(map[string]any{
		"version": a2ui.Version,
		"action": map[string]any{
			"name":              "dev_task_refresh",
			"surfaceId":         "dev_task_" + createdTaskID,
			"sourceComponentId": "refresh_btn",
			"context":           map[string]any{"taskId": createdTaskID},
		},
	})
	crossResp, err := bobClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, crossRefresh),
	})
	if err != nil {
		t.Fatalf("bob cross dev_task_refresh err: %v", err)
	}
	if crossResp.(*a2a.Task).Status.State != a2a.TaskStateFailed {
		t.Fatalf("Bob must not inspect Alice's dev task over A2UI action, got %#v", crossResp)
	}

	// Admin with mcp_read-only token cannot execute mutating approval_decide over A2UI.
	roClient, err := a2aclient.NewFromCard(ctx, card,
		a2aclient.WithJSONRPCTransport(&http.Client{
			Transport: &bearerTransport{token: aliceReadOnlyTok, base: srv.Client().Transport},
		}),
		a2aclient.WithCallInterceptors(a2aext.NewActivator(a2ui.ExtensionURI)),
	)
	if err != nil {
		t.Fatalf("ro a2ui client: %v", err)
	}
	roDecideResp, err := roClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, decidePart),
	})
	if err != nil {
		t.Fatalf("ro decide err: %v", err)
	}
	if roDecideResp.(*a2a.Task).Status.State != a2a.TaskStateFailed {
		t.Fatalf("mcp_read-only admin must fail closed on approval_decide, got %#v", roDecideResp)
	}

	// Unknown A2UI action fails closed.
	badAction := a2a.NewDataPart(map[string]any{
		"version": a2ui.Version,
		"action": map[string]any{
			"name":              "arbitrary_exec",
			"surfaceId":         "s1",
			"sourceComponentId": "b1",
		},
	})
	badActResp, err := a2uiClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, badAction),
	})
	if err != nil {
		t.Fatalf("unknown action err: %v", err)
	}
	if badActResp.(*a2a.Task).Status.State != a2a.TaskStateFailed {
		t.Fatalf("unknown A2UI action must fail closed, got %#v", badActResp)
	}
}
