package vertex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/email"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
)

// Synthesizer implements orchestrator.Synthesizer using Gemini 4 Neon over keyless Vertex AI.
type Synthesizer struct {
	client  *Client
	bookURL string
}

// NewSynthesizer constructs a Gemini 4 Neon multimodal synthesizer for email summaries and voice transcription.
func NewSynthesizer(client *Client, bookURL string) *Synthesizer {
	return &Synthesizer{
		client:  client,
		bookURL: strings.TrimSpace(bookURL),
	}
}

// SummarizeEmail generates a concise 3-line summary bounded strictly by maxChars runes,
// passing the first PDF attachment inline to Gemini 4 Neon when present.
func (s *Synthesizer) SummarizeEmail(ctx context.Context, msg email.InboundEmail, maxChars int) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	if maxChars <= 0 {
		maxChars = 300
	}

	const maxInlinePDFBytes = 8 << 20
	var inlineMime string
	var inlineBytes []byte
	attNames := make([]string, 0, len(msg.Attachments))
	for _, a := range msg.Attachments {
		if name := strings.TrimSpace(a.Filename); name != "" {
			attNames = append(attNames, name)
		}
		if inlineMime == "" && strings.TrimSpace(a.Content) != "" &&
			(strings.Contains(strings.ToLower(a.ContentType), "application/pdf") ||
				strings.HasSuffix(strings.ToLower(strings.TrimSpace(a.Filename)), ".pdf")) {
			if decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(a.Content)); err == nil &&
				len(decoded) > 0 && len(decoded) <= maxInlinePDFBytes {
				inlineMime = "application/pdf"
				inlineBytes = decoded
			}
		}
	}

	sysPrompt := fmt.Sprintf(
		"Write a crisp 3-line summary numbered 1), 2), 3) in the same language as the email. "+
			"Keep the entire output strictly under %d characters. No markdown formatting, no filler.",
		maxChars,
	)
	var b strings.Builder
	fmt.Fprintf(&b, "Subject: %s\n", strings.TrimSpace(msg.Subject))
	if len(attNames) > 0 {
		fmt.Fprintf(&b, "Attachments: %s\n", strings.Join(attNames, ", "))
	}
	if s.bookURL != "" {
		fmt.Fprintf(&b, "Reference URL: %s\n", s.bookURL)
	}
	fmt.Fprintf(&b, "Body:\n%s", truncateRunes(strings.TrimSpace(msg.Text), 4000))

	out, err := s.client.Generate(ctx, s.client.cfg.NeonModel, sysPrompt, b.String(), inlineMime, inlineBytes, false)
	if err != nil {
		return "", err
	}
	return truncateRunes(strings.TrimSpace(out), maxChars), nil
}

// grounded strictly in live GhostBook search results, open /board gap tickets, and scheduled meetings.
func (s *Synthesizer) ReplyDM(ctx context.Context, req orchestrator.DMReplyRequest, maxChars int) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	if maxChars <= 0 {
		maxChars = 1200
	}
	sysPrompt := fmt.Sprintf(
		"You are an internal AI agent team replying to a teammate in Telegram DM. "+
			"Reply in the exact same language as the user message (Korean or English) with crisp, scannable formatting. "+
			"%s %s "+
			"Link directly to the exact related Master Book chapter page(s) (<MasterBookURL>/chapters/<slug>) found in the search context or tickets rather than the bare homepage whenever specific chapters apply. "+
			"Answer using ONLY the provided open gap tickets, scheduled meetings, and Master Book context. Never fabricate facts. "+
			"Keep the entire reply strictly under %d characters.",
		TelegramStyleRules,
		TelegramHTMLRules,
		maxChars,
	)
	var b strings.Builder
	if req.Honorific != "" {
		fmt.Fprintf(&b, "Teammate: %s (%s)\n", req.UserName, req.Honorific)
	} else if req.UserName != "" {
		fmt.Fprintf(&b, "Teammate: %s\n", req.UserName)
	}
	fmt.Fprintf(&b, "Message: %s\n\n", strings.TrimSpace(req.Message))
	if strings.TrimSpace(req.TicketsSummary) != "" {
		fmt.Fprintf(&b, "Tracked /board gaps:\n%s\n", req.TicketsSummary)
	}
	if strings.TrimSpace(req.MeetingsSummary) != "" {
		fmt.Fprintf(&b, "Scheduled meetings:\n%s\n", req.MeetingsSummary)
	}
	if strings.TrimSpace(req.GhostbookContext) != "" {
		fmt.Fprintf(&b, "Master Book context:\n%s\n", truncateRunes(req.GhostbookContext, 4500))
	}
	if req.GhostbookURL != "" {
		fmt.Fprintf(&b, "Master Book URL: %s\n", req.GhostbookURL)
	}

	out, err := s.client.Generate(ctx, s.client.cfg.NeonModel, sysPrompt, b.String(), "", nil, false)
	if err != nil {
		return "", err
	}
	return TruncateTelegramHTML(SanitizeTelegramStyle(out), maxChars), nil
}

