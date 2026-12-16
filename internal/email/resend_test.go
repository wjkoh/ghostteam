package email

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/wjkoh/ghostdesk/internal/config"
	"github.com/wjkoh/ghostdesk/internal/policy"
	"github.com/wjkoh/ghostdesk/internal/store"
)

func TestResendExternalBecomesDraftAndWebhookVerifiesHMAC(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"em_123"}`))
	}))
	defer srv.Close()

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "em.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	cli := NewResendClient("re_test", "desk@example.com", "topsecret", policy.New(wl, st), st)
	cli.SetAPIBase(srv.URL)

	// External email becomes draft in approvals queue without calling Resend API.
	dec, err := cli.SendReply(context.Background(), policy.EmailRequest{
		To:      "counsel@outside.org",
		Subject: "Follow-up",
		Body:    "Draft text.",
		Summary: true,
	})
	if err != nil || dec.Allow || !dec.DraftOnly {
		t.Fatalf("expected DraftOnly=true, got dec=%+v err=%v", dec, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls for external draft, got %d", hits.Load())
	}
	m, _ := st.Metrics(context.Background())
	if m.PendingApprovals != 1 {
		t.Fatalf("expected 1 pending approval for external draft, got %d", m.PendingApprovals)
	}

	// Webhook rejects bad signature and accepts valid HMAC.
	var received InboundEmail
	h := cli.WebhookHandler(func(ctx context.Context, msg InboundEmail) error {
		received = msg
		return nil
	})
	payload := []byte(`{"from":"alice@example.com","subject":"Fwd: Memo","text":"Summary please"}`)

	reqBad := httptest.NewRequest(http.MethodPost, "/webhooks/resend", bytes.NewReader(payload))
	reqBad.Header.Set("X-GhostDesk-Signature", "deadbeef")
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad signature, got %d", recBad.Code)
	}

	reqOK := httptest.NewRequest(http.MethodPost, "/webhooks/resend", bytes.NewReader(payload))
	reqOK.Header.Set("X-GhostDesk-Signature", ComputeSignature(payload, "topsecret"))
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for valid webhook, got %d", recOK.Code)
	}
	if received.From != "alice@example.com" {
		t.Fatalf("unexpected inbound sender: %q", received.From)
	}
}
