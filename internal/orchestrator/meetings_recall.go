package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/wjkoh/ghostteam/internal/calendar"
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/recall"
	"github.com/wjkoh/ghostteam/internal/store"
)

func (o *Orchestrator) ScheduleUpcomingRecurringBots(ctx context.Context, now time.Time, horizon time.Duration) (int, error) {
	if o.recall == nil {
		return 0, nil
	}
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return 0, err
	} else if paused {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if horizon <= 0 {
		horizon = 48 * time.Hour
	}

	series, err := o.store.ListRecurringMeetings(ctx)
	if err != nil {
		return 0, err
	}
	scheduled := 0
	from := now.Add(2 * time.Minute)
	to := now.Add(horizon)

	for _, master := range series {
		if strings.TrimSpace(master.RawICS) == "" || strings.TrimSpace(master.MeetingURL) == "" {
			continue
		}
		ev, err := calendar.ParseICS(master.RawICS)
		if err != nil {
			continue
		}
		if ev.MeetingURL == "" {
			ev.MeetingURL = master.MeetingURL
		}
		for _, occ := range ev.ExpandOccurrences(from, to) {
			occKey := occ.InstanceKey()
			if existing, err := o.store.GetMeeting(ctx, occKey); err == nil {
				if existing.Status == "cancelled" || existing.Status == "scheduled" || existing.Status == "pending_approval" {
					continue
				}
			}
			joinAt := occ.StartUTC.UTC().Add(-1 * time.Minute)
			bot, err := o.recall.CreateBot(ctx, recall.BotRequest{
				MeetingURL:   ev.MeetingURL,
				JoinAt:       &joinAt,
				CaptureVideo: o.wl.EnableMeetingVideoScreenshots,
				Metadata: map[string]string{
					"team_id":     o.wl.TeamID,
					"meeting_uid": occKey,
					"organizer":   master.OrganizerEmail,
				},
			})
			if err != nil {
				o.log.Warn("recurring recall schedule failed", "uid", occKey, "err", err)
				continue
			}
			_ = o.store.UpsertMeeting(ctx, store.Meeting{
				UID:            occKey,
				Sequence:       occ.Sequence,
				Method:         calendar.MethodRequest,
				Summary:        occ.Summary,
				OrganizerEmail: master.OrganizerEmail,
				Attendees:      occ.Attendees,
				Location:       occ.Location,
				MeetingURL:     ev.MeetingURL,
				StartUTC:       occ.StartUTC,
				EndUTC:         occ.EndUTC,
				Status:         "scheduled",
				RSVPStatus:     calendar.PartStatAccepted,
				BotID:          bot.ID,
			})
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				EventType: "meeting_bot_scheduled",
				AfterText: fmt.Sprintf("bot_id=%s uid=%s url=%s join_at=%s", bot.ID, occKey, ev.MeetingURL, joinAt.Format(time.RFC3339)),
				Decision:  "scheduled",
			})
			scheduled++
		}
	}
	return scheduled, nil
}

