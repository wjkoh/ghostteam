package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"strings"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

// GitHubIssueIntakeMeta holds structured metadata for a teammate product/bug request
// queued for pilot_admin approval before filing into an allowlisted repository.
type GitHubIssueIntakeMeta struct {
	Repo          string `json:"repo"`
	Title         string `json:"title"`
	Description   string `json:"description"`
	Kind          string `json:"kind"` // "feature" | "bug" | "ux"
	RequesterID   int64  `json:"requester_id"`
	RequesterName string `json:"requester_name"`
	AutoBuild     bool   `json:"auto_build,omitempty"`
	IssueNumber   int    `json:"issue_number,omitempty"`
	IssueURL      string `json:"issue_url,omitempty"`
}

func botDeepLink(botHandle, payload string) string {
	handle := strings.TrimPrefix(strings.TrimSpace(botHandle), "@")
	if handle == "" {
		return ""
	}
	cleanPayload := sanitizeDeepLinkPayload(payload)
	if cleanPayload == "" {
		return "https://t.me/" + handle
	}
	return fmt.Sprintf("https://t.me/%s?start=%s", handle, cleanPayload)
}

func sanitizeDeepLinkPayload(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else if r == '/' || r == ' ' || r == '.' {
			b.WriteRune('_')
		}
		if b.Len() >= 64 {
			break
		}
	}
	return strings.Trim(b.String(), "_-")
}

func (o *Orchestrator) isAllowedProductIntakeRepo(repo string) bool {
	if o == nil || o.wl == nil {
		return false
	}
	want := normalizeRepoSlug(repo)
	if want == "" {
		return false
	}
	for _, allowed := range o.wl.ProductIntakeRepos {
		if strings.EqualFold(normalizeRepoSlug(allowed), want) {
			return true
		}
	}
	return false
}

func (o *Orchestrator) findReleaseWatchForSlug(slug string) (config.ReleaseWatchConfig, bool) {
	if o == nil || o.wl == nil {
		return config.ReleaseWatchConfig{}, false
	}
	needle := strings.ToLower(strings.TrimSpace(slug))
	needleNorm := strings.NewReplacer("_", "-", " ", "-").Replace(needle)
	for _, w := range o.wl.ReleaseWatches {
		repo := strings.ToLower(normalizeRepoSlug(w.Repo))
		parts := strings.SplitN(repo, "/", 2)
		short := repo
		if len(parts) == 2 {
			short = parts[1]
		}
		nameNorm := strings.NewReplacer("_", "-", " ", "-").Replace(strings.ToLower(strings.TrimSpace(w.Name)))
		if needleNorm == short || needleNorm == nameNorm || strings.Contains(repo, needleNorm) {
			return w, true
		}
	}
	return config.ReleaseWatchConfig{}, false
}

func telegramGreetingName(tgUser *telegram.User, user config.User) string {
	if tgUser != nil {
		fullName := strings.TrimSpace(strings.TrimSpace(tgUser.FirstName) + " " + strings.TrimSpace(tgUser.LastName))
		if fullName != "" {
			return fullName
		}
		if uname := strings.TrimPrefix(strings.TrimSpace(tgUser.Username), "@"); uname != "" {
			return "@" + uname
		}
	}
	if name := strings.TrimSpace(user.DisplayName); name != "" {
		return name
	}
	if handle := strings.TrimPrefix(strings.TrimSpace(user.Handle), "@"); handle != "" {
		return "@" + handle
	}
	return "there"
}

func (o *Orchestrator) handleStartDeepLink(ctx context.Context, user config.User, tgUser *telegram.User, payload string) error {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		welcome := fmt.Sprintf("Ready. Use /board for gaps, /snooze to pause 7d, or email %s.", o.wl.EmailAddress)
		_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID: user.TelegramID,
			Kind:   policy.KindDirectReply,
			Text:   truncateRunes(welcome, o.wl.MaxTelegramChars),
		}, nil)
		return err
	}

	targetSlug := payload
	for _, prefix := range []string{"feedback_", "release_", "feature_"} {
		if strings.HasPrefix(strings.ToLower(payload), prefix) {
			targetSlug = strings.TrimSpace(payload[len(prefix):])
			break
		}
	}

	productName := targetSlug
	var linkLines strings.Builder
	if rw, ok := o.findReleaseWatchForSlug(targetSlug); ok {
		if strings.TrimSpace(rw.Name) != "" {
			productName = strings.TrimSpace(rw.Name)
		}
		if liveURL := liveURLFromHealthURL(rw.ProdHealthURL); liveURL != "" {
			fmt.Fprintf(&linkLines, "\n• Live: %s", liveURL)
		}
		if strings.TrimSpace(rw.PreviewURL) != "" {
			fmt.Fprintf(&linkLines, "\n• Latest Preview: %s", strings.TrimSpace(rw.PreviewURL))
		}
	}
	if productName == "" {
		productName = "our product"
	}

	greetingName := telegramGreetingName(tgUser, user)
	intro := fmt.Sprintf(
		"Hi %s! I am ready to help with %s.%s\n\nAsk any question about recent updates, or tell me any bug, UX polish, or feature request in English or Korean and I will queue it cleanly for review.",
		greetingName, productName, linkLines.String(),
	)
	_, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
		ChatID: user.TelegramID,
		Kind:   policy.KindDirectReply,
		Text:   truncateRunes(intro, o.directReplyLimit()),
	}, nil)
	return err
}

