package orchestrator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/audiowatch"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type fakeQuarantineGate struct {
	HeuristicGate
	scores AudioQuarantineScores
	err    error
	calls  int
}

func (f *fakeQuarantineGate) ClassifyAudioQuarantine(_ context.Context, _ string) (AudioQuarantineScores, error) {
	f.calls++
	if f.err != nil {
		return AudioQuarantineScores{}, f.err
	}
	return f.scores, nil
}

type fakeAudioSynth struct {
	TemplateSynthesizer
	transcript string
	sanitized  string
	sanitizeN  int
}

func (f *fakeAudioSynth) TranscribeMeetingAudio(_ context.Context, _ MeetingAudioRequest) (string, error) {
	return f.transcript, nil
}

func (f *fakeAudioSynth) SanitizeQuarantineTranscript(_ context.Context, _, _ string) (string, error) {
	f.sanitizeN++
	return f.sanitized, nil
}

func newAudioTestOrchestrator(t *testing.T, gate DecisionGate, synth Synthesizer, unscheduledMode string) (*Orchestrator, *store.Store, *fakeTG, *fakeCompiler) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wl := &config.Whitelist{
		TeamID:               "acme-pilot",
		BotHandle:            "@acme_bot",
		EmailAddress:         "agent@acme.example",
		GhostbookURL:         "https://book.example",
		AllowedEmailDomains:  []string{"acme.example"},
		UnscheduledAudioMode: unscheduledMode,
		Users: []config.User{
			{TelegramID: 1001, Handle: "@alice", DisplayName: "Alice", Emails: []string{"alice@acme.example"}, Tier: config.TierPilotAdmin, Timezone: "America/Los_Angeles"},
			{TelegramID: 1002, Handle: "@bob", DisplayName: "Bob", Emails: []string{"bob@acme.example"}, Tier: config.TierProactivePilot, Timezone: "America/Los_Angeles"},
			{TelegramID: 1003, Handle: "@exec", DisplayName: "Exec", Emails: []string{"exec@acme.example"}, Tier: config.TierNeverDM, Timezone: "America/Los_Angeles"},
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("validate whitelist: %v", err)
	}
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	mail := &fakeMail{pol: pol}
	comp := &fakeCompiler{}
	orch := New(Dependencies{
		Whitelist:   wl,
		Store:       st,
		Policy:      pol,
		Telegram:    tg,
		Email:       mail,
		Gate:        gate,
		Synthesizer: synth,
		Compiler:    comp,
		MediaDir:    filepath.Join(t.TempDir(), "media"),
	})
	return orch, st, tg, comp
}

func makeICS(uid, summary, desc, botRole string, attendees []string, start, end time.Time) string {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\n")
	b.WriteString("UID:" + uid + "\r\n")
	b.WriteString("SUMMARY:" + summary + "\r\n")
	if desc != "" {
		b.WriteString("DESCRIPTION:" + desc + "\r\n")
	}
	b.WriteString("DTSTART:" + start.UTC().Format("20060102T150405Z") + "\r\n")
	b.WriteString("DTEND:" + end.UTC().Format("20060102T150405Z") + "\r\n")
	b.WriteString("ORGANIZER:mailto:alice@acme.example\r\n")
	if botRole != "" {
		b.WriteString("ATTENDEE;ROLE=" + botRole + ":mailto:agent@acme.example\r\n")
	}
	for _, a := range attendees {
		b.WriteString("ATTENDEE;ROLE=REQ-PARTICIPANT:mailto:" + a + "\r\n")
	}
	b.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
	return b.String()
}

