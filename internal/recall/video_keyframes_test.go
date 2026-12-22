package recall

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestCreateBotCaptureVideoOptInAndVideoMixedWebhookHydration(t *testing.T) {
	var capturedPayloads []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/bot":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode create bot: %v", err)
			}
			capturedPayloads = append(capturedPayloads, body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"bot-vid-1","meeting_url":"https://meet.google.com/abc-defg-hij"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/bot/bot-vid-1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": "bot-vid-1",
				"recordings": [{
					"id": "rec-vid-1",
					"media_shortcuts": {
						"video_mixed": {
							"data": {"download_url": "https://cdn.example.test/video/bot-vid-1.mp4"}
						}
					}
				}]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	secret := "whsec_dGVzdC1zZWNyZXQtdmlkZW8="
	cli := NewClient(Config{
		APIKey:        "rk-test",
		BaseURL:       srv.URL,
		WebhookSecret: secret,
	})
	cli.http = srv.Client()

	// 1. Default CaptureVideo=false must keep video_mixed_mp4=null and omit layout fields.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL: "https://meet.google.com/abc-defg-hij",
	}); err != nil {
		t.Fatalf("CreateBot default: %v", err)
	}
	// 2. Opt-in CaptureVideo=true must enable video_mixed_mp4={} and speaker_view + beside layout.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL:   "https://meet.google.com/abc-defg-hij",
		CaptureVideo: true,
	}); err != nil {
		t.Fatalf("CreateBot CaptureVideo=true: %v", err)
	}

	if len(capturedPayloads) != 2 {
		t.Fatalf("expected 2 create bot payloads, got %d", len(capturedPayloads))
	}
	rcDefault := capturedPayloads[0]["recording_config"].(map[string]any)
	if v, ok := rcDefault["video_mixed_mp4"]; !ok || v != nil {
		t.Fatalf("expected default video_mixed_mp4=null, got %#v (present=%v)", v, ok)
	}
	if _, exists := rcDefault["video_mixed_layout"]; exists {
		t.Fatalf("expected default video_mixed_layout omitted, got %#v", rcDefault["video_mixed_layout"])
	}

	rcVideo := capturedPayloads[1]["recording_config"].(map[string]any)
	vm, ok := rcVideo["video_mixed_mp4"].(map[string]any)
	if !ok || vm == nil {
		t.Fatalf("expected CaptureVideo video_mixed_mp4={}, got %#v", rcVideo["video_mixed_mp4"])
	}
	if rcVideo["video_mixed_layout"] != "speaker_view" {
		t.Fatalf("expected video_mixed_layout=speaker_view, got %#v", rcVideo["video_mixed_layout"])
	}
	if rcVideo["video_mixed_participant_video_when_screenshare"] != "beside" {
		t.Fatalf("expected video_mixed_participant_video_when_screenshare=beside, got %#v", rcVideo["video_mixed_participant_video_when_screenshare"])
	}

	// 3. video_mixed.done webhook must hydrate VideoURL via FetchArtifacts.
	var gotEvent WebhookEvent
	handler := cli.WebhookHandler(func(ctx context.Context, ev WebhookEvent) error {
		gotEvent = ev
		return nil
	})
	payload := []byte(`{"event":"video_mixed.done","data":{"bot":{"id":"bot-vid-1"}}}`)
	msgID := "msg-video-1"
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	sig := ComputeWebhookSignature(msgID, ts, payload, []byte("test-secret-video"))
	req := httptest.NewRequest(http.MethodPost, "/webhooks/recall", bytes.NewReader(payload))
	req.Header.Set("webhook-id", msgID)
	req.Header.Set("webhook-timestamp", ts)
	req.Header.Set("webhook-signature", "v1,"+sig)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotEvent.VideoURL != "https://cdn.example.test/video/bot-vid-1.mp4" {
		t.Fatalf("expected hydrated VideoURL, got %q", gotEvent.VideoURL)
	}
}
