package vertex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/email"
	"github.com/wjkoh/ghostteam/internal/gcpauth"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

func TestMetadataTokenProviderCachingAndFailure(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing metadata header", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok_workload_id","expires_in":3600}`))
	}))
	defer metaSrv.Close()

	p := gcpauth.NewMetadataTokenProviderWithURL(metaSrv.URL, metaSrv.Client())
	tok1, err := p.Token(context.Background())
	if err != nil || tok1 != "tok_workload_id" {
		t.Fatalf("Token 1 failed: tok=%q err=%v", tok1, err)
	}
	tok2, err := p.Token(context.Background())
	if err != nil || tok2 != "tok_workload_id" {
		t.Fatalf("Token 2 failed: tok=%q err=%v", tok2, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 cached metadata fetch, got %d", calls.Load())
	}

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer failSrv.Close()
	failP := gcpauth.NewMetadataTokenProviderWithURL(failSrv.URL, failSrv.Client())
	if _, err := failP.Token(context.Background()); err == nil {
		t.Fatal("expected error when metadata server returns 503")
	}
}

func TestVertexDecisionGateAndSynthesizer(t *testing.T) {
	t.Parallel()

	var modelCalls atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modelCalls.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer tok_adc" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}

		switch {
		case strings.HasSuffix(r.URL.Path, "/decisions"):
			if body["model"] != "gemini-decision-2" {
				http.Error(w, "unexpected decision model", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if qs, ok := body["questions"].(map[string]any); ok {
				if _, hasRel := qs["high_relevance"]; hasRel {
					_, _ = w.Write([]byte(`{"answers":{"high_relevance":{"type":"noul","noul":0.91,"confidence":0.91}},"usage":{"total_output_tokens":0}}`))
					return
				}
			}
			_, _ = w.Write([]byte(`{"answers":{"custody_conflict":{"type":"noul","noul":0.04,"confidence":0.96},"advisory_conflict":{"type":"noul","noul":0.93,"confidence":0.93}},"usage":{"total_output_tokens":0}}`))
		case strings.Contains(r.URL.Path, "/models/gemini-4-neon:generateContent"):
			// Check whether inlineData is present (voice note), HIGH thinking (compiler), or text-only (email summary).
			rawBytes, _ := json.Marshal(body)
			w.Header().Set("Content-Type", "application/json")
			if gc, ok := body["generationConfig"].(map[string]any); ok {
				if tc, ok := gc["thinkingConfig"].(map[string]any); ok && tc["thinkingLevel"] == "HIGH" {
					_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"book_patches\":[{\"chapter\":\"04-rails\",\"risk\":\"low\",\"citation\":\"Meeting dec16\",\"new_text\":\"Direct wire confirmed.\",\"summary\":\"Record direct wire\"}],\"private_notes\":[{\"sensitivity\":\"working_draft\",\"chapter_hint\":\"04-rails\",\"content\":\"Early fee rumor\"}],\"new_goals\":[\"Confirm custody fee schedule\"]}"}]}}]}`))
					return
				}
				if gc["responseMimeType"] == "application/json" {
					_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"message\":\"Hi Bob, quick check on direct wire rules. Tap a choice below!\",\"options\":[\"Direct wire OK\",\"Pre-reg required\",\"Need to check\"]}"}]}}]}`))
					return
				}
			}
			if strings.Contains(string(rawBytes), `"fileData"`) {
				_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"Alice Smith: Confirmed direct wire from GCS audio."}]}}]}`))
				return
			}
			if strings.Contains(string(rawBytes), `"inlineData"`) {
				_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"internal thought","thought":true},{"text":"다음 주 화요일에 송금 절차 확정됩니다."}]}}]}`))
				return
			}
			longSummary := "1) Summary line one covering the forwarded regulatory note.\n2) Action item confirmed for settlement verification.\n3) Full record archived at https://book.example.com " + strings.Repeat("extra ", 60)
			resp, _ := json.Marshal(map[string]any{
				"candidates": []map[string]any{
					{"content": map[string]any{"parts": []map[string]any{{"text": longSummary}}}},
				},
			})
			_, _ = w.Write(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok_adc","expires_in":3600}`))
	}))
	defer metaSrv.Close()

	cli := NewClient(Config{
		VertexProject:  "acme-ai-project",
		VertexLocation: "global",
		BaseURL:        apiSrv.URL,
	})
	cli.SetHTTPClient(apiSrv.Client())
	cli.SetTokenSource(gcpauth.NewMetadataTokenProviderWithURL(metaSrv.URL, metaSrv.Client()))

	ctx := context.Background()
	gate := NewDecisionGate(cli)
	gate.SetInvariants([]config.DomainInvariant{
		{
			ID:             "custody_conflict",
			Name:           "zero-custody invariant",
			Rule:           "Platform must remain zero-custody direct-wire.",
			TriggerPhrases: []string{"custody required"},
		},
		{
			ID:   "advisory_conflict",
			Name: "non-advisory boundary",
			Rule: "Platform must not provide bespoke licensed investment advice.",
		},
	})

	// 1. Deterministic heuristic guardrail triggers without hitting upstream LLM.
	detCheck, err := gate.CheckContradiction(ctx, "04-rails", "custody required for this flow")
	if err != nil || !detCheck.Conflict {
		t.Fatalf("expected deterministic conflict, got check=%+v err=%v", detCheck, err)
	}
	if modelCalls.Load() != 0 {
		t.Fatalf("expected 0 model calls on deterministic conflict hit, got %d", modelCalls.Load())
	}

	// 2. Semantic conflict detected by Gemini Decision 2 over keyless Vertex AI.
	llmCheck, err := gate.CheckContradiction(ctx, "11-ux", "Let us start recommending bespoke funds directly to retail buyers.")
	if err != nil || !llmCheck.Conflict || !strings.Contains(llmCheck.Reason, "non-advisory") {
		t.Fatalf("expected Gemini Decision 2 conflict, got check=%+v err=%v", llmCheck, err)
	}

	// 2b. Interest relevance scoring via native Gemini Decision 2 returns calibrated noul score.
	relScore, err := gate.ScoreInterestRelevance(ctx, "Bob Jones", "Role: Operations & Settlement Lead", []string{"settlement rails", "staging releases"}, "Updated chapter 04-rails with direct wire rail confirmation.")
	if err != nil || relScore < 0.90 {
		t.Fatalf("expected high_relevance >= 0.90, got score=%.2f err=%v", relScore, err)
	}

	// 3. Gemini 4 Neon email summarization enforces maxChars rune ceiling.
	synth := NewSynthesizer(cli, "https://book.example.com")
	summary, err := synth.SummarizeEmail(ctx, email.InboundEmail{
		From:        "alice@example.com",
		Subject:     "Regulatory Note",
		Text:        "Attached review memo.",
		Attachments: []email.Attachment{{Filename: "memo.pdf"}},
	}, 200)
	if err != nil {
		t.Fatalf("SummarizeEmail: %v", err)
	}
	if utf8.RuneCountInString(summary) > 200 {
		t.Fatalf("summary exceeded 200 runes: len=%d", utf8.RuneCountInString(summary))
	}

	// 4. Gemini 4 Neon voice transcription skips thought parts and returns Korean transcript.
	transcript, err := synth.TranscribeVoice(ctx, []byte("OggS-audio-bytes"), "audio/ogg")
	if err != nil {
		t.Fatalf("TranscribeVoice: %v", err)
	}
	if transcript != "다음 주 화요일에 송금 절차 확정됩니다." {
		t.Fatalf("unexpected transcript: %q", transcript)
	}

	// 5. Empty audio fails fast without upstream call.
	if _, err := synth.TranscribeVoice(ctx, nil, "audio/ogg"); err == nil {
		t.Fatal("expected error for empty voice payload")
	}

	// 6. Grounded ReplyDM enforces maxChars ceiling.
	dmReply, err := synth.ReplyDM(ctx, orchestrator.DMReplyRequest{
		UserName:         "Alice Smith",
		Message:          "What is the current status?",
		TicketsSummary:   "- [T1-001] (open): Wiring rule",
		GhostbookContext: "Chapter 4 covers zero-custody rails.",
		GhostbookURL:     "https://book.example.com",
	}, 200)
	if err != nil || dmReply == "" || utf8.RuneCountInString(dmReply) > 200 {
		t.Fatalf("ReplyDM failed: reply=%q err=%v", dmReply, err)
	}

	// 7. Inline PDF attachment in SummarizeEmail passes multimodal inlineData.
	pdfSummary, err := synth.SummarizeEmail(ctx, email.InboundEmail{
		From:    "alice@example.com",
		Subject: "Term Sheet",
		Text:    "Attached.",
		Attachments: []email.Attachment{
			{
				Filename:    "memo.pdf",
				ContentType: "application/pdf",
				Content:     base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 sample")),
			},
		},
	}, 200)
	if err != nil || pdfSummary == "" {
		t.Fatalf("SummarizeEmail with inline PDF failed: %q err=%v", pdfSummary, err)
	}

	// 8. SummarizeMeeting generates bounded recap from transcript, chat, and audio state.
	mtgRecap, err := synth.SummarizeMeeting(ctx, orchestrator.MeetingSummaryRequest{
		Title:        "Weekly Sync",
		BotID:        "bot_123",
		Participants: []string{"Alice Smith"},
		Transcript:   "Alice Smith: Ready for launch.",
		AudioSaved:   true,
		AudioBytes:   4096,
		GhostbookURL: "https://book.example.com",
	}, 200)
	if err != nil || mtgRecap == "" || utf8.RuneCountInString(mtgRecap) > 200 {
		t.Fatalf("SummarizeMeeting failed: %q err=%v", mtgRecap, err)
	}

	// 9. Knowledge Compiler runs Gemini 4 Neon at HIGH thinking level and returns structured JSON.
	comp := NewCompiler(cli)
	cRes, err := comp.CompileKnowledge(ctx, orchestrator.CompileKnowledgeRequest{
		SourceKind: "meeting",
		SourceRef:  "bot_123",
		Title:      "Weekly Sync",
		RawContent: "Alice Smith: Direct wire confirmed.",
	})
	if err != nil || len(cRes.BookPatches) != 1 || cRes.BookPatches[0].Risk != "low" || len(cRes.PrivateNotes) != 1 || len(cRes.NewGoals) != 1 {
		t.Fatalf("CompileKnowledge failed: res=%+v err=%v", cRes, err)
	}

	// 10. DraftOutreach generates natural bounded message and 3 one-tap options without ticket tags.
	draft, err := synth.DraftOutreach(ctx, orchestrator.OutreachDraftRequest{
		RecipientName:  "Bob Jones",
		Honorific:      "Bob",
		TicketTitle:    "Wire Rules",
		TicketQuestion: "Can the bank wire directly?",
	}, 200)
	if err != nil || draft.Message == "" || utf8.RuneCountInString(draft.Message) > 200 || len(draft.Options) != 3 {
		t.Fatalf("DraftOutreach failed: %+v err=%v", draft, err)
	}

	// 11. TranscribeMeetingAudio uses inlineData for <= 12 MiB MP3s and GCS fileData for > 12 MiB MP3s.
	shortAudioTr, err := synth.TranscribeMeetingAudio(ctx, orchestrator.MeetingAudioRequest{
		BotID:            "bot_short",
		Title:            "Weekly Sync",
		Participants:     []string{"Alice Smith"},
		RecallTranscript: "Alice Smith: rough stt",
		AudioBytes:       []byte("ID3-short-mp3"),
		MimeType:         "audio/mpeg",
	})
	if err != nil || shortAudioTr == "" {
		t.Fatalf("TranscribeMeetingAudio short failed: %q err=%v", shortAudioTr, err)
	}

	var gcsUploaded string
	gcsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok_adc" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		gcsUploaded = r.URL.Path + "?" + r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"media/bot_long.mp3"}`))
	}))
	defer gcsSrv.Close()

	cliLong := NewClient(Config{
		VertexProject:  "acme-ai-project",
		VertexLocation: "global",
		MediaBucket:    "acme-backups",
		BaseURL:        apiSrv.URL,
		GCSBaseURL:     gcsSrv.URL,
	})
	cliLong.SetHTTPClient(apiSrv.Client())
	cliLong.SetTokenSource(gcpauth.NewMetadataTokenProviderWithURL(metaSrv.URL, metaSrv.Client()))
	synthLong := NewSynthesizer(cliLong, "https://book.example.com")

	largeMP3 := make([]byte, inlineAudioThresholdBytes+64)
	copy(largeMP3, "ID3-long-mp3")
	longAudioTr, err := synthLong.TranscribeMeetingAudio(ctx, orchestrator.MeetingAudioRequest{
		BotID:        "bot_long",
		Title:        "Long Call",
		Participants: []string{"Alice Smith"},
		AudioBytes:   largeMP3,
		MimeType:     "audio/mpeg",
	})
	if err != nil || !strings.Contains(longAudioTr, "GCS audio") {
		t.Fatalf("TranscribeMeetingAudio GCS fileData failed: %q err=%v", longAudioTr, err)
	}
	if !strings.Contains(gcsUploaded, "/upload/storage/v1/b/acme-backups/o") || !strings.Contains(gcsUploaded, "media%2Fbot_long.mp3") {
		t.Fatalf("unexpected GCS upload path: %q", gcsUploaded)
	}
}

