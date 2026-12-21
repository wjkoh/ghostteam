package email

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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

	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

const svixMaxSkew = 5 * time.Minute

var safeResendIDRE = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

type InboundEmail struct {
	From        string       `json:"from"`
	To          []string     `json:"to"`
	Subject     string       `json:"subject"`
	Text        string       `json:"text"`
	MessageID   string       `json:"message_id,omitempty"`
	Attachments []Attachment `json:"attachments,omitempty"`
}

type Attachment struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int    `json:"size_bytes,omitempty"`
	Content     string `json:"content,omitempty"`
}

type InboundHandler func(ctx context.Context, msg InboundEmail) error

type Sender interface {
	SendReply(ctx context.Context, req policy.EmailRequest) (policy.Decision, error)
}

type ResendClient struct {
	apiBase       string
	apiKey        string
	fromAddress   string
	fromName      string
	webhookSecret string
	svixKey       []byte
	http          *http.Client
	clock         func() time.Time
	policy        *policy.Engine
	store         *store.Store

	mu     sync.Mutex
	seenID map[string]time.Time
}

func NewResendClient(apiKey, fromAddress, webhookSecret string, pol *policy.Engine, st *store.Store) *ResendClient {
	trimmedSecret := strings.TrimSpace(webhookSecret)
	var svixKey []byte
	if trimmedSecret != "" {
		rawSecret := strings.TrimPrefix(trimmedSecret, "whsec_")
		if decoded, err := base64.StdEncoding.DecodeString(rawSecret); err == nil && len(decoded) > 0 {
			svixKey = decoded
		} else {
			svixKey = []byte(trimmedSecret)
		}
	}
	return &ResendClient{
		apiBase:       "https://api.resend.com",
		apiKey:        strings.TrimSpace(apiKey),
		fromAddress:   strings.TrimSpace(fromAddress),
		webhookSecret: trimmedSecret,
		svixKey:       svixKey,
		http:          &http.Client{Timeout: 20 * time.Second},
		clock:         time.Now,
		policy:        pol,
		store:         st,
		seenID:        make(map[string]time.Time),
	}
}

func (c *ResendClient) SetAPIBase(u string) {
	c.apiBase = strings.TrimRight(u, "/")
}

// SetFromName configures an optional RFC 5322 display name for outbound emails
// (e.g. "GhostTeam Agent <desk@example.com>") while keeping inbound matching on the bare address.
func (c *ResendClient) SetFromName(name string) {
	clean := strings.NewReplacer("\r", "", "\n", "", "<", "", ">", "", `"`, "").Replace(strings.TrimSpace(name))
	c.fromName = strings.TrimSpace(clean)
}

func (c *ResendClient) formattedFrom() string {
	if c.fromName == "" || strings.Contains(c.fromAddress, "<") {
		return c.fromAddress
	}
	return fmt.Sprintf("%s <%s>", c.fromName, c.fromAddress)
}

func (c *ResendClient) SetClock(fn func() time.Time) {
	if fn != nil {
		c.clock = fn
	}
}

func (c *ResendClient) SendReply(ctx context.Context, req policy.EmailRequest) (policy.Decision, error) {
	dec, err := c.policy.CheckEmailSend(ctx, req)
	if err != nil {
		return dec, err
	}
	if !dec.Allow {
		if dec.DraftOnly {
			_, _ = c.store.CreateApproval(ctx, store.Approval{
				Kind:        "email_draft",
				TargetEmail: req.To,
				Body:        fmt.Sprintf("Subject: %s\n\n%s", req.Subject, req.Body),
			})
		}
		return dec, nil
	}
	if c.apiKey == "" {
		return dec, errors.New("email: RESEND_API_KEY not configured")
	}

	payload := map[string]any{
		"from":    c.formattedFrom(),
		"to":      []string{req.To},
		"subject": req.Subject,
		"text":    req.Body,
	}
	if len(req.Attachments) > 0 {
		payload["attachments"] = req.Attachments
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return dec, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+"/emails", bytes.NewReader(raw))
	if err != nil {
		return dec, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return dec, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return dec, fmt.Errorf("resend send status %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	_, _ = c.store.RecordEvent(ctx, store.Event{
		Channel:     "email",
		Direction:   "outbound",
		SenderEmail: req.To,
		PayloadJSON: string(raw),
	})
	return dec, nil
}