// DraftOutreach writes a natural, polite, context-aware Telegram DM draft plus 3 tailored one-tap
// multiple-choice button options grounded in Master Book context, Scout findings, recent meetings, and admin feedback.
func (s *Synthesizer) DraftOutreach(ctx context.Context, req orchestrator.OutreachDraftRequest, maxChars int) (orchestrator.OutreachDraftResult, error) {
	if s.client == nil {
		return orchestrator.OutreachDraftResult{}, ErrNotConfigured
	}
	if maxChars <= 0 {
		maxChars = 200
	}
	var sysPrompt string
	if req.Purpose == "interest_share" {
		sysPrompt = fmt.Sprintf(
			"You are drafting a short, personalized proactive Telegram heads-up plus 3 fixed one-tap reply buttons from an internal AI project assistant to a teammate. "+
				"Match the recipient's natural working language. "+
				TelegramStyleRules+" "+
				"Rules: "+
				"1) Open warmly with their honorific and IMMEDIATELY include a customized, personalized rationale explaining specifically WHY this update matters to THEIR exact focus areas and work. "+
				"2) Summarize the concrete takeaway in 1 crisp sentence and include the share URL if provided. "+
				"3) NEVER include internal ticket codes, markdown asterisks, bullet lists, inline parentheses, single quotes, em dashes, middots, or robotic boilerplate. "+
				"4) Provide 3 short one-tap feedback buttons in `options` (each <= 20 chars, in the recipient's language). "+
				"5) Also return a concise 1-sentence `rationale` summarizing why this specific teammate was chosen for the admin review card. "+
				"6) Honor any past admin feedback or extra guidance strictly. "+
				"7) Keep `message` strictly under %d characters. "+
				"Respond ONLY with JSON: {\"message\": \"string\", \"rationale\": \"string\", \"options\": [\"opt1\", \"opt2\", \"opt3\"]}.",
			maxChars,
		)
	} else {
		sysPrompt = fmt.Sprintf(
			"You are drafting a short, natural, polite Telegram DM plus 3 fixed one-tap multiple-choice reply buttons from an internal AI project assistant to a teammate. "+
				"Match the exact language of the question. "+
				TelegramStyleRules+" "+
				"Rules: "+
				"1) Open warmly with their honorific. "+
				"2) Give brief context showing we already reviewed existing project notes, then ask ONE crisp, concrete question. "+
				"3) Mention they can tap one of the buttons below or leave a quick voice or text note. "+
				"4) NEVER include internal ticket codes, markdown asterisks, bullet lists, inline parentheses, single quotes, em dashes, middots, or robotic boilerplate. "+
				"5) Provide 3 concrete, mutually clear one-tap button labels in `options` (each <= 20 chars, in the same language). "+
				"6) EPISTEMIC HUMILITY: NEVER assume a meeting, call, or external milestone has already occurred unless the provided Master Book context or captured meeting transcripts explicitly confirm it happened with a date. "+
				"7) Honor any past admin feedback or extra guidance strictly. "+
				"8) Keep `message` strictly under %d characters. "+
				"Respond ONLY with JSON: {\"message\": \"string\", \"options\": [\"opt1\", \"opt2\", \"opt3\"]}.",
			maxChars,
		)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Recipient: %s (Honorific: %s, Role: %s)\n", req.RecipientName, req.Honorific, req.SeniorityNote)
	if len(req.RecipientInterests) > 0 {
		fmt.Fprintf(&b, "Recipient's configured focus areas / interests: %s\n", strings.Join(req.RecipientInterests, ", "))
	}
	if strings.TrimSpace(req.ShareLink) != "" {
		fmt.Fprintf(&b, "Share link URL: %s\n", strings.TrimSpace(req.ShareLink))
	}
	if strings.TrimSpace(req.CurrentTime) != "" {
		fmt.Fprintf(&b, "Current UTC time: %s\n", strings.TrimSpace(req.CurrentTime))
	}
	if strings.TrimSpace(req.UpcomingMeetings) != "" {
		fmt.Fprintf(&b, "Upcoming scheduled meetings (NOT yet finished):\n%s\n", req.UpcomingMeetings)
	}
	if strings.TrimSpace(req.TicketTitle) != "" {
		fmt.Fprintf(&b, "Topic: %s (chapter %s)\n", strings.TrimSpace(req.TicketTitle), strings.TrimSpace(req.Chapter))
	}
	fmt.Fprintf(&b, "Core question to confirm: %s\n", strings.TrimSpace(req.TicketQuestion))
	if strings.TrimSpace(req.GhostbookContext) != "" {
		fmt.Fprintf(&b, "\nExisting Master Book context:\n%s\n", truncateRunes(req.GhostbookContext, 2000))
	}
	if strings.TrimSpace(req.ScoutFindings) != "" {
		fmt.Fprintf(&b, "\nScout research findings:\n%s\n", truncateRunes(req.ScoutFindings, 1000))
	}
	if strings.TrimSpace(req.RecentMeetings) != "" {
		fmt.Fprintf(&b, "\nRecent meeting notes:\n%s\n", truncateRunes(req.RecentMeetings, 800))
	}
	if strings.TrimSpace(req.AdminFeedback) != "" {
		fmt.Fprintf(&b, "\nPast admin style feedback (follow strictly):\n%s\n", truncateRunes(req.AdminFeedback, 800))
	}
	if strings.TrimSpace(req.ExtraGuidance) != "" {
		fmt.Fprintf(&b, "\nSpecific guidance for this draft:\n%s\n", strings.TrimSpace(req.ExtraGuidance))
	}

	raw, err := s.client.Generate(ctx, s.client.cfg.NeonModel, sysPrompt, b.String(), "", nil, true)
	if err != nil {
		return orchestrator.OutreachDraftResult{}, err
	}
	var parsed orchestrator.OutreachDraftResult
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		// Graceful fallback if model returned plain text instead of JSON.
		return orchestrator.OutreachDraftResult{
			Message: TruncateTelegramHTML(SanitizeTelegramStyle(raw), maxChars),
		}, nil
	}
	parsed.Message = TruncateTelegramHTML(SanitizeTelegramStyle(parsed.Message), maxChars)
	cleanOpts := make([]string, 0, len(parsed.Options))
	for _, opt := range parsed.Options {
		if t := truncateRunes(strings.TrimSpace(opt), 32); t != "" {
			cleanOpts = append(cleanOpts, t)
		}
		if len(cleanOpts) >= 4 {
			break
		}
	}
	parsed.Options = cleanOpts
	return parsed, nil
}

