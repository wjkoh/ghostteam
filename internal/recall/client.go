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
	"net"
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
	defaultBotName   = "GhostTeam Notetaker"
	maxWebhookBytes  = 2 << 20
	maxTranscriptRaw = 5 << 20
	maxMediaBytes    = 128 << 20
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
	MeetingURL   string
	BotName      string
	JoinAt       *time.Time
	Metadata     map[string]string
	CaptureVideo bool
}

// ChatMessage represents a single in-meeting chat message captured by Recall participant events.
type ChatMessage struct {
	Sender    string `json:"sender"`
	Text      string `json:"text"`
	To        string `json:"to,omitempty"`
	Timestamp string `json:"timestamp,omitempty"`
}

// Bot represents a Recall.ai bot resource returned by CreateBot / GetBot.
type Bot struct {
	ID                   string            `json:"id"`
	MeetingURL           any               `json:"meeting_url,omitempty"`
	BotName              string            `json:"bot_name,omitempty"`
	JoinAt               string            `json:"join_at,omitempty"`
	Metadata             map[string]string `json:"metadata,omitempty"`
	LatestStatus         string            `json:"-"`
	RecordingID          string            `json:"-"`
	TranscriptURL        string            `json:"-"`
	VideoURL             string            `json:"-"`
	AudioURL             string            `json:"-"`
	ParticipantEventsURL string            `json:"-"`
	ParticipantsURL      string            `json:"-"`
}