func (c *ResendClient) WebhookHandler(onInbound InboundHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		if c.webhookSecret == "" {
			http.Error(w, "webhook secret not configured", http.StatusUnauthorized)
			return
		}
		if err := c.verifyInboundRequest(r.Header, raw); err != nil {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}

		msg, ignored, err := c.parseInboundPayload(r.Context(), raw)
		if err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		if ignored {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"ignored"}`))
			return
		}
		if strings.TrimSpace(msg.From) == "" {
			http.Error(w, "missing from", http.StatusBadRequest)
			return
		}
		if onInbound != nil {
			if err := onInbound(r.Context(), msg); err != nil {
				http.Error(w, "processing error", http.StatusInternalServerError)
				return
			}
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	})
}

func (c *ResendClient) verifyInboundRequest(h http.Header, raw []byte) error {
	svixID := strings.TrimSpace(h.Get("svix-id"))
	svixTS := strings.TrimSpace(h.Get("svix-timestamp"))
	svixSig := strings.TrimSpace(h.Get("svix-signature"))
	if svixID != "" || svixTS != "" || svixSig != "" {
		return c.verifySvix(svixID, svixTS, svixSig, raw)
	}
	sig := strings.TrimSpace(h.Get("X-GhostTeam-Signature"))
	if !verifyHMAC(raw, sig, c.webhookSecret) {
		return errors.New("hmac signature mismatch")
	}
	return nil
}

func (c *ResendClient) verifySvix(svixID, svixTS, svixSig string, raw []byte) error {
	if len(c.svixKey) == 0 || svixID == "" || svixTS == "" || svixSig == "" {
		return errors.New("missing svix headers")
	}
	tsSec, err := strconv.ParseInt(svixTS, 10, 64)
	if err != nil {
		return errors.New("invalid svix timestamp")
	}
	now := c.clock()
	delta := now.Sub(time.Unix(tsSec, 0))
	if delta < -svixMaxSkew || delta > svixMaxSkew {
		return errors.New("stale svix timestamp")
	}
	expected := ComputeSvixSignature(svixID, svixTS, raw, c.svixKey)
	matched := false
	for _, tok := range strings.Fields(svixSig) {
		parts := strings.SplitN(tok, ",", 2)
		if len(parts) == 2 && parts[0] == "v1" && hmac.Equal([]byte(parts[1]), []byte(expected)) {
			matched = true
			break
		}
	}
	if !matched {
		return errors.New("svix signature mismatch")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, dup := c.seenID[svixID]; dup {
		return errors.New("duplicate svix id")
	}
	if len(c.seenID) > 1000 {
		cutoff := now.Add(-2 * svixMaxSkew)
		for k, ts := range c.seenID {
			if ts.Before(cutoff) {
				delete(c.seenID, k)
			}
		}
	}
	c.seenID[svixID] = now
	return nil
}

// ComputeSvixSignature computes the base64 HMAC-SHA256 signature expected by Resend/Svix webhooks.
func ComputeSvixSignature(svixID, svixTimestamp string, payload, decodedSecret []byte) string {
	mac := hmac.New(sha256.New, decodedSecret)
	_, _ = mac.Write([]byte(svixID + "." + svixTimestamp + "."))
	_, _ = mac.Write(payload)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func (c *ResendClient) parseInboundPayload(ctx context.Context, raw []byte) (InboundEmail, bool, error) {
	var envelope struct {
		Type string `json:"type"`
		Data struct {
			EmailID     string   `json:"email_id"`
			From        string   `json:"from"`
			To          []string `json:"to"`
			Subject     string   `json:"subject"`
			Text        string   `json:"text"`
			MessageID   string   `json:"message_id"`
			Attachments []struct {
				ID          string `json:"id"`
				Filename    string `json:"filename"`
				ContentType string `json:"content_type"`
				Content     string `json:"content"`
			} `json:"attachments"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil && envelope.Type != "" {
		if envelope.Type != "email.received" {
			return InboundEmail{}, true, nil
		}
		msg := InboundEmail{
			From:      strings.TrimSpace(envelope.Data.From),
			To:        envelope.Data.To,
			Subject:   strings.TrimSpace(envelope.Data.Subject),
			Text:      strings.TrimSpace(envelope.Data.Text),
			MessageID: strings.TrimSpace(envelope.Data.MessageID),
		}
		for _, a := range envelope.Data.Attachments {
			att := Attachment{
				Filename:    a.Filename,
				ContentType: a.ContentType,
				Content:     a.Content,
			}
			if att.Content == "" && a.ID != "" && envelope.Data.EmailID != "" && c.apiKey != "" {
				if fetched, err := c.fetchReceivedAttachment(ctx, envelope.Data.EmailID, a.ID); err == nil && len(fetched) > 0 {
					att.Content = base64.StdEncoding.EncodeToString(fetched)
					att.SizeBytes = len(fetched)
				}
			}
			msg.Attachments = append(msg.Attachments, att)
		}
		if msg.Text == "" && envelope.Data.EmailID != "" && c.apiKey != "" {
			if body, subj, err := c.fetchReceivedEmailBody(ctx, envelope.Data.EmailID); err == nil {
				if msg.Text == "" {
					msg.Text = body
				}
				if msg.Subject == "" {
					msg.Subject = subj
				}
			}
		}
		return msg, false, nil
	}

	var msg InboundEmail
	if err := json.Unmarshal(raw, &msg); err != nil {
		return InboundEmail{}, false, err
	}
	return msg, false, nil
}