// SummarizeMeeting generates a concise Telegram HTML recap of a completed meeting grounded in its
// speaker-attributed transcript, in-meeting chat messages, participants, and saved audio status.
func (s *Synthesizer) SummarizeMeeting(ctx context.Context, req orchestrator.MeetingSummaryRequest, maxChars int) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	if maxChars <= 0 {
		maxChars = 1200
	}
	sysPrompt := fmt.Sprintf(
		"You are an internal AI agent team sending a post-meeting recap to the pilot admin on Telegram. "+
			"Write in the primary language spoken in the meeting (Korean or English; bilingual if mixed). "+
			"%s %s "+
			"Cover clearly spaced sections for: "+
			"1) key decisions and takeaways, 2) action items with owners if mentioned, 3) any links or notes shared in meeting chat, and 4) confirmation that audio and transcript are archived. "+
			"Do NOT add a Master Book section or bare Master Book homepage link; specific updated Master Book pages and sections are attached after compilation. "+
			"Use ONLY facts from the provided transcript and chat log. Keep the entire recap strictly under %d characters.",
		TelegramStyleRules,
		TelegramHTMLRules,
		maxChars,
	)
	var b strings.Builder
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "Meeting " + req.BotID
	}
	fmt.Fprintf(&b, "Meeting: %s (bot_id=%s)\n", title, req.BotID)
	if len(req.Participants) > 0 {
		fmt.Fprintf(&b, "Participants: %s\n", strings.Join(req.Participants, ", "))
	}
	fmt.Fprintf(&b, "Audio MP3 archived on server: %v (%d KB)\n", req.AudioSaved, (req.AudioBytes+1023)/1024)
	if strings.TrimSpace(req.Transcript) != "" {
		fmt.Fprintf(&b, "\nTranscript:\n%s\n", truncateRunes(strings.TrimSpace(req.Transcript), 12000))
	}
	if len(req.ChatMessages) > 0 {
		b.WriteString("\nIn-meeting chat messages:\n")
		for _, c := range req.ChatMessages {
			fmt.Fprintf(&b, "- %s: %s\n", c.Sender, c.Text)
		}
	}

	var validKeyframes []struct {
		uri   string
		label string
		ts    float64
	}
	for _, kf := range req.VideoKeyframes {
		uri := strings.TrimSpace(kf.GCSURI)
		if uri == "" {
			continue
		}
		label := strings.TrimSpace(kf.Label)
		if label == "" {
			sec := int(kf.TimestampSec)
			if sec < 0 {
				sec = 0
			}
			label = fmt.Sprintf("%02d:%02d", sec/60, sec%60)
		}
		validKeyframes = append(validKeyframes, struct {
			uri   string
			label string
			ts    float64
		}{uri: uri, label: label, ts: kf.TimestampSec})
	}
	if len(validKeyframes) > 0 {
		sysPrompt += " When video keyframes are attached, extract concrete details visible on shared screens (UI architecture, slide figures, URLs, product screens) and cross-check camera views for speaker attribution, without hallucinating unreadable pixels."
		parts := make([]map[string]any, 0, 1+len(validKeyframes)*2)
		parts = append(parts, map[string]any{"text": b.String()})
		for _, kf := range validKeyframes {
			parts = append(parts,
				map[string]any{"text": fmt.Sprintf("[Video keyframe at %s (%.1fs)]", kf.label, kf.ts)},
				map[string]any{
					"fileData": map[string]any{
						"mimeType": "image/jpeg",
						"fileUri":  kf.uri,
					},
				},
			)
		}
		out, err := s.client.GenerateWithParts(ctx, s.client.cfg.NeonModel, sysPrompt, parts, false)
		if err != nil {
			return "", err
		}
		return TruncateTelegramHTML(SanitizeTelegramStyle(out), maxChars), nil
	}

	out, err := s.client.Generate(ctx, s.client.cfg.NeonModel, sysPrompt, b.String(), "", nil, false)
	if err != nil {
		return "", err
	}
	return TruncateTelegramHTML(SanitizeTelegramStyle(out), maxChars), nil
}

