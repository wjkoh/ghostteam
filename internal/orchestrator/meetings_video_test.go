package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeVideoCloudRun struct {
	bucket        string
	dispatchCount int
	lastReq       cloudrun.JobRequest
	resultJSON    []byte
	err           error
}

func (f *fakeVideoCloudRun) Enabled() bool { return true }
func (f *fakeVideoCloudRun) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatchCount++
	f.lastReq = req
	if f.err != nil {
		return cloudrun.Execution{}, f.err
	}
	return cloudrun.Execution{
		TaskID:       req.TaskID,
		Name:         "exec-1",
		ResultGCSURI: "gs://" + f.bucket + "/results/" + req.TaskID + ".json",
	}, nil
}
func (f *fakeVideoCloudRun) ResultBucket() string { return f.bucket }
func (f *fakeVideoCloudRun) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.resultJSON, nil
}

func TestHandleRecallWebhookVideoKeyframesIdempotentAndFallback(t *testing.T) {
	orch, st, _, _ := setupOrchestrator(t)
	orch.wl.EnableMeetingVideoScreenshots = true
	orch.wl.MaxMeetingVideoKeyframes = 8

	manifest, _ := json.Marshal(map[string]any{
		"status":  "ok",
		"task_id": "keyframes_bot-kf-1",
		"kind":    "video_keyframes",
		"frames": []store.MeetingKeyframe{
			{GCSURI: "gs://team-bucket/media/keyframes/bot-kf-1/frame_0001.jpg", TimestampSec: 12.0, Label: "00:12"},
		},
	})
	cr := &fakeVideoCloudRun{
		bucket:     "team-bucket",
		resultJSON: manifest,
	}
	orch.cloudrun = cr

	ev := recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot-kf-1",
		VideoURL:   "https://cdn.example.com/video_mixed.mp4",
		Transcript: "Alice: Let's review the roadmap slide.",
	}
	if err := orch.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("first HandleRecallWebhook: %v", err)
	}
	if cr.dispatchCount != 1 {
		t.Fatalf("expected 1 video_keyframes dispatch, got %d", cr.dispatchCount)
	}
	if cr.lastReq.Kind != "video_keyframes" {
		t.Fatalf("expected kind video_keyframes, got %q", cr.lastReq.Kind)
	}

	// Duplicate webhook must be idempotent (zero additional Cloud Run dispatches).
	if err := orch.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("second HandleRecallWebhook: %v", err)
	}
	if cr.dispatchCount != 1 {
		t.Fatalf("expected idempotent single dispatch, got %d", cr.dispatchCount)
	}

	art, err := st.GetMeetingArtifact(context.Background(), "bot-kf-1")
	if err != nil {
		t.Fatalf("GetMeetingArtifact: %v", err)
	}
	if len(art.Keyframes) != 1 || art.KeyframesExtractedAt == "" {
		t.Fatalf("expected persisted keyframes, got %+v", art)
	}

	// Graceful fallback when Cloud Run fails: webhook still succeeds and recap is still sent.
	crFail := &fakeVideoCloudRun{
		bucket: "team-bucket",
		err:    errors.New("cloudrun unavailable"),
	}
	orch.cloudrun = crFail
	evFail := recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot-kf-fail",
		VideoURL:   "https://cdn.example.com/video_mixed_2.mp4",
		Transcript: "Bob: Audio-only fallback works.",
	}
	if err := orch.HandleRecallWebhook(context.Background(), evFail); err != nil {
		t.Fatalf("expected graceful fallback on Cloud Run failure, got err: %v", err)
	}
	if crFail.dispatchCount != 1 {
		t.Fatalf("expected 1 attempted dispatch on failure path, got %d", crFail.dispatchCount)
	}
}
