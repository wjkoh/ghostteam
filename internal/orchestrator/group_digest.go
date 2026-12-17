package orchestrator

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

// working memory, and compiles relevant updates into the Master Book with strictly zero unsolicited group replies.
func (o *Orchestrator) RunPassiveGroupDigestSweep(ctx context.Context, now time.Time) (int, int, error) {
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return 0, 0, err
	} else if paused {
		return 0, 0, policy.ErrSystemPaused
	}
	var afterRowID int64
	if rawCursor, ok, err := o.store.GetRuntimeValue(ctx, passiveGroupDigestCursorKey); err == nil && ok {
		if parsed, pErr := strconv.ParseInt(strings.TrimSpace(rawCursor), 10, 64); pErr == nil && parsed > 0 {
			afterRowID = parsed
		}
	}
	events, maxRowID, err := o.store.ListInboundGroupEventsAfterRowID(ctx, afterRowID, 200)
	if err != nil {
		return 0, 0, err
	}
	if len(events) == 0 {
		return 0, 0, nil
	}

	type groupBatch struct {
		chatID     int64
		roomName   string
		lines      []string
		speakers   []string
		speakerSet map[string]struct{}
		totalRunes int
		latestAt   time.Time
	}
	var order []int64
	batches := make(map[int64]*groupBatch)
	attachmentsProcessed := 0
	const maxAttachmentsPerSweep = 4
	const maxURLsPerRoom = 4
	fetchedURLsByRoom := make(map[int64]map[string]struct{})

	for _, ev := range events {
		var msg telegram.Message
		if uErr := json.Unmarshal([]byte(ev.PayloadJSON), &msg); uErr != nil {
			continue
		}
		if msg.From != nil && msg.From.IsBot {
			continue
		}
		// Direct replies to the bot's own messages in approval-gated groups are already compiled on arrival.
		if _, isApprovalGroup := o.wl.LookupApprovalGroup(ev.ChatID); isApprovalGroup &&
			msg.ReplyToMessage != nil && msg.ReplyToMessage.From != nil && msg.ReplyToMessage.From.IsBot {
			continue
		}
		text := strings.TrimSpace(msg.Text)
		if text == "" {
			text = strings.TrimSpace(msg.Caption)
		}
		hasAttachment := msg.Document != nil || len(msg.Photo) > 0 || msg.Voice != nil || msg.Audio != nil
		urls := extractMessageURLs(msg)
		if !hasAttachment && len(urls) == 0 && (text == "" || isTrivialGroupAck(text)) {
			continue
		}
		b, exists := batches[ev.ChatID]
		if !exists {
			roomName := strings.TrimSpace(msg.Chat.Title)
			if grp, ok := o.wl.LookupApprovalGroup(ev.ChatID); ok && grp.Name != "" {
				roomName = grp.Name
			} else if grp, ok := o.wl.LookupSilentGroup(ev.ChatID); ok && grp.Name != "" {
				roomName = grp.Name
			}
			if roomName == "" {
				roomName = fmt.Sprintf("Telegram Group %d", ev.ChatID)
			}
			b = &groupBatch{
				chatID:     ev.ChatID,
				roomName:   roomName,
				speakerSet: make(map[string]struct{}),
			}
			batches[ev.ChatID] = b
			order = append(order, ev.ChatID)
		}
		speaker := "Teammate"
		if msg.From != nil {
			if u, ok := o.lookupUser(ctx, msg.From.ID); ok && strings.TrimSpace(u.DisplayName) != "" {
				speaker = u.DisplayName
			} else if strings.TrimSpace(msg.From.FirstName) != "" {
				speaker = strings.TrimSpace(msg.From.FirstName)
			} else if strings.TrimSpace(msg.From.Username) != "" {
				speaker = "@" + strings.TrimSpace(msg.From.Username)
			}
		}
		if _, seen := b.speakerSet[speaker]; !seen {
			b.speakerSet[speaker] = struct{}{}
			b.speakers = append(b.speakers, speaker)
		}
		if text != "" && !isTrivialGroupAck(text) {
			b.lines = append(b.lines, fmt.Sprintf("[%s]: %s", speaker, text))
			b.totalRunes += len([]rune(text))
		} else if text != "" && (hasAttachment || len(urls) > 0) {
			b.lines = append(b.lines, fmt.Sprintf("[%s]: %s", speaker, text))
			b.totalRunes += len([]rune(text))
		}

		// Ingest group attachments (PDF, PNG/JPEG screenshots, Office docs, plain text, voice/audio).
		if hasAttachment && attachmentsProcessed < maxAttachmentsPerSweep {
			if note := o.ingestGroupAttachment(ctx, msg, text); note != "" {
				b.lines = append(b.lines, fmt.Sprintf("[%s attachment]: %s", speaker, note))
				b.totalRunes += len([]rune(note))
				attachmentsProcessed++
			}
		}

		// Fetch and read linked public web pages (both bare URLs and hidden Telegram text_link entities).
		if len(urls) > 0 && o.urlFetcher != nil {
			seenRoomURLs := fetchedURLsByRoom[ev.ChatID]
			if seenRoomURLs == nil {
				seenRoomURLs = make(map[string]struct{})
				fetchedURLsByRoom[ev.ChatID] = seenRoomURLs
			}
			for _, rawURL := range urls {
				if len(seenRoomURLs) >= maxURLsPerRoom {
					break
				}
				if _, dup := seenRoomURLs[rawURL]; dup || o.shouldSkipGroupURL(rawURL) {
					continue
				}
				seenRoomURLs[rawURL] = struct{}{}
				if pageText, fErr := o.urlFetcher.FetchURL(ctx, rawURL); fErr == nil && strings.TrimSpace(pageText) != "" {
					entry := fmt.Sprintf("Linked page (%s): %s", rawURL, truncateRunes(strings.TrimSpace(pageText), 1800))
					b.lines = append(b.lines, fmt.Sprintf("[%s link]: %s", speaker, entry))
					b.totalRunes += len([]rune(entry))
				} else {
					// Record hidden hyperlink URL even if behind login wall so the Compiler still sees the link.
					entry := fmt.Sprintf("Shared URL: %s", rawURL)
					b.lines = append(b.lines, fmt.Sprintf("[%s link]: %s", speaker, entry))
					b.totalRunes += len([]rune(entry))
				}
			}
		}
		if ev.CreatedAt.After(b.latestAt) {
			b.latestAt = ev.CreatedAt
		}
	}

	var primaryAdminID int64
	if admins := o.wl.AdminUsers(); len(admins) > 0 {
		primaryAdminID = admins[0].TelegramID
	}

	digested := 0
	compiledPatches := 0
	for _, chatID := range order {
		b := batches[chatID]
		if len(b.lines) == 0 || (b.totalRunes < 25 && len(b.lines) < 2) {
			continue
		}
		transcript := truncateRunes(strings.Join(b.lines, "\n"), 40000)
		sourceRef := fmt.Sprintf("chat:%d:rowid:%d", chatID, maxRowID)
		eventTime := b.latestAt
		if eventTime.IsZero() {
			eventTime = now
		}
		if _, nErr := o.store.CreatePrivateNote(ctx, store.PrivateNote{
			OwnerUserID: primaryAdminID,
			SourceKind:  "telegram_group_digest",
			SourceRef:   sourceRef,
			Sensitivity: "working_draft",
			Content:     fmt.Sprintf("[%s] %s", b.roomName, truncateRunes(transcript, 24000)),
		}); nErr != nil {
			o.log.Warn("failed to save passive group digest note", "chat_id", chatID, "err", nErr)
		}
		summary, cErr := o.CompileAndApplyWithMeta(ctx, CompileMeta{
			SourceKind:   "telegram_group_digest",
			SourceRef:    sourceRef,
			OwnerUserID:  primaryAdminID,
			Title:        "Telegram Group Discussion: " + b.roomName,
			RawContent:   transcript,
			EventTime:    eventTime,
			Participants: b.speakers,
		})
		if cErr != nil {
			o.log.Warn("passive group digest compile failed", "chat_id", chatID, "room", b.roomName, "err", cErr)
		} else {
			compiledPatches += summary.AutoPatched + summary.QueuedPatches
		}
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			ActorID:    primaryAdminID,
			EventType:  "passive_group_digest",
			BeforeText: b.roomName,
			AfterText:  fmt.Sprintf("messages=%d speakers=%d auto_patched=%d queued=%d", len(b.lines), len(b.speakers), summary.AutoPatched, summary.QueuedPatches),
			Decision:   "digested",
		})
		digested++
	}

	if maxRowID > afterRowID {
		_ = o.store.SetRuntimeValue(ctx, passiveGroupDigestCursorKey, strconv.FormatInt(maxRowID, 10))
	}
	return digested, compiledPatches, nil
}

