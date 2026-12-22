package orchestrator

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeVideoCloudRun struct {
	mu          sync.Mutex
	dispatches  []cloudrun.JobRequest
	resultJSON  []byte
	dispatchErr error
}

func (f *fakeVideoCloudRun) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dispatches = append(f.dispatches, req)
	if f.dispatchErr != nil {
		return cloudrun.Execution{}, f.dispatchErr
	}
	return cloudrun.Execution{Name: "exec-1", TaskID: req.TaskID, Kind: req.Kind, ResultGCSURI: req.ResultGCSURI}, nil
}

func (f *fakeVideoCloudRun) ResultBucket() string { return "test-bucket" }

func (f *fakeVideoCloudRun) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	return f.resultJSON, nil
}

type capturingMeetingSynth struct {
	TemplateSynthesizer
	mu       sync.Mutex
	lastReq  MeetingSummaryRequest
	sumCalls int
}

func (c *capturingMeetingSynth) SummarizeMeeting(ctx context.Context, req MeetingSummaryRequest, maxChars int) (string, error) {
	c.mu.Lock()
	c.lastReq = req
	c.sumCalls++
	c.mu.Unlock()
	return c.TemplateSynthesizer.SummarizeMeeting(ctx, req, maxChars)
}

func TestHandleRecallWebhookVideoKeyframesIdempotentAndNoVMDownload(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wl := &config.Whitelist{
		TeamID:                        "demo",
		EnableMeetingVideoScreenshots: true,
		MaxMeetingVideoKeyframes:      12,
		Users: []config.User{
			{TelegramID: 101, Emails: []string{"alice@example.com"}, DisplayName: "Alice", Tier: config.TierPilotAdmin},
		},
	}
	if got := (&config.Whitelist{}).EffectiveMaxMeetingVideoKeyframes(); got != 12 {
		t.Fatalf("expected default max keyframes 12, got %d", got)
	}
	if got := (&config.Whitelist{MaxMeetingVideoKeyframes: 99}).EffectiveMaxMeetingVideoKeyframes(); got != 24 {
		t.Fatalf("expected capped max keyframes 24, got %d", got)
	}

	cr := &fakeVideoCloudRun{
		resultJSON: []byte(`{"status":"ok","task_id":"t1","kind":"video_keyframes","frames":[{"gcs_uri":"gs://test-bucket/media/keyframes/bot_v1/frame_001.jpg","timestamp_sec":12.5,"label":"00:12"}]}`),
	}
	synth := &capturingMeetingSynth{}
	rc := &fakeRecallClient{}
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol}

	o := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Policy:      pol,
		Telegram:    tg,
		Recall:      rc,
		CloudRun:    cr,
		Synthesizer: synth,
	})

	ev := recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot_v1",
		VideoURL:   "https://media.recall.ai/recordings/bot_v1.mp4",
		Transcript: "Alice: Here is the Q3 roadmap slide.",
	}

	if err := o.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("first HandleRecallWebhook: %v", err)
	}
	// Duplicate webhook must NOT re-dispatch video_keyframes.
	if err := o.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("second HandleRecallWebhook: %v", err)
	}

	cr.mu.Lock()
	dispatchCount := len(cr.dispatches)
	cr.mu.Unlock()
	if dispatchCount != 1 {
		t.Fatalf("expected exactly 1 idempotent video_keyframes dispatch, got %d", dispatchCount)
	}
	if cr.dispatches[0].Kind != "video_keyframes" {
		t.Fatalf("expected kind=video_keyframes, got %q", cr.dispatches[0].Kind)
	}

	// Verify keyframes were persisted and passed to SummarizeMeeting.
	art, err := st.GetMeetingArtifact(context.Background(), "bot_v1")
	if err != nil {
		t.Fatalf("GetMeetingArtifact: %v", err)
	}
	if len(art.Keyframes) != 1 || art.Keyframes[0].GCSURI != "gs://test-bucket/media/keyframes/bot_v1/frame_001.jpg" {
		t.Fatalf("unexpected persisted keyframes: %+v", art.Keyframes)
	}
	synth.mu.Lock()
	gotKFs := synth.lastReq.Keyframes
	synth.mu.Unlock()
	if len(gotKFs) != 1 {
		t.Fatalf("expected 1 keyframe passed to SummarizeMeeting, got %d", len(gotKFs))
	}

	// Verify retention purge clears keyframes metadata.
	if err := st.MarkMeetingArtifactRawPurged(context.Background(), "bot_v1", time.Now().UTC(), false); err != nil {
		t.Fatalf("MarkMeetingArtifactRawPurged: %v", err)
	}
	purged, err := st.GetMeetingArtifact(context.Background(), "bot_v1")
	if err != nil {
		t.Fatalf("GetMeetingArtifact after purge: %v", err)
	}
	if len(purged.Keyframes) != 0 {
		t.Fatalf("expected keyframes cleared after retention purge, got %+v", purged.Keyframes)
	}
}

func TestHandleRecallWebhookVideoKeyframesGracefulFallback(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wl := &config.Whitelist{
		TeamID:                        "demo",
		EnableMeetingVideoScreenshots: true,
		Users: []config.User{
			{TelegramID: 101, Emails: []string{"alice@example.com"}, DisplayName: "Alice", Tier: config.TierPilotAdmin},
		},
	}
	cr := &fakeVideoCloudRun{
		dispatchErr: errors.New("cloudrun unavailable"),
	}
	synth := &capturingMeetingSynth{}
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol}

	o := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Policy:      pol,
		Telegram:    tg,
		CloudRun:    cr,
		Synthesizer: synth,
	})

	ev := recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot_v2",
		VideoURL:   "https://media.recall.ai/recordings/bot_v2.mp4",
		Transcript: "Alice: Audio fallback must still succeed.",
	}
	if err := o.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook should succeed gracefully on Cloud Run failure: %v", err)
	}
	if synth.sumCalls == 0 {
		t.Fatalf("expected SummarizeMeeting to still run when video_keyframes fails")
	}
}
