package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestUserAPITokensACLAndDevTasks(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "tokens_acl.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	// 1. Mint, verify scope, reject missing scope, revoke fail-closed.
	raw, rec, err := st.MintUserAPIToken(ctx, 10001, "mac-mini", []string{"audio_upload", "mcp_read"})
	if err != nil || raw == "" || rec.TokenHash == "" {
		t.Fatalf("MintUserAPIToken: raw=%q rec=%+v err=%v", raw, rec, err)
	}
	if _, err := st.VerifyUserAPIToken(ctx, raw, "mcp_read"); err != nil {
		t.Fatalf("VerifyUserAPIToken mcp_read failed: %v", err)
	}
	if _, err := st.VerifyUserAPIToken(ctx, raw, "dev_task"); err == nil {
		t.Fatal("expected token without dev_task scope to fail closed")
	}
	if n, err := st.RevokeUserAPIToken(ctx, rec.TokenHash[:12]); err != nil || n != 1 {
		t.Fatalf("RevokeUserAPIToken: n=%d err=%v", n, err)
	}
	if _, err := st.VerifyUserAPIToken(ctx, raw, "mcp_read"); err == nil {
		t.Fatal("expected revoked token to fail closed")
	}

	// 2. AudioIngest owner_user_id stays immutable once set.
	ing1, err := st.UpsertAudioIngest(ctx, AudioIngest{
		SHA256:      "aaaa1111bbbb2222",
		Mode:        "quarantine",
		OwnerUserID: 10001,
		Visibility:  "uploader_only",
	})
	if err != nil || ing1.OwnerUserID != 10001 {
		t.Fatalf("UpsertAudioIngest 1: %+v err=%v", ing1, err)
	}
	ing2, err := st.UpsertAudioIngest(ctx, AudioIngest{
		SHA256:      "aaaa1111bbbb2222",
		Mode:        "quarantine",
		OwnerUserID: 10002,
	})
	if err != nil || ing2.OwnerUserID != 10001 {
		t.Fatalf("owner_user_id must stay immutable on conflict, got %+v err=%v", ing2, err)
	}

	// 3. Deterministic MeetingArtifact ACL (uploader_only vs attendees_only vs team_shared).
	_, _ = st.UpsertMeetingArtifact(ctx, MeetingArtifact{
		BotID:       "local_private_1",
		Title:       "Alice Personal 1:1",
		Transcript:  "Private raw notes.",
		SourceKind:  "local_quarantine",
		OwnerUserID: 10001,
		Visibility:  "uploader_only",
	})
	_, _ = st.UpsertMeetingArtifact(ctx, MeetingArtifact{
		BotID:          "recall_team_1",
		Title:          "Team Sync",
		Transcript:     "Shared meeting transcript.",
		SourceKind:     "recall",
		AttendeeEmails: []string{"alice@example.com", "bob@example.com"},
		Visibility:     "attendees_only",
	})

	aliceList, err := st.ListAccessibleMeetingArtifacts(ctx, 10001, []string{"alice@example.com"}, 10)
	if err != nil || len(aliceList) != 2 {
		t.Fatalf("Alice should see both personal + attended meeting, got %d err=%v", len(aliceList), err)
	}
	bobList, err := st.ListAccessibleMeetingArtifacts(ctx, 10002, []string{"bob@example.com"}, 10)
	if err != nil || len(bobList) != 1 || bobList[0].BotID != "recall_team_1" {
		t.Fatalf("Bob must NEVER see Alice's uploader_only artifact, got %+v err=%v", bobList, err)
	}
	if _, err := st.GetAccessibleMeetingArtifact(ctx, "local_private_1", 10002, []string{"bob@example.com"}); err == nil {
		t.Fatal("Bob must get forbidden on Alice's uploader_only artifact")
	}

	// Owner ack + raw scrub clears transcript while preserving metadata.
	scrubbed, err := st.AckAndScrubMeetingArtifact(ctx, "local_private_1", 10001, []string{"alice@example.com"}, true)
	if err != nil || scrubbed.Transcript != "" || scrubbed.ExportedAt == "" || scrubbed.RawPurgedAt == "" {
		t.Fatalf("AckAndScrubMeetingArtifact failed: %+v err=%v", scrubbed, err)
	}

	// 4. DevTask CRUD lifecycle.
	task, err := st.CreateDevTask(ctx, DevTask{
		OwnerUserID: 10001,
		Repo:        "acme/ghostteam",
		Objective:   "Add /metrics counter",
	})
	if err != nil || task.Status != "submitted" {
		t.Fatalf("CreateDevTask: %+v err=%v", task, err)
	}
	updated, err := st.UpdateDevTask(ctx, DevTask{
		ID:     task.ID,
		Status: "completed",
		PRURL:  "https://github.com/acme/ghostteam/pull/99",
	})
	if err != nil || updated.Status != "completed" || updated.PRURL == "" {
		t.Fatalf("UpdateDevTask: %+v err=%v", updated, err)
	}
}