func (o *Orchestrator) HandleRecallWebhook(ctx context.Context, ev recall.WebhookEvent) error {
	_, _ = o.store.RecordEvent(ctx, store.Event{
		Channel:     "recall",
		Direction:   "inbound",
		PayloadJSON: ev.RawPayload,
	})
	if strings.TrimSpace(ev.BotID) == "" {
		return nil
	}
	botLockAny, _ := o.botLocks.LoadOrStore(ev.BotID, &sync.Mutex{})
	botLock := botLockAny.(*sync.Mutex)
	botLock.Lock()
	defer botLock.Unlock()

	meetingUID := ""
	if ev.Metadata != nil {
		meetingUID = strings.TrimSpace(ev.Metadata["meeting_uid"])
	}
	title := ""
	if meetingUID != "" {
		if mtg, err := o.store.GetMeeting(ctx, meetingUID); err == nil && strings.TrimSpace(mtg.Summary) != "" {
			title = strings.TrimSpace(mtg.Summary)
		}
	}

	existingArt, _ := o.store.GetMeetingArtifact(ctx, ev.BotID)
	audioPath := existingArt.AudioPath
	audioBytes := existingArt.AudioBytes

	if ev.AudioURL != "" && audioPath == "" && o.mediaDir != "" && o.recall != nil && isSafeMediaToken(ev.BotID) {
		if mp3, err := o.recall.DownloadMedia(ctx, ev.AudioURL, 128<<20); err == nil && len(mp3) > 0 {
			if savedPath, wErr := saveMediaAtomic(o.mediaDir, ev.BotID+".mp3", mp3); wErr == nil {
				audioPath = savedPath
				audioBytes = int64(len(mp3))
				o.log.Info("saved meeting mixed audio mp3", "bot_id", ev.BotID, "bytes", audioBytes)
			} else {
				o.log.Warn("failed to persist meeting audio mp3", "bot_id", ev.BotID, "err", wErr)
			}
		} else if err != nil {
			o.log.Warn("failed to download meeting audio mp3", "bot_id", ev.BotID, "err", err)
		}
	}

	storeChats := make([]store.MeetingChatMessage, 0, len(ev.ChatMessages))
	for _, c := range ev.ChatMessages {
		storeChats = append(storeChats, store.MeetingChatMessage{
			Sender:    c.Sender,
			Text:      c.Text,
			To:        c.To,
			Timestamp: c.Timestamp,
		})
	}

	inboundTranscript := strings.TrimSpace(ev.Transcript)
	if existingArt.AudioTranscribedAt != "" {
		inboundTranscript = ""
	}
	art, err := o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:        ev.BotID,
		MeetingUID:   meetingUID,
		Title:        title,
		Transcript:   inboundTranscript,
		ChatMessages: storeChats,
		Participants: ev.Participants,
		AudioURL:     ev.AudioURL,
		AudioPath:    audioPath,
		AudioBytes:   audioBytes,
		LastEvent:    ev.Event,
	})
	if err != nil {
		return err
	}

	if ev.AudioURL != "" || len(storeChats) > 0 || strings.TrimSpace(ev.Transcript) != "" {
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			EventType:  "meeting_media_captured",
			BeforeText: fmt.Sprintf("bot_id=%s event=%s", ev.BotID, ev.Event),
			AfterText:  fmt.Sprintf("audio_url=%v audio_saved=%v audio_bytes=%d transcript_chars=%d chat_msgs=%d participants=%d", art.AudioURL != "", art.AudioPath != "", art.AudioBytes, len(art.Transcript), len(art.ChatMessages), len(art.Participants)),
			Decision:   "captured",
		})
	}

	// Direct multimodal MP3 audio ingestion via Gemini 4 Neon (highest accuracy for Korean/English jargon).
	// Wait until Recall's speaker draft is present OR recording.done/bot.done arrives so speaker names anchor cleanly.
	if art.AudioPath != "" && art.AudioTranscribedAt == "" &&
		(strings.TrimSpace(art.Transcript) != "" || ev.Event == "recording.done" || ev.Event == "bot.done") {
		if audioLLM, ok := o.synth.(MeetingAudioTranscriber); ok {
			if mp3Bytes, rErr := os.ReadFile(art.AudioPath); rErr == nil && len(mp3Bytes) > 0 {
				var toc string
				if book := o.bookForScout(); book != nil {
					if t, tErr := book.TableOfContents(ctx); tErr == nil {
						toc = truncateRunes(extractCompactTOC(t), 4000)
						if dir := o.readDirectorySnippet(ctx, t, 2500); dir != "" {
							toc = strings.TrimSpace(toc + "\n\nCanonical Team & Partner Name Spellings:\n" + dir)
						}
					}
				}
				req := MeetingAudioRequest{
					BotID:            art.BotID,
					Title:            art.Title,
					Participants:     art.Participants,
					RecallTranscript: art.Transcript,
					BookTOC:          toc,
					AudioPath:        art.AudioPath,
					AudioBytes:       mp3Bytes,
					MimeType:         "audio/mpeg",
				}
				var refined string
				var aErr error
				// Calls > 64 MiB (~75 min) go straight to 20-minute ffmpeg slicing via Cloud Run; shorter calls try single-shot first with automatic slice fallback on error.
				const autoSliceThresholdBytes = 64 << 20
				if len(mp3Bytes) > autoSliceThresholdBytes {
					refined, aErr = o.transcribeViaCloudRunSlices(ctx, audioLLM, req)
					if aErr != nil {
						refined, aErr = audioLLM.TranscribeMeetingAudio(ctx, req)
					}
				} else {
					refined, aErr = audioLLM.TranscribeMeetingAudio(ctx, req)
					if aErr != nil {
						if sliced, sErr := o.transcribeViaCloudRunSlices(ctx, audioLLM, req); sErr == nil && strings.TrimSpace(sliced) != "" {
							refined, aErr = sliced, nil
						}
					}
				}
				if aErr == nil && strings.TrimSpace(refined) != "" {
					art, _ = o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
						BotID:              ev.BotID,
						Transcript:         strings.TrimSpace(refined),
						AudioTranscribedAt: time.Now().UTC().Format(time.RFC3339),
					})
					_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
						EventType:  "meeting_audio_llm_transcribed",
						BeforeText: fmt.Sprintf("bot_id=%s audio_bytes=%d", ev.BotID, len(mp3Bytes)),
						AfterText:  fmt.Sprintf("transcript_chars=%d", len(art.Transcript)),
						Decision:   "transcribed_from_audio",
					})
					o.log.Info("transcribed meeting mp3 directly with multimodal llm", "bot_id", ev.BotID, "audio_bytes", len(mp3Bytes), "transcript_chars", len(art.Transcript))
				} else if aErr != nil {
					o.log.Warn("multimodal meeting audio transcription fallback to recall transcript", "bot_id", ev.BotID, "err", aErr)
				}
			}
		}
	}

	// Run invariant contradiction gate once we have transcript or chat text.
	combinedText := buildArtifactGateText(art)
	if combinedText != "" && !art.ConflictChecked {
		check, err := o.gate.CheckContradiction(ctx, "", combinedText)
		if err != nil {
			return err
		}
		art, _ = o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
			BotID:           ev.BotID,
			ConflictChecked: true,
		})
		if check.Conflict {
			label := art.Title
			if label == "" {
				label = "Meeting Transcript (" + ev.BotID + ")"
			}
			return o.escalateConflict(ctx, config.User{DisplayName: label}, "", combinedText, check.Reason)
		}
	}

	// Optional opt-in video keyframe extraction via ephemeral Cloud Run worker (never downloads MP4 onto the VM).
	keyframesNewlyExtracted := false
	if o.wl.EnableMeetingVideoScreenshots &&
		strings.TrimSpace(ev.VideoURL) != "" &&
		len(art.Keyframes) == 0 &&
		art.Visibility != "uploader_only" &&
		o.cloudrun != nil {
		if waiter, okWait := o.cloudrun.(CloudRunResultWaiter); okWait && strings.TrimSpace(waiter.ResultBucket()) != "" {
			if _, already := o.videoKeyframesDone.LoadOrStore(ev.BotID, struct{}{}); !already {
				if kfs, kfErr := o.extractVideoKeyframesViaCloudRun(ctx, waiter, ev.BotID, ev.VideoURL); kfErr != nil {
					o.log.Warn("video_keyframes extraction failed; continuing audio/transcript flow", "bot_id", ev.BotID, "err", kfErr)
				} else if len(kfs) > 0 {
					if updatedArt, uErr := o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
						BotID:     ev.BotID,
						Keyframes: kfs,
					}); uErr != nil {
						o.log.Warn("failed to persist meeting video keyframes", "bot_id", ev.BotID, "err", uErr)
					} else {
						art = updatedArt
						keyframesNewlyExtracted = true
						o.log.Info("extracted meeting video keyframes via cloud run", "bot_id", ev.BotID, "frames", len(kfs))
					}
				}
			}
		}
	}

	// Send one concise Telegram HTML recap to pilot_admin once meaningful artifacts arrive.
	shouldNotify := art.NotifiedAt == "" &&
		(strings.TrimSpace(art.Transcript) != "" ||
			len(art.ChatMessages) > 0 ||
			(ev.Event == "recording.done" && (art.AudioPath != "" || art.AudioURL != "")))
	recap := art.Summary
	if shouldNotify {
		var sErr error
		recap, sErr = o.synth.SummarizeMeeting(ctx, MeetingSummaryRequest{
			Title:        art.Title,
			BotID:        art.BotID,
			Participants: art.Participants,
			Transcript:   art.Transcript,
			ChatMessages: art.ChatMessages,
			Keyframes:    art.Keyframes,
			AudioSaved:   art.AudioPath != "",
			AudioBytes:   art.AudioBytes,
		}, o.directReplyLimit())
		if sErr != nil || strings.TrimSpace(recap) == "" {
			o.log.Warn("meeting summary synthesis fallback", "bot_id", ev.BotID, "err", sErr)
			recap, _ = (TemplateSynthesizer{}).SummarizeMeeting(ctx, MeetingSummaryRequest{
				Title:        art.Title,
				BotID:        art.BotID,
				Participants: art.Participants,
				Transcript:   art.Transcript,
				ChatMessages: art.ChatMessages,
				Keyframes:    art.Keyframes,
				AudioSaved:   art.AudioPath != "",
				AudioBytes:   art.AudioBytes,
			}, o.directReplyLimit())
		}

		_, _ = o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
			BotID:      ev.BotID,
			Summary:    recap,
			NotifiedAt: time.Now().UTC().Format(time.RFC3339),
		})
		o.notifyAdminsHTML(ctx, recap)
	} else if keyframesNewlyExtracted && art.NotifiedAt != "" && len(art.Keyframes) > 0 {
		o.notifyAdminsHTML(ctx, formatKeyframesAddendumHTML(art))
	}

	// Run the HIGH-thinking Knowledge Compiler once per completed meeting (including retry on later webhooks
	// if an earlier attempt timed out after NotifiedAt was already stamped).
	if art.CompiledAt == "" && combinedText != "" && o.compiler != nil && (shouldNotify || art.NotifiedAt != "") {
		o.compileAndRouteMeetingArtifact(ctx, art, recap, combinedText)
	}
	return nil
}

