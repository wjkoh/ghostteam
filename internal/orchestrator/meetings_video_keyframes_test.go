package orchestrator

import (
	"context"
	"encoding/json"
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

type fakeVideoKeyframesRunner struct {
	dispatches   []cloudrun.JobRequest
	resultJSON   string
	dispatchErr  error
	waitErr      error
	resultBucket string
}

func (f *fakeVideoKeyframesRunner) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatches = append(f.dispatches, req)
	if f.dispatchErr != nil {
		return cloudrun.Execution{}, f.dispatchErr
	}
	return cloudrun.Execution{
		Name:         "exec-" + req.TaskID,
		TaskID:       req.TaskID,
		Kind:         req.Kind,
		ResultGCSURI: "gs://" + f.resultBucket + "/results/" + req.TaskID + ".json",
	}, nil
}

func (f *fakeVideoKeyframesRunner) ResultBucket() string {
	return f.resultBucket
}

func (f *fakeVideoKeyframesRunner) WaitForResult(_ context.Context, _ string, _, _ time.Duration) ([]byte, error) {
	if f.waitErr != nil {
		return nil, f.waitErr
	}
	return []byte(f.resultJSON), nil
}

type captureKeyframesSynth struct {
	TemplateSynthesizer
	lastReq MeetingSummaryRequest
	calls   int
}

func (c *captureKeyframesSynth) SummarizeMeeting(ctx context.Context, req MeetingSummaryRequest, maxChars int) (string, error) {
	c.calls++
	c.lastReq = req
	return c.TemplateSynthesizer.SummarizeMeeting(ctx, req, maxChars)
}

type noVideoDownloadRecall struct {
	t *testing.T
}

func (n *noVideoDownloadRecall) CreateBot(_ context.Context, _ recall.BotRequest) (recall.Bot, error) {
	return recall.Bot{ID: "bot_stub"}, nil
}

func (n *noVideoDownloadRecall) FetchArtifacts(_ context.Context, botID string) (recall.WebhookEvent, error) {
	return recall.WebhookEvent{BotID: botID}, nil
}

func (n *noVideoDownloadRecall) DeleteBot(_ context.Context, _ string) error {
	return nil
}

func (n *noVideoDownloadRecall) FetchTranscript(_ context.Context, _ string) (string, map[string]string, error) {
	return "", nil, nil
}

func (n *noVideoDownloadRecall) DownloadMedia(_ context.Context, rawURL string, _ int64) ([]byte, error) {
	if strings.HasSuffix(rawURL, ".mp4") || strings.Contains(rawURL, "video") {
		n.t.Fatalf("daemon VM must never download MP4 video URL %q", rawURL)
	}
	return nil, errors.New("unexpected media download")
}