func TestUnconfiguredClientFailsClosed(t *testing.T) {
	t.Parallel()
	cli := NewClient(Config{})
	if cli.Config().Enabled() {
		t.Fatal("empty config should not be enabled")
	}
	if _, err := cli.Generate(context.Background(), "", "", "hello", "", nil, false); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("expected ErrNotConfigured, got %v", err)
	}
}

func TestSanitizeTelegramStyle(t *testing.T) {
	t.Parallel()
	raw := "<b>Discovery Call (Acme)</b>\n• <b>요약:</b> 부동산·채권 — ‘핵심’ 딜 검토 (팀원 확인). Don't miss <a href=\"https://book.example.com/chapters/briefing-1#sec-1\">링크</a> https://book.example.com/chapters/a-b"
	got := SanitizeTelegramStyle(raw)
	for _, forbidden := range []string{"(", ")", "—", "·", "‘", "’"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("expected %q stripped from Telegram message, got: %q", forbidden, got)
		}
	}
	if !strings.Contains(got, "Don't miss") {
		t.Fatalf("expected English contraction preserved, got: %q", got)
	}
	if !strings.Contains(got, `<a href="https://book.example.com/chapters/briefing-1#sec-1">링크</a>`) || !strings.Contains(got, "https://book.example.com/chapters/a-b") {
		t.Fatalf("expected HTML tags and URLs preserved verbatim, got: %q", got)
	}
}

