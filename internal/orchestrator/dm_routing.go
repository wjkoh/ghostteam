package orchestrator

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

var bareGreetings = map[string]bool{
	"hi":             true,
	"hello":          true,
	"hey":            true,
	"hi there":       true,
	"hello there":    true,
	"hey there":      true,
	"good morning":   true,
	"good afternoon": true,
	"good evening":   true,
	"yo":             true,
	"sup":            true,
	"안녕":             true,
	"안녕하세요":          true,
	"안녕하십니까":         true,
	"반갑습니다":          true,
	"반가워요":           true,
	"반가워":            true,
	"하이":             true,
	"헬로":             true,
}

func isBareGreeting(text string) bool {
	cleaned := strings.ToLower(strings.TrimSpace(text))
	cleaned = strings.TrimRight(cleaned, "!.?~😊👋🙂 ")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if cleaned == "" || len([]rune(cleaned)) > 24 {
		return false
	}
	return bareGreetings[cleaned]
}

func buildQuickGreetingReply(tgUser *telegram.User, user config.User, inbound string) string {
	if containsHangul(inbound) {
		name := strings.TrimSpace(user.DisplayName)
		if name == "" {
			name = telegramGreetingName(tgUser, user)
		}
		if name == "there" || name == "" {
			return "안녕하세요! 프로토타입 업데이트, 마스터 북 내용, 개선이나 버그 요청을 편하게 물어보세요."
		}
		if !strings.HasSuffix(name, "님") {
			name += " 님"
		}
		return fmt.Sprintf("안녕하세요, %s! 프로토타입 업데이트, 마스터 북 내용, 개선이나 버그 요청을 편하게 물어보세요.", name)
	}
	name := telegramGreetingName(tgUser, user)
	return fmt.Sprintf("Hi %s! Ask me about recent updates, Master Book details, or any bug or UX polish request anytime.", name)
}

// extractCompactSearchQuery condenses long natural-language questions into concise search tokens
// so GhostBook BM25 search returns strong chapter matches even on long Korean or English prompts.
func extractCompactSearchQuery(text string) string {
	trimmed := strings.TrimSpace(text)
	if len([]rune(trimmed)) <= 48 {
		return trimmed
	}
	stop := map[string]bool{
		"what": true, "are": true, "the": true, "and": true, "for": true, "with": true, "from": true,
		"can": true, "how": true, "does": true, "this": true, "that": true, "about": true, "current": true,
		"please": true, "tell": true, "show": true, "check": true, "status": true,
	}
	fields := strings.FieldsFunc(trimmed, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(".,?!:;()[]\"'/", r)
	})
	seen := make(map[string]bool)
	var kept []string
	for _, f := range fields {
		low := strings.ToLower(f)
		if len([]rune(low)) < 2 || stop[low] || seen[low] {
			continue
		}
		seen[low] = true
		kept = append(kept, f)
		if len(kept) >= 6 {
			break
		}
	}
	if len(kept) == 0 {
		return truncateRunes(trimmed, 48)
	}
	return strings.Join(kept, " ")
}
