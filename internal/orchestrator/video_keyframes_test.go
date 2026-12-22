package orchestrator

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeVideoKeyframesCloudRun struct {
	bucket      string
	dispatched  []cloudrun.JobRequest
	resultJSON  []byte
	dispatchErr error
	waitErr     error
}

func (f *fakeVideoKeyframesCloudRun) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatched = append(f.dispatched, req)
	if f.dispatchErr != nil {
		return cloudrun.Execution{}, f.dispatchErr
	}
	return cloudrun.Execution{TaskID: req.TaskID, Name: "exec_" + req.TaskID}, nil
}

func (f *fakeVideoKeyframesCloudRun) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	if f.waitErr != nil {
		return nil, f.waitErr
	}
	return f.resultJSON, nil
}

func (f *fakeVideoKeyframesCloudRun) ResultBucket() string {
	return f.bucket
}

type capturingMeetingSynth struct {
	TemplateSynthesizer
	lastSummaryReq MeetingSummaryRequest
	summaryCalls   int
}

func (c *capturingMeetingSynth) SummarizeMeeting(ctx context.Context, req MeetingSummaryRequest, maxChars int) (string, error) {
	c.lastSummaryReq = req
	c.summaryCalls++
	return c.TemplateSynthesizer.SummarizeMeeting(ctx, req, maxChars)
}

func TestHandleRecallWebhookVideoKeyframesIdempotentAndFallback(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	wl := &config.Whitelist{
		TeamID:                        "acme",
		BotHandle:                     "@acme_bot",
		EmailAddress:                  "bot@example.com",
		AllowedEmailDomains:           []string{"example.com"},
		GhostbookURL:                  "https://book.example.com",
		EnableMeetingVideoScreenshots: true,
		MaxMeetingVideoKeyframes:      12,
		Users: []config.User{
			{TelegramID: 1001, DisplayName: "Alice", Tier: config.TierPilotAdmin},
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("validate whitelist: %v", err)
	}

	cr := &fakeVideoKeyframesCloudRun{
		bucket:     "acme-media",
		resultJSON: []byte(`{"status":"ok","kind":"video_keyframes","frames":[{"gcs_uri":"gs://acme-media/media/keyframes/bot_vkf_1/frame_001.jpg","timestamp_sec":42.5,"label":"keyframe_001_00m42s"}]}`),
	}
	synth := &capturingMeetingSynth{}
	tg := &dmTestTelegram{}
	o := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Telegram:    tg,
		Synthesizer: synth,
		CloudRun:    cr,
	})

	ev := recall.WebhookEvent{
		Event:        "video_mixed.done",
		BotID:        "bot_vkf_1",
		VideoURL:     "https://media.example.com/mixed.mp4",
		Transcript:   "Alice: Here is the architecture diagram.",
		Participants: []string{"Alice"},
	}

	// First webhook dispatches video_keyframes once and passes keyframes to SummarizeMeeting.
	if err := o.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook #1: %v", err)
	}
	if len(cr.dispatched) != 1 || cr.dispatched[0].Kind != "video_keyframes" {
		t.Fatalf("expected 1 video_keyframes dispatch, got %+v", cr.dispatched)
	}
	if len(synth.lastSummaryReq.Keyframes) != 1 || synth.lastSummaryReq.Keyframes[0].GCSURI != "gs://acme-media/media/keyframes/bot_vkf_1/frame_001.jpg" {
		t.Fatalf("expected keyframes passed to SummarizeMeeting, got %+v", synth.lastSummaryReq.Keyframes)
	}

	// Duplicate webhook must be idempotent (zero additional Cloud Run dispatches).
	if err := o.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook #2: %v", err)
	}
	if len(cr.dispatched) != 1 {
		t.Fatalf("expected idempotent 1 dispatch after duplicate webhook, got %d", len(cr.dispatched))
	}

	// Graceful fallback when Cloud Run fails: recap still completes normally.
	crFail := &fakeVideoKeyframesCloudRun{
		bucket:      "acme-media",
		dispatchErr: errors.New("cloudrun unavailable"),
	}
	o.cloudrun = crFail
	ev2 := recall.WebhookEvent{
		Event:        "video_mixed.done",
		BotID:        "bot_vkf_2",
		VideoURL:     "https://media.example.com/mixed2.mp4",
		Transcript:   "Alice: Fallback audio-only check.",
		Participants: []string{"Alice"},
	}
	if err := o.HandleRecallWebhook(context.Background(), ev2); err != nil {
		t.Fatalf("HandleRecallWebhook fallback failed: %v", err)
	}
	if synth.summaryCalls != 2 || len(synth.lastSummaryReq.Keyframes) != 0 {
		t.Fatalf("expected audio-only fallback recap, calls=%d keyframes=%+v", synth.summaryCalls, synth.lastSummaryReq.Keyframes)
	}
}
