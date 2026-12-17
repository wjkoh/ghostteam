package scout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/store"
)

const (
	ProviderSEC        = "sec"
	ProviderMAS        = "mas"
	ProviderACRA       = "acra"
	ProviderOFAC       = "ofac"
	ProviderBrightData = "brightdata"

	defaultDailyBudgetUSD = 15.0
	maxBodyBytes          = 512 << 10
)

var (
	ErrDailyBudgetExceeded = errors.New("scout: daily enrichment budget ceiling reached")
	ErrUnknownProvider     = errors.New("scout: unknown enrichment provider")
)

// Finding represents a single public registry or enrichment lookup result.
type Finding struct {
	Provider  string    `json:"provider"`
	Query     string    `json:"query"`
	Summary   string    `json:"summary"`
	SourceURL string    `json:"source_url,omitempty"`
	CostUSD   float64   `json:"cost_usd"`
	FetchedAt time.Time `json:"fetched_at"`
}

// Dossier aggregates GhostBook pre-check results and public enrichment findings.
type Dossier struct {
	Query           string    `json:"query"`
	GhostbookResult string    `json:"ghostbook_result,omitempty"`
	Findings        []Finding `json:"findings,omitempty"`
	DailySpendUSD   float64   `json:"daily_spend_usd"`
	BudgetLimitUSD  float64   `json:"budget_limit_usd"`
	BudgetExhausted bool      `json:"budget_exhausted"`
}

// Fetcher queries a single external registry or enrichment source.
type Fetcher interface {
	EstimatedCostUSD() float64
	Fetch(ctx context.Context, query string) (Finding, error)
}

// Config configures public registry endpoints and optional Bright Data credentials.
type Config struct {
	DailyBudgetUSD    float64
	BrightDataAPIKey  string
	BrightDataZone    string
	BrightDataCostUSD float64
	SECEndpoint       string
	MASEndpoint       string
	ACRAEndpoint      string
	OFACEndpoint      string
	BrightDataURL     string
	UserAgent         string
}

func (c Config) normalized() Config {
	if c.DailyBudgetUSD <= 0 {
		c.DailyBudgetUSD = defaultDailyBudgetUSD
	}
	if c.BrightDataCostUSD <= 0 {
		c.BrightDataCostUSD = 0.25
	}
	if strings.TrimSpace(c.SECEndpoint) == "" {
		c.SECEndpoint = "https://efts.sec.gov/LATEST/search-index"
	}
	if strings.TrimSpace(c.MASEndpoint) == "" {
		c.MASEndpoint = "https://eservices.mas.gov.sg/fid/institution"
	}
	if strings.TrimSpace(c.ACRAEndpoint) == "" {
		c.ACRAEndpoint = "https://data.gov.sg/api/action/datastore_search"
	}
	if strings.TrimSpace(c.OFACEndpoint) == "" {
		c.OFACEndpoint = "https://sanctionssearch.ofac.treas.gov/"
	}
	if strings.TrimSpace(c.BrightDataURL) == "" {
		c.BrightDataURL = "https://api.brightdata.com/request"
	}
	if strings.TrimSpace(c.UserAgent) == "" {
		c.UserAgent = "GhostTeamScout/0.1 (contact@example.com)"
	}
	return c
}

// Scout performs GhostBook pre-checks and budget-capped public registry enrichment.
type Scout struct {
	book              ghostbook.BookClient
	store             *store.Store
	budgetUSD         float64
	brightDataEnabled bool
	fetchers          map[string]Fetcher
	now               func() time.Time
}

