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

type fakeVideoKeyframesWorker struct {
	dispatches atomic.Int32
	fail       bool
	bucket     string
}

func (f *fakeVideoKeyframesWorker) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatches.Add(1)
	if f.fail {
		return cloudrun.Execution{}, errors.New("cloudrun unavailable")
	}
	return cloudrun.Execution{
		Name:         "exec-vk-1",
		TaskID:       req.TaskID,
		Kind:         req.Kind,
		ResultGCSURI: "gs://" + f.bucket + "/worker-results/" + req.TaskID + ".json",
	}, nil
}

func (f *fakeVideoKeyframesWorker) ResultBucket() string {
	return f.bucket
}

func (f *fakeVideoKeyframesWorker) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	if f.fail {
		return nil, errors.New("timeout")
	}
	return []byte(`{
		"status": "ok",
		"task_id": "video_keyframes_bot_vk_1",
		"kind": "video_keyframes",
		"frames": [
			{"gcs_uri": "gs://demo-media/media/keyframes/bot_vk_1/frame_001.jpg", "timestamp_sec": 10.5, "label": "00:10"},
			{"gcs_uri": "gs://demo-media/media/keyframes/bot_vk_1/frame_002.jpg", "timestamp_sec": 62.0, "label": "01:02"}
		]
	}`), nil
}

type capturingSummarySynth struct {
	TemplateSynthesizer
	lastReq MeetingSummaryRequest
}

func (c *capturingSummarySynth) SummarizeMeeting(ctx context.Context, req MeetingSummaryRequest, maxChars int) (string, error) {
	c.lastReq = req
	return c.TemplateSynthesizer.SummarizeMeeting(ctx, req, maxChars)
}

func TestVideoKeyframesIdempotentDispatchAndGracefulFallback(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.EnableMeetingVideoScreenshots = true
	wl.MaxMeetingVideoKeyframes = 12

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	worker := &fakeVideoKeyframesWorker{bucket: "demo-media"}
	synth := &capturingSummarySynth{}
	pol := policy.New(wl, st)
	o := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Policy:      pol,
		Telegram:    &fakeTG{pol: pol, store: st},
		Synthesizer: synth,
		CloudRun:    worker,
	})

	ev := recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot_vk_1",
		Transcript: "Alice: Walking through the architecture diagram.",
		VideoURL:   "https://cdn.example.test/video_mixed.mp4",
	}

	// First webhook dispatches video_keyframes once and passes keyframes to SummarizeMeeting.
	if err := o.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook #1: %v", err)
	}
	if worker.dispatches.Load() != 1 {
		t.Fatalf("expected 1 video_keyframes dispatch, got %d", worker.dispatches.Load())
	}
	if len(synth.lastReq.VideoKeyframes) != 2 {
		t.Fatalf("expected 2 keyframes passed to SummarizeMeeting, got %d", len(synth.lastReq.VideoKeyframes))
	}

	// Duplicate webhook must NOT re-run video_keyframes (idempotent via persisted keyframes_json).
	if err := o.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook #2: %v", err)
	}
	if worker.dispatches.Load() != 1 {
		t.Fatalf("expected idempotent 1 dispatch across duplicate webhook, got %d", worker.dispatches.Load())
	}

	// Graceful fallback: when Cloud Run fails, meeting recap still completes normally.
	failWorker := &fakeVideoKeyframesWorker{bucket: "demo-media", fail: true}
	o.cloudrun = failWorker
	ev2 := recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot_vk_fallback",
		Transcript: "Bob: Audio-only fallback still works.",
		VideoURL:   "https://cdn.example.test/video_mixed_2.mp4",
	}
	if err := o.HandleRecallWebhook(context.Background(), ev2); err != nil {
		t.Fatalf("HandleRecallWebhook fallback should not fail: %v", err)
	}
	art, err := st.GetMeetingArtifact(context.Background(), "bot_vk_fallback")
	if err != nil {
		t.Fatalf("GetMeetingArtifact fallback: %v", err)
	}
	if art.Transcript == "" || len(art.VideoKeyframes) != 0 {
		t.Fatalf("expected audio-only artifact persisted cleanly on fallback, got %+v", art)
	}
}