func (o *Orchestrator) extractVideoKeyframesViaCloudRun(ctx context.Context, waiter CloudRunResultWaiter, botID, videoURL string) ([]store.MeetingKeyframe, error) {
	if err := cloudrun.ValidateMediaURL(videoURL); err != nil {
		return nil, fmt.Errorf("invalid video_url: %w", err)
	}
	maxKF := o.wl.MaxMeetingVideoKeyframes
	if maxKF <= 0 {
		maxKF = 12
	} else if maxKF > 24 {
		maxKF = 24
	}
	safeBotID := strings.NewReplacer("/", "_", "\\", "_", "..", "_", " ", "_").Replace(strings.TrimSpace(botID))
	if safeBotID == "" {
		safeBotID = "meeting"
	}
	bucket := strings.TrimPrefix(strings.TrimSpace(waiter.ResultBucket()), "gs://")
	bucket = strings.TrimRight(bucket, "/")
	outputPrefix := fmt.Sprintf("gs://%s/media/keyframes/%s", bucket, safeBotID)
	taskID := fmt.Sprintf("vkf_%s_%d", safeBotID, time.Now().UTC().Unix())
	resultURI := fmt.Sprintf("gs://%s/worker-results/%s.json", bucket, taskID)

	payloadBytes, err := json.Marshal(map[string]any{
		"video_url":         strings.TrimSpace(videoURL),
		"output_gcs_prefix": outputPrefix,
		"max_keyframes":     maxKF,
		"scene_threshold":   0.25,
	})
	if err != nil {
		return nil, err
	}
	exec, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		TaskID:       taskID,
		Kind:         "video_keyframes",
		PayloadJSON:  string(payloadBytes),
		ResultGCSURI: resultURI,
	})
	if err != nil {
		return nil, fmt.Errorf("dispatch video_keyframes: %w", err)
	}
	waitURI := strings.TrimSpace(exec.ResultGCSURI)
	if waitURI == "" {
		waitURI = resultURI
	}
	raw, err := waiter.WaitForResult(ctx, waitURI, 3*time.Second, 3*time.Minute)
	if err != nil {
		return nil, fmt.Errorf("wait video_keyframes result: %w", err)
	}
	var res struct {
		Status string                  `json:"status"`
		Frames []store.MeetingKeyframe `json:"frames"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("parse video_keyframes result: %w", err)
	}
	if res.Status != "ok" {
		return nil, fmt.Errorf("video_keyframes returned status %q", res.Status)
	}
	out := make([]store.MeetingKeyframe, 0, len(res.Frames))
	requiredPrefix := outputPrefix + "/"
	for _, f := range res.Frames {
		if strings.HasPrefix(strings.TrimSpace(f.GCSURI), requiredPrefix) {
			out = append(out, f)
		}
		if len(out) >= maxKF {
			break
		}
	}
	return out, nil
}

func formatKeyframesAddendumHTML(art store.MeetingArtifact) string {
	title := strings.TrimSpace(art.Title)
	if title == "" {
		title = art.BotID
	}
	labels := make([]string, 0, len(art.Keyframes))
	for _, kf := range art.Keyframes {
		if l := strings.TrimSpace(kf.Label); l != "" {
			labels = append(labels, html.EscapeString(l))
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<b>Visual Keyframes Addendum</b> (%s)\n", html.EscapeString(title))
	fmt.Fprintf(&b, "Extracted %d keyframe(s) after recap delivery.", len(art.Keyframes))
	if len(labels) > 0 {
		fmt.Fprintf(&b, "\nTimestamps: %s", strings.Join(labels, ", "))
	}
	return b.String()
}

func (o *Orchestrator) compileAndRouteMeetingArtifact(ctx context.Context, art store.MeetingArtifact, recap, combinedText string) int {
	if art.CompiledAt != "" || strings.TrimSpace(combinedText) == "" || o.compiler == nil {
		return 0
	}
	var updatedChapters []string
	var updatedLinks []string
	eventTime := art.CreatedAt
	if eventTime.IsZero() {
		eventTime = time.Now().UTC()
	}
	cRes, cErr := o.CompileAndApplyWithMeta(ctx, CompileMeta{
		SourceKind:   "meeting",
		SourceRef:    art.BotID,
		OwnerUserID:  0,
		Title:        art.Title,
		EventTime:    eventTime,
		Participants: art.Participants,
		RawContent:   combinedText,
	})
	if cErr != nil {
		o.log.Warn("post-meeting knowledge compilation failed", "bot_id", art.BotID, "err", cErr)
		return 0
	}
	updatedChapters = cRes.UpdatedChapters
	updatedLinks = cRes.UpdatedLinks
	_, _ = o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:      art.BotID,
		CompiledAt: time.Now().UTC().Format(time.RFC3339),
	})
	if cRes.AutoPatched > 0 || cRes.PrivateNotes > 0 || cRes.QueuedPatches > 0 {
		o.log.Info("post-meeting knowledge compilation complete",
			"bot_id", art.BotID,
			"auto_patched", cRes.AutoPatched,
			"queued_patches", cRes.QueuedPatches,
			"private_notes", cRes.PrivateNotes,
		)
	}
	// Only attach Master Book page/section URLs when this meeting actually updated at least one chapter.
	shareLink, chapterLinksNote := o.buildMeetingMasterBookLinks(updatedLinks, updatedChapters)
	o.NotifyInterestedTeammatesExcluding(ctx, "meeting_recap", "mtg:"+art.BotID,
		art.Title, truncateRunes(recap+chapterLinksNote+"\n"+art.Transcript, 1600), shareLink, art.Participants)
	o.QueueGroupRecapApproval(ctx, "meeting_recap", "grp:mtg:"+art.BotID,
		art.Title, art.Participants, truncateRunes(recap+chapterLinksNote+"\n"+art.Transcript, 3000), shareLink)
	o.SendMeetingDebriefEmails(ctx, art, recap, chapterLinksNote, shareLink)
	return cRes.AutoPatched + cRes.QueuedPatches
}

var (
	anchorTagRE = regexp.MustCompile(`(?is)<a\s+href="([^"]+)"[^>]*>(.*?)</a>`)
	htmlTagRE   = regexp.MustCompile(`(?s)<[^>]+>`)
	httpURLRE   = regexp.MustCompile(`https?://[^\s<>"]+`)
)

