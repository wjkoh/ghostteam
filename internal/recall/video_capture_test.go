package recall

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCreateBotCaptureVideoDefaultAndOptIn(t *testing.T) {
	var captured []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		captured = append(captured, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"bot_vid_1","status_changes":[{"code":"ready"}]}`))
	}))
	defer srv.Close()

	client := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})

	// Default (CaptureVideo=false) must preserve video_mixed_mp4=null.
	if _, err := client.CreateBot(context.Background(), BotRequest{
		MeetingURL: "https://meet.google.com/abc-defg-hij",
	}); err != nil {
		t.Fatalf("CreateBot default: %v", err)
	}

	// Opt-in (CaptureVideo=true) must enable video_mixed_mp4 + speaker_view + beside layout.
	if _, err := client.CreateBot(context.Background(), BotRequest{
		MeetingURL:   "https://meet.google.com/abc-defg-hij",
		CaptureVideo: true,
	}); err != nil {
		t.Fatalf("CreateBot opt-in: %v", err)
	}

	if len(captured) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(captured))
	}

	rcDefault, ok := captured[0]["recording_config"].(map[string]any)
	if !ok {
		t.Fatalf("missing recording_config in default request")
	}
	if v, exists := rcDefault["video_mixed_mp4"]; !exists || v != nil {
		t.Fatalf("expected video_mixed_mp4=null by default, got exists=%v val=%#v", exists, v)
	}
	if _, exists := rcDefault["video_mixed_layout"]; exists {
		t.Fatalf("unexpected video_mixed_layout when CaptureVideo=false")
	}

	rcOptIn, ok := captured[1]["recording_config"].(map[string]any)
	if !ok {
		t.Fatalf("missing recording_config in opt-in request")
	}
	if vm, ok := rcOptIn["video_mixed_mp4"].(map[string]any); !ok || vm == nil {
		t.Fatalf("expected video_mixed_mp4={} when CaptureVideo=true, got %#v", rcOptIn["video_mixed_mp4"])
	}
	if rcOptIn["video_mixed_layout"] != "speaker_view" {
		t.Fatalf("expected video_mixed_layout=speaker_view, got %#v", rcOptIn["video_mixed_layout"])
	}
	if rcOptIn["video_mixed_participant_video_when_screenshare"] != "beside" {
		t.Fatalf("expected video_mixed_participant_video_when_screenshare=beside, got %#v", rcOptIn["video_mixed_participant_video_when_screenshare"])
	}
}

func TestWebhookVideoMixedDoneHydratesVideoURL(t *testing.T) {
	if !isArtifactReadyEvent("video_mixed.done") {
		t.Fatalf("expected video_mixed.done to be treated as artifact-ready event")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/bot/bot_vid_2" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"bot_vid_2",
				"recordings":[{
					"id":"rec_2",
					"media_shortcuts":{
						"video_mixed":{"data":{"download_url":"https://media.example.com/mixed.mp4"}},
						"audio_mixed":{"data":{"download_url":"https://media.example.com/mixed.mp3"}}
					}
				}]
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	secretBytes := []byte("0123456789abcdef0123456789abcdef")
	secret := "whsec_" + base64.StdEncoding.EncodeToString(secretBytes)
	client := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL, WebhookSecret: secret})
	var received WebhookEvent
	handler := client.WebhookHandler(func(_ context.Context, ev WebhookEvent) error {
		received = ev
		return nil
	})

	payload := []byte(`{"event":"video_mixed.done","data":{"bot":{"id":"bot_vid_2"}}}`)
	msgID := "msg_video_1"
	ts := fmt.Sprintf("%d", time.Now().UTC().Unix())
	mac := hmac.New(sha256.New, secretBytes)
	mac.Write([]byte(msgID + "." + ts + "." + string(payload)))
	sig := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, "/webhooks/recall", bytes.NewReader(payload))
	req.Header.Set("svix-id", msgID)
	req.Header.Set("svix-timestamp", ts)
	req.Header.Set("svix-signature", sig)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d: %s", rec.Code, rec.Body.String())
	}
	if received.VideoURL != "https://media.example.com/mixed.mp4" {
		t.Fatalf("expected hydrated VideoURL, got %q", received.VideoURL)
	}
	if received.AudioURL != "https://media.example.com/mixed.mp3" {
		t.Fatalf("expected hydrated AudioURL, got %q", received.AudioURL)
	}
}
