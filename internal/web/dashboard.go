package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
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
)

const cookieName = "ghostteam_admin"

// Dashboard renders the token-gated HTML approval inbox and operations overview at "/".
type Dashboard struct {
	token string
	wl    *config.Whitelist
	store *store.Store
	orch  *orchestrator.Orchestrator
	tmpl  *template.Template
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

// Register attaches the dashboard handlers to mux on "/", "/approvals/decide", and "/runtime/pause".
func (d *Dashboard) Register(mux *http.ServeMux) {
	mux.HandleFunc("/", d.handleIndex)
	mux.HandleFunc("/approvals/decide", d.handleDecide)
	mux.HandleFunc("/runtime/pause", d.handlePause)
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

type dashboardData struct {
	TeamID         string
	GhostbookURL   string
	Paused         bool
	Metrics        store.Metrics
	Pending        []approvalView
	ApprovalGroups []config.GroupChat
	Goals          []goalView
	Recent         []approvalView
	Meetings       []meetingView
	Notes          []noteView
	CSRFToken      string
	Flash          string
	FlashError     string
	TimezoneLabel  string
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

	data := dashboardData{
		TeamID:         d.wl.TeamID,
		GhostbookURL:   d.wl.GhostbookURL,
		Paused:         metrics.Paused,
		Metrics:        metrics,
		Pending:        pending,
		ApprovalGroups: d.wl.ApprovalGroups(),
		Goals:          goals,
		Recent:         recent,
		Meetings:       meetings,
		Notes:          notes,
		CSRFToken:      d.csrfToken(),
		Flash:          strings.TrimSpace(r.URL.Query().Get("msg")),
		FlashError:     strings.TrimSpace(r.URL.Query().Get("err")),
		TimezoneLabel:  loc.String(),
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
		action == "adopt_a" || action == "adopt_b" || action == "adopt_synthesis" || action == "ask_both"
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
	if action == "adopt_a" || action == "adopt_b" || action == "adopt_synthesis" || action == "ask_both" {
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
		decided, err = d.orch.ReviewOutreachApproval(r.Context(), aprID, action, editedBody, editedOpts, deliveryChatID, reason, adminID)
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
		kindLabel = "Proactive DM"
	case "group_post":
		kindLabel = "Group Recap"
	case "book_patch":
		kindLabel = "Master Book Patch"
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
		Editable:       a.Kind == "proactive_dm" || a.Kind == "group_post" || a.Kind == "opinion_reconciliation",
		ShowOptions:    a.Kind == "proactive_dm",
		IsGroupPost:    a.Kind == "group_post",
		IsReconcile:    a.Kind == "opinion_reconciliation",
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

const dashboardHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>GhostTeam Approval Inbox · {{.TeamID}}</title>
<style>
  :root { --bg:#f8fafc; --card:#ffffff; --ink:#0f172a; --muted:#475569; --line:#e2e8f0; --accent:#0f172a; --ok:#059669; --warn:#b45309; --bad:#dc2626; }
  * { box-sizing:border-box; }
  body { margin:0; font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif; background:var(--bg); color:var(--ink); line-height:1.5; }
  .wrap { max-width:940px; margin:0 auto; padding:24px 16px 64px; }
  header { display:flex; flex-wrap:wrap; align-items:center; justify-content:space-between; gap:12px; margin-bottom:20px; }
  h1 { margin:0; font-size:22px; letter-spacing:-0.02em; }
  .sub { color:var(--muted); font-size:13px; margin-top:2px; }
  .pill { display:inline-flex; align-items:center; gap:6px; padding:4px 10px; border-radius:999px; font-size:12px; font-weight:600; }
  .pill.live { background:#dcfce7; color:#166534; }
  .pill.paused { background:#fee2e2; color:#991b1b; }
  .pill.kind { background:#e0f2fe; color:#075985; }
  .pill.approved { background:#dcfce7; color:#166534; }
  .pill.rejected { background:#fee2e2; color:#991b1b; }
  .bar { display:grid; grid-template-columns:repeat(auto-fit,minmax(130px,1fr)); gap:10px; margin-bottom:22px; }
  .stat { background:var(--card); border:1px solid var(--line); border-radius:10px; padding:12px 14px; }
  .stat .v { font-size:20px; font-weight:700; }
  .stat .k { font-size:12px; color:var(--muted); }
  .flash { padding:12px 14px; border-radius:10px; margin-bottom:16px; font-size:14px; font-weight:500; }
  .flash.ok { background:#ecfdf5; border:1px solid #a7f3d0; color:#065f46; }
  .flash.err { background:#fef2f2; border:1px solid #fecaca; color:#991b1b; }
  h2 { font-size:16px; margin:26px 0 12px; color:var(--ink); display:flex; align-items:center; justify-content:space-between; }
  .card { background:var(--card); border:1px solid var(--line); border-radius:12px; padding:18px; margin-bottom:14px; box-shadow:0 1px 2px rgba(15,23,42,0.03); }
  .meta { display:flex; flex-wrap:wrap; align-items:center; gap:8px; font-size:13px; color:var(--muted); margin-bottom:12px; }
  .meta strong { color:var(--ink); }
  label { display:block; font-size:12px; font-weight:600; color:var(--muted); margin:10px 0 6px; text-transform:uppercase; letter-spacing:0.03em; }
  textarea, input[type=text] { width:100%; border:1px solid #cbd5e1; border-radius:8px; padding:10px 12px; font-family:inherit; font-size:15px; color:var(--ink); background:#fff; }
  textarea { min-height:96px; resize:vertical; line-height:1.55; }
  .readonly-body { white-space:pre-wrap; background:#f8fafc; border:1px solid var(--line); border-radius:8px; padding:12px; font-size:14px; }
  .tg-preview { background:#f8fbff; border:1px solid #dbeafe; border-radius:12px; padding:14px 16px; font-size:14.5px; line-height:1.62; color:#0f172a; margin-bottom:10px; word-break:keep-all; overflow-wrap:anywhere; }
  .tg-preview blockquote { margin:8px 0 2px; padding:8px 12px; background:#eff6ff; border-left:3px solid #2563eb; border-radius:0 8px 8px 0; font-size:13.5px; line-height:1.65; }
  .tg-preview i { color:#475569; font-size:13px; }
  .tg-preview code { background:#e2e8f0; padding:1px 5px; border-radius:4px; font-size:13px; }
  .actions { display:flex; flex-wrap:wrap; gap:10px; margin-top:14px; }
  button { border:0; border-radius:8px; padding:10px 16px; font-size:14px; font-weight:600; cursor:pointer; }
  .btn-approve { background:var(--ok); color:#fff; }
  .btn-reject { background:var(--bad); color:#fff; }
  .btn-ghost { background:#fff; color:var(--ink); border:1px solid var(--line); padding:7px 12px; font-size:13px; }
  .empty { background:var(--card); border:1px dashed #cbd5e1; border-radius:12px; padding:24px; text-align:center; color:var(--muted); font-size:14px; }
  table { width:100%; border-collapse:collapse; background:var(--card); border:1px solid var(--line); border-radius:12px; overflow:hidden; font-size:13px; }
  th, td { text-align:left; padding:10px 12px; border-bottom:1px solid var(--line); vertical-align:top; }
  th { background:#f8fafc; color:var(--muted); font-weight:600; }
  tr:last-child td { border-bottom:0; }
  a { color:#2563eb; text-decoration:none; }
  a:hover { text-decoration:underline; }
</style>
</head>
<body>
<div class="wrap">
  <header>
    <div>
      <h1>GhostTeam Approval Inbox</h1>
      <div class="sub">Team <code>{{.TeamID}}</code>{{if .GhostbookURL}} · <a href="{{.GhostbookURL}}" target="_blank" rel="noopener">Open Master Book</a>{{end}} · Times in {{.TimezoneLabel}}</div>
    </div>
    <div style="display:flex;align-items:center;gap:10px">
      {{if .Paused}}<span class="pill paused">PAUSED</span>{{else}}<span class="pill live">LIVE</span>{{end}}
      <form method="POST" action="/runtime/pause" style="margin:0">
        <input type="hidden" name="csrf" value="{{.CSRFToken}}">
        <input type="hidden" name="paused" value="{{if .Paused}}false{{else}}true{{end}}">
        <button type="submit" class="btn-ghost">{{if .Paused}}Resume Agent{{else}}Pause All Outbound{{end}}</button>
      </form>
    </div>
  </header>

  {{if .Flash}}<div class="flash ok">{{.Flash}}</div>{{end}}
  {{if .FlashError}}<div class="flash err">{{.FlashError}}</div>{{end}}

  <div class="bar">
    <div class="stat"><div class="v">{{len .Pending}}</div><div class="k">Pending Approvals</div></div>
    <div class="stat"><div class="v">{{.Metrics.OpenTickets}}</div><div class="k">Open Gaps</div></div>
    <div class="stat"><div class="v">{{.Metrics.ScheduledMeetings}}</div><div class="k">Scheduled Meetings</div></div>
    <div class="stat"><div class="v">{{len .Meetings}}</div><div class="k">Archived Meetings</div></div>
  </div>

  <h2>Pending Approvals ({{len .Pending}})</h2>
  {{if .Pending}}
    {{range .Pending}}
    <div class="card">
      <div class="meta">
        <span class="pill kind">{{.KindLabel}}</span>
        <strong>{{.Recipient}}</strong>
        {{if .TicketID}}· Ticket <code>{{.TicketID}}</code>{{end}}
        · <code>{{.ID}}</code>
        · {{.CreatedLabel}}
      </div>
      <form method="POST" action="/approvals/decide">
        <input type="hidden" name="csrf" value="{{$.CSRFToken}}">
        <input type="hidden" name="id" value="{{.ID}}">
        {{if .Rationale}}
        <div style="background:#f0f9ff;border:1px solid #bae6fd;border-radius:8px;padding:10px 12px;margin-bottom:10px;font-size:13px;color:#0c4a6e">
          <strong>{{if .IsGroupPost}}Target Group Rationale{{else}}Personalized Rationale{{end}}{{if .RelevanceLabel}} ({{.RelevanceLabel}}){{end}}:</strong> {{.Rationale}}
        </div>
        {{end}}
        {{if .IsGroupPost}}
        {{$target := .TargetChatID}}
        <label>Target Telegram Group (switch room before approving if needed)</label>
        <select name="target_chat_id" style="width:100%;padding:9px 12px;border:1px solid #cbd5e1;border-radius:8px;font-size:14px;background:#fff;margin-bottom:8px">
          {{range $.ApprovalGroups}}
          <option value="{{.ChatID}}" {{if eq .ChatID $target}}selected{{end}}>{{.Name}}{{if .Audience}} — {{.Audience}}{{end}}</option>
          {{end}}
        </select>
        {{end}}
        {{if and .ShowOptions $.ApprovalGroups}}
        <label>Delivery Channel (1:1 DM or Group with @mention and one-tap buttons)</label>
        <select name="delivery_chat_id" style="width:100%;padding:9px 12px;border:1px solid #cbd5e1;border-radius:8px;font-size:14px;background:#fff;margin-bottom:8px">
          <option value="0" selected>1:1 Direct Message to {{.Recipient}}</option>
          {{range $.ApprovalGroups}}
          <option value="{{.ChatID}}">Group: {{.Name}} (@mention + buttons)</option>
          {{end}}
        </select>
        {{end}}
        {{if .IsReconcile}}
        <div style="display:grid;grid-template-columns:repeat(auto-fit,minmax(260px,1fr));gap:10px;margin-bottom:10px">
          <div style="background:#fefce8;border:1px solid #fde68a;border-radius:8px;padding:10px 12px;font-size:13px">
            <strong>Position A{{if .SourceA}} ({{.SourceA}}){{end}}</strong>
            <div style="margin-top:4px;white-space:pre-wrap">{{.PositionA}}</div>
          </div>
          <div style="background:#eff6ff;border:1px solid #bfdbfe;border-radius:8px;padding:10px 12px;font-size:13px">
            <strong>Position B{{if .SourceB}} ({{.SourceB}}){{end}}</strong>
            <div style="margin-top:4px;white-space:pre-wrap">{{.PositionB}}</div>
          </div>
        </div>
        {{if .ReconcileChap}}<div style="font-size:12px;color:var(--muted);margin-bottom:6px">Target Master Book chapter: <code>{{.ReconcileChap}}</code></div>{{end}}
        {{end}}
        {{if .Editable}}
          {{if .PreviewHTML}}
          <label>Rendered Telegram Preview</label>
          <div class="tg-preview">{{.PreviewHTML}}</div>
          {{end}}
          <label>{{if .IsReconcile}}Recommended Synthesis (editable before committing){{else}}Draft Source (editable before sending){{end}}</label>
          <textarea name="body">{{.Body}}</textarea>
          {{if .ShowOptions}}
          <label>One-Tap Telegram Reply Buttons (one option per line; "7일 알림 끄기" added automatically)</label>
          {{if .Options}}
          <div style="display:flex;flex-wrap:wrap;gap:6px;margin-bottom:8px">
            {{range .Options}}<span class="pill kind">{{.}}</span>{{end}}
            <span class="pill" style="background:#f1f5f9;color:#475569">7일 알림 끄기</span>
          </div>
          {{end}}
          <textarea name="options" style="min-height:76px;font-size:14px" placeholder="Option 1&#10;Option 2&#10;Option 3">{{.OptionsText}}</textarea>
          {{end}}
        {{else}}
          <label>Proposed Action</label>
          <div class="readonly-body">{{.Body}}</div>
        {{end}}
        <label>Feedback or Rejection Reason (saved to agent memory)</label>
        <input type="text" name="reason" placeholder="Optional for approve; recommended when rejecting (e.g. soften Korean tone, wait until after meeting)">
        <div class="actions">
          {{if .IsReconcile}}
          <button type="submit" name="action" value="adopt_a" class="btn-ghost">Adopt A</button>
          <button type="submit" name="action" value="adopt_b" class="btn-ghost">Adopt B</button>
          <button type="submit" name="action" value="adopt_synthesis" class="btn-approve">Adopt Synthesis</button>
          <button type="submit" name="action" value="ask_both" class="btn-ghost">Ask Both</button>
          <button type="submit" name="action" value="reject" class="btn-reject">Dismiss</button>
          {{else}}
          <button type="submit" name="action" value="approve" class="btn-approve">Approve &amp; Execute</button>
          {{if .Editable}}<button type="submit" name="action" value="redraft" class="btn-ghost">Regenerate with AI</button>{{end}}
          <button type="submit" name="action" value="reject" class="btn-reject">Reject with Reason</button>
          {{end}}
        </div>
      </form>
    </div>
    {{end}}
  {{else}}
    <div class="empty">No pending approvals. All agent drafts are cleared.</div>
  {{end}}

  {{if .Goals}}
  <h2>Team Goals &amp; Promoted Sub-Agent Tasks</h2>
  <table>
    <thead><tr><th>ID</th><th>Status</th><th>Goal / Task</th><th>Latest Progress</th></tr></thead>
    <tbody>
      {{range .Goals}}
      <tr>
        <td><code>{{.ID}}</code></td>
        <td><span class="pill kind">{{.Status}}</span></td>
        <td><strong>{{.Title}}</strong>{{if .Description}}<div style="color:var(--muted);font-size:12px;margin-top:2px">{{.Description}}</div>{{end}}</td>
        <td>{{if .Notes}}{{.Notes}}{{else}}—{{end}}</td>
      </tr>
      {{end}}
    </tbody>
  </table>
  {{end}}

  {{if .Meetings}}
  <h2>Recently Captured Meetings</h2>
  {{range .Meetings}}
  <div class="card">
    <div class="meta">
      <strong>{{.Title}}</strong>
      · {{.CapturedAt}}
      {{if .Participants}}· {{.Participants}}{{end}}
      {{if .AudioKB}}· MP3 archived ({{.AudioKB}} KB){{end}}
      · Chat messages: {{.ChatCount}}
    </div>
    {{if .Excerpt}}<div class="readonly-body">{{.Excerpt}}</div>{{end}}
  </div>
  {{end}}
  {{end}}

  {{if .Notes}}
  <h2>Private Working Memory Notes</h2>
  <table>
    <thead><tr><th>Status</th><th>Ref</th><th>Note</th><th>Updated</th></tr></thead>
    <tbody>
      {{range .Notes}}
      <tr>
        <td><code>{{.Sensitivity}}</code></td>
        <td><code>{{.ChapterHint}}</code></td>
        <td>{{.Content}}</td>
        <td style="white-space:nowrap">{{.UpdatedAt}}</td>
      </tr>
      {{end}}
    </tbody>
  </table>
  {{end}}

  {{if .Recent}}
  <h2>Recent Decisions</h2>
  <table>
    <thead><tr><th>ID</th><th>Kind</th><th>Target</th><th>Status</th><th>Reason / Feedback</th><th>Decided</th></tr></thead>
    <tbody>
      {{range .Recent}}
      <tr>
        <td><code>{{.ID}}</code></td>
        <td>{{.KindLabel}}</td>
        <td>{{.Recipient}}</td>
        <td><span class="pill {{.Status}}">{{.Status}}</span></td>
        <td>{{if .DecisionReason}}{{.DecisionReason}}{{else}}—{{end}}</td>
        <td style="white-space:nowrap">{{.DecidedLabel}}</td>
      </tr>
      {{end}}
    </tbody>
  </table>
  {{end}}
</div>
</body>
</html>`