func (o *Orchestrator) isBareMasterBookHomepage(raw string) bool {
	if o == nil || o.wl == nil {
		return false
	}
	base := strings.TrimRight(strings.TrimSpace(o.wl.GhostbookURL), "/")
	if base == "" {
		return false
	}
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	return strings.EqualFold(trimmed, base)
}

func (o *Orchestrator) buildMeetingMasterBookLinks(updatedLinks, updatedChapters []string) (shareLink, chapterLinksNote string) {
	seen := make(map[string]bool)
	var links []string
	hasSection := false
	for _, raw := range updatedLinks {
		u := strings.TrimSpace(raw)
		if u == "" || o.isBareMasterBookHomepage(u) || seen[u] {
			continue
		}
		seen[u] = true
		links = append(links, u)
		if strings.Contains(u, "#") {
			hasSection = true
		}
	}
	if len(links) == 0 {
		for _, slug := range updatedChapters {
			u := strings.TrimSpace(o.chapterURL(slug))
			if u == "" || o.isBareMasterBookHomepage(u) || seen[u] {
				continue
			}
			seen[u] = true
			links = append(links, u)
			if strings.Contains(u, "#") {
				hasSection = true
			}
		}
	}
	if len(links) == 0 {
		return "", ""
	}
	shareLink = links[0]
	if hasSection {
		chapterLinksNote = "\nRelated Master Book pages and sections: " + strings.Join(links, ", ")
	} else {
		chapterLinksNote = "\nRelated Master Book pages: " + strings.Join(links, ", ")
	}
	return shareLink, chapterLinksNote
}

func isMasterBookSectionHeading(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	trimmed = strings.TrimRight(trimmed, ":")
	lower := strings.ToLower(strings.TrimSpace(trimmed))
	switch lower {
	case "master book", "master book updates", "master book update", "master book links", "master book link",
		"master book 업데이트", "master book 링크", "마스터북", "마스터북 업데이트":
		return true
	default:
		return false
	}
}

func lineIsBareBookHomepageLink(line, baseURL string, underBookHeading bool) bool {
	urls := httpURLRE.FindAllString(line, -1)
	if len(urls) == 0 {
		return false
	}
	for _, raw := range urls {
		cleaned := strings.TrimRight(strings.TrimSpace(raw), ".,);]>")
		cleaned = strings.TrimRight(cleaned, "/")
		if !strings.EqualFold(cleaned, baseURL) {
			return false
		}
	}
	if underBookHeading {
		return true
	}
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimLeft(trimmed, "•-* \t")
	trimmed = strings.TrimSpace(trimmed)
	label := strings.TrimSpace(httpURLRE.ReplaceAllString(trimmed, ""))
	label = strings.TrimSpace(strings.TrimRight(label, ":-—·"))
	if label == "" {
		return true
	}
	lowerLabel := strings.ToLower(label)
	return strings.Contains(lowerLabel, "master book") ||
		strings.Contains(lowerLabel, "ghostbook") ||
		strings.Contains(label, "마스터북") ||
		strings.Contains(label, "바로가기")
}

