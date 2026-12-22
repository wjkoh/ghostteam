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

func TestSummarizeMeetingAttachesVideoKeyframes(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode vertex body: %v", err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"<b>Recap</b>\nDemo slide captured."}]}}]}`))
	}))
	defer srv.Close()

	client := NewClient(Config{
		APIKey:    "test-key",
		BaseURL:   srv.URL,
		NeonModel: "gemini-2.5-flash",
	})
	synth := NewSynthesizer(client, "GhostTeam")

	// 1. Without keyframes: only 1 text part, no fileData.
	_, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Weekly Sync",
		BotID:      "bot_1",
		Transcript: "Alice: Let's ship.",
	}, 2000)
	if err != nil {
		t.Fatalf("SummarizeMeeting without keyframes: %v", err)
	}

	// 2. With keyframes: attaches timestamp text + fileData image/jpeg parts.
	_, err = synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Product Demo",
		BotID:      "bot_2",
		Transcript: "Alice: Here is the new dashboard.",
		VideoKeyframes: []store.MeetingVideoKeyframe{
			{GCSURI: "gs://demo-media/media/keyframes/bot_2/frame_001.jpg", TimestampSec: 15, Label: "00:15"},
			{GCSURI: "gs://demo-media/media/keyframes/bot_2/frame_002.jpg", TimestampSec: 95, Label: "01:35"},
		},
	}, 2000)
	if err != nil {
		t.Fatalf("SummarizeMeeting with keyframes: %v", err)
	}

	if len(bodies) != 2 {
		t.Fatalf("expected 2 vertex calls, got %d", len(bodies))
	}

	// Verify call 0 has no fileData parts.
	parts0 := extractParts(t, bodies[0])
	if len(parts0) != 1 {
		t.Fatalf("expected 1 part without keyframes, got %d", len(parts0))
	}

	// Verify call 1 has 1 base text + 2*(timestamp text + fileData) = 5 parts.
	parts1 := extractParts(t, bodies[1])
	if len(parts1) != 5 {
		t.Fatalf("expected 5 parts with 2 keyframes, got %d", len(parts1))
	}
	fd1, ok := parts1[2]["fileData"].(map[string]any)
	if !ok || fd1["mimeType"] != "image/jpeg" || fd1["fileUri"] != "gs://demo-media/media/keyframes/bot_2/frame_001.jpg" {
		t.Fatalf("unexpected first fileData part: %#v", parts1[2])
	}
	if txt, _ := parts1[1]["text"].(string); !strings.Contains(txt, "00:15") {
		t.Fatalf("expected timestamp label 00:15, got %q", txt)
	}
}

func extractParts(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	contents, _ := body["contents"].([]any)
	if len(contents) == 0 {
		t.Fatalf("missing contents in vertex body")
	}
	first, _ := contents[0].(map[string]any)
	rawParts, _ := first["parts"].([]any)
	out := make([]map[string]any, 0, len(rawParts))
	for _, p := range rawParts {
		if m, ok := p.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}