var _ orchestrator.GroupRecapRouter = (*Synthesizer)(nil)

// RouteGroupRecap chooses the single best approval-gated Telegram group (or chat_id=0 if private/test/unrelated)
// for a meeting recap or staging release, and drafts a clean group-ready Telegram HTML update plus routing rationale.
func (s *Synthesizer) RouteGroupRecap(ctx context.Context, req orchestrator.GroupRouteRequest, maxChars int) (orchestrator.GroupRouteResult, error) {
	if s.client == nil {
		return orchestrator.GroupRouteResult{}, ErrNotConfigured
	}
	if len(req.Groups) == 0 {
		return orchestrator.GroupRouteResult{}, nil
	}
	if maxChars <= 0 {
		maxChars = 3500
	}
	sysPrompt := fmt.Sprintf(
		"You are routing a meeting note or staging release update to the single most appropriate internal Telegram group chat. "+
			"Inspect the meeting title, participants, summary, and the candidate group chats (with their exact numeric chat_id and audience). "+
			"Rules: "+
			"1) Pick the single best candidate `chat_id` matching the scope and audience of this update. If this is a solo test call, private 1:1, or cross-team platform/tooling adoption demo that does NOT belong in any listed business project group, return `chat_id: 0`. "+
			"2) Write `rationale`: 1 crisp sentence explaining WHY this specific room fits (or why none fits). "+
			"3) Write `message`: a clean, highly scannable Telegram HTML recap for the whole group obeying these style and layout rules strictly: %s %s Match the meeting language; link directly to the specific related Master Book chapter page URL(s) provided, and omit the Master Book section if Share link URL is empty; aim for a soft visible length of roughly 500 to 900 Korean characters or 150 to 280 English words (HTML tags and URLs do not count toward visible length), staying within %d raw characters total. "+
			"4) Honor any extra admin guidance strictly. "+
			"Respond ONLY with JSON: {\"chat_id\": -123456, \"rationale\": \"string\", \"message\": \"string\"}.",
		TelegramStyleRules,
		TelegramHTMLRules,
		maxChars,
	)

	var b strings.Builder
	fmt.Fprintf(&b, "Source: %s\nTitle: %s\n", strings.TrimSpace(req.SourceKind), strings.TrimSpace(req.Title))
	if len(req.Participants) > 0 {
		fmt.Fprintf(&b, "Participants: %s\n", strings.Join(req.Participants, ", "))
	}
	if strings.TrimSpace(req.LinkURL) != "" {
		fmt.Fprintf(&b, "Share link URL: %s\n", strings.TrimSpace(req.LinkURL))
	}
	b.WriteString("\nCandidate Telegram groups (choose EXACT chat_id or 0 for none):\n")
	for _, g := range req.Groups {
		members := req.GroupMembers[g.ChatID]
		if len(members) > 0 {
			fmt.Fprintf(&b, "- chat_id=%d | name=%s | live_members=[%s] | audience=%s\n", g.ChatID, g.Name, strings.Join(members, ", "), g.Audience)
		} else {
			fmt.Fprintf(&b, "- chat_id=%d | name=%s | audience=%s\n", g.ChatID, g.Name, g.Audience)
		}
	}
	fmt.Fprintf(&b, "\nContent summary:\n%s\n", truncateRunes(strings.TrimSpace(req.Summary), 3200))
	if strings.TrimSpace(req.ExtraGuidance) != "" {
		fmt.Fprintf(&b, "\nAdmin guidance: %s\n", strings.TrimSpace(req.ExtraGuidance))
	}

	raw, err := s.client.Generate(ctx, s.client.cfg.NeonModel, sysPrompt, b.String(), "", nil, true)
	if err != nil {
		return orchestrator.GroupRouteResult{}, err
	}
	var parsed orchestrator.GroupRouteResult
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return orchestrator.GroupRouteResult{}, fmt.Errorf("vertex route group parse: %w", err)
	}
	parsed.Rationale = strings.TrimSpace(parsed.Rationale)
	parsed.Message = TruncateTelegramHTML(SanitizeTelegramStyle(parsed.Message), maxChars)
	return parsed, nil
}

