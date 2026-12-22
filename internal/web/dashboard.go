package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telemetry"
)

const (
	cookieName                       = "ghostteam_admin"
	prReviewGateQueueRuntimeKey      = "pr_review_gate_queue"
	prReviewSpendCapUSD              = 25.00
	githubIssueExternalDayPrefix     = "github_issue_external_day:"
	defaultGitHubIssueExternalMaxDay = 2
)

// OpsSummary aggregates compact read-only autonomous pipeline and spend metrics for the Approval Inbox ops strip.
type OpsSummary struct {
	TodaySpendUSD          float64
	TodaySpendLabel        string
	TodayCalls             int
	WeekSpendUSD           float64
	WeekSpendLabel         string
	WeekCalls              int
	ActiveReviewGatePRs    int
	HighestPRSpendUSD      float64
	HighestPRSpendLabel    string
	PRSpendCapUSD          float64
	PRSpendCapLabel        string
	ExternalIssuesToday    int
	ExternalIssuesDailyCap int
	GoldenEvalTasks        int
}

// Dashboard renders the token-gated HTML approval inbox and operations overview at "/".
type Dashboard struct {
	token     string
	wl        *config.Whitelist
	store     *store.Store
	orch      *orchestrator.Orchestrator
	telemetry *telemetry.Collector
	tmpl      *template.Template
}

// SetTelemetry attaches the process telemetry collector for /api/telemetry and the diagnostics panel.
func (d *Dashboard) SetTelemetry(col *telemetry.Collector) {
	d.telemetry = col
}

// NewDashboard constructs the fail-closed HTML approval dashboard. If token is empty, all routes return 404.
func NewDashboard(token string, wl *config.Whitelist, st *store.Store, orch *orchestrator.Orchestrator) *Dashboard {
	return &Dashboard{
		token: strings.TrimSpace(token),
		wl:    wl,
		store: st,
		orch:  orch,
		tmpl:  template.Must(template.New("dashboard").Parse(dashboardHTML)),
	}
}

// Register attaches the dashboard handlers to mux on "/", "/approvals/decide", "/runtime/pause",
// "/api/telemetry", "/preview/telegram", "/partials/activity", and vendored "/static/*".
func (d *Dashboard) Register(mux *http.ServeMux) {
	mux.HandleFunc("/", d.handleIndex)
	mux.HandleFunc("/login", d.handleLogin)
	mux.HandleFunc("/approvals/decide", d.handleDecide)
	mux.HandleFunc("/dev-tasks/submit", d.handleSubmitDevTask)
	mux.HandleFunc("/runtime/pause", d.handlePause)
	mux.HandleFunc("/api/telemetry", d.handleTelemetry)
	mux.HandleFunc("/api/meetings/debrief", d.handleMeetingDebrief)
	mux.HandleFunc("/preview/telegram", d.handlePreviewTelegram)
	mux.HandleFunc("/partials/activity", d.handleActivityPartial)
	mux.HandleFunc("/static/dashboard.css", d.handleStaticCSS)
	mux.HandleFunc("/static/htmx.min.js", d.handleStaticHTMX)
	mux.Handle("/static/css/", http.StripPrefix("/static/", d.monographAssetsHandler()))
	mux.Handle("/static/fonts/", http.StripPrefix("/static/", d.monographAssetsHandler()))
}

func (d *Dashboard) monographAssetsHandler() http.Handler {
	sub, err := fs.Sub(monographStaticFS, "static")
	if err != nil {
		return http.NotFoundHandler()
	}
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=86400")
		fileServer.ServeHTTP(w, r)
	})
}

func (d *Dashboard) handleStaticCSS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(dashboardCSS)
}

func (d *Dashboard) handleStaticHTMX(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(htmxMinJS)
}

// handlePreviewTelegram serves an HTMX 4 partial rendering live Telegram HTML and inline keyboard buttons as the admin edits.
func (d *Dashboard) handlePreviewTelegram(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ok, redirected := d.authenticate(w, r)
	if !ok || redirected {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.FormValue("csrf")), []byte(d.csrfToken())) != 1 {
		http.Error(w, "invalid csrf token", http.StatusForbidden)
		return
	}
	body := r.FormValue("body")
	rendered := renderTelegramPreviewHTML(body)
	var opts []string
	for _, line := range strings.Split(r.FormValue("options"), "\n") {
		if t := strings.TrimSpace(line); t != "" {
			opts = append(opts, t)
		}
	}
	charCount := utf8.RuneCountInString(strings.TrimSpace(body))

	var out strings.Builder
	out.WriteString(`<div class="tg-stage-head"><span>Live Telegram Preview</span><span>`)
	fmt.Fprintf(&out, `%d chars</span></div>`, charCount)
	out.WriteString(`<div class="tg-msg-row"><div class="tg-avatar">GT</div><div class="tg-bubble-col"><div class="tg-bubble tg-preview"><div class="tg-sender">GhostTeam</div>`)
	if rendered != "" {
		out.WriteString(string(rendered))
	} else {
		out.WriteString(`<i style="color:#94a3b8">Empty message draft</i>`)
	}
	out.WriteString(`</div>`)
	if len(opts) > 0 {
		out.WriteString(`<div class="tg-kb">`)
		for _, opt := range opts {
			fmt.Fprintf(&out, `<div class="tg-kb-btn">%s</div>`, html.EscapeString(opt))
		}
		if !d.wl.GroupOnlyOutreach {
			out.WriteString(`<div class="tg-kb-btn muted">7일 알림 끄기</div>`)
		}
		out.WriteString(`</div>`)
	}
	out.WriteString(`</div></div>`)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(out.String()))
}