func isTrivialGroupAck(text string) bool {
	trimmed := strings.TrimSpace(strings.ToLower(text))
	if trimmed == "" || strings.HasPrefix(trimmed, "/") {
		return true
	}
	if len([]rune(trimmed)) <= 8 {
		switch strings.Trim(trimmed, "!.?~ ") {
		case "hi", "hello", "hey", "ok", "okay", "yes", "no", "thx", "thanks", "ty", "got it", "noted", "lgtm", "nice", "good",
			"네", "넵", "네네", "알겠습니다", "감사합니다", "감사해요", "고맙습니다", "확인", "확인요", "좋아요", "오케이", "ㅇㅋ", "ㅋㅋ", "ㅋㅋㅋ", "ㅎㅎ", "ㅎㅎㅎ":
			return true
		}
	}
	return len([]rune(trimmed)) < 5
}

var reGroupURL = regexp.MustCompile(`https?://[^\s<>()\[\]"']+`)

func extractMessageURLs(msg telegram.Message) []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(raw string) {
		clean := strings.TrimRight(strings.TrimSpace(raw), ".,;:!?)]}>\"'")
		if clean == "" || (!strings.HasPrefix(clean, "http://") && !strings.HasPrefix(clean, "https://")) {
			return
		}
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	for _, ent := range msg.Entities {
		if ent.Type == "text_link" && ent.URL != "" {
			add(ent.URL)
		}
	}
	for _, ent := range msg.CaptionEntities {
		if ent.Type == "text_link" && ent.URL != "" {
			add(ent.URL)
		}
	}
	for _, m := range reGroupURL.FindAllString(msg.Text, -1) {
		add(m)
	}
	for _, m := range reGroupURL.FindAllString(msg.Caption, -1) {
		add(m)
	}
	return out
}

