package recall

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCreateBotCaptureVideoOptions(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"bot_vid_1"}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})

	// Default (CaptureVideo=false): video_mixed_mp4 must be null and layout fields omitted.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL: "https://meet.google.com/abc-defg-hij",
	}); err != nil {
		t.Fatalf("CreateBot default: %v", err)
	}

	// Opt-in (CaptureVideo=true): video_mixed_mp4={}, speaker_view, beside.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL:   "https://meet.google.com/abc-defg-hij",
		CaptureVideo: true,
	}); err != nil {
		t.Fatalf("CreateBot CaptureVideo=true: %v", err)
	}

	if len(bodies) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(bodies))
	}

	rc0 := bodies[0]["recording_config"].(map[string]any)
	if v, ok := rc0["video_mixed_mp4"]; !ok || v != nil {
		t.Fatalf("default video_mixed_mp4 = %#v (ok=%v), want nil", v, ok)
	}
	if _, ok := rc0["video_mixed_layout"]; ok {
		t.Fatalf("default recording_config should not set video_mixed_layout")
	}

	rc1 := bodies[1]["recording_config"].(map[string]any)
	if v, ok := rc1["video_mixed_mp4"].(map[string]any); !ok || len(v) != 0 {
		t.Fatalf("opt-in video_mixed_mp4 = %#v, want empty object", rc1["video_mixed_mp4"])
	}
	if rc1["video_mixed_layout"] != "speaker_view" {
		t.Fatalf("video_mixed_layout = %#v, want speaker_view", rc1["video_mixed_layout"])
	}
	if rc1["video_mixed_participant_video_when_screenshare"] != "beside" {
		t.Fatalf("video_mixed_participant_video_when_screenshare = %#v, want beside", rc1["video_mixed_participant_video_when_screenshare"])
	}
}

func TestVideoMixedDoneWebhookHydratesVideoURL(t *testing.T) {
	if !isArtifactReadyEvent("video_mixed.done") {
		t.Fatalf("expected video_mixed.done to be treated as artifact-ready event")
	}

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/bot/bot_vid_2/" || r.URL.Path == "/api/v1/bot/bot_vid_2" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": "bot_vid_2",
				"recordings": [{
					"id": "rec_2",
					"media_shortcuts": {
						"video_mixed": {"data": {"download_url": "` + srvURL + `/media/video.mp4"}}
					}
				}]
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	srvURL = srv.URL

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})
	ev, err := cli.FetchArtifacts(context.Background(), "bot_vid_2")
	if err != nil {
		t.Fatalf("FetchArtifacts: %v", err)
	}
	wantURL := srvURL + "/media/video.mp4"
	if ev.VideoURL != wantURL {
		t.Fatalf("VideoURL = %q, want %q", ev.VideoURL, wantURL)
	}
}
