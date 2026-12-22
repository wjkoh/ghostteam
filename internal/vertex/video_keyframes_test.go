package vertex

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/store"
)

func TestSummarizeMeetingAttachesKeyframeFileDataParts(t *testing.T) {
	var capturedRequests []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode vertex body: %v", err)
		}
		capturedRequests = append(capturedRequests, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"<b>Recap</b>\nDecisions captured."}]}}]}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIKey:  "test-api-key",
		BaseURL: srv.URL,
	})
	synth := NewSynthesizer(cli, "https://book.example.test")

	// 1. With keyframes: attaches fileData image/jpeg parts and timestamp captions.
	_, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Architecture Review",
		BotID:      "bot-kf-1",
		Transcript: "Alice: Let's review the slide deck.",
		Keyframes: []store.MeetingKeyframe{
			{GCSURI: "gs://demo-bucket/media/keyframes/bot-kf-1/frame_001.jpg", TimestampSec: 65.2, Label: "frame_001"},
			{GCSURI: "gs://demo-bucket/media/keyframes/bot-kf-1/frame_002.jpg", TimestampSec: 180.0, Label: "frame_002"},
		},
	}, 1200)
	if err != nil {
		t.Fatalf("SummarizeMeeting with keyframes: %v", err)
	}

	// 2. Without keyframes: omits fileData parts completely.
	_, err = synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Audio Only Sync",
		BotID:      "bot-kf-2",
		Transcript: "Bob: Quick status check.",
	}, 1200)
	if err != nil {
		t.Fatalf("SummarizeMeeting without keyframes: %v", err)
	}

	if len(capturedRequests) != 2 {
		t.Fatalf("expected 2 Vertex calls, got %d", len(capturedRequests))
	}

	rawWithKF, _ := json.Marshal(capturedRequests[0])
	sWithKF := string(rawWithKF)
	if !strings.Contains(sWithKF, `"mimeType":"image/jpeg"`) ||
		!strings.Contains(sWithKF, `gs://demo-bucket/media/keyframes/bot-kf-1/frame_001.jpg`) ||
		!strings.Contains(sWithKF, `01:05`) {
		t.Fatalf("expected keyframe fileData and timestamp caption in request, got: %s", sWithKF)
	}

	rawWithoutKF, _ := json.Marshal(capturedRequests[1])
	if strings.Contains(string(rawWithoutKF), `"fileData"`) {
		t.Fatalf("expected no fileData parts when keyframes are empty, got: %s", string(rawWithoutKF))
	}
}
