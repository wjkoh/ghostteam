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

func TestSummarizeMeetingKeyframesMultimodal(t *testing.T) {
	var requests []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode vertex request: %v", err)
		}
		requests = append(requests, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"<b>Recap</b>\nDone."}]}}]}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIKey:    "test-key",
		BaseURL:   srv.URL,
		NeonModel: "gemini-2.5-flash",
	})
	synth := NewSynthesizer(cli, "TestTeam")

	// 1) Without keyframes: single text part, no fileData.
	_, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Weekly Sync",
		BotID:      "bot-1",
		Transcript: "Alice: Let's ship v2.",
	}, 1500)
	if err != nil {
		t.Fatalf("SummarizeMeeting text-only: %v", err)
	}
	parts0 := requests[0]["contents"].([]any)[0].(map[string]any)["parts"].([]any)
	if len(parts0) != 1 {
		t.Fatalf("expected 1 text part when no keyframes, got %d", len(parts0))
	}

	// 2) With keyframes: text prompt + (timestamp label + image/jpeg fileData) per keyframe.
	_, err = synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Product Demo",
		BotID:      "bot-2",
		Transcript: "Bob: Here is the architecture slide.",
		Keyframes: []store.MeetingKeyframe{
			{GCSURI: "gs://test-bucket/media/keyframes/bot-2/frame_0001.jpg", TimestampSec: 15.5, Label: "00:15"},
			{GCSURI: "gs://test-bucket/media/keyframes/bot-2/frame_0002.jpg", TimestampSec: 83.0, Label: "01:23"},
		},
	}, 1500)
	if err != nil {
		t.Fatalf("SummarizeMeeting multimodal: %v", err)
	}
	parts1 := requests[1]["contents"].([]any)[0].(map[string]any)["parts"].([]any)
	if len(parts1) != 5 {
		t.Fatalf("expected 5 parts (prompt + 2*(label+fileData)), got %d", len(parts1))
	}
	fd := parts1[2].(map[string]any)["fileData"].(map[string]any)
	if fd["mimeType"] != "image/jpeg" || fd["fileUri"] != "gs://test-bucket/media/keyframes/bot-2/frame_0001.jpg" {
		t.Fatalf("unexpected fileData part: %#v", fd)
	}
	sysParts := requests[1]["systemInstruction"].(map[string]any)["parts"].([]any)
	sysText := sysParts[0].(map[string]any)["text"].(string)
	if !strings.Contains(sysText, "shared screens") || !strings.Contains(sysText, "speaker attribution") {
		t.Fatalf("expected visual instructions in system prompt, got: %s", sysText)
	}
}
