package vertex

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/store"
)

func TestSummarizeMeetingWithAndWithoutKeyframes(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"<b>Recap</b>\nDecisions captured."}]}}]}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIKey:    "test-key",
		NeonModel: "gemini-2.5-flash",
		BaseURL:   srv.URL,
	})
	cli.SetHTTPClient(srv.Client())
	synth := NewSynthesizer(cli, "https://example.com")

	// 1) Without keyframes: must omit fileData parts.
	if _, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Weekly Sync",
		BotID:      "bot_text_only",
		Transcript: "Alice: Let's ship the release.",
	}, 1500); err != nil {
		t.Fatalf("SummarizeMeeting text-only: %v", err)
	}

	// 2) With keyframes: must attach image/jpeg fileData parts with timestamp labels.
	if _, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Architecture Review",
		BotID:      "bot_with_kf",
		Transcript: "Alice: Look at the diagram on screen.",
		Keyframes: []store.MeetingKeyframe{
			{GCSURI: "gs://test-bucket/media/keyframes/bot_with_kf/frame_001.jpg", TimestampSec: 42.5, Label: "00:42"},
			{GCSURI: "gs://test-bucket/media/keyframes/bot_with_kf/frame_002.jpg", TimestampSec: 125.0, Label: "02:05"},
		},
	}, 1500); err != nil {
		t.Fatalf("SummarizeMeeting with keyframes: %v", err)
	}

	if len(bodies) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(bodies))
	}
	if strings.Contains(bodies[0], `"fileData"`) {
		t.Fatalf("text-only SummarizeMeeting should not include fileData, got %s", bodies[0])
	}
	if !strings.Contains(bodies[1], `"fileData"`) ||
		!strings.Contains(bodies[1], `"image/jpeg"`) ||
		!strings.Contains(bodies[1], `gs://test-bucket/media/keyframes/bot_with_kf/frame_001.jpg`) ||
		!strings.Contains(bodies[1], `00:42`) {
		t.Fatalf("multimodal SummarizeMeeting missing expected keyframe fileData/timestamp, got %s", bodies[1])
	}
}
