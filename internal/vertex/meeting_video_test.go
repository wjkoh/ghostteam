package vertex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/store"
)

func TestSummarizeMeetingWithAndWithoutKeyframes(t *testing.T) {
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		requests = append(requests, string(raw))
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"candidates": []map[string]any{
				{
					"content": map[string]any{
						"parts": []map[string]any{
							{"text": "<b>Meeting Recap</b>\nKey decisions recorded."},
						},
					},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	client := NewClient(Config{
		APIKey:    "test-key",
		BaseURL:   srv.URL,
		NeonModel: "gemini-2.5-flash",
	})
	synth := NewSynthesizer(client, "https://book.example.com")

	// 1. Without keyframes: no fileData parts.
	_, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Weekly Sync",
		BotID:      "bot_text_only",
		Transcript: "Alice: Ship v1 Friday.",
	}, 1200)
	if err != nil {
		t.Fatalf("SummarizeMeeting text-only: %v", err)
	}

	// 2. With keyframes: attaches image/jpeg fileData parts + timestamps.
	_, err = synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Architecture Review",
		BotID:      "bot_with_video",
		Transcript: "Bob: Here is the architecture slide.",
		Keyframes: []store.MeetingKeyframe{
			{GCSURI: "gs://demo-bucket/media/keyframes/bot_with_video/frame_0001.jpg", TimestampSec: 45.0, Label: "00:45"},
			{GCSURI: "gs://demo-bucket/media/keyframes/bot_with_video/frame_0002.jpg", TimestampSec: 125.5, Label: "02:05"},
		},
	}, 1200)
	if err != nil {
		t.Fatalf("SummarizeMeeting with keyframes: %v", err)
	}

	if len(requests) != 2 {
		t.Fatalf("expected 2 Vertex requests, got %d", len(requests))
	}
	if strings.Contains(requests[0], `"fileData"`) {
		t.Fatalf("expected no fileData parts when keyframes are empty, got: %s", requests[0])
	}
	if !strings.Contains(requests[1], `"fileData"`) ||
		!strings.Contains(requests[1], `"image/jpeg"`) ||
		!strings.Contains(requests[1], "gs://demo-bucket/media/keyframes/bot_with_video/frame_0001.jpg") ||
		!strings.Contains(requests[1], "00:45") ||
		!strings.Contains(requests[1], "02:05") {
		t.Fatalf("expected keyframe fileData parts and timestamps in multimodal request, got: %s", requests[1])
	}
}
