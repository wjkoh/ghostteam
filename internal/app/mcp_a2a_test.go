package app

import (
	"bytes"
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

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeTaskJobRunner struct {
	dispatched []cloudrun.JobRequest
}

func (f *fakeTaskJobRunner) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatched = append(f.dispatched, req)
	return cloudrun.Execution{
		TaskID:       req.TaskID,
		Kind:         req.Kind,
		Name:         "exec-" + req.TaskID,
		ResultGCSURI: "gs://bucket/res.json",
	}, nil
}

type fakePeerAgent struct {
	lastQuery         string
	lastReviewAction  string
	lastReviewActorID int64
	lastRedraftGuide  string
	runner            *fakeTaskJobRunner
	wl                *config.Whitelist
	st                *store.Store
}

func (f *fakePeerAgent) SubmitDevTask(ctx context.Context, ownerID int64, repo, obj string) (store.DevTask, error) {
	allowed := false
	for _, r := range f.wl.SelfImproveRepos {
		if strings.EqualFold(strings.TrimSpace(r), strings.TrimSpace(repo)) {
			allowed = true
			break
		}
	}
	if !allowed {
		return store.DevTask{}, errNotAllowedRepo(repo)
	}
	task, err := f.st.CreateDevTask(ctx, store.DevTask{
		OwnerUserID: ownerID,
		Repo:        repo,
		Objective:   obj,
		Status:      "working",
	})
	if err != nil {
		return store.DevTask{}, err
	}
	if f.runner != nil {
		_, _ = f.runner.DispatchJob(ctx, cloudrun.JobRequest{TaskID: task.ID, Kind: "agent_task"})
	}
	return task, nil
}

func errNotAllowedRepo(repo string) error {
	return &repoErr{repo: repo}
}

type repoErr struct{ repo string }

func (e *repoErr) Error() string {
	return "repository " + e.repo + " is not in self_improve_repos allowlist"
}

func (f *fakePeerAgent) AnswerExternalAgentQuery(_ context.Context, _ int64, question string) (string, error) {
	f.lastQuery = question
	return "Grounded answer for: " + question, nil
}

func (f *fakePeerAgent) ReviewApprovalWithOptions(ctx context.Context, aprID, action, editedBody string, _ []string, reason string, actorID int64) (store.Approval, error) {
	f.lastReviewAction = action
	f.lastReviewActorID = actorID
	status := "rejected"
	if action == "approve" {
		status = "approved"
	}
	if err := f.st.DecideApprovalFull(ctx, aprID, status, actorID, editedBody, "", reason); err != nil {
		return store.Approval{}, err
	}
	return f.st.GetApproval(ctx, aprID)
}

func (f *fakePeerAgent) ReviewOutreachApprovalWithMention(ctx context.Context, aprID, action, editedBody string, editedOptions []string, _ int64, _ bool, reason string, actorID int64) (store.Approval, error) {
	return f.ReviewApprovalWithOptions(ctx, aprID, action, editedBody, editedOptions, reason, actorID)
}

func (f *fakePeerAgent) ReviewGroupPostApproval(ctx context.Context, aprID, action, editedBody string, _ int64, reason string, actorID int64) (store.Approval, error) {
	return f.ReviewApprovalWithOptions(ctx, aprID, action, editedBody, nil, reason, actorID)
}

func (f *fakePeerAgent) ResolveOpinionReconciliation(ctx context.Context, aprID, action, editedBody, reason string, actorID int64) (store.Approval, error) {
	f.lastReviewAction = action
	f.lastReviewActorID = actorID
	if err := f.st.DecideApprovalFull(ctx, aprID, "approved", actorID, editedBody, "", reason); err != nil {
		return store.Approval{}, err
	}
	return f.st.GetApproval(ctx, aprID)
}

