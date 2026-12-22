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
	bucket        string
	dispatchCount int
	lastReq       cloudrun.JobRequest
	dispatchErr   error
	resultJSON    []byte
	waitErr       error
}

func (f *fakeVideoKeyframesCloudRun) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatchCount++
	f.lastReq = req
	if f.dispatchErr != nil {
		return cloudrun.Execution{}, f.dispatchErr
	}
	return cloudrun.Execution{Name: "exec_" + req.TaskID, TaskID: req.TaskID, Kind: req.Kind}, nil
}

func (f *fakeVideoKeyframesCloudRun) ResultBucket() string {
	return f.bucket
}

func (f *fakeVideoKeyframesCloudRun) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	if f.waitErr != nil {
		return nil, f.waitErr
	}
	return f.resultJSON, nil
}

type capturingMeetingSynth struct {
	TemplateSynthesizer
	lastSummaryReq MeetingSummaryRequest
}

func (s *capturingMeetingSynth) SummarizeMeeting(ctx context.Context, req MeetingSummaryRequest, maxChars int) (string, error) {
	s.lastSummaryReq = req
	return s.TemplateSynthesizer.SummarizeMeeting(ctx, req, maxChars)
}

func TestHandleRecallWebhookVideoKeyframesIdempotentAndNoVMMp4Download(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wl := &config.Whitelist{
		TeamID:                        "demo",
		BotHandle:                     "@ghostteam_bot",
		EmailAddress:                  "bot@example.com",
		GhostbookURL:                  "https://book.example.com",
		AllowedEmailDomains:           []string{"example.com"},
		EnableMeetingVideoScreenshots: true,
		MaxMeetingVideoKeyframes:      12,
		Users: []config.User{
			{DisplayName: "Alice", TelegramID: 101, Tier: config.TierPilotAdmin},
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("validate whitelist: %v", err)
	}

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol}
	rec := &fakeRecallClient{}
	synth := &capturingMeetingSynth{}
	cr := &fakeVideoKeyframesCloudRun{
		bucket: "demo-results-bucket",
		resultJSON: []byte(`{
			"status":"ok",
			"task_id":"kf_bot_kf_1",
			"kind":"video_keyframes",
			"frames":[
				{"gcs_uri":"gs://demo-results-bucket/media/keyframes/bot_kf_1/frame_001.jpg","timestamp_sec":12.5,"label":"00:12"},
				{"gcs_uri":"gs://demo-results-bucket/media/keyframes/bot_kf_1/frame_002.jpg","timestamp_sec":64.0,"label":"01:04"}
			]
		}`),
	}

	orch := New(Dependencies{
		Whitelist:   wl,
		Policy:      pol,
		Store:       st,
		Telegram:    tg,
		Email:       &fakeMail{},
		Synthesizer: synth,
		Recall:      rec,
		CloudRun:    cr,
	})

	ev := recall.WebhookEvent{
		Event:        "video_mixed.done",
		BotID:        "bot_kf_1",
		Transcript:   "Alice: Here is the new dashboard architecture.",
		Participants: []string{"Alice"},
		VideoURL:     "https://media.recall.ai/recordings/bot_kf_1/video.mp4",
	}
	if err := orch.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook #1 failed: %v", err)
	}
	if cr.dispatchCount != 1 || cr.lastReq.Kind != "video_keyframes" {
		t.Fatalf("expected 1 video_keyframes Cloud Run dispatch, got count=%d kind=%q", cr.dispatchCount, cr.lastReq.Kind)
	}
	if len(synth.lastSummaryReq.Keyframes) != 2 {
		t.Fatalf("expected 2 keyframes passed to SummarizeMeeting, got %d", len(synth.lastSummaryReq.Keyframes))
	}

	// Duplicate webhook must be idempotent and never re-run ffmpeg on Cloud Run.
	if err := orch.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook #2 failed: %v", err)
	}
	if cr.dispatchCount != 1 {
		t.Fatalf("expected idempotent 1 video_keyframes dispatch across duplicate webhooks, got %d", cr.dispatchCount)
	}
}

func TestHandleRecallWebhookVideoKeyframesGracefulFallbackOnFailure(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wl := &config.Whitelist{
		TeamID:                        "demo",
		BotHandle:                     "@ghostteam_bot",
		EmailAddress:                  "bot@example.com",
		GhostbookURL:                  "https://book.example.com",
		AllowedEmailDomains:           []string{"example.com"},
		EnableMeetingVideoScreenshots: true,
		MaxMeetingVideoKeyframes:      12,
		Users: []config.User{
			{DisplayName: "Alice", TelegramID: 101, Tier: config.TierPilotAdmin},
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("validate whitelist: %v", err)
	}

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol}
	synth := &capturingMeetingSynth{}
	cr := &fakeVideoKeyframesCloudRun{
		bucket:      "demo-results-bucket",
		dispatchErr: errors.New("cloudrun unavailable"),
	}

	orch := New(Dependencies{
		Whitelist:   wl,
		Policy:      pol,
		Store:       st,
		Telegram:    tg,
		Email:       &fakeMail{},
		Synthesizer: synth,
		CloudRun:    cr,
	})

	ev := recall.WebhookEvent{
		Event:        "video_mixed.done",
		BotID:        "bot_kf_fail",
		Transcript:   "Alice: Roadmap review completed.",
		Participants: []string{"Alice"},
		VideoURL:     "https://media.recall.ai/recordings/bot_kf_fail/video.mp4",
	}
	if err := orch.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("expected graceful fallback when video_keyframes fails, got %v", err)
	}
	if len(synth.lastSummaryReq.Keyframes) != 0 {
		t.Fatalf("expected 0 keyframes on fallback, got %d", len(synth.lastSummaryReq.Keyframes))
	}
	if len(tg.sent) == 0 {
		t.Fatalf("expected meeting recap notification to still be delivered on video_keyframes fallback")
	}
}