// New constructs a Scout with default HTTP fetchers for SEC, MAS, ACRA, OFAC, and Bright Data.
func New(book ghostbook.BookClient, st *store.Store, cfg Config) *Scout {
	cfg = cfg.normalized()
	hc := &http.Client{Timeout: 25 * time.Second}
	bdKey := strings.TrimSpace(cfg.BrightDataAPIKey)
	bdZone := strings.TrimSpace(cfg.BrightDataZone)
	if bdZone == "" {
		bdZone = "serp_api"
	}
	fetchers := map[string]Fetcher{
		ProviderSEC:  &httpGetFetcher{provider: ProviderSEC, endpoint: cfg.SECEndpoint, queryParam: "q", userAgent: cfg.UserAgent, http: hc, costUSD: 0},
		ProviderMAS:  &httpGetFetcher{provider: ProviderMAS, endpoint: cfg.MASEndpoint, queryParam: "search", userAgent: cfg.UserAgent, http: hc, costUSD: 0},
		ProviderACRA: &httpGetFetcher{provider: ProviderACRA, endpoint: cfg.ACRAEndpoint, queryParam: "q", userAgent: cfg.UserAgent, http: hc, costUSD: 0},
		ProviderOFAC: &httpGetFetcher{provider: ProviderOFAC, endpoint: cfg.OFACEndpoint, queryParam: "q", userAgent: cfg.UserAgent, http: hc, costUSD: 0},
		ProviderBrightData: &brightDataFetcher{
			apiURL:  cfg.BrightDataURL,
			apiKey:  bdKey,
			zone:    bdZone,
			costUSD: cfg.BrightDataCostUSD,
			http:    hc,
		},
	}
	return &Scout{
		book:              book,
		store:             st,
		budgetUSD:         cfg.DailyBudgetUSD,
		brightDataEnabled: bdKey != "",
		fetchers:          fetchers,
		now:               time.Now,
	}
}

// BrightDataEnabled reports whether a Bright Data API key is configured for open-web SERP research.
func (s *Scout) BrightDataEnabled() bool {
	return s != nil && s.brightDataEnabled
}

// FetchURL retrieves and extracts readable plain text from a public http(s) URL for passive group link ingestion.
// Blocks private/loopback/metadata IPs fail-closed (SSRF guard) and falls back to Bright Data if a public site blocks direct requests.
func (s *Scout) FetchURL(ctx context.Context, rawURL string) (string, error) {
	u, err := validatePublicHTTPURL(rawURL)
	if err != nil {
		return "", err
	}
	client := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("scout: too many redirects")
			}
			_, vErr := validatePublicHTTPURL(req.URL.String())
			return vErr
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "GhostTeam-Scout/1.0 (+https://github.com/wjkoh/ghostteam)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain,application/json;q=0.9,*/*;q=0.5")

	var raw []byte
	var contentType string
	resp, err := client.Do(req)
	if err == nil {
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			contentType = strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
			raw, err = io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			err = fmt.Errorf("scout fetch status %d", resp.StatusCode)
		}
	}

	// If direct fetch was blocked or failed, try Bright Data web unlocker when configured.
	if (err != nil || len(raw) == 0) && s.BrightDataEnabled() {
		if bd, ok := s.fetchers[ProviderBrightData].(*brightDataFetcher); ok && bd != nil && bd.apiKey != "" {
			if bdRaw, bdErr := bd.fetchRawURL(ctx, u.String()); bdErr == nil && len(bdRaw) > 0 {
				raw = bdRaw
				contentType = "text/html"
				err = nil
			}
		}
	}
	if err != nil {
		return "", err
	}
	if len(raw) == 0 {
		return "", errors.New("scout: empty response body")
	}
	if strings.Contains(contentType, "application/pdf") || strings.Contains(contentType, "image/") || strings.Contains(contentType, "audio/") || strings.Contains(contentType, "video/") {
		return fmt.Sprintf("Binary resource (%s) at %s", contentType, u.Host), nil
	}
	extracted := extractReadableWebText(string(raw))
	if extracted == "" {
		return "", errors.New("scout: no readable text extracted")
	}
	return trimRunes(extracted, 3500), nil
}

func validatePublicHTTPURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("scout: invalid url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("scout: only http and https URLs allowed")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") || host == "metadata.google.internal" {
		return nil, fmt.Errorf("scout: blocked internal host %q", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip) {
			return nil, fmt.Errorf("scout: blocked non-public ip %q", host)
		}
		return u, nil
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return nil, fmt.Errorf("scout: dns lookup failed for %q: %w", host, err)
	}
	for _, ip := range ips {
		if isBlockedIP(ip) {
			return nil, fmt.Errorf("scout: host %q resolved to non-public ip", host)
		}
	}
	return u, nil
}

func isBlockedIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified()
}

var (
	reScriptBlock = regexp.MustCompile(`(?is)<(script|style|noscript|svg)[^>]*>.*?</(script|style|noscript|svg)>`)
	reTitleTag    = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	reHTMLTag     = regexp.MustCompile(`(?is)<[^>]+>`)
	reMultiSpace  = regexp.MustCompile(`\s+`)
)

func extractReadableWebText(raw string) string {
	var title string
	if m := reTitleTag.FindStringSubmatch(raw); len(m) > 1 {
		title = strings.TrimSpace(reMultiSpace.ReplaceAllString(html.UnescapeString(m[1]), " "))
	}
	cleaned := reScriptBlock.ReplaceAllString(raw, " ")
	cleaned = reHTMLTag.ReplaceAllString(cleaned, " ")
	cleaned = html.UnescapeString(cleaned)
	cleaned = strings.TrimSpace(reMultiSpace.ReplaceAllString(cleaned, " "))
	if title != "" && !strings.HasPrefix(strings.ToLower(cleaned), strings.ToLower(title)) {
		return title + ": " + cleaned
	}
	return cleaned
}

func trimRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

// RegisterFetcher replaces or registers a provider fetcher (primarily for hermetic tests).
func (s *Scout) RegisterFetcher(provider string, f Fetcher) {
	if s.fetchers == nil {
		s.fetchers = make(map[string]Fetcher)
	}
	s.fetchers[strings.ToLower(strings.TrimSpace(provider))] = f
}

// SetClock overrides the clock used for daily spend day keys in tests.
func (s *Scout) SetClock(fn func() time.Time) {
	if fn != nil {
		s.now = fn
	}
}

// PrecheckAndEnrich checks GhostBook first, then runs requested providers within the persisted daily USD cap.
func (s *Scout) PrecheckAndEnrich(ctx context.Context, query string, providers []string) (Dossier, error) {
	query = strings.TrimSpace(query)
	dayKey := s.now().UTC().Format("2006-01-02")

	dossier := Dossier{
		Query:          query,
		BudgetLimitUSD: s.budgetUSD,
	}

	// Step 1: Mandatory GhostBook pre-check before hitting external registries or asking humans.
	if s.book != nil && query != "" {
		if res, err := s.book.Search(ctx, query); err == nil {
			dossier.GhostbookResult = strings.TrimSpace(res)
		}
	}

	if s.store != nil {
		if spent, err := s.store.SpendForDay(ctx, dayKey); err == nil {
			dossier.DailySpendUSD = spent
		}
	}

	// Step 2: Run each requested provider under the atomic SQLite daily spend cap.
	for _, rawProv := range providers {
		prov := strings.ToLower(strings.TrimSpace(rawProv))
		if prov == "" {
			continue
		}
		f, ok := s.fetchers[prov]
		if !ok {
			return dossier, fmt.Errorf("%w: %s", ErrUnknownProvider, prov)
		}
		cost := f.EstimatedCostUSD()
		if s.store != nil {
			allowed, total, err := s.store.ReserveEnrichmentSpend(ctx, prov, query, cost, s.budgetUSD, dayKey)
			if err != nil {
				return dossier, err
			}
			dossier.DailySpendUSD = total
			if !allowed {
				dossier.BudgetExhausted = true
				return dossier, ErrDailyBudgetExceeded
			}
		}
		finding, err := f.Fetch(ctx, query)
		if err != nil {
			return dossier, fmt.Errorf("scout %s fetch: %w", prov, err)
		}
		if finding.Provider == "" {
			finding.Provider = prov
		}
		if finding.Query == "" {
			finding.Query = query
		}
		if finding.FetchedAt.IsZero() {
			finding.FetchedAt = s.now().UTC()
		}
		finding.CostUSD = cost
		dossier.Findings = append(dossier.Findings, finding)
	}
	return dossier, nil
}