// WebhookEvent represents a parsed Recall.ai status, recording, or artifact completion webhook.
type WebhookEvent struct {
	Event        string            `json:"event"`
	BotID        string            `json:"bot_id"`
	RecordingID  string            `json:"recording_id,omitempty"`
	StatusCode   string            `json:"status_code,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
	Transcript   string            `json:"transcript,omitempty"`
	ChatMessages []ChatMessage     `json:"chat_messages,omitempty"`
	Participants []string          `json:"participants,omitempty"`
	VideoURL     string            `json:"video_url,omitempty"`
	AudioURL     string            `json:"audio_url,omitempty"`
	RawPayload   string            `json:"-"`
	DownloadURL  string            `json:"-"`
}

// WebhookHandler processes verified Recall.ai events.
type WebhookHandler func(ctx context.Context, ev WebhookEvent) error

// MeetingClient abstracts Recall.ai bot lifecycle and media retrieval for hermetic tests.
type MeetingClient interface {
	CreateBot(ctx context.Context, req BotRequest) (Bot, error)
	DeleteBot(ctx context.Context, botID string) error
	FetchTranscript(ctx context.Context, botID string) (string, map[string]string, error)
	FetchArtifacts(ctx context.Context, botID string) (WebhookEvent, error)
	DownloadMedia(ctx context.Context, mediaURL string, maxBytes int64) ([]byte, error)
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

	recordingConfig := map[string]any{
		"video_mixed_mp4":    nil,
		"audio_mixed_mp3":    map[string]any{},
		"participant_events": map[string]any{},
		"meeting_metadata":   map[string]any{},
		"transcript": map[string]any{
			"provider": map[string]any{
				"recallai_streaming": map[string]any{},
			},
		},
	}
	if req.CaptureVideo {
		recordingConfig["video_mixed_mp4"] = map[string]any{}
		recordingConfig["video_mixed_layout"] = "speaker_view"
		recordingConfig["video_mixed_participant_video_when_screenshare"] = "beside"
	}
	body := map[string]any{
		"meeting_url":      meetingURL,
		"bot_name":         botName,
		"recording_config": recordingConfig,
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

// DeleteBot removes a scheduled Recall.ai bot via DELETE /api/v1/bot/{id}.
func (c *Client) DeleteBot(ctx context.Context, botID string) error {
	if !c.cfg.Enabled() {
		return ErrNotConfigured
	}
	botID = strings.TrimSpace(botID)
	if !safeIDRE.MatchString(botID) {
		return errors.New("recall: invalid bot id")
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.cfg.BaseURL+"/api/v1/bot/"+botID, nil)
	if err != nil {
		return err
	}
	httpReq.Header.Set("Authorization", "Token "+c.cfg.APIKey)
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return fmt.Errorf("recall delete bot: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	respRaw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	return fmt.Errorf("recall delete bot status %d: %s", resp.StatusCode, strings.TrimSpace(string(respRaw)))
}

// GetBot fetches bot metadata and any completed media download URLs via GET /api/v1/bot/{id}.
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
		ID            string            `json:"id"`
		MeetingURL    any               `json:"meeting_url"`
		BotName       string            `json:"bot_name"`
		JoinAt        string            `json:"join_at"`
		Metadata      map[string]string `json:"metadata"`
		StatusChanges []struct {
			Code string `json:"code"`
		} `json:"status_changes"`
		Recordings []struct {
			ID             string `json:"id"`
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
				ParticipantEvents struct {
					Data struct {
						ParticipantEventsDownloadURL string `json:"participant_events_download_url"`
						ParticipantsDownloadURL      string `json:"participants_download_url"`
					} `json:"data"`
				} `json:"participant_events"`
			} `json:"media_shortcuts"`
		} `json:"recordings"`
	}
	if err := json.Unmarshal(respRaw, &parsed); err != nil {
		return Bot{}, err
	}
	latestStatus := ""
	if n := len(parsed.StatusChanges); n > 0 {
		latestStatus = strings.TrimSpace(parsed.StatusChanges[n-1].Code)
	}
	bot := Bot{
		ID:           parsed.ID,
		MeetingURL:   parsed.MeetingURL,
		BotName:      parsed.BotName,
		JoinAt:       parsed.JoinAt,
		Metadata:     parsed.Metadata,
		LatestStatus: latestStatus,
	}
	for _, rec := range parsed.Recordings {
		if bot.RecordingID == "" {
			bot.RecordingID = strings.TrimSpace(rec.ID)
		}
		if bot.TranscriptURL == "" {
			bot.TranscriptURL = strings.TrimSpace(rec.MediaShortcuts.Transcript.Data.DownloadURL)
		}
		if bot.VideoURL == "" {
			bot.VideoURL = strings.TrimSpace(rec.MediaShortcuts.VideoMixed.Data.DownloadURL)
		}
		if bot.AudioURL == "" {
			bot.AudioURL = strings.TrimSpace(rec.MediaShortcuts.AudioMixed.Data.DownloadURL)
		}
		if bot.ParticipantEventsURL == "" {
			bot.ParticipantEventsURL = strings.TrimSpace(rec.MediaShortcuts.ParticipantEvents.Data.ParticipantEventsDownloadURL)
		}
		if bot.ParticipantsURL == "" {
			bot.ParticipantsURL = strings.TrimSpace(rec.MediaShortcuts.ParticipantEvents.Data.ParticipantsDownloadURL)
		}
	}
	return bot, nil
}

// FetchAudioMixedURL queries GET /api/v1/audio_mixed?recording_id={id} when media_shortcuts.audio_mixed is absent.
func (c *Client) FetchAudioMixedURL(ctx context.Context, recordingID string) (string, error) {
	if !c.cfg.Enabled() {
		return "", ErrNotConfigured
	}
	recordingID = strings.TrimSpace(recordingID)
	if !safeIDRE.MatchString(recordingID) {
		return "", errors.New("recall: invalid recording id")
	}
	endpoint := c.cfg.BaseURL + "/api/v1/audio_mixed?recording_id=" + url.QueryEscape(recordingID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Authorization", "Token "+c.cfg.APIKey)
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("recall audio_mixed list: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("recall audio_mixed list status %d", resp.StatusCode)
	}
	var listed struct {
		Results []struct {
			Data struct {
				DownloadURL string `json:"download_url"`
			} `json:"data"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxWebhookBytes)).Decode(&listed); err != nil {
		return "", err
	}
	for _, r := range listed.Results {
		if u := strings.TrimSpace(r.Data.DownloadURL); u != "" {
			return u, nil
		}
	}
	return "", nil
}

// DownloadMedia downloads a presigned Recall media URL (without Authorization header) up to maxBytes.
func (c *Client) DownloadMedia(ctx context.Context, mediaURL string, maxBytes int64) ([]byte, error) {
	mediaURL = strings.TrimSpace(mediaURL)
	if mediaURL == "" {
		return nil, errors.New("recall: empty media url")
	}
	if !isSafeMediaURL(mediaURL, c.cfg.BaseURL) {
		return nil, errors.New("recall: unsafe media download url")
	}
	if maxBytes <= 0 {
		maxBytes = maxMediaBytes
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, err
	}
	dlClient := *c.http
	dlClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("recall: too many redirects")
		}
		if !isSafeMediaURL(req.URL.String(), c.cfg.BaseURL) {
			return errors.New("recall: unsafe media redirect target")
		}
		return nil
	}
	resp, err := dlClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("recall media download status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("recall: media payload exceeds %d byte cap", maxBytes)
	}
	return data, nil
}