// stripBareMasterBookHomepageSection removes redundant bare Master Book homepage links
// (and any orphaned "Master Book 업데이트" / "Master Book Updates" heading left behind)
// while preserving specific chapter and section links.
func stripBareMasterBookHomepageSection(text, bookURL string) string {
	base := strings.TrimRight(strings.TrimSpace(bookURL), "/")
	if base == "" || strings.TrimSpace(text) == "" {
		return strings.TrimSpace(text)
	}
	lines := strings.Split(text, "\n")
	keep := make([]bool, len(lines))
	removedForHeading := make(map[int]bool)
	underHeading := false
	lastHeading := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			keep[i] = true
			underHeading = false
			continue
		}
		if isMasterBookSectionHeading(trimmed) {
			keep[i] = true
			underHeading = true
			lastHeading = i
			continue
		}
		if lineIsBareBookHomepageLink(line, base, underHeading) {
			keep[i] = false
			if lastHeading >= 0 {
				removedForHeading[lastHeading] = true
			}
			continue
		}
		keep[i] = true
		underHeading = false
		lastHeading = -1
	}

	for i, line := range lines {
		if !keep[i] || !removedForHeading[i] || !isMasterBookSectionHeading(line) {
			continue
		}
		hasContent := false
		for j := i + 1; j < len(lines); j++ {
			if !keep[j] {
				continue
			}
			if strings.TrimSpace(lines[j]) == "" {
				break
			}
			hasContent = true
			break
		}
		if !hasContent {
			keep[i] = false
		}
	}

	var kept []string
	blankRun := 0
	for i, line := range lines {
		if !keep[i] {
			continue
		}
		if strings.TrimSpace(line) == "" {
			if len(kept) == 0 || blankRun >= 1 {
				continue
			}
			blankRun++
			kept = append(kept, "")
			continue
		}
		blankRun = 0
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func lineHasMasterBookLink(line, baseURL string) bool {
	if baseURL == "" {
		return false
	}
	urls := httpURLRE.FindAllString(line, -1)
	if len(urls) == 0 {
		return false
	}
	baseLower := strings.ToLower(baseURL)
	for _, raw := range urls {
		cleaned := strings.TrimRight(strings.TrimSpace(raw), ".,);]>")
		cleanedLower := strings.ToLower(cleaned)
		if cleanedLower == baseLower || strings.HasPrefix(cleanedLower, baseLower+"/") {
			return true
		}
	}
	return false
}

// stripAllMasterBookLinksSection removes all private GhostBook URLs and any orphaned
// Master Book heading so external meeting participants never receive internal Master Book links.
func stripAllMasterBookLinksSection(text, bookURL string) string {
	base := strings.TrimRight(strings.TrimSpace(bookURL), "/")
	if base == "" || strings.TrimSpace(text) == "" {
		return strings.TrimSpace(text)
	}
	baseLower := strings.ToLower(base)
	lines := strings.Split(text, "\n")
	keep := make([]bool, len(lines))
	removedForHeading := make(map[int]bool)
	underHeading := false
	lastHeading := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			keep[i] = true
			underHeading = false
			continue
		}
		if isMasterBookSectionHeading(trimmed) {
			keep[i] = true
			underHeading = true
			lastHeading = i
			continue
		}
		if lineHasMasterBookLink(line, base) {
			if underHeading {
				keep[i] = false
				if lastHeading >= 0 {
					removedForHeading[lastHeading] = true
				}
				continue
			}
			// Remove bullet/link-only lines referencing GhostBook; scrub inline URLs from prose lines.
			scrubbed := httpURLRE.ReplaceAllStringFunc(line, func(u string) string {
				cleaned := strings.ToLower(strings.TrimRight(strings.TrimSpace(u), ".,);]>"))
				if cleaned == baseLower || strings.HasPrefix(cleaned, baseLower+"/") {
					return ""
				}
				return u
			})
			cleanedTrimmed := strings.TrimSpace(strings.TrimLeft(scrubbed, "•-* \t"))
			cleanedTrimmed = strings.TrimSpace(strings.TrimRight(cleanedTrimmed, ":-—·"))
			lowerLabel := strings.ToLower(cleanedTrimmed)
			if cleanedTrimmed == "" ||
				strings.Contains(lowerLabel, "master book") ||
				strings.Contains(lowerLabel, "ghostbook") ||
				strings.Contains(cleanedTrimmed, "마스터북") ||
				strings.Contains(cleanedTrimmed, "바로가기") {
				keep[i] = false
				if lastHeading >= 0 {
					removedForHeading[lastHeading] = true
				}
				continue
			}
			lines[i] = strings.Join(strings.Fields(scrubbed), " ")
			keep[i] = true
			underHeading = false
			lastHeading = -1
			continue
		}
		keep[i] = true
		underHeading = false
		lastHeading = -1
	}

	for i, line := range lines {
		if !keep[i] || !removedForHeading[i] || !isMasterBookSectionHeading(line) {
			continue
		}
		hasContent := false
		for j := i + 1; j < len(lines); j++ {
			if !keep[j] {
				continue
			}
			if strings.TrimSpace(lines[j]) == "" {
				break
			}
			hasContent = true
			break
		}
		if !hasContent {
			keep[i] = false
		}
	}

	var kept []string
	blankRun := 0
	for i, line := range lines {
		if !keep[i] {
			continue
		}
		if strings.TrimSpace(line) == "" {
			if len(kept) == 0 || blankRun >= 1 {
				continue
			}
			blankRun++
			kept = append(kept, "")
			continue
		}
		blankRun = 0
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func stripTelegramHTMLForEmail(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = anchorTagRE.ReplaceAllStringFunc(s, func(match string) string {
		parts := anchorTagRE.FindStringSubmatch(match)
		if len(parts) != 3 {
			return match
		}
		href := strings.TrimSpace(html.UnescapeString(parts[1]))
		label := strings.TrimSpace(html.UnescapeString(htmlTagRE.ReplaceAllString(parts[2], "")))
		if label == "" || strings.EqualFold(label, href) {
			return href
		}
		return label + ": " + href
	})
	s = htmlTagRE.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	return strings.TrimSpace(s)
}

func (o *Orchestrator) collectMeetingAttendeeEmails(ctx context.Context, art store.MeetingArtifact) []string {
	var rawEmails []string
	rawEmails = append(rawEmails, art.AttendeeEmails...)
	if strings.TrimSpace(art.MeetingUID) != "" && o.store != nil {
		if mtg, err := o.store.GetMeeting(ctx, art.MeetingUID); err == nil {
			rawEmails = append(rawEmails, mtg.Attendees...)
			if strings.TrimSpace(mtg.OrganizerEmail) != "" {
				rawEmails = append(rawEmails, mtg.OrganizerEmail)
			}
		}
	}

	botEmail := ""
	if o.wl != nil {
		botEmail = strings.ToLower(strings.TrimSpace(o.wl.EmailAddress))
	}
	seenEmail := make(map[string]bool)
	seenUserID := make(map[int64]bool)
	var out []string
	for _, raw := range rawEmails {
		addr := strings.ToLower(strings.TrimSpace(raw))
		if addr == "" || !strings.Contains(addr, "@") || addr == botEmail {
			continue
		}
		if seenEmail[addr] {
			continue
		}
		if o.wl != nil {
			if u, ok := o.wl.LookupEmail(addr); ok && u.TelegramID != 0 {
				if seenUserID[u.TelegramID] {
					seenEmail[addr] = true
					continue
				}
				seenUserID[u.TelegramID] = true
			}
		}
		seenEmail[addr] = true
		out = append(out, addr)
	}
	return out
}

// SendMeetingDebriefEmails delivers plain-text meeting debriefs to meeting participants strictly through
// internal/policy.Engine: whitelisted internal attendees receive direct emails with Master Book links,
// never_dm_observer_only users are hard-blocked, and external calendar attendees either fail closed into
// email_draft approvals or receive direct debriefs (with private Master Book links stripped) when
// auto_send_external_meeting_debrief_emails is enabled.
// Personal uploader_only audio artifacts never trigger participant emails.
func (o *Orchestrator) SendMeetingDebriefEmails(ctx context.Context, art store.MeetingArtifact, recap, chapterLinksNote, shareLink string) int {
	if o.wl == nil || !o.wl.AutoSendMeetingDebriefEmails || o.mail == nil {
		return 0
	}
	if strings.EqualFold(strings.TrimSpace(art.Visibility), "uploader_only") {
		return 0
	}
	if paused, err := o.store.IsPaused(ctx); err != nil || paused {
		return 0
	}
	recipients := o.collectMeetingAttendeeEmails(ctx, art)
	if len(recipients) == 0 {
		return 0
	}

	title := strings.TrimSpace(art.Title)
	if title == "" {
		title = "Team Meeting"
	}
	eventTime := art.CreatedAt
	if eventTime.IsZero() {
		eventTime = time.Now().UTC()
	}
	subject := fmt.Sprintf("[Meeting Debrief] %s (%s)", title, eventTime.UTC().Format("2006-01-02"))

	plainRecap := stripTelegramHTMLForEmail(recap)
	cleanRecap := stripBareMasterBookHomepageSection(plainRecap, o.wl.GhostbookURL)
	if cleanRecap == "" {
		cleanRecap = "Meeting recap recorded."
	}
	if o.isBareMasterBookHomepage(shareLink) {
		shareLink = ""
	}
	var internalBody strings.Builder
	internalBody.WriteString(cleanRecap)
	if links := strings.TrimSpace(chapterLinksNote); links != "" {
		if !strings.Contains(cleanRecap, shareLink) || shareLink == "" {
			internalBody.WriteString("\n\n")
			internalBody.WriteString(links)
		}
	} else if trimmedShare := strings.TrimSpace(shareLink); trimmedShare != "" && !strings.Contains(cleanRecap, trimmedShare) {
		if strings.Contains(trimmedShare, "#") {
			internalBody.WriteString("\n\nRelated Master Book pages and sections: ")
		} else {
			internalBody.WriteString("\n\nRelated Master Book pages: ")
		}
		internalBody.WriteString(trimmedShare)
	}
	internalBody.WriteString("\n\nSent automatically by GhostTeam.")
	internalEmailBody := strings.TrimSpace(internalBody.String())

	externalCleanRecap := stripAllMasterBookLinksSection(plainRecap, o.wl.GhostbookURL)
	if externalCleanRecap == "" {
		externalCleanRecap = "Meeting recap recorded."
	}
	externalEmailBody := strings.TrimSpace(externalCleanRecap + "\n\nSent automatically by GhostTeam.")

	sentCount := 0
	for _, addr := range recipients {
		stateKey := fmt.Sprintf("meeting_debrief_email:%s:%s", art.BotID, addr)
		if prev, ok, _ := o.store.GetRuntimeValue(ctx, stateKey); ok && strings.TrimSpace(prev) != "" {
			continue
		}
		recipientBody := internalEmailBody
		if !o.wl.IsAllowedEmailDomain(addr) {
			recipientBody = externalEmailBody
		}
		dec, err := o.mail.SendReply(ctx, policy.EmailRequest{
			To:             addr,
			Subject:        subject,
			Body:           recipientBody,
			Summary:        false,
			MeetingDebrief: true,
		})
		if err != nil {
			o.log.Warn("meeting debrief email blocked or failed", "bot_id", art.BotID, "to", addr, "err", err)
			continue
		}
		if dec.Allow {
			_ = o.store.SetRuntimeValue(ctx, stateKey, time.Now().UTC().Format(time.RFC3339))
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				TicketID:   "mtg:" + art.BotID,
				EventType:  "meeting_debrief_email_sent",
				BeforeText: title,
				AfterText:  "to=" + addr,
				Decision:   "sent",
			})
			sentCount++
		} else if dec.DraftOnly {
			_ = o.store.SetRuntimeValue(ctx, stateKey, "draft:"+time.Now().UTC().Format(time.RFC3339))
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				TicketID:   "mtg:" + art.BotID,
				EventType:  "meeting_debrief_email_drafted",
				BeforeText: title,
				AfterText:  fmt.Sprintf("to=%s reason=%s", addr, dec.Reason),
				Decision:   "draft_only",
			})
		}
	}
	if sentCount > 0 {
		o.notifyAdminsInfo(ctx, fmt.Sprintf("[Auto-Emailed Meeting Debrief -> %d participants] %s", sentCount, truncateRunes(title, 120)))
	}
	return sentCount
}

