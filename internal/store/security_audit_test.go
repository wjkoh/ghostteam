package store

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
)

func TestSecurityAuditTokenWildcardAndRevokeValidation(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "sec_tokens.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	raw1, _, err := st.MintUserAPIToken(ctx, 10001, "alice-wild", []string{"*"})
	if err != nil {
		t.Fatalf("MintUserAPIToken wildcard: %v", err)
	}
	raw2, rec2, err := st.MintUserAPIToken(ctx, 10002, "bob-read", []string{"mcp_read"})
	if err != nil {
		t.Fatalf("MintUserAPIToken bob: %v", err)
	}

	// Wildcard "*" scope must satisfy arbitrary scope checks.
	hasAudio, err := st.HasActiveUserAPITokenWithScope(ctx, "audio_upload")
	if err != nil || !hasAudio {
		t.Fatalf("expected wildcard scope to match audio_upload, got %v err=%v", hasAudio, err)
	}

	// LIKE wildcard injection attempts must fail closed and revoke zero tokens.
	for _, badPrefix := range []string{"%%%%%%%%", "________", "abcd123%", "abcd123_", "short", "zzzzzzzz"} {
		n, err := st.RevokeUserAPIToken(ctx, badPrefix)
		if err == nil || n != 0 {
			t.Fatalf("expected rejection for bad prefix %q, got n=%d err=%v", badPrefix, n, err)
		}
	}

	// Valid hex prefix revokes only matching token.
	revoked, err := st.RevokeUserAPIToken(ctx, rec2.TokenHash[:12])
	if err != nil || revoked != 1 {
		t.Fatalf("expected 1 revoked token, got %d err=%v", revoked, err)
	}
	if _, err := st.VerifyUserAPIToken(ctx, raw2, "mcp_read"); err == nil {
		t.Fatal("revoked token raw2 must fail verification")
	}
	if _, err := st.VerifyUserAPIToken(ctx, raw1, "audio_upload"); err != nil {
		t.Fatalf("unrevoked wildcard token raw1 must remain valid: %v", err)
	}
}

func TestSecurityAuditSearchHistoryExcludesExpiredAndConcurrentMeetingUpsert(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "sec_mem.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	noteID, err := st.CreatePrivateNote(ctx, PrivateNote{
		OwnerUserID: 10001,
		SourceKind:  "dm",
		Sensitivity: "working_draft",
		Content:     "Temporary launch checklist expiredtoken888",
	})
	if err != nil {
		t.Fatalf("CreatePrivateNote: %v", err)
	}
	if _, err := st.ExpirePrivateNotes(ctx, []string{noteID}); err != nil {
		t.Fatalf("ExpirePrivateNotes: %v", err)
	}
	hits, err := st.SearchHistory(ctx, HistorySearchRequest{
		Query:             "expiredtoken888",
		ViewerUserID:      10001,
		IncludeTeamDrafts: true,
	})
	if err != nil || len(hits) != 0 {
		t.Fatalf("expired note must not appear in SearchHistory: hits=%+v err=%v", hits, err)
	}

	// Concurrent UpsertMeetingArtifact calls must merge fields transactionally without dropping data.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = st.UpsertMeetingArtifact(ctx, MeetingArtifact{
			BotID:        "bot-concurrent-1",
			Title:        "Concurrent Sync",
			Participants: []string{"Alice Smith"},
			Summary:      "Summary from worker A",
		})
	}()
	go func() {
		defer wg.Done()
		_, _ = st.UpsertMeetingArtifact(ctx, MeetingArtifact{
			BotID:        "bot-concurrent-1",
			Transcript:   "Full transcript from worker B",
			Participants: []string{"Bob Jones"},
		})
	}()
	wg.Wait()

	art, err := st.GetMeetingArtifact(ctx, "bot-concurrent-1")
	if err != nil {
		t.Fatalf("GetMeetingArtifact: %v", err)
	}
	if art.Title != "Concurrent Sync" || art.Summary != "Summary from worker A" || art.Transcript != "Full transcript from worker B" || len(art.Participants) != 2 {
		t.Fatalf("transactional upsert lost fields: %+v", art)
	}
}
