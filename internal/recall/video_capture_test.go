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

func TestCreateBotVideoCaptureOptInAndWebhookHydration(t *testing.T) {
	t.Parallel()

	rawSecret := []byte("0123456789abcdef0123456789abcdef")
	webhookSecret := "whsec_" + base64.StdEncoding.EncodeToString(rawSecret)
	fixedNow := time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC)

	var lastCreateBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/bot":
			if err := json.NewDecoder(r.Body).Decode(&lastCreateBody); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"bot_vid_1","status":"ready"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/bot/bot_vid_1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"bot_vid_1",
				"recordings":[{
					"id":"rec_vid_1",
					"media_shortcuts":{
						"video_mixed":{"data":{"download_url":"https://media.example.test/video_mixed.mp4"}},
						"audio_mixed":{"data":{"download_url":"https://media.example.test/audio_mixed.mp3"}}
					}
				}]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIKey:        "recall_test_key",
		WebhookSecret: webhookSecret,
		BaseURL:       srv.URL,
	})
	cli.SetHTTPClient(srv.Client())
	cli.SetClock(func() time.Time { return fixedNow })

	// 1. Default (CaptureVideo=false) must keep video_mixed_mp4=null with zero behavior change.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL: "https://meet.google.com/abc-defg-hij",
	}); err != nil {
		t.Fatalf("CreateBot default: %v", err)
	}
	rc, ok := lastCreateBody["recording_config"].(map[string]any)
	if !ok {
		t.Fatalf("missing recording_config: %+v", lastCreateBody)
	}
	if v, exists := rc["video_mixed_mp4"]; !exists || v != nil {
		t.Fatalf("expected video_mixed_mp4=null by default, got exists=%v val=%#v", exists, v)
	}
	if _, exists := rc["video_mixed_layout"]; exists {
		t.Fatalf("unexpected video_mixed_layout when CaptureVideo=false: %#v", rc["video_mixed_layout"])
	}

	// 2. Opt-in (CaptureVideo=true) must enable video_mixed_mp4={} and layout options.
	lastCreateBody = nil
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL:   "https://meet.google.com/abc-defg-hij",
		CaptureVideo: true,
	}); err != nil {
		t.Fatalf("CreateBot CaptureVideo=true: %v", err)
	}
	rc, ok = lastCreateBody["recording_config"].(map[string]any)
	if !ok {
		t.Fatalf("missing recording_config: %+v", lastCreateBody)
	}
	if v, ok := rc["video_mixed_mp4"].(map[string]any); !ok || len(v) != 0 {
		t.Fatalf("expected video_mixed_mp4={}, got %#v", rc["video_mixed_mp4"])
	}
	if rc["video_mixed_layout"] != "speaker_view" {
		t.Fatalf("expected video_mixed_layout=speaker_view, got %#v", rc["video_mixed_layout"])
	}
	if rc["video_mixed_participant_video_when_screenshare"] != "beside" {
		t.Fatalf("expected video_mixed_participant_video_when_screenshare=beside, got %#v", rc["video_mixed_participant_video_when_screenshare"])
	}

	// 3. video_mixed.done webhook hydrates VideoURL from GetBot media_shortcuts.
	var gotEv WebhookEvent
	handler := cli.WebhookHandler(func(_ context.Context, ev WebhookEvent) error {
		gotEv = ev
		return nil
	})
	payload := []byte(`{"event":"video_mixed.done","data":{"bot":{"id":"bot_vid_1"}}}`)
	tsStr := strconv.FormatInt(fixedNow.Unix(), 10)
	sig := "v1," + ComputeWebhookSignature("msg_vid_1", tsStr, payload, rawSecret)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/recall", bytes.NewReader(payload))
	req.Header.Set("webhook-id", "msg_vid_1")
	req.Header.Set("webhook-timestamp", tsStr)
	req.Header.Set("webhook-signature", sig)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for video_mixed.done, got %d (%s)", rec.Code, rec.Body.String())
	}
	if gotEv.VideoURL != "https://media.example.test/video_mixed.mp4" {
		t.Fatalf("expected hydrated VideoURL, got %q", gotEv.VideoURL)
	}
}