// handleActivityPartial serves an HTMX 4 fragment of the live Agent Team Activity & Persona Handoffs feed.
func (d *Dashboard) handleActivityPartial(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ok, redirected := d.authenticate(w, r)
	if !ok || redirected {
		return
	}
	ctx := r.Context()
	_, loc := d.primaryAdmin(ctx)
	trajRaw, _ := d.store.ListRecentTrajectories(ctx, 18)
	activity := make([]activityView, 0, len(trajRaw))
	for _, tr := range trajRaw {
		activity = append(activity, toActivityView(tr, loc, d.wl.GhostbookURL))
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = d.tmpl.ExecuteTemplate(w, "activity_list", activity)
}

func (d *Dashboard) handleTelemetry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ok, redirected := d.authenticate(w, r)
	if !ok || redirected {
		return
	}
	if d.telemetry == nil {
		http.Error(w, "telemetry collector unavailable", http.StatusServiceUnavailable)
		return
	}
	snap := d.telemetry.Snapshot()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(snap)
}

func (d *Dashboard) handleMeetingDebrief(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ok, redirected := d.authenticate(w, r)
	if !ok || redirected {
		return
	}
	// Require CSRF token when authenticated via session cookie (Bearer header is CSRF-immune).
	if !strings.HasPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ") {
		csrfVal := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
		if csrfVal == "" {
			csrfVal = strings.TrimSpace(r.URL.Query().Get("csrf"))
		}
		if subtle.ConstantTimeCompare([]byte(csrfVal), []byte(d.csrfToken())) != 1 {
			http.Error(w, "invalid csrf token", http.StatusForbidden)
			return
		}
	}
	var req struct {
		BotID     string   `json:"bot_id"`
		Links     []string `json:"links,omitempty"`
		EmailOnly bool     `json:"email_only,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid json payload", http.StatusBadRequest)
		return
	}
	groupRes, emailsSent, err := d.orch.DeliverMeetingDebrief(r.Context(), req.BotID, req.Links, req.EmailOnly)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"bot_id":       strings.TrimSpace(req.BotID),
		"group_result": groupRes,
		"emails_sent":  emailsSent,
	})
}

func (d *Dashboard) csrfToken() string {
	mac := hmac.New(sha256.New, []byte(d.token))
	_, _ = mac.Write([]byte("ghostteam-csrf-v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

func (d *Dashboard) sessionCookieValue() string {
	mac := hmac.New(sha256.New, []byte(d.token))
	_, _ = mac.Write([]byte("ghostteam-session-v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

func setDashboardSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func (d *Dashboard) setSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    d.sessionCookieValue(),
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   30 * 24 * 3600,
	})
}

func (d *Dashboard) handleLogin(w http.ResponseWriter, r *http.Request) {
	setDashboardSecurityHeaders(w)
	if d.token == "" {
		http.Error(w, "dashboard disabled", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	provided := strings.TrimSpace(r.FormValue("token"))
	if subtle.ConstantTimeCompare([]byte(provided), []byte(d.token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	d.setSessionCookie(w, r)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (d *Dashboard) authenticate(w http.ResponseWriter, r *http.Request) (ok bool, redirected bool) {
	setDashboardSecurityHeaders(w)
	if d.token == "" {
		http.Error(w, "dashboard disabled", http.StatusNotFound)
		return false, false
	}
	// Magic link login: ?token=<DASHBOARD_TOKEN> sets an HttpOnly derived session cookie and strips the token from URL.
	if qTok := strings.TrimSpace(r.URL.Query().Get("token")); qTok != "" {
		if subtle.ConstantTimeCompare([]byte(qTok), []byte(d.token)) == 1 {
			d.setSessionCookie(w, r)
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return true, true
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false, false
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
		provided := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if subtle.ConstantTimeCompare([]byte(provided), []byte(d.token)) == 1 {
			return true, false
		}
	}
	if c, err := r.Cookie(cookieName); err == nil {
		val := strings.TrimSpace(c.Value)
		if subtle.ConstantTimeCompare([]byte(val), []byte(d.sessionCookieValue())) == 1 {
			return true, false
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>GhostTeam Login</title><link rel="stylesheet" href="/static/dashboard.css"></head><body style="display:flex;align-items:center;justify-content:center;min-height:100vh;padding:20px"><form method="POST" action="/login" class="card" style="width:100%;max-width:400px;margin:0;padding:28px"><div style="display:flex;align-items:center;gap:10px;margin-bottom:14px"><span class="brand-mark">GT</span><div><h2 style="margin:0;font-size:18px">GhostTeam</h2><div style="font-size:12px;color:var(--muted)">Admin Control Plane</div></div></div><p style="margin:0 0 14px;color:var(--muted);font-size:13.5px">Enter your admin dashboard token to review agent drafts, PR scorecards, and live activity.</p><input type="password" name="token" placeholder="Dashboard token" required autofocus style="margin-bottom:14px"><button type="submit" class="btn-approve" style="width:100%;background:#0f172a">Unlock Control Plane</button></form></body></html>`))
	return false, false
}