// DeliverMeetingDebrief routes a completed team meeting debrief to the matching Telegram group
// (auto-posting when opted in, unless emailOnly is true) and sends participant debrief emails strictly via internal/policy.Engine.
func (o *Orchestrator) DeliverMeetingDebrief(ctx context.Context, botID string, links []string, emailOnly bool) (groupResult string, emailsSent int, err error) {
	botID = strings.TrimSpace(botID)
	if botID == "" {
		return "", 0, errors.New("bot_id is required")
	}
	art, err := o.store.GetMeetingArtifact(ctx, botID)
	if err != nil {
		return "", 0, err
	}
	if strings.EqualFold(strings.TrimSpace(art.Visibility), "uploader_only") {
		return "", 0, errors.New("uploader_only meetings cannot be broadcast to groups or participants")
	}
	recap := strings.TrimSpace(art.Summary)
	if recap == "" {
		recap = truncateRunes(strings.TrimSpace(art.Transcript), 1400)
	}
	shareLink, chapterLinksNote := o.buildMeetingMasterBookLinks(links, nil)
	if !emailOnly {
		groupResult = o.QueueGroupRecapApproval(ctx, "meeting_recap", "grp:mtg:"+art.BotID,
			art.Title, art.Participants, truncateRunes(recap+chapterLinksNote+"\n"+art.Transcript, 3000), shareLink)
	}
	emailsSent = o.SendMeetingDebriefEmails(ctx, art, recap, chapterLinksNote, shareLink)
	return groupResult, emailsSent, nil
}

