package recall

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCreateBotCaptureVideoOptInAndVideoMixedDoneHydration(t *testing.T) {
	var capturedBodies []map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/bot", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode create bot body: %v", err)
		}
		capturedBodies = append(capturedBodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"bot-vid-1"}`))
	})
	mux.HandleFunc("/api/v1/bot/bot-vid-1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"bot-vid-1",
			"recordings":[{
				"media_shortcuts":{
					"video_mixed":{"data":{"download_url":"https://media.example.test/video-mixed.mp4"}},
					"audio_mixed":{"data":{"download_url":"https://media.example.test/audio-mixed.mp3"}}
				}
			}]
		}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cli := NewClient(Config{
		APIKey:        "test-key",
		WebhookSecret: "whsec_dGVzdA==",
		BaseURL:       srv.URL,
	})

	// 1. Default CaptureVideo=false must keep video_mixed_mp4=null and omit layout keys.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL: "https://meet.google.com/abc-defg-hij",
	}); err != nil {
		t.Fatalf("CreateBot default: %v", err)
	}
	// 2. Opt-in CaptureVideo=true must set video_mixed_mp4={}, speaker_view, and beside.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL:   "https://meet.google.com/abc-defg-hij",
		CaptureVideo: true,
	}); err != nil {
		t.Fatalf("CreateBot CaptureVideo=true: %v", err)
	}
	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 CreateBot calls, got %d", len(capturedBodies))
	}

	rcDefault := capturedBodies[0]["recording_config"].(map[string]any)
	if v, exists := rcDefault["video_mixed_mp4"]; !exists || v != nil {
		t.Fatalf("expected default video_mixed_mp4=null, got exists=%v val=%#v", exists, v)
	}
	if _, exists := rcDefault["video_mixed_layout"]; exists {
		t.Fatalf("did not expect video_mixed_layout when CaptureVideo=false")
	}

	rcVideo := capturedBodies[1]["recording_config"].(map[string]any)
	if _, ok := rcVideo["video_mixed_mp4"].(map[string]any); !ok {
		t.Fatalf("expected video_mixed_mp4={} when CaptureVideo=true, got %#v", rcVideo["video_mixed_mp4"])
	}
	if got := rcVideo["video_mixed_layout"]; got != "speaker_view" {
		t.Fatalf("expected video_mixed_layout=speaker_view, got %#v", got)
	}
	if got := rcVideo["video_mixed_participant_video_when_screenshare"]; got != "beside" {
		t.Fatalf("expected video_mixed_participant_video_when_screenshare=beside, got %#v", got)
	}

	// 3. video_mixed.done must be treated as artifact-ready and hydrate VideoURL.
	if !isArtifactReadyEvent("video_mixed.done") {
		t.Fatalf("expected video_mixed.done to be artifact-ready")
	}
	ev, err := cli.FetchArtifacts(context.Background(), "bot-vid-1")
	if err != nil {
		t.Fatalf("FetchArtifacts: %v", err)
	}
	if !strings.HasSuffix(ev.VideoURL, "/video-mixed.mp4") {
		t.Fatalf("expected hydrated VideoURL, got %q", ev.VideoURL)
	}
}