type approvalView struct {
	ID               string
	KindLabel        string
	Kind             string
	Recipient        string
	TicketID         string
	Body             string
	PreviewHTML      template.HTML
	BodyMarkdownHTML template.HTML
	CharCount        int
	Rationale        string
	RelevanceLabel   string
	Options          []string
	OptionsText      string
	Status           string
	DecisionReason   string
	CreatedLabel     string
	DecidedLabel     string
	Editable         bool
	ShowOptions      bool
	IsTelegramKind   bool
	IsGroupPost      bool
	IsReconcile      bool
	IsDraftPR        bool
	PRURL            string
	TargetChatID     int64
	ReconcileTopic   string
	ReconcileChap    string
	PositionA        string
	PositionAHTML    template.HTML
	SourceA          string
	PositionB        string
	PositionBHTML    template.HTML
	SourceB          string
}

type meetingView struct {
	Title        string
	BotID        string
	Participants string
	AudioKB      int64
	ChatCount    int
	Excerpt      string
	ExcerptHTML  template.HTML
	CapturedAt   string
}

type noteView struct {
	ID          string
	Sensitivity string
	ChapterHint string
	Content     string
	ContentHTML template.HTML
	UpdatedAt   string
}

type goalView struct {
	ID              string
	Status          string
	Title           string
	Description     string
	DescriptionHTML template.HTML
	Notes           string
	NotesHTML       template.HTML
}

type activityView struct {
	FromRole   string
	ToRole     string
	BadgeClass string
	Title      string
	TitleHTML  template.HTML
	Detail     string
	DetailHTML template.HTML
	Decision   string
	LinkURL    string
	LinkLabel  string
	TimeLabel  string
}

type devTaskView struct {
	ID           string
	Repo         string
	Objective    string
	Status       string
	PRURL        string
	Summary      string
	UpdatedLabel string
}

type dashboardData struct {
	TeamID            string
	GhostbookURL      string
	Paused            bool
	Metrics           store.Metrics
	Pending           []approvalView
	ApprovalGroups    []config.GroupChat
	SelfImproveRepos  []string
	DevTasks          []devTaskView
	GroupOnlyOutreach bool
	Goals             []goalView
	Activity          []activityView
	Recent            []approvalView
	Meetings          []meetingView
	Notes             []noteView
	CSRFToken         string
	Flash             string
	FlashError        string
	TimezoneLabel     string
	Telemetry         *telemetry.Snapshot
	RecentErrors      []telemetry.LogEntry
	RecentLLMCalls    []telemetry.LLMCallTrace
	LLMUsage          store.LLMUsageSummary
	Ops               OpsSummary
	TodaySpendLabel   string
	WeekSpendLabel    string
}

func (d *Dashboard) buildOpsSummary(ctx context.Context, now time.Time, llmUsage store.LLMUsageSummary) OpsSummary {
	dailyCap := defaultGitHubIssueExternalMaxDay
	if d.wl != nil && d.wl.GitHubIssueExternalMaxPerDay > 0 {
		dailyCap = d.wl.GitHubIssueExternalMaxPerDay
	}
	summary := OpsSummary{
		TodaySpendUSD:          llmUsage.TodayUSD,
		TodayCalls:             llmUsage.TodayCalls,
		WeekSpendUSD:           llmUsage.Last7DaysUSD,
		WeekCalls:              llmUsage.Last7DaysCalls,
		PRSpendCapUSD:          prReviewSpendCapUSD,
		ExternalIssuesDailyCap: dailyCap,
	}
	if d.store != nil {
		if raw, exists, err := d.store.GetRuntimeValue(ctx, prReviewGateQueueRuntimeKey); err == nil && exists && strings.TrimSpace(raw) != "" {
			var queue []struct {
				EstimatedSpendUSD float64 `json:"estimated_spend_usd"`
			}
			if err := json.Unmarshal([]byte(raw), &queue); err == nil {
				summary.ActiveReviewGatePRs = len(queue)
				for _, item := range queue {
					if item.EstimatedSpendUSD > summary.HighestPRSpendUSD {
						summary.HighestPRSpendUSD = item.EstimatedSpendUSD
					}
				}
			}
		}
		dayKey := githubIssueExternalDayPrefix + now.UTC().Format("2006-01-02")
		if raw, exists, err := d.store.GetRuntimeValue(ctx, dayKey); err == nil && exists {
			if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n > 0 {
				summary.ExternalIssuesToday = n
			}
		}
		if cnt, err := d.store.CountGoldenEvalTasks(ctx); err == nil && cnt > 0 {
			summary.GoldenEvalTasks = cnt
		}
	}
	summary.TodaySpendLabel = fmt.Sprintf("$%.2f", summary.TodaySpendUSD)
	summary.WeekSpendLabel = fmt.Sprintf("$%.2f", summary.WeekSpendUSD)
	summary.HighestPRSpendLabel = fmt.Sprintf("$%.2f", summary.HighestPRSpendUSD)
	summary.PRSpendCapLabel = fmt.Sprintf("$%.2f", summary.PRSpendCapUSD)
	return summary
}