// TranscribeMeetingAudio ingests the raw mixed meeting MP3 directly into Gemini 4 Neon
// (using inlineData for recordings <= 12 MiB and keyless GCS fileData URIs for longer calls or pre-sliced chunks)
// anchored by Recall's speaker-diarized draft and participant names for maximum Korean/English accuracy.
func (s *Synthesizer) TranscribeMeetingAudio(ctx context.Context, req orchestrator.MeetingAudioRequest) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	if len(req.AudioBytes) == 0 && strings.TrimSpace(req.AudioGCSURI) == "" {
		return "", errors.New("vertex: empty meeting audio payload")
	}
	mimeType := strings.TrimSpace(req.MimeType)
	if mimeType == "" {
		mimeType = "audio/mpeg"
	}

	var inlineBytes []byte
	fileURI := strings.TrimSpace(req.AudioGCSURI)
	if fileURI == "" {
		if len(req.AudioBytes) <= inlineAudioThresholdBytes {
			inlineBytes = req.AudioBytes
		} else {
			bucket := s.client.cfg.Normalized().MediaBucket
			if bucket == "" {
				return "", fmt.Errorf("vertex: meeting audio (%d bytes) exceeds 12 MiB inline limit and MEDIA_GCS_BUCKET is unset", len(req.AudioBytes))
			}
			objName := fmt.Sprintf("media/%s.mp3", strings.TrimSpace(req.BotID))
			u, err := s.client.UploadMediaToGCS(ctx, bucket, objName, mimeType, req.AudioBytes)
			if err != nil {
				return "", err
			}
			fileURI = u
		}
	}

	sysPrompt := "You are transcribing a real business meeting directly from its raw MP3 audio recording. " +
		"Treat the raw audio as the single source of truth for exact spoken words, mixed Korean/English terminology, company names, financial terms, and numbers. " +
		"Use the provided meeting title, participant list, Master Book table of contents (domain glossary), and Recall streaming draft ONLY to identify speaker names and proper-noun spelling. " +
		"Fix any streaming STT mishearings based on what is actually spoken in the audio. " +
		"Output ONLY a clean, faithful speaker-attributed transcript formatted as 'Speaker Name: utterance' lines in the exact spoken language(s), with no preamble or commentary."

	var b strings.Builder
	if strings.TrimSpace(req.Title) != "" {
		fmt.Fprintf(&b, "Meeting title: %s\n", strings.TrimSpace(req.Title))
	}
	if len(req.Participants) > 0 {
		fmt.Fprintf(&b, "Participants: %s\n", strings.Join(req.Participants, ", "))
	}
	if strings.TrimSpace(req.BookTOC) != "" {
		fmt.Fprintf(&b, "\nProject domain glossary (Master Book TOC):\n%s\n", truncateRunes(strings.TrimSpace(req.BookTOC), 1800))
	}
	if strings.TrimSpace(req.PriorContext) != "" {
		fmt.Fprintf(&b, "\nImmediately preceding audio slice transcript (continue speaker attribution seamlessly without repeating earlier lines):\n%s\n", truncateRunes(strings.TrimSpace(req.PriorContext), 1500))
	}
	if strings.TrimSpace(req.RecallTranscript) != "" {
		fmt.Fprintf(&b, "\nRecall streaming diarization draft (for speaker attribution reference only; trust the raw audio over any STT mistakes):\n%s\n", truncateRunes(strings.TrimSpace(req.RecallTranscript), 32000))
	}
	b.WriteString("\nProduce the accurate speaker-attributed transcript from the attached audio recording.")

	out, err := s.client.generateWithMedia(ctx, s.client.cfg.NeonModel, "LOW", sysPrompt, b.String(), mimeType, inlineBytes, fileURI, false)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// UploadMeetingAudio uploads a meeting MP3 to GCS and returns its gs:// URI for Cloud Run audio_slice fallback.
