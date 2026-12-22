package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/audiowatch"
	"github.com/wjkoh/ghostteam/internal/calendar"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

const (
	audioMatchBuffer      = 15 * time.Minute
	audioMinOverlap       = 5 * time.Minute
	audioMinOverlapRatio  = 0.30
	audioApprovalTTL      = 24 * time.Hour
	audioRetryPendingSecs = 300
)

var scheduleOnlyOptOutMarkers = []string{
	"schedule awareness only",
	"#schedule-only",
	"#no-record",
	"#no-audio",
	"no audio",
	"no action or master book update needed",
	"time schedule info",
}

// LocalAudioUploadInput bundles a validated local MP3 file saved on disk for meeting or quarantine processing.
type LocalAudioUploadInput struct {
	SHA256      string
	Mode        string // "meeting" | "quarantine"
	MeetingUID  string
	Device      string
	Title       string
	DurationSec int
	AudioPath   string
	AudioBytes  int64
	Manual      bool
	OwnerUserID int64
}

type audioUploadApprovalMeta struct {
	SHA256      string `json:"sha256"`
	MeetingUID  string `json:"meeting_uid,omitempty"`
	Mode        string `json:"mode"`
	Device      string `json:"device,omitempty"`
	DurationSec int    `json:"duration_sec,omitempty"`
	Title       string `json:"title,omitempty"`
}

type quarantineBriefApprovalMeta struct {
	SHA256      string                `json:"sha256"`
	Title       string                `json:"title,omitempty"`
	Device      string                `json:"device,omitempty"`
	DurationSec int                   `json:"duration_sec,omitempty"`
	Scores      AudioQuarantineScores `json:"scores"`
}

type matchedCalendarCandidate struct {
	Meeting       store.Meeting
	ParsedEvent   calendar.Event
	RawOverlap    time.Duration
	PaddedOverlap time.Duration
	OptOut        bool
	Sensitive     bool
	SensitiveWhy  string
}

// CheckLocalAudio evaluates a dumb local watcher's metadata-only check request against GhostTeam's
// calendar schedule, Recall.ai deduplication state, OPT-PARTICIPANT/opt-out markers, and whitelist policy.
func (o *Orchestrator) CheckLocalAudio(ctx context.Context, req audiowatch.CheckRequest) (audiowatch.CheckResponse, error) {
	return o.CheckLocalAudioForUser(ctx, 0, req)
}

func (o *Orchestrator) lookupUserEmails(ctx context.Context, userID int64) []string {
	if userID <= 0 {
		return nil
	}
	var out []string
	seen := make(map[string]bool)
	add := func(raw string) {
		addr := strings.ToLower(strings.TrimSpace(raw))
		if addr != "" && strings.Contains(addr, "@") && !seen[addr] {
			seen[addr] = true
			out = append(out, addr)
		}
	}
	if o.wl != nil {
		if u, ok := o.wl.LookupUser(userID); ok {
			for _, em := range u.Emails {
				add(em)
			}
		}
	}
	if o.store != nil {
		if du, found, err := o.store.GetDynamicUser(ctx, userID); err == nil && found {
			add(du.Email)
		}
	}
	return out
}

func meetingIncludesAnyEmail(m store.Meeting, emails []string) bool {
	if len(emails) == 0 {
		return false
	}
	want := make(map[string]bool, len(emails))
	for _, em := range emails {
		want[strings.ToLower(strings.TrimSpace(em))] = true
	}
	if org := strings.ToLower(strings.TrimSpace(m.OrganizerEmail)); org != "" && want[org] {
		return true
	}
	for _, att := range m.Attendees {
		if want[strings.ToLower(strings.TrimSpace(att))] {
			return true
		}
	}
	return false
}

