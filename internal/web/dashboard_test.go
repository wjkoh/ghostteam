package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

type fakeSender struct {
	pol     *policy.Engine
	sent    []policy.TelegramRequest
	markups []*telegram.InlineKeyboardMarkup
}

func (f *fakeSender) SendMessage(ctx context.Context, req policy.TelegramRequest, markup *telegram.InlineKeyboardMarkup) (policy.Decision, error) {
	dec, err := f.pol.CheckTelegramSend(ctx, req)
	if err != nil {
		return dec, err
	}
	if dec.Allow {
		f.sent = append(f.sent, req)
		f.markups = append(f.markups, markup)
	}
	return dec, nil
}

func (f *fakeSender) AnswerCallback(_ context.Context, _, _ string) error { return nil }

func TestDashboardAuthRenderApproveEditAndRejectWithReason(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "web.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	tg := &fakeSender{pol: pol}
	orch := orchestrator.New(orchestrator.Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
	})
	ctx := context.Background()

	aprApproveID, err := st.CreateApproval(ctx, store.Approval{
		Kind:         "proactive_dm",
		TargetUserID: 10002,
		TicketID:     "T1-001",
		Body:         "Rough draft <script>alert(1)</script>",
	})
	if err != nil {
		t.Fatalf("CreateApproval 1: %v", err)
	}
	aprRejectID, err := st.CreateApproval(ctx, store.Approval{
		Kind:         "proactive_dm",
		TargetUserID: 10002,
		TicketID:     "T1-002",
		Body:         "Blunt draft message",
	})
	if err != nil {
		t.Fatalf("CreateApproval 2: %v", err)
	}

	// 1. Disabled dashboard fails closed with 404.
	disabledMux := http.NewServeMux()
	NewDashboard("", wl, st, orch).Register(disabledMux)
	recDisabled := httptest.NewRecorder()
	disabledMux.ServeHTTP(recDisabled, httptest.NewRequest(http.MethodGet, "/", nil))
	if recDisabled.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when DASHBOARD_TOKEN unset, got %d", recDisabled.Code)
	}

	// 2. Enabled dashboard requires token; magic ?token= sets HttpOnly cookie and redirects.
	dash := NewDashboard("secret-dash-token", wl, st, orch)
	mux := http.NewServeMux()
	dash.Register(mux)

	recUnauth := httptest.NewRecorder()
	mux.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/", nil))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", recUnauth.Code)
	}

	recLogin := httptest.NewRecorder()
	mux.ServeHTTP(recLogin, httptest.NewRequest(http.MethodGet, "/?token=secret-dash-token", nil))
	if recLogin.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect after magic token login, got %d", recLogin.Code)
	}
	cookies := recLogin.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != cookieName || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly %s cookie, got %+v", cookieName, cookies)
	}
	authCookie := cookies[0]

	// 3. Authenticated GET / renders escaped HTML with both pending cards.
	reqIndex := httptest.NewRequest(http.MethodGet, "/", nil)
	reqIndex.AddCookie(authCookie)
	recIndex := httptest.NewRecorder()
	mux.ServeHTTP(recIndex, reqIndex)
	if recIndex.Code != http.StatusOK {
		t.Fatalf("expected 200 on /, got %d", recIndex.Code)
	}
	htmlBody := recIndex.Body.String()
	if strings.Contains(htmlBody, "<script>alert(1)</script>") {
		t.Fatal("raw script tag must be HTML-escaped")
	}
	if !strings.Contains(htmlBody, aprApproveID) || !strings.Contains(htmlBody, aprRejectID) {
		t.Fatalf("expected both pending approvals rendered in HTML")
	}

	// 4. POST without valid CSRF fails closed with 403.
	badForm := url.Values{"id": {aprApproveID}, "action": {"approve"}, "csrf": {"bad"}}
	reqBadCSRF := httptest.NewRequest(http.MethodPost, "/approvals/decide", strings.NewReader(badForm.Encode()))
	reqBadCSRF.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqBadCSRF.AddCookie(authCookie)
	recBadCSRF := httptest.NewRecorder()
	mux.ServeHTTP(recBadCSRF, reqBadCSRF)
	if recBadCSRF.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on bad csrf, got %d", recBadCSRF.Code)
	}

	// 5. Redraft with AI updates the pending body in place before approval.
	redraftForm := url.Values{
		"csrf":   {dash.csrfToken()},
		"id":     {aprApproveID},
		"action": {"redraft"},
		"reason": {"Keep it warm"},
	}
	reqRedraft := httptest.NewRequest(http.MethodPost, "/approvals/decide", strings.NewReader(redraftForm.Encode()))
	reqRedraft.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqRedraft.AddCookie(authCookie)
	recRedraft := httptest.NewRecorder()
	mux.ServeHTTP(recRedraft, reqRedraft)
	if recRedraft.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 after redraft, got %d", recRedraft.Code)
	}

	// 6. Approve with edited body and custom options sends the polished text plus inline buttons to recipient 10002.
	okForm := url.Values{
		"csrf":    {dash.csrfToken()},
		"id":      {aprApproveID},
		"action":  {"approve"},
		"body":    {"Polished polite message for Bob."},
		"options": {"Direct wire OK\nNeed to check"},
		"reason":  {"Polished tone before sending"},
	}
	reqApprove := httptest.NewRequest(http.MethodPost, "/approvals/decide", strings.NewReader(okForm.Encode()))
	reqApprove.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqApprove.AddCookie(authCookie)
	recApprove := httptest.NewRecorder()
	mux.ServeHTTP(recApprove, reqApprove)
	if recApprove.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 after approve, got %d", recApprove.Code)
	}
	if len(tg.sent) != 1 || tg.sent[0].Text != "Polished polite message for Bob." {
		t.Fatalf("expected edited message sent to Telegram, got %+v", tg.sent)
	}
	if len(tg.markups) != 1 || tg.markups[0] == nil || len(tg.markups[0].InlineKeyboard) != 3 || tg.markups[0].InlineKeyboard[0][0].Text != "Direct wire OK" {
		t.Fatalf("expected custom one-tap inline buttons attached, got %+v", tg.markups)
	}

	// 6. Reject with reason persists decision_reason and stores a private working-memory feedback note.
	rejForm := url.Values{
		"csrf":   {dash.csrfToken()},
		"id":     {aprRejectID},
		"action": {"reject"},
		"reason": {"Too blunt; wait until after tomorrow's call"},
	}
	reqReject := httptest.NewRequest(http.MethodPost, "/approvals/decide", strings.NewReader(rejForm.Encode()))
	reqReject.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqReject.AddCookie(authCookie)
	recReject := httptest.NewRecorder()
	mux.ServeHTTP(recReject, reqReject)
	if recReject.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 after reject, got %d", recReject.Code)
	}
	gotRej, err := st.GetApproval(ctx, aprRejectID)
	if err != nil || gotRej.Status != "rejected" || !strings.Contains(gotRej.DecisionReason, "Too blunt") {
		t.Fatalf("expected rejected approval with reason, got %+v err=%v", gotRej, err)
	}
	notes, err := st.ListPrivateNotesForUser(ctx, 10001, true, 10)
	if err != nil || len(notes) == 0 || !strings.Contains(notes[0].Content, "Too blunt") {
		t.Fatalf("expected rejection feedback saved to private_notes, got %+v err=%v", notes, err)
	}
}

