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

type fakeTokenProvider struct{}

func (fakeTokenProvider) Token(context.Context) (string, error) { return "test-token", nil }

func TestSummarizeMeetingWithAndWithoutKeyframes(t *testing.T) {
	var requests []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		requests = append(requests, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"<b>Recap</b>\nDiscussed architecture diagram."}]}}]}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		VertexProject:  "test-proj",
		VertexLocation: "global",
		NeonModel:      "gemini-3-flash-preview",
		BaseURL:        srv.URL,
	})
	cli.SetTokenSource(fakeTokenProvider{})
	synth := NewSynthesizer(cli, "")

	// 1. Without keyframes: only 1 text part, no fileData.
	_, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Weekly Sync",
		BotID:      "bot_text_only",
		Transcript: "Alice: Let's ship Friday.",
	}, 2000)
	if err != nil {
		t.Fatalf("SummarizeMeeting text-only: %v", err)
	}

	// 2. With keyframes: attaches image/jpeg fileData parts with timestamp captions.
	_, err = synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Architecture Review",
		BotID:      "bot_multimodal",
		Transcript: "Alice: Here is the dashboard architecture.",
		Keyframes: []store.MeetingKeyframe{
			{GCSURI: "gs://test-bucket/media/keyframes/bot_multimodal/frame_001.jpg", TimestampSec: 15.5, Label: "00:15"},
			{GCSURI: "gs://test-bucket/media/keyframes/bot_multimodal/frame_002.jpg", TimestampSec: 92.0, Label: "01:32"},
		},
	}, 2000)
	if err != nil {
		t.Fatalf("SummarizeMeeting multimodal: %v", err)
	}

	if len(requests) != 2 {
		t.Fatalf("expected 2 vertex requests, got %d", len(requests))
	}

	// Verify request 1 has no fileData parts.
	raw1, _ := json.Marshal(requests[0])
	if strings.Contains(string(raw1), `"fileData"`) {
		t.Fatalf("expected no fileData in text-only request, got %s", string(raw1))
	}

	// Verify request 2 has both image/jpeg fileData parts and timestamp captions.
	raw2, _ := json.Marshal(requests[1])
	s2 := string(raw2)
	if !strings.Contains(s2, `"mimeType":"image/jpeg"`) {
		t.Fatalf("expected image/jpeg fileData in multimodal request, got %s", s2)
	}
	if !strings.Contains(s2, `gs://test-bucket/media/keyframes/bot_multimodal/frame_001.jpg`) ||
		!strings.Contains(s2, `gs://test-bucket/media/keyframes/bot_multimodal/frame_002.jpg`) {
		t.Fatalf("expected both keyframe GCS URIs in request, got %s", s2)
	}
	if !strings.Contains(s2, `00:15`) || !strings.Contains(s2, `01:32`) {
		t.Fatalf("expected keyframe timestamp labels in request, got %s", s2)
	}
}
