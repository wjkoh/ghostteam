package recall

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRecallCreateBotCaptureVideoOptInAndWebhook(t *testing.T) {
	var capturedBodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		capturedBodies = append(capturedBodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"bot_vid_1","meeting_url":"https://meet.google.com/abc-defg-hij"}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
	})

	// Default (CaptureVideo=false) must preserve "video_mixed_mp4": null.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL: "https://meet.google.com/abc-defg-hij",
	}); err != nil {
		t.Fatalf("CreateBot default: %v", err)
	}

	// Opt-in (CaptureVideo=true) must enable video_mixed_mp4 with speaker_view and beside layout.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL:   "https://meet.google.com/abc-defg-hij",
		CaptureVideo: true,
	}); err != nil {
		t.Fatalf("CreateBot capture video: %v", err)
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(capturedBodies))
	}

	rcDefault, ok := capturedBodies[0]["recording_config"].(map[string]any)
	if !ok {
		t.Fatalf("missing recording_config in default request")
	}
	if v, exists := rcDefault["video_mixed_mp4"]; !exists || v != nil {
		t.Fatalf("expected video_mixed_mp4=null by default, got exists=%v val=%#v", exists, v)
	}
	if _, exists := rcDefault["video_mixed_layout"]; exists {
		t.Fatalf("expected no video_mixed_layout when CaptureVideo=false")
	}

	rcVideo, ok := capturedBodies[1]["recording_config"].(map[string]any)
	if !ok {
		t.Fatalf("missing recording_config in video request")
	}
	if _, ok := rcVideo["video_mixed_mp4"].(map[string]any); !ok {
		t.Fatalf("expected video_mixed_mp4={} when CaptureVideo=true, got %#v", rcVideo["video_mixed_mp4"])
	}
	if rcVideo["video_mixed_layout"] != "speaker_view" {
		t.Fatalf("expected video_mixed_layout=speaker_view, got %#v", rcVideo["video_mixed_layout"])
	}
	if rcVideo["video_mixed_participant_video_when_screenshare"] != "beside" {
		t.Fatalf("expected video_mixed_participant_video_when_screenshare=beside, got %#v", rcVideo["video_mixed_participant_video_when_screenshare"])
	}

	// Verify video_mixed.done webhook hydrates VideoURL cleanly.
	payload := []byte(`{
		"event": "video_mixed.done",
		"data": {
			"bot": {"id": "bot_vid_1"},
			"recording": {
				"id": "rec_1",
				"media_shortcuts": {
					"video_mixed": {
						"data": {"download_url": "https://media.recall.ai/video/bot_vid_1.mp4"}
					}
				}
			}
		}
	}`)
	ev, err := parseWebhookEvent(payload)
	if err != nil {
		t.Fatalf("parseWebhookEvent: %v", err)
	}
	if ev.Event != "video_mixed.done" || ev.BotID != "bot_vid_1" {
		t.Fatalf("unexpected event/bot: %+v", ev)
	}
	if ev.VideoURL != "https://media.recall.ai/video/bot_vid_1.mp4" {
		t.Fatalf("expected VideoURL hydrated, got %q", ev.VideoURL)
	}
}
