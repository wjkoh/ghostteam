package ghostbook

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGhostbookMCPClient(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"matches":[]}}`))
	}))
	defer srv.Close()

	cli := NewClient(srv.URL, "tok_123")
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
	if err := cli.PatchChapter(context.Background(), "board", "sync", "# Board"); err != nil {
		t.Fatalf("PatchChapter failed: %v", err)
	}
}