func (o *Orchestrator) execProposeProductIssueTool(ctx context.Context, caller config.User, args map[string]any) (map[string]any, error) {
	if caller.TelegramID <= 0 || caller.Tier == config.TierNeverDM || caller.Tier == config.TierSponsorOnly {
		return map[string]any{"error": "product request submission is restricted to verified team members"}, nil
	}
	if o.wl == nil || len(o.wl.ProductIntakeRepos) == 0 {
		return map[string]any{"error": "product_intake_repos is not configured"}, nil
	}
	strArg := func(k string) string {
		if args == nil {
			return ""
		}
		if s, ok := args[k].(string); ok {
			return strings.TrimSpace(s)
		}
		return ""
	}
	repo := normalizeRepoSlug(strArg("repo"))
	if repo == "" && len(o.wl.ProductIntakeRepos) == 1 {
		repo = normalizeRepoSlug(o.wl.ProductIntakeRepos[0])
	}
	if !o.isAllowedProductIntakeRepo(repo) {
		return map[string]any{"error": fmt.Sprintf("repository %q is not allowlisted for teammate product intake", repo)}, nil
	}
	title := truncateRunes(strArg("title"), 120)
	desc := truncateRunes(strArg("description"), 2500)
	if title == "" || desc == "" {
		return map[string]any{"error": "title and description are required"}, nil
	}
	kind := strings.ToLower(strArg("kind"))
	switch kind {
	case "feature", "bug", "ux":
	default:
		kind = "feature"
	}
	autoBuild := false
	if caller.Tier == config.TierPilotAdmin {
		if b, ok := args["auto_build"].(bool); ok {
			autoBuild = b
		}
	}

	reqName := strings.TrimSpace(caller.DisplayName)
	if reqName == "" {
		reqName = fmt.Sprintf("user-%d", caller.TelegramID)
	}
	h := sha256.Sum256([]byte(strings.ToLower(repo + "|" + title)))
	ticketRef := "intake:" + strings.ToLower(repo) + ":" + hex.EncodeToString(h[:4])
	if hasPending, err := o.store.HasPendingApprovalForTicket(ctx, "github_issue_intake", ticketRef); err == nil && hasPending {
		return map[string]any{
			"status":     "already_pending",
			"ticket_ref": ticketRef,
			"message":    "An identical product request is already waiting for admin review.",
		}, nil
	}

	meta := GitHubIssueIntakeMeta{
		Repo:          repo,
		Title:         title,
		Description:   desc,
		Kind:          kind,
		RequesterID:   caller.TelegramID,
		RequesterName: reqName,
		AutoBuild:     autoBuild,
	}
	metaBytes, _ := json.Marshal(meta)
	cardBody := fmt.Sprintf("Product Request (%s) for %s\nRequested by: %s\nTitle: %s\n\n%s",
		kind, repo, reqName, title, desc)
	aprID, err := o.store.CreateApproval(ctx, store.Approval{
		Kind:         "github_issue_intake",
		TargetUserID: caller.TelegramID,
		TicketID:     ticketRef,
		Body:         cardBody,
		MetadataJSON: string(metaBytes),
	})
	if err != nil {
		return map[string]any{"error": err.Error()}, nil
	}
	o.notifyAdminsApproval(ctx, aprID, fmt.Sprintf("Product Request (%s) from %s", kind, reqName), fmt.Sprintf("%s: %s", repo, title))
	productLabel := o.productDisplayNameForRepo(repo)
	res := map[string]any{
		"status":      "queued_for_admin_review",
		"request_id":  aprID,
		"product":     productLabel,
		"title":       title,
		"kind":        kind,
		"auto_build":  autoBuild,
		"next_action": "Waiting for admin review before filing into the engineering backlog.",
	}
	if caller.Tier == config.TierPilotAdmin {
		res["repo"] = repo
	}
	return res, nil
}

func liveURLFromHealthURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func (o *Orchestrator) productDisplayNameForRepo(repo string) string {
	norm := strings.ToLower(normalizeRepoSlug(repo))
	if o.wl != nil {
		for _, rw := range o.wl.ReleaseWatches {
			if strings.ToLower(normalizeRepoSlug(rw.Repo)) == norm && strings.TrimSpace(rw.Name) != "" {
				return strings.TrimSpace(rw.Name)
			}
		}
	}
	if idx := strings.LastIndex(repo, "/"); idx >= 0 && idx+1 < len(repo) {
		return repo[idx+1:]
	}
	return repo
}

