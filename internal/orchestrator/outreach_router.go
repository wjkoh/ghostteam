package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/policy"
	"github.com/wjkoh/ghostteam/internal/store"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

func (o *Orchestrator) NotifyInterestedTeammates(ctx context.Context, sourceKind, sourceRef, title, summary, linkURL string) int {
	return o.NotifyInterestedTeammatesExcluding(ctx, sourceKind, sourceRef, title, summary, linkURL, nil)
}

// NotifyInterestedTeammatesExcluding matches interested teammates while skipping anyone who already
// attended the meeting (preventing redundant 1:1 meeting summary DMs to live attendees).
func (o *Orchestrator) NotifyInterestedTeammatesExcluding(ctx context.Context, sourceKind, sourceRef, title, summary, linkURL string, excludeParticipants []string) int {
	if strings.TrimSpace(summary) == "" || o.wl.GroupOnlyOutreach {
		return 0
	}
	if paused, err := o.store.IsPaused(ctx); err != nil || paused {
		return 0
	}
	now := time.Now().UTC()
	queued := 0

	for _, user := range o.wl.Users {
		// Fail-closed: never DM observer-only users, pilot_admin (already gets direct recaps), or users with no interests.
		if user.Tier == config.TierNeverDM || user.Tier == config.TierPilotAdmin || len(user.Interests) == 0 {
			continue
		}
		if until, snoozed, _ := o.store.SnoozeUntil(ctx, user.TelegramID); snoozed && now.Before(until) {
			continue
		}
		// Never notify the author about their own Master Book commit.
		if sourceKind == "master_book_change" && matchesAuthorEmail(summary, user.Emails) {
			continue
		}
		// Never send a redundant 1:1 meeting summary DM to someone who attended the meeting live.
		if len(excludeParticipants) > 0 && matchesMeetingParticipant(user, excludeParticipants) {
			continue
		}

		score := o.scoreRelevance(ctx, user, title+"\n"+summary)
		if score < o.outreachThreshold() {
			continue
		}

		refKey := fmt.Sprintf("%s:u%d", sourceRef, user.TelegramID)
		if hasPending, _ := o.store.HasPendingApprovalForTicket(ctx, "proactive_dm", refKey); hasPending {
			continue
		}

		draft := o.draftInterestHeadsUp(ctx, user, sourceKind, title, summary, linkURL, "")
		if o.canAutoSendProactiveDM(user) && o.tg != nil {
			markup := buildOutreachMarkup("auto_"+refKey, draft.Options)
			if dec, sErr := o.tg.SendMessage(ctx, policy.TelegramRequest{
				ChatID:          user.TelegramID,
				Kind:            policy.KindProactiveQuestion,
				Text:            draft.Message,
				AdminPreApprove: true,
			}, markup); sErr == nil && dec.Allow {
				_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
					TicketID:  refKey,
					ActorID:   user.TelegramID,
					EventType: "auto_sent_interest_share",
					AfterText: fmt.Sprintf("score=%.2f %s", score, truncateRunes(draft.Message, 240)),
					Decision:  "auto_sent",
				})
				o.notifyAdminsInfo(ctx, fmt.Sprintf("[Auto-Sent Interest Share p=%.2f -> %s] %s", score, user.DisplayName, truncateRunes(draft.Message, 160)))
				queued++
				continue
			}
		}
		metaBytes, _ := json.Marshal(ProactiveDMMeta{
			Options:        draft.Options,
			Rationale:      draft.Rationale,
			RelevanceScore: score,
			SourceKind:     sourceKind,
			ShareTitle:     title,
			ShareLink:      linkURL,
		})
		if aprID, err := o.store.CreateApproval(ctx, store.Approval{
			Kind:         "proactive_dm",
			TargetUserID: user.TelegramID,
			TicketID:     refKey,
			Body:         draft.Message,
			MetadataJSON: string(metaBytes),
		}); err == nil {
			preview := draft.Message
			if strings.TrimSpace(draft.Rationale) != "" {
				preview = fmt.Sprintf("Why %s: %s\n\n%s", user.DisplayName, draft.Rationale, draft.Message)
			}
			o.notifyAdminsApproval(ctx, aprID, fmt.Sprintf("Interest Share (p=%.2f) -> %s", score, user.DisplayName), preview)
			queued++
		}
	}
	return queued
}

