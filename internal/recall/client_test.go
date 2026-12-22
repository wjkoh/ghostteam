package recall

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRecallCreateBotScheduledAndWebhookVerification(t *testing.T) {
	t.Parallel()

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/bot":
			if r.Header.Get("Authorization") != "Token rec_test_key" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if body["join_at"] == "" {
				http.Error(w, "missing join_at", http.StatusBadRequest)
				return
			}
			rc, _ := body["recording_config"].(map[string]any)
			if v, exists := rc["video_mixed_mp4"]; !exists || v != nil {
				http.Error(w, "expected video_mixed_mp4=null for audio+chat+transcript capture", http.StatusBadRequest)
				return
			}
			if _, ok := rc["audio_mixed_mp3"].(map[string]any); !ok {
				http.Error(w, "missing audio_mixed_mp3", http.StatusBadRequest)
				return
			}
			if _, ok := rc["participant_events"].(map[string]any); !ok {
				http.Error(w, "missing participant_events", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"bot_abc123","bot_name":"Acme Notetaker","join_at":"2026-12-18T18:00:00Z","metadata":{"meeting_uid":"mtg-1"}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/bot/bot_abc123":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/bot/bot_abc123":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"bot_abc123",
				"metadata":{"meeting_uid":"mtg-1"},
				"recordings":[{
					"id":"rec_001",
					"media_shortcuts":{
						"transcript":{"data":{"download_url":"` + srvURL + `/download/transcript.json"}},
						"participant_events":{"data":{
							"participant_events_download_url":"` + srvURL + `/download/events.json",
							"participants_download_url":"` + srvURL + `/download/participants.json"
						}}
					}
				}]
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/audio_mixed":
			if r.URL.Query().Get("recording_id") != "rec_001" {
				http.Error(w, "bad recording_id", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[{"id":"aud_1","data":{"download_url":"` + srvURL + `/download/audio.mp3"}}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/download/transcript.json":
			if r.Header.Get("Authorization") != "" {
				http.Error(w, "presigned download must not include Authorization header", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"participant":{"name":"Alice Smith"},"words":[{"text":"Direct"},{"text":"wires"},{"text":"work."}]},
				{"participant":{"name":"Bob Jones"},"words":[{"text":"Confirmed."}]}
			]`))
		case r.Method == http.MethodGet && r.URL.Path == "/download/participants.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":1,"name":"Alice Smith"},{"id":2,"name":"Bob Jones"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/download/events.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"id":"e1","action":"join","participant":{"name":"Alice Smith"},"timestamp":{"absolute":"2026-12-18T18:00:01Z"}},
				{"id":"e2","action":"chat_message","participant":{"name":"Bob Jones"},"timestamp":{"absolute":"2026-12-18T18:05:00Z"},"data":{"text":"See https://book.example.com/rails","to":"everyone"}}
			]`))
		case r.Method == http.MethodGet && r.URL.Path == "/download/audio.mp3":
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("ID3-fake-mp3-bytes"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	rawSecret := []byte("super-secret-signing-key-32bytes")
	whsec := "whsec_" + base64.StdEncoding.EncodeToString(rawSecret)
	fixedNow := time.Date(2026, 12, 16, 23, 30, 0, 0, time.UTC)

	cli := NewClient(Config{
		APIKey:        "rec_test_key",
		Region:        "us-west-2",
		WebhookSecret: whsec,
		BotName:       "Acme Notetaker",
		BaseURL:       srv.URL,
	})
	cli.SetHTTPClient(srv.Client())
	cli.SetClock(func() time.Time { return fixedNow })

	// 1. Reject unsupported meeting URLs fail-closed.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL: "http://169.254.169.254/latest/meta-data",
	}); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL, got %v", err)
	}

	// 2. Schedule a Google Meet bot with join_at and metadata.
	joinAt := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	bot, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL: "https://meet.google.com/abc-defg-hij",
		JoinAt:     &joinAt,
		Metadata:   map[string]string{"meeting_uid": "mtg-1"},
	})
	if err != nil || bot.ID != "bot_abc123" {
		t.Fatalf("CreateBot failed: bot=%+v err=%v", bot, err)
	}

	// 3. Verified webhook-* headers hydrate transcript and block replay.
	var received WebhookEvent
	handler := cli.WebhookHandler(func(_ context.Context, ev WebhookEvent) error {
		received = ev
		return nil
	})
	payload := []byte(`{"event":"transcript.done","data":{"bot":{"id":"bot_abc123","metadata":{"meeting_uid":"mtg-1"}}}}`)
	tsStr := strconv.FormatInt(fixedNow.Unix(), 10)
	sig := "v1," + ComputeWebhookSignature("msg_1", tsStr, payload, rawSecret)

	// Bad signature returns 401.
	badReq := httptest.NewRequest(http.MethodPost, "/webhooks/recall", bytes.NewReader(payload))
	badReq.Header.Set("webhook-id", "msg_bad")
	badReq.Header.Set("webhook-timestamp", tsStr)
	badReq.Header.Set("webhook-signature", "v1,invalid")
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad signature, got %d", badRec.Code)
	}

	// Valid signature returns 202 and downloads formatted speaker transcript.
	okReq := httptest.NewRequest(http.MethodPost, "/webhooks/recall", bytes.NewReader(payload))
	okReq.Header.Set("webhook-id", "msg_1")
	okReq.Header.Set("webhook-timestamp", tsStr)
	okReq.Header.Set("webhook-signature", sig)
	okRec := httptest.NewRecorder()
	handler.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for valid webhook, got %d", okRec.Code)
	}
	if !strings.Contains(received.Transcript, "Alice Smith: Direct wires work.") || !strings.Contains(received.Transcript, "Bob Jones: Confirmed.") {
		t.Fatalf("unexpected hydrated transcript: %q", received.Transcript)
	}
	if received.AudioURL != srv.URL+"/download/audio.mp3" {
		t.Fatalf("expected fallback audio_mixed URL, got %q", received.AudioURL)
	}
	if len(received.ChatMessages) != 1 || received.ChatMessages[0].Sender != "Bob Jones" || !strings.Contains(received.ChatMessages[0].Text, "book.example.com") {
		t.Fatalf("unexpected hydrated chat messages: %+v", received.ChatMessages)
	}
	if len(received.Participants) != 2 {
		t.Fatalf("expected 2 hydrated participants, got %+v", received.Participants)
	}
	mp3Bytes, err := cli.DownloadMedia(context.Background(), received.AudioURL, 1<<20)
	if err != nil || string(mp3Bytes) != "ID3-fake-mp3-bytes" {
		t.Fatalf("DownloadMedia failed: %q err=%v", string(mp3Bytes), err)
	}
	if err := cli.DeleteBot(context.Background(), "bot_abc123"); err != nil {
		t.Fatalf("DeleteBot failed: %v", err)
	}

	// Replay with same webhook-id returns 401.
	repReq := httptest.NewRequest(http.MethodPost, "/webhooks/recall", bytes.NewReader(payload))
	repReq.Header.Set("webhook-id", "msg_1")
	repReq.Header.Set("webhook-timestamp", tsStr)
	repReq.Header.Set("webhook-signature", sig)
	repRec := httptest.NewRecorder()
	handler.ServeHTTP(repRec, repReq)
	if repRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on webhook replay, got %d", repRec.Code)
	}
}