func TestRecallVideoKeyframesIdempotentAndPassedToSynthesizer(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	wl := &config.Whitelist{
		TeamID:                        "acme",
		BotHandle:                     "@acme_bot",
		EmailAddress:                  "team@acme.test",
		EnableMeetingVideoScreenshots: true,
		MaxMeetingVideoKeyframes:      12,
		Users: []config.User{
			{TelegramID: 1001, DisplayName: "Admin", Emails: []string{"admin@acme.test"}, Tier: config.TierPilotAdmin},
		},
	}
	eng := policy.New(wl, st)
	tg := &fakeTG{pol: eng}
	rc := &noVideoDownloadRecall{t: t}
	cr := &fakeVideoKeyframesRunner{
		resultBucket: "acme-media",
		resultJSON: `{
			"status":"ok",
			"task_id":"kf_1",
			"kind":"video_keyframes",
			"frames":[
				{"gcs_uri":"gs://acme-media/media/keyframes/bot_kf_1/frame_001.jpg","timestamp_sec":12.5,"label":"scene_change"},
				{"gcs_uri":"gs://acme-media/media/keyframes/bot_kf_1/frame_002.jpg","timestamp_sec":95.0,"label":"scene_change"}
			]
		}`,
	}
	synth := &captureKeyframesSynth{}

	orch := New(Dependencies{
		Store:       st,
		Whitelist:   wl,
		Policy:      eng,
		Telegram:    tg,
		Synthesizer: synth,
		Recall:      rc,
		CloudRun:    cr,
	})

	ev := recall.WebhookEvent{
		Event:      "recording.done",
		BotID:      "bot_kf_1",
		Transcript: "Alice: Let's review the architecture slide.",
		VideoURL:   "https://media.recall.ai/recordings/bot_kf_1.mp4",
	}
	if err := orch.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook #1: %v", err)
	}
	// Duplicate webhook must be idempotent and never re-run video_keyframes.
	if err := orch.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("HandleRecallWebhook #2: %v", err)
	}

	if len(cr.dispatches) != 1 {
		t.Fatalf("expected exactly 1 video_keyframes dispatch, got %d", len(cr.dispatches))
	}
	if cr.dispatches[0].Kind != "video_keyframes" {
		t.Fatalf("expected kind video_keyframes, got %q", cr.dispatches[0].Kind)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(cr.dispatches[0].PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload["video_url"] != ev.VideoURL {
		t.Fatalf("expected video_url %q, got %#v", ev.VideoURL, payload["video_url"])
	}
	if synth.calls != 1 || len(synth.lastReq.Keyframes) != 2 {
		t.Fatalf("expected SummarizeMeeting called once with 2 keyframes, got calls=%d keyframes=%d", synth.calls, len(synth.lastReq.Keyframes))
	}

	art, err := st.GetMeetingArtifact(context.Background(), "bot_kf_1")
	if err != nil {
		t.Fatalf("GetMeetingArtifact: %v", err)
	}
	if len(art.Keyframes) != 2 {
		t.Fatalf("expected 2 persisted keyframes, got %d", len(art.Keyframes))
	}

	// Verify retention purge clears keyframes metadata.
	if err := st.MarkMeetingArtifactRawPurged(context.Background(), "bot_kf_1", time.Now().UTC(), false); err != nil {
		t.Fatalf("MarkMeetingArtifactRawPurged: %v", err)
	}
	purged, err := st.GetMeetingArtifact(context.Background(), "bot_kf_1")
	if err != nil {
		t.Fatalf("GetMeetingArtifact after purge: %v", err)
	}
	if len(purged.Keyframes) != 0 {
		t.Fatalf("expected 0 keyframes after raw purge, got %d", len(purged.Keyframes))
	}
}

func TestRecallVideoKeyframesGracefulFallbackOnCloudRunFailure(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	wl := &config.Whitelist{
		TeamID:                        "acme",
		BotHandle:                     "@acme_bot",
		EmailAddress:                  "team@acme.test",
		EnableMeetingVideoScreenshots: true,
		Users: []config.User{
			{TelegramID: 1001, DisplayName: "Admin", Emails: []string{"admin@acme.test"}, Tier: config.TierPilotAdmin},
		},
	}
	eng := policy.New(wl, st)
	tg := &fakeTG{pol: eng}
	cr := &fakeVideoKeyframesRunner{
		resultBucket: "acme-media",
		dispatchErr:  errors.New("cloudrun temporarily unavailable"),
	}
	synth := &captureKeyframesSynth{}

	orch := New(Dependencies{
		Store:       st,
		Whitelist:   wl,
		Policy:      eng,
		Telegram:    tg,
		Synthesizer: synth,
		Recall:      &noVideoDownloadRecall{t: t},
		CloudRun:    cr,
	})

	ev := recall.WebhookEvent{
		Event:      "recording.done",
		BotID:      "bot_kf_fail",
		Transcript: "Alice: Audio recap must still succeed.",
		VideoURL:   "https://media.recall.ai/recordings/bot_kf_fail.mp4",
	}
	if err := orch.HandleRecallWebhook(context.Background(), ev); err != nil {
		t.Fatalf("expected graceful fallback, got error: %v", err)
	}
	if synth.calls != 1 {
		t.Fatalf("expected SummarizeMeeting to succeed even when Cloud Run fails, got calls=%d", synth.calls)
	}
	if len(synth.lastReq.Keyframes) != 0 {
		t.Fatalf("expected 0 keyframes on fallback, got %d", len(synth.lastReq.Keyframes))
	}
}