func (f *fakePeerAgent) RedraftApproval(ctx context.Context, aprID, extraGuidance string) (store.Approval, error) {
	f.lastRedraftGuide = extraGuidance
	apr, err := f.st.GetApproval(ctx, aprID)
	if err != nil {
		return store.Approval{}, err
	}
	updatedBody := apr.Body + " [redrafted: " + extraGuidance + "]"
	if err := f.st.UpdateApprovalDraft(ctx, aprID, updatedBody, apr.MetadataJSON); err != nil {
		return store.Approval{}, err
	}
	return f.st.GetApproval(ctx, aprID)
}

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if t.token != "" {
		clone.Header.Set("Authorization", "Bearer "+t.token)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func TestMCPDataOnlyAndOfficialA2Av1ClientInterop(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	st, err := store.Open(filepath.Join(t.TempDir(), "mcp_a2a.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	aliceTok, _, err := st.MintUserAPIToken(ctx, 10001, "alice-mac", []string{"mcp_read", "dev_task", "agent_query"})
	if err != nil {
		t.Fatalf("Mint alice: %v", err)
	}
	bobTok, _, err := st.MintUserAPIToken(ctx, 10002, "bob-mac", []string{"mcp_read"})
	if err != nil {
		t.Fatalf("Mint bob: %v", err)
	}

	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:       "priv_alice_1",
		Title:       "Alice Private Call",
		Transcript:  "Confidential raw transcript.",
		SourceKind:  "local_quarantine",
		OwnerUserID: 10001,
		Visibility:  "uploader_only",
	})
	aprID, _ := st.CreateApproval(ctx, store.Approval{Kind: "book_patch", Body: "Test pending patch"})
	dmAprID, _ := st.CreateApproval(ctx, store.Approval{Kind: "proactive_dm", TargetUserID: 10002, Body: "Initial outreach draft"})
	recAprID, _ := st.CreateApproval(ctx, store.Approval{Kind: "opinion_reconciliation", Body: "Opinion A vs Opinion B"})

	runner := &fakeTaskJobRunner{}
	peer := &fakePeerAgent{runner: runner, wl: wl, st: st}
	var srv *httptest.Server
	mux := http.NewServeMux()
	srv = httptest.NewServer(mux)
	defer srv.Close()
	registerMCPAndA2A(mux, wl, st, runner, srv.URL, peer)

	// 1. Official a2a-go/v2 agentcard.Resolver resolves /.well-known/agent-card.json cleanly without auth.
	card, err := agentcard.NewResolver(srv.Client()).Resolve(ctx, srv.URL)
	if err != nil {
		t.Fatalf("agentcard Resolve failed: %v", err)
	}
	if card.Name != "GhostTeam Autonomous Agent" || !card.Capabilities.Streaming || len(card.SupportedInterfaces) == 0 {
		t.Fatalf("unexpected AgentCard: %+v", card)
	}
	if card.SupportedInterfaces[0].URL != srv.URL+"/a2a" {
		t.Fatalf("expected interface URL %s/a2a, got %s", srv.URL, card.SupportedInterfaces[0].URL)
	}
	// Legacy /.well-known/agent.json alias also resolves cleanly.
	if resp, err := srv.Client().Get(srv.URL + "/.well-known/agent.json"); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("legacy agent.json alias failed: err=%v resp=%v", err, resp)
	} else {
		_ = resp.Body.Close()
	}

	// 2. Unauthenticated /mcp and /a2a fail closed with 401.
	for _, ep := range []string{"/mcp", "/a2a"} {
		resp, err := srv.Client().Post(srv.URL+ep, "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatalf("POST %s: %v", ep, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s must fail closed 401 without token, got %d", ep, resp.StatusCode)
		}
	}

	// 3. Official a2aclient.NewFromCard speaks A2A v1.0 JSON-RPC to GhostTeam cleanly.
	aliceA2AClient, err := a2aclient.NewFromCard(ctx, card, a2aclient.WithJSONRPCTransport(&http.Client{
		Transport: &bearerTransport{token: aliceTok, base: srv.Client().Transport},
	}))
	if err != nil {
		t.Fatalf("a2aclient.NewFromCard alice: %v", err)
	}

	// 3a. Knowledge query over official A2A v1.0.
	qResp, err := aliceA2AClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("What changed in Chapter 4?")),
	})
	if err != nil {
		t.Fatalf("A2A knowledge_query failed: %v", err)
	}
	qTask, ok := qResp.(*a2a.Task)
	if !ok || qTask.Status.State != a2a.TaskStateCompleted || peer.lastQuery != "What changed in Chapter 4?" {
		t.Fatalf("expected completed knowledge_query task, got %#v", qResp)
	}
	if len(qTask.Artifacts) == 0 || !strings.Contains(qTask.Artifacts[0].Parts[0].Text(), "Grounded answer for: What changed in Chapter 4?") {
		t.Fatalf("missing grounded answer artifact: %+v", qTask.Artifacts)
	}

	// 3b. Code development delegation over official A2A v1.0 (`dev <repo> <objective>`).
	devResp, err := aliceA2AClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("dev acme/ghostteam Add readiness metric")),
	})
	if err != nil {
		t.Fatalf("A2A code_development failed: %v", err)
	}
	devTask, ok := devResp.(*a2a.Task)
	if !ok || devTask.Status.State != a2a.TaskStateCompleted || len(runner.dispatched) != 1 {
		t.Fatalf("expected completed dev task dispatch, got %#v dispatched=%d", devResp, len(runner.dispatched))
	}

	// 3c. Unallowlisted repo fails closed on A2A.
	badRepoResp, err := aliceA2AClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("dev evil/other-repo pwn")),
	})
	if err != nil {
		t.Fatalf("A2A bad repo call err: %v", err)
	}
	badTask, ok := badRepoResp.(*a2a.Task)
	if !ok || badTask.Status.State != a2a.TaskStateFailed {
		t.Fatalf("expected failed task for unallowlisted repo, got %#v", badRepoResp)
	}

	// 3d. Bob lacking dev_task scope is blocked from code_development on A2A.
	bobA2AClient, err := a2aclient.NewFromCard(ctx, card, a2aclient.WithJSONRPCTransport(&http.Client{
		Transport: &bearerTransport{token: bobTok, base: srv.Client().Transport},
	}))
	if err != nil {
		t.Fatalf("a2aclient.NewFromCard bob: %v", err)
	}
	bobDevResp, err := bobA2AClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("dev acme/ghostteam unauthorized")),
	})
	if err != nil {
		t.Fatalf("Bob A2A dev call err: %v", err)
	}
	bobDevTask, ok := bobDevResp.(*a2a.Task)
	if !ok || bobDevTask.Status.State != a2a.TaskStateFailed {
		t.Fatalf("expected failed task for Bob without dev_task scope, got %#v", bobDevResp)
	}

	// 4. Clean Data-Only /mcp: exposes ONLY deterministic data/export tools (zero submit_dev_task or ask_ghostteam).
	postMCP := func(token string, body any) string {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return buf.String()
	}

	toolsBody := postMCP(aliceTok, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{}})
	for _, want := range []string{"list_my_meetings", "get_my_meeting_bundle", "list_my_private_notes", "ack_private_export", "list_pending_approvals", "get_approval", "review_approval", "redraft_approval"} {
		if !strings.Contains(toolsBody, want) {
			t.Fatalf("expected MCP tool %q in tools/list, got %s", want, toolsBody)
		}
	}
	bobToolsBody := postMCP(bobTok, map[string]any{"jsonrpc": "2.0", "id": 10, "method": "tools/list", "params": map[string]any{}})
	for _, adminOnly := range []string{"list_pending_approvals", "get_approval", "review_approval", "redraft_approval"} {
		if strings.Contains(bobToolsBody, adminOnly) {
			t.Fatalf("non-admin Bob must not see admin MCP tool %q in tools/list: %s", adminOnly, bobToolsBody)
		}
	}
	for _, forbidden := range []string{"submit_dev_task", "ask_ghostteam", "get_dev_task_status"} {
		if strings.Contains(toolsBody, forbidden) {
			t.Fatalf("MCP must stay strictly data-only (found %q in %s)", forbidden, toolsBody)
		}
	}

	// 4a. Alice reads her uploader_only bundle; Bob gets isError forbidden.
	aliceBundle := postMCP(aliceTok, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "get_my_meeting_bundle", "arguments": map[string]any{"bot_id": "priv_alice_1"}},
	})
	if !strings.Contains(aliceBundle, "Confidential raw transcript.") {
		t.Fatalf("Alice should read her own private bundle: %s", aliceBundle)
	}
	bobBundle := postMCP(bobTok, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "get_my_meeting_bundle", "arguments": map[string]any{"bot_id": "priv_alice_1"}},
	})
	if !strings.Contains(bobBundle, `"isError":true`) || strings.Contains(bobBundle, "Confidential raw transcript.") {
		t.Fatalf("Bob must be blocked from Alice's private bundle: %s", bobBundle)
	}

	// 4b. list_pending_approvals is strictly pilot_admin only.
	if res := postMCP(aliceTok, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": map[string]any{"name": "list_pending_approvals", "arguments": map[string]any{}}}); !strings.Contains(res, "Test pending patch") {
		t.Fatalf("admin Alice should read pending approvals: %s", res)
	}
	if res := postMCP(bobTok, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "tools/call", "params": map[string]any{"name": "list_pending_approvals", "arguments": map[string]any{}}}); !strings.Contains(res, `"isError":true`) {
		t.Fatalf("non-admin Bob must be blocked from list_pending_approvals: %s", res)
	}

	// 4c. get_approval, redraft_approval, and review_approval are strictly pilot_admin only and support all actions.
	for _, toolName := range []string{"get_approval", "review_approval", "redraft_approval"} {
		res := postMCP(bobTok, map[string]any{
			"jsonrpc": "2.0", "id": 6, "method": "tools/call",
			"params": map[string]any{"name": toolName, "arguments": map[string]any{"approval_id": aprID, "action": "approve"}},
		})
		if !strings.Contains(res, `"isError":true`) || !strings.Contains(res, "pilot_admin required") {
			t.Fatalf("non-admin Bob must be blocked from %s: %s", toolName, res)
		}
	}
	getRes := postMCP(aliceTok, map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": "get_approval", "arguments": map[string]any{"approval_id": aprID}},
	})
	if !strings.Contains(getRes, "Test pending patch") || !strings.Contains(getRes, `\"requires_user_confirmation\":true`) {
		t.Fatalf("admin Alice get_approval unexpected response: %s", getRes)
	}
	redraftRes := postMCP(aliceTok, map[string]any{
		"jsonrpc": "2.0", "id": 8, "method": "tools/call",
		"params": map[string]any{"name": "redraft_approval", "arguments": map[string]any{"approval_id": dmAprID, "extra_guidance": "make it concise"}},
	})
	if !strings.Contains(redraftRes, "make it concise") || peer.lastRedraftGuide != "make it concise" {
		t.Fatalf("admin Alice redraft_approval failed: %s", redraftRes)
	}
	approveRes := postMCP(aliceTok, map[string]any{
		"jsonrpc": "2.0", "id": 9, "method": "tools/call",
		"params": map[string]any{"name": "review_approval", "arguments": map[string]any{"approval_id": aprID, "action": "approve", "reason": "looks good"}},
	})
	if !strings.Contains(approveRes, `\"Status\":\"approved\"`) || peer.lastReviewActorID != 10001 {
		t.Fatalf("admin Alice review_approval approve failed: %s", approveRes)
	}
	recRes := postMCP(aliceTok, map[string]any{
		"jsonrpc": "2.0", "id": 11, "method": "tools/call",
		"params": map[string]any{"name": "review_approval", "arguments": map[string]any{"approval_id": recAprID, "action": "adopt_synthesis", "edited_body": "Combined thesis"}},
	})
	if !strings.Contains(recRes, "Combined thesis") || peer.lastReviewAction != "adopt_synthesis" {
		t.Fatalf("admin Alice review_approval opinion_reconciliation failed: %s", recRes)
	}
}
