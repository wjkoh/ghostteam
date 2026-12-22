package orchestrator

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

type stubRoleBookClient struct {
	searchCalls int
	readCalls   int
	tocCalls    int
	patchCalls  int
	createCalls int
}

func (s *stubRoleBookClient) Search(context.Context, string) (string, error) {
	s.searchCalls++
	return "ok-search", nil
}
func (s *stubRoleBookClient) ReadChapter(_ context.Context, slug string) (string, error) {
	s.readCalls++
	if slug == "appendix-g-alignment-and-archive-log" {
		return "revision: rev1\n\n## 2. Active Rolling Briefings\n| Date | Briefing | Participants | Chapters |\n| :--- | :--- | :--- | :--- |\n| **2026-12-20** | [Prior](/chapters/briefing-2026-12-20-prior) | Team | Active |\n## 3. Archive\n", nil
	}
	return "revision: rev1\n\n# Chapter\nhello", nil
}
func (s *stubRoleBookClient) TableOfContents(context.Context) (string, error) {
	s.tocCalls++
	return "01-overview", nil
}
func (s *stubRoleBookClient) PatchChapter(context.Context, string, string, string) error {
	s.patchCalls++
	return nil
}
func (s *stubRoleBookClient) PatchChapterSurgical(context.Context, string, string, string, string, string) error {
	s.patchCalls++
	return nil
}
func (s *stubRoleBookClient) CreateChapter(context.Context, string, string, string, string, string, string) error {
	s.createCalls++
	return nil
}

