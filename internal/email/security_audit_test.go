package email

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

func TestSecurityAuditResendWebhookFailClosedAndSSRFGuard(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "resend_sec.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Empty webhook secret must fail closed with 401.
	cli := NewResendClient("re_test", "desk@example.com", "", policy.New(wl, st), st)
	called := false
	h := cli.WebhookHandler(func(_ context.Context, _ InboundEmail) error {
		called = true
		return nil
	})
	req := httptest.NewRequest(http.MethodPost, "/webhooks/resend", bytes.NewReader([]byte(`{"from":"alice@example.com","text":"hi"}`)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || called {
		t.Fatalf("empty webhook secret must fail closed 401, got code=%d called=%v", rec.Code, called)
	}

	// SSRF URL validation checks.
	apiBase := "http://127.0.0.1:45678"
	if !isSafeResendDownloadURL("http://127.0.0.1:45678/cdn/file.ics", apiBase) {
		t.Fatal("expected exact apiBase origin to be allowed for hermetic tests")
	}
	if !isSafeResendDownloadURL("https://cdn.resend.com/attachments/a.ics", apiBase) {
		t.Fatal("expected public https URL to be allowed")
	}
	for _, unsafe := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"https://169.254.169.254/computeMetadata/v1/",
		"https://127.0.0.1/secret",
		"https://10.0.0.5/internal",
		"https://metadata.google.internal/computeMetadata/v1/",
		"http://127.0.0.1:45678.evil.com/steal",
		"http://cdn.resend.com/insecure",
	} {
		if isSafeResendDownloadURL(unsafe, apiBase) {
			t.Fatalf("unsafe download URL should have been rejected: %q", unsafe)
		}
	}
}
