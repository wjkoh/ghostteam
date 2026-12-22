package orchestrator

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeKeyframeCloudRun struct {
	bucket   string
	dispatch atomic.Int32
	failErr  error
	manifest []byte
}

func (f *fakeKeyframeCloudRun) DispatchJob(ctx context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatch.Add(1)
	if f.failErr != nil {
		return cloudrun.Execution{}, f.failErr
	}
	if req.Kind != "video_keyframes" {
		return cloudrun.Execution{}, errors.New("unexpected kind: " + req.Kind)
	}
	return cloudrun.Execution{
		TaskID:       req.TaskID,
		Kind:         req.Kind,
		Name:         "exec-kf-1",
		ResultGCSURI: "gs://" + f.bucket + "/cloudrun-results/" + req.TaskID + ".json",
	}, nil
}

func (f *fakeKeyframeCloudRun) ResultBucket() string { return f.bucket }

func (f *fakeKeyframeCloudRun) WaitForResult(ctx context.Context, gsURI string, pollInterval, timeout time.Duration) ([]byte, error) {
	if f.failErr != nil {
		return nil, f.failErr
	}
	return f.manifest, nil
}

type captureKeyframeSynth struct {
	TemplateSynthesizer
	lastSummaryReq MeetingSummaryRequest
}

func (c *captureKeyframeSynth) SummarizeMeeting(ctx context.Context, req MeetingSummaryRequest, maxChars int) (string, error) {
	c.lastSummaryReq = req
	return "<b>Meeting Recap</b>\nScreen share reviewed.", nil
}

func TestHandleRecallWebhookVideoKeyframesIdempotentAndFallback(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wl := &config.Whitelist{
		TeamID:                        "demo",
		BotHandle:                     "ghostteam_bot",
		EmailAddress:                  "bot@example.test",
		GhostbookURL:                  "https://docs.example.test",
		AllowedEmailDomains:           []string{"example.test"},
		EnableMeetingVideoScreenshots: true,
		MaxMeetingVideoKeyframes:      12,
		Users: []config.User{
			{TelegramID: 1, DisplayName: "Admin", Emails: []string{"admin@example.test"}, Tier: config.TierPilotAdmin},
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("wl.Validate: %v", err)
	}

	cr := &fakeKeyframeCloudRun{
		bucket:   "demo-bucket",
		manifest: []byte(`{"status":"ok","task_id":"keyframes_bot-kf-1","kind":"video_keyframes","frames":[{"gcs_uri":"gs://demo-bucket/media/keyframes/bot-kf-1/frame_001.jpg","timestamp_sec":42.5,"label":"scene_change"}]}`),
	}
	synth := &captureKeyframeSynth{}
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}

	o := New(Dependencies{
		Store:       st,
		Whitelist:   wl,
		Telegram:    tg,
		Synthesizer: synth,
		CloudRun:    cr,
	})

	ev := recall.WebhookEvent{
		Event:        "video_mixed.done",
		BotID:        "bot-kf-1",
		Transcript:   "Alice: Look at the Q3 funnel slide.",
		Participants: []string{"Alice", "Bob"},
		VideoURL:     "https://cdn.example.test/video/bot-kf-1.mp4",
	}
	if err := o.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook 1: %v", err)
	}
	if cr.dispatch.Load() != 1 {
		t.Fatalf("expected 1 Cloud Run dispatch, got %d", cr.dispatch.Load())
	}
	if len(synth.lastSummaryReq.Keyframes) != 1 || synth.lastSummaryReq.Keyframes[0].GCSURI != "gs://demo-bucket/media/keyframes/bot-kf-1/frame_001.jpg" {
		t.Fatalf("expected keyframes passed to SummarizeMeeting, got %+v", synth.lastSummaryReq.Keyframes)
	}

	// Duplicate webhook must be idempotent and never re-dispatch Cloud Run.
	if err := o.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook 2: %v", err)
	}
	if cr.dispatch.Load() != 1 {
		t.Fatalf("expected idempotent 1 dispatch after duplicate webhook, got %d", cr.dispatch.Load())
	}

	// Graceful fallback when Cloud Run fails: recap still completes normally.
	crFail := &fakeKeyframeCloudRun{
		bucket:  "demo-bucket",
		failErr: errors.New("cloudrun unavailable"),
	}
	o.cloudrun = crFail
	evFail := recall.WebhookEvent{
		Event:      "recording.done",
		BotID:      "bot-kf-fail",
		Transcript: "Bob: Audio transcript still works.",
		VideoURL:   "https://cdn.example.test/video/bot-kf-fail.mp4",
	}
	if err := o.HandleRecallWebhook(context.Background(), evFail); err != nil {
		t.Fatalf("HandleRecallWebhook graceful fallback failed: %v", err)
	}
	if len(synth.lastSummaryReq.Keyframes) != 0 {
		t.Fatalf("expected 0 keyframes on fallback, got %+v", synth.lastSummaryReq.Keyframes)
	}
}
