package recall

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRecallCreateBotScheduledAndWebhookVerification(t *testing.T) {
	t.Parallel()

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/bot":
			if r.Header.Get("Authorization") != "Token rec_test_key" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if body["join_at"] == "" {
				http.Error(w, "missing join_at", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"bot_abc123","bot_name":"Acme Notetaker","join_at":"2026-12-18T18:00:00Z","metadata":{"meeting_uid":"mtg-1"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/bot/bot_abc123":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"bot_abc123",
				"metadata":{"meeting_uid":"mtg-1"},
				"recordings":[{
					"media_shortcuts":{
						"transcript":{"data":{"download_url":"` + srvURL + `/download/transcript.json"}}
					}
				}]
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/download/transcript.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"participant":{"name":"Alice Smith"},"words":[{"text":"Direct"},{"text":"wires"},{"text":"work."}]},
				{"participant":{"name":"Bob Jones"},"words":[{"text":"Confirmed."}]}
			]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	rawSecret := []byte("super-secret-signing-key-32bytes")
	whsec := "whsec_" + base64.StdEncoding.EncodeToString(rawSecret)
	fixedNow := time.Date(2026, 12, 16, 23, 30, 0, 0, time.UTC)

	cli := NewClient(Config{
		APIKey:        "rec_test_key",
		Region:        "us-west-2",
		WebhookSecret: whsec,
		BotName:       "Acme Notetaker",
		BaseURL:       srv.URL,
	})
	cli.SetHTTPClient(srv.Client())
	cli.SetClock(func() time.Time { return fixedNow })

	// 1. Reject unsupported meeting URLs fail-closed.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL: "http://169.254.169.254/latest/meta-data",
	}); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL, got %v", err)
	}

	// 2. Schedule a Google Meet bot with join_at and metadata.
	joinAt := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	bot, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL: "https://meet.google.com/abc-defg-hij",
		JoinAt:     &joinAt,
		Metadata:   map[string]string{"meeting_uid": "mtg-1"},
	})
	if err != nil || bot.ID != "bot_abc123" {
		t.Fatalf("CreateBot failed: bot=%+v err=%v", bot, err)
	}

	// 3. Verified webhook-* headers hydrate transcript and block replay.
	var received WebhookEvent
	handler := cli.WebhookHandler(func(_ context.Context, ev WebhookEvent) error {
		received = ev
		return nil
	})
	payload := []byte(`{"event":"transcript.done","data":{"bot":{"id":"bot_abc123","metadata":{"meeting_uid":"mtg-1"}}}}`)
	tsStr := strconv.FormatInt(fixedNow.Unix(), 10)
	sig := "v1," + ComputeWebhookSignature("msg_1", tsStr, payload, rawSecret)

	// Bad signature returns 401.
	badReq := httptest.NewRequest(http.MethodPost, "/webhooks/recall", bytes.NewReader(payload))
	badReq.Header.Set("webhook-id", "msg_bad")
	badReq.Header.Set("webhook-timestamp", tsStr)
	badReq.Header.Set("webhook-signature", "v1,invalid")
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad signature, got %d", badRec.Code)
	}

	// Valid signature returns 202 and downloads formatted speaker transcript.
	okReq := httptest.NewRequest(http.MethodPost, "/webhooks/recall", bytes.NewReader(payload))
	okReq.Header.Set("webhook-id", "msg_1")
	okReq.Header.Set("webhook-timestamp", tsStr)
	okReq.Header.Set("webhook-signature", sig)
	okRec := httptest.NewRecorder()
	handler.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for valid webhook, got %d", okRec.Code)
	}
	if !strings.Contains(received.Transcript, "Alice Smith: Direct wires work.") || !strings.Contains(received.Transcript, "Bob Jones: Confirmed.") {
		t.Fatalf("unexpected hydrated transcript: %q", received.Transcript)
	}

	// Replay with same webhook-id returns 401.
	repReq := httptest.NewRequest(http.MethodPost, "/webhooks/recall", bytes.NewReader(payload))
	repReq.Header.Set("webhook-id", "msg_1")
	repReq.Header.Set("webhook-timestamp", tsStr)
	repReq.Header.Set("webhook-signature", sig)
	repRec := httptest.NewRecorder()
	handler.ServeHTTP(repRec, repReq)
	if repRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on webhook replay, got %d", repRec.Code)
	}
}