func FuzzSanitizeTelegramStyle(f *testing.F) {
	f.Add("<b>Acme Call</b> — 요약 (핵심) · ‘테스트’ https://example.com/a")
	f.Add("Plain text with 'single quotes' and <blockquote>• <a href=\"https://book.example.com/chapters/x\">Link</a></blockquote>")
	f.Fuzz(func(t *testing.T, input string) {
		out := SanitizeTelegramStyle(input)
		if !utf8.ValidString(input) {
			return
		}
		if !utf8.ValidString(out) {
			t.Fatalf("SanitizeTelegramStyle produced invalid UTF-8 from %q", input)
		}
	})
}

func TestTruncateTelegramHTMLPreservesBalancedTags(t *testing.T) {
	t.Parallel()
	raw := `<b>Acme Call Summary</b>` + "\n\n" +
		`<blockquote>• <a href="https://book.example.com/chapters/briefing-1">Briefing</a>` + "\n" +
		`• <a href="https://book.example.com/chapters/03-wedge#sec-1">Chapter 3</a></blockquote>`
	out := TruncateTelegramHTML(raw, 95)
	if utf8.RuneCountInString(out) > 95 {
		t.Fatalf("exceeded limit 95: len=%d out=%q", utf8.RuneCountInString(out), out)
	}
	if strings.Count(out, "<blockquote") != strings.Count(out, "</blockquote>") {
		t.Fatalf("unbalanced blockquote tags: %q", out)
	}
	if strings.Count(out, "<a ") != strings.Count(out, "</a>") {
		t.Fatalf("unbalanced anchor tags: %q", out)
	}
	if strings.Contains(out, "<a href=\"https://book.example.com/chapters/03") && !strings.Contains(out, "</a>") {
		t.Fatalf("split anchor tag mid-URL: %q", out)
	}
	// Unsupported tags like <script> must be escaped rather than emitted raw.
	escaped := TruncateTelegramHTML("Check <script>alert(1)</script> and <b>ok</b>", 120)
	if strings.Contains(escaped, "<script>") || !strings.Contains(escaped, "<b>ok</b>") {
		t.Fatalf("expected unsupported tag escaped and valid <b> preserved, got %q", escaped)
	}
}

