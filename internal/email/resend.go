package email

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/wjkoh/ghostdesk/internal/policy"
	"github.com/wjkoh/ghostdesk/internal/store"
)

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
	webhookSecret string
	http          *http.Client
	policy        *policy.Engine
	store         *store.Store
}

func NewResendClient(apiKey, fromAddress, webhookSecret string, pol *policy.Engine, st *store.Store) *ResendClient {
	return &ResendClient{
		apiBase:       "https://api.resend.com",
		apiKey:        strings.TrimSpace(apiKey),
		fromAddress:   strings.TrimSpace(fromAddress),
		webhookSecret: strings.TrimSpace(webhookSecret),
		http:          &http.Client{Timeout: 20 * time.Second},
		policy:        pol,
		store:         st,
	}
}

func (c *ResendClient) SetAPIBase(u string) {
	c.apiBase = strings.TrimRight(u, "/")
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
		"from":    c.fromAddress,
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
		if c.webhookSecret != "" {
			sig := strings.TrimSpace(r.Header.Get("X-GhostDesk-Signature"))
			if !verifyHMAC(raw, sig, c.webhookSecret) {
				http.Error(w, "invalid signature", http.StatusUnauthorized)
				return
			}
		}

		var msg InboundEmail
		if err := json.Unmarshal(raw, &msg); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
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

func ComputeSignature(payload []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func verifyHMAC(payload []byte, providedHex, secret string) bool {
	expected := ComputeSignature(payload, secret)
	return hmac.Equal([]byte(strings.ToLower(providedHex)), []byte(expected))
}