// CheckLocalAudioForUser evaluates an authenticated uploader's local audio check request with
// roster-verified calendar matching and immutable owner_user_id attribution.
func (o *Orchestrator) CheckLocalAudioForUser(ctx context.Context, ownerUserID int64, req audiowatch.CheckRequest) (audiowatch.CheckResponse, error) {
	sha := strings.ToLower(strings.TrimSpace(req.SHA256))
	if sha == "" || len(sha) < 16 {
		return audiowatch.CheckResponse{}, errors.New("valid sha256 is required")
	}
	if req.EndUTC.IsZero() || req.StartUTC.IsZero() || !req.EndUTC.After(req.StartUTC) {
		return audiowatch.CheckResponse{}, errors.New("valid start_utc and end_utc window is required")
	}

	// 1. Deduplication & prior approval state check.
	if existing, err := o.store.GetAudioIngest(ctx, sha); err == nil {
		if existing.OwnerUserID > 0 && ownerUserID > 0 && existing.OwnerUserID != ownerUserID {
			return audiowatch.CheckResponse{
				Decision: audiowatch.DecisionIgnore,
				Reason:   "owned_by_another_user",
			}, nil
		}
		switch existing.Status {
		case "uploaded", "purged", "ignored", "rejected":
			return audiowatch.CheckResponse{
				Decision: audiowatch.DecisionIgnore,
				Reason:   "already_" + existing.Status,
			}, nil
		case "approved":
			mode := existing.Mode
			if mode == "" {
				mode = audiowatch.ModeMeeting
			}
			return audiowatch.CheckResponse{
				Decision:   audiowatch.DecisionUpload,
				Mode:       mode,
				MeetingUID: existing.MeetingUID,
				Reason:     "admin_approved",
			}, nil
		case "pending":
			if !existing.CreatedAt.IsZero() && time.Since(existing.CreatedAt) > audioApprovalTTL {
				_ = o.store.UpdateAudioIngestStatus(ctx, sha, "ignored", "approval_expired")
				return audiowatch.CheckResponse{
					Decision: audiowatch.DecisionIgnore,
					Reason:   "approval_expired",
				}, nil
			}
			return audiowatch.CheckResponse{
				Decision:      audiowatch.DecisionPending,
				Mode:          existing.Mode,
				MeetingUID:    existing.MeetingUID,
				Reason:        "awaiting_admin_approval",
				RetryAfterSec: audioRetryPendingSecs,
			}, nil
		}
	}

	// 2. Global pause check.
	if paused, err := o.store.IsPaused(ctx); err != nil {
		return audiowatch.CheckResponse{}, err
	} else if paused {
		return audiowatch.CheckResponse{
			Decision: audiowatch.DecisionIgnore,
			Reason:   "paused",
		}, nil
	}

	// 3. Calendar overlap match with +-15-minute grace buffer & exact-overlap-first ranking.
	candidates, err := o.findOverlappingMeetings(ctx, req.StartUTC.UTC(), req.EndUTC.UTC())
	if err != nil {
		return audiowatch.CheckResponse{}, err
	}

	// Roster-verified calendar matching: when uploader identity is known, never bind a personal upload
	// to a concurrent calendar meeting unless the uploader appears on that meeting's invite roster.
	rosterRejected := false
	if ownerUserID > 0 && len(candidates) > 0 {
		uploaderEmails := o.lookupUserEmails(ctx, ownerUserID)
		if len(uploaderEmails) > 0 {
			verified := make([]matchedCalendarCandidate, 0, len(candidates))
			for _, c := range candidates {
				hasRoster := len(c.Meeting.Attendees) > 0 || strings.TrimSpace(c.Meeting.OrganizerEmail) != ""
				if !hasRoster || meetingIncludesAnyEmail(c.Meeting, uploaderEmails) {
					verified = append(verified, c)
				}
			}
			if len(verified) == 0 {
				rosterRejected = true
			}
			candidates = verified
		}
	}

	if len(candidates) > 0 {
		// Multi-meeting bleed guardrail: if one recording spans >= 5m exact overlap across multiple
		// distinct meetings where at least one is opt-out or sensitive, fail closed to quarantine.
		if spansMixedMeetings(candidates) {
			return o.routeUnscheduledAudioForUser(ctx, ownerUserID, sha, req, "multi_meeting_bleed_quarantine")
		}

		best := candidates[0]

		// 4. Recall.ai or prior upload deduplication.
		if captured, cErr := o.isMeetingAlreadyCaptured(ctx, best.Meeting); cErr == nil && captured {
			_, _ = o.store.UpsertAudioIngest(ctx, store.AudioIngest{
				SHA256:      sha,
				MeetingUID:  best.Meeting.UID,
				Mode:        audiowatch.ModeMeeting,
				Status:      "ignored",
				Device:      req.Device,
				DurationSec: req.DurationSec,
				Reason:      "already_captured_by_recall",
				OwnerUserID: ownerUserID,
				Visibility:  "attendees_only",
			})
			return audiowatch.CheckResponse{
				Decision:   audiowatch.DecisionIgnore,
				MeetingUID: best.Meeting.UID,
				Reason:     "already_captured_by_recall",
			}, nil
		}

		// 5. Matched scheduled meeting -> always auto-upload local recordings (explicit user
		// capture overrides schedule-only / OPT-PARTICIPANT and external-attendee gates, which
		// remain enforced for online Recall.ai bot auto-join).
		uploadReason := "matched_whitelisted_in_person_meeting"
		switch {
		case best.OptOut && best.Sensitive:
			uploadReason = "matched_schedule_only_external_auto_upload"
		case best.OptOut:
			uploadReason = "matched_schedule_only_auto_upload"
		case best.Sensitive:
			uploadReason = "matched_external_meeting_auto_upload"
		}
		_, _ = o.store.UpsertAudioIngest(ctx, store.AudioIngest{
			SHA256:      sha,
			MeetingUID:  best.Meeting.UID,
			Mode:        audiowatch.ModeMeeting,
			Status:      "approved",
			Device:      req.Device,
			DurationSec: req.DurationSec,
			Reason:      uploadReason,
			OwnerUserID: ownerUserID,
			Visibility:  "attendees_only",
		})
		return audiowatch.CheckResponse{
			Decision:   audiowatch.DecisionUpload,
			Mode:       audiowatch.ModeMeeting,
			MeetingUID: best.Meeting.UID,
			Reason:     uploadReason,
		}, nil
	}

	// 8. Unscheduled spontaneous recording routing (Design A default: ephemeral /tmp quarantine).
	reason := "unscheduled_spontaneous_recording"
	if rosterRejected {
		reason = "owner_not_on_meeting_roster"
	}
	return o.routeUnscheduledAudioForUser(ctx, ownerUserID, sha, req, reason)
}

func (o *Orchestrator) routeUnscheduledAudioForUser(ctx context.Context, ownerUserID int64, sha string, req audiowatch.CheckRequest, reason string) (audiowatch.CheckResponse, error) {
	mode := strings.ToLower(strings.TrimSpace(o.wl.UnscheduledAudioMode))
	if mode == "" {
		mode = config.UnscheduledAudioQuarantine
	}
	switch mode {
	case config.UnscheduledAudioIgnore:
		_, _ = o.store.UpsertAudioIngest(ctx, store.AudioIngest{
			SHA256:      sha,
			Mode:        audiowatch.ModeQuarantine,
			Status:      "ignored",
			Device:      req.Device,
			DurationSec: req.DurationSec,
			Reason:      "unscheduled_ignored_by_policy",
			OwnerUserID: ownerUserID,
			Visibility:  "uploader_only",
		})
		return audiowatch.CheckResponse{
			Decision: audiowatch.DecisionIgnore,
			Reason:   "unscheduled_ignored_by_policy",
		}, nil
	case config.UnscheduledAudioAskAdmin:
		title := fmt.Sprintf("Unscheduled recording (%d min, %s)", (req.DurationSec+30)/60, req.StartUTC.UTC().Format("2006-01-02 15:04 UTC"))
		return o.queueAudioUploadApprovalForUser(ctx, ownerUserID, sha, req, "", audiowatch.ModeQuarantine, title, "unscheduled recording requires approval")
	default: // quarantine (Design A)
		_, _ = o.store.UpsertAudioIngest(ctx, store.AudioIngest{
			SHA256:      sha,
			Mode:        audiowatch.ModeQuarantine,
			Status:      "approved",
			Device:      req.Device,
			DurationSec: req.DurationSec,
			Reason:      reason,
			OwnerUserID: ownerUserID,
			Visibility:  "uploader_only",
		})
		return audiowatch.CheckResponse{
			Decision: audiowatch.DecisionUpload,
			Mode:     audiowatch.ModeQuarantine,
			Reason:   reason,
		}, nil
	}
}