func (o *Orchestrator) execCheckMyRequestsTool(ctx context.Context, caller config.User) (map[string]any, error) {
	if caller.TelegramID <= 0 {
		return map[string]any{"error": "caller identity required"}, nil
	}
	aprs, err := o.store.ListApprovals(ctx, "", 50)
	if err != nil {
		return map[string]any{"error": err.Error()}, nil
	}
	isAdmin := caller.Tier == config.TierPilotAdmin
	rows := make([]map[string]any, 0)
	for _, a := range aprs {
		if a.Kind != "github_issue_intake" {
			continue
		}
		if !isAdmin && a.TargetUserID != caller.TelegramID {
			continue
		}
		var meta GitHubIssueIntakeMeta
		_ = json.Unmarshal([]byte(a.MetadataJSON), &meta)
		state := "pending_admin_review"
		if a.Status == "approved" {
			if meta.IssueNumber > 0 {
				state = "filed_in_engineering_backlog"
			} else {
				state = "approved"
			}
		} else if a.Status == "rejected" {
			state = "declined"
		}
		row := map[string]any{
			"request_id": a.ID,
			"title":      meta.Title,
			"kind":       meta.Kind,
			"status":     state,
			"created_at": a.CreatedAt.UTC().Format("2006-01-02 15:04 UTC"),
		}
		if a.DecisionReason != "" {
			row["admin_note"] = a.DecisionReason
		}
		if isAdmin {
			row["repo"] = meta.Repo
			row["requester"] = meta.RequesterName
			if meta.IssueNumber > 0 {
				row["issue_number"] = meta.IssueNumber
				row["issue_url"] = meta.IssueURL
			}
		}
		rows = append(rows, row)
		if len(rows) >= 15 {
			break
		}
	}
	return map[string]any{"requests": rows, "count": len(rows)}, nil
}

func (o *Orchestrator) executeGitHubIssueIntakeApproval(ctx context.Context, apr store.Approval) error {
	var meta GitHubIssueIntakeMeta
	if err := json.Unmarshal([]byte(apr.MetadataJSON), &meta); err != nil {
		return fmt.Errorf("decode github_issue_intake metadata: %w", err)
	}
	if !o.isAllowedProductIntakeRepo(meta.Repo) {
		return fmt.Errorf("repository %q is not in product_intake_repos allowlist", meta.Repo)
	}
	gh := o.issueGitHub()
	if gh == nil {
		return errors.New("github issue client not configured")
	}
	parts := strings.SplitN(normalizeRepoSlug(meta.Repo), "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("invalid repo slug %q", meta.Repo)
	}

	labels := []string{"enhancement"}
	if meta.Kind == "bug" {
		labels = []string{"bug"}
	}
	if meta.AutoBuild {
		trigger := strings.TrimSpace(o.wl.GitHubIssueTriggerLabel)
		if trigger == "" {
			trigger = "ghostteam"
		}
		labels = append(labels, trigger)
	}

	issueBody := strings.TrimSpace(apr.Body)
	if meta.Description != "" && strings.Contains(issueBody, "Product Request (") {
		issueBody = fmt.Sprintf(
			"Submitted via GhostTeam Telegram intake by **%s** (`%s`).\n\n### Request Details\n%s\n",
			meta.RequesterName, meta.Kind, meta.Description,
		)
	}
	created, err := gh.CreateIssue(ctx, parts[0], parts[1], strings.TrimSpace(meta.Title), issueBody, labels)
	if err != nil {
		return fmt.Errorf("create github issue on %s: %w", meta.Repo, err)
	}
	meta.IssueNumber = created.Number
	meta.IssueURL = created.URL
	if updatedMeta, mErr := json.Marshal(meta); mErr == nil {
		_ = o.store.UpdateApprovalMetadata(ctx, apr.ID, string(updatedMeta))
	}

	o.notifyAdminsHTML(ctx, fmt.Sprintf(
		"<b>Product Request Filed: %s #%d</b>\n• Title: %s\n• Requester: %s\n• <a href=\"%s\">Open GitHub issue</a>",
		html.EscapeString(meta.Repo),
		created.Number,
		html.EscapeString(meta.Title),
		html.EscapeString(meta.RequesterName),
		html.EscapeString(created.URL),
	))

	// Notify requester in 1:1 DM without leaking private repository URLs (policy-gated).
	if meta.RequesterID > 0 && o.tg != nil {
		if reqUser, ok := o.lookupUser(ctx, meta.RequesterID); ok && reqUser.Tier != config.TierNeverDM && reqUser.Tier != config.TierPilotAdmin {
			msg := fmt.Sprintf("Update on your request \"%s\": approved and queued for engineering. Reply here anytime to check progress.", meta.Title)
			_, _ = o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID:          reqUser.TelegramID,
				Kind:            policy.KindDirectReply,
				Text:            truncateRunes(msg, o.directReplyLimit()),
				AdminPreApprove: true,
			}, nil)
		}
	}
	return nil
}

