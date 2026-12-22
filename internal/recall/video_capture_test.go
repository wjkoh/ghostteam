package recall

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestCreateBotVideoCaptureOptIn(t *testing.T) {
	var capturedBodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		capturedBodies = append(capturedBodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"bot_vid_1","bot_name":"GhostTeam Notetaker"}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIKey:  "rk_test",
		BaseURL: srv.URL,
	})
	cli.SetHTTPClient(srv.Client())

	// Default: CaptureVideo=false -> video_mixed_mp4 must be null and layout fields omitted.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL: "https://meet.google.com/abc-defg-hij",
	}); err != nil {
		t.Fatalf("CreateBot default: %v", err)
	}
	// Opt-in: CaptureVideo=true -> video_mixed_mp4={}, speaker_view, beside.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL:   "https://meet.google.com/abc-defg-hij",
		CaptureVideo: true,
	}); err != nil {
		t.Fatalf("CreateBot capture video: %v", err)
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 CreateBot calls, got %d", len(capturedBodies))
	}

	rcDefault, ok := capturedBodies[0]["recording_config"].(map[string]any)
	if !ok {
		t.Fatalf("missing recording_config in default request: %#v", capturedBodies[0])
	}
	if val, exists := rcDefault["video_mixed_mp4"]; !exists || val != nil {
		t.Fatalf("expected default video_mixed_mp4=null, got exists=%v val=%#v", exists, val)
	}
	if _, exists := rcDefault["video_mixed_layout"]; exists {
		t.Fatalf("expected video_mixed_layout omitted when CaptureVideo=false")
	}

	rcVideo, ok := capturedBodies[1]["recording_config"].(map[string]any)
	if !ok {
		t.Fatalf("missing recording_config in video request: %#v", capturedBodies[1])
	}
	if _, isMap := rcVideo["video_mixed_mp4"].(map[string]any); !isMap {
		t.Fatalf("expected video_mixed_mp4={} when CaptureVideo=true, got %#v", rcVideo["video_mixed_mp4"])
	}
	if rcVideo["video_mixed_layout"] != "speaker_view" {
		t.Fatalf("expected video_mixed_layout=speaker_view, got %#v", rcVideo["video_mixed_layout"])
	}
	if rcVideo["video_mixed_participant_video_when_screenshare"] != "beside" {
		t.Fatalf("expected video_mixed_participant_video_when_screenshare=beside, got %#v", rcVideo["video_mixed_participant_video_when_screenshare"])
	}
}

func TestWebhookVideoMixedDoneHydratesVideoURL(t *testing.T) {
	const rawSecret = "test-secret-bytes-123456"
	whSecret := "whsec_" + base64.StdEncoding.EncodeToString([]byte(rawSecret))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/bot/bot_vid_2" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"bot_vid_2",
				"recordings":[{
					"id":"rec_1",
					"media_shortcuts":{
						"video_mixed":{"data":{"download_url":"https://media.recall.ai/recordings/bot_vid_2.mp4"}}
					}
				}]
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIKey:        "rk_test",
		WebhookSecret: whSecret,
		BaseURL:       srv.URL,
	})
	cli.SetHTTPClient(srv.Client())

	var got WebhookEvent
	handler := cli.WebhookHandler(func(ctx context.Context, ev WebhookEvent) error {
		got = ev
		return nil
	})

	payload := []byte(`{"event":"video_mixed.done","data":{"bot":{"id":"bot_vid_2"}}}`)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(rawSecret))
	mac.Write([]byte("msg_1." + ts + "." + string(payload)))
	sig := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/webhooks/recall", bytes.NewReader(payload))
	req.Header.Set("webhook-id", "msg_1")
	req.Header.Set("webhook-timestamp", ts)
	req.Header.Set("webhook-signature", sig)
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rec.Code, rec.Body.String())
	}
	if got.Event != "video_mixed.done" {
		t.Fatalf("expected event video_mixed.done, got %q", got.Event)
	}
	if got.VideoURL != "https://media.recall.ai/recordings/bot_vid_2.mp4" {
		t.Fatalf("expected hydrated VideoURL, got %q", got.VideoURL)
	}
}
