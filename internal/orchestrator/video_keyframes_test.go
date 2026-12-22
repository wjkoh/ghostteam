package orchestrator

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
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
	dispatchCnt int
	lastKind    string
	lastPayload string
	dispatchErr error
	waitResult  []byte
	waitErr     error
}

func (f *fakeVideoKeyframesCloudRun) Enabled() bool { return true }
func (f *fakeVideoKeyframesCloudRun) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatchCnt++
	f.lastKind = req.Kind
	f.lastPayload = req.PayloadJSON
	if f.dispatchErr != nil {
		return cloudrun.Execution{}, f.dispatchErr
	}
	return cloudrun.Execution{
		TaskID:       req.TaskID,
		Name:         "exec-kf-1",
		ResultGCSURI: "gs://" + f.bucket + "/results/" + req.TaskID + ".json",
	}, nil
}
func (f *fakeVideoKeyframesCloudRun) ResultBucket() string { return f.bucket }
func (f *fakeVideoKeyframesCloudRun) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	if f.waitErr != nil {
		return nil, f.waitErr
	}
	return f.waitResult, nil
}

type captureSummarySynth struct {
	TemplateSynthesizer
	lastSummaryReq MeetingSummaryRequest
	summaryCalls   int
}

func (c *captureSummarySynth) SummarizeMeeting(ctx context.Context, req MeetingSummaryRequest, maxChars int) (string, error) {
	c.summaryCalls++
	c.lastSummaryReq = req
	return c.TemplateSynthesizer.SummarizeMeeting(ctx, req, maxChars)
}

func TestRecallVideoKeyframesIdempotentAndGracefulFallback(t *testing.T) {
	ctx := context.Background()
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.EnableMeetingVideoScreenshots = true
	wl.MaxMeetingVideoKeyframes = 8

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	mail := &fakeMail{pol: pol}
	rc := &fakeRecallClient{
		media: map[string][]byte{},
	}
	synth := &captureSummarySynth{}
	cr := &fakeVideoKeyframesCloudRun{
		bucket:     "demo-bucket",
		waitResult: []byte(`{"status":"ok","task_id":"keyframes_bot-kf-1","kind":"video_keyframes","frames":[{"gcs_uri":"gs://demo-bucket/media/keyframes/bot-kf-1/frame_001.jpg","timestamp_sec":42.5,"label":"frame_001"}]}`),
	}

	orch := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Policy:      pol,
		Telegram:    tg,
		Email:       mail,
		Recall:      rc,
		Synthesizer: synth,
		CloudRun:    cr,
		MediaDir:    filepath.Join(t.TempDir(), "media"),
	})

	ev := recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot-kf-1",
		Transcript: "Alice: Let's review the architecture diagram on screen.",
		VideoURL:   "https://recall-media.example.test/recordings/bot-kf-1.mp4",
	}

	// First webhook: dispatches video_keyframes once, attaches keyframe to summary, never downloads MP4 on VM.
	if err := orch.HandleRecallWebhook(ctx, ev); err != nil {
		t.Fatalf("HandleRecallWebhook #1: %v", err)
	}
	if cr.dispatchCnt != 1 || cr.lastKind != "video_keyframes" {
		t.Fatalf("expected 1 video_keyframes dispatch, got count=%d kind=%q", cr.dispatchCnt, cr.lastKind)
	}
	if !strings.Contains(cr.lastPayload, `"max_keyframes":8`) {
		t.Fatalf("expected max_keyframes=8 in payload, got %s", cr.lastPayload)
	}
	if len(synth.lastSummaryReq.Keyframes) != 1 || synth.lastSummaryReq.Keyframes[0].GCSURI != "gs://demo-bucket/media/keyframes/bot-kf-1/frame_001.jpg" {
		t.Fatalf("expected 1 keyframe passed to SummarizeMeeting, got %+v", synth.lastSummaryReq.Keyframes)
	}
	if len(tg.sent) == 0 {
		t.Fatalf("expected Telegram recap to be sent")
	}

	// Second duplicate webhook: must be idempotent and NOT re-dispatch video_keyframes.
	if err := orch.HandleRecallWebhook(ctx, ev); err != nil {
		t.Fatalf("HandleRecallWebhook #2: %v", err)
	}
	if cr.dispatchCnt != 1 {
		t.Fatalf("expected idempotent keyframe extraction (count=1), got %d", cr.dispatchCnt)
	}

	// Graceful fallback: when Cloud Run fails on another bot, recap still completes normally.
	crFail := &fakeVideoKeyframesCloudRun{
		bucket:      "demo-bucket",
		dispatchErr: errors.New("cloud run unavailable"),
	}
	orch.cloudrun = crFail
	beforeSent := len(tg.sent)
	if err := orch.HandleRecallWebhook(ctx, recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot-kf-fallback",
		Transcript: "Bob: Fallback recap must still succeed.",
		VideoURL:   "https://recall-media.example.test/recordings/bot-kf-fallback.mp4",
	}); err != nil {
		t.Fatalf("HandleRecallWebhook fallback: %v", err)
	}
	if len(tg.sent) <= beforeSent {
		t.Fatalf("expected Telegram recap to succeed despite Cloud Run keyframe failure")
	}
}
