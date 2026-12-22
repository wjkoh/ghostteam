package orchestrator

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeVideoKeyframesCloudRun struct {
	bucket      string
	dispatches  []cloudrun.JobRequest
	resultJSON  []byte
	dispatchErr error
	waitErr     error
}

func (f *fakeVideoKeyframesCloudRun) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatches = append(f.dispatches, req)
	if f.dispatchErr != nil {
		return cloudrun.Execution{}, f.dispatchErr
	}
	return cloudrun.Execution{
		Name:         "projects/p/locations/us-west1/jobs/j/executions/e1",
		TaskID:       req.TaskID,
		ResultGCSURI: req.ResultGCSURI,
	}, nil
}

func (f *fakeVideoKeyframesCloudRun) ResultBucket() string { return f.bucket }

func (f *fakeVideoKeyframesCloudRun) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	if f.waitErr != nil {
		return nil, f.waitErr
	}
	return f.resultJSON, nil
}

type captureKeyframesSynth struct {
	TemplateSynthesizer
	lastReq MeetingSummaryRequest
	calls   int
}

func (s *captureKeyframesSynth) SummarizeMeeting(ctx context.Context, req MeetingSummaryRequest, maxChars int) (string, error) {
	s.calls++
	s.lastReq = req
	return s.TemplateSynthesizer.SummarizeMeeting(ctx, req, maxChars)
}

