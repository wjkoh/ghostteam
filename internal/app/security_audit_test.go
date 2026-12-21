package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/store"
)

func TestSecurityAuditA2ATaskIsolationMCPWriteScopesAndBindFailure(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "app_sec.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	// Admin token with ONLY mcp_read must NOT invoke mutating MCP tools.
	aliceReadOnlyTok, _, err := st.MintUserAPIToken(ctx, 10001, "alice-ro", []string{"mcp_read"})
	if err != nil {
		t.Fatalf("Mint alice ro: %v", err)
	}
	aliceFullTok, _, err := st.MintUserAPIToken(ctx, 10001, "alice-full", []string{"mcp_read", "agent_query", "dev_task"})
	if err != nil {
		t.Fatalf("Mint alice full: %v", err)
	}
	bobTok, _, err := st.MintUserAPIToken(ctx, 10002, "bob-query", []string{"agent_query"})
	if err != nil {
		t.Fatalf("Mint bob: %v", err)
	}

	aprID, _ := st.CreateApproval(ctx, store.Approval{Kind: "book_patch", Body: "Pending patch"})
	runner := &fakeTaskJobRunner{}
	peer := &fakePeerAgent{runner: runner, wl: wl, st: st}

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	registerMCPAndA2A(mux, wl, st, runner, srv.URL, peer)

	// 1. Admin with mcp_read-only token is blocked from review_approval and redraft_approval.
	for _, toolName := range []string{"review_approval", "redraft_approval"} {
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": toolName, "arguments": map[string]any{"approval_id": aprID, "action": "approve"}},
		})
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+aliceReadOnlyTok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("POST /mcp %s: %v", toolName, err)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		_ = resp.Body.Close()
		if !strings.Contains(buf.String(), `"isError":true`) || !strings.Contains(buf.String(), "write scope required") {
			t.Fatalf("expected write scope rejection for %s with mcp_read-only token, got %s", toolName, buf.String())
		}
	}

	// 2. A2A cross-user task isolation: Alice creates a task; Bob cannot GetTask Alice's task ID.
	card, err := agentcard.NewResolver(srv.Client()).Resolve(ctx, srv.URL)
	if err != nil {
		t.Fatalf("Resolve card: %v", err)
	}
	aliceClient, err := a2aclient.NewFromCard(ctx, card, a2aclient.WithJSONRPCTransport(&http.Client{
		Transport: &bearerTransport{token: aliceFullTok, base: srv.Client().Transport},
	}))
	if err != nil {
		t.Fatalf("alice a2a client: %v", err)
	}
	bobClient, err := a2aclient.NewFromCard(ctx, card, a2aclient.WithJSONRPCTransport(&http.Client{
		Transport: &bearerTransport{token: bobTok, base: srv.Client().Transport},
	}))
	if err != nil {
		t.Fatalf("bob a2a client: %v", err)
	}
	roClient, err := a2aclient.NewFromCard(ctx, card, a2aclient.WithJSONRPCTransport(&http.Client{
		Transport: &bearerTransport{token: aliceReadOnlyTok, base: srv.Client().Transport},
	}))
	if err != nil {
		t.Fatalf("ro a2a client: %v", err)
	}

	// 2a. mcp_read-only token cannot run knowledge_query over A2A.
	roResp, err := roClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("secret query")),
	})
	if err != nil {
		t.Fatalf("ro SendMessage err: %v", err)
	}
	if roTask, ok := roResp.(*a2a.Task); !ok || roTask.Status.State != a2a.TaskStateFailed {
		t.Fatalf("expected mcp_read-only token to fail knowledge_query, got %#v", roResp)
	}

	// 2b. Alice runs a query; Alice can GetTask; Bob gets not-found on Alice's task ID.
	aliceResp, err := aliceClient.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Alice confidential query")),
	})
	if err != nil {
		t.Fatalf("alice SendMessage: %v", err)
	}
	aliceTask, ok := aliceResp.(*a2a.Task)
	if !ok || aliceTask.ID == "" {
		t.Fatalf("expected Task from Alice, got %#v", aliceResp)
	}
	if got, gErr := aliceClient.GetTask(ctx, &a2a.GetTaskRequest{ID: aliceTask.ID}); gErr != nil || got.ID != aliceTask.ID {
		t.Fatalf("Alice should read own A2A task, got %+v err=%v", got, gErr)
	}
	if got, gErr := bobClient.GetTask(ctx, &a2a.GetTaskRequest{ID: aliceTask.ID}); gErr == nil {
		t.Fatalf("IDOR vulnerability: Bob read Alice's A2A task: %+v", got)
	}

	// 3. RunServe returns promptly without deadlocking when net.Listen fails on an occupied address.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy port: %v", err)
	}
	defer func() { _ = occupied.Close() }()

	done := make(chan error, 1)
	go func() {
		done <- RunServe(context.Background(), ServerConfig{
			WhitelistPath:   filepath.Join("..", "..", "examples", "whitelist.example.json"),
			DBPath:          filepath.Join(t.TempDir(), "bind_fail.db"),
			ListenAddr:      occupied.Addr().String(),
			PprofListenAddr: "off",
		}, nil)
	}()
	select {
	case bindErr := <-done:
		if bindErr == nil {
			t.Fatal("expected bind error on occupied port")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunServe deadlocked on net.Listen error")
	}
}