func (c *ResendClient) fetchReceivedEmailBody(ctx context.Context, emailID string) (string, string, error) {
	if !safeResendIDRE.MatchString(emailID) {
		return "", "", errors.New("invalid resend email id")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase+"/emails/receiving/"+emailID, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", "", err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("resend receiving metadata status %d", resp.StatusCode)
	}
	var out struct {
		Subject string `json:"subject"`
		Text    string `json:"text"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&out); err != nil {
		return "", "", err
	}
	return strings.TrimSpace(out.Text), strings.TrimSpace(out.Subject), nil
}

func (c *ResendClient) fetchReceivedAttachment(ctx context.Context, emailID, attachmentID string) ([]byte, error) {
	if !safeResendIDRE.MatchString(emailID) || !safeResendIDRE.MatchString(attachmentID) {
		return nil, errors.New("invalid resend attachment id")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase+"/emails/receiving/"+emailID+"/attachments/"+attachmentID, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("resend attachment status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	var meta struct {
		DownloadURL string `json:"download_url"`
	}
	if json.Unmarshal(raw, &meta) == nil && strings.TrimSpace(meta.DownloadURL) != "" {
		if !isSafeResendDownloadURL(meta.DownloadURL, c.apiBase) {
			return nil, errors.New("resend: unsafe attachment download url")
		}
		dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, meta.DownloadURL, nil)
		if err != nil {
			return nil, err
		}
		dlClient := *c.http
		dlClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("resend: too many redirects")
			}
			if !isSafeResendDownloadURL(req.URL.String(), c.apiBase) {
				return errors.New("resend: unsafe redirect target")
			}
			return nil
		}
		dlResp, err := dlClient.Do(dlReq)
		if err != nil {
			return nil, err
		}
		defer func() {
			_, _ = io.Copy(io.Discard, io.LimitReader(dlResp.Body, 4<<10))
			_ = dlResp.Body.Close()
		}()
		if dlResp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("resend attachment download status %d", dlResp.StatusCode)
		}
		return io.ReadAll(io.LimitReader(dlResp.Body, 2<<20))
	}
	return raw, nil
}

func isSafeResendDownloadURL(rawURL, apiBase string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	if base, bErr := url.Parse(strings.TrimSpace(apiBase)); bErr == nil && base.Host != "" {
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

// PollReceivedOnce fetches recent Resend received emails, filters strictly for this client's configured
// fromAddress, deduplicates via SQLite processed_emails, hydrates body and attachments, and invokes onInbound.
func (c *ResendClient) PollReceivedOnce(ctx context.Context, onInbound InboundHandler) (int, error) {
	if c.apiKey == "" {
		return 0, errors.New("email: RESEND_API_KEY not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase+"/emails/receiving?limit=20", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("resend list receiving status %d", resp.StatusCode)
	}
	var listed struct {
		Data []struct {
			ID          string   `json:"id"`
			From        string   `json:"from"`
			To          []string `json:"to"`
			Subject     string   `json:"subject"`
			MessageID   string   `json:"message_id"`
			Attachments []struct {
				ID          string `json:"id"`
				Filename    string `json:"filename"`
				ContentType string `json:"content_type"`
			} `json:"attachments"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&listed); err != nil {
		return 0, err
	}

	target := strings.ToLower(strings.TrimSpace(c.fromAddress))
	processed := 0
	for i := len(listed.Data) - 1; i >= 0; i-- {
		item := listed.Data[i]
		if !matchesRecipient(item.To, target) {
			continue
		}
		if c.store != nil {
			fresh, err := c.store.MarkEmailProcessed(ctx, item.ID)
			if err != nil {
				return processed, err
			}
			if !fresh {
				continue
			}
		}

		msg := InboundEmail{
			From:      strings.TrimSpace(item.From),
			To:        item.To,
			Subject:   strings.TrimSpace(item.Subject),
			MessageID: strings.TrimSpace(item.MessageID),
		}
		if body, subj, err := c.fetchReceivedEmailBody(ctx, item.ID); err == nil {
			msg.Text = body
			if msg.Subject == "" {
				msg.Subject = subj
			}
		}
		for _, a := range item.Attachments {
			att := Attachment{
				Filename:    a.Filename,
				ContentType: a.ContentType,
			}
			if a.ID != "" {
				if fetched, err := c.fetchReceivedAttachment(ctx, item.ID, a.ID); err == nil && len(fetched) > 0 {
					att.Content = base64.StdEncoding.EncodeToString(fetched)
					att.SizeBytes = len(fetched)
				}
			}
			msg.Attachments = append(msg.Attachments, att)
		}
		if onInbound != nil {
			if err := onInbound(ctx, msg); err != nil {
				if c.store != nil {
					_ = c.store.UnmarkEmailProcessed(ctx, item.ID)
				}
				return processed, err
			}
		}
		processed++
	}
	return processed, nil
}

func matchesRecipient(recipients []string, target string) bool {
	if target == "" {
		return true
	}
	for _, r := range recipients {
		addr := strings.ToLower(strings.TrimSpace(r))
		if idx := strings.IndexByte(addr, '<'); idx >= 0 {
			if end := strings.IndexByte(addr[idx:], '>'); end > 0 {
				addr = strings.TrimSpace(addr[idx+1 : idx+end])
			}
		}
		if addr == target {
			return true
		}
	}
	return false
}

func ComputeSignature(payload []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func verifyHMAC(payload []byte, providedHex, secret string) bool {
	expected := ComputeSignature(payload, secret)
	return hmac.Equal([]byte(strings.ToLower(providedHex)), []byte(expected))
}