func isSafeMediaURL(rawURL, baseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	if base, bErr := url.Parse(strings.TrimSpace(baseURL)); bErr == nil && base.Host != "" {
		if strings.EqualFold(u.Scheme, base.Scheme) && strings.EqualFold(u.Host, base.Host) {
			return true
		}
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".internal") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
			return false
		}
	}
	return true
}

// FetchArtifacts performs a single GetBot lookup and hydrates all available recording artifacts
// (audio_mixed URL, speaker-attributed transcript, in-meeting chat messages, and participants).
func (c *Client) FetchArtifacts(ctx context.Context, botID string) (WebhookEvent, error) {
	bot, err := c.GetBot(ctx, botID)
	if err != nil {
		return WebhookEvent{}, err
	}
	ev := WebhookEvent{
		Event:       "reconcile.poll",
		BotID:       bot.ID,
		RecordingID: bot.RecordingID,
		StatusCode:  bot.LatestStatus,
		Metadata:    bot.Metadata,
		VideoURL:    bot.VideoURL,
		AudioURL:    bot.AudioURL,
		DownloadURL: bot.TranscriptURL,
	}
	if ev.AudioURL == "" && bot.RecordingID != "" {
		if audioURL, aErr := c.FetchAudioMixedURL(ctx, bot.RecordingID); aErr == nil && audioURL != "" {
			ev.AudioURL = audioURL
		}
	}
	if bot.TranscriptURL != "" {
		if rawTr, tErr := c.DownloadMedia(ctx, bot.TranscriptURL, maxTranscriptRaw); tErr == nil {
			ev.Transcript = formatTranscriptJSON(rawTr)
		}
	}
	if bot.ParticipantEventsURL != "" || bot.ParticipantsURL != "" {
		chats, participants := c.FetchParticipantArtifacts(ctx, bot.ParticipantEventsURL, bot.ParticipantsURL)
		if len(chats) > 0 {
			ev.ChatMessages = chats
		}
		if len(participants) > 0 {
			ev.Participants = participants
		}
	}
	return ev, nil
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
	raw, err := c.DownloadMedia(ctx, bot.TranscriptURL, maxTranscriptRaw)
	if err != nil {
		return "", bot.Metadata, err
	}
	return formatTranscriptJSON(raw), bot.Metadata, nil
}

// FetchParticipantArtifacts downloads participant_events and participants JSON files and returns
// captured in-meeting chat messages and deduplicated participant display names.
func (c *Client) FetchParticipantArtifacts(ctx context.Context, eventsURL, participantsURL string) ([]ChatMessage, []string) {
	seenNames := make(map[string]struct{})
	var names []string
	addName := func(name string) {
		n := strings.TrimSpace(name)
		if n == "" {
			return
		}
		if _, dup := seenNames[n]; !dup {
			seenNames[n] = struct{}{}
			names = append(names, n)
		}
	}

	if participantsURL != "" {
		if raw, err := c.DownloadMedia(ctx, participantsURL, maxTranscriptRaw); err == nil {
			var plist []struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(raw, &plist) == nil {
				for _, p := range plist {
					addName(p.Name)
				}
			}
		}
	}

	var chats []ChatMessage
	if eventsURL != "" {
		if raw, err := c.DownloadMedia(ctx, eventsURL, maxTranscriptRaw); err == nil {
			var events []struct {
				Action      string `json:"action"`
				Participant struct {
					Name string `json:"name"`
				} `json:"participant"`
				Timestamp struct {
					Absolute string `json:"absolute"`
				} `json:"timestamp"`
				Data *struct {
					Text string `json:"text"`
					To   string `json:"to"`
				} `json:"data"`
			}
			if json.Unmarshal(raw, &events) == nil {
				for _, ev := range events {
					addName(ev.Participant.Name)
					if ev.Action == "chat_message" && ev.Data != nil {
						txt := strings.TrimSpace(ev.Data.Text)
						if txt == "" {
							continue
						}
						sender := strings.TrimSpace(ev.Participant.Name)
						if sender == "" {
							sender = "Participant"
						}
						chats = append(chats, ChatMessage{
							Sender:    sender,
							Text:      txt,
							To:        strings.TrimSpace(ev.Data.To),
							Timestamp: strings.TrimSpace(ev.Timestamp.Absolute),
						})
					}
				}
			}
		}
	}
	return chats, names
}

