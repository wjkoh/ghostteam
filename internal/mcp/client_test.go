package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMCPRegistryDiscoverAndCall(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok_mcp" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "tools/list":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"search_docs","description":"Search internal docs","inputSchema":{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"query":{"type":"string","description":"Search query"},"tags":{"type":["null","array"],"items":{"type":"string"}}},"required":["query"]}},{"name":"delete_all","description":"Dangerous delete","inputSchema":{"type":"object"}}]}}`))
		case "tools/call":
			if req.Params.Name == "search_docs" {
				if req.Params.Arguments["query"] == "fail" {
					_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"isError":true,"content":[{"type":"text","text":"query rejected"}]}}`))
					return
				}
				_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"matched doc 42\"}]}}\n"))
				return
			}
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"error":{"code":-32601,"message":"method not found"}}`))
		}
	}))
	defer srv.Close()

	reg := NewRegistry([]ServerConfig{
		{
			Name:         "acme-kb",
			URL:          srv.URL,
			BearerToken:  "tok_mcp",
			ReadOnly:     true,
			AllowedTools: []string{"search_docs"},
		},
	})
	tools, errs := reg.DiscoverAll(context.Background())
	if len(errs) != 0 || len(tools) != 1 {
		t.Fatalf("expected 1 allowed discovered tool and 0 errs, got tools=%+v errs=%v", tools, errs)
	}
	if tools[0].FullName != "mcp_acme_kb_search_docs" {
		t.Fatalf("unexpected tool full name: %q", tools[0].FullName)
	}
	if tools[0].Parameters["type"] != "OBJECT" {
		t.Fatalf("expected normalized Vertex OBJECT schema, got %+v", tools[0].Parameters)
	}
	if _, hasSchema := tools[0].Parameters["$schema"]; hasSchema {
		t.Fatal("normalized schema must strip $schema")
	}

	out, err := reg.Call(context.Background(), "mcp_acme_kb_search_docs", map[string]any{"query": "rails"}, true)
	if err != nil || out != "matched doc 42" {
		t.Fatalf("expected SSE MCP result, got out=%q err=%v", out, err)
	}
	if _, err := reg.Call(context.Background(), "mcp_acme_kb_search_docs", map[string]any{"query": "fail"}, true); err == nil || !strings.Contains(err.Error(), "query rejected") {
		t.Fatalf("expected isError failure, got %v", err)
	}
}

func TestMCPStatefulSessionHandshake(t *testing.T) {
	t.Parallel()
	var sawSessionOnList, sawSessionOnCall bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess_acme_42")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}`))
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") != "sess_acme_42" {
				http.Error(w, "missing session id", http.StatusBadRequest)
				return
			}
			sawSessionOnList = true
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"ping","description":"Ping","inputSchema":{"type":"object"}}]}}`))
		case "tools/call":
			if r.Header.Get("Mcp-Session-Id") != "sess_acme_42" {
				http.Error(w, "missing session id", http.StatusBadRequest)
				return
			}
			sawSessionOnCall = true
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"pong"}]}}`))
		}
	}))
	defer srv.Close()

	cli := NewClient(ServerConfig{Name: "stateful", URL: srv.URL, ReadOnly: true})
	tools, err := cli.DiscoverTools(context.Background())
	if err != nil || len(tools) != 1 {
		t.Fatalf("DiscoverTools stateful failed: tools=%+v err=%v", tools, err)
	}
	res, err := cli.CallTool(context.Background(), "ping", nil)
	if err != nil || res != "pong" {
		t.Fatalf("CallTool stateful failed: res=%q err=%v", res, err)
	}
	if !sawSessionOnList || !sawSessionOnCall {
		t.Fatalf("expected Mcp-Session-Id sent on list=%v and call=%v", sawSessionOnList, sawSessionOnCall)
	}
}

func TestMCPClientDefaultAndClampedTimeout(t *testing.T) {
	t.Parallel()
	if got := NewClient(ServerConfig{Name: "bd", URL: "https://mcp.example.com"}).http.Timeout; got != 75*time.Second {
		t.Fatalf("expected default 75s timeout, got %v", got)
	}
	if got := NewClient(ServerConfig{Name: "bd", URL: "https://mcp.example.com", TimeoutSeconds: 90}).http.Timeout; got != 90*time.Second {
		t.Fatalf("expected custom 90s timeout, got %v", got)
	}
	if got := NewClient(ServerConfig{Name: "bd", URL: "https://mcp.example.com", TimeoutSeconds: 1}).http.Timeout; got != 5*time.Second {
		t.Fatalf("expected clamped 5s min timeout, got %v", got)
	}
	if got := NewClient(ServerConfig{Name: "bd", URL: "https://mcp.example.com", TimeoutSeconds: 999}).http.Timeout; got != 180*time.Second {
		t.Fatalf("expected clamped 180s max timeout, got %v", got)
	}
}