func (d *Dashboard) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ok, redirected := d.authenticate(w, r)
	if !ok || redirected {
		return
	}

	ctx := r.Context()
	metrics, _ := d.store.Metrics(ctx)
	pendingRaw, _ := d.store.ListApprovals(ctx, "pending", 50)
	allRaw, _ := d.store.ListApprovals(ctx, "", 30)
	artifacts, _ := d.store.ListRecentMeetingArtifacts(ctx, 5)
	adminID, loc := d.primaryAdmin(ctx)
	notesRaw, _ := d.store.ListPrivateNotesForUser(ctx, adminID, true, 8)
	goalsRaw, _ := d.store.ListGoals(ctx, "")
	trajRaw, _ := d.store.ListRecentTrajectories(ctx, 18)

	pending := make([]approvalView, 0, len(pendingRaw))
	for _, a := range pendingRaw {
		pending = append(pending, d.toApprovalView(a, loc))
	}
	recent := make([]approvalView, 0, 12)
	for _, a := range allRaw {
		if a.Status == "pending" {
			continue
		}
		recent = append(recent, d.toApprovalView(a, loc))
		if len(recent) >= 12 {
			break
		}
	}
	meetings := make([]meetingView, 0, len(artifacts))
	for _, m := range artifacts {
		title := strings.TrimSpace(m.Title)
		if title == "" {
			title = m.BotID
		}
		excerpt := strings.TrimSpace(m.Transcript)
		if len([]rune(excerpt)) > 360 {
			excerpt = string([]rune(excerpt)[:357]) + "..."
		}
		meetings = append(meetings, meetingView{
			Title:        title,
			BotID:        m.BotID,
			Participants: strings.Join(m.Participants, ", "),
			AudioKB:      (m.AudioBytes + 1023) / 1024,
			ChatCount:    len(m.ChatMessages),
			Excerpt:      excerpt,
			ExcerptHTML:  renderMarkdownHTML(excerpt, d.wl.GhostbookURL),
			CapturedAt:   m.UpdatedAt.In(loc).Format("Jan 02, 3:04 PM MST"),
		})
	}
	notes := make([]noteView, 0, len(notesRaw))
	for _, n := range notesRaw {
		notes = append(notes, noteView{
			ID:          n.ID,
			Sensitivity: n.Sensitivity,
			ChapterHint: n.ChapterHint,
			Content:     n.Content,
			ContentHTML: renderMarkdownHTML(n.Content, d.wl.GhostbookURL),
			UpdatedAt:   n.UpdatedAt.In(loc).Format("Jan 02, 3:04 PM MST"),
		})
	}

	goals := make([]goalView, 0, len(goalsRaw))
	for _, g := range goalsRaw {
		if g.Status == "completed" {
			continue
		}
		goals = append(goals, goalView{
			ID:              g.ID,
			Status:          g.Status,
			Title:           g.Title,
			Description:     g.Description,
			DescriptionHTML: renderMarkdownHTML(g.Description, d.wl.GhostbookURL),
			Notes:           g.Notes,
			NotesHTML:       renderMarkdownHTML(g.Notes, d.wl.GhostbookURL),
		})
	}

	activity := make([]activityView, 0, len(trajRaw))
	for _, tr := range trajRaw {
		activity = append(activity, toActivityView(tr, loc, d.wl.GhostbookURL))
	}

	var snapPtr *telemetry.Snapshot
	var recentErrs []telemetry.LogEntry
	var recentLLM []telemetry.LLMCallTrace
	if d.telemetry != nil {
		snap := d.telemetry.Snapshot()
		snapPtr = &snap
		recentErrs = snap.RecentErrors
		if len(recentErrs) > 10 {
			recentErrs = recentErrs[:10]
		}
		recentLLM = snap.RecentLLMCalls
		if len(recentLLM) > 10 {
			recentLLM = recentLLM[:10]
		}
	}

	nowUTC := time.Now().UTC()
	llmUsage, _ := d.store.LLMUsageSummary(ctx, nowUTC, 7)
	opsSummary := d.buildOpsSummary(ctx, nowUTC, llmUsage)
	devTasksRaw, _ := d.store.ListDevTasks(ctx, adminID, 10)
	devTasks := make([]devTaskView, 0, len(devTasksRaw))
	for _, dt := range devTasksRaw {
		devTasks = append(devTasks, devTaskView{
			ID:           dt.ID,
			Repo:         dt.Repo,
			Objective:    clipRunes(dt.Objective, 180),
			Status:       dt.Status,
			PRURL:        dt.PRURL,
			Summary:      clipRunes(dt.Summary, 180),
			UpdatedLabel: dt.UpdatedAt.In(loc).Format("Jan 02, 3:04 PM MST"),
		})
	}
	data := dashboardData{
		TeamID:            d.wl.TeamID,
		GhostbookURL:      d.wl.GhostbookURL,
		Paused:            metrics.Paused,
		Metrics:           metrics,
		Pending:           pending,
		ApprovalGroups:    d.wl.ApprovalGroups(),
		SelfImproveRepos:  d.wl.SelfImproveRepos,
		DevTasks:          devTasks,
		GroupOnlyOutreach: d.wl.GroupOnlyOutreach,
		Goals:             goals,
		Activity:          activity,
		Recent:            recent,
		Meetings:          meetings,
		Notes:             notes,
		CSRFToken:         d.csrfToken(),
		Flash:             strings.TrimSpace(r.URL.Query().Get("msg")),
		FlashError:        strings.TrimSpace(r.URL.Query().Get("err")),
		TimezoneLabel:     loc.String(),
		Telemetry:         snapPtr,
		RecentErrors:      recentErrs,
		RecentLLMCalls:    recentLLM,
		LLMUsage:          llmUsage,
		Ops:               opsSummary,
		TodaySpendLabel:   fmt.Sprintf("$%.3f", llmUsage.TodayUSD),
		WeekSpendLabel:    fmt.Sprintf("$%.3f", llmUsage.Last7DaysUSD),
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = d.tmpl.Execute(w, data)
}