func (o *Orchestrator) scoreRelevance(ctx context.Context, user config.User, eventSummary string) float64 {
	if scorer, ok := o.gate.(RelevanceScorer); ok {
		if p, err := scorer.ScoreInterestRelevance(ctx, user.DisplayName, formatUserRoleProfile(user), user.Interests, eventSummary); err == nil {
			return p
		}
	}
	return scoreInterestHeuristic(user.Interests, eventSummary)
}

func formatUserRoleProfile(user config.User) string {
	var parts []string
	if r := strings.TrimSpace(user.Role); r != "" {
		parts = append(parts, "Role: "+r)
	}
	if bg := strings.TrimSpace(user.Background); bg != "" {
		parts = append(parts, "Background: "+bg)
	}
	return strings.Join(parts, " | ")
}

func scoreInterestHeuristic(interests []string, text string) float64 {
	lower := strings.ToLower(text)
	for _, raw := range interests {
		phrase := strings.ToLower(strings.TrimSpace(raw))
		if phrase == "" {
			continue
		}
		if strings.Contains(lower, phrase) {
			return 0.92
		}
		words := strings.Fields(phrase)
		matched := 0
		for _, w := range words {
			if len(w) >= 4 && strings.Contains(lower, w) {
				matched++
			}
		}
		if len(words) > 0 && matched == len(words) {
			return 0.88
		}
	}
	return 0.0
}

func matchesAuthorEmail(summary string, emails []string) bool {
	lower := strings.ToLower(summary)
	for _, em := range emails {
		if e := strings.ToLower(strings.TrimSpace(em)); e != "" && strings.Contains(lower, e) {
			return true
		}
	}
	return false
}

func (o *Orchestrator) draftInterestHeadsUp(ctx context.Context, user config.User, sourceKind, title, summary, linkURL, extraGuidance string) OutreachDraftResult {
	isKorean := containsHangul(user.Honorific) || containsHangul(user.DisplayName)
	defaultOpts := []string{"Got it", "Share feedback", "Less on this topic"}
	if isKorean {
		defaultOpts = []string{"확인했습니다", "의견 남기기", "이 주제 덜 받기"}
	}
	prefix := strings.TrimSpace(user.Honorific)
	if prefix == "" {
		prefix = strings.TrimSpace(user.DisplayName)
	}
	matchedTopic := matchedInterestPhrase(user.Interests, title+"\n"+summary)
	var fallbackMsg, fallbackRationale string
	if isKorean {
		fallbackRationale = fmt.Sprintf("%s님의 핵심 관심 분야인 '%s'와 직접 맞닿은 %s 업데이트입니다.", prefix, matchedTopic, sourceKind)
		fallbackMsg = fmt.Sprintf("안녕하세요, %s. 평소에 챙기고 계신 %s 영역과 직접 연결된 업데이트(%s)가 올라와 공유드립니다. %s",
			prefix, matchedTopic, truncateRunes(title, 60), linkURL)
	} else {
		fallbackRationale = fmt.Sprintf("Directly relevant to %s's focus on %s (%s).", prefix, matchedTopic, sourceKind)
		fallbackMsg = fmt.Sprintf("Hi %s, sharing this because it connects directly to your focus on %s: %s. %s",
			prefix, matchedTopic, truncateRunes(title, 60), linkURL)
	}
	if o.synth == nil {
		return OutreachDraftResult{
			Message:   truncateRunes(fallbackMsg, o.wl.MaxTelegramChars),
			Rationale: fallbackRationale,
			Options:   defaultOpts,
		}
	}
	if _, isTpl := o.synth.(TemplateSynthesizer); isTpl {
		return OutreachDraftResult{
			Message:   truncateRunes(fallbackMsg, o.wl.MaxTelegramChars),
			Rationale: fallbackRationale,
			Options:   defaultOpts,
		}
	}
	roleNote := formatUserRoleProfile(user)
	if roleNote != "" {
		roleNote += " | "
	}
	roleNote += fmt.Sprintf("focus areas: %s", strings.Join(user.Interests, ", "))
	draft, err := o.synth.DraftOutreach(ctx, OutreachDraftRequest{
		RecipientName:      user.DisplayName,
		Honorific:          user.Honorific,
		SeniorityNote:      roleNote,
		TicketTitle:        title,
		TicketQuestion:     fmt.Sprintf("Proactively share this %s update with a personalized rationale connecting concrete facts in the update to their exact focus areas.", sourceKind),
		GhostbookContext:   truncateRunes(summary, 2200),
		ExtraGuidance:      extraGuidance,
		Purpose:            "interest_share",
		RecipientInterests: user.Interests,
		ShareLink:          linkURL,
	}, o.wl.MaxTelegramChars)
	if err != nil || strings.TrimSpace(draft.Message) == "" {
		return OutreachDraftResult{
			Message:   truncateRunes(fallbackMsg, o.wl.MaxTelegramChars),
			Rationale: fallbackRationale,
			Options:   defaultOpts,
		}
	}
	opts := sanitizeOptions(draft.Options)
	if len(opts) == 0 {
		opts = defaultOpts
	}
	rationale := strings.TrimSpace(draft.Rationale)
	if rationale == "" {
		rationale = fallbackRationale
	}
	return OutreachDraftResult{
		Message:   truncateRunes(strings.TrimSpace(draft.Message), o.wl.MaxTelegramChars),
		Rationale: truncateRunes(rationale, 240),
		Options:   opts,
	}
}

