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

func TestSummarizeMeetingWithAndWithoutKeyframes(t *testing.T) {
	var capturedBodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode vertex req: %v", err)
		}
		capturedBodies = append(capturedBodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"<b>Summary</b>\nReviewed architecture diagram."}]}}]}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIKey:    "test-key",
		BaseURL:   srv.URL,
		NeonModel: "gemini-2.5-flash",
	})
	cli.http = srv.Client()
	synth := NewSynthesizer(cli, "GhostTeam")

	// 1. Without keyframes: only 1 text part, no fileData.
	if _, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Weekly Sync",
		BotID:      "bot-no-kf",
		Transcript: "Alice: Let's ship v2.",
	}, 2000); err != nil {
		t.Fatalf("SummarizeMeeting without keyframes: %v", err)
	}

	// 2. With keyframes: attaches fileData image/jpeg parts with timestamp captions.
	if _, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Architecture Review",
		BotID:      "bot-with-kf",
		Transcript: "Alice: Here is the dashboard layout.",
		Keyframes: []store.MeetingKeyframe{
			{GCSURI: "gs://demo-bucket/media/keyframes/bot-with-kf/frame_001.jpg", TimestampSec: 75, Label: "scene_change"},
			{GCSURI: "gs://demo-bucket/media/keyframes/bot-with-kf/frame_002.jpg", TimestampSec: 3665, Label: "scene_change"},
		},
	}, 2000); err != nil {
		t.Fatalf("SummarizeMeeting with keyframes: %v", err)
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(capturedBodies))
	}

	// Check request 1 has no fileData parts.
	parts1 := capturedBodies[0]["contents"].([]any)[0].(map[string]any)["parts"].([]any)
	if len(parts1) != 1 {
		t.Fatalf("expected 1 part without keyframes, got %d", len(parts1))
	}

	// Check request 2 has text + 2*(caption + fileData) = 5 parts and visual prompt instruction.
	sys2 := capturedBodies[1]["systemInstruction"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(sys2, "Visual keyframes from the meeting video are attached") {
		t.Fatalf("expected multimodal visual instruction in system prompt, got %q", sys2)
	}
	parts2 := capturedBodies[1]["contents"].([]any)[0].(map[string]any)["parts"].([]any)
	if len(parts2) != 5 {
		t.Fatalf("expected 5 parts with 2 keyframes, got %d", len(parts2))
	}
	cap1 := parts2[1].(map[string]any)["text"].(string)
	if !strings.Contains(cap1, "01:15") {
		t.Fatalf("expected timestamp 01:15 in caption, got %q", cap1)
	}
	fd1 := parts2[2].(map[string]any)["fileData"].(map[string]any)
	if fd1["mimeType"] != "image/jpeg" || fd1["fileUri"] != "gs://demo-bucket/media/keyframes/bot-with-kf/frame_001.jpg" {
		t.Fatalf("unexpected fileData 1: %#v", fd1)
	}
}