func (o *Orchestrator) shouldSkipGroupURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return true
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || host == "t.me" || host == "telegram.me" || host == "telegram.org" {
		return true
	}
	if o.wl != nil && strings.TrimSpace(o.wl.GhostbookURL) != "" {
		if bu, bErr := url.Parse(strings.TrimSpace(o.wl.GhostbookURL)); bErr == nil && strings.EqualFold(host, bu.Hostname()) {
			return true
		}
	}
	return false
}

func (o *Orchestrator) ingestGroupAttachment(ctx context.Context, msg telegram.Message, caption string) string {
	if o.voice == nil {
		return ""
	}
	var fileID, fileName, hintMime string
	var isAudioOrVoice bool
	switch {
	case msg.Document != nil && strings.TrimSpace(msg.Document.FileID) != "":
		fileID = msg.Document.FileID
		fileName = strings.TrimSpace(msg.Document.FileName)
		hintMime = strings.TrimSpace(msg.Document.MimeType)
	case len(msg.Photo) > 0:
		best := msg.Photo[len(msg.Photo)-1]
		fileID = best.FileID
		fileName = "photo.jpg"
		hintMime = "image/jpeg"
	case msg.Voice != nil && strings.TrimSpace(msg.Voice.FileID) != "":
		fileID = msg.Voice.FileID
		fileName = "voice.ogg"
		hintMime = strings.TrimSpace(msg.Voice.MimeType)
		if hintMime == "" {
			hintMime = "audio/ogg"
		}
		isAudioOrVoice = true
	case msg.Audio != nil && strings.TrimSpace(msg.Audio.FileID) != "":
		fileID = msg.Audio.FileID
		fileName = strings.TrimSpace(msg.Audio.FileName)
		if fileName == "" {
			fileName = "audio.mp3"
		}
		hintMime = strings.TrimSpace(msg.Audio.MimeType)
		if hintMime == "" {
			hintMime = "audio/mpeg"
		}
		isAudioOrVoice = true
	default:
		return ""
	}

	data, dlMime, err := o.voice.DownloadFile(ctx, fileID)
	if err != nil {
		o.log.Warn("passive group attachment download failed", "file", fileName, "err", err)
		if fileName != "" {
			return fmt.Sprintf("File shared (%s; download skipped: %v)", fileName, err)
		}
		return ""
	}
	mimeType := hintMime
	if mimeType == "" || mimeType == "application/octet-stream" {
		mimeType = strings.TrimSpace(dlMime)
	}
	if fileName == "" {
		fileName = "attachment"
	}

	ext := strings.ToLower(path.Ext(fileName))
	lowerMime := strings.ToLower(mimeType)

	// Plain text, Markdown, CSV, JSON documents can be read directly at $0 LLM cost.
	if ext == ".txt" || ext == ".md" || ext == ".csv" || ext == ".json" || strings.HasPrefix(lowerMime, "text/") || lowerMime == "application/json" {
		if utf8.Valid(data) {
			return fmt.Sprintf("Document (%s): %s", fileName, truncateRunes(strings.TrimSpace(string(data)), 3000))
		}
	}

	// OOXML Office files (.docx, .pptx, .xlsx) are extracted in pure Go without external binaries.
	if ext == ".docx" || ext == ".pptx" || ext == ".xlsx" ||
		strings.Contains(lowerMime, "wordprocessingml") ||
		strings.Contains(lowerMime, "presentationml") ||
		strings.Contains(lowerMime, "spreadsheetml") {
		if txt := extractOOXMLText(data); txt != "" {
			return fmt.Sprintf("Office file (%s): %s", fileName, truncateRunes(txt, 12000))
		}
	}

	// PDFs and images (PNG/JPEG/WebP) use multimodal Gemini extraction.
	if ext == ".pdf" || lowerMime == "application/pdf" || ext == ".png" || ext == ".jpg" || ext == ".jpeg" || ext == ".webp" || strings.HasPrefix(lowerMime, "image/") {
		if analyzer, ok := o.synth.(AttachmentAnalyzer); ok {
			if summary, aErr := analyzer.AnalyzeAttachment(ctx, data, mimeType, fileName, caption); aErr == nil && strings.TrimSpace(summary) != "" {
				limit := 3000
				if ext == ".pdf" || lowerMime == "application/pdf" {
					limit = 12000
				}
				return fmt.Sprintf("File (%s): %s", fileName, truncateRunes(strings.TrimSpace(summary), limit))
			} else if aErr != nil {
				o.log.Warn("multimodal attachment analysis failed", "file", fileName, "err", aErr)
			}
		}
	}

	// Voice notes and audio files are transcribed faithfully via Gemini multimodal audio.
	if isAudioOrVoice || ext == ".mp3" || ext == ".m4a" || ext == ".wav" || ext == ".ogg" || ext == ".oga" || (ext == "" && strings.HasPrefix(lowerMime, "audio/")) {
		if o.synth != nil {
			if tr, tErr := o.synth.TranscribeVoice(ctx, data, mimeType); tErr == nil && strings.TrimSpace(tr) != "" {
				return fmt.Sprintf("Audio (%s): %s", fileName, truncateRunes(strings.TrimSpace(tr), 2400))
			}
		}
		return fmt.Sprintf("Audio file shared (%s, %d bytes)", fileName, len(data))
	}

	return fmt.Sprintf("File shared (%s, %s, %d KB)", fileName, mimeType, (len(data)+1023)/1024)
}

