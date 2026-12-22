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
	type capturedReq struct {
		Contents []struct {
			Parts []struct {
				Text     string `json:"text,omitempty"`
				FileData *struct {
					MimeType string `json:"mimeType"`
					FileURI  string `json:"fileUri"`
				} `json:"fileData,omitempty"`
			} `json:"parts"`
		} `json:"contents"`
	}
	var calls []capturedReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode vertex req: %v", err)
		}
		calls = append(calls, req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"Meeting recap summary"}]}}]}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		VertexProject:  "acme-proj",
		VertexLocation: "global",
		NeonModel:      "gemini-4-neon",
		BaseURL:        srv.URL,
	})
	cli.SetHTTPClient(srv.Client())
	cli.SetTokenSource(staticTokenSource("tok_v"))
	synth := NewSynthesizer(cli, "")

	// 1) Without keyframes: zero fileData parts.
	if _, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Weekly Sync",
		BotID:      "bot_text_only",
		Transcript: "Alice: Let's ship v1.",
	}, 2000); err != nil {
		t.Fatalf("SummarizeMeeting without keyframes: %v", err)
	}

	// 2) With keyframes: attaches fileData (image/jpeg) parts with timestamp labels.
	if _, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Product Demo",
		BotID:      "bot_with_kf",
		Transcript: "Bob: Here is the new dashboard.",
		Keyframes: []store.VideoKeyframe{
			{GCSURI: "gs://acme-media/media/keyframes/bot_with_kf/frame_001.jpg", TimestampSec: 45, Label: "scene_change"},
			{GCSURI: "gs://acme-media/media/keyframes/bot_with_kf/frame_002.jpg", TimestampSec: 135, Label: "scene_change"},
		},
	}, 2000); err != nil {
		t.Fatalf("SummarizeMeeting with keyframes: %v", err)
	}

	if len(calls) != 2 {
		t.Fatalf("expected 2 Vertex calls, got %d", len(calls))
	}

	// Verify call 0 has no fileData parts.
	for _, p := range calls[0].Contents[0].Parts {
		if p.FileData != nil {
			t.Fatalf("expected no fileData parts when Keyframes empty, got %+v", p.FileData)
		}
	}

	// Verify call 1 has 2 image/jpeg fileData parts and timestamp labels.
	var fileURIs []string
	var foundTimestampLabel bool
	for _, p := range calls[1].Contents[0].Parts {
		if strings.Contains(p.Text, "02:15") {
			foundTimestampLabel = true
		}
		if p.FileData != nil {
			if p.FileData.MimeType != "image/jpeg" {
				t.Fatalf("expected mimeType image/jpeg, got %q", p.FileData.MimeType)
			}
			fileURIs = append(fileURIs, p.FileData.FileURI)
		}
	}
	if len(fileURIs) != 2 {
		t.Fatalf("expected 2 fileData parts, got %d (%v)", len(fileURIs), fileURIs)
	}
	if !foundTimestampLabel {
		t.Fatalf("expected timestamp label 02:15 in multimodal parts")
	}
}
