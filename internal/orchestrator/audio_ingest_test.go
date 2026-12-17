package orchestrator

import (
	"context"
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

	// 1) Opt-out meeting matched even when starting 10 min early (buffer test) -> ignore.
	dec1, err := orch.CheckLocalAudio(ctx, audiowatch.CheckRequest{
		SHA256: "aaaaaaaaaaaaaaaa1111111111111111", StartUTC: base.Add(-10 * time.Minute), EndUTC: base.Add(50 * time.Minute), DurationSec: 3600, Device: "mbp-14",
	})
	if err != nil || dec1.Decision != audiowatch.DecisionIgnore || dec1.Reason != "schedule_only_opt_out" {
		t.Fatalf("expected schedule_only_opt_out ignore, got %+v err=%v", dec1, err)
	}

	// 2) Back-to-back clean meeting (11:02-11:55) ranks exact overlap above padded opt-out neighbor -> upload meeting.
	dec2, err := orch.CheckLocalAudio(ctx, audiowatch.CheckRequest{
		SHA256: "bbbbbbbbbbbbbbbb2222222222222222", StartUTC: cleanStart.Add(2 * time.Minute), EndUTC: cleanStart.Add(55 * time.Minute), DurationSec: 3180, Device: "mbp-14",
	})
	if err != nil || dec2.Decision != audiowatch.DecisionUpload || dec2.Mode != audiowatch.ModeMeeting || dec2.MeetingUID != "uid-clean" {
		t.Fatalf("expected clean meeting upload for uid-clean, got %+v err=%v", dec2, err)
	}

	// 3) Forgot to stop recording: spans 10:30-11:30 across opt-out + clean meeting -> fail closed to quarantine!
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

func TestCheckLocalAudio_SensitiveMeetingApprovalRoundTrip(t *testing.T) {
	ctx := context.Background()
	orch, st, tg, _ := newAudioTestOrchestrator(t, &fakeQuarantineGate{}, &fakeAudioSynth{}, config.UnscheduledAudioQuarantine)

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
	if err != nil || dec1.Decision != audiowatch.DecisionPending || dec1.RetryAfterSec <= 0 {
		t.Fatalf("expected pending approval, got %+v err=%v", dec1, err)
	}
	if len(tg.sent) == 0 {
		t.Fatal("expected admin Telegram approval prompt")
	}

	// Second check while pending must deduplicate (not spam another approval card).
	beforeSent := len(tg.sent)
	dec2, err := orch.CheckLocalAudio(ctx, audiowatch.CheckRequest{
		SHA256: sha, StartUTC: start, EndUTC: start.Add(45 * time.Minute), DurationSec: 2700, Device: "mbp-14",
	})
	if err != nil || dec2.Decision != audiowatch.DecisionPending || len(tg.sent) != beforeSent {
		t.Fatalf("expected deduplicated pending without duplicate telegram alert, got %+v", dec2)
	}

	// Admin approves -> next check flips to upload!
	ing, err := st.GetAudioIngest(ctx, sha)
	if err != nil || ing.ApprovalID == "" {
		t.Fatalf("expected stored audio_ingest with approval id, got %+v err=%v", ing, err)
	}
	if _, err := orch.ReviewApproval(ctx, ing.ApprovalID, "approve", "", "", 1001); err != nil {
		t.Fatalf("ReviewApproval approve: %v", err)
	}
	dec3, err := orch.CheckLocalAudio(ctx, audiowatch.CheckRequest{
		SHA256: sha, StartUTC: start, EndUTC: start.Add(45 * time.Minute), DurationSec: 2700, Device: "mbp-14",
	})
	if err != nil || dec3.Decision != audiowatch.DecisionUpload || dec3.Mode != audiowatch.ModeMeeting {
		t.Fatalf("expected upload after admin approve, got %+v err=%v", dec3, err)
	}
}

func TestIngestQuarantineAudio_AllBucketsAndHardDelete(t *testing.T) {
	ctx := context.Background()

	writeTmpMP3 := func(t *testing.T) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "ephemeral.mp3")
		if err := os.WriteFile(p, []byte("ID3-fake-mp3-payload"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("non_project_purged_silently", func(t *testing.T) {
		gate := &fakeQuarantineGate{scores: AudioQuarantineScores{ProjectRelevant: 0.12, PersonalPrivate: 0.85}}
		synth := &fakeAudioSynth{transcript: "Personal dinner plans with family."}
		orch, st, tg, _ := newAudioTestOrchestrator(t, gate, synth, config.UnscheduledAudioQuarantine)
		tmp := writeTmpMP3(t)

		res, err := orch.IngestLocalAudio(ctx, LocalAudioUploadInput{
			SHA256: "1111111111111111aaaaaaaaaaaaaaaa", Mode: audiowatch.ModeQuarantine, AudioPath: tmp, AudioBytes: 20, DurationSec: 600,
		})
		if err != nil || res.Status != "purged" || res.Reason != "purged_non_project" {
			t.Fatalf("expected silent purge, got %+v err=%v", res, err)
		}
		if _, statErr := os.Stat(tmp); !os.IsNotExist(statErr) {
			t.Fatal("expected ephemeral /tmp MP3 to be hard-deleted")
		}
		if len(tg.sent) != 0 {
			t.Fatalf("expected zero telegram noise for personal recording, got %d messages", len(tg.sent))
		}
		if arts, _ := st.ListRecentMeetingArtifacts(ctx, 5); len(arts) != 0 {
			t.Fatalf("expected zero meeting artifacts retained, got %d", len(arts))
		}
	})

	t.Run("mixed_sensitive_sanitized_gated_and_purged", func(t *testing.T) {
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
		if err != nil || res.Status != "purged" || res.Reason != "sanitized_pending_approval" {
			t.Fatalf("expected sanitized_pending_approval purge, got %+v err=%v", res, err)
		}
		if _, statErr := os.Stat(tmp); !os.IsNotExist(statErr) {
			t.Fatal("expected raw MP3 hard-deleted after sanitization")
		}
		if synth.sanitizeN != 1 || len(tg.sent) == 0 {
			t.Fatalf("expected sanitizer call and admin approval ping, sanitizeN=%d sent=%d", synth.sanitizeN, len(tg.sent))
		}
		// Must NOT have compiled anything before admin approves!
		if comp.calls != 0 {
			t.Fatalf("expected 0 compiler calls before admin approval, got %d", comp.calls)
		}
		ing, err := st.GetAudioIngest(ctx, sha)
		if err != nil || ing.ApprovalID == "" {
			t.Fatalf("expected quarantine_brief approval id, got %+v err=%v", ing, err)
		}
		if _, err := orch.ReviewApproval(ctx, ing.ApprovalID, "approve", "", "", 1001); err != nil {
			t.Fatalf("approve quarantine_brief: %v", err)
		}
		if comp.calls != 1 {
			t.Fatalf("expected compiler invoked once after admin approval, got %d", comp.calls)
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