func TestHandleRecallWebhookVideoKeyframesIdempotentAndFallback(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "vkf.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	wl := &config.Whitelist{
		TeamID:                        "team-test",
		BotHandle:                     "@ghostteam_test_bot",
		EmailAddress:                  "bot@example.com",
		GhostbookURL:                  "https://book.example.com",
		AllowedEmailDomains:           []string{"example.com"},
		EnableMeetingVideoScreenshots: true,
		MaxMeetingVideoKeyframes:      12,
		Users: []config.User{
			{TelegramID: 1001, DisplayName: "Admin", Emails: []string{"admin@example.com"}, Tier: config.TierPilotAdmin},
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("wl.Validate: %v", err)
	}
	pol := policy.New(wl, st)

	// 1) Happy path + idempotency on duplicate webhook.
	cr := &fakeVideoKeyframesCloudRun{
		bucket: "test-media-bucket",
		resultJSON: []byte(`{
			"status": "ok",
			"task_id": "vkf_bot_1",
			"kind": "video_keyframes",
			"frames": [
				{"gcs_uri": "gs://test-media-bucket/media/keyframes/bot_1/frame_001.jpg", "timestamp_sec": 15.0, "label": "00:15"},
				{"gcs_uri": "gs://test-media-bucket/media/keyframes/bot_1/frame_002.jpg", "timestamp_sec": 90.5, "label": "01:30"}
			]
		}`),
	}
	synth := &captureKeyframesSynth{}
	tg := &fakeTG{pol: pol}
	orch := New(Dependencies{
		Store:       st,
		Whitelist:   wl,
		Telegram:    tg,
		Synthesizer: synth,
		CloudRun:    cr,
	})

	ev := recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot_1",
		Transcript: "Alice: Let's review the product roadmap slide.",
		VideoURL:   "https://cdn.example.com/recordings/bot_1.mp4",
	}
	if err := orch.HandleRecallWebhook(ctx, ev); err != nil {
		t.Fatalf("HandleRecallWebhook #1: %v", err)
	}
	// Duplicate webhook must NOT re-dispatch video_keyframes.
	if err := orch.HandleRecallWebhook(ctx, ev); err != nil {
		t.Fatalf("HandleRecallWebhook #2: %v", err)
	}

	if len(cr.dispatches) != 1 {
		t.Fatalf("expected exactly 1 video_keyframes dispatch, got %d", len(cr.dispatches))
	}
	if cr.dispatches[0].Kind != "video_keyframes" {
		t.Fatalf("dispatch kind = %q, want video_keyframes", cr.dispatches[0].Kind)
	}
	if len(synth.lastReq.Keyframes) != 2 {
		t.Fatalf("expected 2 keyframes passed to SummarizeMeeting, got %d", len(synth.lastReq.Keyframes))
	}
	art, err := st.GetMeetingArtifact(ctx, "bot_1")
	if err != nil {
		t.Fatalf("GetMeetingArtifact: %v", err)
	}
	if len(art.Keyframes) != 2 {
		t.Fatalf("expected 2 persisted keyframes, got %d", len(art.Keyframes))
	}

	// 2) Graceful fallback when Cloud Run fails: recap still completes normally.
	crFail := &fakeVideoKeyframesCloudRun{
		bucket:      "test-media-bucket",
		dispatchErr: errors.New("cloud run unavailable"),
	}
	synthFail := &captureKeyframesSynth{}
	orchFail := New(Dependencies{
		Store:       st,
		Whitelist:   wl,
		Telegram:    tg,
		Synthesizer: synthFail,
		CloudRun:    crFail,
	})
	ev2 := recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot_2_fallback",
		Transcript: "Bob: Audio transcript still works when video fails.",
		VideoURL:   "https://cdn.example.com/recordings/bot_2.mp4",
	}
	if err := orchFail.HandleRecallWebhook(ctx, ev2); err != nil {
		t.Fatalf("HandleRecallWebhook fallback should not error: %v", err)
	}
	if synthFail.calls != 1 {
		t.Fatalf("expected SummarizeMeeting to still run on video_keyframes failure, calls=%d", synthFail.calls)
	}
	if len(synthFail.lastReq.Keyframes) != 0 {
		t.Fatalf("expected 0 keyframes on fallback, got %d", len(synthFail.lastReq.Keyframes))
	}

	// 3) Rejects keyframes whose GCSURI is outside the bot's outputPrefix, and emits visual addendum on out-of-order video_mixed.done.
	crPrefix := &fakeVideoKeyframesCloudRun{
		bucket: "test-media-bucket",
		resultJSON: []byte(`{
			"status":"ok",
			"frames":[
				{"gcs_uri":"gs://test-media-bucket/media/keyframes/bot_3_ooo/kf_001.jpg","timestamp_sec":10.0,"label":"00:10"},
				{"gcs_uri":"gs://evil-bucket/media/keyframes/bot_3_ooo/kf_002.jpg","timestamp_sec":20.0,"label":"00:20"},
				{"gcs_uri":"gs://test-media-bucket/media/keyframes/other_bot/kf_003.jpg","timestamp_sec":30.0,"label":"00:30"}
			]
		}`),
	}
	synthOOO := &captureKeyframesSynth{}
	orchOOO := New(Dependencies{
		Store:       st,
		Whitelist:   wl,
		Telegram:    tg,
		Synthesizer: synthOOO,
		CloudRun:    crPrefix,
	})
	// First: transcript.done arrives and triggers initial recap (setting NotifiedAt).
	if err := orchOOO.HandleRecallWebhook(ctx, recall.WebhookEvent{
		Event:      "transcript.done",
		BotID:      "bot_3_ooo",
		Transcript: "Alice: Transcript arrived before video.",
	}); err != nil {
		t.Fatalf("HandleRecallWebhook transcript.done: %v", err)
	}
	if synthOOO.calls != 1 {
		t.Fatalf("expected 1 SummarizeMeeting call on transcript.done, got %d", synthOOO.calls)
	}
	// Second: video_mixed.done arrives later; extracts only the 1 pinned keyframe and sends addendum.
	if err := orchOOO.HandleRecallWebhook(ctx, recall.WebhookEvent{
		Event:    "video_mixed.done",
		BotID:    "bot_3_ooo",
		VideoURL: "https://cdn.example.com/recordings/bot_3.mp4",
	}); err != nil {
		t.Fatalf("HandleRecallWebhook video_mixed.done: %v", err)
	}
	art3, err := st.GetMeetingArtifact(ctx, "bot_3_ooo")
	if err != nil {
		t.Fatalf("GetMeetingArtifact bot_3_ooo: %v", err)
	}
	if len(art3.Keyframes) != 1 {
		t.Fatalf("expected exactly 1 pinned keyframe (filtering out other bucket/bot URIs), got %d: %+v", len(art3.Keyframes), art3.Keyframes)
	}
	if art3.Keyframes[0].GCSURI != "gs://test-media-bucket/media/keyframes/bot_3_ooo/kf_001.jpg" {
		t.Fatalf("unexpected keyframe URI: %q", art3.Keyframes[0].GCSURI)
	}
}
