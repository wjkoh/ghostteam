package builder

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func generateTestRSAPEM(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	return key, string(pemBytes)
}

func TestGitHubAppTokenProviderJWTVerificationCachingAndRefresh(t *testing.T) {
	t.Parallel()
	key, pemStr := generateTestRSAPEM(t)
	keyFile := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(keyFile, []byte(pemStr), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var calls atomic.Int32
	baseTime := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/app/installations/999001/access_tokens" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		parts := strings.Split(auth, ".")
		if len(parts) != 3 {
			http.Error(w, "invalid jwt format", http.StatusUnauthorized)
			return
		}
		// Verify RS256 signature against our public key.
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			http.Error(w, "bad sig b64", http.StatusUnauthorized)
			return
		}
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
			http.Error(w, "jwt signature invalid", http.StatusUnauthorized)
			return
		}
		payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			http.Error(w, "bad payload", http.StatusUnauthorized)
			return
		}
		var claims map[string]any
		_ = json.Unmarshal(payloadRaw, &claims)
		if claims["iss"] != "123456" {
			http.Error(w, "unexpected iss", http.StatusUnauthorized)
			return
		}

		exp := baseTime.Add(time.Duration(n) * time.Hour).Format(time.RFC3339)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"token":      "ghs_inst_tok_" + string(rune('0'+n)),
			"expires_at": exp,
		})
	}))
	defer srv.Close()

	provider, err := NewGitHubAppTokenProvider(GitHubAppConfig{
		AppID:          "123456",
		InstallationID: "999001",
		PrivateKeyPath: keyFile,
		APIBase:        srv.URL,
	})
	if err != nil {
		t.Fatalf("NewGitHubAppTokenProvider: %v", err)
	}
	provider.SetHTTPClient(srv.Client())
	curTime := baseTime
	provider.now = func() time.Time { return curTime }

	ctx := context.Background()
	tok1, err := provider.Token(ctx)
	if err != nil || tok1 != "ghs_inst_tok_1" {
		t.Fatalf("first Token: tok=%q err=%v", tok1, err)
	}
	// Second call 10 minutes later must return cached token without hitting GitHub API.
	curTime = baseTime.Add(10 * time.Minute)
	tok2, err := provider.Token(ctx)
	if err != nil || tok2 != tok1 || calls.Load() != 1 {
		t.Fatalf("cached Token failed: tok2=%q calls=%d err=%v", tok2, calls.Load(), err)
	}
	// Within 5-minute refresh buffer (56 minutes later), provider must refresh cleanly.
	curTime = baseTime.Add(56 * time.Minute)
	tok3, err := provider.Token(ctx)
	if err != nil || tok3 != "ghs_inst_tok_2" || calls.Load() != 2 {
		t.Fatalf("refreshed Token failed: tok3=%q calls=%d err=%v", tok3, calls.Load(), err)
	}
}

func TestPRReviewClientUsesGitHubAppTokenProvider(t *testing.T) {
	t.Parallel()
	var sawToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawToken = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":42,"html_url":"https://github.com/acme/repo/pull/1#issuecomment-42"}`))
	}))
	defer srv.Close()

	client := NewPRReviewClient("", srv.URL)
	client.SetHTTPClient(srv.Client())
	client.SetTokenProvider(func(context.Context) (string, error) {
		return "ghs_dynamic_bot_token", nil
	})
	if !client.Enabled() {
		t.Fatal("expected PRReviewClient Enabled() when TokenProvider is set")
	}
	if err := client.PostIssueComment(context.Background(), "acme", "repo", 1, "### Bot Review"); err != nil {
		t.Fatalf("PostIssueComment: %v", err)
	}
	if sawToken != "Bearer ghs_dynamic_bot_token" {
		t.Fatalf("expected dynamic GitHub App token, got %q", sawToken)
	}
}
