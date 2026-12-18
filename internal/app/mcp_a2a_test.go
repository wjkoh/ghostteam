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

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeTaskJobRunner struct {
	dispatched []cloudrun.JobRequest
}

func (f *fakeTaskJobRunner) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatched = append(f.dispatched, req)
	return cloudrun.Execution{Name: "exec/dev-1", TaskID: req.TaskID, Kind: req.Kind}, nil
}

func TestMCPPrivateExportAndA2ADevTaskEndpoints(t *testing.T) {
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

	aliceTok, _, err := st.MintUserAPIToken(ctx, 10001, "alice-cli", []string{"mcp_read", "dev_task"})
	if err != nil {
		t.Fatalf("Mint alice: %v", err)
	}
	bobTok, _, err := st.MintUserAPIToken(ctx, 10002, "bob-cli", []string{"mcp_read"})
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

	runner := &fakeTaskJobRunner{}
	mux := http.NewServeMux()
	registerMCPAndA2A(mux, wl, st, runner, "https://team.example.com")

	// 1. Agent Card discovery works without auth and leaks zero PII.
	cardReq := httptest.NewRequest(http.MethodGet, "/.well-known/agent.json", nil)
	cardW := httptest.NewRecorder()
	mux.ServeHTTP(cardW, cardReq)
	if cardW.Code != http.StatusOK || !strings.Contains(cardW.Body.String(), "https://team.example.com/a2a") {
		t.Fatalf("Agent Card failed: code=%d body=%s", cardW.Code, cardW.Body.String())
	}

	// 2. Unauthenticated /mcp and /a2a fail closed with 401.
	for _, ep := range []string{"/mcp", "/a2a"} {
		req := httptest.NewRequest(http.MethodPost, ep, strings.NewReader(`{}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s must fail closed 401 without token, got %d", ep, w.Code)
		}
	}

	postRPC := func(path, token string, body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	// 3. Alice reads her uploader_only meeting bundle over /mcp; Bob gets isError forbidden!
	wAlice := postRPC("/mcp", aliceTok, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "get_my_meeting_bundle", "arguments": map[string]any{"bot_id": "priv_alice_1"}},
	})
	if wAlice.Code != http.StatusOK || !strings.Contains(wAlice.Body.String(), "Confidential raw transcript.") {
		t.Fatalf("Alice should read her own private bundle: %s", wAlice.Body.String())
	}
	wBob := postRPC("/mcp", bobTok, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "get_my_meeting_bundle", "arguments": map[string]any{"bot_id": "priv_alice_1"}},
	})
	if !strings.Contains(wBob.Body.String(), `"isError":true`) || strings.Contains(wBob.Body.String(), "Confidential raw transcript.") {
		t.Fatalf("Bob must be blocked from Alice's private bundle: %s", wBob.Body.String())
	}

	// 4. Bob lacks dev_task scope -> /a2a rejects 401; Alice dispatches allowlisted repo via A2A tasks/send!
	wBobA2A := postRPC("/a2a", bobTok, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tasks/send", "params": map[string]any{"repo": "acme/ghostteam", "objective": "fix"}})
	if wBobA2A.Code != http.StatusUnauthorized {
		t.Fatalf("Bob without dev_task scope must get 401 on /a2a, got %d", wBobA2A.Code)
	}
	wA2ASend := postRPC("/a2a", aliceTok, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tasks/send",
		"params": map[string]any{
			"metadata": map[string]string{"repo": "acme/ghostteam"},
			"message":  map[string]any{"parts": []map[string]string{{"text": "Add /readyz latency metric"}}},
		},
	})
	if wA2ASend.Code != http.StatusOK || !strings.Contains(wA2ASend.Body.String(), `"state":"working"`) || len(runner.dispatched) != 1 {
		t.Fatalf("A2A tasks/send failed: code=%d body=%s dispatched=%d", wA2ASend.Code, wA2ASend.Body.String(), len(runner.dispatched))
	}

	// 5. Unallowlisted repo rejected fail-closed on /a2a.
	wBadRepo := postRPC("/a2a", aliceTok, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "tasks/send",
		"params": map[string]any{"repo": "evil/other-repo", "objective": "pwn"},
	})
	if !strings.Contains(wBadRepo.Body.String(), "not in self_improve_repos allowlist") {
		t.Fatalf("expected unallowlisted repo blocked, got %s", wBadRepo.Body.String())
	}

	// 6. list_pending_approvals is strictly pilot_admin only.
	_, _ = st.CreateApproval(ctx, store.Approval{Kind: "book_patch", Body: "Test pending patch"})
	wAdminApr := postRPC("/mcp", aliceTok, map[string]any{
		"jsonrpc": "2.0", "id": 6, "method": "tools/call",
		"params": map[string]any{"name": "list_pending_approvals", "arguments": map[string]any{}},
	})
	if !strings.Contains(wAdminApr.Body.String(), "Test pending patch") {
		t.Fatalf("admin should read pending approvals via /mcp: %s", wAdminApr.Body.String())
	}
	wBobApr := postRPC("/mcp", bobTok, map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": "list_pending_approvals", "arguments": map[string]any{}},
	})
	if !strings.Contains(wBobApr.Body.String(), `"isError":true`) {
		t.Fatalf("non-admin Bob must be blocked from list_pending_approvals: %s", wBobApr.Body.String())
	}
}

type fakePeerAgent struct {
	lastQuery string
}

func (f *fakePeerAgent) SubmitDevTask(_ context.Context, ownerID int64, repo, obj string) (store.DevTask, error) {
	return store.DevTask{ID: "dev_peer_1", OwnerUserID: ownerID, Repo: repo, Objective: obj, Status: "working"}, nil
}

func (f *fakePeerAgent) AnswerExternalAgentQuery(_ context.Context, _ int64, question string) (string, error) {
	f.lastQuery = question
	return "Grounded answer for: " + question, nil
}

func TestMCPAndA2AKnowledgeQueryWithPeer(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "peer_mcp.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	tok, _, err := st.MintUserAPIToken(ctx, 10001, "agy", []string{"mcp_read", "dev_task"})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	peer := &fakePeerAgent{}
	mux := http.NewServeMux()
	registerMCPAndA2A(mux, wl, st, nil, "https://team.example.com", peer)

	post := func(path string, body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	wMCP := post("/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "ask_ghostteam", "arguments": map[string]any{"question": "What changed in Chapter 4?"}},
	})
	if !strings.Contains(wMCP.Body.String(), "Grounded answer for: What changed in Chapter 4?") {
		t.Fatalf("ask_ghostteam via /mcp failed: %s", wMCP.Body.String())
	}

	wA2A := post("/a2a", map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tasks/send",
		"params": map[string]any{
			"skill":   "knowledge_query",
			"message": map[string]any{"parts": []map[string]string{{"text": "Summarize latest sync"}}},
		},
	})
	if !strings.Contains(wA2A.Body.String(), "Grounded answer for: Summarize latest sync") || !strings.Contains(wA2A.Body.String(), `"state":"completed"`) {
		t.Fatalf("knowledge_query via /a2a failed: %s", wA2A.Body.String())
	}
}
