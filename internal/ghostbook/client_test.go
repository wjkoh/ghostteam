package ghostbook

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGhostbookMCPClient(t *testing.T) {
	var gotAuth string
	var gotOldText, gotNewText, gotExpectedSHA, gotPatchAuthor, gotCreateAuthor string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var req struct {
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.WriteHeader(http.StatusOK)
		switch req.Params.Name {
		case "read_chapter":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"{\"slug\":\"board\",\"revision_sha\":\"abc1234\",\"content_markdown\":\"# Chapter\\n\\nExisting ending paragraph.\"}"}]}}`))
		case "patch_chapter":
			if v, ok := req.Params.Arguments["old_text"].(string); ok {
				gotOldText = v
			}
			if v, ok := req.Params.Arguments["new_text"].(string); ok {
				gotNewText = v
			}
			if v, ok := req.Params.Arguments["expected_revision_sha"].(string); ok {
				gotExpectedSHA = v
			}
			if v, ok := req.Params.Arguments["author_name"].(string); ok {
				gotPatchAuthor = v
			}
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":5,"result":{"content":[{"type":"text","text":"{\"commit_sha\":\"def5678\"}"}]}}`))
		case "create_chapter":
			if v, ok := req.Params.Arguments["author_name"].(string); ok {
				gotCreateAuthor = v
			}
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":8,"result":{"content":[{"type":"text","text":"{\"commit_sha\":\"ghi9012\"}"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"matches":[]}}`))
		}
	}))
	defer srv.Close()

	cli := NewClient(srv.URL, "tok_123")
	cli.SetAuthorName("Acme GhostTeam")
	out, err := cli.Search(context.Background(), "rails")
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if gotAuth != "Bearer tok_123" {
		t.Fatalf("unexpected auth header: %q", gotAuth)
	}
	if out == "" {
		t.Fatal("expected non-empty MCP response")
	}
	ch, err := cli.ReadChapter(context.Background(), "board")
	if err != nil || ch == "" {
		t.Fatalf("ReadChapter failed: ch=%q err=%v", ch, err)
	}
	if err := cli.PatchChapter(context.Background(), "board", "sync", "### Added Section"); err != nil {
		t.Fatalf("PatchChapter failed: %v", err)
	}
	if gotOldText != "Existing ending paragraph." || !strings.Contains(gotNewText, "### Added Section") || gotExpectedSHA != "abc1234" {
		t.Fatalf("expected surgical append via read_chapter anchor, got old=%q new=%q sha=%q", gotOldText, gotNewText, gotExpectedSHA)
	}
	if _, err := cli.TableOfContents(context.Background()); err != nil {
		t.Fatalf("TableOfContents failed: %v", err)
	}
	if err := cli.PatchChapterSurgical(context.Background(), "04-rails", "update", "sha123", "old", "new"); err != nil {
		t.Fatalf("PatchChapterSurgical failed: %v", err)
	}
	if err := cli.CreateChapter(context.Background(), "briefing-2026-12-16-demo", "Briefing: Dec 16 Demo", "appendix-g", "", "add briefing", "# Briefing"); err != nil {
		t.Fatalf("CreateChapter failed: %v", err)
	}
	if gotPatchAuthor != "Acme GhostTeam" || gotCreateAuthor != "Acme GhostTeam" {
		t.Fatalf("expected author_name passed to patch_chapter and create_chapter, got patch=%q create=%q", gotPatchAuthor, gotCreateAuthor)
	}
	unwrapped, err := unwrapMCPText("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"hello world\"}]}}\n")
	if err != nil || unwrapped != "hello world" {
		t.Fatalf("expected unwrapped SSE MCP text, got %q err=%v", unwrapped, err)
	}
	if _, err := unwrapMCPText(`{"jsonrpc":"2.0","id":2,"result":{"isError":true,"content":[{"type":"text","text":"old_text is required"}]}}`); err == nil || !strings.Contains(err.Error(), "old_text is required") {
		t.Fatalf("expected MCP isError to fail closed with Go error, got %v", err)
	}
	if _, err := unwrapMCPText(`{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"invalid params"}}`); err == nil || !strings.Contains(err.Error(), "invalid params") {
		t.Fatalf("expected JSON-RPC error to fail closed with Go error, got %v", err)
	}
	if _, err := cli.ListRecentChanges(context.Background(), 5); err != nil {
		t.Fatalf("ListRecentChanges failed: %v", err)
	}
	if _, err := cli.GetCommitDiff(context.Background(), "abc1234"); err != nil {
		t.Fatalf("GetCommitDiff failed: %v", err)
	}
}

func TestClientOntologyAndToolsList(t *testing.T) {
	var gotUpdateAuthor string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case rpc.Method == "tools/list":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":9,"result":{"tools":[{"name":"read_chapter"},{"name":"query_graph"},{"name":"update_ontology"}]}}`))
		case rpc.Params.Name == "query_graph":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":10,"result":{"content":[{"type":"text","text":"{\"nodes\":[{\"id\":\"entity:acme\"}]}"}]}}`))
		case rpc.Params.Name == "update_ontology":
			gotUpdateAuthor, _ = rpc.Params.Arguments["author_name"].(string)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":11,"result":{"content":[{"type":"text","text":"{\"entity_count\":1,\"relation_count\":0}"}]}}`))
		default:
			http.Error(w, "unexpected rpc", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	cli := NewClient(srv.URL, "secret")
	cli.SetAuthorName("Acme GhostTeam")

	tools, err := cli.ListMCPTools(context.Background())
	if err != nil || len(tools) != 3 || tools[2] != "update_ontology" {
		t.Fatalf("ListMCPTools unexpected: %v err=%v", tools, err)
	}
	res, err := cli.QueryGraph(context.Background(), map[string]any{"query": "acme"})
	if err != nil || !strings.Contains(res, "entity:acme") {
		t.Fatalf("QueryGraph unexpected: %q err=%v", res, err)
	}
	up, err := cli.UpdateOntology(context.Background(), map[string]any{"commit_message": "seed ontology"})
	if err != nil || !strings.Contains(up, "entity_count") || gotUpdateAuthor != "Acme GhostTeam" {
		t.Fatalf("UpdateOntology unexpected: %q author=%q err=%v", up, gotUpdateAuthor, err)
	}
}