func TestCreateBotCaptureVideoDefaultAndOptIn(t *testing.T) {
	t.Parallel()
	var gotBodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotBodies = append(gotBodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"bot_vid_1"}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})
	cli.SetHTTPClient(srv.Client())

	// Default: CaptureVideo=false -> video_mixed_mp4=null, no video_mixed_layout.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL: "https://meet.google.com/abc-defg-hij",
	}); err != nil {
		t.Fatalf("CreateBot default: %v", err)
	}
	rc0 := gotBodies[0]["recording_config"].(map[string]any)
	if v, ok := rc0["video_mixed_mp4"]; !ok || v != nil {
		t.Fatalf("expected video_mixed_mp4=null by default, got %#v", v)
	}
	if _, ok := rc0["video_mixed_layout"]; ok {
		t.Fatalf("expected no video_mixed_layout when CaptureVideo=false, got %#v", rc0["video_mixed_layout"])
	}

	// Opt-in: CaptureVideo=true -> video_mixed_mp4={}, speaker_view, beside.
	if _, err := cli.CreateBot(context.Background(), BotRequest{
		MeetingURL:   "https://meet.google.com/abc-defg-hij",
		CaptureVideo: true,
	}); err != nil {
		t.Fatalf("CreateBot opt-in: %v", err)
	}
	rc1 := gotBodies[1]["recording_config"].(map[string]any)
	if m, ok := rc1["video_mixed_mp4"].(map[string]any); !ok || len(m) != 0 {
		t.Fatalf("expected video_mixed_mp4={} when CaptureVideo=true, got %#v", rc1["video_mixed_mp4"])
	}
	if rc1["video_mixed_layout"] != "speaker_view" {
		t.Fatalf("expected video_mixed_layout=speaker_view, got %#v", rc1["video_mixed_layout"])
	}
	if rc1["video_mixed_participant_video_when_screenshare"] != "beside" {
		t.Fatalf("expected video_mixed_participant_video_when_screenshare=beside, got %#v", rc1["video_mixed_participant_video_when_screenshare"])
	}
}

func TestWebhookVideoMixedDoneHydratesVideoURL(t *testing.T) {
	t.Parallel()
	secretRaw := []byte("whsec-video-test-secret-0123456789")
	secret := "whsec_" + base64.StdEncoding.EncodeToString(secretRaw)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/bot/bot_vid_99" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"bot_vid_99",
				"recordings":[{
					"id":"rec_v1",
					"media_shortcuts":{
						"video_mixed":{"data":{"download_url":"` + srv.URL + `/download/video.mp4"}}
					}
				}]
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", WebhookSecret: secret, BaseURL: srv.URL})
	cli.SetHTTPClient(srv.Client())

	var got WebhookEvent
	handler := cli.WebhookHandler(func(_ context.Context, ev WebhookEvent) error {
		got = ev
		return nil
	})

	payload := []byte(`{"event":"video_mixed.done","data":{"bot":{"id":"bot_vid_99"}}}`)
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	mac := hmac.New(sha256.New, secretRaw)
	mac.Write([]byte("msg_vid_1." + ts + "." + string(payload)))
	sig := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, "/webhooks/recall", bytes.NewReader(payload))
	req.Header.Set("webhook-id", "msg_vid_1")
	req.Header.Set("webhook-timestamp", ts)
	req.Header.Set("webhook-signature", sig)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d body=%s", rec.Code, rec.Body.String())
	}
	if got.Event != "video_mixed.done" || got.VideoURL != srv.URL+"/download/video.mp4" {
		t.Fatalf("expected hydrated VideoURL on video_mixed.done, got %+v", got)
	}
}
