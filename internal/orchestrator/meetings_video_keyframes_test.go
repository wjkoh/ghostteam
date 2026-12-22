package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/email"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeVideoKeyframesCloudRun struct {
	bucket      string
	dispatched  []cloudrun.JobRequest
	resultJSON  []byte
	dispatchErr error
}

func (f *fakeVideoKeyframesCloudRun) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatched = append(f.dispatched, req)
	if f.dispatchErr != nil {
		return cloudrun.Execution{}, f.dispatchErr
	}
	return cloudrun.Execution{Name: "exec-" + req.TaskID}, nil
}

func (f *fakeVideoKeyframesCloudRun) ResultBucket() string {
	return f.bucket
}

func (f *fakeVideoKeyframesCloudRun) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	return f.resultJSON, nil
}

type fakeSummaryCaptureSynth struct {
	reqs []MeetingSummaryRequest
}

func (f *fakeSummaryCaptureSynth) SummarizeEmail(_ context.Context, _ email.InboundEmail, _ int) (string, error) {
	return "ok", nil
}
func (f *fakeSummaryCaptureSynth) SummarizeMeeting(_ context.Context, req MeetingSummaryRequest, _ int) (string, error) {
	f.reqs = append(f.reqs, req)
	return "<b>Meeting Recap</b>\n• Completed.", nil
}
func (f *fakeSummaryCaptureSynth) DraftOutreach(_ context.Context, _ OutreachDraftRequest, _ int) (OutreachDraftResult, error) {
	return OutreachDraftResult{}, nil
}
func (f *fakeSummaryCaptureSynth) TranscribeVoice(_ context.Context, _ []byte, _ string) (string, error) {
	return "", nil
}
func (f *fakeSummaryCaptureSynth) ReplyDM(_ context.Context, _ DMReplyRequest, _ int) (string, error) {
	return "ok", nil
}

type fakeNoDownloadRecall struct {
	downloadCalls int
}

func (f *fakeNoDownloadRecall) CreateBot(_ context.Context, _ recall.BotRequest) (recall.Bot, error) {
	return recall.Bot{ID: "bot_1"}, nil
}
func (f *fakeNoDownloadRecall) DeleteBot(_ context.Context, _ string) error { return nil }
func (f *fakeNoDownloadRecall) FetchArtifacts(_ context.Context, _ string) (recall.WebhookEvent, error) {
	return recall.WebhookEvent{}, nil
}
func (f *fakeNoDownloadRecall) FetchTranscript(_ context.Context, _ string) (string, map[string]string, error) {
	return "", nil, nil
}
func (f *fakeNoDownloadRecall) DownloadMedia(_ context.Context, _ string, _ int64) ([]byte, error) {
	f.downloadCalls++
	return nil, errors.New("should not download MP4 on daemon VM")
}

func TestRecallWebhookVideoKeyframesIdempotentAndGracefulFallback(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	st, err := store.Open(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	wl := &config.Whitelist{
		TeamID:                        "team_test",
		BotHandle:                     "@ghostteam_bot",
		EmailAddress:                  "bot@example.com",
		GhostbookURL:                  "https://book.example.com",
		AllowedEmailDomains:           []string{"example.com"},
		EnableMeetingVideoScreenshots: true,
		MaxMeetingVideoKeyframes:      12,
		Users: []config.User{
			{TelegramID: 1001, DisplayName: "Admin", Tier: config.TierPilotAdmin},
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("wl.Validate: %v", err)
	}

	manifestBytes, _ := json.Marshal(map[string]any{
		"status":  "ok",
		"task_id": "vkf_1",
		"kind":    "video_keyframes",
		"frames": []store.MeetingKeyframe{
			{GCSURI: "gs://acme-media/media/keyframes/bot_v1/frame_001.jpg", TimestampSec: 42.0, Label: "00:42"},
		},
	})
	cr := &fakeVideoKeyframesCloudRun{
		bucket:     "acme-media",
		resultJSON: manifestBytes,
	}
	synth := &fakeSummaryCaptureSynth{}
	rc := &fakeNoDownloadRecall{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	orch := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Policy:      policy.New(wl, st),
		Synthesizer: synth,
		Recall:      rc,
		CloudRun:    cr,
		MediaDir:    tmpDir,
		Logger:      logger,
	})

	ev := recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot_v1",
		Transcript: "Admin: Let's review the product architecture diagram.",
		VideoURL:   "https://cdn.example.com/recall/bot_v1/video.mp4",
	}

	// 1) First webhook dispatches video_keyframes once and passes keyframes to SummarizeMeeting.
	if err := orch.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook #1: %v", err)
	}
	if len(cr.dispatched) != 1 || cr.dispatched[0].Kind != "video_keyframes" {
		t.Fatalf("expected 1 video_keyframes dispatch, got %+v", cr.dispatched)
	}
	if rc.downloadCalls != 0 {
		t.Fatalf("expected zero VM MP4 downloads, got %d", rc.downloadCalls)
	}
	if len(synth.reqs) != 1 || len(synth.reqs[0].Keyframes) != 1 {
		t.Fatalf("expected SummarizeMeeting to receive 1 keyframe, got %+v", synth.reqs)
	}

	// 2) Duplicate webhook for same bot_id must NOT re-dispatch video_keyframes (idempotent).
	if err := orch.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook #2: %v", err)
	}
	if len(cr.dispatched) != 1 {
		t.Fatalf("expected idempotent 1 dispatch total, got %d", len(cr.dispatched))
	}

	// 3) Graceful fallback when Cloud Run fails: recap still completes without error.
	cr.dispatchErr = errors.New("cloud run unavailable")
	ev2 := recall.WebhookEvent{
		Event:      "bot.done",
		BotID:      "bot_v2",
		Transcript: "Admin: Fallback audio-only meeting.",
		VideoURL:   "https://cdn.example.com/recall/bot_v2/video.mp4",
	}
	if err := orch.HandleRecallWebhook(context.Background(), ev2); err != nil {
		t.Fatalf("HandleRecallWebhook fallback: %v", err)
	}
	if len(synth.reqs) != 2 || len(synth.reqs[1].Keyframes) != 0 {
		t.Fatalf("expected fallback SummarizeMeeting with 0 keyframes, got %+v", synth.reqs)
	}
}