func (o *Orchestrator) queueAudioUploadApprovalForUser(ctx context.Context, ownerUserID int64, sha string, req audiowatch.CheckRequest, meetingUID, mode, title, why string) (audiowatch.CheckResponse, error) {
	metaBytes, _ := json.Marshal(audioUploadApprovalMeta{
		SHA256:      sha,
		MeetingUID:  meetingUID,
		Mode:        mode,
		Device:      req.Device,
		DurationSec: req.DurationSec,
		Title:       title,
	})
	label := strings.TrimSpace(title)
	if label == "" {
		label = "Local Audio Recording"
	}
	mins := (req.DurationSec + 30) / 60
	body := fmt.Sprintf("Upload local recording to GhostTeam?\nMeeting: %s\nDuration: %d min · Device: %s\nGate: %s",
		label, mins, strings.TrimSpace(req.Device), strings.TrimSpace(why))
	vis := "attendees_only"
	if mode == audiowatch.ModeQuarantine {
		vis = "uploader_only"
	}
	aprID, err := o.store.CreateApproval(ctx, store.Approval{
		Kind:         "audio_upload",
		TargetUserID: ownerUserID,
		TicketID:     "audio:" + sha[:12],
		Body:         body,
		MetadataJSON: string(metaBytes),
	})
	if err != nil {
		return audiowatch.CheckResponse{}, err
	}
	_, _ = o.store.UpsertAudioIngest(ctx, store.AudioIngest{
		SHA256:      sha,
		MeetingUID:  meetingUID,
		Mode:        mode,
		Status:      "pending",
		ApprovalID:  aprID,
		Device:      req.Device,
		DurationSec: req.DurationSec,
		Reason:      why,
		OwnerUserID: ownerUserID,
		Visibility:  vis,
	})
	// Keep personal/unscheduled quarantine approval prompts scoped strictly to the uploader when identified.
	if mode == audiowatch.ModeQuarantine && ownerUserID > 0 && o.tg != nil {
		if u, ok := o.wl.LookupUser(ownerUserID); ok && u.Tier != config.TierNeverDM {
			_, _ = o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID: ownerUserID,
				Kind:   policy.KindDirectReply,
				Text:   truncateRunes(fmt.Sprintf("[Audio Upload Approval %s]\n%s", aprID, body), o.directReplyLimit()),
			}, nil)
		}
	} else {
		o.notifyAdminsApproval(ctx, aprID, "Local Audio Upload", body)
	}
	return audiowatch.CheckResponse{
		Decision:      audiowatch.DecisionPending,
		Mode:          mode,
		MeetingUID:    meetingUID,
		Reason:        "awaiting_admin_approval",
		RetryAfterSec: audioRetryPendingSecs,
	}, nil
}

// ValidateLocalAudioUpload re-verifies server-side authorization before accepting streamed MP3 bytes.
func (o *Orchestrator) ValidateLocalAudioUpload(ctx context.Context, sha256Hex, mode, meetingUID string, manual bool) (string, string, error) {
	return o.ValidateLocalAudioUploadForUser(ctx, 0, sha256Hex, mode, meetingUID, manual)
}

// ValidateLocalAudioUploadForUser re-verifies authorization and immutable uploader ownership before accepting MP3 bytes.
func (o *Orchestrator) ValidateLocalAudioUploadForUser(ctx context.Context, ownerUserID int64, sha256Hex, mode, meetingUID string, manual bool) (string, string, error) {
	if paused, _ := o.store.IsPaused(ctx); paused {
		return "", "", policy.ErrSystemPaused
	}
	sha := strings.ToLower(strings.TrimSpace(sha256Hex))
	if !isValidHexSHA(sha) {
		return "", "", errors.New("valid hex sha256 is required")
	}
	if manual {
		if mode != audiowatch.ModeMeeting && mode != audiowatch.ModeQuarantine {
			mode = audiowatch.ModeQuarantine
		}
		return mode, strings.TrimSpace(meetingUID), nil
	}
	existing, err := o.store.GetAudioIngest(ctx, sha)
	if err != nil {
		return "", "", errors.New("audio sha256 not pre-authorized via /api/audio/check")
	}
	if existing.OwnerUserID > 0 && ownerUserID > 0 && existing.OwnerUserID != ownerUserID {
		return "", "", errors.New("audio sha256 is owned by another user")
	}
	if existing.Status != "approved" {
		return "", "", fmt.Errorf("audio sha256 status %q is not approved for upload", existing.Status)
	}
	resolvedMode := existing.Mode
	if resolvedMode == "" {
		resolvedMode = mode
	}
	if resolvedMode == "" {
		resolvedMode = audiowatch.ModeQuarantine
	}
	resolvedUID := existing.MeetingUID
	if resolvedUID == "" {
		resolvedUID = strings.TrimSpace(meetingUID)
	}
	return resolvedMode, resolvedUID, nil
}