func matchedInterestPhrase(interests []string, text string) string {
	lower := strings.ToLower(text)
	for _, raw := range interests {
		phrase := strings.TrimSpace(raw)
		if phrase != "" && strings.Contains(lower, strings.ToLower(phrase)) {
			return phrase
		}
	}
	for _, raw := range interests {
		phrase := strings.TrimSpace(raw)
		if phrase != "" {
			return phrase
		}
	}
	return "project updates"
}

func containsHangul(s string) bool {
	for _, r := range s {
		if r >= 0xAC00 && r <= 0xD7A3 {
			return true
		}
	}
	return false
}

func (o *Orchestrator) QueueGroupRecapApproval(ctx context.Context, sourceKind, sourceRef, title string, participants []string, summary, linkURL string) string {
	groups := o.wl.ApprovalGroups()
	if len(groups) == 0 || strings.TrimSpace(summary) == "" {
		return ""
	}
	if paused, err := o.store.IsPaused(ctx); err != nil || paused {
		return ""
	}
	if sourceRef != "" {
		if sentAt, ok, _ := o.store.GetRuntimeValue(ctx, "group_recap_sent:"+sourceRef); ok && strings.TrimSpace(sentAt) != "" {
			return ""
		}
	}
	if hasPending, _ := o.store.HasPendingApprovalForTicket(ctx, "group_post", sourceRef); hasPending {
		return ""
	}

	routed := o.draftGroupRecap(ctx, sourceKind, title, participants, summary, linkURL, "")
	if routed.ChatID == 0 || strings.TrimSpace(routed.Message) == "" {
		return ""
	}
	grp, ok := o.wl.LookupApprovalGroup(routed.ChatID)
	if !ok {
		return ""
	}

	body := truncateRunes(strings.TrimSpace(routed.Message), o.groupRecapLimit())

	// Auto-post completed multi-participant team meeting recaps directly to groups explicitly opted-in via
	// auto_post_meeting_recaps, strictly enforced through internal/policy.Engine (never bypassing
	// silent_observer_only or /pause). Keep 1:1 meetings (<= 2 participants) out of automatic group broadcasts
	// so 1:1 debriefs stay email-only unless an admin explicitly approves a group post.
	if sourceKind == "meeting_recap" && grp.AutoPostMeetingRecaps && o.tg != nil && len(participants) > 2 {
		dec, err := o.tg.SendMessage(ctx, policy.TelegramRequest{
			ChatID:           grp.ChatID,
			Kind:             policy.KindGroupRecap,
			Text:             body,
			ParseMode:        "HTML",
			AutoMeetingRecap: true,
		}, nil)
		if err == nil && dec.Allow {
			if sourceRef != "" {
				_ = o.store.SetRuntimeValue(ctx, "group_recap_sent:"+sourceRef, time.Now().UTC().Format(time.RFC3339))
			}
			_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
				TicketID:   sourceRef,
				ActorID:    grp.ChatID,
				EventType:  "group_post_auto_sent",
				BeforeText: title,
				AfterText:  fmt.Sprintf("group=%s rationale=%s", grp.Name, truncateRunes(routed.Rationale, 200)),
				Decision:   "auto_sent",
			})
			o.notifyAdminsInfo(ctx, fmt.Sprintf("[Auto-Posted Meeting Debrief -> %s] %s", grp.Name, truncateRunes(title, 120)))
			return "auto:" + sourceRef
		}
		o.log.Warn("auto meeting group recap send failed; falling back to approval queue", "group", grp.Name, "err", err)
	}

	impScore, impOK := o.checkOutreachImportance(ctx, "group_post", grp.Name+" ("+grp.Audience+")", "", title, summary+"\n"+routed.Message)
	if !impOK {
		_, _ = o.store.RecordTrajectory(ctx, store.Trajectory{
			TicketID:   sourceRef,
			ActorID:    grp.ChatID,
			EventType:  "group_recap_skipped_low_importance",
			BeforeText: title,
			AfterText:  fmt.Sprintf("group=%s p=%.2f threshold=%.2f", grp.Name, impScore, o.outreachThreshold()),
			Decision:   "skipped",
		})
		return ""
	}
	metaBytes, _ := json.Marshal(GroupPostMeta{
		GroupName:       grp.Name,
		Rationale:       routed.Rationale,
		ImportanceScore: impScore,
		SourceKind:      sourceKind,
		ShareTitle:      title,
		ShareLink:       linkURL,
	})
	aprID, err := o.store.CreateApproval(ctx, store.Approval{
		Kind:         "group_post",
		TargetUserID: grp.ChatID,
		TicketID:     sourceRef,
		Body:         body,
		MetadataJSON: string(metaBytes),
	})
	if err != nil {
		return ""
	}
	preview := routed.Message
	if strings.TrimSpace(routed.Rationale) != "" {
		preview = fmt.Sprintf("Target Group: %s (p=%.2f)\nWhy this room: %s\n\n%s", grp.Name, impScore, routed.Rationale, routed.Message)
	}
	o.notifyAdminsApproval(ctx, aprID, fmt.Sprintf("Group Post (p=%.2f) -> %s", impScore, grp.Name), truncateTelegramHTML(preview, 600))
	return aprID
}