func FuzzTruncateTelegramHTML(f *testing.F) {
	f.Add("<b>Title</b>\n<blockquote>• <a href=\"https://book.example.com/chapters/x\">Link</a></blockquote>", 64)
	f.Add("<i>Nested <b>bold and <code>code</code></i></b> < 10%", 40)
	f.Add("한글 요약 <b>중요</b> <a href=\"https://example.com\">링크</a>", 25)
	f.Add("<B >uppercase bold</B>", 64)
	f.Add("<A href=</a>", 64)
	f.Fuzz(func(t *testing.T, input string, limit int) {
		if !utf8.ValidString(input) {
			return
		}
		if limit < 0 {
			limit = 0
		}
		if limit > 4096 {
			limit = 4096
		}
		out := TruncateTelegramHTML(SanitizeTelegramStyle(input), limit)
		if !utf8.ValidString(out) {
			t.Fatalf("invalid UTF-8 output from %q", input)
		}
		if utf8.RuneCountInString(out) > limit {
			t.Fatalf("output exceeded limit %d: got %d (%q)", limit, utf8.RuneCountInString(out), out)
		}
		for _, tag := range []string{"b", "i", "code", "blockquote", "a"} {
			openTag := "<" + tag + ">"
			if tag == "a" {
				openTag = "<a "
			}
			closeTag := "</" + tag + ">"
			if strings.Count(out, openTag) != strings.Count(out, closeTag) {
				t.Fatalf("unbalanced <%s> tags in %q (from %q, limit=%d)", tag, out, input, limit)
			}
		}
	})
}

