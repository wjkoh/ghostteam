package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeCloudRunKeyframes struct {
	bucket      string
	dispatchCnt int
	lastReq     cloudrun.JobRequest
	dispatchErr error
	resultJSON  []byte
}

func (f *fakeCloudRunKeyframes) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatchCnt++
	f.lastReq = req
	if f.dispatchErr != nil {
		return cloudrun.Execution{}, f.dispatchErr
	}
	return cloudrun.Execution{
		TaskID:       req.TaskID,
		Kind:         req.Kind,
		ResultGCSURI: "gs://" + f.bucket + "/worker-results/" + req.TaskID + ".json",
	}, nil
}

func (f *fakeCloudRunKeyframes) ResultBucket() string { return f.bucket }

func (f *fakeCloudRunKeyframes) UploadGCSObject(_ context.Context, objectPath, _ string, _ []byte) (string, error) {
	return "gs://" + f.bucket + "/" + objectPath, nil
}

func (f *fakeCloudRunKeyframes) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	if f.dispatchErr != nil {
		return nil, f.dispatchErr
	}
	return f.resultJSON, nil
}

type capturingMeetingSynth struct {
	TemplateSynthesizer
	lastSummaryReq MeetingSummaryRequest
}

func (c *capturingMeetingSynth) SummarizeMeeting(ctx context.Context, req MeetingSummaryRequest, maxChars int) (string, error) {
	c.lastSummaryReq = req
	return c.TemplateSynthesizer.SummarizeMeeting(ctx, req, maxChars)
}

func TestHandleRecallWebhookVideoKeyframesIdempotentAndGracefulFallback(t *testing.T) {
	t.Parallel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wl := &config.Whitelist{
		TeamID:                        "team_test",
		BotHandle:                     "@ghostteam_test_bot",
		EmailAddress:                  "team@example.test",
		GhostbookURL:                  "https://book.example.test",
		AllowedEmailDomains:           []string{"example.test"},
		EnableMeetingVideoScreenshots: true,
		MaxMeetingVideoKeyframes:      8,
		Users: []config.User{
			{TelegramID: 1001, Emails: []string{"admin@example.test"}, DisplayName: "Admin", Tier: config.TierPilotAdmin},
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("wl.Validate: %v", err)
	}

	manifest, _ := json.Marshal(map[string]any{
		"status":  "ok",
		"task_id": "kf-bot_vid_100",
		"kind":    "video_keyframes",
		"frames": []map[string]any{
			{"gcs_uri": "gs://demo-media/media/keyframes/bot_vid_100/frame_001.jpg", "timestamp_sec": 42.5, "label": "frame_001"},
			{"gcs_uri": "gs://demo-media/media/keyframes/bot_vid_100/frame_002.jpg", "timestamp_sec": 120.0, "label": "frame_002"},
		},
	})
	cr := &fakeCloudRunKeyframes{
		bucket:     "demo-media",
		resultJSON: manifest,
	}
	synth := &capturingMeetingSynth{}

	o := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Policy:      policy.New(wl, st),
		Synthesizer: synth,
		CloudRun:    cr,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	ev := recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot_vid_100",
		Transcript: "Admin: Reviewing the deployment diagram.",
		VideoURL:   "https://media.example.test/bot_vid_100.mp4",
	}
	if err := o.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook first: %v", err)
	}
	if cr.dispatchCnt != 1 || cr.lastReq.Kind != "video_keyframes" {
		t.Fatalf("expected 1 video_keyframes dispatch, got count=%d kind=%q", cr.dispatchCnt, cr.lastReq.Kind)
	}
	if len(synth.lastSummaryReq.Keyframes) != 2 {
		t.Fatalf("expected 2 keyframes passed to SummarizeMeeting, got %d", len(synth.lastSummaryReq.Keyframes))
	}

	// Duplicate webhook must be idempotent and never re-run video_keyframes.
	if err := o.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook duplicate: %v", err)
	}
	if cr.dispatchCnt != 1 {
		t.Fatalf("expected idempotent video_keyframes dispatch count=1, got %d", cr.dispatchCnt)
	}

	// Retention purge scrubs keyframes_json cleanly.
	if err := st.MarkMeetingArtifactRawPurged(context.Background(), "bot_vid_100", time.Now().UTC(), false); err != nil {
		t.Fatalf("MarkMeetingArtifactRawPurged: %v", err)
	}
	purgedArt, err := st.GetMeetingArtifact(context.Background(), "bot_vid_100")
	if err != nil {
		t.Fatalf("GetMeetingArtifact: %v", err)
	}
	if len(purgedArt.Keyframes) != 0 {
		t.Fatalf("expected keyframes scrubbed on raw purge, got %+v", purgedArt.Keyframes)
	}

	// Graceful fallback when Cloud Run fails: audio/transcript recap still completes.
	crFail := &fakeCloudRunKeyframes{
		bucket:      "demo-media",
		dispatchErr: errors.New("cloudrun unavailable"),
	}
	o.cloudrun = crFail
	ev2 := recall.WebhookEvent{
		Event:      "recording.done",
		BotID:      "bot_vid_200",
		Transcript: "Admin: Fallback recap still works.",
		VideoURL:   "https://media.example.test/bot_vid_200.mp4",
	}
	if err := o.HandleRecallWebhook(context.Background(), ev2); err != nil {
		t.Fatalf("HandleRecallWebhook fallback failed: %v", err)
	}
	art2, err := st.GetMeetingArtifact(context.Background(), "bot_vid_200")
	if err != nil || art2.NotifiedAt == "" {
		t.Fatalf("expected recap to complete despite Cloud Run failure: art=%+v err=%v", art2, err)
	}
}
