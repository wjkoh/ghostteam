package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
)

func TestRenderMarkdownHTMLFeaturesAndXSS(t *testing.T) {
	t.Parallel()
	md := strings.Join([]string{
		"## 1. Why",
		"Found a **critical** bug in `normalizeRepoSlug` with *fail-open* behavior.",
		"",
		"- Check [Appendix C](/chapters/appendix-c-rails)",
		"- Review https://github.com/acme/ghostteam/pull/2.",
		"- Ignore [bad](javascript:alert(1)) and <script>alert(1)</script><img src=x onerror=alert(1)>",
		"",
		"| Persona | Score |",
		"| :--- | :--- |",
		"| **architect_security** | `0.92` |",
		"",
		"```go",
		"if err != nil { return \"<unsafe>\" }",
		"```",
	}, "\n")

	got := string(renderMarkdownHTML(md, "https://book.example.com"))
	for _, want := range []string{
		"<h2>1. Why</h2>",
		"<strong>critical</strong>",
		"<code>normalizeRepoSlug</code>",
		"<em>fail-open</em>",
		`<a href="https://book.example.com/chapters/appendix-c-rails" target="_blank" rel="noopener">Appendix C</a>`,
		`<a href="https://github.com/acme/ghostteam/pull/2" target="_blank" rel="noopener">https://github.com/acme/ghostteam/pull/2</a>.`,
		"<table><thead><tr><th>Persona</th><th>Score</th></tr></thead>",
		"<td><strong>architect_security</strong></td><td><code>0.92</code></td>",
		"<pre><code>if err != nil { return &#34;&lt;unsafe&gt;&#34; }</code></pre>",
		"&lt;script&gt;alert(1)&lt;/script&gt;",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected rendered Markdown to contain %q\ngot:\n%s", want, got)
		}
	}
	for _, forbidden := range []string{"<script>", "<img ", `href="javascript:`} {
		if strings.Contains(strings.ToLower(got), forbidden) {
			t.Fatalf("rendered Markdown leaked unsafe HTML %q:\n%s", forbidden, got)
		}
	}
}

func TestRenderTelegramPreviewHTMLMentionsAndTags(t *testing.T) {
	t.Parallel()
	raw := `<a href="tg://user?id=12345">Alice</a> <strong>bold</strong> <em>italic</em> <u>under</u> <pre>go test</pre>`
	got := string(renderTelegramPreviewHTML(raw))
	for _, want := range []string{
		`<span class="tg-mention">Alice</span>`,
		"<b>bold</b>",
		"<i>italic</i>",
		"<u>under</u>",
		"<pre>go test</pre>",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected Telegram preview to contain %q, got %q", want, got)
		}
	}
}

func TestVendoredAssetsAndHTMXPartials(t *testing.T) {
	wl, err := config.LoadWhitelist(filepath.Join("..", "..", "examples", "whitelist.example.json"))
	if err != nil {
		t.Fatalf("LoadWhitelist: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "htmx.db"))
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
	_, _ = st.RecordTrajectory(context.Background(), store.Trajectory{
		ActorID:    10001,
		EventType:  "compiler_auto_patched",
		BeforeText: "**Chapter 6** updated via [Appendix C](/chapters/appendix-c)",
		AfterText:  "| **Metric** | `0.92` |",
		Decision:   "auto_patched:06-flagships",
	})

	dash := NewDashboard("htmx-token", wl, st, orch)
	mux := http.NewServeMux()
	dash.Register(mux)

	// 1. Vendored static assets serve cleanly without external CDNs.
	for path, wantCT := range map[string]string{
		"/static/htmx.min.js":   "application/javascript",
		"/static/dashboard.css": "text/css",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), wantCT) || rec.Body.Len() < 1000 {
			t.Fatalf("static asset %s unexpected: code=%d ct=%q len=%d", path, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
		}
	}

	// Authenticate via magic link cookie.
	recLogin := httptest.NewRecorder()
	mux.ServeHTTP(recLogin, httptest.NewRequest(http.MethodGet, "/?token=htmx-token", nil))
	cookie := recLogin.Result().Cookies()[0]

	// 2. POST /preview/telegram requires CSRF and returns live rendered Telegram bubble + inline buttons.
	badForm := url.Values{"csrf": {"wrong"}, "body": {"<b>Hello</b>"}}
	reqBad := httptest.NewRequest(http.MethodPost, "/preview/telegram", strings.NewReader(badForm.Encode()))
	reqBad.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqBad.AddCookie(cookie)
	recBad := httptest.NewRecorder()
	mux.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bad CSRF on /preview/telegram, got %d", recBad.Code)
	}

	goodForm := url.Values{
		"csrf":    {dash.csrfToken()},
		"body":    {"<b>Korindo Brief</b>\n<a href=\"tg://user?id=555\">Bob</a> <script>bad()</script>"},
		"options": {"Confirm\nDefer"},
	}
	reqPrev := httptest.NewRequest(http.MethodPost, "/preview/telegram", strings.NewReader(goodForm.Encode()))
	reqPrev.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqPrev.AddCookie(cookie)
	recPrev := httptest.NewRecorder()
	mux.ServeHTTP(recPrev, reqPrev)
	if recPrev.Code != http.StatusOK {
		t.Fatalf("expected 200 on /preview/telegram, got %d", recPrev.Code)
	}
	prevBody := recPrev.Body.String()
	for _, want := range []string{
		"<b>Korindo Brief</b>",
		`<span class="tg-mention">Bob</span>`,
		`<div class="tg-kb-btn">Confirm</div>`,
		`<div class="tg-kb-btn">Defer</div>`,
		"&lt;script&gt;bad()&lt;/script&gt;",
	} {
		if !strings.Contains(prevBody, want) {
			t.Fatalf("expected live preview to contain %q, got:\n%s", want, prevBody)
		}
	}

	// 3. GET /partials/activity returns rendered Markdown HTML for HTMX 4 polling.
	reqAct := httptest.NewRequest(http.MethodGet, "/partials/activity", nil)
	reqAct.AddCookie(cookie)
	recAct := httptest.NewRecorder()
	mux.ServeHTTP(recAct, reqAct)
	if recAct.Code != http.StatusOK {
		t.Fatalf("expected 200 on /partials/activity, got %d", recAct.Code)
	}
	actHTML := recAct.Body.String()
	if !strings.Contains(actHTML, "<strong>Chapter 6</strong>") || !strings.Contains(actHTML, "<td><strong>Metric</strong></td>") {
		t.Fatalf("expected rendered Markdown in activity partial, got:\n%s", actHTML)
	}
}

func FuzzRenderMarkdownHTML(f *testing.F) {
	f.Add("## Heading\n**bold** `code` [link](https://example.com)\n| A | B |\n|---|---|\n| 1 | 2 |")
	f.Add("<script>alert(1)</script><img src=x onerror=alert(1)>[x](javascript:alert(1))")
	f.Fuzz(func(t *testing.T, input string) {
		got := string(renderMarkdownHTML(input, "https://book.example.com"))
		low := strings.ToLower(got)
		if strings.Contains(low, "<script") || strings.Contains(low, "<img") || strings.Contains(low, `href="javascript:`) {
			t.Fatalf("unsafe HTML leaked from markdown fuzz input %q: %q", input, got)
		}
	})
}