func TestCheckLocalAudio_BufferOptOutBackToBackAndBleed(t *testing.T) {
	ctx := context.Background()
	orch, st, _, _ := newAudioTestOrchestrator(t, &fakeQuarantineGate{}, &fakeAudioSynth{}, config.UnscheduledAudioQuarantine)

	base := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC) // 10:00 AM PST
	// 10:00-11:00: Opt-out schedule-only meeting (agent invited as OPT-PARTICIPANT).
	optOutICS := makeICS("uid-optout", "External Site Visit", "Schedule awareness only; no action needed.", "OPT-PARTICIPANT", []string{"bob@acme.example"}, base, base.Add(time.Hour))
	if err := st.UpsertMeeting(ctx, store.Meeting{
		UID: "uid-optout", Summary: "External Site Visit", OrganizerEmail: "alice@acme.example",
		Attendees: []string{"bob@acme.example", "agent@acme.example"},
		StartUTC:  base, EndUTC: base.Add(time.Hour), Status: "scheduled", RawICS: optOutICS,
	}); err != nil {
		t.Fatal(err)
	}

	// 11:00-12:00: Clean internal required meeting.
	cleanStart := base.Add(time.Hour)
	cleanICS := makeICS("uid-clean", "Product Sync", "Internal product design.", "REQ-PARTICIPANT", []string{"bob@acme.example"}, cleanStart, cleanStart.Add(time.Hour))
	if err := st.UpsertMeeting(ctx, store.Meeting{
		UID: "uid-clean", Summary: "Product Sync", OrganizerEmail: "alice@acme.example",
		Attendees: []string{"bob@acme.example", "agent@acme.example"},
		StartUTC:  cleanStart, EndUTC: cleanStart.Add(time.Hour), Status: "scheduled", RawICS: cleanICS,
	}); err != nil {
		t.Fatal(err)
	}

	// 1) Opt-out schedule-only meeting matched even when starting 10 min early (buffer test) -> auto-uploads!
	dec1, err := orch.CheckLocalAudio(ctx, audiowatch.CheckRequest{
		SHA256: "aaaaaaaaaaaaaaaa1111111111111111", StartUTC: base.Add(-10 * time.Minute), EndUTC: base.Add(50 * time.Minute), DurationSec: 3600, Device: "mbp-14",
	})
	if err != nil || dec1.Decision != audiowatch.DecisionUpload || dec1.Mode != audiowatch.ModeMeeting || dec1.MeetingUID != "uid-optout" || dec1.Reason != "matched_schedule_only_auto_upload" {
		t.Fatalf("expected matched_schedule_only_auto_upload, got %+v err=%v", dec1, err)
	}

	// 2) Back-to-back clean meeting (11:02-11:55) ranks exact overlap above padded opt-out neighbor -> upload meeting.
	dec2, err := orch.CheckLocalAudio(ctx, audiowatch.CheckRequest{
		SHA256: "bbbbbbbbbbbbbbbb2222222222222222", StartUTC: cleanStart.Add(2 * time.Minute), EndUTC: cleanStart.Add(55 * time.Minute), DurationSec: 3180, Device: "mbp-14",
	})
	if err != nil || dec2.Decision != audiowatch.DecisionUpload || dec2.Mode != audiowatch.ModeMeeting || dec2.MeetingUID != "uid-clean" {
		t.Fatalf("expected clean meeting upload for uid-clean, got %+v err=%v", dec2, err)
	}

	// 3) Forgot to stop recording: spans 10:30-11:30 across opt-out + clean meeting -> routes to quarantine upload!
	dec3, err := orch.CheckLocalAudio(ctx, audiowatch.CheckRequest{
		SHA256: "cccccccccccccccc3333333333333333", StartUTC: base.Add(30 * time.Minute), EndUTC: cleanStart.Add(30 * time.Minute), DurationSec: 3600, Device: "mbp-14",
	})
	if err != nil || dec3.Decision != audiowatch.DecisionUpload || dec3.Mode != audiowatch.ModeQuarantine || dec3.Reason != "multi_meeting_bleed_quarantine" {
		t.Fatalf("expected multi_meeting_bleed_quarantine, got %+v err=%v", dec3, err)
	}

	// 4) Recall.ai already captured uid-clean -> ignore duplicate local audio!
	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID: "recall_bot_1", MeetingUID: "uid-clean", Transcript: "Already captured.", AudioTranscribedAt: time.Now().UTC().Format(time.RFC3339),
	})
	dec4, err := orch.CheckLocalAudio(ctx, audiowatch.CheckRequest{
		SHA256: "dddddddddddddddd4444444444444444", StartUTC: cleanStart.Add(5 * time.Minute), EndUTC: cleanStart.Add(45 * time.Minute), DurationSec: 2400, Device: "mbp-14",
	})
	if err != nil || dec4.Decision != audiowatch.DecisionIgnore || dec4.Reason != "already_captured_by_recall" {
		t.Fatalf("expected already_captured_by_recall ignore, got %+v err=%v", dec4, err)
	}
}

