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
	"github.com/wjkoh/ghostteam/internal/cloudrun"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

type fakeDevTaskCloudRun struct {
	dispatched []cloudrun.JobRequest
	results    map[string][]byte
}

func (f *fakeDevTaskCloudRun) DispatchJob(_ context.Context, req cloudrun.JobRequest) (cloudrun.Execution, error) {
	f.dispatched = append(f.dispatched, req)
	taskID := req.TaskID
	if taskID == "" {
		taskID = "task_1"
	}
	return cloudrun.Execution{
		TaskID:       taskID,
		Kind:         req.Kind,
		Name:         "exec-" + taskID,
		ResultGCSURI: "gs://test-bucket/results/" + taskID + ".json",
	}, nil
}

func (f *fakeDevTaskCloudRun) ReadGCSResult(_ context.Context, uri string) ([]byte, error) {
	if b, ok := f.results[uri]; ok {
		return b, nil
	}
	return nil, os.ErrNotExist
}

func TestSubmitDevTaskSyncsPRAndTelegramDevCommand(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.SelfImproveRepos = []string{"acme/ghostteam"}
	st, err := store.Open(filepath.Join(t.TempDir(), "devtasks.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	cr := &fakeDevTaskCloudRun{results: make(map[string][]byte)}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, CloudRun: cr})
	ctx := context.Background()

	// 1. Disallowed repo fails closed.
	if _, err := orch.SubmitDevTask(ctx, 10001, "evil/repo", "Do something"); err == nil {
		t.Fatal("expected unlisted repo to be rejected")
	}

	// 2. Allowed repo via /dev command dispatches Cloud Run worker and creates tracked dev_task.
	if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: 10001, Type: "private"},
			From: &telegram.User{ID: 10001},
			Text: "/dev acme/ghostteam Add readiness metric",
		},
	}); err != nil {
		t.Fatalf("/dev command: %v", err)
	}
	tasks, err := st.ListDevTasks(ctx, 10001, 5)
	if err != nil || len(tasks) != 1 || tasks[0].Status != "working" || tasks[0].Repo != "acme/ghostteam" {
		t.Fatalf("expected 1 working dev_task, got %+v err=%v", tasks, err)
	}
	if len(cr.dispatched) != 1 || !strings.Contains(cr.dispatched[0].PayloadJSON, `"mode":"self_improve_pr"`) {
		t.Fatalf("expected self_improve_pr Cloud Run payload, got %+v", cr.dispatched)
	}

	// 3. ReconcileCloudRunPRJobs syncs PR URL, summary, and completed status back into dev_tasks.
	uri := "gs://test-bucket/results/" + tasks[0].ID + ".json"
	cr.results[uri] = []byte(`{"status":"completed","pr_url":"https://github.com/acme/ghostteam/pull/42","summary":"Added readiness metric with race tests."}`)
	if done := orch.ReconcileCloudRunPRJobs(ctx, time.Now().UTC()); done != 1 {
		t.Fatalf("expected 1 reconciled job, got %d", done)
	}
	updated, err := st.GetDevTask(ctx, tasks[0].ID)
	if err != nil || updated.Status != "completed" || updated.PRURL != "https://github.com/acme/ghostteam/pull/42" {
		t.Fatalf("expected dev_task synced with PR URL and completed status, got %+v err=%v", updated, err)
	}
}

type searchBookStub struct {
	fakeBookClient
	hit string
}

func (s *searchBookStub) Search(_ context.Context, _ string) (string, error) {
	return s.hit, nil
}

func TestAnswerExternalAgentQueryRespectsACLAndPause(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "ask_peer.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	book := &searchBookStub{hit: "Chapter 4: Direct wire settlement."}
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, GhostBook: book})
	ctx := context.Background()

	_, _ = st.CreatePrivateNote(ctx, store.PrivateNote{OwnerUserID: 10001, Sensitivity: "private_only", Content: "Alice secret note"})
	_, _ = st.CreatePrivateNote(ctx, store.PrivateNote{OwnerUserID: 10002, Sensitivity: "private_only", Content: "Bob secret note"})

	ansBob, err := orch.AnswerExternalAgentQuery(ctx, 10002, "settlement")
	if err != nil || !strings.Contains(ansBob, "Direct wire settlement") || !strings.Contains(ansBob, "Bob secret note") {
		t.Fatalf("unexpected Bob answer: %q err=%v", ansBob, err)
	}
	if strings.Contains(ansBob, "Alice secret note") {
		t.Fatalf("Bob must NEVER see Alice's private_only note: %q", ansBob)
	}
	if _, err := orch.AnswerExternalAgentQuery(ctx, 10004, "settlement"); !errors.Is(err, policy.ErrUserNeverDM) {
		t.Fatalf("never_dm_observer_only must be blocked, got %v", err)
	}
	_ = st.SetPaused(ctx, true, "test")
	if _, err := orch.AnswerExternalAgentQuery(ctx, 10001, "settlement"); !errors.Is(err, policy.ErrSystemPaused) {
		t.Fatalf("paused state must block external query, got %v", err)
	}
}