func isValidHexSHA(s string) bool {
	if len(s) < 16 || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// IngestLocalAudio processes a streamed local MP3 recording in either scheduled meeting mode or
// ephemeral /tmp quarantine mode with gemini-decision-2 calibrated triage and guaranteed raw purge.
func (o *Orchestrator) IngestLocalAudio(ctx context.Context, in LocalAudioUploadInput) (audiowatch.UploadResponse, error) {
	sha := strings.ToLower(strings.TrimSpace(in.SHA256))
	if sha == "" || len(sha) < 16 {
		return audiowatch.UploadResponse{}, errors.New("valid sha256 is required")
	}
	if in.Mode == audiowatch.ModeQuarantine {
		return o.ingestQuarantineAudio(ctx, sha, in)
	}
	return o.ingestScheduledMeetingAudio(ctx, sha, in)
}

func (o *Orchestrator) ingestScheduledMeetingAudio(ctx context.Context, sha string, in LocalAudioUploadInput) (audiowatch.UploadResponse, error) {
	botID := "local_" + sha[:16]
	botLockAny, _ := o.botLocks.LoadOrStore(botID, &sync.Mutex{})
	botLock := botLockAny.(*sync.Mutex)
	botLock.Lock()
	defer botLock.Unlock()

	title := strings.TrimSpace(in.Title)
	var participants []string
	var attendeeEmails []string
	if in.MeetingUID != "" {
		if m, err := o.store.GetMeeting(ctx, in.MeetingUID); err == nil {
			if title == "" {
				title = m.Summary
			}
			participants = o.resolveParticipantNames(ctx, m.Attendees)
			attendeeEmails = append(attendeeEmails, m.Attendees...)
			if strings.TrimSpace(m.OrganizerEmail) != "" {
				attendeeEmails = append(attendeeEmails, m.OrganizerEmail)
			}
		}
	}
	if title == "" {
		title = "In-Person Meeting (" + sha[:8] + ")"
	}

	// Move uploaded MP3 into persistent meeting media dir when configured.
	finalPath := in.AudioPath
	if o.mediaDir != "" && in.AudioPath != "" {
		if err := os.MkdirAll(o.mediaDir, 0o700); err == nil {
			dst := filepath.Join(o.mediaDir, sanitizeAudioFilename(botID)+".mp3")
			if dst != in.AudioPath {
				if raw, rErr := os.ReadFile(in.AudioPath); rErr == nil {
					if wErr := os.WriteFile(dst, raw, 0o600); wErr == nil {
						_ = os.Remove(in.AudioPath)
						finalPath = dst
					}
				}
			}
		}
	}

	retDays := 30
	if o.wl != nil && o.wl.RawMediaRetentionDays > 0 {
		retDays = o.wl.RawMediaRetentionDays
	}
	art, err := o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:          botID,
		MeetingUID:     in.MeetingUID,
		Title:          title,
		Participants:   participants,
		AttendeeEmails: attendeeEmails,
		AudioPath:      finalPath,
		AudioBytes:     in.AudioBytes,
		SourceKind:     "http_upload",
		OwnerUserID:    in.OwnerUserID,
		Visibility:     "attendees_only",
		RawExpiresAt:   time.Now().UTC().Add(time.Duration(retDays) * 24 * time.Hour).Format(time.RFC3339),
		LastEvent:      "local_audio.uploaded",
	})
	if err != nil {
		return audiowatch.UploadResponse{}, err
	}

	transcript, err := o.transcribeMP3File(ctx, botID, title, participants, finalPath)
	if err != nil {
		return audiowatch.UploadResponse{}, err
	}
	if strings.TrimSpace(transcript) != "" {
		art, _ = o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
			BotID:              botID,
			Transcript:         strings.TrimSpace(transcript),
			AudioTranscribedAt: time.Now().UTC().Format(time.RFC3339),
		})
	}

	if err := o.finalizeMeetingArtifact(ctx, art); err != nil {
		return audiowatch.UploadResponse{}, err
	}

	_, _ = o.store.UpsertAudioIngest(ctx, store.AudioIngest{
		SHA256:      sha,
		MeetingUID:  in.MeetingUID,
		Mode:        audiowatch.ModeMeeting,
		Status:      "uploaded",
		Device:      in.Device,
		DurationSec: in.DurationSec,
		Reason:      "meeting_transcribed",
	})
	return audiowatch.UploadResponse{
		Status:     "processed",
		SHA256:     sha,
		Mode:       audiowatch.ModeMeeting,
		MeetingUID: in.MeetingUID,
		Reason:     "meeting_transcribed",
	}, nil
}