func isPathWithinDir(target, dir string) bool {
	if strings.TrimSpace(target) == "" || strings.TrimSpace(dir) == "" {
		return false
	}
	absTarget, err1 := filepath.Abs(target)
	absDir, err2 := filepath.Abs(dir)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absDir, absTarget)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// PurgeExpiredRawMeetingMedia deletes raw MP3 files from disk and marks meeting_artifacts purged
// once raw_expires_at or raw_media_retention_days elapses, keeping Master Book chapters and summaries intact.
// Personal uploader_only artifacts also have their raw transcript scrubbed upon expiry.
func (o *Orchestrator) PurgeExpiredRawMeetingMedia(ctx context.Context, now time.Time) int {
	if o.store == nil || o.wl == nil {
		return 0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	retDays := o.wl.RawMediaRetentionDays
	if retDays <= 0 {
		retDays = 30
	}
	retention := time.Duration(retDays) * 24 * time.Hour

	items, err := o.store.ListUnpurgedMeetingArtifacts(ctx, 100)
	if err != nil || len(items) == 0 {
		return 0
	}
	quarantineDir := filepath.Join(os.TempDir(), "ghostteam-quarantine")
	purged := 0
	for _, art := range items {
		expired := false
		if strings.TrimSpace(art.RawExpiresAt) != "" {
			if expTS, pErr := time.Parse(time.RFC3339, strings.TrimSpace(art.RawExpiresAt)); pErr == nil && !now.Before(expTS) {
				expired = true
			}
		} else if !art.CreatedAt.IsZero() && now.Sub(art.CreatedAt) >= retention {
			expired = true
		}
		if !expired {
			continue
		}
		if p := strings.TrimSpace(art.AudioPath); p != "" {
			if isPathWithinDir(p, o.mediaDir) || isPathWithinDir(p, quarantineDir) {
				_ = os.Remove(p)
			}
		}
		scrubTranscript := strings.EqualFold(strings.TrimSpace(art.Visibility), "uploader_only")
		if err := o.store.MarkMeetingArtifactRawPurged(ctx, art.BotID, now, scrubTranscript); err == nil {
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				ActorID:    art.OwnerUserID,
				EventType:  "raw_media_ttl_purged",
				BeforeText: fmt.Sprintf("bot_id=%s visibility=%s", art.BotID, art.Visibility),
				AfterText:  fmt.Sprintf("scrub_transcript=%v retention_days=%d", scrubTranscript, retDays),
				Decision:   "purged",
			})
			purged++
		}
	}
	return purged
}

// ReconcileUncompiledMeetings self-heals completed meetings whose earlier transcription or compilation
// failed, timed out, or was canceled during a service restart, processing at most one meeting per
// supervisor tick under the per-bot mutex.
func (o *Orchestrator) ReconcileUncompiledMeetings(ctx context.Context, now time.Time) int {
	if o.compiler == nil && o.synth == nil {
		return 0
	}
	if paused, err := o.store.IsPaused(ctx); err != nil || paused {
		return 0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	artifacts, err := o.store.ListRecentMeetingArtifacts(ctx, 10)
	if err != nil {
		return 0
	}
	for _, item := range artifacts {
		if item.CompiledAt != "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(item.Visibility), "uploader_only") {
			continue
		}
		// Give in-flight uploads/webhooks a 2-minute grace window before supervisor retry takes over.
		if !item.UpdatedAt.IsZero() && now.Sub(item.UpdatedAt) < 2*time.Minute {
			continue
		}

		needsAudioRecovery := strings.TrimSpace(item.AudioPath) != "" &&
			strings.TrimSpace(item.AudioTranscribedAt) == "" &&
			strings.TrimSpace(item.Transcript) == ""
		needsCompileRecovery := item.NotifiedAt != "" && o.compiler != nil
		if !needsAudioRecovery && !needsCompileRecovery {
			continue
		}

		botLockAny, _ := o.botLocks.LoadOrStore(item.BotID, &sync.Mutex{})
		botMu := botLockAny.(*sync.Mutex)
		if !botMu.TryLock() {
			continue
		}

		fresh, gErr := o.store.GetMeetingArtifact(ctx, item.BotID)
		if gErr != nil || fresh.CompiledAt != "" {
			botMu.Unlock()
			continue
		}

		// Path A: Interrupted audio transcription (e.g., service restart canceled an in-flight upload worker).
		if strings.TrimSpace(fresh.AudioPath) != "" && strings.TrimSpace(fresh.AudioTranscribedAt) == "" && strings.TrimSpace(fresh.Transcript) == "" {
			if o.synth == nil {
				botMu.Unlock()
				continue
			}
			if _, statErr := os.Stat(fresh.AudioPath); statErr != nil {
				botMu.Unlock()
				continue
			}
			cooldownKey := "audio_reconcile_retry:" + fresh.BotID
			if rawPrev, ok, _ := o.store.GetRuntimeValue(ctx, cooldownKey); ok && strings.TrimSpace(rawPrev) != "" {
				if prevTS, pErr := time.Parse(time.RFC3339, strings.TrimSpace(rawPrev)); pErr == nil && now.Sub(prevTS) < 15*time.Minute {
					botMu.Unlock()
					continue
				}
			}
			_ = o.store.SetRuntimeValue(ctx, cooldownKey, now.UTC().Format(time.RFC3339))

			o.log.Info("resuming interrupted meeting audio transcription", "bot_id", fresh.BotID, "title", fresh.Title, "audio_path", fresh.AudioPath)
			recCtx, cancel := context.WithTimeout(ctx, 25*time.Minute)
			transcript, tErr := o.transcribeMP3File(recCtx, fresh.BotID, fresh.Title, fresh.Participants, fresh.AudioPath)
			if tErr != nil {
				cancel()
				o.log.Warn("interrupted meeting audio transcription retry failed", "bot_id", fresh.BotID, "err", tErr)
				botMu.Unlock()
				continue
			}
			if strings.TrimSpace(transcript) != "" {
				fresh, _ = o.store.UpsertMeetingArtifact(recCtx, store.MeetingArtifact{
					BotID:              fresh.BotID,
					Transcript:         strings.TrimSpace(transcript),
					AudioTranscribedAt: time.Now().UTC().Format(time.RFC3339),
				})
			}
			if fErr := o.finalizeMeetingArtifact(recCtx, fresh); fErr != nil {
				o.log.Warn("recovered meeting finalization failed", "bot_id", fresh.BotID, "err", fErr)
			}
			cancel()
			botMu.Unlock()
			return 1
		}

		// Path B: Already transcribed & notified, but Master Book compilation was interrupted.
		if fresh.NotifiedAt == "" || o.compiler == nil {
			botMu.Unlock()
			continue
		}
		combined := buildArtifactGateText(fresh)
		if strings.TrimSpace(combined) == "" {
			botMu.Unlock()
			continue
		}
		o.log.Info("resuming uncompiled meeting compilation", "bot_id", fresh.BotID, "title", fresh.Title)
		compileCtx, cancel := context.WithTimeout(ctx, 25*time.Minute)
		patches := o.compileAndRouteMeetingArtifact(compileCtx, fresh, fresh.Summary, combined)
		cancel()
		botMu.Unlock()
		return patches
	}
	return 0
}