func TestAudioRosterVerificationOwnershipAndTTLPurge(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.UnscheduledAudioMode = config.UnscheduledAudioQuarantine
	wl.RawMediaRetentionDays = 14
	st, err := store.Open(filepath.Join(t.TempDir(), "audio_roster_ttl.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	mediaDir := t.TempDir()
	orch := New(Dependencies{Whitelist: wl, Store: st, Policy: pol, Telegram: tg, MediaDir: mediaDir})
	ctx := context.Background()

	// Scheduled meeting with ONLY Alice on the roster.
	start := time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC)
	end := start.Add(45 * time.Minute)
	_ = st.UpsertMeeting(ctx, store.Meeting{
		UID:            "mtg_alice_only",
		Summary:        "Alice Private Partner Sync",
		OrganizerEmail: "alice@example.com",
		Attendees:      []string{"alice@example.com"},
		StartUTC:       start,
		EndUTC:         end,
		Status:         "scheduled",
	})

	// 1. Bob (10002) is NOT on Alice's invite -> must NOT bind to Alice's team meeting; routes to uploader_only quarantine.
	bobSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	bobDec, err := orch.CheckLocalAudioForUser(ctx, 10002, audiowatch.CheckRequest{
		SHA256:      bobSHA,
		StartUTC:    start.Add(5 * time.Minute),
		EndUTC:      end.Add(-5 * time.Minute),
		DurationSec: 2100,
		Device:      "bob-mac",
	})
	if err != nil || bobDec.Mode != audiowatch.ModeQuarantine || bobDec.Reason != "owner_not_on_meeting_roster" {
		t.Fatalf("expected Bob routed to quarantine via owner_not_on_meeting_roster, got %+v err=%v", bobDec, err)
	}
	// Cross-user upload hijack attempt by Alice for Bob's sha256 fails closed.
	if _, _, err := orch.ValidateLocalAudioUploadForUser(ctx, 10001, bobSHA, audiowatch.ModeQuarantine, "", false); err == nil {
		t.Fatal("expected cross-user audio upload validation to fail closed")
	}

	// 2. Alice (10001) IS on the invite -> matches scheduled meeting cleanly.
	aliceSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	aliceDec, err := orch.CheckLocalAudioForUser(ctx, 10001, audiowatch.CheckRequest{
		SHA256:      aliceSHA,
		StartUTC:    start.Add(5 * time.Minute),
		EndUTC:      end.Add(-5 * time.Minute),
		DurationSec: 2100,
		Device:      "alice-mac",
	})
	if err != nil || aliceDec.Mode != audiowatch.ModeMeeting || aliceDec.MeetingUID != "mtg_alice_only" {
		t.Fatalf("expected Alice matched to mtg_alice_only, got %+v err=%v", aliceDec, err)
	}

	// 3. Raw Media TTL Auto-Purge removes expired MP3 files and scrubs uploader_only transcripts while keeping team summaries intact.
	now := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	expiredMP3 := filepath.Join(mediaDir, "team_old.mp3")
	freshMP3 := filepath.Join(mediaDir, "team_fresh.mp3")
	outsideFile := filepath.Join(t.TempDir(), "must_not_delete.mp3")
	_ = os.WriteFile(expiredMP3, []byte("old-audio"), 0o600)
	_ = os.WriteFile(freshMP3, []byte("fresh-audio"), 0o600)
	_ = os.WriteFile(outsideFile, []byte("outside"), 0o600)

	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:        "bot_team_expired",
		Title:        "Old Team Call",
		Transcript:   "Team transcript stays for shared search",
		Summary:      "Team summary stays",
		AudioPath:    expiredMP3,
		AudioBytes:   9,
		Visibility:   "attendees_only",
		RawExpiresAt: now.Add(-1 * time.Hour).Format(time.RFC3339),
	})
	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:        "bot_priv_expired",
		Title:        "Old Private Call",
		Transcript:   "Private sensitive transcript must be scrubbed",
		Summary:      "Private summary",
		AudioPath:    outsideFile, // path traversal / outside mediaDir must NOT be deleted from disk
		AudioBytes:   7,
		OwnerUserID:  10002,
		Visibility:   "uploader_only",
		RawExpiresAt: now.Add(-2 * time.Hour).Format(time.RFC3339),
	})
	_, _ = st.UpsertMeetingArtifact(ctx, store.MeetingArtifact{
		BotID:        "bot_fresh",
		Title:        "Fresh Call",
		Transcript:   "Fresh transcript",
		AudioPath:    freshMP3,
		AudioBytes:   11,
		Visibility:   "attendees_only",
		RawExpiresAt: now.Add(48 * time.Hour).Format(time.RFC3339),
	})

	purged := orch.PurgeExpiredRawMeetingMedia(ctx, now)
	if purged != 2 {
		t.Fatalf("expected 2 expired artifacts purged, got %d", purged)
	}
	if _, err := os.Stat(expiredMP3); !os.IsNotExist(err) {
		t.Fatal("expected expired MP3 inside mediaDir deleted")
	}
	if _, err := os.Stat(freshMP3); err != nil {
		t.Fatal("expected unexpired MP3 kept on disk")
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatal("file outside mediaDir must NEVER be deleted")
	}
	teamArt, _ := st.GetMeetingArtifact(ctx, "bot_team_expired")
	if teamArt.AudioPath != "" || teamArt.RawPurgedAt == "" || teamArt.Summary != "Team summary stays" {
		t.Fatalf("unexpected purged team artifact state: %+v", teamArt)
	}
	privArt, _ := st.GetMeetingArtifact(ctx, "bot_priv_expired")
	if privArt.Transcript != "" || privArt.RawPurgedAt == "" {
		t.Fatalf("expected expired uploader_only transcript scrubbed, got %+v", privArt)
	}
}
