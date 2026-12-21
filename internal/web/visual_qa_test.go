package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telemetry"
)

func findChromeBinary() string {
	candidates := []string{
		os.Getenv("CHROME_BIN"),
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
		"/usr/bin/google-chrome",
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	for _, name := range []string{"chromium", "google-chrome", "chromium-browser"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

// TestDashboardVisualQAHeadlessChrome boots the real Approval Inbox against headless Chrome via CDP
// at desktop (1440x900) and mobile (390x844) viewports, verifying zero horizontal overflow, zero clipped
// controls, rendered Telegram preview bubbles, native blockquote link cards, and zero JS exceptions.
func TestDashboardVisualQAHeadlessChrome(t *testing.T) {
	chromeBin := findChromeBinary()
	if chromeBin == "" {
		t.Skip("headless Chrome/Chromium not installed on this runner")
	}
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed on this runner")
	}
	if runtime.GOOS == "windows" {
		t.Skip("visual QA harness targets macOS/Linux")
	}

	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -99010, Name: "Sandbox Test Room", Mode: config.ModeApprovalGatedPost, Audience: "Dry-run testing"},
		{ChatID: -99020, Name: "Core Working Group", Mode: config.ModeApprovalGatedPost, Audience: "Product & engineering"},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "visual_qa.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	pol := policy.New(wl, st)
	orch := orchestrator.New(orchestrator.Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  &fakeSender{pol: pol},
	})
	ctx := context.Background()

	// Seed realistic synthetic cards covering group_post with blockquote links, proactive_dm, and opinion_reconciliation.
	_, _ = st.CreateApproval(ctx, store.Approval{
		Kind:         "group_post",
		TargetUserID: -99010,
		Body: "<b>Acme Platform Architecture Sync Summary</b>\n" +
			"<i>Dec 16, Weekly Engineering Sync</i>\n\n" +
			"<b>Key Decisions</b>\n" +
			"Adopted zero-downtime rolling binary upgrades with automatic /readyz rollback and SQLite WAL hot backups.\n\n" +
			"<b>GhostBook Updates</b>\n" +
			"<blockquote>• <a href=\"https://book.example.com/chapters/briefing-1\">Architecture Briefing</a>\n" +
			"• <a href=\"https://book.example.com/chapters/04-reliability#rollouts\">Chapter 4: Reliability and Rollouts</a></blockquote>",
		MetadataJSON: `{"rationale":"Matches Engineering Team Room for visual verification.","importance_score":0.96}`,
	})
	_, _ = st.CreateApproval(ctx, store.Approval{
		Kind:         "proactive_dm",
		TargetUserID: 10002,
		TicketID:     "T1-001",
		Body:         "Bob, can you confirm the read-replica failover timeout for v1.2?\nhttps://book.example.com/chapters/04-reliability",
		MetadataJSON: `{"options":["Keep 15s timeout","Lower to 5s","Discuss in sync"],"rationale":"Directly tied to Bob's database reliability ownership.","relevance_score":0.95}`,
	})
	recMeta, _ := json.Marshal(orchestrator.OpinionReconciliationMeta{
		Topic:     "Read-replica failover mode",
		Chapter:   "04-reliability",
		PositionA: "Keep single-writer SQLite WAL with hourly GCS backups in Phase 1.",
		SourceA:   "Alice Smith",
		PositionB: "Move to multi-region managed Postgres before public beta.",
		SourceB:   "Bob Jones",
		Synthesis: "Keep SQLite WAL for Phase 1 operational simplicity; revisit Postgres when write QPS exceeds 500/s.",
	})
	_, _ = st.CreateApproval(ctx, store.Approval{
		Kind:         "opinion_reconciliation",
		TargetUserID: 10001,
		Body:         "Keep SQLite WAL for Phase 1 operational simplicity; revisit Postgres when write QPS exceeds 500/s.",
		MetadataJSON: string(recMeta),
	})
	_, _ = st.CreateApproval(ctx, store.Approval{
		Kind:         "draft_pr_review",
		TargetUserID: 10001,
		TicketID:     "pr:acme/demo-app:t1",
		Body:         "Repo: acme/demo-app\nTitle: Add read-replica health timeout guard\nBranch: agent/draft-1\nPR: https://github.com/acme/demo-app/pull/42\n\nAll tests green.",
		MetadataJSON: `{"repo":"acme/demo-app","title":"Add read-replica health timeout guard","branch":"agent/draft-1","pr_url":"https://github.com/acme/demo-app/pull/42","rationale":"Autonomous Draft PR ready for review on GitHub."}`,
	})
	_, _ = st.CreateApproval(ctx, store.Approval{
		Kind:         "self_improve_pr",
		TargetUserID: 10001,
		TicketID:     "improve:acme/demo-app",
		Body:         "Repo: acme/demo-app\nTitle: Add read-replica failover timeout guard\nTrigger: GhostBook commit abc1234\n\nEvidence:\nChapter 4 updated failover SLA rules.\n\n4-Persona Scorecard (min 0.88, avg 0.91):\n- product_value: 0.92 — Direct reliability improvement\n- architect_security: 0.90 — Zero new auth surface",
		MetadataJSON: `{"repo":"acme/demo-app","title":"Add read-replica failover timeout guard","trigger_source":"GhostBook commit abc1234","min_score":0.88,"avg_score":0.91,"rationale":"4-persona consensus (min 0.88, avg 0.91) on acme/demo-app."}`,
	})

	_, _ = st.RecordTrajectory(ctx, store.Trajectory{
		EventType:  "self_improve_pr_completed",
		BeforeText: "acme/demo-app: Add read-replica failover timeout guard",
		AfterText:  "https://github.com/acme/demo-app/pull/42 All unit tests green.",
		Decision:   "ok",
	})
	_, _ = st.RecordTrajectory(ctx, store.Trajectory{
		EventType:  "self_improve_pr_queued",
		BeforeText: "acme/demo-app: Add read-replica failover timeout guard",
		AfterText:  "- product_value: 0.92 — Direct reliability gain\n- architect_security: 0.90 — Zero auth surface\n- simplicity_roi: 0.89 — Focused diff\n- strategic_alignment: 0.91 — Matches reliability SLA",
		Decision:   "queued:apr_pr1",
	})
	_, _ = st.RecordTrajectory(ctx, store.Trajectory{
		EventType:  "self_improve_dropped",
		BeforeText: "acme/ghostteam: Speculative rewrite of HTTP router",
		AfterText:  "- simplicity_roi: 0.40 — Unneeded churn with zero user pain",
		Decision:   "dropped:min=0.40,veto=false",
	})
	_, _ = st.RecordTrajectory(ctx, store.Trajectory{
		EventType:  "passive_group_digest",
		BeforeText: "Core Working Group",
		AfterText:  "messages=4 speakers=2 auto_patched=1 queued=0",
		Decision:   "digested",
	})

	// Seed synthetic SQLite metrics for the read-only Autonomous Pipeline & Spend ops strip.
	nowUTC := time.Now().UTC()
	_ = st.RecordLLMUsage(ctx, nowUTC, "generate", "gemini-4-neon", 180_000, 18_000, 6_000, true)
	_ = st.RecordLLMUsage(ctx, nowUTC, "decide", "gemini-decision-2", 95_000, 4_200, 0, true)
	_ = st.RecordLLMUsage(ctx, nowUTC.AddDate(0, 0, -1), "generate", "gemini-4-neon", 320_000, 28_000, 9_500, true)
	_ = st.RecordLLMUsage(ctx, nowUTC.AddDate(0, 0, -3), "review", "gemini-4-neon", 260_000, 22_000, 7_000, true)
	_ = st.SetRuntimeValue(ctx, prReviewGateQueueRuntimeKey, `[{"pr_number":14,"estimated_spend_usd":0.58},{"pr_number":17,"estimated_spend_usd":1.24}]`)
	_ = st.SetRuntimeValue(ctx, githubIssueExternalDayPrefix+nowUTC.Format("2006-01-02"), "1")
	for _, tc := range []struct {
		id       string
		category string
		instr    string
	}{
		{id: "eval-acme-1", category: "pr_merge", instr: "Add direct wire validation banner to acme/service-api"},
		{id: "eval-acme-2", category: "doc_audit", instr: "Reconcile Chapter 4 custody wording for acme-product-pilot"},
		{id: "eval-acme-3", category: "issue_triage", instr: "Triage external issue and enforce daily auto-dispatch cap"},
	} {
		_ = st.UpsertGoldenEvalTask(ctx, store.GoldenEvalTask{
			TaskID:           tc.id,
			Category:         tc.category,
			Instruction:      tc.instr,
			ReferenceOutcome: "Passed blind review quorum",
			BaselineModel:    "gemini-4-neon",
			CreatedAt:        nowUTC,
		})
	}

	dash := NewDashboard("visual-qa-token", wl, st, orch)
	col := telemetry.NewCollector()
	col.RecordLLMCall(telemetry.LLMCallTrace{
		Op:               "generate",
		Model:            "gemini-4-neon",
		ThinkingLevel:    "HIGH",
		DurationMS:       1850,
		PromptTokens:     4200,
		CandidatesTokens: 640,
		ThoughtsTokens:   980,
		OK:               true,
	})
	col.RecordLog(telemetry.LogEntry{Level: "WARN", Msg: "sample retry warning for visual qa"})
	dash.SetTelemetry(col)
	mux := http.NewServeMux()
	dash.Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	scriptPath := filepath.Join("..", "..", "scripts", "visual_qa_dashboard.mjs")
	cmdArgs := []string{scriptPath, "--url", srv.URL, "--token", "visual-qa-token", "--chrome", chromeBin}
	if outDir := strings.TrimSpace(os.Getenv("VISUAL_QA_OUT")); outDir != "" {
		cmdArgs = append(cmdArgs, "--out-dir", outDir)
	}
	cmd := exec.Command(nodeBin, cmdArgs...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("visual QA failed: %v\noutput: %s", err, string(out))
	}
	if !strings.Contains(string(out), `"ok":true`) {
		t.Fatalf("unexpected visual QA output: %s", string(out))
	}
}
