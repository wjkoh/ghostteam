package recall

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultRegion    = "us-west-2"
	defaultBotName   = "GhostDesk Notetaker"
	maxWebhookBytes  = 2 << 20
	maxTranscriptRaw = 5 << 20
	maxClockSkew     = 5 * time.Minute
)

var (
	ErrNotConfigured    = errors.New("recall: RECALL_API_KEY not configured")
	ErrInvalidURL       = errors.New("recall: unsupported meeting URL")
	ErrInvalidSignature = errors.New("recall: invalid webhook signature")
	ErrStaleTimestamp   = errors.New("recall: stale webhook timestamp")
	ErrReplayDetected   = errors.New("recall: duplicate webhook message id")

	safeIDRE = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
)

// Config configures the Recall.ai REST API client and webhook verifier.
type Config struct {
	APIKey        string
	Region        string
	WebhookSecret string
	BotName       string
	BaseURL       string // Optional override for hermetic HTTP tests.
}

func (c Config) normalized() Config {
	c.APIKey = strings.TrimSpace(c.APIKey)
	c.Region = strings.TrimSpace(c.Region)
	if c.Region == "" {
		c.Region = defaultRegion
	}
	c.WebhookSecret = strings.TrimSpace(c.WebhookSecret)
	c.BotName = strings.TrimSpace(c.BotName)
	if c.BotName == "" {
		c.BotName = defaultBotName
	}
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if c.BaseURL == "" {
		c.BaseURL = fmt.Sprintf("https://%s.recall.ai", c.Region)
	}
	return c
}

// Enabled reports whether a Recall API key is configured.
func (c Config) Enabled() bool {
	return strings.TrimSpace(c.APIKey) != ""
}

// BotRequest configures a silent meeting bot launch or scheduled join_at dispatch.
type BotRequest struct {
	MeetingURL string
	BotName    string
	JoinAt     *time.Time
	Metadata   map[string]string
}

// Bot represents a Recall.ai bot resource returned by CreateBot / GetBot.
type Bot struct {
	ID            string            `json:"id"`
	MeetingURL    any               `json:"meeting_url,omitempty"`
	BotName       string            `json:"bot_name,omitempty"`
	JoinAt        string            `json:"join_at,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	TranscriptURL string            `json:"-"`
	VideoURL      string            `json:"-"`
	AudioURL      string            `json:"-"`
}

// WebhookEvent represents a parsed Recall.ai status or transcript completion webhook.
type WebhookEvent struct {
	Event       string            `json:"event"`
	BotID       string            `json:"bot_id"`
	StatusCode  string            `json:"status_code,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	Transcript  string            `json:"transcript,omitempty"`
	VideoURL    string            `json:"video_url,omitempty"`
	AudioURL    string            `json:"audio_url,omitempty"`
	RawPayload  string            `json:"-"`
	DownloadURL string            `json:"-"`
}

// WebhookHandler processes verified Recall.ai events.
type WebhookHandler func(ctx context.Context, ev WebhookEvent) error

// MeetingClient abstracts Recall.ai bot creation and transcript retrieval for hermetic tests.
type MeetingClient interface {
	CreateBot(ctx context.Context, req BotRequest) (Bot, error)
	FetchTranscript(ctx context.Context, botID string) (string, map[string]string, error)
}

var _ MeetingClient = (*Client)(nil)

// Client calls Recall.ai REST API v1 and verifies Recall webhook signatures.
type Client struct {
	cfg    Config
	secret []byte
	http   *http.Client
	clock  func() time.Time

	mu     sync.Mutex
	seenID map[string]time.Time
}

// NewClient constructs a Recall.ai v1 client for the configured region.
func NewClient(cfg Config) *Client {
	cfg = cfg.normalized()
	var decoded []byte
	if cfg.WebhookSecret != "" {
		raw := strings.TrimPrefix(cfg.WebhookSecret, "whsec_")
		if b, err := base64.StdEncoding.DecodeString(raw); err == nil && len(b) > 0 {
			decoded = b
		} else {
			decoded = []byte(cfg.WebhookSecret)
		}
	}
	return &Client{
		cfg:    cfg,
		secret: decoded,
		http:   &http.Client{Timeout: 25 * time.Second},
		clock:  time.Now,
		seenID: make(map[string]time.Time),
	}
}

