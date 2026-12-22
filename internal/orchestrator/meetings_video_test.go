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
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeVideoCloudRun struct {
	bucket      string
	dispatchCnt int
	lastReq     cloudrun.JobRequest
	resultJSON  []byte
	dispatchErr error
	waitErr     error
}

func (f *fakeVideoCloudRun) Enabled() bool        { return true }
func (f *fakeVideoCloudRun) ResultBucket() string { return f.bucket }
func (f *fakeVideoCloudRun) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatchCnt++
	f.lastReq = req
	if f.dispatchErr != nil {
		return cloudrun.Execution{}, f.dispatchErr
	}
	return cloudrun.Execution{
		TaskID:       req.TaskID,
		ResultGCSURI: "gs://" + f.bucket + "/worker-results/" + req.TaskID + ".json",
	}, nil
}
func (f *fakeVideoCloudRun) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	if f.waitErr != nil {
		return nil, f.waitErr
	}
	return f.resultJSON, nil
}

type fakeVideoSynth struct {
	TemplateSynthesizer
	summaryReqs []MeetingSummaryRequest
}

func (f *fakeVideoSynth) SummarizeMeeting(ctx context.Context, req MeetingSummaryRequest, maxChars int) (string, error) {
	f.summaryReqs = append(f.summaryReqs, req)
	return f.TemplateSynthesizer.SummarizeMeeting(ctx, req, maxChars)
}

func TestMeetingVideoKeyframesIdempotentAndGracefulFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newTestOrch := func(t *testing.T, enableVideo bool, cr *fakeVideoCloudRun) (*Orchestrator, *store.Store, *fakeVideoSynth, *fakeTG) {
		t.Helper()
		st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		wl := &config.Whitelist{
			TeamID:                        "acme-test",
			BotHandle:                     "acme_bot",
			EmailAddress:                  "bot@example.com",
			AllowedEmailDomains:           []string{"example.com"},
			GhostbookURL:                  "https://book.example.com",
			EnableMeetingVideoScreenshots: enableVideo,
			MaxMeetingVideoKeyframes:      12,
			Users: []config.User{
				{TelegramID: 1001, Handle: "alice", DisplayName: "Alice Smith", Emails: []string{"alice@example.com"}, Tier: config.TierPilotAdmin},
			},
		}
		if err := wl.Validate(); err != nil {
			t.Fatalf("wl.Validate: %v", err)
		}
		pol := policy.New(wl, st)
		tg := &fakeTG{pol: pol}
		synth := &fakeVideoSynth{}
		o := New(Dependencies{
			Whitelist:   wl,
			Store:       st,
			Policy:      pol,
			Telegram:    tg,
			Synthesizer: synth,
			CloudRun:    cr,
			Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		return o, st, synth, tg
	}

	// 1. Enabled: dispatches video_keyframes once per bot_id, passes keyframes to SummarizeMeeting, and is idempotent.
	manifest, _ := json.Marshal(map[string]any{
		"status": "ok",
		"frames": []store.MeetingKeyframe{
			{GCSURI: "gs://acme-media/media/keyframes/bot_v1/frame_0001.jpg", TimestampSec: 15.0, Label: "scene_change"},
			{GCSURI: "gs://acme-media/media/keyframes/bot_v1/frame_0002.jpg", TimestampSec: 45.5, Label: "scene_change"},
		},
	})
	cr := &fakeVideoCloudRun{bucket: "acme-media", resultJSON: manifest}
	o, st, synth, tg := newTestOrch(t, true, cr)

	ev := recall.WebhookEvent{
		Event:        "video_mixed.done",
		BotID:        "bot_v1",
		Transcript:   "Alice Smith: Let us review the dashboard.",
		Participants: []string{"Alice Smith"},
		VideoURL:     "https://cdn.example.com/recordings/bot_v1.mp4",
	}
	if err := o.HandleRecallWebhook(ctx, ev); err != nil {
		t.Fatalf("HandleRecallWebhook 1: %v", err)
	}
	if cr.dispatchCnt != 1 || cr.lastReq.Kind != "video_keyframes" {
		t.Fatalf("expected 1 video_keyframes dispatch, got cnt=%d kind=%q", cr.dispatchCnt, cr.lastReq.Kind)
	}
	if len(synth.summaryReqs) != 1 || len(synth.summaryReqs[0].Keyframes) != 2 {
		t.Fatalf("expected SummarizeMeeting to receive 2 keyframes, got %+v", synth.summaryReqs)
	}
	if len(tg.sent) == 0 {
		t.Fatal("expected admin Telegram recap to be sent")
	}

	// Duplicate webhook must NOT re-run video_keyframes.
	if err := o.HandleRecallWebhook(ctx, ev); err != nil {
		t.Fatalf("HandleRecallWebhook 2: %v", err)
	}
	if cr.dispatchCnt != 1 {
		t.Fatalf("expected idempotent video_keyframes dispatch (cnt=1), got %d", cr.dispatchCnt)
	}
	art, err := st.GetMeetingArtifact(ctx, "bot_v1")
	if err != nil || len(art.Keyframes) != 2 || art.KeyframesExtractedAt == "" {
		t.Fatalf("expected persisted keyframes, got art=%+v err=%v", art, err)
	}

	// 2. Graceful fallback when Cloud Run fails: recap still completes normally.
	crFail := &fakeVideoCloudRun{bucket: "acme-media", dispatchErr: errors.New("cloudrun unavailable")}
	oFail, _, synthFail, tgFail := newTestOrch(t, true, crFail)
	if err := oFail.HandleRecallWebhook(ctx, recall.WebhookEvent{
		Event:        "video_mixed.done",
		BotID:        "bot_v2",
		Transcript:   "Alice Smith: Audio recap must still succeed.",
		Participants: []string{"Alice Smith"},
		VideoURL:     "https://cdn.example.com/recordings/bot_v2.mp4",
	}); err != nil {
		t.Fatalf("HandleRecallWebhook fallback: %v", err)
	}
	if len(synthFail.summaryReqs) != 1 || len(synthFail.summaryReqs[0].Keyframes) != 0 {
		t.Fatalf("expected audio-only recap on Cloud Run failure, got %+v", synthFail.summaryReqs)
	}
	if len(tgFail.sent) == 0 {
		t.Fatal("expected admin Telegram recap even when video_keyframes fails")
	}

	// 3. Disabled by default: never dispatches video_keyframes.
	crOff := &fakeVideoCloudRun{bucket: "acme-media", resultJSON: manifest}
	oOff, _, _, _ := newTestOrch(t, false, crOff)
	if err := oOff.HandleRecallWebhook(ctx, recall.WebhookEvent{
		Event:      "video_mixed.done",
		BotID:      "bot_v3",
		Transcript: "Alice Smith: Video screenshots disabled.",
		VideoURL:   "https://cdn.example.com/recordings/bot_v3.mp4",
	}); err != nil {
		t.Fatalf("HandleRecallWebhook disabled: %v", err)
	}
	if crOff.dispatchCnt != 0 {
		t.Fatalf("expected 0 dispatches when EnableMeetingVideoScreenshots=false, got %d", crOff.dispatchCnt)
	}
}
