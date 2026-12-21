package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestSecurityAuditMCPAllowlistAndInitRetry(t *testing.T) {
	var initAttempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "initialize" {
			if initAttempts.Add(1) == 1 {
				http.Error(w, "transient error", http.StatusServiceUnavailable)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2025-03-26"}}`))
		case "tools/list":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"allowed_tool","description":"ok"}]}}`))
		case "tools/call":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"ok"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","result":{}}`))
		}
	}))
	defer srv.Close()

	cli := NewClient(ServerConfig{
		Name:         "demo",
		URL:          srv.URL,
		AllowedTools: []string{"allowed_tool"},
	})
	cli.SetHTTPClient(srv.Client())

	// Non-allowlisted direct CallTool must fail closed.
	if _, err := cli.CallTool(context.Background(), "forbidden_tool", nil); err == nil {
		t.Fatal("expected non-allowlisted CallTool to fail closed")
	}

	// First ensureInitialized fails transiently; second call must retry and succeed.
	cli.ensureInitialized(context.Background())
	if initAttempts.Load() != 1 {
		t.Fatalf("expected 1 init attempt, got %d", initAttempts.Load())
	}
	cli.ensureInitialized(context.Background())
	if initAttempts.Load() != 2 {
		t.Fatalf("expected retry on second ensureInitialized after transient failure, got %d", initAttempts.Load())
	}
	cli.ensureInitialized(context.Background())
	if initAttempts.Load() != 2 {
		t.Fatalf("expected cached initialized state after success, got %d", initAttempts.Load())
	}
}
