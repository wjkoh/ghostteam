package recall

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestCreateBotCaptureVideoDefaultAndOptIn(t *testing.T) {
	var capturedBodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/bot" {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			capturedBodies = append(capturedBodies, body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"bot-vid-1","meeting_url":"https://meet.google.com/abc-defg-hij","status_changes":[{"code":"ready"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})

	// Default (CaptureVideo=false): video_mixed_mp4 must be null and layout fields omitted.
	if _, err := c.CreateBot(context.Background(), BotRequest{
		MeetingURL: "https://meet.google.com/abc-defg-hij",
	}); err != nil {
		t.Fatalf("CreateBot default: %v", err)
	}

	// Opt-in (CaptureVideo=true): video_mixed_mp4={}, speaker_view, beside.
	if _, err := c.CreateBot(context.Background(), BotRequest{
		MeetingURL:   "https://meet.google.com/abc-defg-hij",
		CaptureVideo: true,
	}); err != nil {
		t.Fatalf("CreateBot opt-in: %v", err)
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 CreateBot requests, got %d", len(capturedBodies))
	}

	defRec := capturedBodies[0]["recording_config"].(map[string]any)
	if v, ok := defRec["video_mixed_mp4"]; !ok || v != nil {
		t.Fatalf("expected default video_mixed_mp4=null, got %#v (present=%v)", v, ok)
	}
	if _, ok := defRec["video_mixed_layout"]; ok {
		t.Fatalf("expected no video_mixed_layout when CaptureVideo=false")
	}

	optRec := capturedBodies[1]["recording_config"].(map[string]any)
	if _, ok := optRec["video_mixed_mp4"].(map[string]any); !ok {
		t.Fatalf("expected opt-in video_mixed_mp4={}, got %#v", optRec["video_mixed_mp4"])
	}
	if optRec["video_mixed_layout"] != "speaker_view" {
		t.Fatalf("expected video_mixed_layout=speaker_view, got %#v", optRec["video_mixed_layout"])
	}
	if optRec["video_mixed_participant_video_when_screenshare"] != "beside" {
		t.Fatalf("expected video_mixed_participant_video_when_screenshare=beside, got %#v", optRec["video_mixed_participant_video_when_screenshare"])
	}
}

func TestWebhookVideoMixedDoneHydratesVideoURL(t *testing.T) {
	if !isArtifactReadyEvent("video_mixed.done") {
		t.Fatalf("expected video_mixed.done to be an artifact-ready event")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/bot/bot-vid-2" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"bot-vid-2",
				"recordings":[{
					"media_shortcuts":{
						"video_mixed":{"data":{"download_url":"https://media.example.test/video/bot-vid-2.mp4"}}
					}
				}]
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	secretRaw := []byte("test-secret-bytes-1234567890")
	secret := "whsec_" + base64.StdEncoding.EncodeToString(secretRaw)
	c := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL, WebhookSecret: secret})

	var got WebhookEvent
	handler := c.WebhookHandler(func(_ context.Context, ev WebhookEvent) error {
		got = ev
		return nil
	})

	payload := []byte(`{"event":"video_mixed.done","data":{"bot":{"id":"bot-vid-2"}}}`)
	msgID := "msg_video_1"
	tsStr := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	sig := "v1," + ComputeWebhookSignature(msgID, tsStr, payload, secretRaw)

	req := httptest.NewRequest(http.MethodPost, "/webhooks/recall", bytes.NewReader(payload))
	req.Header.Set("webhook-id", msgID)
	req.Header.Set("webhook-timestamp", tsStr)
	req.Header.Set("webhook-signature", sig)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d body=%s", rr.Code, rr.Body.String())
	}
	if got.VideoURL != "https://media.example.test/video/bot-vid-2.mp4" {
		t.Fatalf("expected hydrated VideoURL, got %q", got.VideoURL)
	}
}
