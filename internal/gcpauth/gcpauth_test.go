package gcpauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestMetadataTokenProviderCachesAndRefreshes(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing header", http.StatusForbidden)
			return
		}
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"access_token":"tok_1","expires_in":600}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok_2","expires_in":600}`))
	}))
	t.Cleanup(srv.Close)

	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	p := NewMetadataTokenProviderWithURL(srv.URL, srv.Client())
	p.SetClock(func() time.Time { return now })

	t1, err := p.Token(context.Background())
	if err != nil || t1 != "tok_1" {
		t.Fatalf("first token: %q err=%v", t1, err)
	}
	t2, err := p.Token(context.Background())
	if err != nil || t2 != "tok_1" || hits.Load() != 1 {
		t.Fatalf("expected cached token, got %q hits=%d err=%v", t2, hits.Load(), err)
	}
	// Advance past refresh window (within 2 minutes of 10-minute expiry).
	now = now.Add(9 * time.Minute)
	t3, err := p.Token(context.Background())
	if err != nil || t3 != "tok_2" || hits.Load() != 2 {
		t.Fatalf("expected refreshed token tok_2, got %q hits=%d err=%v", t3, hits.Load(), err)
	}
}
