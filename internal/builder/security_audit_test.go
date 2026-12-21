package builder

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSecurityAuditPRDiffFailClosedAndAppTokenConcurrentRefresh(t *testing.T) {
	// 1. GetPullRequest fails closed when unified diff fetch fails (HTTP 500).
	prSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "application/vnd.github.v3.diff" {
			http.Error(w, "diff backend down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"number":7,"title":"Fix","state":"open","head":{"ref":"fix-1","sha":"abc1234"}}`))
	}))
	defer prSrv.Close()

	prCli := NewPRReviewClient("ghp_test", prSrv.URL)
	prCli.SetHTTPClient(prSrv.Client())
	if _, err := prCli.GetPullRequest(context.Background(), "acme", "demo", 7); err == nil {
		t.Fatal("expected GetPullRequest to fail closed when diff fetch returns 500")
	}

	// 2. GitHubAppTokenProvider handles escaped \n PEMs and serializes concurrent token refreshes cleanly.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	escapedPEM := strings.ReplaceAll(strings.TrimSpace(string(pemBytes)), "\n", `\n`)

	var calls atomic.Int32
	appSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"ghs_concurrent_ok","expires_at":"2099-01-01T00:00:00Z"}`))
	}))
	defer appSrv.Close()

	prov, err := NewGitHubAppTokenProvider(GitHubAppConfig{
		AppID:          "12345",
		InstallationID: "67890",
		PrivateKeyPEM:  escapedPEM,
		APIBase:        appSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewGitHubAppTokenProvider with escaped PEM: %v", err)
	}
	prov.SetHTTPClient(appSrv.Client())

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tok, tErr := prov.Token(context.Background())
			if tErr != nil || tok != "ghs_concurrent_ok" {
				t.Errorf("concurrent Token() failed: tok=%q err=%v", tok, tErr)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("expected exactly 1 upstream installation token call under concurrent load, got %d", calls.Load())
	}
}
