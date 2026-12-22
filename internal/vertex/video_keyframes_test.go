package vertex

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

func TestSummarizeMeetingAttachesKeyframesWhenProvidedAndOmitsWhenEmpty(t *testing.T) {
	var capturedRequests []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode vertex request: %v", err)
		}
		capturedRequests = append(capturedRequests, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"<b>Recap</b>\nDecisions captured."}]}}]}`))
	}))
	defer srv.Close()

	client := NewClient(Config{
		APIKey:    "test-key",
		NeonModel: "gemini-test",
		BaseURL:   srv.URL,
	})
	synth := NewSynthesizer(client, "test-team")

	// 1. With keyframes: must attach fileData image/jpeg parts with timestamp labels.
	_, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Architecture Demo",
		BotID:      "bot-kf-1",
		Transcript: "Alice: Here is the new dashboard.",
		Keyframes: []orchestrator.MeetingVideoKeyframe{
			{GCSURI: "gs://test-bucket/media/keyframes/bot-kf-1/keyframe_0001.jpg", TimestampSec: 12.5, Label: "00:13"},
			{GCSURI: "gs://test-bucket/media/keyframes/bot-kf-1/keyframe_0002.jpg", TimestampSec: 95.0, Label: "01:35"},
		},
	}, 1200)
	if err != nil {
		t.Fatalf("SummarizeMeeting with keyframes: %v", err)
	}

	// 2. Without keyframes: must omit fileData parts.
	_, err = synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Audio Only Sync",
		BotID:      "bot-kf-2",
		Transcript: "Bob: Quick status update.",
	}, 1200)
	if err != nil {
		t.Fatalf("SummarizeMeeting without keyframes: %v", err)
	}

	if len(capturedRequests) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(capturedRequests))
	}

	extractParts := func(req map[string]any) []map[string]any {
		contents := req["contents"].([]any)
		c0 := contents[0].(map[string]any)
		rawParts := c0["parts"].([]any)
		out := make([]map[string]any, 0, len(rawParts))
		for _, p := range rawParts {
			out = append(out, p.(map[string]any))
		}
		return out
	}

	partsWith := extractParts(capturedRequests[0])
	fileDataCount := 0
	for _, p := range partsWith {
		if fd, ok := p["fileData"].(map[string]any); ok {
			fileDataCount++
			if fd["mimeType"] != "image/jpeg" {
				t.Fatalf("expected image/jpeg mimeType, got %#v", fd["mimeType"])
			}
		}
	}
	if fileDataCount != 2 {
		t.Fatalf("expected 2 fileData image parts, got %d", fileDataCount)
	}

	partsWithout := extractParts(capturedRequests[1])
	for _, p := range partsWithout {
		if _, ok := p["fileData"]; ok {
			t.Fatalf("expected zero fileData parts when keyframes empty, got %#v", p)
		}
	}
}