func (s *Synthesizer) UploadMeetingAudio(ctx context.Context, botID, mimeType string, data []byte) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	bucket := s.client.cfg.Normalized().MediaBucket
	if bucket == "" {
		return "", errors.New("vertex: MEDIA_GCS_BUCKET not configured")
	}
	objName := fmt.Sprintf("media/%s.mp3", strings.TrimSpace(botID))
	return s.client.UploadMediaToGCS(ctx, bucket, objName, mimeType, data)
}

// TranscribeVoice transcribes a Telegram voice note (e.g. 20-second Korean or English audio) using Gemini 4 Neon.
func (s *Synthesizer) TranscribeVoice(ctx context.Context, audio []byte, mimeType string) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	if len(audio) == 0 {
		return "", errors.New("vertex: empty audio payload")
	}
	mimeType = strings.TrimSpace(mimeType)
	if mimeType == "" {
		mimeType = "audio/ogg"
	}

	sysPrompt := "Transcribe the spoken audio faithfully in its original language (Korean or English). " +
		"Return only the plain transcript with no timestamps, prefixes, or commentary."
	out, err := s.client.Generate(ctx, s.client.cfg.NeonModel, sysPrompt, "Transcribe this voice note.", mimeType, audio, false)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

var _ orchestrator.AttachmentAnalyzer = (*Synthesizer)(nil)