func TestVertexSelfImprovementPanelAndGroupRecapLiveRoster(t *testing.T) {
	var sawLiveMembers bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawBody, _ := json.Marshal(body)
		s := string(rawBody)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(s, "autonomous engineering discovery lead"):
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"proposals\":[{\"repo\":\"acme/demo-v0\",\"title\":\"Add wire banner\",\"problem_evidence\":\"Ch4 update\",\"proposed_change\":\"Show banner\",\"trigger_source\":\"Book commit\",\"risk\":\"low\"}]}"}]}}]}`))
		case strings.Contains(s, "Product Value reviewer evaluating a proposed autonomous PR BLIND"):
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"score\":0.92,\"verdict\":\"approve\",\"critique\":\"Clear gain\"}"}]}}]}`))
		case strings.Contains(s, "Architect and Security reviewer evaluating a proposed autonomous PR BLIND"):
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"score\":0.91,\"verdict\":\"approve\",\"critique\":\"Safe\"}"}]}}]}`))
		case strings.Contains(s, "Simplicity and ROI skeptic evaluating a proposed autonomous PR BLIND"):
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"score\":0.89,\"verdict\":\"approve\",\"critique\":\"Small diff\"}"}]}}]}`))
		case strings.Contains(s, "Strategic Alignment reviewer evaluating a proposed autonomous PR BLIND"):
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"score\":0.90,\"verdict\":\"approve\",\"critique\":\"Aligned\"}"}]}}]}`))
		case strings.Contains(s, "live_members=[Alice Smith, Bob Jones]"):
			sawLiveMembers = true
			richHTML := "<b>Acme Discovery Call Recap</b>\n<i>Dec 16, Alice and Bob</i>\n\n<b>Key Findings</b>\n" +
				strings.Repeat("Concrete product findings with 50~60% allocation details. ", 20) +
				"\n\n<b>Master Book Updates</b>\n<blockquote>• <a href=\"https://book.example.com/chapters/briefing-1\">Briefing</a>\n• <a href=\"https://book.example.com/chapters/04-rails#sec\">Chapter 4</a></blockquote>"
			inner, _ := json.Marshal(map[string]any{
				"chat_id":   -99020,
				"rationale": "Matches live members.",
				"message":   richHTML,
			})
			outer, _ := json.Marshal(map[string]any{
				"candidates": []any{map[string]any{
					"content": map[string]any{
						"parts": []any{map[string]any{"text": string(inner)}},
					},
				}},
			})
			_, _ = w.Write(outer)
		default:
			http.Error(w, "unexpected prompt", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})
	cli.SetHTTPClient(srv.Client())
	ctx := context.Background()

	comp := NewCompiler(cli)
	props, err := comp.DiscoverImprovements(ctx, orchestrator.SelfImproveDiscoveryRequest{
		AllowedRepos:    []string{"acme/demo-v0"},
		RecentBookDiffs: "- [abc] Updated Ch4",
	})
	if err != nil || len(props) != 1 || props[0].Repo != "acme/demo-v0" {
		t.Fatalf("DiscoverImprovements: props=%+v err=%v", props, err)
	}
	eval, err := comp.EvaluateProposal(ctx, props[0], "TOC")
	if err != nil || len(eval.Reviews) != 4 || eval.Reviews[0].Score < 0.9 {
		t.Fatalf("EvaluateProposal: eval=%+v err=%v", eval, err)
	}

	synth := NewSynthesizer(cli, "https://book.example.com")
	routed, err := synth.RouteGroupRecap(ctx, orchestrator.GroupRouteRequest{
		SourceKind:   "meeting_recap",
		Title:        "Acme Discovery Call",
		Participants: []string{"Alice Smith", "Bob Jones"},
		Summary:      "Detailed SFO findings",
		LinkURL:      "https://book.example.com/chapters/briefing-1",
		Groups: []config.GroupChat{
			{ChatID: -99020, Name: "SF Group", Mode: config.ModeApprovalGatedPost, Audience: "SF team"},
		},
		GroupMembers: map[int64][]string{
			-99020: {"Alice Smith", "Bob Jones"},
		},
	}, 3500)
	if err != nil {
		t.Fatalf("RouteGroupRecap: %v", err)
	}
	if !sawLiveMembers || routed.ChatID != -99020 || len(routed.Message) <= 1200 || !strings.Contains(routed.Message, "</blockquote>") {
		t.Fatalf("expected live_members prompt and >1200-char balanced HTML recap, saw=%v routed=%+v", sawLiveMembers, routed)
	}
}

func TestCompilerReferenceStubPromptsInPass1AndPass2(t *testing.T) {
	var seenPass1Stub, seenPass2Stub bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawBody, _ := json.Marshal(body)
		s := string(rawBody)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(s, "Reference Stub") && strings.Contains(s, "Knowledge Compiler") {
			seenPass1Stub = true
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"book_patches\":[{\"chapter\":\"07-backlog\",\"risk\":\"low\",\"citation\":\"Chat\",\"summary\":\"Reference Stub for external benchmark\",\"new_text\":\"Placeholder\"}],\"private_notes\":[{\"sensitivity\":\"working_draft\",\"chapter_hint\":\"07-backlog\",\"content\":\"Full breakdown\"}]}"}]}}]}`))
			return
		}
		if strings.Contains(s, "REFERENCE STUB SAFETY") {
			seenPass2Stub = true
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"old_text\":\"\",\"new_text\":\"| **Acme Advisor** | Sanitized summary | Placeholder; ask AI agent to expand on request. |\"}"}]}}]}`))
			return
		}
		http.Error(w, "missing reference stub instructions", http.StatusBadRequest)
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})
	cli.SetHTTPClient(srv.Client())
	comp := NewCompiler(cli)
	ctx := context.Background()

	res, err := comp.CompileKnowledge(ctx, orchestrator.CompileKnowledgeRequest{
		SourceKind: "telegram_group_digest",
		SourceRef:  "chat:-1",
		RawContent: "Shared confidential 66-page MFO reference deck for long-term future scope.",
	})
	if err != nil || !seenPass1Stub || len(res.BookPatches) != 1 {
		t.Fatalf("Pass-1 Reference Stub check failed: seen=%v res=%+v err=%v", seenPass1Stub, res, err)
	}
	patch, err := comp.DraftSurgicalPatch(ctx, orchestrator.EditorialDraftRequest{
		Slug:       "07-backlog",
		Title:      "External Benchmark",
		Summary:    "Reference Stub for external benchmark",
		RawContent: "Confidential client balance sheet $143,000",
	})
	if err != nil || !seenPass2Stub || !strings.Contains(patch.NewText, "ask AI agent to expand") {
		t.Fatalf("Pass-2 Reference Stub safety check failed: seen=%v patch=%+v err=%v", seenPass2Stub, patch, err)
	}
}

func TestAnalyzeAttachmentPDFWideBudgetAndFullDeckPrompt(t *testing.T) {
	pdfBody := strings.Repeat("Slide summary detail. ", 430) + "SLIDE_28_TRACK_B_MODULAR_CORE"
	overLimitPDF := strings.Repeat("X", 13500)
	imgBody := strings.Repeat("Y", 3200)

	var seenPDFPrompt, seenImgPrompt bool
	callIdx := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawBody, _ := json.Marshal(body)
		s := string(rawBody)
		w.Header().Set("Content-Type", "application/json")
		callIdx++
		switch callIdx {
		case 1:
			if strings.Contains(s, "10000 characters") &&
				strings.Contains(s, "FINAL page or slide") &&
				strings.Contains(s, "confidentiality markings") &&
				strings.Contains(s, "slide column heading") {
				seenPDFPrompt = true
			}
			resp, _ := json.Marshal(map[string]any{
				"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": pdfBody}}}}},
			})
			_, _ = w.Write(resp)
		case 2:
			resp, _ := json.Marshal(map[string]any{
				"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": overLimitPDF}}}}},
			})
			_, _ = w.Write(resp)
		case 3:
			if strings.Contains(s, "2400 characters") {
				seenImgPrompt = true
			}
			resp, _ := json.Marshal(map[string]any{
				"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": imgBody}}}}},
			})
			_, _ = w.Write(resp)
		default:
			http.Error(w, "unexpected call", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})
	cli.SetHTTPClient(srv.Client())
	synth := NewSynthesizer(cli, "https://book.example.com")
	ctx := context.Background()

	// 1. Multi-page PDF must keep late slides well beyond the old 2500-rune cap.
	gotPDF, err := synth.AnalyzeAttachment(ctx, []byte("%PDF-1.7 deck"), "application/pdf", "partner_29slides.pdf", "Partner deck")
	if err != nil {
		t.Fatalf("AnalyzeAttachment PDF: %v", err)
	}
	if !seenPDFPrompt {
		t.Fatalf("expected PDF prompt to require 10000-char full-deck extraction with date anchoring and confidentiality markings")
	}
	if !strings.Contains(gotPDF, "SLIDE_28_TRACK_B_MODULAR_CORE") || len([]rune(gotPDF)) < 9000 {
		t.Fatalf("multi-page PDF extraction was prematurely truncated: len=%d", len([]rune(gotPDF)))
	}

	// 2. Hard ceiling still caps runaway PDF extraction at 12000 runes.
	gotCapped, err := synth.AnalyzeAttachment(ctx, []byte("%PDF-1.7 huge"), "application/pdf", "huge.pdf", "")
	if err != nil {
		t.Fatalf("AnalyzeAttachment huge PDF: %v", err)
	}
	if len([]rune(gotCapped)) > 12000 {
		t.Fatalf("expected PDF cap <= 12000 runes, got %d", len([]rune(gotCapped)))
	}

	// 3. Single-image attachments stay compact (<= 2500 runes).
	gotImg, err := synth.AnalyzeAttachment(ctx, []byte("\x89PNG\r\n\x1a\n"), "image/png", "chart.png", "")
	if err != nil {
		t.Fatalf("AnalyzeAttachment PNG: %v", err)
	}
	if !seenImgPrompt || len([]rune(gotImg)) > 2500 {
		t.Fatalf("expected PNG cap <= 2500 runes with 2400-char prompt, seen=%v len=%d", seenImgPrompt, len([]rune(gotImg)))
	}
}

func TestDecisionGateThirdPartyCustodyScopingPrompt(t *testing.T) {
	var seenDecisionScope, seenFallbackScope bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawBody, _ := json.Marshal(body)
		s := string(rawBody)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/decisions") {
			if strings.Contains(s, "OUR OWN platform") && strings.Contains(s, "third-party partner bank") {
				seenDecisionScope = true
			}
			// Simulate model respecting scope: third-party bank briefing -> 0.08, own platform custody -> 0.91.
			p := 0.08
			if strings.Contains(s, "Our platform must hold client deposits") {
				p = 0.91
			}
			resp, _ := json.Marshal(map[string]any{
				"answers": map[string]any{
					"custody_conflict":  map[string]any{"type": "noul", "noul": p, "confidence": 0.95},
					"advisory_conflict": map[string]any{"type": "noul", "noul": 0.05, "confidence": 0.95},
				},
			})
			_, _ = w.Write(resp)
			return
		}
		if strings.Contains(s, "OUR OWN platform") && strings.Contains(s, "third-party partner bank") {
			seenFallbackScope = true
		}
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"conflict\":false,\"reason\":\"\"}"}]}}]}`))
	}))
	defer srv.Close()

	ctx := context.Background()

	// 1. Native gemini-decision-2 path with custom domain_invariants.
	decCli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL, DecisionModel: "gemini-decision-2"})
	decCli.SetHTTPClient(srv.Client())
	decGate := NewDecisionGate(decCli)
	decGate.SetInvariants([]config.DomainInvariant{
		{
			ID:   "custody_conflict",
			Name: "Zero-Custody Direct Wire",
			Rule: "Never require our own platform to take custody of client funds.",
		},
	})

	partnerCheck, err := decGate.CheckContradiction(ctx, "briefing-2026-12-17-partner-bank", "Acme Bank runs a licensed digital asset platform where Acme Custody provides custody for Acme Bank retail accounts.")
	if err != nil || partnerCheck.Conflict || !seenDecisionScope {
		t.Fatalf("third-party partner bank briefing must not trip zero-custody conflict: seen=%v check=%+v err=%v", seenDecisionScope, partnerCheck, err)
	}
	ownCheck, err := decGate.CheckContradiction(ctx, "04-rails", "Our platform must hold client deposits in an omnibus account before wiring.")
	if err != nil || !ownCheck.Conflict {
		t.Fatalf("own-platform custody proposal must still halt fail-closed: check=%+v err=%v", ownCheck, err)
	}

	// 2. Non-decision JSON fallback path.
	fbCli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL, DecisionModel: "gemini-4-neon"})
	fbCli.SetHTTPClient(srv.Client())
	fbGate := NewDecisionGate(fbCli)
	fbCheck, err := fbGate.CheckContradiction(ctx, "briefing-2026-12-17-partner-bank", "Acme Bank uses licensed custody.")
	if err != nil || fbCheck.Conflict || !seenFallbackScope {
		t.Fatalf("fallback gate must scope third-party partner bank descriptions: seen=%v check=%+v err=%v", seenFallbackScope, fbCheck, err)
	}
}

