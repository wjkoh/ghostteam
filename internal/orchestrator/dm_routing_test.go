package orchestrator

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

type dmTestTelegram struct {
	sent []policy.TelegramRequest
}

func (f *dmTestTelegram) SendMessage(_ context.Context, req policy.TelegramRequest, _ *telegram.InlineKeyboardMarkup) (policy.Decision, error) {
	f.sent = append(f.sent, req)
	return policy.Decision{Allow: true}, nil
}

func (f *dmTestTelegram) AnswerCallback(_ context.Context, _, _ string) error { return nil }

type tieredMockAgentLoop struct {
	heliumModel string
	calls       []AgentLoopRequest
	reply       string
	err         error
}

func (m *tieredMockAgentLoop) HeliumModel() string { return m.heliumModel }

func (m *tieredMockAgentLoop) RunAgentLoop(_ context.Context, req AgentLoopRequest) (AgentLoopResult, error) {
	m.calls = append(m.calls, req)
	if m.err != nil {
		return AgentLoopResult{}, m.err
	}
	return AgentLoopResult{Text: m.reply, TurnsUsed: 1}, nil
}

type mockHeavyGate struct {
	HeuristicGate
	heavy bool
}

func (g mockHeavyGate) ClassifyDMHeavy(_ context.Context, _ string) (bool, error) {
	return g.heavy, nil
}

func TestBareGreetingFastPathSkipsAgentLoop(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "greet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	wl.Users = append(wl.Users, config.User{TelegramID: 2001, DisplayName: "Alice Smith", Tier: config.TierProactivePilot})
	if err := wl.Validate(); err != nil {
		t.Fatal(err)
	}
	tg := &dmTestTelegram{}
	loop := &tieredMockAgentLoop{heliumModel: "gemini-helium", reply: "should not be called"}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		Telegram:  tg,
		AgentLoop: loop,
	})

	for _, tc := range []struct {
		text       string
		wantSubstr string
	}{
		{"hello", "Hi Alice!"},
		{"안녕하세요!", "안녕하세요, Alice Smith 님!"},
	} {
		if err := orch.HandleTelegramUpdate(ctx, telegram.Update{
			Message: &telegram.Message{
				Chat: telegram.Chat{ID: 2001, Type: "private"},
				From: &telegram.User{ID: 2001, FirstName: "Alice"},
				Text: tc.text,
			},
		}); err != nil {
			t.Fatalf("HandleTelegramUpdate(%q): %v", tc.text, err)
		}
		got := tg.sent[len(tg.sent)-1].Text
		if !strings.Contains(got, tc.wantSubstr) {
			t.Fatalf("greeting(%q) = %q, want substring %q", tc.text, got, tc.wantSubstr)
		}
	}
	if len(loop.calls) != 0 {
		t.Fatalf("bare greetings must not invoke agent loop, got %d calls", len(loop.calls))
	}
}