func (o *Orchestrator) ingestQuarantineAudio(ctx context.Context, sha string, in LocalAudioUploadInput) (audiowatch.UploadResponse, error) {
	// Always remove the ephemeral /tmp upload file when finished.
	if in.AudioPath != "" {
		defer func() {
			_ = os.Remove(in.AudioPath)
		}()
	}

	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = fmt.Sprintf("Spontaneous Recording (%s)", sha[:8])
	}

	botID := "local_" + sha[:16]
	transcript, err := o.transcribeMP3File(ctx, "quarantine_"+sha[:12], title, nil, in.AudioPath)
	if err != nil {
		o.notifyAdminsHTML(ctx, fmt.Sprintf("<b>Local Audio Transcription Failed</b>\n• Recording <code>%s</code> (%d min) failed transcription and will retry.", html.EscapeString(sha[:12]), (in.DurationSec+30)/60))
		return audiowatch.UploadResponse{Status: "failed", SHA256: sha, Mode: audiowatch.ModeQuarantine, Reason: "quarantine_transcribe_failed"}, err
	}

	// Score via gemini-decision-2 calibrated probabilities as an advisory routing signal.
	// Local recordings are always retained and processed even when the classifier partially
	// approves, rejects, or errors; non-clean recordings stay strictly uploader_only so private
	// or sensitive content never leaks to the shared Master Book or team channels.
	var scores AudioQuarantineScores
	hasScores := false
	scoreNote := "classifier_unavailable"
	if classifier, ok := o.gate.(AudioQuarantineClassifier); ok {
		if s, cErr := classifier.ClassifyAudioQuarantine(ctx, transcript); cErr == nil {
			scores = s
			hasScores = true
			scoreNote = fmt.Sprintf("rel=%.2f safe=%.2f exec=%.2f priv=%.2f", s.ProjectRelevant, s.SafeForTeamBook, s.ConfidentialExec, s.PersonalPrivate)
		} else {
			scoreNote = "classifier_error"
			o.log.Warn("quarantine classifier error; retaining recording privately", "sha", sha[:12], "err", cErr)
		}
	}

	retDays := 30
	if o.wl != nil && o.wl.RawMediaRetentionDays > 0 {
		retDays = o.wl.RawMediaRetentionDays
	}
	rawExpiresAt := time.Now().UTC().Add(time.Duration(retDays) * 24 * time.Hour).Format(time.RFC3339)

	// Bucket 2: Clean spontaneous project chat -> promote to shared meeting artifact, Master Book & team recap flow.
	if hasScores && scores.ProjectRelevant >= 0.80 && scores.SafeForTeamBook >= 0.80 && scores.ConfidentialExec < 0.20 && scores.PersonalPrivate < 0.20 {
		art, _ := o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
			BotID:              botID,
			Title:              title,
			Transcript:         strings.TrimSpace(transcript),
			AudioBytes:         in.AudioBytes,
			SourceKind:         "local_quarantine",
			OwnerUserID:        in.OwnerUserID,
			Visibility:         "attendees_only",
			RawExpiresAt:       rawExpiresAt,
			LastEvent:          "local_quarantine.promoted",
			AudioTranscribedAt: time.Now().UTC().Format(time.RFC3339),
		})
		if err := o.finalizeMeetingArtifact(ctx, art); err != nil {
			return audiowatch.UploadResponse{}, err
		}
		_, _ = o.store.UpsertAudioIngest(ctx, store.AudioIngest{
			SHA256:      sha,
			Mode:        audiowatch.ModeQuarantine,
			Status:      "uploaded",
			Device:      in.Device,
			DurationSec: in.DurationSec,
			OwnerUserID: in.OwnerUserID,
			Visibility:  "attendees_only",
			Reason:      fmt.Sprintf("quarantine_clean_promoted (%s)", scoreNote),
		})
		return audiowatch.UploadResponse{
			Status: "processed",
			SHA256: sha,
			Mode:   audiowatch.ModeQuarantine,
			Reason: "quarantine_clean_promoted",
		}, nil
	}

	// All other buckets (mixed/partial approval, low project relevance/personal, or classifier error):
	// retain the full transcript and private summary strictly as uploader_only so zero user recordings are lost.
	art, _ := o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:              botID,
		Title:              title,
		Transcript:         strings.TrimSpace(transcript),
		AudioBytes:         in.AudioBytes,
		SourceKind:         "local_quarantine",
		OwnerUserID:        in.OwnerUserID,
		Visibility:         "uploader_only",
		RawExpiresAt:       rawExpiresAt,
		LastEvent:          "local_quarantine.retained_private",
		AudioTranscribedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err := o.finalizeMeetingArtifact(ctx, art); err != nil {
		return audiowatch.UploadResponse{}, err
	}

	// For mixed project + sensitive remarks, also prepare a 1-tap sanitized brief approval card so
	// safe project takeaways can still be promoted to the shared Master Book on human approval.
	isMixedProject := hasScores && !(scores.ProjectRelevant < 0.35 || (scores.PersonalPrivate >= 0.40 && scores.ProjectRelevant < 0.70))
	if isMixedProject {
		if sanitizer, hasSanitizer := o.synth.(QuarantineSanitizer); hasSanitizer {
			if sanitized, sErr := sanitizer.SanitizeQuarantineTranscript(ctx, title, transcript); sErr == nil && strings.TrimSpace(sanitized) != "" {
				metaBytes, _ := json.Marshal(quarantineBriefApprovalMeta{
					SHA256:      sha,
					Title:       title,
					Device:      in.Device,
					DurationSec: in.DurationSec,
					Scores:      scores,
				})
				aprID, aErr := o.store.CreateApproval(ctx, store.Approval{
					Kind:         "quarantine_brief",
					TargetUserID: in.OwnerUserID,
					TicketID:     "qbrief:" + sha[:12],
					Body:         strings.TrimSpace(sanitized),
					MetadataJSON: string(metaBytes),
				})
				if aErr == nil {
					_, _ = o.store.UpsertAudioIngest(ctx, store.AudioIngest{
						SHA256:      sha,
						Mode:        audiowatch.ModeQuarantine,
						Status:      "uploaded",
						ApprovalID:  aprID,
						Device:      in.Device,
						DurationSec: in.DurationSec,
						OwnerUserID: in.OwnerUserID,
						Visibility:  "uploader_only",
						Reason:      fmt.Sprintf("retained_private_sanitized_pending_approval (%s)", scoreNote),
					})
					sanitizedHTML := markdownToTelegramHTML(sanitized)
					if in.OwnerUserID > 0 && o.tg != nil {
						if u, ok := o.wl.LookupUser(in.OwnerUserID); ok && u.Tier != config.TierNeverDM {
							headerHTML := fmt.Sprintf("<b>Sanitized Brief</b> <code>%s</code>\n<i>Saved privately, %d min, rel %.2f, exec %.2f</i>\n\n",
								html.EscapeString(aprID), (in.DurationSec+30)/60, scores.ProjectRelevant, scores.ConfidentialExec)
							var markup *telegram.InlineKeyboardMarkup
							footerHTML := ""
							if u.Tier == config.TierPilotAdmin {
								markup = &telegram.InlineKeyboardMarkup{
									InlineKeyboard: [][]telegram.InlineKeyboardButton{
										{
											{Text: "Approve", CallbackData: "approve:" + aprID},
											{Text: "Reject", CallbackData: "reject:" + aprID},
										},
									},
								}
								if o.publicBaseURL != "" {
									dashURL := strings.TrimRight(o.publicBaseURL, "/") + "/"
									footerHTML = fmt.Sprintf("\n\n<a href=\"%s\">Review &amp; edit</a>", html.EscapeString(dashURL))
								}
							}
							limit := o.directReplyLimit()
							bodyBudget := limit - utf8.RuneCountInString(headerHTML) - utf8.RuneCountInString(footerHTML)
							var dmText string
							if bodyBudget > 80 {
								dmText = headerHTML + truncateTelegramHTML(sanitizedHTML, bodyBudget) + footerHTML
							} else {
								dmText = truncateTelegramHTML(headerHTML+sanitizedHTML+footerHTML, limit)
							}
							_, _ = o.tg.SendMessage(ctx, policy.TelegramRequest{
								ChatID:    in.OwnerUserID,
								Kind:      policy.KindDirectReply,
								Text:      dmText,
								ParseMode: "HTML",
							}, markup)
						}
					} else {
						preview := fmt.Sprintf("<i>Saved privately, %d min, rel %.2f, exec %.2f</i>\n\n%s",
							(in.DurationSec+30)/60, scores.ProjectRelevant, scores.ConfidentialExec, sanitizedHTML)
						o.notifyAdminsApproval(ctx, aprID, "Sanitized Spontaneous Brief", preview)
					}
					return audiowatch.UploadResponse{
						Status: "processed",
						SHA256: sha,
						Mode:   audiowatch.ModeQuarantine,
						Reason: "retained_private_sanitized_pending_approval",
					}, nil
				}
			}
		}
	}

	_, _ = o.store.UpsertAudioIngest(ctx, store.AudioIngest{
		SHA256:      sha,
		Mode:        audiowatch.ModeQuarantine,
		Status:      "uploaded",
		Device:      in.Device,
		DurationSec: in.DurationSec,
		OwnerUserID: in.OwnerUserID,
		Visibility:  "uploader_only",
		Reason:      fmt.Sprintf("retained_private_only (%s)", scoreNote),
	})
	return audiowatch.UploadResponse{
		Status: "processed",
		SHA256: sha,
		Mode:   audiowatch.ModeQuarantine,
		Reason: "retained_private_only",
	}, nil
}