func TestCompilerEntityCasingAndDateAnchoringPrompts(t *testing.T) {
	var seenSurgicalRules, seenChapterRules, seenFactDateRule, seenEditorCasingRule bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawBody, _ := json.Marshal(body)
		s := string(rawBody)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(s, "Preserve exact established proper-noun spelling"):
			seenSurgicalRules = true
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"old_text\":\"Old\",\"new_text\":\"Alpha Nex plans 2027 launch.\"}"}]}}]}`))
		case strings.Contains(s, "established proper-noun casing") && strings.Contains(s, "explicit calendar years or quarters"):
			seenChapterRules = true
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"## Update\nAlpha Nex plans 2027 launch."}]}}]}`))
		case strings.Contains(s, "Fact and Confidentiality Auditor"):
			if strings.Contains(s, "flagging ambiguous relative timing phrases") {
				seenFactDateRule = true
			}
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"score\":0.92,\"verdict\":\"approve\",\"findings\":\"Dates anchored cleanly.\",\"fix_suggestions\":\"\"}"}]}}]}`))
		case strings.Contains(s, "Editor and Continuity Critic"):
			if strings.Contains(s, "consistent proper-noun spelling and casing") {
				seenEditorCasingRule = true
			}
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"score\":0.94,\"verdict\":\"approve\",\"findings\":\"Casing matches existing chapter.\",\"fix_suggestions\":\"\"}"}]}}]}`))
		default:
			http.Error(w, "missing expected rules", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})
	cli.SetHTTPClient(srv.Client())
	comp := NewCompiler(cli)
	ctx := context.Background()

	if _, err := comp.DraftSurgicalPatch(ctx, orchestrator.EditorialDraftRequest{
		Slug:            "briefing-2026-12-17-partner",
		ExistingChapter: "## 5. Roadmap\nAlpha Nex operates the retail hub.",
		RawContent:      "Slide 4 under 2027 column: regulator to announce rules this year; alphaNEX hub.",
	}); err != nil || !seenSurgicalRules {
		t.Fatalf("DraftSurgicalPatch missing casing/date anchoring rules: seen=%v err=%v", seenSurgicalRules, err)
	}
	if _, err := comp.DraftChapterMarkdown(ctx, orchestrator.EditorialDraftRequest{
		Mode:            "patch",
		Slug:            "briefing-2026-12-17-partner",
		ExistingChapter: "## 5. Roadmap\nAlpha Nex operates the retail hub.",
		RawContent:      "Slide 4 under 2027 column: regulator to announce rules this year.",
	}); err != nil || !seenChapterRules {
		t.Fatalf("DraftChapterMarkdown missing casing/date anchoring rules: seen=%v err=%v", seenChapterRules, err)
	}
	if _, err := comp.AuditBookDraft(ctx, orchestrator.BookAuditRequest{
		Mode:            "patch",
		Slug:            "briefing-2026-12-17-partner",
		ExistingChapter: "Alpha Nex operates the retail hub.",
		DraftMarkdown:   "Alpha Nex expects regulator rules in 2027.",
		RawContent:      "Slide 4 under 2027 column: regulator rules.",
	}); err != nil || !seenFactDateRule || !seenEditorCasingRule {
		t.Fatalf("AuditBookDraft missing date/casing audit rules: fact=%v editor=%v err=%v", seenFactDateRule, seenEditorCasingRule, err)
	}
}

