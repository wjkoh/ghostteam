package gcpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const DefaultMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"

// TokenSource mints OAuth2 Bearer tokens for keyless GCP API calls.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// MetadataTokenProvider caches short-lived OAuth2 Bearer tokens from the GCE metadata server.
type MetadataTokenProvider struct {
	mu      sync.Mutex
	token   string
	expiry  time.Time
	client  *http.Client
	metaURL string
	now     func() time.Time
}

// NewMetadataTokenProvider constructs a keyless GCE workload-identity token provider.
func NewMetadataTokenProvider() *MetadataTokenProvider {
	return &MetadataTokenProvider{
		client:  &http.Client{Timeout: 3 * time.Second},
		metaURL: DefaultMetadataURL,
		now:     time.Now,
	}
}

// NewMetadataTokenProviderWithURL constructs a metadata token provider targeting a custom endpoint (for tests).
func NewMetadataTokenProviderWithURL(metaURL string, hc *http.Client) *MetadataTokenProvider {
	if hc == nil {
		hc = &http.Client{Timeout: 3 * time.Second}
	}
	return &MetadataTokenProvider{
		client:  hc,
		metaURL: strings.TrimSpace(metaURL),
		now:     time.Now,
	}
}

// SetClock overrides the clock used for expiry checks in tests.
func (p *MetadataTokenProvider) SetClock(fn func() time.Time) {
	if fn != nil {
		p.now = fn
	}
}

// Token returns a cached or freshly minted GCE metadata Bearer token.
func (p *MetadataTokenProvider) Token(ctx context.Context) (string, error) {
	nowFn := p.now
	if nowFn == nil {
		nowFn = time.Now
	}
	p.mu.Lock()
	if p.token != "" && nowFn().Add(2*time.Minute).Before(p.expiry) {
		tok := p.token
		p.mu.Unlock()
		return tok, nil
	}
	p.mu.Unlock()

	metaURL := p.metaURL
	if metaURL == "" {
		metaURL = DefaultMetadataURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metaURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")

	client := p.client
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("gce metadata token fetch: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gce metadata status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return "", err
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || strings.TrimSpace(parsed.AccessToken) == "" {
		return "", errors.New("invalid gce metadata token payload")
	}

	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	p.mu.Lock()
	p.token = strings.TrimSpace(parsed.AccessToken)
	p.expiry = nowFn().Add(ttl)
	p.mu.Unlock()
	return strings.TrimSpace(parsed.AccessToken), nil
}