func (o *Orchestrator) execDraftReleaseAnnouncementTool(ctx context.Context, caller config.User, args map[string]any) (map[string]any, error) {
	if caller.Tier != config.TierPilotAdmin {
		return map[string]any{"error": "draft_release_announcement is restricted to pilot_admin"}, nil
	}
	strArg := func(k string) string {
		if args == nil {
			return ""
		}
		if s, ok := args[k].(string); ok {
			return strings.TrimSpace(s)
		}
		return ""
	}
	title := strArg("title")
	summary := strArg("summary")
	if title == "" || summary == "" {
		return map[string]any{"error": "title and summary are required"}, nil
	}
	productSlug := strArg("product_slug")
	if productSlug == "" {
		productSlug = o.defaultProductSlug()
	}
	previewURL := strArg("preview_url")
	var targetChatID int64
	switch rawID := args["target_chat_id"].(type) {
	case float64:
		targetChatID = int64(rawID)
	case int:
		targetChatID = int64(rawID)
	case int64:
		targetChatID = rawID
	case json.Number:
		if v, err := rawID.Int64(); err == nil {
			targetChatID = v
		}
	}
	if rw, ok := o.findReleaseWatchForSlug(productSlug); ok {
		if previewURL == "" {
			previewURL = strings.TrimSpace(rw.PreviewURL)
		}
		if targetChatID == 0 {
			targetChatID = rw.ReleaseAnnounceChatID
		}
	}
	if previewURL != "" && !strings.HasPrefix(strings.ToLower(previewURL), "https://") && !strings.HasPrefix(strings.ToLower(previewURL), "http://") {
		return map[string]any{"error": "preview_url must use http:// or https://"}, nil
	}
	if targetChatID >= 0 {
		return map[string]any{"error": "target_chat_id must be a negative approval-gated group chat_id"}, nil
	}
	grp, ok := o.wl.LookupApprovalGroup(targetChatID)
	if !ok {
		return map[string]any{"error": policy.ErrSilentGroupWriteBlocked.Error()}, nil
	}

	deepLink := botDeepLink(o.wl.BotHandle, "feedback_"+productSlug)
	var b strings.Builder
	fmt.Fprintf(&b, "<b>%s</b>\n%s", html.EscapeString(title), html.EscapeString(summary))
	if previewURL != "" {
		fmt.Fprintf(&b, "\n\n• <b>Preview:</b> <a href=\"%s\">%s</a>", html.EscapeString(previewURL), html.EscapeString(previewURL))
	}
	if deepLink != "" {
		fmt.Fprintf(&b, "\n• <b>Questions or feedback:</b> <a href=\"%s\">Chat with the AI Agent Team</a> (tap Start if prompted, then ask anything or share feedback)",
			html.EscapeString(deepLink))
	}

	metaBytes, _ := json.Marshal(GroupPostMeta{
		GroupName:  grp.Name,
		SourceKind: "release_announcement",
		ShareTitle: title,
		ShareLink:  previewURL,
		Rationale:  "User-facing release update routed with Telegram bot deep link instead of private GitHub issue URLs",
	})
	aprID, err := o.store.CreateApproval(ctx, store.Approval{
		Kind:         "group_post",
		TargetUserID: grp.ChatID,
		TicketID:     "release:" + sanitizeDeepLinkPayload(productSlug),
		Body:         b.String(),
		MetadataJSON: string(metaBytes),
	})
	if err != nil {
		return map[string]any{"error": err.Error()}, nil
	}
	o.notifyAdminsApproval(ctx, aprID, fmt.Sprintf("Release Announcement -> %s", grp.Name), truncateRunes(title+": "+summary, 180))
	return map[string]any{
		"status":      "queued_for_admin_approval",
		"approval_id": aprID,
		"group_name":  grp.Name,
		"chat_id":     grp.ChatID,
		"deep_link":   deepLink,
	}, nil
}

func (o *Orchestrator) defaultProductSlug() string {
	if o.wl != nil {
		for _, slug := range o.wl.ProductIntakeRepos {
			if _, repoName, ok := splitRepoSlug(slug); ok && repoName != "" {
				return repoName
			}
		}
		for _, rw := range o.wl.ReleaseWatches {
			if _, repoName, ok := splitRepoSlug(rw.Repo); ok && repoName != "" {
				return repoName
			}
		}
	}
	return "app"
}