func TestUploadMediaToGeminiFilesFallback(t *testing.T) {
	var sawAPIKey, sawMime string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/upload/v1beta/files" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		sawAPIKey = r.Header.Get("x-goog-api-key")
		sawMime = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"file":{"uri":"https://generativelanguage.googleapis.com/v1beta/files/abc123"}}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "gem-test-key", BaseURL: srv.URL})
	cli.SetHTTPClient(srv.Client())
	uri, err := cli.UploadMediaToGeminiFiles(context.Background(), "meeting.mp3", "audio/mpeg", []byte("fake-mp3"))
	if err != nil {
		t.Fatalf("UploadMediaToGeminiFiles: %v", err)
	}
	if sawAPIKey != "gem-test-key" || sawMime != "audio/mpeg" || !strings.HasSuffix(uri, "/files/abc123") {
		t.Fatalf("unexpected upload metadata: key=%q mime=%q uri=%q", sawAPIKey, sawMime, uri)
	}
}

func TestCompilerEnforcesSingleOwnerDistillationTicketBanAnd36KWindow(t *testing.T) {
	var seenSingleOwner, seenTicketBanCompile, seenRelatedContext, seenTicketBanSurgical, seenPast18K bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s := string(raw)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(s, "Knowledge Compiler and Master Book Guardian"):
			if strings.Contains(s, "single-owner canonical distillation") {
				seenSingleOwner = true
			}
			if strings.Contains(s, "NEVER expose internal ticket or task IDs") {
				seenTicketBanCompile = true
			}
			if strings.Contains(s, "Related Master Book Context") && strings.Contains(s, "Directory: Alice Smith") {
				seenRelatedContext = true
			}
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"new_chapters\":[],\"book_patches\":[],\"private_notes\":[],\"opinion_conflicts\":[],\"resolved_tickets\":[],\"promoted_tasks\":[],\"new_goals\":[]}"}]}}]}`))
		case strings.Contains(s, "senior technical editor integrating newly verified field evidence"):
			if strings.Contains(s, "NEVER expose internal ticket or task IDs") {
				seenTicketBanSurgical = true
			}
			if strings.Contains(s, "SECTION_FOUR_TAIL_MARKER") {
				seenPast18K = true
			}
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"old_text\":\"SECTION_FOUR_TAIL_MARKER\",\"new_text\":\"SECTION_FOUR_UPDATED\"}"}]}}]}`))
		default:
			http.Error(w, "unexpected prompt", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})
	cli.SetHTTPClient(srv.Client())
	comp := NewCompiler(cli)
	ctx := context.Background()

	if _, err := comp.CompileKnowledge(ctx, orchestrator.CompileKnowledgeRequest{
		SourceKind:         "meeting_transcript",
		SourceRef:          "mtg-1",
		Title:              "Partner sync",
		RelatedBookContext: "Canonical Team & Partner Directory: Alice Smith",
		RawContent:         "Alice shared Q1 2027 launch details.",
	}); err != nil || !seenSingleOwner || !seenTicketBanCompile || !seenRelatedContext {
		t.Fatalf("CompileKnowledge missing rules: singleOwner=%v ticketBan=%v related=%v err=%v", seenSingleOwner, seenTicketBanCompile, seenRelatedContext, err)
	}

	longExisting := strings.Repeat("Acme chapter prose line with verified metrics. ", 450) + "SECTION_FOUR_TAIL_MARKER"
	if len(longExisting) < 20000 {
		t.Fatalf("expected longExisting > 20000 chars, got %d", len(longExisting))
	}
	if _, err := comp.DraftSurgicalPatch(ctx, orchestrator.EditorialDraftRequest{
		Slug:            "appendix-c-partner-rails",
		ExistingChapter: longExisting,
		RawContent:      "Update tail marker.",
	}); err != nil || !seenTicketBanSurgical || !seenPast18K {
		t.Fatalf("DraftSurgicalPatch missing ticket ban or 36K window: ticketBan=%v past18K=%v err=%v", seenTicketBanSurgical, seenPast18K, err)
	}
}

