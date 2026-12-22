package recall

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCreateBotCaptureVideoToggle(t *testing.T) {
	var captured []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		captured = append(captured, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"bot_video_test"}`))
	}))
	defer srv.Close()

	client := NewClient(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
	})

	// Default (CaptureVideo=false): video_mixed_mp4 must be null and layout fields omitted.
	if _, err := client.CreateBot(context.Background(), BotRequest{
		MeetingURL: "https://meet.google.com/abc-defg-hij",
	}); err != nil {
		t.Fatalf("CreateBot default: %v", err)
	}
	// Opt-in (CaptureVideo=true): video_mixed_mp4={} + speaker_view + beside.
	if _, err := client.CreateBot(context.Background(), BotRequest{
		MeetingURL:   "https://meet.google.com/abc-defg-hij",
		CaptureVideo: true,
	}); err != nil {
		t.Fatalf("CreateBot capture video: %v", err)
	}

	if len(captured) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(captured))
	}
	rc0, _ := captured[0]["recording_config"].(map[string]any)
	if v, ok := rc0["video_mixed_mp4"]; !ok || v != nil {
		t.Fatalf("expected default video_mixed_mp4=null, got %#v (present=%v)", v, ok)
	}
	if _, exists := rc0["video_mixed_layout"]; exists {
		t.Fatalf("expected no video_mixed_layout when CaptureVideo=false")
	}

	rc1, _ := captured[1]["recording_config"].(map[string]any)
	if m, ok := rc1["video_mixed_mp4"].(map[string]any); !ok || len(m) != 0 {
		t.Fatalf("expected video_mixed_mp4={}, got %#v", rc1["video_mixed_mp4"])
	}
	if rc1["video_mixed_layout"] != "speaker_view" {
		t.Fatalf("expected video_mixed_layout=speaker_view, got %#v", rc1["video_mixed_layout"])
	}
	if rc1["video_mixed_participant_video_when_screenshare"] != "beside" {
		t.Fatalf("expected video_mixed_participant_video_when_screenshare=beside, got %#v", rc1["video_mixed_participant_video_when_screenshare"])
	}
}

func TestWebhookVideoMixedDoneHydratesVideoURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/bot/bot_vid_1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "bot_vid_1",
			"recordings": [{
				"id": "rec_1",
				"media_shortcuts": {
					"video_mixed": {
						"data": { "download_url": "https://cdn.example.test/video_mixed.mp4" }
					}
				}
			}]
		}`))
	}))
	defer srv.Close()

	rawSecret := []byte("0123456789abcdef0123456789abcdef")
	secret := "whsec_" + base64.StdEncoding.EncodeToString(rawSecret)
	client := NewClient(Config{
		APIKey:        "test-key",
		BaseURL:       srv.URL,
		WebhookSecret: secret,
	})

	var got WebhookEvent
	handler := client.WebhookHandler(func(_ context.Context, ev WebhookEvent) error {
		got = ev
		return nil
	})

	payload := []byte(`{"event":"video_mixed.done","data":{"bot":{"id":"bot_vid_1"}}}`)
	ts := time.Now().UTC().Unix()
	msgID := "msg_vid_1"
	sig := ComputeWebhookSignature(msgID, json.Number(string(rune('0'))).String(), payload, rawSecret)
	_ = sig
	tsStr := time.Now().UTC().Format("2006")
	_ = tsStr
	tsHeader := json.Number(int64ToString(ts)).String()
	sigHeader := "v1," + ComputeWebhookSignature(msgID, tsHeader, payload, rawSecret)

	req := httptest.NewRequest(http.MethodPost, "/webhooks/recall", bytes.NewReader(payload))
	req.Header.Set("webhook-id", msgID)
	req.Header.Set("webhook-timestamp", tsHeader)
	req.Header.Set("webhook-signature", sigHeader)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rec.Code, rec.Body.String())
	}
	if got.Event != "video_mixed.done" {
		t.Fatalf("expected event video_mixed.done, got %q", got.Event)
	}
	if got.VideoURL != "https://cdn.example.test/video_mixed.mp4" {
		t.Fatalf("expected hydrated VideoURL, got %q", got.VideoURL)
	}
}

func int64ToString(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
