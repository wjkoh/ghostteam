package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/orchestrator"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telemetry"
)

const cookieName = "ghostteam_admin"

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

// Register attaches the dashboard handlers to mux on "/", "/approvals/decide", "/runtime/pause", and "/api/telemetry".
func (d *Dashboard) Register(mux *http.ServeMux) {
	mux.HandleFunc("/", d.handleIndex)
	mux.HandleFunc("/approvals/decide", d.handleDecide)
	mux.HandleFunc("/runtime/pause", d.handlePause)
	mux.HandleFunc("/api/telemetry", d.handleTelemetry)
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
	snap := d.telemetry.Snapshot()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(snap)
}

func (d *Dashboard) csrfToken() string {
	mac := hmac.New(sha256.New, []byte(d.token))
	_, _ = mac.Write([]byte("ghostteam-csrf-v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

func (d *Dashboard) authenticate(w http.ResponseWriter, r *http.Request) (ok bool, redirected bool) {
	if d.token == "" {
		http.Error(w, "dashboard disabled", http.StatusNotFound)
		return false, false
	}
	// Magic link login: ?token=<DASHBOARD_TOKEN> sets an HttpOnly Secure cookie and strips the token from URL.
	if qTok := strings.TrimSpace(r.URL.Query().Get("token")); qTok != "" {
		if subtle.ConstantTimeCompare([]byte(qTok), []byte(d.token)) == 1 {
			http.SetCookie(w, &http.Cookie{
				Name:     cookieName,
				Value:    d.token,
				Path:     "/",
				HttpOnly: true,
				Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
				SameSite: http.SameSiteLaxMode,
				MaxAge:   30 * 24 * 3600,
			})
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
		if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(c.Value)), []byte(d.token)) == 1 {
			return true, false
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>GhostTeam Login</title><style>body{font-family:-apple-system,BlinkMacSystemFont,sans-serif;max-width:420px;margin:80px auto;padding:0 20px;color:#111;background:#fafafa}form{background:#fff;padding:24px;border-radius:12px;border:1px solid #e5e7eb}input{width:100%;box-sizing:border-box;padding:10px 12px;border:1px solid #d1d5db;border-radius:8px;margin:12px 0;font-size:15px}button{width:100%;padding:10px;border:0;border-radius:8px;background:#111827;color:#fff;font-weight:600;cursor:pointer}</style></head><body><form method="GET" action="/"><h2 style="margin:0 0 8px">GhostTeam Admin</h2><p style="margin:0 0 12px;color:#6b7280;font-size:14px">Enter your dashboard token to review pending agent messages.</p><input type="password" name="token" placeholder="Dashboard token" required autofocus><button type="submit">Unlock Inbox</button></form></body></html>`))
	return false, false
}

type approvalView struct {
	ID             string
	KindLabel      string
	Kind           string
	Recipient      string
	TicketID       string
	Body           string
	PreviewHTML    template.HTML
	Rationale      string
	RelevanceLabel string
	Options        []string
	OptionsText    string
	Status         string
	DecisionReason string
	CreatedLabel   string
	DecidedLabel   string
	Editable       bool
	ShowOptions    bool
	IsGroupPost    bool
	IsReconcile    bool
	IsDraftPR      bool
	PRURL          string
	TargetChatID   int64
	ReconcileTopic string
	ReconcileChap  string
	PositionA      string
	SourceA        string
	PositionB      string
	SourceB        string
}

type meetingView struct {
	Title        string
	BotID        string
	Participants string
	AudioKB      int64
	ChatCount    int
	Excerpt      string
	CapturedAt   string
}

type noteView struct {
	ID          string
	Sensitivity string
	ChapterHint string
	Content     string
	UpdatedAt   string
}

type goalView struct {
	ID          string
	Status      string
	Title       string
	Description string
	Notes       string
}

type activityView struct {
	FromRole   string
	ToRole     string
	BadgeClass string
	Title      string
	Detail     string
	Decision   string
	LinkURL    string
	LinkLabel  string
	TimeLabel  string
}

type dashboardData struct {
	TeamID            string
	GhostbookURL      string
	Paused            bool
	Metrics           store.Metrics
	Pending           []approvalView
	ApprovalGroups    []config.GroupChat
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
			UpdatedAt:   n.UpdatedAt.In(loc).Format("Jan 02, 3:04 PM MST"),
		})
	}

	goals := make([]goalView, 0, len(goalsRaw))
	for _, g := range goalsRaw {
		if g.Status == "completed" {
			continue
		}
		goals = append(goals, goalView{
			ID:          g.ID,
			Status:      g.Status,
			Title:       g.Title,
			Description: g.Description,
			Notes:       g.Notes,
		})
	}

	activity := make([]activityView, 0, len(trajRaw))
	for _, tr := range trajRaw {
		activity = append(activity, toActivityView(tr, loc))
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

	data := dashboardData{
		TeamID:            d.wl.TeamID,
		GhostbookURL:      d.wl.GhostbookURL,
		Paused:            metrics.Paused,
		Metrics:           metrics,
		Pending:           pending,
		ApprovalGroups:    d.wl.ApprovalGroups(),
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
		http.Redirect(w, r, "/?msg="+url.QueryEscape(fmt.Sprintf("Regenerated draft for %s with Gemini 4 Neon.", updated.ID)), http.StatusSeeOther)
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
	return approvalView{
		ID:             a.ID,
		KindLabel:      kindLabel,
		Kind:           a.Kind,
		Recipient:      recipient,
		TicketID:       a.TicketID,
		Body:           a.Body,
		PreviewHTML:    renderTelegramPreviewHTML(a.Body),
		Rationale:      rationale,
		RelevanceLabel: relLabel,
		Options:        opts,
		OptionsText:    strings.Join(opts, "\n"),
		Status:         a.Status,
		DecisionReason: a.DecisionReason,
		CreatedLabel:   a.CreatedAt.In(loc).Format("Jan 02, 3:04 PM MST"),
		DecidedLabel:   decidedLabel,
		Editable:       a.Kind == "proactive_dm" || a.Kind == "group_post" || a.Kind == "opinion_reconciliation" || a.Kind == "self_improve_pr",
		ShowOptions:    a.Kind == "proactive_dm",
		IsGroupPost:    a.Kind == "group_post",
		IsReconcile:    a.Kind == "opinion_reconciliation",
		IsDraftPR:      a.Kind == "draft_pr_review",
		PRURL:          prURL,
		TargetChatID:   a.TargetUserID,
		ReconcileTopic: recTopic,
		ReconcileChap:  recChap,
		PositionA:      posA,
		SourceA:        srcA,
		PositionB:      posB,
		SourceB:        srcB,
	}
}

var tgPreviewTagRe = regexp.MustCompile(`(?is)</?(?:b|i|code|blockquote)>|<a\s+href="(https?://[^"]+)">|</a>`)

// renderTelegramPreviewHTML safely renders a Telegram HTML draft into a sanitized dashboard preview bubble,
// escaping all untrusted markup while preserving only <b>, <i>, <code>, <blockquote>, and http(s) <a href>.
func renderTelegramPreviewHTML(raw string) template.HTML {
	normalized := strings.ReplaceAll(strings.TrimSpace(raw), "\r\n", "\n")
	if normalized == "" {
		return ""
	}
	matches := tgPreviewTagRe.FindAllStringSubmatchIndex(normalized, -1)
	var b strings.Builder
	b.Grow(len(normalized) + 64)
	last := 0
	writeText := func(s string) {
		escaped := html.EscapeString(s)
		// Restore already-valid &amp; from Telegram HTML so "&amp;" does not double-escape in preview.
		escaped = strings.ReplaceAll(escaped, "&amp;amp;", "&amp;")
		escaped = strings.ReplaceAll(escaped, "\n", "<br>")
		b.WriteString(escaped)
	}
	for _, m := range matches {
		if m[0] > last {
			writeText(normalized[last:m[0]])
		}
		tag := normalized[m[0]:m[1]]
		if m[2] >= 0 && m[3] >= 0 {
			href := normalized[m[2]:m[3]]
			b.WriteString(`<a href="` + html.EscapeString(href) + `" target="_blank" rel="noopener">`)
		} else {
			b.WriteString(strings.ToLower(tag))
		}
		last = m[1]
	}
	if last < len(normalized) {
		writeText(normalized[last:])
	}
	out := b.String()
	out = strings.ReplaceAll(out, "<br><blockquote>", "<blockquote>")
	out = strings.ReplaceAll(out, "<blockquote><br>", "<blockquote>")
	out = strings.ReplaceAll(out, "<br></blockquote>", "</blockquote>")
	return template.HTML(out)
}

func toActivityView(tr store.Trajectory, loc *time.Location) activityView {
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
	if len([]rune(title)) > 120 {
		title = string([]rune(title)[:117]) + "..."
	}
	detail := strings.TrimSpace(tr.AfterText)
	if len([]rune(detail)) > 360 {
		detail = string([]rune(detail)[:357]) + "..."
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
		Detail:     detail,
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

//go:embed templates/dashboard.html
var dashboardHTML string