func (d *Dashboard) handleDecide(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ok, redirected := d.authenticate(w, r)
	if !ok || redirected {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.FormValue("csrf")), []byte(d.csrfToken())) != 1 {
		http.Error(w, "invalid csrf token", http.StatusForbidden)
		return
	}

	aprID := strings.TrimSpace(r.FormValue("id"))
	action := strings.TrimSpace(r.FormValue("action"))
	editedBody := strings.TrimSpace(r.FormValue("body"))
	reason := strings.TrimSpace(r.FormValue("reason"))
	validAction := action == "approve" || action == "reject" || action == "redraft" ||
		action == "adopt_a" || action == "adopt_b" || action == "adopt_synthesis" || action == "record_open" || action == "ask_both"
	if aprID == "" || !validAction {
		http.Redirect(w, r, "/?err="+url.QueryEscape("Missing approval id or action"), http.StatusSeeOther)
		return
	}

	if action == "redraft" {
		updated, err := d.orch.RedraftApproval(r.Context(), aprID, reason)
		if err != nil {
			http.Redirect(w, r, "/?err="+url.QueryEscape(fmt.Sprintf("Redraft %s failed: %v", aprID, err)), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/?msg="+url.QueryEscape(fmt.Sprintf("Regenerated draft for %s.", updated.ID)), http.StatusSeeOther)
		return
	}

	adminID, _ := d.primaryAdmin(r.Context())
	if action == "adopt_a" || action == "adopt_b" || action == "adopt_synthesis" || action == "record_open" || action == "ask_both" {
		decided, err := d.orch.ResolveOpinionReconciliation(r.Context(), aprID, action, editedBody, reason, adminID)
		if err != nil {
			http.Redirect(w, r, "/?err="+url.QueryEscape(fmt.Sprintf("Reconcile %s failed: %v", aprID, err)), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/?msg="+url.QueryEscape(fmt.Sprintf("Reconciled %s via %s", decided.ID, action)), http.StatusSeeOther)
		return
	}
	var editedOpts []string
	if rawOpts := strings.TrimSpace(r.FormValue("options")); rawOpts != "" {
		for _, line := range strings.Split(rawOpts, "\n") {
			if t := strings.TrimSpace(line); t != "" {
				editedOpts = append(editedOpts, t)
			}
		}
	}
	var decided store.Approval
	var err error
	if rawTarget := strings.TrimSpace(r.FormValue("target_chat_id")); rawTarget != "" {
		targetChatID, pErr := strconv.ParseInt(rawTarget, 10, 64)
		if pErr != nil {
			http.Redirect(w, r, "/?err="+url.QueryEscape("Invalid target group ID"), http.StatusSeeOther)
			return
		}
		decided, err = d.orch.ReviewGroupPostApproval(r.Context(), aprID, action, editedBody, targetChatID, reason, adminID)
	} else if rawDelivery := strings.TrimSpace(r.FormValue("delivery_chat_id")); rawDelivery != "" {
		deliveryChatID, pErr := strconv.ParseInt(rawDelivery, 10, 64)
		if pErr != nil {
			http.Redirect(w, r, "/?err="+url.QueryEscape("Invalid delivery channel ID"), http.StatusSeeOther)
			return
		}
		includeMention := true
		if r.FormValue("mention_control") == "1" {
			includeMention = r.FormValue("include_mention") == "1"
		}
		decided, err = d.orch.ReviewOutreachApprovalWithMention(r.Context(), aprID, action, editedBody, editedOpts, deliveryChatID, includeMention, reason, adminID)
	} else {
		decided, err = d.orch.ReviewApprovalWithOptions(r.Context(), aprID, action, editedBody, editedOpts, reason, adminID)
	}
	if err != nil {
		http.Redirect(w, r, "/?err="+url.QueryEscape(fmt.Sprintf("%s failed: %v", aprID, err)), http.StatusSeeOther)
		return
	}
	msg := fmt.Sprintf("Saved %s -> %s", decided.ID, decided.Status)
	if reason != "" {
		msg += " (feedback recorded)"
	}
	http.Redirect(w, r, "/?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (d *Dashboard) handleSubmitDevTask(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ok, redirected := d.authenticate(w, r)
	if !ok || redirected {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.FormValue("csrf")), []byte(d.csrfToken())) != 1 {
		http.Error(w, "invalid csrf token", http.StatusForbidden)
		return
	}
	repo := strings.TrimSpace(r.FormValue("repo"))
	objective := strings.TrimSpace(r.FormValue("objective"))
	if repo == "" || objective == "" {
		http.Redirect(w, r, "/?err="+url.QueryEscape("Select a repository and enter an engineering objective."), http.StatusSeeOther)
		return
	}
	adminID, _ := d.primaryAdmin(r.Context())
	task, err := d.orch.SubmitDevTask(r.Context(), adminID, repo, objective)
	if err != nil {
		http.Redirect(w, r, "/?err="+url.QueryEscape(fmt.Sprintf("Dev task failed: %v", err)), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/?msg="+url.QueryEscape(fmt.Sprintf("Dispatched %s for %s (%s).", task.ID, task.Repo, task.Status)), http.StatusSeeOther)
}

func (d *Dashboard) handlePause(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ok, redirected := d.authenticate(w, r)
	if !ok || redirected {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.FormValue("csrf")), []byte(d.csrfToken())) != 1 {
		http.Error(w, "invalid csrf token", http.StatusForbidden)
		return
	}
	pause := strings.EqualFold(strings.TrimSpace(r.FormValue("paused")), "true")
	reason := "web_dashboard_resume"
	if pause {
		reason = "web_dashboard_pause"
	}
	if err := d.store.SetPaused(r.Context(), pause, reason); err != nil {
		http.Redirect(w, r, "/?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	label := "Resumed GhostTeam outbound traffic."
	if pause {
		label = "Paused GhostTeam outbound traffic."
	}
	http.Redirect(w, r, "/?msg="+url.QueryEscape(label), http.StatusSeeOther)
}

func (d *Dashboard) primaryAdmin(_ context.Context) (int64, *time.Location) {
	admins := d.wl.AdminUsers()
	if len(admins) == 0 {
		return 0, time.UTC
	}
	loc := time.UTC
	if admins[0].Timezone != "" {
		if loaded, err := time.LoadLocation(admins[0].Timezone); err == nil {
			loc = loaded
		}
	}
	return admins[0].TelegramID, loc
}

func (d *Dashboard) toApprovalView(a store.Approval, loc *time.Location) approvalView {
	recipient := a.TargetEmail
	if a.TargetUserID < 0 {
		if grp, ok := d.wl.LookupApprovalGroup(a.TargetUserID); ok {
			recipient = fmt.Sprintf("Group: %s", grp.Name)
		} else {
			recipient = fmt.Sprintf("Telegram Group %d", a.TargetUserID)
		}
	} else if a.TargetUserID != 0 {
		if u, ok := d.wl.LookupUser(a.TargetUserID); ok {
			if u.Honorific != "" && u.Honorific != u.DisplayName {
				recipient = fmt.Sprintf("%s (%s)", u.DisplayName, u.Honorific)
			} else {
				recipient = u.DisplayName
			}
		} else if recipient == "" {
			recipient = fmt.Sprintf("Telegram #%d", a.TargetUserID)
		}
	}
	if recipient == "" {
		recipient = "Master Book / System"
	}
	kindLabel := a.Kind
	switch a.Kind {
	case "proactive_dm":
		if d.wl.GroupOnlyOutreach {
			kindLabel = "Group Outreach"
		} else {
			kindLabel = "Proactive DM"
		}
	case "group_post":
		kindLabel = "Group Recap"
	case "book_patch":
		kindLabel = "Master Book Patch"
	case "self_improve_pr":
		kindLabel = "Self-Improve PR Proposal"
	case "draft_pr_review":
		kindLabel = "PR Ready for Review"
	case "conflict_escalation":
		kindLabel = "Conflict Halt"
	case "opinion_reconciliation":
		kindLabel = "Opinion Reconciliation"
	case "onboarding":
		kindLabel = "Colleague Onboarding"
	case "meeting_join":
		kindLabel = "Meeting Join"
	case "staging_promotion":
		kindLabel = "Staging Deploy"
	case "calendar_invite":
		kindLabel = "Calendar Invite"
	}
	decidedLabel := ""
	if a.DecidedAt != nil {
		decidedLabel = a.DecidedAt.In(loc).Format("Jan 02, 3:04 PM MST")
	}
	var opts []string
	var rationale, relLabel string
	if a.Kind == "proactive_dm" {
		var meta orchestrator.ProactiveDMMeta
		if json.Unmarshal([]byte(a.MetadataJSON), &meta) == nil {
			if len(meta.Options) > 0 {
				opts = meta.Options
			}
			rationale = strings.TrimSpace(meta.Rationale)
			if meta.RelevanceScore > 0 {
				relLabel = fmt.Sprintf("p=%.2f", meta.RelevanceScore)
			}
			if meta.SourceKind != "" {
				kindLabel = "Interest Share"
			}
		}
	}
	if a.Kind == "group_post" {
		var meta orchestrator.GroupPostMeta
		if json.Unmarshal([]byte(a.MetadataJSON), &meta) == nil {
			rationale = strings.TrimSpace(meta.Rationale)
			if meta.ImportanceScore > 0 {
				relLabel = fmt.Sprintf("p=%.2f", meta.ImportanceScore)
			}
		}
	}
	if a.Kind == "self_improve_pr" && a.MetadataJSON != "" {
		var meta struct {
			Repo      string  `json:"repo"`
			AvgScore  float64 `json:"avg_score"`
			Rationale string  `json:"rationale"`
		}
		if json.Unmarshal([]byte(a.MetadataJSON), &meta) == nil {
			if meta.Repo != "" {
				recipient = "Repo: " + meta.Repo
			}
			rationale = strings.TrimSpace(meta.Rationale)
			if meta.AvgScore > 0 {
				relLabel = fmt.Sprintf("panel avg=%.2f", meta.AvgScore)
			}
		}
	}
	var prURL string
	if a.Kind == "draft_pr_review" && a.MetadataJSON != "" {
		var meta struct {
			Repo      string `json:"repo"`
			Title     string `json:"title"`
			Branch    string `json:"branch"`
			PRURL     string `json:"pr_url"`
			Rationale string `json:"rationale"`
		}
		if json.Unmarshal([]byte(a.MetadataJSON), &meta) == nil {
			if meta.Repo != "" {
				recipient = meta.Repo
				if meta.Title != "" {
					recipient = meta.Repo + " · " + meta.Title
				}
			}
			prURL = strings.TrimSpace(meta.PRURL)
			rationale = strings.TrimSpace(meta.Rationale)
			if meta.Branch != "" {
				relLabel = meta.Branch
			}
		}
		if prURL == "" {
			prURL = activityGHPRRe.FindString(a.Body)
		}
	}
	var recTopic, recChap, posA, srcA, posB, srcB string
	if a.Kind == "opinion_reconciliation" {
		var meta orchestrator.OpinionReconciliationMeta
		if json.Unmarshal([]byte(a.MetadataJSON), &meta) == nil {
			recTopic = strings.TrimSpace(meta.Topic)
			recChap = strings.TrimSpace(meta.Chapter)
			posA = strings.TrimSpace(meta.PositionA)
			srcA = strings.TrimSpace(meta.SourceA)
			posB = strings.TrimSpace(meta.PositionB)
			srcB = strings.TrimSpace(meta.SourceB)
			if recTopic != "" {
				recipient = recTopic
			}
		}
	}
	isTGKind := a.Kind == "proactive_dm" || a.Kind == "group_post"
	return approvalView{
		ID:               a.ID,
		KindLabel:        kindLabel,
		Kind:             a.Kind,
		Recipient:        recipient,
		TicketID:         a.TicketID,
		Body:             a.Body,
		PreviewHTML:      renderTelegramPreviewHTML(a.Body),
		BodyMarkdownHTML: renderMarkdownHTML(a.Body, d.wl.GhostbookURL),
		CharCount:        utf8.RuneCountInString(strings.TrimSpace(a.Body)),
		Rationale:        rationale,
		RelevanceLabel:   relLabel,
		Options:          opts,
		OptionsText:      strings.Join(opts, "\n"),
		Status:           a.Status,
		DecisionReason:   a.DecisionReason,
		CreatedLabel:     a.CreatedAt.In(loc).Format("Jan 02, 3:04 PM MST"),
		DecidedLabel:     decidedLabel,
		Editable:         a.Kind == "proactive_dm" || a.Kind == "group_post" || a.Kind == "opinion_reconciliation" || a.Kind == "self_improve_pr",
		ShowOptions:      a.Kind == "proactive_dm",
		IsTelegramKind:   isTGKind,
		IsGroupPost:      a.Kind == "group_post",
		IsReconcile:      a.Kind == "opinion_reconciliation",
		IsDraftPR:        a.Kind == "draft_pr_review",
		PRURL:            prURL,
		TargetChatID:     a.TargetUserID,
		ReconcileTopic:   recTopic,
		ReconcileChap:    recChap,
		PositionA:        posA,
		PositionAHTML:    renderMarkdownHTML(posA, d.wl.GhostbookURL),
		SourceA:          srcA,
		PositionB:        posB,
		PositionBHTML:    renderMarkdownHTML(posB, d.wl.GhostbookURL),
		SourceB:          srcB,
	}
}

func toActivityView(tr store.Trajectory, loc *time.Location, bookBaseURL string) activityView {
	fromRole, toRole, badge := "Agent Team", tr.EventType, "kind"
	switch tr.EventType {
	case "book_guardian_commit", "book_guardian_synced":
		fromRole, toRole, badge = "Book Guardian", "Knowledge Compiler", "approved"
	case "passive_group_digest":
		fromRole, toRole, badge = "Passive Observer", "Knowledge Compiler", "kind"
	case "compiler_auto_patched", "compiler_created_chapter", "compiler_approved_patch":
		fromRole, toRole, badge = "Knowledge Compiler", "Master Book", "approved"
	case "compiler_auto_patch_failed":
		fromRole, toRole, badge = "Knowledge Compiler", "Diagnostics", "rejected"
	case "contradiction_halt":
		fromRole, toRole, badge = "Decision Gate", "Admin Inbox", "rejected"
	case "opinion_reconciled", "opinion_recorded_open":
		fromRole, toRole, badge = "Opinion Reconciler", "Master Book", "approved"
	case "opinion_reconciliation_ask_both":
		fromRole, toRole, badge = "Opinion Reconciler", "Team Stakeholders", "kind"
	case "supervisor_goal_cycle":
		fromRole, toRole, badge = "Goal Supervisor", "Scout Agent", "kind"
	case "self_improve_pr_queued":
		fromRole, toRole, badge = "4-Persona Panel", "Admin Inbox", "approved"
	case "self_improve_decision_queued":
		fromRole, toRole, badge = "4-Persona Panel", "Team Decision", "kind"
	case "self_improve_dropped":
		fromRole, toRole, badge = "4-Persona Panel", "Vetoed / Dropped", "rejected"
	case "self_improve_pr_dispatched":
		fromRole, toRole, badge = "Coordinator", "Cloud Run Builder", "approved"
	case "self_improve_pr_completed":
		fromRole, toRole, badge = "Cloud Run Builder", "Pilot Admin", "approved"
	case "pr_opened_awaiting_review":
		fromRole, toRole, badge = "Cloud Run Builder", "3-Persona PR Reviewers", "kind"
	case "pr_review_fix_dispatched":
		fromRole, toRole, badge = "3-Persona PR Reviewers", "Cloud Run Builder", "kind"
	case "pr_review_recommended_approve":
		fromRole, toRole, badge = "3-Persona PR Reviewers", "Pilot Admin", "approved"
	case "pr_review_rejected":
		fromRole, toRole, badge = "3-Persona PR Reviewers", "Agent-Rejected", "rejected"
	case "self_improve_pr_timeout":
		fromRole, toRole, badge = "Cloud Run Builder", "Timeout Alert", "rejected"
	case "group_recap_skipped_low_importance", "interest_share_skipped":
		fromRole, toRole, badge = "Decision Gate", "Filtered Noise", "kind"
	case "admin_approval":
		fromRole, toRole, badge = "Pilot Admin", "Coordinator", "approved"
	case "admin_rejection":
		fromRole, toRole, badge = "Pilot Admin", "Agent Memory", "rejected"
	}

	title := strings.TrimSpace(tr.BeforeText)
	if len([]rune(title)) > 160 {
		title = string([]rune(title)[:157]) + "..."
	}
	detail := strings.TrimSpace(tr.AfterText)
	if len([]rune(detail)) > 480 {
		detail = string([]rune(detail)[:477]) + "..."
	}
	timeLabel := ""
	if !tr.CreatedAt.IsZero() {
		timeLabel = tr.CreatedAt.In(loc).Format("Jan 02, 3:04 PM MST")
	}
	linkURL, linkLabel := extractActivityLink(tr.AfterText)
	return activityView{
		FromRole:   fromRole,
		ToRole:     toRole,
		BadgeClass: badge,
		Title:      title,
		TitleHTML:  renderMarkdownHTML(title, bookBaseURL),
		Detail:     detail,
		DetailHTML: renderMarkdownHTML(detail, bookBaseURL),
		Decision:   strings.TrimSpace(tr.Decision),
		LinkURL:    linkURL,
		LinkLabel:  linkLabel,
		TimeLabel:  timeLabel,
	}
}

var activityGHPRRe = regexp.MustCompile(`https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/pull/[0-9]+`)

func extractActivityLink(text string) (string, string) {
	if u := activityGHPRRe.FindString(text); u != "" {
		return u, "Open Pull Request on GitHub"
	}
	return "", ""
}

func clipRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max]) + "..."
}

//go:embed templates/dashboard.html
var dashboardHTML string

//go:embed static/dashboard.css
var dashboardCSS []byte

//go:embed static/htmx.min.js
var htmxMinJS []byte

//go:embed static/css/monograph-console.css static/fonts/source-sans-3-normal.woff2 static/fonts/jetbrains-mono-normal.woff2 static/fonts/jetbrains-mono-italic.woff2
var monographStaticFS embed.FS