func (o *Orchestrator) outreachThreshold() float64 {
	if o.wl != nil && o.wl.OutreachImportanceThreshold > 0 && o.wl.OutreachImportanceThreshold <= 1.0 {
		return o.wl.OutreachImportanceThreshold
	}
	return 0.90
}

func (o *Orchestrator) checkOutreachImportance(ctx context.Context, kind, targetLabel, roleProfile, title, content string) (float64, bool) {
	thresh := o.outreachThreshold()
	scorer, ok := o.gate.(OutreachImportanceScorer)
	if !ok {
		return 1.0, true
	}
	p, err := scorer.ScoreOutreachImportance(ctx, kind, targetLabel, roleProfile, title, content)
	if err != nil {
		// Fail closed on outreach noise: if decision scoring errors, log warning and skip rather than spamming.
		o.log.Warn("outreach importance scoring failed; skipping outreach", "kind", kind, "target", targetLabel, "err", err)
		return 0, false
	}
	return p, p >= thresh
}

const groupRosterRefreshTTL = 6 * time.Hour

// RefreshGroupRosters queries Telegram getChatMember for each approval-gated group once every 6 hours
// and caches live member display names in memory so RouteGroupRecap always sees accurate room rosters.
func (o *Orchestrator) RefreshGroupRosters(ctx context.Context, now time.Time) int {
	if o.tg == nil {
		return 0
	}
	checker, ok := o.tg.(telegram.ChatMemberChecker)
	if !ok {
		return 0
	}
	groups := o.wl.ApprovalGroups()
	if len(groups) == 0 {
		return 0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	o.groupRosterMu.RLock()
	fresh := !o.groupRosterAt.IsZero() && now.Sub(o.groupRosterAt) < groupRosterRefreshTTL && len(o.groupRoster) > 0
	o.groupRosterMu.RUnlock()
	if fresh {
		return 0
	}

	users := make([]config.User, 0, len(o.wl.Users))
	seenUID := make(map[int64]bool, len(o.wl.Users))
	for _, u := range o.wl.Users {
		if u.TelegramID <= 0 || seenUID[u.TelegramID] {
			continue
		}
		seenUID[u.TelegramID] = true
		users = append(users, u)
	}
	if o.store != nil {
		if dynUsers, err := o.store.ListDynamicUsers(ctx); err == nil {
			for _, du := range dynUsers {
				if du.TelegramID <= 0 || seenUID[du.TelegramID] {
					continue
				}
				seenUID[du.TelegramID] = true
				users = append(users, config.User{
					TelegramID:  du.TelegramID,
					DisplayName: du.DisplayName,
					Handle:      du.Handle,
				})
			}
		}
	}

	start := time.Now()
	next := make(map[int64][]string, len(groups))
	updatedRooms := 0
	for _, g := range groups {
		var members []string
		for _, u := range users {
			callCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			isMember, err := checker.IsChatMember(callCtx, g.ChatID, u.TelegramID)
			cancel()
			if err != nil {
				continue
			}
			if isMember {
				label := strings.TrimSpace(u.DisplayName)
				if label == "" {
					label = strings.TrimSpace(u.Handle)
				}
				if label != "" {
					members = append(members, label)
				}
			}
		}
		if len(members) > 0 {
			next[g.ChatID] = members
			updatedRooms++
		}
	}
	o.groupRosterMu.Lock()
	if len(next) > 0 {
		o.groupRoster = next
	}
	o.groupRosterAt = now
	o.groupRosterMu.Unlock()
	o.log.Info("refreshed live telegram group rosters",
		"rooms_refreshed", updatedRooms,
		"groups_total", len(groups),
		"users_checked", len(users),
		"duration_ms", time.Since(start).Milliseconds(),
	)
	return updatedRooms
}

func (o *Orchestrator) cachedGroupRosters() map[int64][]string {
	o.groupRosterMu.RLock()
	defer o.groupRosterMu.RUnlock()
	if len(o.groupRoster) == 0 {
		return nil
	}
	out := make(map[int64][]string, len(o.groupRoster))
	for k, v := range o.groupRoster {
		cp := make([]string, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}

func (o *Orchestrator) groupRecapLimit() int {
	limit := o.directReplyLimit()
	if limit < 3500 {
		return 3500
	}
	return limit
}

func (o *Orchestrator) draftGroupRecap(ctx context.Context, sourceKind, title string, participants []string, summary, linkURL, extraGuidance string) GroupRouteResult {
	groups := o.wl.ApprovalGroups()
	if len(groups) == 0 {
		return GroupRouteResult{}
	}
	if router, ok := o.synth.(GroupRecapRouter); ok {
		res, err := router.RouteGroupRecap(ctx, GroupRouteRequest{
			SourceKind:    sourceKind,
			Title:         title,
			Participants:  participants,
			Summary:       summary,
			LinkURL:       linkURL,
			Groups:        groups,
			GroupMembers:  o.cachedGroupRosters(),
			ExtraGuidance: extraGuidance,
		}, o.groupRecapLimit())
		if err == nil {
			if res.ChatID == 0 {
				return GroupRouteResult{}
			}
			if _, valid := o.wl.LookupApprovalGroup(res.ChatID); valid && strings.TrimSpace(res.Message) != "" {
				return GroupRouteResult{
					ChatID:    res.ChatID,
					Rationale: truncateRunes(strings.TrimSpace(res.Rationale), 240),
					Message:   truncateRunes(strings.TrimSpace(res.Message), o.groupRecapLimit()),
				}
			}
		}
	}

	// Deterministic offline fallback: skip trivial solo test calls; otherwise match room name/audience or pick first group.
	lowerTitle := strings.ToLower(title)
	if strings.Contains(lowerTitle, "test") && len(participants) <= 1 {
		return GroupRouteResult{}
	}
	chosen := groups[0]
	combined := strings.ToLower(title + " " + summary + " " + strings.Join(participants, " "))
	for _, g := range groups {
		for _, tok := range strings.Fields(strings.ToLower(g.Name + " " + g.Audience)) {
			if len(tok) >= 4 && strings.Contains(combined, tok) {
				chosen = g
				break
			}
		}
	}
	msg := fmt.Sprintf("<b>%s</b>\n%s", html.EscapeString(title), html.EscapeString(truncateRunes(strings.TrimSpace(summary), 600)))
	if linkURL != "" {
		msg += fmt.Sprintf("\n\n<a href=\"%s\">Open Master Book</a>", html.EscapeString(linkURL))
	}
	return GroupRouteResult{
		ChatID:    chosen.ChatID,
		Rationale: fmt.Sprintf("Matched %s (%s) based on %s context.", chosen.Name, chosen.Audience, sourceKind),
		Message:   truncateRunes(msg, o.directReplyLimit()),
	}
}

func inDaytimeWindow(now time.Time, timezone string, startHour, endHour int) bool {
	loc := time.UTC
	if strings.TrimSpace(timezone) != "" {
		if loaded, err := time.LoadLocation(timezone); err == nil {
			loc = loaded
		}
	}
	h := now.In(loc).Hour()
	return h >= startHour && h < endHour
}

func matchesMeetingParticipant(user config.User, participants []string) bool {
	var userTokens []string
	addToken := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if len([]rune(s)) >= 2 {
			userTokens = append(userTokens, s)
		}
	}
	addToken(user.DisplayName)
	addToken(strings.TrimPrefix(user.Handle, "@"))
	for _, e := range user.Emails {
		local := strings.ToLower(strings.TrimSpace(e))
		if idx := strings.IndexByte(local, '@'); idx > 0 {
			local = local[:idx]
		}
		addToken(local)
		parts := strings.FieldsFunc(local, func(r rune) bool { return r == '.' || r == '_' || r == '-' })
		if len(parts) >= 2 {
			addToken(parts[0] + " " + parts[len(parts)-1])
		}
	}
	if li := strings.ToLower(strings.TrimSpace(user.LinkedInURL)); li != "" {
		if idx := strings.Index(li, "/in/"); idx >= 0 {
			slug := strings.Trim(li[idx+4:], "/")
			parts := strings.Split(slug, "-")
			if len(parts) >= 2 && len(parts[0]) >= 3 {
				addToken(parts[0] + " " + parts[len(parts)-1])
			}
		}
	}
	for _, rawP := range participants {
		p := strings.ToLower(strings.TrimSpace(rawP))
		if p == "" || strings.Contains(p, "notetaker") {
			continue
		}
		pNoSpace := strings.ReplaceAll(p, " ", "")
		for _, tok := range userTokens {
			tokNoSpace := strings.ReplaceAll(tok, " ", "")
			if p == tok || strings.Contains(p, tok) || (len([]rune(tokNoSpace)) >= 4 && strings.Contains(pNoSpace, tokNoSpace)) {
				return true
			}
			if strings.Contains(tok, ".") {
				dotParts := strings.Split(tok, ".")
				allMatch := len(dotParts) >= 2
				for _, dp := range dotParts {
					if len(dp) < 2 || !strings.Contains(p, dp) {
						allMatch = false
						break
					}
				}
				if allMatch {
					return true
				}
			}
		}
		pFields := strings.Fields(p)
		if len(pFields) >= 2 {
			first, last := pFields[0], pFields[len(pFields)-1]
			for _, e := range user.Emails {
				local := strings.ToLower(strings.TrimSpace(e))
				if idx := strings.IndexByte(local, '@'); idx > 0 {
					local = local[:idx]
				}
				if len(first) >= 3 && len(last) >= 2 && strings.Contains(local, first) && strings.Contains(local, last) {
					return true
				}
			}
			h := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(user.Handle), "@"))
			if len(first) >= 3 && len(last) >= 2 && strings.Contains(h, first) && strings.Contains(h, last) {
				return true
			}
		}
	}
	return false
}