func TestCheckLocalAudio_ExternalMeetingAutoUploads(t *testing.T) {
	ctx := context.Background()
	orch, st, _, _ := newAudioTestOrchestrator(t, &fakeQuarantineGate{}, &fakeAudioSynth{}, config.UnscheduledAudioQuarantine)

	start := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	ics := makeICS("uid-ext", "External Partner Sync", "Required sync", "REQ-PARTICIPANT", []string{"partner@external.org"}, start, start.Add(time.Hour))
	if err := st.UpsertMeeting(ctx, store.Meeting{
		UID: "uid-ext", Summary: "External Partner Sync", OrganizerEmail: "alice@acme.example",
		Attendees: []string{"partner@external.org", "agent@acme.example"},
		StartUTC:  start, EndUTC: start.Add(time.Hour), Status: "scheduled", RawICS: ics,
	}); err != nil {
		t.Fatal(err)
	}

	sha := "eeeeeeeeeeeeeeee5555555555555555"
	dec1, err := orch.CheckLocalAudio(ctx, audiowatch.CheckRequest{
		SHA256: sha, StartUTC: start, EndUTC: start.Add(45 * time.Minute), DurationSec: 2700, Device: "mbp-14",
	})
	if err != nil || dec1.Decision != audiowatch.DecisionUpload || dec1.Mode != audiowatch.ModeMeeting || dec1.MeetingUID != "uid-ext" || dec1.Reason != "matched_external_meeting_auto_upload" {
		t.Fatalf("expected immediate auto-upload for external meeting, got %+v err=%v", dec1, err)
	}
	ing, err := st.GetAudioIngest(ctx, sha)
	if err != nil || ing.Status != "approved" {
		t.Fatalf("expected stored audio_ingest approved, got %+v err=%v", ing, err)
	}
}