type httpGetFetcher struct {
	provider   string
	endpoint   string
	queryParam string
	userAgent  string
	costUSD    float64
	http       *http.Client
}

func (f *httpGetFetcher) EstimatedCostUSD() float64 { return f.costUSD }

func (f *httpGetFetcher) Fetch(ctx context.Context, query string) (Finding, error) {
	u, err := url.Parse(f.endpoint)
	if err != nil {
		return Finding{}, err
	}
	q := u.Query()
	q.Set(f.queryParam, query)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Finding{}, err
	}
	if f.userAgent != "" {
		req.Header.Set("User-Agent", f.userAgent)
	}
	resp, err := f.http.Do(req)
	if err != nil {
		return Finding{}, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return Finding{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Finding{}, fmt.Errorf("http status %d", resp.StatusCode)
	}
	snippet := strings.TrimSpace(string(raw))
	if len(snippet) > 400 {
		snippet = snippet[:400]
	}
	return Finding{
		Provider:  f.provider,
		Query:     query,
		Summary:   snippet,
		SourceURL: u.String(),
		CostUSD:   f.costUSD,
	}, nil
}

type brightDataFetcher struct {
	apiURL  string
	apiKey  string
	zone    string
	costUSD float64
	http    *http.Client
}

func (f *brightDataFetcher) EstimatedCostUSD() float64 { return f.costUSD }

func (f *brightDataFetcher) Fetch(ctx context.Context, query string) (Finding, error) {
	if f.apiKey == "" {
		return Finding{}, errors.New("brightdata: BRIGHTDATA_API_KEY not configured")
	}
	payload, err := json.Marshal(map[string]any{
		"zone":   f.zone,
		"url":    "https://www.google.com/search?q=" + url.QueryEscape(query) + "&brd_json=1",
		"format": "raw",
	})
	if err != nil {
		return Finding{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.apiURL, bytes.NewReader(payload))
	if err != nil {
		return Finding{}, err
	}
	req.Header.Set("Authorization", "Bearer "+f.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.http.Do(req)
	if err != nil {
		return Finding{}, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return Finding{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Finding{}, fmt.Errorf("brightdata status %d", resp.StatusCode)
	}
	summary, topURL := summarizeBrightDataSERP(raw)
	if topURL == "" {
		topURL = f.apiURL
	}
	return Finding{
		Provider:  ProviderBrightData,
		Query:     query,
		Summary:   summary,
		SourceURL: topURL,
		CostUSD:   f.costUSD,
	}, nil
}

func (f *brightDataFetcher) fetchRawURL(ctx context.Context, targetURL string) ([]byte, error) {
	if f.apiKey == "" {
		return nil, errors.New("brightdata: BRIGHTDATA_API_KEY not configured")
	}
	payload, err := json.Marshal(map[string]any{
		"zone":   f.zone,
		"url":    targetURL,
		"format": "raw",
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.apiURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+f.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("brightdata status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
}

func summarizeBrightDataSERP(raw []byte) (summary, topURL string) {
	var parsed struct {
		Organic []struct {
			Title       string `json:"title"`
			Link        string `json:"link"`
			Description string `json:"description"`
		} `json:"organic"`
	}
	if json.Unmarshal(raw, &parsed) == nil && len(parsed.Organic) > 0 {
		var b strings.Builder
		for i, item := range parsed.Organic {
			if i >= 5 {
				break
			}
			if topURL == "" && strings.HasPrefix(item.Link, "http") {
				topURL = item.Link
			}
			fmt.Fprintf(&b, "- %s (%s): %s\n", strings.TrimSpace(item.Title), strings.TrimSpace(item.Link), strings.TrimSpace(item.Description))
		}
		out := strings.TrimSpace(b.String())
		if len(out) > 1600 {
			out = out[:1600]
		}
		return out, topURL
	}
	snippet := strings.TrimSpace(string(raw))
	if len(snippet) > 400 {
		snippet = snippet[:400]
	}
	return snippet, ""
}