func (o *Orchestrator) transcribeViaCloudRunSlices(ctx context.Context, audioLLM MeetingAudioTranscriber, req MeetingAudioRequest) (string, error) {
	if o.cloudrun == nil || len(req.AudioBytes) == 0 {
		return "", errors.New("audio slice fallback unavailable")
	}
	uploader, okUp := o.synth.(MeetingAudioUploader)
	waiter, okWait := o.cloudrun.(CloudRunResultWaiter)
	if !okUp || !okWait || strings.TrimSpace(waiter.ResultBucket()) == "" {
		return "", errors.New("audio slice fallback missing gcs uploader or result waiter")
	}
	srcURI, err := uploader.UploadMeetingAudio(ctx, req.BotID, req.MimeType, req.AudioBytes)
	if err != nil {
		return "", err
	}
	bucket := waiter.ResultBucket()
	outPrefix := fmt.Sprintf("gs://%s/media/slices/%s", bucket, req.BotID)
	payloadBytes, _ := json.Marshal(map[string]any{
		"source_gcs_uri":    srcURI,
		"output_gcs_prefix": outPrefix,
		"segment_seconds":   1200,
	})
	exec, err := o.cloudrun.DispatchJob(ctx, cloudrun.JobRequest{
		TaskID:      "slice_" + req.BotID,
		Kind:        "audio_slice",
		PayloadJSON: string(payloadBytes),
	})
	if err != nil {
		return "", err
	}
	rawRes, err := waiter.WaitForResult(ctx, exec.ResultGCSURI, 5*time.Second, 3*time.Minute)
	if err != nil {
		return "", err
	}
	var manifest struct {
		Status string   `json:"status"`
		Slices []string `json:"slices"`
	}
	if err := json.Unmarshal(rawRes, &manifest); err != nil || len(manifest.Slices) == 0 {
		return "", fmt.Errorf("audio slice manifest empty or invalid")
	}
	var stitched strings.Builder
	var rollingTail string
	for i, sliceURI := range manifest.Slices {
		sliceReq := req
		sliceReq.AudioBytes = nil
		sliceReq.AudioGCSURI = sliceURI
		sliceReq.PriorContext = rollingTail
		partText, err := audioLLM.TranscribeMeetingAudio(ctx, sliceReq)
		if err != nil {
			return "", fmt.Errorf("slice %d (%s): %w", i, sliceURI, err)
		}
		partText = strings.TrimSpace(partText)
		if partText == "" {
			continue
		}
		if stitched.Len() > 0 {
			stitched.WriteByte('\n')
		}
		stitched.WriteString(partText)
		runes := []rune(partText)
		if len(runes) > 1200 {
			rollingTail = string(runes[len(runes)-1200:])
		} else {
			rollingTail = partText
		}
	}
	o.log.Info("transcribed meeting via cloudrun ffmpeg audio_slice fallback",
		"bot_id", req.BotID, "slices", len(manifest.Slices), "transcript_chars", stitched.Len())
	return stitched.String(), nil
}

func buildArtifactGateText(art store.MeetingArtifact) string {
	var b strings.Builder
	if strings.TrimSpace(art.Transcript) != "" {
		b.WriteString(strings.TrimSpace(art.Transcript))
	}
	for _, c := range art.ChatMessages {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "[Chat %s] %s", c.Sender, c.Text)
	}
	return b.String()
}

func isSafeMediaToken(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func saveMediaAtomic(dir, filename string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	target := filepath.Join(dir, filename)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return target, nil
}

func (o *Orchestrator) ReconcileCompletedBots(ctx context.Context, now time.Time) (int, error) {
	if o.recall == nil {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if paused, _ := o.store.IsPaused(ctx); paused {
		return 0, nil
	}
	meetings, err := o.store.ListMeetings(ctx, "scheduled")
	if err != nil {
		return 0, err
	}
	reconciled := 0
	cutoffOld := now.Add(-24 * time.Hour)
	for _, m := range meetings {
		if strings.TrimSpace(m.BotID) == "" || m.StartUTC.IsZero() {
			continue
		}
		if m.StartUTC.After(now) || m.StartUTC.Before(cutoffOld) {
			continue
		}
		art, artErr := o.store.GetMeetingArtifact(ctx, m.BotID)
		if artErr == nil && art.NotifiedAt != "" && (art.AudioPath != "" || art.AudioURL == "") {
			continue
		}
		ev, err := o.recall.FetchArtifacts(ctx, m.BotID)
		if err != nil {
			o.log.Warn("recall fallback reconcile fetch failed", "bot_id", m.BotID, "err", err)
			continue
		}
		hasPayload := strings.TrimSpace(ev.Transcript) != "" ||
			ev.AudioURL != "" ||
			len(ev.ChatMessages) > 0 ||
			ev.StatusCode == "done"
		if !hasPayload {
			continue
		}
		if ev.Metadata == nil {
			ev.Metadata = map[string]string{"meeting_uid": m.UID}
		} else if ev.Metadata["meeting_uid"] == "" {
			ev.Metadata["meeting_uid"] = m.UID
		}
		if ev.StatusCode == "done" {
			ev.Event = "recording.done"
		}
		if err := o.HandleRecallWebhook(ctx, ev); err != nil {
			o.log.Warn("recall fallback reconcile process failed", "bot_id", m.BotID, "err", err)
			continue
		}
		reconciled++
	}
	return reconciled, nil
}