func TestTieredDMRouting_HeliumDefaultAndHeavyNeonWithAck(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "tier.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	wl.Users = append(wl.Users, config.User{TelegramID: 2002, DisplayName: "Bob Kim", Tier: config.TierProactivePilot})
	if err := wl.Validate(); err != nil {
		t.Fatal(err)
	}

	// 1. Standard DM routes to gemini-helium with 35s per-turn timeout and zero ack message.
	tg1 := &dmTestTelegram{}
	loop1 := &tieredMockAgentLoop{heliumModel: "gemini-helium", reply: "<b>Quick Answer</b>\n• Done."}
	orch1 := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		Telegram:  tg1,
		Gate:      mockHeavyGate{heavy: false},
		AgentLoop: loop1,
	})
	if err := orch1.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: 2002, Type: "private"},
			From: &telegram.User{ID: 2002, FirstName: "Bob"},
			Text: "What shipped in the custom model portfolio builder?",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if len(loop1.calls) != 1 || loop1.calls[0].Model != "gemini-helium" || loop1.calls[0].PerTurnTimeout != 35*time.Second || loop1.calls[0].MaxTurns != 4 {
		t.Fatalf("unexpected standard DM route: %+v", loop1.calls)
	}
	if len(tg1.sent) != 1 {
		t.Fatalf("expected 1 message (no waiting ack) on fast helium route, got %d", len(tg1.sent))
	}
	if !strings.Contains(loop1.calls[0].SystemPrompt, "NEVER use Korean job titles") || !strings.Contains(loop1.calls[0].SystemPrompt, "owner/repo slugs") {
		t.Fatalf("DM system prompt missing no-job-title or hide-repo rules")
	}

	// 2. Heavy DM sends immediate language-matched ack, then routes to primary neon with helium fallback.
	tg2 := &dmTestTelegram{}
	loop2 := &tieredMockAgentLoop{heliumModel: "gemini-helium", reply: "<b>심층 분석</b>\n• 완료."}
	orch2 := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		Telegram:  tg2,
		Gate:      mockHeavyGate{heavy: true},
		AgentLoop: loop2,
	})
	if err := orch2.HandleTelegramUpdate(ctx, telegram.Update{
		Message: &telegram.Message{
			Chat: telegram.Chat{ID: 2002, Type: "private"},
			From: &telegram.User{ID: 2002, FirstName: "Bob"},
			Text: "싱가포르 13O와 13U 구조 비교 및 EY 미결 이슈를 전체 챕터 기준으로 정리해 줘.",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if len(tg2.sent) != 2 {
		t.Fatalf("expected immediate ack + final answer (2 messages) on heavy route, got %d", len(tg2.sent))
	}
	if !strings.Contains(tg2.sent[0].Text, "교차 확인") {
		t.Fatalf("expected Korean waiting ack, got %q", tg2.sent[0].Text)
	}
	if len(loop2.calls) != 1 || loop2.calls[0].Model != "" || loop2.calls[0].FallbackModel != "gemini-helium" || loop2.calls[0].PerTurnTimeout != 45*time.Second {
		t.Fatalf("unexpected heavy DM route: %+v", loop2.calls)
	}
}

func TestTruncateTelegramHTMLTrimsOrphanTrailingBullet(t *testing.T) {
	msg := "<b>Related</b>\n• <a href=\"https://book.example.com/chapters/a\">Chapter A</a>\n• <a href=\"https://book.example.com/chapters/b\">Chapter B Long Link</a>"
	// Choose a limit that fits Chapter A + "\n• " but drops the Chapter B <a> tag.
	limit := len("<b>Related</b>\n• <a href=\"https://book.example.com/chapters/a\">Chapter A</a>\n• ") + 2
	got := truncateTelegramHTML(msg, limit)
	if strings.Contains(got, "•…") {
		t.Fatalf("truncateTelegramHTML left orphan bullet before ellipsis: %q", got)
	}
	if !strings.Contains(got, "Chapter A</a>") {
		t.Fatalf("expected Chapter A link preserved, got %q", got)
	}
}

func TestStartDeepLinkIncludesLiveAndPreviewAndHidesRepoSlug(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "intake_urls.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	wl.ProductIntakeRepos = []string{"acme/app"}
	wl.ReleaseWatches = []config.ReleaseWatchConfig{
		{
			Name:          "Acme App",
			Repo:          "acme/app",
			ProdHealthURL: "https://app.example.com/readyz",
			PreviewURL:    "https://dev.example.com",
		},
	}
	carol := config.User{TelegramID: 2003, DisplayName: "Carol", Tier: config.TierProactivePilot}
	wl.Users = append(wl.Users, carol)
	if err := wl.Validate(); err != nil {
		t.Fatal(err)
	}
	tg := &dmTestTelegram{}
	orch := New(Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    policy.New(wl, st),
		Telegram:  tg,
	})
	if err := orch.handleStartDeepLink(ctx, carol, &telegram.User{ID: 2003, FirstName: "Carol"}, "feedback_app"); err != nil {
		t.Fatalf("handleStartDeepLink: %v", err)
	}
	got := tg.sent[len(tg.sent)-1].Text
	if !strings.Contains(got, "• Live: https://app.example.com") || !strings.Contains(got, "• Latest Preview: https://dev.example.com") {
		t.Fatalf("expected both Live and Latest Preview URLs in /start greeting, got %q", got)
	}

	res, err := orch.execProposeProductIssueTool(ctx, carol, map[string]any{
		"title":       "Add tooltip",
		"description": "Explain threshold",
		"kind":        "ux",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res["product"] != "Acme App" {
		t.Fatalf("expected friendly product name Acme App, got %+v", res)
	}
	if _, leakedRepo := res["repo"]; leakedRepo {
		t.Fatalf("expected internal repo slug hidden for non-admin teammate, got %+v", res)
	}
	if errors.Is(err, errors.New("unused")) {
		t.Fatal("unreachable")
	}
}
