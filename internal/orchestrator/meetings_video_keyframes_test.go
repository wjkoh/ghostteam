package orchestrator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/recall"
)

type fakeVideoCloudRun struct {
	dispatches []cloudrun.JobRequest
	resultJSON []byte
	failErr    error
	bucket     string
}

func (f *fakeVideoCloudRun) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatches = append(f.dispatches, req)
	if f.failErr != nil {
		return cloudrun.Execution{}, f.failErr
	}
	return cloudrun.Execution{
		TaskID:       req.TaskID,
		Kind:         req.Kind,
		ResultGCSURI: "gs://" + f.bucket + "/results/" + req.TaskID + ".json",
	}, nil
}

func (f *fakeVideoCloudRun) ResultBucket() string { return f.bucket }

func (f *fakeVideoCloudRun) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	if f.failErr != nil {
		return nil, f.failErr
	}
	return f.resultJSON, nil
}

type capturingMeetingSynth struct {
	TemplateSynthesizer
	lastReq MeetingSummaryRequest
	calls   int
}

func (c *capturingMeetingSynth) SummarizeMeeting(ctx context.Context, req MeetingSummaryRequest, maxChars int) (string, error) {
	c.lastReq = req
	c.calls++
	return c.TemplateSynthesizer.SummarizeMeeting(ctx, req, maxChars)
}

func TestHandleRecallWebhookVideoKeyframesIdempotentAndGracefulFallback(t *testing.T) {
	orch, _, _, _ := setupOrchestrator(t)
	ctx := context.Background()

	orch.wl.EnableMeetingVideoScreenshots = true
	orch.wl.MaxMeetingVideoKeyframes = 12
	synth := &capturingMeetingSynth{}
	orch.synth = synth

	cr := &fakeVideoCloudRun{
		bucket:     "test-media-bucket",
		resultJSON: []byte(`{"status":"ok","kind":"video_keyframes","frames":[{"gcs_uri":"gs://test-media-bucket/media/keyframes/bot-v1/keyframe_0001.jpg","timestamp_sec":15.2,"label":"00:15"}]}`),
	}
	orch.cloudrun = cr

	ev := recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot-v1",
		Transcript: "Admin: Let's review the architecture slide.",
		VideoURL:   "https://media.example.test/video/bot-v1.mp4",
	}

	// First webhook: dispatches video_keyframes once and passes frames to SummarizeMeeting.
	if err := orch.HandleRecallWebhook(ctx, ev); err != nil {
		t.Fatalf("HandleRecallWebhook first: %v", err)
	}
	if len(cr.dispatches) != 1 || cr.dispatches[0].Kind != "video_keyframes" {
		t.Fatalf("expected 1 video_keyframes dispatch, got %#v", cr.dispatches)
	}
	if synth.calls != 1 || len(synth.lastReq.Keyframes) != 1 {
		t.Fatalf("expected 1 keyframe passed to SummarizeMeeting, got calls=%d keyframes=%#v", synth.calls, synth.lastReq.Keyframes)
	}

	// Duplicate webhook: must NOT re-dispatch video_keyframes (idempotent via persisted keyframes_json).
	if err := orch.HandleRecallWebhook(ctx, ev); err != nil {
		t.Fatalf("HandleRecallWebhook duplicate: %v", err)
	}
	if len(cr.dispatches) != 1 {
		t.Fatalf("expected idempotent 1 dispatch total, got %d", len(cr.dispatches))
	}

	// Graceful fallback: when Cloud Run fails, recap still completes normally without error.
	crFail := &fakeVideoCloudRun{
		bucket:  "test-media-bucket",
		failErr: errors.New("cloud run unavailable"),
	}
	orch.cloudrun = crFail
	ev2 := recall.WebhookEvent{
		Event:      "transcript.done",
		BotID:      "bot-v2",
		Transcript: "Admin: Audio recap still works.",
		VideoURL:   "https://media.example.test/video/bot-v2.mp4",
	}
	if err := orch.HandleRecallWebhook(ctx, ev2); err != nil {
		t.Fatalf("HandleRecallWebhook graceful fallback: %v", err)
	}
	if synth.calls != 2 || len(synth.lastReq.Keyframes) != 0 {
		t.Fatalf("expected fallback SummarizeMeeting with 0 keyframes, got calls=%d keyframes=%#v", synth.calls, synth.lastReq.Keyframes)
	}
}