func (o *Orchestrator) completeAudioUploadApproval(ctx context.Context, apr store.Approval, status string) error {
	var meta audioUploadApprovalMeta
	if err := json.Unmarshal([]byte(apr.MetadataJSON), &meta); err != nil || strings.TrimSpace(meta.SHA256) == "" {
		return nil
	}
	nextStatus := "rejected"
	reason := "admin_rejected"
	if status == "approved" {
		nextStatus = "approved"
		reason = "admin_approved"
	}
	return o.store.UpdateAudioIngestStatus(ctx, meta.SHA256, nextStatus, reason)
}

func (o *Orchestrator) executeQuarantineBriefApproval(ctx context.Context, apr store.Approval) error {
	var meta quarantineBriefApprovalMeta
	_ = json.Unmarshal([]byte(apr.MetadataJSON), &meta)
	title := strings.TrimSpace(meta.Title)
	if title == "" {
		title = "Sanitized Spontaneous Debrief"
	}
	body := strings.TrimSpace(apr.Body)
	if body == "" {
		return nil
	}
	if o.compiler == nil {
		return nil
	}
	res, err := o.CompileAndApplyWithMeta(ctx, CompileMeta{
		SourceKind: "quarantine_brief",
		SourceRef:  apr.ID,
		Title:      title,
		EventTime:  time.Now().UTC(),
		RawContent: body,
	})
	if err != nil {
		return err
	}
	if len(res.UpdatedChapters) > 0 || res.QueuedPatches > 0 || res.AutoPatched > 0 {
		o.notifyAdminsHTML(ctx, fmt.Sprintf("<b>Sanitized Brief Compiled</b>\n• %s\n• Auto-patched: %d · Queued patches: %d",
			html.EscapeString(title), res.AutoPatched, res.QueuedPatches))
	}
	return nil
}

func (o *Orchestrator) transcribeMP3File(ctx context.Context, botID, title string, participants []string, audioPath string) (string, error) {
	if strings.TrimSpace(audioPath) == "" {
		return "", errors.New("audio path is empty")
	}
	mp3Bytes, err := os.ReadFile(audioPath)
	if err != nil {
		return "", fmt.Errorf("read local mp3: %w", err)
	}
	if len(mp3Bytes) == 0 {
		return "", errors.New("uploaded mp3 is empty")
	}
	audioLLM, ok := o.synth.(MeetingAudioTranscriber)
	if !ok {
		if o.synth == nil {
			return "", errors.New("audio synthesizer unavailable")
		}
		return o.synth.TranscribeVoice(ctx, mp3Bytes, "audio/mpeg")
	}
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
		BotID:        botID,
		Title:        title,
		Participants: participants,
		BookTOC:      toc,
		AudioPath:    audioPath,
		AudioBytes:   mp3Bytes,
		MimeType:     "audio/mpeg",
	}
	const autoSliceThresholdBytes = 64 << 20
	if len(mp3Bytes) > autoSliceThresholdBytes {
		if sliced, sErr := o.transcribeViaCloudRunSlices(ctx, audioLLM, req); sErr == nil && strings.TrimSpace(sliced) != "" {
			return sliced, nil
		}
	}
	refined, err := audioLLM.TranscribeMeetingAudio(ctx, req)
	if err != nil {
		if sliced, sErr := o.transcribeViaCloudRunSlices(ctx, audioLLM, req); sErr == nil && strings.TrimSpace(sliced) != "" {
			return sliced, nil
		}
		return "", err
	}
	return refined, nil
}

