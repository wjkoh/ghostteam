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

func TestSummarizeMeetingAttachesKeyframeFileDataWhenPresent(t *testing.T) {
	t.Parallel()

	var capturedParts []map[string]any
	var capturedSys string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SystemInstruction struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"systemInstruction"`
			Contents []struct {
				Parts []map[string]any `json:"parts"`
			} `json:"contents"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		capturedSys = ""
		if len(body.SystemInstruction.Parts) > 0 {
			capturedSys = body.SystemInstruction.Parts[0].Text
		}
		capturedParts = nil
		if len(body.Contents) > 0 {
			capturedParts = body.Contents[0].Parts
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"<b>Recap</b>\nDecisions confirmed."}]}}]}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIKey:    "test_key",
		BaseURL:   srv.URL,
		NeonModel: "gemini-4-neon",
	})
	cli.SetHTTPClient(srv.Client())
	synth := NewSynthesizer(cli, "GhostTeam")

	// 1. With keyframes: attaches fileData image/jpeg parts with timestamp labels and visual prompt.
	_, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Architecture Sync",
		BotID:      "bot_kf_1",
		Transcript: "Alice: Let's review the architecture diagram.",
		Keyframes: []store.MeetingKeyframe{
			{GCSURI: "gs://demo-media/media/keyframes/bot_kf_1/frame_001.jpg", TimestampSec: 135, Label: "frame_001"},
			{GCSURI: "gs://demo-media/media/keyframes/bot_kf_1/frame_002.jpg", TimestampSec: 240, Label: "frame_002"},
		},
	}, 2000)
	if err != nil {
		t.Fatalf("SummarizeMeeting with keyframes: %v", err)
	}
	if !strings.Contains(capturedSys, "shared screens") || !strings.Contains(capturedSys, "speaker attribution") {
		t.Fatalf("expected visual prompt instructions in system prompt, got: %s", capturedSys)
	}
	fileDataCount := 0
	foundTimestamp := false
	for _, p := range capturedParts {
		if txt, ok := p["text"].(string); ok && strings.Contains(txt, "02:15") {
			foundTimestamp = true
		}
		if fd, ok := p["fileData"].(map[string]any); ok {
			if fd["mimeType"] != "image/jpeg" {
				t.Fatalf("expected mimeType image/jpeg, got %#v", fd["mimeType"])
			}
			fileDataCount++
		}
	}
	if fileDataCount != 2 || !foundTimestamp {
		t.Fatalf("expected 2 image/jpeg fileData parts and 02:15 timestamp label, got count=%d foundTS=%v parts=%+v", fileDataCount, foundTimestamp, capturedParts)
	}

	// 2. Without keyframes: omits fileData parts and visual instructions.
	_, err = synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Audio Only Sync",
		BotID:      "bot_kf_2",
		Transcript: "Bob: Quick check-in.",
	}, 2000)
	if err != nil {
		t.Fatalf("SummarizeMeeting without keyframes: %v", err)
	}
	for _, p := range capturedParts {
		if _, hasFD := p["fileData"]; hasFD {
			t.Fatalf("expected no fileData parts when keyframes are empty, got %+v", capturedParts)
		}
	}
	if strings.Contains(capturedSys, "Attached JPEG keyframes") {
		t.Fatalf("unexpected keyframe instruction when keyframes are empty: %s", capturedSys)
	}
}