// AnalyzeAttachment inspects a PDF, image/screenshot, or audio file shared in a Telegram group
// using Gemini 4 Neon multimodal (inlineData up to 12 MiB, or GCS fileData for larger files up to 20 MiB)
// and returns a dense, factual extraction grounded strictly in the file contents.
func (s *Synthesizer) AnalyzeAttachment(ctx context.Context, data []byte, mimeType, fileName, caption string) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	if len(data) == 0 {
		return "", errors.New("vertex: empty attachment payload")
	}
	mimeType = strings.TrimSpace(mimeType)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	isPDF := strings.Contains(strings.ToLower(mimeType), "application/pdf") ||
		strings.HasSuffix(strings.ToLower(strings.TrimSpace(fileName)), ".pdf")
	targetChars := 2400
	maxChars := 2500
	if isPDF {
		targetChars = 10000
		maxChars = 12000
	}
	sysPrompt := fmt.Sprintf(
		"You are extracting factual knowledge from an attachment shared in an internal team Telegram group. "+
			"Write a dense, structured, factual extraction in the document's primary language (Korean or English) capturing: "+
			"1) document title/type, author/organization, date, and any confidentiality markings (for example CONFIDENTIAL or INTERNAL ONLY), "+
			"2) exact key numbers, dates, percentages, fees, timelines, partner names, and decisions, "+
			"3) EVERY major section, table, or slide group from Slide 1 through the FINAL page or slide (never stop early or skip late roadmap, next-plan, or appendix slides; allocate compact coverage across the entire deck), "+
			"4) exact calendar years or quarters for any relative timing phrases (anchor phrases like 'this year', 'next year', or Korean '연내' explicitly to the slide column heading or document year so timing is never ambiguous), and "+
			"5) open questions, caveats/footnotes, or action items. "+
			"Never fabricate details not visible in the file. Keep strictly under %d characters.",
		targetChars,
	)
	userPrompt := fmt.Sprintf("File name: %s\nMessage caption: %s\n\nExtract the complete factual content across every page or slide of this attachment.", strings.TrimSpace(fileName), strings.TrimSpace(caption))

	var (
		out string
		err error
	)
	cfg := s.client.cfg.Normalized()
	bucket := cfg.MediaBucket
	if len(data) > inlineAudioThresholdBytes && bucket != "" {
		safeName := strings.NewReplacer("/", "_", "\\", "_", " ", "_").Replace(strings.TrimSpace(fileName))
		if safeName == "" {
			safeName = "attachment"
		}
		objName := fmt.Sprintf("attachments/%d-%s", time.Now().UTC().UnixNano(), safeName)
		gcsURI, upErr := s.client.UploadMediaToGCS(ctx, bucket, objName, mimeType, data)
		if upErr != nil {
			return "", fmt.Errorf("vertex: upload attachment to gcs: %w", upErr)
		}
		out, err = s.client.generateWithMedia(ctx, s.client.cfg.NeonModel, "MEDIUM", sysPrompt, userPrompt, mimeType, nil, gcsURI, false)
	} else if len(data) > inlineAudioThresholdBytes && cfg.APIKey != "" {
		fileURI, upErr := s.client.UploadMediaToGeminiFiles(ctx, fileName, mimeType, data)
		if upErr != nil {
			return "", fmt.Errorf("vertex: upload attachment to gemini files: %w", upErr)
		}
		out, err = s.client.generateWithMedia(ctx, s.client.cfg.NeonModel, "MEDIUM", sysPrompt, userPrompt, mimeType, nil, fileURI, false)
	} else {
		out, err = s.client.generateWithMedia(ctx, s.client.cfg.NeonModel, "MEDIUM", sysPrompt, userPrompt, mimeType, data, "", false)
	}
	if err != nil {
		return "", err
	}
	return truncateRunes(strings.TrimSpace(out), maxChars), nil
}