func TestIngestQuarantineAudio_AllBucketsRetained(t *testing.T) {
	ctx := context.Background()

	writeTmpMP3 := func(t *testing.T) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "ephemeral.mp3")
		if err := os.WriteFile(p, []byte("ID3-fake-mp3-payload"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("non_project_retained_privately", func(t *testing.T) {
		gate := &fakeQuarantineGate{scores: AudioQuarantineScores{ProjectRelevant: 0.12, PersonalPrivate: 0.85}}
		synth := &fakeAudioSynth{transcript: "Personal dinner plans with family."}
		orch, st, _, comp := newAudioTestOrchestrator(t, gate, synth, config.UnscheduledAudioQuarantine)
		tmp := writeTmpMP3(t)

		res, err := orch.IngestLocalAudio(ctx, LocalAudioUploadInput{
			SHA256: "1111111111111111aaaaaaaaaaaaaaaa", Mode: audiowatch.ModeQuarantine, AudioPath: tmp, AudioBytes: 20, DurationSec: 600, OwnerUserID: 1001,
		})
		if err != nil || res.Status != "processed" || res.Reason != "retained_private_only" {
			t.Fatalf("expected retained_private_only, got %+v err=%v", res, err)
		}
		if _, statErr := os.Stat(tmp); !os.IsNotExist(statErr) {
			t.Fatal("expected ephemeral /tmp MP3 to be deleted after processing")
		}
		if comp.calls != 0 {
			t.Fatalf("expected zero shared Master Book compiles for private recording, got %d", comp.calls)
		}
		arts, _ := st.ListRecentMeetingArtifacts(ctx, 5)
		if len(arts) != 1 || arts[0].Visibility != "uploader_only" || !strings.Contains(arts[0].Transcript, "Personal dinner plans") {
			t.Fatalf("expected 1 uploader_only artifact retained with transcript, got %+v", arts)
		}
	})

	t.Run("classifier_error_still_retained_privately", func(t *testing.T) {
		gate := &fakeQuarantineGate{err: errors.New("upstream classifier unavailable")}
		synth := &fakeAudioSynth{transcript: "Important hallway debrief notes."}
		orch, st, _, comp := newAudioTestOrchestrator(t, gate, synth, config.UnscheduledAudioQuarantine)
		tmp := writeTmpMP3(t)

		res, err := orch.IngestLocalAudio(ctx, LocalAudioUploadInput{
			SHA256: "4444444444444444dddddddddddddddd", Mode: audiowatch.ModeQuarantine, AudioPath: tmp, AudioBytes: 20, DurationSec: 600, OwnerUserID: 1001,
		})
		if err != nil || res.Status != "processed" || res.Reason != "retained_private_only" {
			t.Fatalf("expected retained_private_only on classifier error, got %+v err=%v", res, err)
		}
		if comp.calls != 0 {
			t.Fatalf("expected zero shared Master Book compiles on classifier error, got %d", comp.calls)
		}
		arts, _ := st.ListRecentMeetingArtifacts(ctx, 5)
		if len(arts) != 1 || arts[0].Visibility != "uploader_only" {
			t.Fatalf("expected 1 uploader_only artifact retained on classifier error, got %+v", arts)
		}
	})

	t.Run("mixed_sensitive_retained_privately_and_sanitized_gated", func(t *testing.T) {
		gate := &fakeQuarantineGate{scores: AudioQuarantineScores{
			ProjectRelevant: 0.88, ConfidentialExec: 0.35, PersonalPrivate: 0.05, SafeForTeamBook: 0.40,
		}}
		synth := &fakeAudioSynth{
			transcript: "Exec said confidential restructuring info. Also we should add filter pill to tab 2.",
			sanitized:  "- Add Mega-Cap vs. Mid-Size filter pill on Deals tab.",
		}
		orch, st, tg, comp := newAudioTestOrchestrator(t, gate, synth, config.UnscheduledAudioQuarantine)
		tmp := writeTmpMP3(t)

		sha := "2222222222222222bbbbbbbbbbbbbbbb"
		res, err := orch.IngestLocalAudio(ctx, LocalAudioUploadInput{
			SHA256: sha, Mode: audiowatch.ModeQuarantine, AudioPath: tmp, AudioBytes: 20, DurationSec: 1200,
		})
		if err != nil || res.Status != "processed" || res.Reason != "retained_private_sanitized_pending_approval" {
			t.Fatalf("expected retained_private_sanitized_pending_approval, got %+v err=%v", res, err)
		}
		if _, statErr := os.Stat(tmp); !os.IsNotExist(statErr) {
			t.Fatal("expected ephemeral /tmp MP3 deleted after processing")
		}
		if synth.sanitizeN != 1 || len(tg.sent) == 0 {
			t.Fatalf("expected sanitizer call and approval ping, sanitizeN=%d sent=%d", synth.sanitizeN, len(tg.sent))
		}
		if tg.sent[0].ParseMode != "HTML" {
			t.Fatalf("expected HTML parse mode on approval ping, got %+v", tg.sent[0])
		}
		if err := validateStrictTelegramHTML(tg.sent[0].Text); err != nil {
			t.Fatalf("approval ping invalid Telegram HTML (%v): %q", err, tg.sent[0].Text)
		}
		// Full transcript must be retained privately while shared Master Book still waits for human approval.
		arts, _ := st.ListRecentMeetingArtifacts(ctx, 5)
		if len(arts) != 1 || arts[0].Visibility != "uploader_only" {
			t.Fatalf("expected 1 uploader_only artifact retained before approval, got %+v", arts)
		}
		if comp.calls != 0 {
			t.Fatalf("expected 0 compiler calls before admin approval, got %d", comp.calls)
		}
		ing, err := st.GetAudioIngest(ctx, sha)
		if err != nil || ing.ApprovalID == "" || ing.Status != "uploaded" {
			t.Fatalf("expected uploaded audio_ingest with quarantine_brief approval id, got %+v err=%v", ing, err)
		}
		if _, err := orch.ReviewApproval(ctx, ing.ApprovalID, "approve", "", "", 1001); err != nil {
			t.Fatalf("approve quarantine_brief: %v", err)
		}
		if comp.calls != 1 {
			t.Fatalf("expected compiler invoked once after admin approval, got %d", comp.calls)
		}
	})

	t.Run("owner_sanitized_brief_dm_renders_telegram_html_without_raw_markdown", func(t *testing.T) {
		gate := &fakeQuarantineGate{scores: AudioQuarantineScores{
			ProjectRelevant: 0.86, ConfidentialExec: 0.41, PersonalPrivate: 0.05, SafeForTeamBook: 0.45,
		}}
		synth := &fakeAudioSynth{
			transcript: "Discussion on product scope and architecture with sensitive side notes.",
			sanitized: "* **Product Scope & Priorities**\n" +
				"  * Core architecture: context layer -> execution layer -> feedback loop.\n" +
				"  * Initial focus: index internal reports & deal pipeline.\n\n" +
				"* **Compliance Constraints**\n" +
				"  * Keep entity silos separated per legal rules.",
		}
		orch, _, tg, _ := newAudioTestOrchestrator(t, gate, synth, config.UnscheduledAudioQuarantine)
		tmp := writeTmpMP3(t)

		sha := "5555555555555555eeeeeeeeeeeeeeee"
		res, err := orch.IngestLocalAudio(ctx, LocalAudioUploadInput{
			SHA256: sha, Mode: audiowatch.ModeQuarantine, AudioPath: tmp, AudioBytes: 20, DurationSec: 3480, OwnerUserID: 1001,
		})
		if err != nil || res.Status != "processed" || res.Reason != "retained_private_sanitized_pending_approval" {
			t.Fatalf("unexpected ingest result: %+v err=%v", res, err)
		}
		if len(tg.sent) == 0 {
			t.Fatalf("expected sanitized brief DM to owner, got 0 messages")
		}
		var msg policy.TelegramRequest
		found := false
		for _, m := range tg.sent {
			if strings.Contains(m.Text, "Sanitized Brief") {
				msg = m
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected Sanitized Brief DM to owner, got %+v", tg.sent)
		}
		if msg.ChatID != 1001 || msg.ParseMode != "HTML" {
			t.Fatalf("expected HTML owner DM to 1001, got chat=%d parse_mode=%q", msg.ChatID, msg.ParseMode)
		}
		if err := validateStrictTelegramHTML(msg.Text); err != nil {
			t.Fatalf("owner sanitized brief DM invalid Telegram HTML (%v):\n%s", err, msg.Text)
		}
		if strings.Contains(msg.Text, "**") || strings.Contains(msg.Text, "\n* ") || strings.Contains(msg.Text, "  * ") {
			t.Fatalf("owner sanitized brief DM leaked raw Markdown:\n%s", msg.Text)
		}
		if !strings.Contains(msg.Text, "<b>Sanitized Brief</b>") || !strings.Contains(msg.Text, "• <b>Product Scope &amp; Priorities</b>") {
			t.Fatalf("owner sanitized brief DM missing expected HTML formatting:\n%s", msg.Text)
		}
	})

	t.Run("clean_spontaneous_promoted_and_tmp_deleted", func(t *testing.T) {
		gate := &fakeQuarantineGate{scores: AudioQuarantineScores{
			ProjectRelevant: 0.92, ConfidentialExec: 0.04, PersonalPrivate: 0.01, SafeForTeamBook: 0.91,
		}}
		synth := &fakeAudioSynth{transcript: "Whiteboard session: lock prototype tab order and test MAS guardrails."}
		orch, st, _, comp := newAudioTestOrchestrator(t, gate, synth, config.UnscheduledAudioQuarantine)
		tmp := writeTmpMP3(t)

		res, err := orch.IngestLocalAudio(ctx, LocalAudioUploadInput{
			SHA256: "3333333333333333cccccccccccccccc", Mode: audiowatch.ModeQuarantine, AudioPath: tmp, AudioBytes: 20, DurationSec: 900,
		})
		if err != nil || res.Status != "processed" || res.Reason != "quarantine_clean_promoted" {
			t.Fatalf("expected quarantine_clean_promoted, got %+v err=%v", res, err)
		}
		if _, statErr := os.Stat(tmp); !os.IsNotExist(statErr) {
			t.Fatal("expected /tmp MP3 deleted after promotion")
		}
		if comp.calls != 1 {
			t.Fatalf("expected compiler invoked once, got %d", comp.calls)
		}
		if arts, _ := st.ListRecentMeetingArtifacts(ctx, 5); len(arts) != 1 {
			t.Fatalf("expected 1 promoted meeting artifact, got %d", len(arts))
		}
	})
}

func TestReconcileUncompiledMeetings_ResumesInterruptedLocalAudio(t *testing.T) {
	ctx := context.Background()
	synth := &fakeAudioSynth{transcript: "Site visit takeaways: align API schemas and follow up next Tuesday."}
	orch, st, _, comp := newAudioTestOrchestrator(t, &fakeQuarantineGate{}, synth, config.UnscheduledAudioQuarantine)

	mp3Path := filepath.Join(t.TempDir(), "local_interrupted.mp3")
	if err := os.WriteFile(mp3Path, []byte("ID3-saved-meeting-mp3"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:      "local_deadbeef12345678",
		Title:      "In-Person Partner Visit",
		AudioPath:  mp3Path,
		AudioBytes: 21,
		SourceKind: "http_upload",
		Visibility: "attendees_only",
		LastEvent:  "local_audio.uploaded",
	})
	if err != nil {
		t.Fatalf("UpsertMeetingArtifact: %v", err)
	}

	// Simulate supervisor tick 5 minutes after the interrupted upload.
	futureNow := time.Now().UTC().Add(5 * time.Minute)
	recovered := orch.ReconcileUncompiledMeetings(ctx, futureNow)
	if recovered != 1 {
		t.Fatalf("expected 1 recovered meeting audio artifact, got %d", recovered)
	}
	if comp.calls != 1 {
		t.Fatalf("expected compiler invoked once after audio recovery, got %d", comp.calls)
	}
	art, err := st.GetMeetingArtifact(ctx, "local_deadbeef12345678")
	if err != nil {
		t.Fatalf("GetMeetingArtifact: %v", err)
	}
	if art.AudioTranscribedAt == "" || !strings.Contains(art.Transcript, "Site visit takeaways") || art.CompiledAt == "" {
		t.Fatalf("expected recovered artifact transcribed and compiled, got %+v", art)
	}

	// Subsequent tick must be a no-op because the artifact is now compiled.
	if again := orch.ReconcileUncompiledMeetings(ctx, futureNow.Add(5*time.Minute)); again != 0 {
		t.Fatalf("expected 0 on subsequent tick after compilation, got %d", again)
	}
}