// VerifyWebhook validates Recall workspace verification headers (webhook-*) or legacy Svix headers (svix-*).
func (c *Client) VerifyWebhook(headers http.Header, body []byte) error {
	if len(c.secret) == 0 {
		return ErrInvalidSignature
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
		if isArtifactReadyEvent(ev.Event) && ev.BotID != "" && c.cfg.Enabled() {
			if hydrated, hErr := c.FetchArtifacts(r.Context(), ev.BotID); hErr == nil {
				ev.RecordingID = hydrated.RecordingID
				ev.VideoURL = hydrated.VideoURL
				ev.AudioURL = hydrated.AudioURL
				ev.DownloadURL = hydrated.DownloadURL
				if ev.StatusCode == "" {
					ev.StatusCode = hydrated.StatusCode
				}
				if len(ev.Metadata) == 0 {
					ev.Metadata = hydrated.Metadata
				}
				if hydrated.Transcript != "" {
					ev.Transcript = hydrated.Transcript
				}
				if len(hydrated.ChatMessages) > 0 {
					ev.ChatMessages = hydrated.ChatMessages
				}
				if len(hydrated.Participants) > 0 {
					ev.Participants = hydrated.Participants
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

func isArtifactReadyEvent(event string) bool {
	switch strings.TrimSpace(event) {
	case "bot.done", "recording.done", "transcript.done", "participant_events.done", "audio_mixed.done":
		return true
	default:
		return false
	}
}

func parseWebhookEvent(raw []byte) (WebhookEvent, error) {
	var envelope struct {
		Event string `json:"event"`
		Data  struct {
			Bot struct {
				ID       string            `json:"id"`
				Metadata map[string]string `json:"metadata"`
			} `json:"bot"`
			Recording struct {
				ID             string `json:"id"`
				MediaShortcuts struct {
					VideoMixed struct {
						Data struct {
							DownloadURL string `json:"download_url"`
						} `json:"data"`
					} `json:"video_mixed"`
				} `json:"media_shortcuts"`
			} `json:"recording"`
			Data struct {
				Code        string `json:"code"`
				Participant struct {
					Name string `json:"name"`
				} `json:"participant"`
				Timestamp struct {
					Absolute string `json:"absolute"`
				} `json:"timestamp"`
				Data *struct {
					Text string `json:"text"`
					To   string `json:"to"`
				} `json:"data"`
			} `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return WebhookEvent{}, err
	}
	if strings.TrimSpace(envelope.Event) == "" {
		return WebhookEvent{}, errors.New("missing event")
	}
	ev := WebhookEvent{
		Event:       strings.TrimSpace(envelope.Event),
		BotID:       strings.TrimSpace(envelope.Data.Bot.ID),
		RecordingID: strings.TrimSpace(envelope.Data.Recording.ID),
		StatusCode:  strings.TrimSpace(envelope.Data.Data.Code),
		Metadata:    envelope.Data.Bot.Metadata,
		VideoURL:    strings.TrimSpace(envelope.Data.Recording.MediaShortcuts.VideoMixed.Data.DownloadURL),
		RawPayload:  string(raw),
	}
	if ev.Event == "participant_events.chat_message" && envelope.Data.Data.Data != nil {
		if txt := strings.TrimSpace(envelope.Data.Data.Data.Text); txt != "" {
			sender := strings.TrimSpace(envelope.Data.Data.Participant.Name)
			if sender == "" {
				sender = "Participant"
			}
			ev.ChatMessages = []ChatMessage{{
				Sender:    sender,
				Text:      txt,
				To:        strings.TrimSpace(envelope.Data.Data.Data.To),
				Timestamp: strings.TrimSpace(envelope.Data.Data.Timestamp.Absolute),
			}}
		}
	}
	return ev, nil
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