func TestClientOntologyTyped(t *testing.T) {
	var gotQueryArgs map[string]any
	var gotUpdateArgs map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		w.Header().Set("Content-Type", "application/json")
		switch rpc.Params.Name {
		case "query_graph":
			gotQueryArgs = rpc.Params.Arguments
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":10,"result":{"content":[{"type":"text","text":"{\"nodes\":[{\"id\":\"entity:acme\",\"type\":\"organization\",\"name\":\"Acme Corp\",\"aliases\":[\"Acme\"]}],\"edges\":[{\"from\":\"alice-smith\",\"type\":\"works_at\",\"to\":\"acme\"}],\"total_nodes\":1,\"total_edges\":1}"}]}}`))
		case "update_ontology":
			gotUpdateArgs = rpc.Params.Arguments
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":11,"result":{"content":[{"type":"text","text":"{\"commit_sha\":\"abc999\",\"revision_sha\":\"abc999\",\"entity_count\":2,\"relation_count\":1}"}]}}`))
		default:
			http.Error(w, "unexpected rpc", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	cli := NewClient(srv.URL, "tok_test")
	cli.SetAuthorName("Acme GhostTeam")

	qResp, err := cli.QueryGraphTyped(context.Background(), GraphQueryRequest{
		Query:      "acme",
		EntityType: "organization",
		Limit:      25,
	})
	if err != nil {
		t.Fatalf("QueryGraphTyped failed: %v", err)
	}
	if len(qResp.Nodes) != 1 || qResp.Nodes[0].ID != "entity:acme" || len(qResp.Edges) != 1 {
		t.Fatalf("unexpected QueryGraphTyped response: %+v", qResp)
	}
	if gotQueryArgs["query"] != "acme" || gotQueryArgs["entity_type"] != "organization" {
		t.Fatalf("unexpected query_graph args: %+v", gotQueryArgs)
	}

	uResp, err := cli.UpdateOntologyTyped(context.Background(), OntologyUpdateRequest{
		ExpectedRevisionSHA: "rev123",
		EntityTypes:         []string{"person", "organization"},
		RelationTypes:       []string{"works_at"},
		Entities: []OntologyEntity{
			{ID: "alice-smith", Type: "person", Name: "Alice Smith", Aliases: []string{"Alice"}, PrimaryChapterSlug: "01-team"},
		},
		Relations: []OntologyRelation{
			{From: "alice-smith", Type: "works_at", To: "acme", SourceSlug: "01-team"},
		},
		CommitMessage: "sync ontology for acme",
	})
	if err != nil {
		t.Fatalf("UpdateOntologyTyped failed: %v", err)
	}
	if uResp.CommitSHA != "abc999" || uResp.EntityCount != 2 || uResp.RelationCount != 1 {
		t.Fatalf("unexpected UpdateOntologyTyped response: %+v", uResp)
	}
	if gotUpdateArgs["expected_revision_sha"] != "rev123" || gotUpdateArgs["commit_message"] != "sync ontology for acme" || gotUpdateArgs["author_name"] != "Acme GhostTeam" {
		t.Fatalf("unexpected update_ontology args: %+v", gotUpdateArgs)
	}
}

func TestAuditBookHealth(t *testing.T) {
	var gotTool string
	var gotMaxFindings float64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			t.Fatalf("decode rpc: %v", err)
		}
		gotTool = rpc.Params.Name
		gotMaxFindings, _ = rpc.Params.Arguments["max_findings"].(float64)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":12,"result":{"content":[{"type":"text","text":"{\"findings\":[{\"kind\":\"broken_link\",\"slug\":\"01-ops\"}]}"}]}}`))
	}))
	defer srv.Close()

	cli := NewClient(srv.URL, "test-token")
	out, err := cli.AuditBookHealth(context.Background(), 15)
	if err != nil {
		t.Fatalf("AuditBookHealth failed: %v", err)
	}
	if gotTool != "audit_book_health" || gotMaxFindings != 15 {
		t.Fatalf("unexpected MCP call: tool=%q max_findings=%v", gotTool, gotMaxFindings)
	}
	if !strings.Contains(out, "broken_link") {
		t.Fatalf("unexpected AuditBookHealth output: %s", out)
	}
}
