package scout

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeBook struct {
	searches []string
	resp     string
}

func (f *fakeBook) Search(_ context.Context, query string) (string, error) {
	f.searches = append(f.searches, query)
	return f.resp, nil
}

func (f *fakeBook) TableOfContents(_ context.Context) (string, error)       { return "", nil }
func (f *fakeBook) ReadChapter(_ context.Context, _ string) (string, error) { return "", nil }
func (f *fakeBook) PatchChapter(_ context.Context, _, _, _ string) error    { return nil }
func (f *fakeBook) PatchChapterSurgical(_ context.Context, _, _, _, _, _ string) error {
	return nil
}

func TestScoutPrechecksGhostbookAndEnforcesDailyBudgetCeiling(t *testing.T) {
	var secHits, masHits, acraHits, ofacHits, bdHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sec":
			secHits.Add(1)
			_, _ = w.Write([]byte(`{"hits":{"total":1,"filing":"Form D"}}`))
		case "/mas":
			masHits.Add(1)
			_, _ = w.Write([]byte(`{"institution":"Acme Capital","status":"licensed"}`))
		case "/acra":
			acraHits.Add(1)
			_, _ = w.Write([]byte(`{"uen":"202600001A","status":"live"}`))
		case "/ofac":
			ofacHits.Add(1)
			_, _ = w.Write([]byte(`{"matches":0}`))
		case "/brightdata":
			bdHits.Add(1)
			if r.Header.Get("Authorization") != "Bearer bd_test_key" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"snippet":"Public press verified"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "scout.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	book := &fakeBook{resp: `{"matches":["04-rails"]}`}
	sc := New(book, st, Config{
		DailyBudgetUSD:    15.0,
		BrightDataAPIKey:  "bd_test_key",
		BrightDataZone:    "serp_zone",
		BrightDataCostUSD: 8.0,
		SECEndpoint:       srv.URL + "/sec",
		MASEndpoint:       srv.URL + "/mas",
		ACRAEndpoint:      srv.URL + "/acra",
		OFACEndpoint:      srv.URL + "/ofac",
		BrightDataURL:     srv.URL + "/brightdata",
	})
	sc.SetClock(func() time.Time { return time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC) })

	ctx := context.Background()

	// First enrichment runs GhostBook pre-check + all 5 providers ($8.00 spent <= $15.00).
	d1, err := sc.PrecheckAndEnrich(ctx, "Acme Fund IX", []string{
		ProviderSEC, ProviderMAS, ProviderACRA, ProviderOFAC, ProviderBrightData,
	})
	if err != nil {
		t.Fatalf("PrecheckAndEnrich 1: %v", err)
	}
	if len(book.searches) != 1 || d1.GhostbookResult == "" {
		t.Fatalf("expected GhostBook pre-check before enrichment, searches=%v", book.searches)
	}
	if len(d1.Findings) != 5 {
		t.Fatalf("expected 5 findings, got %d", len(d1.Findings))
	}
	if d1.DailySpendUSD != 8.0 {
		t.Fatalf("expected $8.00 spend, got %.2f", d1.DailySpendUSD)
	}

	// Second Bright Data call ($8.00 + $8.00 = $16.00 > $15.00) must fail closed BEFORE hitting HTTP!
	d2, err := sc.PrecheckAndEnrich(ctx, "Acme Fund X", []string{ProviderBrightData})
	if !errors.Is(err, ErrDailyBudgetExceeded) {
		t.Fatalf("expected ErrDailyBudgetExceeded, got %v", err)
	}
	if !d2.BudgetExhausted {
		t.Fatal("expected BudgetExhausted=true")
	}
	if bdHits.Load() != 1 {
		t.Fatalf("expected Bright Data HTTP blocked after budget cap (1 total hit), got %d", bdHits.Load())
	}

	// Free public registries ($0.00) still succeed even when paid budget has $7 left.
	d3, err := sc.PrecheckAndEnrich(ctx, "Acme Fund X", []string{ProviderSEC, ProviderOFAC})
	if err != nil || len(d3.Findings) != 2 {
		t.Fatalf("expected free registries allowed, got len=%d err=%v", len(d3.Findings), err)
	}
	if secHits.Load() != 2 || masHits.Load() != 1 || acraHits.Load() != 1 || ofacHits.Load() != 2 {
		t.Fatalf("unexpected hit counts sec=%d mas=%d acra=%d ofac=%d", secHits.Load(), masHits.Load(), acraHits.Load(), ofacHits.Load())
	}
}

func TestFetchURLSSRFGuardAndHTMLTextExtraction(t *testing.T) {
	sc := New(nil, nil, Config{})
	ctx := context.Background()
	for _, blocked := range []string{
		"http://127.0.0.1:8080/admin",
		"http://169.254.169.254/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://localhost/secret",
		"file:///etc/passwd",
	} {
		if _, err := sc.FetchURL(ctx, blocked); err == nil {
			t.Fatalf("expected SSRF guard to block %q", blocked)
		}
	}
	got := extractReadableWebText(`<html><head><title>MAS Update</title><style>body{color:red}</style></head><body><script>evil()</script><h1>New 13O Guidelines</h1><p>Direct PB wires remain allowed.</p></body></html>`)
	if !strings.Contains(got, "MAS Update") || !strings.Contains(got, "New 13O Guidelines") || !strings.Contains(got, "Direct PB wires remain allowed.") || strings.Contains(got, "evil()") {
		t.Fatalf("unexpected extracted HTML text: %q", got)
	}
}