func TestGoldenEvalPRCapturePreTruncationScrubAndRoleBookRouting(t *testing.T) {
	ctx := context.Background()
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "roles_evals.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	defaultBook := &stubRoleBookClient{}
	scoutBook := &stubRoleBookClient{}
	compilerBook := &stubRoleBookClient{}

	pol := policy.New(wl, st)
	tg := &fakeTG{pol: pol, store: st}
	orch := New(Dependencies{
		Whitelist:         wl,
		Store:             st,
		Policy:            pol,
		Telegram:          tg,
		GhostBook:         defaultBook,
		ScoutGhostBook:    scoutBook,
		CompilerGhostBook: compilerBook,
	})

	// 1. PR merge capture scrubs a PEM private key placed past the 1200-rune truncation boundary BEFORE truncating.
	longPrefix := strings.Repeat("safe context ", 100) // ~1300 chars
	pemBegin := "-----BEGIN " + "EC " + "PRIVATE KEY-----"
	pemEnd := "-----END " + "EC " + "PRIVATE KEY-----"
	bodyWithPEM := longPrefix + "\n" + pemBegin + "\nSECRET_KEY_BODY_SHOULD_NEVER_LEAK\n" + pemEnd + "\n" + `{"api_key":"json_secret_42"}`
	orch.reconcileGoalsOnPRMerge(ctx, "acme", "app", 7, "feat: add feature", bodyWithPEM, "+++ b/internal/app/a.go\n", nil, 10001, time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC))

	tasks, err := st.ListGoldenEvalTasks(ctx, 10)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 golden eval task on PR merge, got %d err=%v", len(tasks), err)
	}
	if strings.Contains(tasks[0].Instruction, "SECRET_KEY_BODY_SHOULD_NEVER_LEAK") || strings.Contains(tasks[0].Instruction, "json_secret_42") {
		t.Fatalf("secret leaked past truncation boundary: %s", tasks[0].Instruction)
	}

	// 2. Per-role GhostBook routing: Scout read tools hit scoutBook; Compiler patches hit compilerBook.
	if _, err := orch.executeAgentTool(ctx, true, config.User{TelegramID: 10001, Tier: config.TierPilotAdmin}, "search_book", map[string]any{"query": "acme"}); err != nil {
		t.Fatalf("search_book: %v", err)
	}
	if _, err := orch.executeAgentTool(ctx, true, config.User{TelegramID: 10001, Tier: config.TierPilotAdmin}, "read_chapter", map[string]any{"slug": "01-overview"}); err != nil {
		t.Fatalf("read_chapter: %v", err)
	}
	if _, err := orch.executeAgentTool(ctx, true, config.User{TelegramID: 10001, Tier: config.TierPilotAdmin}, "get_table_of_contents", nil); err != nil {
		t.Fatalf("get_table_of_contents: %v", err)
	}
	if scoutBook.searchCalls != 1 || scoutBook.readCalls != 1 || scoutBook.tocCalls != 1 {
		t.Fatalf("expected Scout read calls on scoutBook, got %+v", scoutBook)
	}
	if defaultBook.searchCalls != 0 || compilerBook.searchCalls != 0 {
		t.Fatalf("expected zero read leakage to default/compiler book clients")
	}

	if err := orch.applyPatchToGhostbook(ctx, ChapterPatchProposal{
		Chapter:  "01-overview",
		Summary:  "test compiler routing",
		NewText:  "Updated note",
		TicketID: "",
	}, "test citation"); err != nil {
		t.Fatalf("applyPatchToGhostbook: %v", err)
	}
	if _, err := orch.SyncBoard(ctx); err != nil {
		t.Fatalf("SyncBoard: %v", err)
	}
	orch.appendBriefingToArchiveLog(ctx, "briefing-2026-12-21-role-routing", "Role Routing", time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC), []string{"Alice Smith"}, []string{"01-overview"})
	if compilerBook.patchCalls != 3 || defaultBook.patchCalls != 0 || scoutBook.patchCalls != 0 {
		t.Fatalf("expected all compiler writes strictly on compilerBook, got compiler=%d default=%d scout=%d",
			compilerBook.patchCalls, defaultBook.patchCalls, scoutBook.patchCalls)
	}
	if defaultBook.readCalls != 0 || defaultBook.tocCalls != 0 || defaultBook.createCalls != 0 {
		t.Fatalf("expected zero leakage to defaultBook, got %+v", defaultBook)
	}

	// Verify CreateChapter during CompileAndApplyWithMeta uses compilerBook, while context reads use scoutBook.
	comp := &fakeCompiler{
		res: CompilationResult{
			NewChapters: []ChapterCreateProposal{{
				Slug:       "briefing-2026-12-21-role-check",
				Title:      "Role Check Briefing",
				ParentSlug: "appendix-g-alignment-and-archive-log",
				Risk:       "low",
				Summary:    "Verify create_chapter uses compiler role token",
				Content:    "# Role Check Briefing\n\nVerified summary.\n",
			}},
		},
	}
	orchWithComp := New(Dependencies{
		Whitelist:         wl,
		Store:             st,
		Policy:            pol,
		Telegram:          tg,
		GhostBook:         defaultBook,
		ScoutGhostBook:    scoutBook,
		CompilerGhostBook: compilerBook,
		Compiler:          comp,
	})
	if _, err := orchWithComp.CompileAndApplyWithMeta(ctx, CompileMeta{
		SourceKind:  "meeting",
		SourceRef:   "mtg-role-check",
		Title:       "Role Check",
		RawContent:  "Team aligned on single compiler author identity.",
		OwnerUserID: 10001,
		EventTime:   time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("CompileAndApplyWithMeta: %v", err)
	}
	if compilerBook.createCalls != 1 || defaultBook.createCalls != 0 || scoutBook.createCalls != 0 {
		t.Fatalf("expected CreateChapter strictly on compilerBook, got compiler=%d default=%d scout=%d",
			compilerBook.createCalls, defaultBook.createCalls, scoutBook.createCalls)
	}
	if defaultBook.searchCalls != 0 || defaultBook.readCalls != 0 || defaultBook.tocCalls != 0 || defaultBook.patchCalls != 0 {
		t.Fatalf("expected zero leakage to defaultBook during compile, got %+v", defaultBook)
	}

	// 3. Env token resolution falls back cleanly to GHOSTBOOK_BEARER_TOKEN when role token is unset.
	t.Setenv("GHOSTBOOK_BEARER_TOKEN", "shared-fallback-token")
	t.Setenv("GHOSTBOOK_SCOUT_TOKEN", "scout-readonly-token")
	t.Setenv("GHOSTBOOK_COMPILER_TOKEN", "")
	if got := config.ResolveGhostBookToken(config.RoleScout); got != "scout-readonly-token" {
		t.Fatalf("ResolveGhostBookToken(scout) = %q, want scout-readonly-token", got)
	}
	if got := config.ResolveGhostBookToken(config.RoleCompiler); got != "shared-fallback-token" {
		t.Fatalf("ResolveGhostBookToken(compiler) fallback = %q, want shared-fallback-token", got)
	}
}
