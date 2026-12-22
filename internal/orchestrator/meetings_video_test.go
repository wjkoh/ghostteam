package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeVideoCloudRun struct {
	bucket        string
	dispatchCalls int
	lastReq       cloudrun.JobRequest
	dispatchErr   error
	resultJSON    []byte
	waitErr       error
}

func (f *fakeVideoCloudRun) Enabled() bool        { return true }
func (f *fakeVideoCloudRun) ResultBucket() string { return f.bucket }
func (f *fakeVideoCloudRun) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatchCalls++
	f.lastReq = req
	if f.dispatchErr != nil {
		return cloudrun.Execution{}, f.dispatchErr
	}
	return cloudrun.Execution{
		TaskID:       req.TaskID,
		ResultGCSURI: "gs://" + f.bucket + "/worker-results/" + req.TaskID + ".json",
	}, nil
}
func (f *fakeVideoCloudRun) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	if f.waitErr != nil {
		return nil, f.waitErr
	}
	return f.resultJSON, nil
}

type capturingSummarySynth struct {
	TemplateSynthesizer
	lastReq MeetingSummaryRequest
	calls   int
}

func (s *capturingSummarySynth) SummarizeMeeting(ctx context.Context, req MeetingSummaryRequest, maxChars int) (string, error) {
	s.calls++
	s.lastReq = req
	return s.TemplateSynthesizer.SummarizeMeeting(ctx, req, maxChars)
}

func TestHandleRecallWebhookVideoKeyframesIdempotentAndFallback(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "video_kf.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wl := &config.Whitelist{
		TeamID:                        "team_demo",
		BotHandle:                     "@ghostteam_demo_bot",
		EmailAddress:                  "bot@example.com",
		GhostbookURL:                  "https://book.example.com",
		AllowedEmailDomains:           []string{"example.com"},
		EnableMeetingVideoScreenshots: true,
		MaxMeetingVideoKeyframes:      8,
		Users:                         []config.User{{TelegramID: 1001, DisplayName: "Admin", Emails: []string{"admin@example.com"}, Tier: config.TierPilotAdmin}},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("wl.Validate: %v", err)
	}

	manifest, _ := json.Marshal(map[string]any{
		"status": "ok",
		"kind":   "video_keyframes",
		"frames": []store.MeetingKeyframe{
			{GCSURI: "gs://demo-bucket/media/keyframes/bot_kf_1/frame_0001.jpg", TimestampSec: 12.5, Label: "00:12"},
			{GCSURI: "gs://demo-bucket/media/keyframes/bot_kf_1/frame_0002.jpg", TimestampSec: 75.0, Label: "01:15"},
		},
	})
	cr := &fakeVideoCloudRun{
		bucket:     "demo-bucket",
		resultJSON: manifest,
	}
	synth := &capturingSummarySynth{}
	tg := &dmTestTelegram{}

	orch := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Telegram:    tg,
		Synthesizer: synth,
		CloudRun:    cr,
		Logger:      slog.Default(),
	})

	ev := recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot_kf_1",
		Transcript: "Alice: Let's review the roadmap slide.",
		VideoURL:   "https://media.example.com/mixed.mp4",
	}
	if err := orch.HandleRecallWebhook(ctx, ev); err != nil {
		t.Fatalf("HandleRecallWebhook #1: %v", err)
	}
	if cr.dispatchCalls != 1 {
		t.Fatalf("expected 1 video_keyframes dispatch, got %d", cr.dispatchCalls)
	}
	if cr.lastReq.Kind != "video_keyframes" {
		t.Fatalf("expected kind=video_keyframes, got %q", cr.lastReq.Kind)
	}
	if len(synth.lastReq.Keyframes) != 2 {
		t.Fatalf("expected 2 keyframes passed to SummarizeMeeting, got %d", len(synth.lastReq.Keyframes))
	}

	// Duplicate webhook must NOT re-dispatch video_keyframes (idempotent via KeyframesExtractedAt).
	if err := orch.HandleRecallWebhook(ctx, ev); err != nil {
		t.Fatalf("HandleRecallWebhook #2: %v", err)
	}
	if cr.dispatchCalls != 1 {
		t.Fatalf("expected idempotent 1 dispatch after duplicate webhook, got %d", cr.dispatchCalls)
	}

	// Verify retention purge clears keyframes_json.
	if err := st.MarkMeetingArtifactRawPurged(ctx, "bot_kf_1", time.Now().UTC(), false); err != nil {
		t.Fatalf("MarkMeetingArtifactRawPurged: %v", err)
	}
	purged, err := st.GetMeetingArtifact(ctx, "bot_kf_1")
	if err != nil {
		t.Fatalf("GetMeetingArtifact: %v", err)
	}
	if len(purged.Keyframes) != 0 {
		t.Fatalf("expected keyframes cleared after raw purge, got %d", len(purged.Keyframes))
	}

	// Graceful fallback: when Cloud Run fails, audio/transcript recap still succeeds.
	crFail := &fakeVideoCloudRun{
		bucket:      "demo-bucket",
		dispatchErr: errors.New("cloudrun unavailable"),
	}
	synthFail := &capturingSummarySynth{}
	orchFail := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Telegram:    tg,
		Synthesizer: synthFail,
		CloudRun:    crFail,
		Logger:      slog.Default(),
	})
	if err := orchFail.HandleRecallWebhook(ctx, recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot_kf_fallback",
		Transcript: "Bob: Fallback test.",
		VideoURL:   "https://media.example.com/mixed2.mp4",
	}); err != nil {
		t.Fatalf("expected graceful fallback when Cloud Run fails, got err=%v", err)
	}
	if synthFail.calls != 1 {
		t.Fatalf("expected SummarizeMeeting to still run on Cloud Run failure, got calls=%d", synthFail.calls)
	}
}
