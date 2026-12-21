package builder

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
)

// GitHubAppConfig configures pure-Go RS256 JWT + short-lived installation token minting
// for a dedicated GitHub App bot identity (for example, acme-agent-team[bot]).
type GitHubAppConfig struct {
	AppID          string
	InstallationID string
	PrivateKeyPEM  string
	PrivateKeyPath string
	APIBase        string
}

// GitHubAppConfigFromEnv loads GitHub App authentication settings from environment variables.
func GitHubAppConfigFromEnv() GitHubAppConfig {
	return GitHubAppConfig{
		AppID:          strings.TrimSpace(os.Getenv("GITHUB_APP_ID")),
		InstallationID: strings.TrimSpace(os.Getenv("GITHUB_APP_INSTALLATION_ID")),
		PrivateKeyPEM:  config.SecretEnv("GITHUB_APP_PRIVATE_KEY"),
		PrivateKeyPath: strings.TrimSpace(os.Getenv("GITHUB_APP_PRIVATE_KEY_PATH")),
		APIBase:        strings.TrimSpace(os.Getenv("GITHUB_API_BASE")),
	}
}

// Enabled reports whether App ID, Installation ID, and a private key source are configured.
func (c GitHubAppConfig) Enabled() bool {
	return strings.TrimSpace(c.AppID) != "" &&
		strings.TrimSpace(c.InstallationID) != "" &&
		(strings.TrimSpace(c.PrivateKeyPEM) != "" || strings.TrimSpace(c.PrivateKeyPath) != "")
}

// GitHubAppTokenProvider signs RS256 GitHub App JWTs and caches short-lived installation access tokens.
type GitHubAppTokenProvider struct {
	appID          string
	installationID string
	key            *rsa.PrivateKey
	apiBase        string
	http           *http.Client
	now            func() time.Time

	mu        sync.Mutex
	cachedTok string
	expiresAt time.Time
}

// NewGitHubAppTokenProvider parses the RSA private key (PKCS#1 or PKCS#8) and returns a caching token provider.
func NewGitHubAppTokenProvider(cfg GitHubAppConfig) (*GitHubAppTokenProvider, error) {
	appID := strings.TrimSpace(cfg.AppID)
	instID := strings.TrimSpace(cfg.InstallationID)
	if appID == "" || instID == "" {
		return nil, errors.New("builder: github app requires app_id and installation_id")
	}
	rawPEM := strings.TrimSpace(cfg.PrivateKeyPEM)
	if rawPEM == "" && strings.TrimSpace(cfg.PrivateKeyPath) != "" {
		b, err := os.ReadFile(strings.TrimSpace(cfg.PrivateKeyPath))
		if err != nil {
			return nil, fmt.Errorf("builder: read github app private key: %w", err)
		}
		rawPEM = strings.TrimSpace(string(b))
	}
	if rawPEM == "" {
		return nil, errors.New("builder: github app private key is empty")
	}
	key, err := parseRSAPrivateKeyPEM([]byte(rawPEM))
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if base == "" {
		base = defaultGitHubAPIBase
	}
	return &GitHubAppTokenProvider{
		appID:          appID,
		installationID: instID,
		key:            key,
		apiBase:        base,
		http:           &http.Client{Timeout: 15 * time.Second},
		now:            time.Now,
	}, nil
}

// SetHTTPClient overrides the HTTP client for hermetic testing.
func (p *GitHubAppTokenProvider) SetHTTPClient(hc *http.Client) {
	if p != nil && hc != nil {
		p.http = hc
	}
}

// Token returns a cached GitHub App installation access token, refreshing automatically
// when fewer than 5 minutes remain before expiration.
func (p *GitHubAppTokenProvider) Token(ctx context.Context) (string, error) {
	if p == nil || p.key == nil {
		return "", ErrNotConfigured
	}
	now := p.now().UTC()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cachedTok != "" && now.Add(5*time.Minute).Before(p.expiresAt) {
		return p.cachedTok, nil
	}

	jwtTok, err := p.signJWT(now)
	if err != nil {
		return "", err
	}

	endpoint := fmt.Sprintf("%s/app/installations/%s/access_tokens", p.apiBase, url.PathEscape(p.installationID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+jwtTok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := p.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("builder: github app installation token request: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("builder: github app token status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var parsed struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("builder: parse github app token response: %w", err)
	}
	tok := strings.TrimSpace(parsed.Token)
	if tok == "" {
		return "", errors.New("builder: github app returned empty installation token")
	}
	exp := now.Add(55 * time.Minute)
	if parsed.ExpiresAt != "" {
		if t, pErr := time.Parse(time.RFC3339, parsed.ExpiresAt); pErr == nil {
			exp = t.UTC()
		}
	}

	p.cachedTok = tok
	p.expiresAt = exp
	return tok, nil
}

func (p *GitHubAppTokenProvider) signJWT(now time.Time) (string, error) {
	headerBytes, _ := json.Marshal(map[string]string{
		"alg": "RS256",
		"typ": "JWT",
	})
	payloadBytes, _ := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": p.appID,
	})
	header := base64.RawURLEncoding.EncodeToString(headerBytes)
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	signingInput := header + "." + payload

	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("builder: sign github app jwt: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func parseRSAPrivateKeyPEM(data []byte) (*rsa.PrivateKey, error) {
	if bytes.Contains(data, []byte(`\n`)) && !bytes.Contains(data, []byte("\n")) {
		data = bytes.ReplaceAll(data, []byte(`\n`), []byte("\n"))
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("builder: invalid github app private key PEM")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("builder: parse github app private key: %w", err)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("builder: github app private key is not RSA")
	}
	return rsaKey, nil
}