func TestRenderTelegramPreviewHTMLSanitizesAndFormats(t *testing.T) {
	raw := "<b>Call Recap</b>\n<i>Dec 16, Team</i>\n\n<b>Links</b>\n<blockquote>• <a href=\"https://book.example.com/chapters/briefing\">Briefing</a></blockquote>\n<script>alert(1)</script><a href=\"javascript:evil()\">bad</a>"
	got := string(renderTelegramPreviewHTML(raw))
	for _, want := range []string{
		"<b>Call Recap</b>",
		"<i>Dec 16, Team</i>",
		"<blockquote>",
		`<a href="https://book.example.com/chapters/briefing" target="_blank" rel="noopener">Briefing</a>`,
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		"&lt;a href=&#34;javascript:evil()&#34;&gt;bad</a>",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected preview to contain %q, got %q", want, got)
		}
	}
	if strings.Contains(got, "<script>") || strings.Contains(got, `href="javascript:`) {
		t.Fatalf("preview leaked unsafe HTML: %q", got)
	}
}

func TestDashboardPauseToggleAndGroupDeliverySubmit(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	wl.ApprovalGatedGroups = []config.GroupChat{
		{ChatID: -99099, Name: "Sandbox Group", Mode: config.ModeApprovalGatedPost, Audience: "Test"},
	}
	if err := wl.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "dash_extra.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	pol := policy.New(wl, st)
	tg := &fakeSender{pol: pol}
	orch := orchestrator.New(orchestrator.Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  tg,
	})
	dash := NewDashboard("tok-xyz", wl, st, orch)
	mux := http.NewServeMux()
	dash.Register(mux)

	// Login via ?token= sets cookie.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?token=tok-xyz", nil))
	if rec.Code != http.StatusSeeOther || len(rec.Result().Cookies()) == 0 {
		t.Fatalf("expected 303 with cookie, got %d", rec.Code)
	}
	cookie := rec.Result().Cookies()[0]

	// Toggle /runtime/pause on and off.
	for _, paused := range []string{"true", "false"} {
		form := url.Values{"csrf": {dash.csrfToken()}, "paused": {paused}}
		req := httptest.NewRequest(http.MethodPost, "/runtime/pause", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		r := httptest.NewRecorder()
		mux.ServeHTTP(r, req)
		if r.Code != http.StatusSeeOther {
			t.Fatalf("pause=%s expected 303, got %d", paused, r.Code)
		}
	}

	// Approve proactive_dm with delivery_chat_id routing into Sandbox Group.
	aprID, err := st.CreateApproval(context.Background(), store.Approval{
		Kind:         "proactive_dm",
		TargetUserID: 10002,
		TicketID:     "T1-001",
		Body:         "Bob, confirm custody rule?",
		MetadataJSON: `{"options":["Confirmed","Need review"]}`,
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	form := url.Values{
		"csrf":             {dash.csrfToken()},
		"id":               {aprID},
		"action":           {"approve"},
		"delivery_chat_id": {"-99099"},
		"body":             {"Bob, confirm custody rule?"},
	}
	req := httptest.NewRequest(http.MethodPost, "/approvals/decide", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	r := httptest.NewRecorder()
	mux.ServeHTTP(r, req)
	if r.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on group delivery approve, got %d", r.Code)
	}
	if len(tg.sent) != 1 || tg.sent[0].ChatID != -99099 {
		t.Fatalf("expected message delivered to group -99099, got %+v", tg.sent)
	}
}

func TestDashboardOpsSummaryZeroStateAndPopulatedMetrics(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "ops_strip.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	pol := policy.New(wl, st)
	orch := orchestrator.New(orchestrator.Dependencies{
		Whitelist: wl,
		Store:     st,
		Policy:    pol,
		Telegram:  &fakeSender{pol: pol},
	})
	dash := NewDashboard("ops-test-token", wl, st, orch)
	mux := http.NewServeMux()
	dash.Register(mux)

	ctx := context.Background()
	renderIndex := func() string {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer ops-test-token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on /, got %d", rec.Code)
		}
		return rec.Body.String()
	}

	// 1. Zero-state safety with empty store and no runtime keys.
	zeroHTML := renderIndex()
	for _, want := range []string{
		"Autonomous Pipeline &amp; Spend",
		"$0.00",
		"0 active",
		"Peak $0.00 / $2.00 cap",
		"0 / 2",
		"Golden Eval Tasks",
	} {
		if !strings.Contains(zeroHTML, want) {
			t.Fatalf("zero-state HTML missing %q", want)
		}
	}

	// 2. Malformed runtime values fail safely to zero.
	nowUTC := time.Now().UTC()
	dayKey := githubIssueExternalDayPrefix + nowUTC.Format("2006-01-02")
	_ = st.SetRuntimeValue(ctx, prReviewGateQueueRuntimeKey, "{not-valid-json")
	_ = st.SetRuntimeValue(ctx, dayKey, "not-an-int")
	malformedHTML := renderIndex()
	if !strings.Contains(malformedHTML, "0 active") || !strings.Contains(malformedHTML, "0 / 2") {
		t.Fatalf("malformed runtime values did not fail safely to zero")
	}

	// 3. Populated metrics across LLM usage, PR review gate, external issue cap, and golden evals.
	wl.GitHubIssueExternalMaxPerDay = 3
	if err := st.RecordLLMUsage(ctx, nowUTC, "generate", "gemini-4-neon", 150_000, 15_000, 5_000, true); err != nil {
		t.Fatalf("RecordLLMUsage today: %v", err)
	}
	if err := st.RecordLLMUsage(ctx, nowUTC.AddDate(0, 0, -1), "decide", "gemini-decision-2", 200_000, 0, 0, true); err != nil {
		t.Fatalf("RecordLLMUsage yesterday: %v", err)
	}
	if err := st.SetRuntimeValue(ctx, prReviewGateQueueRuntimeKey, `[{"pr_number":10,"estimated_spend_usd":0.60},{"pr_number":11,"estimated_spend_usd":1.35}]`); err != nil {
		t.Fatalf("SetRuntimeValue pr_review_gate_queue: %v", err)
	}
	if err := st.SetRuntimeValue(ctx, dayKey, "2"); err != nil {
		t.Fatalf("SetRuntimeValue external day: %v", err)
	}
	for _, id := range []string{"eval-1", "eval-2"} {
		if err := st.UpsertGoldenEvalTask(ctx, store.GoldenEvalTask{
			TaskID:           id,
			Category:         "pr_merge",
			Instruction:      "Synthetic test task",
			ReferenceOutcome: "Merged cleanly",
			BaselineModel:    "gemini-4-neon",
			CreatedAt:        nowUTC,
		}); err != nil {
			t.Fatalf("UpsertGoldenEvalTask %s: %v", id, err)
		}
	}

	popHTML := renderIndex()
	for _, want := range []string{
		"$0.39",
		"$0.41",
		"1 today · 2 7d calls",
		"2 active",
		"Peak $1.35 / $2.00 cap",
		"2 / 3",
		`<div class="ops-v">2</div>`,
	} {
		if !strings.Contains(popHTML, want) {
			t.Fatalf("populated HTML missing %q", want)
		}
	}
}

func FuzzRenderTelegramPreviewHTML(f *testing.F) {
	f.Add("<b>Title</b>\n<i>Date</i>\n<blockquote>• <a href=\"https://example.com\">Link</a></blockquote>")
	f.Add("<script>alert(1)</script><img src=x onerror=alert(1)><a href=\"javascript:void(0)\">bad</a>")
	f.Fuzz(func(t *testing.T, input string) {
		got := string(renderTelegramPreviewHTML(input))
		// Every literal '<' in the rendered HTML must open ONLY an allowlisted safe tag.
		for i := 0; i < len(got); i++ {
			if got[i] != '<' {
				continue
			}
			end := strings.IndexByte(got[i:], '>')
			if end < 0 {
				t.Fatalf("unclosed literal '<' leaked in preview: %q", got)
			}
			tag := strings.ToLower(got[i : i+end+1])
			switch tag {
			case "<b>", "</b>", "<i>", "</i>", "<u>", "</u>", "<s>", "</s>", "<code>", "</code>", "<pre>", "</pre>", "<blockquote>", "</blockquote>", "</a>", "<br>", `<span class="tg-mention">`, "</span>":
			default:
				if !(strings.HasPrefix(tag, `<a href="https://`) || strings.HasPrefix(tag, `<a href="http://`)) || !strings.HasSuffix(tag, `" target="_blank" rel="noopener">`) {
					t.Fatalf("disallowed HTML tag %q leaked from input %q", tag, input)
				}
			}
			i += end
		}
	})
}