// SetHTTPClient overrides the HTTP client (for hermetic tests).
func (c *Client) SetHTTPClient(hc *http.Client) {
	if hc != nil {
		c.http = hc
	}
}

// SetClock overrides the clock used for webhook timestamp skew checks in tests.
func (c *Client) SetClock(fn func() time.Time) {
	if fn != nil {
		c.clock = fn
	}
}

// ValidateMeetingURL ensures the URL is an HTTPS Google Meet, Zoom, or Teams link.
func ValidateMeetingURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return "", fmt.Errorf("%w: must be https", ErrInvalidURL)
	}
	host := strings.ToLower(u.Hostname())
	allowed := host == "meet.google.com" ||
		host == "zoom.us" || strings.HasSuffix(host, ".zoom.us") ||
		host == "teams.microsoft.com" || host == "teams.live.com"
	if !allowed {
		return "", fmt.Errorf("%w: host %q is not a supported meeting platform", ErrInvalidURL, host)
	}
	return u.String(), nil
}

// CreateBot launches or schedules a silent Recall.ai notetaker bot via POST /api/v1/bot.
func (c *Client) CreateBot(ctx context.Context, req BotRequest) (Bot, error) {
	if !c.cfg.Enabled() {
		return Bot{}, ErrNotConfigured
	}
	meetingURL, err := ValidateMeetingURL(req.MeetingURL)
	if err != nil {
		return Bot{}, err
	}
	botName := strings.TrimSpace(req.BotName)
	if botName == "" {
		botName = c.cfg.BotName
	}

	body := map[string]any{
		"meeting_url": meetingURL,
		"bot_name":    botName,
		"recording_config": map[string]any{
			"video_mixed_mp4":    map[string]any{},
			"audio_mixed_mp3":    map[string]any{},
			"participant_events": map[string]any{},
			"meeting_metadata":   map[string]any{},
			"transcript": map[string]any{
				"provider": map[string]any{
					"recallai_streaming": map[string]any{},
				},
			},
		},
	}
	if req.JoinAt != nil && !req.JoinAt.IsZero() {
		body["join_at"] = req.JoinAt.UTC().Format(time.RFC3339)
	}
	if len(req.Metadata) > 0 {
		body["metadata"] = req.Metadata
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return Bot{}, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+"/api/v1/bot", bytes.NewReader(raw))
	if err != nil {
		return Bot{}, err
	}
	httpReq.Header.Set("Authorization", "Token "+c.cfg.APIKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return Bot{}, fmt.Errorf("recall create bot: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	respRaw, err := io.ReadAll(io.LimitReader(resp.Body, maxWebhookBytes))
	if err != nil {
		return Bot{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Bot{}, fmt.Errorf("recall create bot status %d: %s", resp.StatusCode, strings.TrimSpace(string(respRaw)))
	}
	var bot Bot
	if err := json.Unmarshal(respRaw, &bot); err != nil {
		return Bot{}, err
	}
	return bot, nil
}

// GetBot fetches bot metadata and any completed transcript download URL via GET /api/v1/bot/{id}.
func (c *Client) GetBot(ctx context.Context, botID string) (Bot, error) {
	if !c.cfg.Enabled() {
		return Bot{}, ErrNotConfigured
	}
	botID = strings.TrimSpace(botID)
	if !safeIDRE.MatchString(botID) {
		return Bot{}, errors.New("recall: invalid bot id")
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.BaseURL+"/api/v1/bot/"+botID, nil)
	if err != nil {
		return Bot{}, err
	}
	httpReq.Header.Set("Authorization", "Token "+c.cfg.APIKey)
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return Bot{}, fmt.Errorf("recall get bot: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	respRaw, err := io.ReadAll(io.LimitReader(resp.Body, maxWebhookBytes))
	if err != nil {
		return Bot{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Bot{}, fmt.Errorf("recall get bot status %d: %s", resp.StatusCode, strings.TrimSpace(string(respRaw)))
	}

	var parsed struct {
		ID         string            `json:"id"`
		MeetingURL any               `json:"meeting_url"`
		BotName    string            `json:"bot_name"`
		JoinAt     string            `json:"join_at"`
		Metadata   map[string]string `json:"metadata"`
		Recordings []struct {
			MediaShortcuts struct {
				Transcript struct {
					Data struct {
						DownloadURL string `json:"download_url"`
					} `json:"data"`
				} `json:"transcript"`
				VideoMixed struct {
					Data struct {
						DownloadURL string `json:"download_url"`
					} `json:"data"`
				} `json:"video_mixed"`
				AudioMixed struct {
					Data struct {
						DownloadURL string `json:"download_url"`
					} `json:"data"`
				} `json:"audio_mixed"`
			} `json:"media_shortcuts"`
		} `json:"recordings"`
	}
	if err := json.Unmarshal(respRaw, &parsed); err != nil {
		return Bot{}, err
	}
	bot := Bot{
		ID:         parsed.ID,
		MeetingURL: parsed.MeetingURL,
		BotName:    parsed.BotName,
		JoinAt:     parsed.JoinAt,
		Metadata:   parsed.Metadata,
	}
	for _, rec := range parsed.Recordings {
		if bot.TranscriptURL == "" {
			bot.TranscriptURL = strings.TrimSpace(rec.MediaShortcuts.Transcript.Data.DownloadURL)
		}
		if bot.VideoURL == "" {
			bot.VideoURL = strings.TrimSpace(rec.MediaShortcuts.VideoMixed.Data.DownloadURL)
		}
		if bot.AudioURL == "" {
			bot.AudioURL = strings.TrimSpace(rec.MediaShortcuts.AudioMixed.Data.DownloadURL)
		}
	}
	return bot, nil
}

// FetchTranscript retrieves a bot's completed speaker-attributed transcript as plain text.
func (c *Client) FetchTranscript(ctx context.Context, botID string) (string, map[string]string, error) {
	bot, err := c.GetBot(ctx, botID)
	if err != nil {
		return "", nil, err
	}
	if bot.TranscriptURL == "" {
		return "", bot.Metadata, nil
	}
	dlURL, err := url.Parse(bot.TranscriptURL)
	if err != nil || (dlURL.Scheme != "https" && !strings.HasPrefix(bot.TranscriptURL, c.cfg.BaseURL)) {
		return "", bot.Metadata, errors.New("recall: unsafe transcript download url")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, bot.TranscriptURL, nil)
	if err != nil {
		return "", bot.Metadata, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", bot.Metadata, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", bot.Metadata, fmt.Errorf("recall transcript download status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTranscriptRaw))
	if err != nil {
		return "", bot.Metadata, err
	}
	return formatTranscriptJSON(raw), bot.Metadata, nil
}

// VerifyWebhook validates Recall workspace verification headers (webhook-*) or legacy Svix headers (svix-*).
func (c *Client) VerifyWebhook(headers http.Header, body []byte) error {
	if len(c.secret) == 0 {
		return nil
	}
	msgID := firstHeader(headers, "webhook-id", "svix-id")
	msgTS := firstHeader(headers, "webhook-timestamp", "svix-timestamp")
	msgSig := firstHeader(headers, "webhook-signature", "svix-signature")
	if msgID == "" || msgTS == "" || msgSig == "" {
		return ErrInvalidSignature
	}
	tsSec, err := strconv.ParseInt(msgTS, 10, 64)
	if err != nil {
		return ErrStaleTimestamp
	}
	now := c.clock()
	delta := now.Sub(time.Unix(tsSec, 0))
	if delta < -maxClockSkew || delta > maxClockSkew {
		return ErrStaleTimestamp
	}

	expected := ComputeWebhookSignature(msgID, msgTS, body, c.secret)
	matched := false
	for _, token := range strings.Fields(msgSig) {
		parts := strings.SplitN(token, ",", 2)
		if len(parts) == 2 && parts[0] == "v1" && hmac.Equal([]byte(parts[1]), []byte(expected)) {
			matched = true
			break
		}
	}
	if !matched {
		return ErrInvalidSignature
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if _, dup := c.seenID[msgID]; dup {
		return ErrReplayDetected
	}
	if len(c.seenID) > 1000 {
		cutoff := now.Add(-2 * maxClockSkew)
		for k, ts := range c.seenID {
			if ts.Before(cutoff) {
				delete(c.seenID, k)
			}
		}
	}
	c.seenID[msgID] = now
	return nil
}

// ComputeWebhookSignature returns the base64 HMAC-SHA256 signature for Recall/Svix webhook verification.
func ComputeWebhookSignature(msgID, msgTimestamp string, body []byte, decodedSecret []byte) string {
	mac := hmac.New(sha256.New, decodedSecret)
	_, _ = mac.Write([]byte(msgID + "." + msgTimestamp + "."))
	_, _ = mac.Write(body)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// WebhookHandler verifies incoming Recall.ai webhooks, hydrates transcripts on completion events,
// and forwards the normalized WebhookEvent to onEvent.
func (c *Client) WebhookHandler(onEvent WebhookHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBytes))
		if err != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		if err := c.VerifyWebhook(r.Header, raw); err != nil {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}

		ev, err := parseWebhookEvent(raw)
		if err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		if (ev.Event == "transcript.done" || ev.Event == "bot.done") && ev.BotID != "" && c.cfg.Enabled() {
			if bot, bErr := c.GetBot(r.Context(), ev.BotID); bErr == nil {
				ev.VideoURL = bot.VideoURL
				ev.AudioURL = bot.AudioURL
				ev.DownloadURL = bot.TranscriptURL
				if len(ev.Metadata) == 0 {
					ev.Metadata = bot.Metadata
				}
			}
			if tr, meta, err := c.FetchTranscript(r.Context(), ev.BotID); err == nil {
				ev.Transcript = tr
				if len(ev.Metadata) == 0 {
					ev.Metadata = meta
				}
			}
		}

		if onEvent != nil {
			if err := onEvent(r.Context(), ev); err != nil {
				http.Error(w, "processing error", http.StatusInternalServerError)
				return
			}
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	})
}

func parseWebhookEvent(raw []byte) (WebhookEvent, error) {
	var envelope struct {
		Event string `json:"event"`
		Data  struct {
			Bot struct {
				ID       string            `json:"id"`
				Metadata map[string]string `json:"metadata"`
			} `json:"bot"`
			Data struct {
				Code string `json:"code"`
			} `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return WebhookEvent{}, err
	}
	if strings.TrimSpace(envelope.Event) == "" {
		return WebhookEvent{}, errors.New("missing event")
	}
	return WebhookEvent{
		Event:      strings.TrimSpace(envelope.Event),
		BotID:      strings.TrimSpace(envelope.Data.Bot.ID),
		StatusCode: strings.TrimSpace(envelope.Data.Data.Code),
		Metadata:   envelope.Data.Bot.Metadata,
		RawPayload: string(raw),
	}, nil
}

func formatTranscriptJSON(raw []byte) string {
	var segments []struct {
		Participant struct {
			Name string `json:"name"`
		} `json:"participant"`
		Speaker string `json:"speaker"`
		Words   []struct {
			Text string `json:"text"`
		} `json:"words"`
	}
	if err := json.Unmarshal(raw, &segments); err != nil || len(segments) == 0 {
		return strings.TrimSpace(string(raw))
	}
	var lines []string
	for _, seg := range segments {
		speaker := strings.TrimSpace(seg.Participant.Name)
		if speaker == "" {
			speaker = strings.TrimSpace(seg.Speaker)
		}
		if speaker == "" {
			speaker = "Speaker"
		}
		words := make([]string, 0, len(seg.Words))
		for _, w := range seg.Words {
			if t := strings.TrimSpace(w.Text); t != "" {
				words = append(words, t)
			}
		}
		if len(words) > 0 {
			lines = append(lines, fmt.Sprintf("%s: %s", speaker, strings.Join(words, " ")))
		}
	}
	return strings.Join(lines, "\n")
}

func firstHeader(h http.Header, names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(h.Get(n)); v != "" {
			return v
		}
	}
	return ""
}