var _ orchestrator.QuarantineSanitizer = (*Synthesizer)(nil)

// SanitizeQuarantineTranscript extracts strictly sanitized, speaker-neutral project takeaways from a mixed
// spontaneous recording, stripping all executive quotes, personnel names, HR/compensation items, corporate
// restructuring details, and personal remarks so the resulting brief is safe for admin approval.
func (s *Synthesizer) SanitizeQuarantineTranscript(ctx context.Context, title, transcript string) (string, error) {
	if s.client == nil {
		return "", ErrNotConfigured
	}
	trimmed := strings.TrimSpace(transcript)
	if trimmed == "" {
		return "", nil
	}
	sysPrompt := "You are a strict confidentiality sanitizer extracting team-safe product and execution takeaways from an unscheduled recording. " +
		"RULES: " +
		"1) Output ONLY concise, factual, speaker-neutral section bullets covering product scope, architecture, regulatory constraints, GTM insights, and concrete next steps. " +
		"2) COMPLETELY OMIT all verbatim executive quotes, senior leadership names or initials, corporate restructuring, HR/recruiting/compensation remarks, unrelated business unit strategy, and personal or off-the-record comments. " +
		"3) Write in the recording's primary language (English or Korean). Never include speculation or confidential source attribution. " +
		"4) Apply Strunk & White prose standards: active voice, crisp 12-20 word sentences, omit needless words, ZERO inline parentheses (...), ZERO middots (·), ZERO em dashes (—), and ZERO Korean-English parenthetical glosses. Use flat bold section titles (**Section**) with blank lines between sections and concise single-level bullet lines (- Lead-in: factual point). " +
		"5) If no team-safe project takeaways remain after redaction, output literally: NONE. " +
		"Keep strictly under 1800 characters."
	userPrompt := fmt.Sprintf("Context label: %s\n\nRaw ephemeral transcript to sanitize:\n%s", strings.TrimSpace(title), truncateRunes(trimmed, 40000))
	out, err := s.client.Generate(ctx, s.client.cfg.NeonModel, sysPrompt, userPrompt, "", nil, false)
	if err != nil {
		return "", err
	}
	cleaned := strings.TrimSpace(out)
	if strings.EqualFold(cleaned, "NONE") {
		return "", nil
	}
	return truncateRunes(SanitizeTelegramStyle(cleaned), 1800), nil
}

// Compiler implements orchestrator.KnowledgeCompiler using Gemini 4 Neon at HIGH thinking level
