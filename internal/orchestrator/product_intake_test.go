package orchestrator

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wjkoh/ghostteam/internal/builder"
	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

func TestProductIntakeApprovalFlowDeepLinkAndRepoIsolation(t *testing.T) {
	ctx := context.Background()
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.ProductIntakeRepos = []string{"acme/app"}
	wl.GitHubIssueRepos = []string{"acme/app", "acme/trading"}
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -999003, Name: "Acme Product Sandbox", Mode: config.ModeApprovalGatedPost},
	}
	wl.ReleaseWatches = []config.ReleaseWatchConfig{
		{
			Name:                  "Acme App",
			Repo:                  "acme/app",
			PreviewURL:            "https://dev.acme.example",
			ReleaseAnnounceChatID: -999003,
		},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "intake.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	gh := &fakeGitHubIssueClient{issues: make(map[int]builder.IssueSnapshot)}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
		PRGitHub:  gh,
	})

	admin := wl.AdminUsers()[0]
	var teammate config.User
	for _, u := range wl.Users {
		if u.Tier == config.TierProactivePilot {
			teammate = u
			break
		}
	}
	if teammate.TelegramID == 0 {
		t.Fatalf("expected a proactive_pilot teammate in whitelist.example.json")
	}

	// 1. Non-admin teammates are strictly blocked from private repo source/issue inspection tools.
	for _, tool := range []string{"read_github_repo_file", "list_github_issues", "get_github_issue"} {
		res, err := orch.executeAgentTool(ctx, true, teammate, tool, map[string]any{"repo": "acme/trading", "path": "README.md", "number": float64(1)})
		if err != nil {
			t.Fatalf("%s returned error: %v", tool, err)
		}
		if errMsg, _ := res["error"].(string); !strings.Contains(errMsg, "pilot_admin") {
			t.Fatalf("expected pilot_admin denial for non-admin calling %s, got %+v", tool, res)
		}
	}

	// 2. Context-aware /start deep link greets teammate with Telegram display name or handle (never job-title honorific).
	teammateWithTitle := teammate
	teammateWithTitle.Honorific = "Wrong Title"
	if err := orch.handleStartDeepLink(ctx, teammateWithTitle, &telegram.User{ID: teammate.TelegramID, FirstName: "Alice", LastName: "Smith", Username: "alice_tg"}, "feedback_app"); err != nil {
		t.Fatalf("handleStartDeepLink: %v", err)
	}
	gotGreeting := tg.sent[len(tg.sent)-1].Text
	if !strings.Contains(gotGreeting, "Hi Alice Smith!") || !strings.Contains(gotGreeting, "https://dev.acme.example") || strings.Contains(gotGreeting, "Wrong Title") {
		t.Fatalf("expected Telegram display-name greeting without honorific, got %q", gotGreeting)
	}
	if err := orch.handleStartDeepLink(ctx, teammateWithTitle, &telegram.User{ID: teammate.TelegramID, Username: "alice_tg"}, "feedback_app"); err != nil {
		t.Fatalf("handleStartDeepLink username fallback: %v", err)
	}
	if !strings.Contains(tg.sent[len(tg.sent)-1].Text, "Hi @alice_tg!") {
		t.Fatalf("expected @handle fallback greeting, got %q", tg.sent[len(tg.sent)-1].Text)
	}

	// 3. Teammate cannot propose an issue against a non-allowlisted repo (fail-closed).
	denied, err := orch.executeAgentTool(ctx, true, teammate, "propose_product_issue", map[string]any{
		"repo":        "acme/trading",
		"title":       "Change execution loop",
		"description": "Should be rejected",
	})
	if err != nil || !strings.Contains(denied["error"].(string), "not allowlisted") {
		t.Fatalf("expected non-allowlisted repo rejection, got res=%+v err=%v", denied, err)
	}

	// 4. Teammate proposes an issue against allowlisted acme/app -> queued in Approval Inbox, zero GitHub writes yet.
	queued, err := orch.executeAgentTool(ctx, true, teammate, "propose_product_issue", map[string]any{
		"title":       "Add onboarding progress bar",
		"description": "Show step 1 of 4 at top of onboarding wizard.",
		"kind":        "ux",
	})
	if err != nil || queued["status"] != "queued_for_admin_review" {
		t.Fatalf("expected queued_for_admin_review, got res=%+v err=%v", queued, err)
	}
	if len(gh.createdIssues) != 0 {
		t.Fatalf("expected zero GitHub issues created before admin approval, got %d", len(gh.createdIssues))
	}
	reqID, _ := queued["request_id"].(string)

	// 5. Admin approves the intake card -> files GitHub issue and notifies teammate without leaking private GitHub URL.
	sentBefore := len(tg.sent)
	if _, err := orch.ReviewApproval(ctx, reqID, "approve", "", "", admin.TelegramID); err != nil {
		t.Fatalf("approve github_issue_intake: %v", err)
	}
	if len(gh.createdIssues) != 1 || gh.createdIssues[0].Title != "Add onboarding progress bar" {
		t.Fatalf("expected 1 created GitHub issue, got %+v", gh.createdIssues)
	}
	foundTeammateDM := false
	for _, msg := range tg.sent[sentBefore:] {
		if msg.ChatID == teammate.TelegramID {
			foundTeammateDM = true
			if strings.Contains(msg.Text, "github.com") {
				t.Fatalf("teammate confirmation DM must never leak private github.com URL: %q", msg.Text)
			}
		}
	}
	if !foundTeammateDM {
		t.Fatalf("expected confirmation DM sent to requester %d", teammate.TelegramID)
	}

	// 6. check_my_requests returns filed status for teammate without private GitHub URL.
	statusRes, err := orch.executeAgentTool(ctx, true, teammate, "check_my_requests", nil)
	if err != nil {
		t.Fatalf("check_my_requests: %v", err)
	}
	rows, _ := statusRes["requests"].([]map[string]any)
	if len(rows) != 1 || rows[0]["status"] != "filed_in_engineering_backlog" {
		t.Fatalf("expected 1 filed request, got %+v", rows)
	}
	if _, hasURL := rows[0]["issue_url"]; hasURL {
		t.Fatalf("non-admin check_my_requests must not expose issue_url: %+v", rows[0])
	}

	// 7. draft_release_announcement queues approval-gated group_post with Telegram deep link and zero GitHub URLs.
	ann, err := orch.executeAgentTool(ctx, true, admin, "draft_release_announcement", map[string]any{
		"title":        "Acme App Dev Update",
		"summary":      "Added onboarding progress bar and portfolio sleeve presets.",
		"product_slug": "app",
	})
	if err != nil || ann["status"] != "queued_for_admin_approval" {
		t.Fatalf("draft_release_announcement failed: res=%+v err=%v", ann, err)
	}
	aprID, _ := ann["approval_id"].(string)
	card, err := st.GetApproval(ctx, aprID)
	if err != nil {
		t.Fatalf("GetApproval: %v", err)
	}
	if card.Kind != "group_post" || card.TargetUserID != wl.ApprovalGatedGroups[0].ChatID {
		t.Fatalf("unexpected announcement card: %+v", card)
	}
	if !strings.Contains(card.Body, "https://t.me/") || !strings.Contains(card.Body, "?start=feedback_app") {
		t.Fatalf("expected Telegram deep link in announcement body, got %q", card.Body)
	}
	if strings.Contains(card.Body, "github.com") {
		t.Fatalf("release announcement must not contain private github.com links: %q", card.Body)
	}

	// Silent group fails closed even for admin.
	silentDenial, err := orch.executeAgentTool(ctx, true, admin, "draft_release_announcement", map[string]any{
		"title":          "Blocked",
		"summary":        "Should never target silent group",
		"target_chat_id": float64(wl.SilentGroupChats[0].ChatID),
	})
	if err != nil || silentDenial["error"] == nil {
		t.Fatalf("expected silent group denial, got %+v err=%v", silentDenial, err)
	}
}
