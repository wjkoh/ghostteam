package recall

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCreateBotCaptureVideoOptIn(t *testing.T) {
	var capturedBodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		capturedBodies = append(capturedBodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"bot-vid-1","meeting_url":"https://meet.google.com/abc-defg-hij"}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})

	// Default (CaptureVideo=false): video_mixed_mp4 must be null and layout fields omitted.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL: "https://meet.google.com/abc-defg-hij",
	}); err != nil {
		t.Fatalf("CreateBot default: %v", err)
	}
	rcDefault := capturedBodies[0]["recording_config"].(map[string]any)
	if v, ok := rcDefault["video_mixed_mp4"]; !ok || v != nil {
		t.Fatalf("expected video_mixed_mp4=null by default, got ok=%v val=%#v", ok, v)
	}
	if _, exists := rcDefault["video_mixed_layout"]; exists {
		t.Fatalf("expected no video_mixed_layout when CaptureVideo=false")
	}

	// Opt-in (CaptureVideo=true): video_mixed_mp4={}, speaker_view, beside.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL:   "https://meet.google.com/abc-defg-hij",
		CaptureVideo: true,
	}); err != nil {
		t.Fatalf("CreateBot CaptureVideo=true: %v", err)
	}
	rcVideo := capturedBodies[1]["recording_config"].(map[string]any)
	if m, ok := rcVideo["video_mixed_mp4"].(map[string]any); !ok || m == nil {
		t.Fatalf("expected video_mixed_mp4={} when CaptureVideo=true, got %#v", rcVideo["video_mixed_mp4"])
	}
	if got := rcVideo["video_mixed_layout"]; got != "speaker_view" {
		t.Fatalf("expected video_mixed_layout=speaker_view, got %#v", got)
	}
	if got := rcVideo["video_mixed_participant_video_when_screenshare"]; got != "beside" {
		t.Fatalf("expected video_mixed_participant_video_when_screenshare=beside, got %#v", got)
	}
}

func TestIsArtifactReadyEventIncludesVideoMixedDone(t *testing.T) {
	if !isArtifactReadyEvent("video_mixed.done") {
		t.Fatalf("expected video_mixed.done to be treated as artifact-ready event")
	}
}