func (o *Orchestrator) finalizeMeetingArtifact(ctx context.Context, art store.MeetingArtifact) error {
	combinedText := buildArtifactGateText(art)
	if combinedText != "" && !art.ConflictChecked {
		check, err := o.gate.CheckContradiction(ctx, "", combinedText)
		if err != nil {
			return err
		}
		art, _ = o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
			BotID:           art.BotID,
			ConflictChecked: true,
		})
		if check.Conflict {
			label := art.Title
			if label == "" {
				label = "Meeting Transcript (" + art.BotID + ")"
			}
			return o.escalateConflict(ctx, config.User{DisplayName: label}, "", combinedText, check.Reason)
		}
	}

	if art.NotifiedAt == "" && strings.TrimSpace(art.Transcript) != "" {
		recap, sErr := o.synth.SummarizeMeeting(ctx, MeetingSummaryRequest{
			Title:        art.Title,
			BotID:        art.BotID,
			Participants: art.Participants,
			Transcript:   art.Transcript,
			AudioSaved:   art.AudioPath != "",
			AudioBytes:   art.AudioBytes,
		}, o.directReplyLimit())
		if sErr != nil || strings.TrimSpace(recap) == "" {
			recap, _ = (TemplateSynthesizer{}).SummarizeMeeting(ctx, MeetingSummaryRequest{
				Title:        art.Title,
				BotID:        art.BotID,
				Participants: art.Participants,
				Transcript:   art.Transcript,
				AudioSaved:   art.AudioPath != "",
				AudioBytes:   art.AudioBytes,
			}, o.directReplyLimit())
		}
		_, _ = o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
			BotID:      art.BotID,
			Summary:    recap,
			NotifiedAt: time.Now().UTC().Format(time.RFC3339),
		})
		if strings.EqualFold(strings.TrimSpace(art.Visibility), "uploader_only") {
			if art.OwnerUserID > 0 && o.tg != nil {
				_, _ = o.tg.SendMessage(ctx, policy.TelegramRequest{
					ChatID:    art.OwnerUserID,
					Kind:      policy.KindDirectReply,
					Text:      truncateTelegramHTML(recap, o.directReplyLimit()),
					ParseMode: "HTML",
				}, nil)
			}
			return nil
		}
		o.notifyAdminsHTML(ctx, recap)

		if art.CompiledAt == "" && combinedText != "" && o.compiler != nil {
			eventTime := art.CreatedAt
			if eventTime.IsZero() {
				eventTime = time.Now().UTC()
			}
			var updatedChapters, updatedLinks []string
			if cRes, cErr := o.CompileAndApplyWithMeta(ctx, CompileMeta{
				SourceKind:   "meeting",
				SourceRef:    art.BotID,
				Title:        art.Title,
				EventTime:    eventTime,
				Participants: art.Participants,
				RawContent:   combinedText,
			}); cErr == nil {
				updatedChapters = cRes.UpdatedChapters
				updatedLinks = cRes.UpdatedLinks
				_, _ = o.store.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
					BotID:      art.BotID,
					CompiledAt: time.Now().UTC().Format(time.RFC3339),
				})
			}
			shareLink, chapterLinksNote := o.buildMeetingMasterBookLinks(updatedLinks, updatedChapters)
			o.QueueGroupRecapApproval(ctx, "meeting_recap", "grp:mtg:"+art.BotID,
				art.Title, art.Participants, truncateRunes(recap+chapterLinksNote+"\n"+art.Transcript, 3000), shareLink)
			o.SendMeetingDebriefEmails(ctx, art, recap, chapterLinksNote, shareLink)
		}
	}
	return nil
}