// extractOOXMLText extracts readable text from .docx, .pptx, and .xlsx ZIP archives in pure Go.
func extractOOXMLText(data []byte) string {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return ""
	}
	var targets []*zip.File
	for _, f := range zr.File {
		name := strings.ToLower(f.Name)
		if name == "word/document.xml" ||
			(strings.HasPrefix(name, "ppt/slides/slide") && strings.HasSuffix(name, ".xml")) ||
			name == "xl/sharedstrings.xml" {
			targets = append(targets, f)
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].Name < targets[j].Name })
	var out strings.Builder
	for _, f := range targets {
		rc, oErr := f.Open()
		if oErr != nil {
			continue
		}
		dec := xml.NewDecoder(io.LimitReader(rc, 2<<20))
		for {
			tok, tErr := dec.Token()
			if tErr != nil {
				break
			}
			if cd, ok := tok.(xml.CharData); ok {
				chunk := strings.TrimSpace(string(cd))
				if chunk != "" {
					if out.Len() > 0 {
						out.WriteByte(' ')
					}
					out.WriteString(chunk)
					if out.Len() >= 16000 {
						break
					}
				}
			}
		}
		_ = rc.Close()
		if out.Len() >= 16000 {
			break
		}
	}
	return strings.TrimSpace(out.String())
}