func TestSummarizeMeetingOmitsBareMasterBookHomepageURL(t *testing.T) {
	t.Parallel()

	var capturedBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		capturedBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"<b>Weekly Sync</b>\n• Confirmed timeline."}]}}]}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})
	cli.SetHTTPClient(srv.Client())
	synth := NewSynthesizer(cli, "https://book.example.com")

	out, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:        "Weekly Sync",
		BotID:        "bot_summary_1",
		Participants: []string{"Alice Smith"},
		Transcript:   "Alice Smith: Timeline confirmed.",
		AudioSaved:   true,
		AudioBytes:   2048,
		GhostbookURL: "https://book.example.com",
	}, 800)
	if err != nil || out == "" {
		t.Fatalf("SummarizeMeeting failed: out=%q err=%v", out, err)
	}
	if strings.Contains(capturedBody, "Master Book URL: https://book.example.com") {
		t.Fatalf("expected SummarizeMeeting prompt to omit bare Master Book homepage URL, got %q", capturedBody)
	}
	if !strings.Contains(capturedBody, "Do NOT add a Master Book section or bare Master Book homepage link") {
		t.Fatalf("expected SummarizeMeeting system prompt to forbid bare homepage link, got %q", capturedBody)
	}
}

func TestSummarizeMeetingAttachesKeyframesAndOmitsWhenEmpty(t *testing.T) {
	var capturedBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		capturedBodies = append(capturedBodies, string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"<b>Demo Recap</b>\nShared architecture slide."}]}}]}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{APIKey: "test-key", BaseURL: srv.URL})
	cli.SetHTTPClient(srv.Client())
	synth := NewSynthesizer(cli, "")

	// 1. With keyframes: must attach fileData image/jpeg parts with timestamps.
	if _, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:        "Product Demo",
		BotID:        "bot_kf_1",
		Participants: []string{"Alice", "Bob"},
		Transcript:   "Alice: Look at this dashboard.",
		Keyframes: []orchestrator.VideoKeyframe{
			{GCSURI: "gs://acme-media/media/keyframes/bot_kf_1/frame_001.jpg", TimestampSec: 65, Label: "keyframe_001_01m05s"},
			{GCSURI: "gs://acme-media/media/keyframes/bot_kf_1/frame_002.jpg", TimestampSec: 182, Label: "keyframe_002_03m02s"},
		},
	}, 800); err != nil {
		t.Fatalf("SummarizeMeeting with keyframes: %v", err)
	}

	// 2. Without keyframes: must omit fileData parts.
	if _, err := synth.SummarizeMeeting(context.Background(), orchestrator.MeetingSummaryRequest{
		Title:      "Audio Only Sync",
		BotID:      "bot_kf_2",
		Transcript: "Bob: Quick check-in.",
	}, 800); err != nil {
		t.Fatalf("SummarizeMeeting without keyframes: %v", err)
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(capturedBodies))
	}
	if !strings.Contains(capturedBodies[0], `"mimeType":"image/jpeg"`) ||
		!strings.Contains(capturedBodies[0], `gs://acme-media/media/keyframes/bot_kf_1/frame_001.jpg`) ||
		!strings.Contains(capturedBodies[0], `01:05`) ||
		!strings.Contains(capturedBodies[0], `without hallucinating unreadable pixels`) {
		t.Fatalf("expected multimodal keyframe fileData and instructions in request 0, got %s", capturedBodies[0])
	}
	if strings.Contains(capturedBodies[1], `"fileData"`) || strings.Contains(capturedBodies[1], `image/jpeg`) {
		t.Fatalf("expected no fileData parts when Keyframes is empty, got %s", capturedBodies[1])
	}
}