func (o *Orchestrator) findOverlappingMeetings(ctx context.Context, recStart, recEnd time.Time) ([]matchedCalendarCandidate, error) {
	all, err := o.store.ListMeetings(ctx, "scheduled")
	if err != nil {
		return nil, err
	}
	recDur := recEnd.Sub(recStart)
	winStart := recStart.Add(-audioMatchBuffer)
	winEnd := recEnd.Add(audioMatchBuffer)

	var expanded []store.Meeting
	seenKey := make(map[string]struct{})
	for _, m := range all {
		if m.RRule != "" && strings.TrimSpace(m.RawICS) != "" {
			if ev, pErr := calendar.ParseICS(m.RawICS); pErr == nil {
				for _, occ := range ev.ExpandOccurrences(winStart.Add(-24*time.Hour), winEnd.Add(24*time.Hour)) {
					key := occ.InstanceKey()
					if _, dup := seenKey[key]; dup {
						continue
					}
					seenKey[key] = struct{}{}
					expanded = append(expanded, store.Meeting{
						UID:            key,
						Summary:        occ.Summary,
						OrganizerEmail: m.OrganizerEmail,
						Attendees:      m.Attendees,
						Location:       m.Location,
						MeetingURL:     m.MeetingURL,
						StartUTC:       occ.StartUTC,
						EndUTC:         occ.EndUTC,
						Status:         "scheduled",
						BotID:          m.BotID,
						RawICS:         m.RawICS,
					})
				}
				continue
			}
		}
		if m.StartUTC.IsZero() || m.EndUTC.IsZero() {
			continue
		}
		if _, dup := seenKey[m.UID]; dup {
			continue
		}
		seenKey[m.UID] = struct{}{}
		expanded = append(expanded, m)
	}

	var out []matchedCalendarCandidate
	for _, m := range expanded {
		rawOv := intervalOverlap(recStart, recEnd, m.StartUTC, m.EndUTC)
		padOv := intervalOverlap(recStart, recEnd, m.StartUTC.Add(-audioMatchBuffer), m.EndUTC.Add(audioMatchBuffer))
		if padOv <= 0 {
			continue
		}
		mtgDur := m.EndUTC.Sub(m.StartUTC)
		shorter := recDur
		if mtgDur > 0 && mtgDur < shorter {
			shorter = mtgDur
		}
		meetsThreshold := padOv >= audioMinOverlap || (shorter > 0 && float64(padOv)/float64(shorter) >= audioMinOverlapRatio)
		if !meetsThreshold {
			continue
		}
		var parsed calendar.Event
		if strings.TrimSpace(m.RawICS) != "" {
			parsed, _ = calendar.ParseICS(m.RawICS)
		}
		optOut := isScheduleOnlyOptOut(parsed, o.wl.EmailAddress)
		sensitive, why := o.classifyMeetingSensitivity(m)
		out = append(out, matchedCalendarCandidate{
			Meeting:       m,
			ParsedEvent:   parsed,
			RawOverlap:    rawOv,
			PaddedOverlap: padOv,
			OptOut:        optOut,
			Sensitive:     sensitive,
			SensitiveWhy:  why,
		})
	}

	// Rank by exact unpadded overlap first so back-to-back meetings never bleed into adjacent slots.
	sort.Slice(out, func(i, j int) bool {
		if out[i].RawOverlap != out[j].RawOverlap {
			return out[i].RawOverlap > out[j].RawOverlap
		}
		if out[i].PaddedOverlap != out[j].PaddedOverlap {
			return out[i].PaddedOverlap > out[j].PaddedOverlap
		}
		return out[i].Meeting.StartUTC.Before(out[j].Meeting.StartUTC)
	})
	return out, nil
}

func spansMixedMeetings(candidates []matchedCalendarCandidate) bool {
	if len(candidates) < 2 {
		return false
	}
	var strong []matchedCalendarCandidate
	for _, c := range candidates {
		if c.RawOverlap >= audioMinOverlap {
			strong = append(strong, c)
		}
	}
	if len(strong) < 2 {
		return false
	}
	hasRestricted := false
	hasClean := false
	for _, c := range strong {
		if c.OptOut || c.Sensitive {
			hasRestricted = true
		} else {
			hasClean = true
		}
	}
	return hasRestricted && hasClean
}

func (o *Orchestrator) isMeetingAlreadyCaptured(ctx context.Context, m store.Meeting) (bool, error) {
	if has, err := o.store.HasCapturedMeetingArtifact(ctx, m.UID); err == nil && has {
		return true, nil
	}
	if strings.TrimSpace(m.BotID) != "" {
		if art, err := o.store.GetMeetingArtifact(ctx, m.BotID); err == nil {
			if art.AudioTranscribedAt != "" || strings.TrimSpace(art.Transcript) != "" || art.AudioPath != "" {
				return true, nil
			}
		}
	}
	return false, nil
}

func isScheduleOnlyOptOut(ev calendar.Event, botEmail string) bool {
	if ev.IsOptionalAttendee(botEmail) {
		return true
	}
	descLower := strings.ToLower(ev.Description)
	for _, marker := range scheduleOnlyOptOutMarkers {
		if strings.Contains(descLower, marker) {
			return true
		}
	}
	return false
}

func (o *Orchestrator) classifyMeetingSensitivity(m store.Meeting) (bool, string) {
	botEmail := strings.ToLower(strings.TrimSpace(o.wl.EmailAddress))
	allEmails := make([]string, 0, len(m.Attendees)+1)
	if strings.TrimSpace(m.OrganizerEmail) != "" {
		allEmails = append(allEmails, m.OrganizerEmail)
	}
	allEmails = append(allEmails, m.Attendees...)

	for _, raw := range allEmails {
		addr := strings.ToLower(strings.TrimSpace(raw))
		if addr == "" || addr == botEmail {
			continue
		}
		if u, ok := o.wl.LookupEmail(addr); ok {
			if u.Tier == config.TierNeverDM || u.Tier == config.TierSponsorOnly {
				return true, fmt.Sprintf("restricted attendee tier (%s: %s)", u.DisplayName, u.Tier)
			}
			continue
		}
		if !o.wl.IsAllowedEmailDomain(addr) {
			return true, fmt.Sprintf("external attendee (%s)", addr)
		}
	}
	return false, ""
}

func (o *Orchestrator) resolveParticipantNames(_ context.Context, emails []string) []string {
	botEmail := strings.ToLower(strings.TrimSpace(o.wl.EmailAddress))
	var out []string
	seen := make(map[string]struct{})
	for _, raw := range emails {
		addr := strings.ToLower(strings.TrimSpace(raw))
		if addr == "" || addr == botEmail {
			continue
		}
		label := addr
		if u, ok := o.wl.LookupEmail(addr); ok && strings.TrimSpace(u.DisplayName) != "" {
			label = u.DisplayName
		}
		if _, dup := seen[label]; dup {
			continue
		}
		seen[label] = struct{}{}
		out = append(out, label)
	}
	return out
}

func intervalOverlap(aStart, aEnd, bStart, bEnd time.Time) time.Duration {
	start := aStart
	if bStart.After(start) {
		start = bStart
	}
	end := aEnd
	if bEnd.Before(end) {
		end = bEnd
	}
	if !end.After(start) {
		return 0
	}
	return end.Sub(start)
}

func sanitizeAudioFilename(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "local_audio"
	}
	return b.String()
}
