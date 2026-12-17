package email

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjkoh/ghostdesk/internal/config"
	"github.com/wjkoh/ghostdesk/internal/policy"
	"github.com/wjkoh/ghostdesk/internal/store"
)

func TestResendExternalBecomesDraftAndWebhookVerifiesHMAC(t *testing.T) {
	var hits atomic.Int32
	var lastFrom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) == nil {
			lastFrom, _ = body["from"].(string)
		}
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
	cli.SetFromName("Acme AI Agent")

	// Internal email formats RFC 5322 display name in Resend "from" header.
	decInt, err := cli.SendReply(context.Background(), policy.EmailRequest{
		To:      "alice@example.com",
		Subject: "Summary",
		Body:    "Ready.",
		Summary: true,
	})
	if err != nil || !decInt.Allow {
		t.Fatalf("expected internal send allowed, got dec=%+v err=%v", decInt, err)
	}
	if lastFrom != "Acme AI Agent <desk@example.com>" {
		t.Fatalf("expected formatted display name in from header, got %q", lastFrom)
	}
	hits.Store(0)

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

func TestResendProductionSvixWebhookAndHydration(t *testing.T) {
	var apiURL string
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emails/receiving/em_rcv_1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"subject":"Calendar Invite","text":"See attached invite."}`))
		case "/emails/receiving/em_rcv_1/attachments/att_ics_1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"download_url":"` + apiURL + `/cdn/invite.ics"}`))
		case "/cdn/invite.ics":
			_, _ = w.Write([]byte("BEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:u1\r\nEND:VEVENT\r\nEND:VCALENDAR"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()
	apiURL = apiSrv.URL

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "svix.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	rawKey := []byte("resend-svix-signing-key-32-bytes")
	whsec := "whsec_" + base64.StdEncoding.EncodeToString(rawKey)
	now := time.Date(2026, 12, 16, 23, 35, 0, 0, time.UTC)

	cli := NewResendClient("re_live_test", "desk@example.com", whsec, policy.New(wl, st), st)
	cli.SetAPIBase(apiSrv.URL)
	cli.SetClock(func() time.Time { return now })

	var got InboundEmail
	h := cli.WebhookHandler(func(_ context.Context, msg InboundEmail) error {
		got = msg
		return nil
	})

	payload := []byte(`{"type":"email.received","data":{"email_id":"em_rcv_1","from":"alice@example.com","to":["desk@example.com"],"subject":"Calendar Invite","attachments":[{"id":"att_ics_1","filename":"invite.ics","content_type":"text/calendar"}]}}`)
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := "v1," + ComputeSvixSignature("msg_svix_1", ts, payload, rawKey)

	req := httptest.NewRequest(http.MethodPost, "/webhooks/resend", bytes.NewReader(payload))
	req.Header.Set("svix-id", "msg_svix_1")
	req.Header.Set("svix-timestamp", ts)
	req.Header.Set("svix-signature", sig)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for valid Svix webhook, got %d", rec.Code)
	}
	if got.Text != "See attached invite." || len(got.Attachments) != 1 || got.Attachments[0].Content == "" {
		t.Fatalf("expected hydrated body and attachment, got %+v", got)
	}
	decodedICS, _ := base64.StdEncoding.DecodeString(got.Attachments[0].Content)
	if !strings.Contains(string(decodedICS), "BEGIN:VCALENDAR") {
		t.Fatalf("expected hydrated .ics content, got %q", string(decodedICS))
	}

	// Replay with same svix-id fails closed with 401.
	reqRep := httptest.NewRequest(http.MethodPost, "/webhooks/resend", bytes.NewReader(payload))
	reqRep.Header.Set("svix-id", "msg_svix_1")
	reqRep.Header.Set("svix-timestamp", ts)
	reqRep.Header.Set("svix-signature", sig)
	recRep := httptest.NewRecorder()
	h.ServeHTTP(recRep, reqRep)
	if recRep.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on Svix replay, got %d", recRep.Code)
	}
}

func TestResendPollReceivedFiltersTargetAndDeduplicates(t *testing.T) {
	var apiURL string
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/emails/receiving":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[
				{"id":"em_match_1","from":"alice@example.com","to":["desk@example.com"],"subject":"For Desk","attachments":[{"id":"att_1","filename":"invite.ics","content_type":"text/calendar"}]},
				{"id":"em_other_2","from":"bob@example.com","to":["other@ingest.example.com"],"subject":"Ignore Me"}
			]}`))
		case r.URL.Path == "/emails/receiving/em_match_1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"subject":"For Desk","text":"Hydrated body text."}`))
		case r.URL.Path == "/emails/receiving/em_match_1/attachments/att_1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"download_url":"` + apiURL + `/cdn/att_1.ics"}`))
		case r.URL.Path == "/cdn/att_1.ics":
			_, _ = w.Write([]byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()
	apiURL = apiSrv.URL

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "poll.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	cli := NewResendClient("re_poll_test", "desk@example.com", "", policy.New(wl, st), st)
	cli.SetAPIBase(apiSrv.URL)

	var seen []InboundEmail
	n, err := cli.PollReceivedOnce(context.Background(), func(_ context.Context, msg InboundEmail) error {
		seen = append(seen, msg)
		return nil
	})
	if err != nil || n != 1 || len(seen) != 1 {
		t.Fatalf("expected 1 matching email processed, got n=%d len=%d err=%v", n, len(seen), err)
	}
	if seen[0].From != "alice@example.com" || seen[0].Text != "Hydrated body text." || len(seen[0].Attachments) != 1 {
		t.Fatalf("unexpected hydrated email: %+v", seen[0])
	}

	// Second poll must deduplicate via SQLite processed_emails and process 0 emails.
	n2, err := cli.PollReceivedOnce(context.Background(), func(_ context.Context, msg InboundEmail) error {
		seen = append(seen, msg)
		return nil
	})
	if err != nil || n2 != 0 || len(seen) != 1 {
		t.Fatalf("expected 0 emails on duplicate poll, got n2=%d len=%d err=%v", n2, len(seen), err)
	}
}
