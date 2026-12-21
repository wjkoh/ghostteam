package orchestrator

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/telegram"
)

func TestTruncateTelegramHTMLPreservesValidTagsAndDropsBrokenTrailingLink(t *testing.T) {
	msg := `<b>Header</b>
• <b>Item 1:</b> Details with A &amp; B.
<a href="https://example.com/chapters/01-first">First Link</a>
<a href="https://example.com/chapters/04-zero-custody-and-rails">Chapter 4: Zero-Custody &amp; Licensing</a>`

	// Truncate right in the middle of the second <a> link.
	limit := utf8.RuneCountInString(msg) - 18
	got := truncateTelegramHTML(msg, limit)

	if utf8.RuneCountInString(got) > limit {
		t.Fatalf("exceeded limit %d: got %d runes (%q)", limit, utf8.RuneCountInString(got), got)
	}
	if strings.Contains(got, "04-zero-custody") {
		t.Fatalf("expected incomplete trailing <a> link to be dropped cleanly, got %q", got)
	}
	if strings.Count(got, "<a ") != strings.Count(got, "</a>") {
		t.Fatalf("unbalanced <a> tags in %q", got)
	}
	if strings.Count(got, "<b>") != strings.Count(got, "</b>") {
		t.Fatalf("unbalanced <b> tags in %q", got)
	}
	if !strings.Contains(got, `<a href="https://example.com/chapters/01-first">First Link</a>`) {
		t.Fatalf("expected first complete link preserved, got %q", got)
	}

	// Truncate inside <b>...</b> and verify closing </b> is appended cleanly.
	boldMsg := "<b>Alpha &amp; Beta Gamma Delta Epsilon Zeta</b>"
	gotBold := truncateTelegramHTML(boldMsg, 24)
	if utf8.RuneCountInString(gotBold) > 24 {
		t.Fatalf("exceeded 24 runes: %q", gotBold)
	}
	if !strings.HasSuffix(gotBold, "</b>") {
		t.Fatalf("expected balanced closing </b>, got %q", gotBold)
	}
	if strings.Contains(gotBold, "&am") && !strings.Contains(gotBold, "&amp;") {
		t.Fatalf("split HTML entity in %q", gotBold)
	}
}

func TestTruncateTelegramHTMLExhaustiveBoundaryValidity(t *testing.T) {
	samples := []string{
		`<b>싱가포르 SFO 온보딩</b> • <code>T1-001</code> <b>검토 &amp; 확인</b> <a href="https://example.com/a">링크 하나</a> <a href="https://example.com/b">링크 둘 &amp; 셋</a>`,
		`<b>Outer <code>nested_id_123</code> &lt;safe&gt; text</b>\n<a href="https://example.com/ch">Chapter Link</a>`,
		`<b>Single bold line with Korean 한글 and emoji 🚀 and &amp; entity</b>`,
	}
	for si, sample := range samples {
		total := utf8.RuneCountInString(sample)
		for limit := 16; limit <= total+5; limit++ {
			out := truncateTelegramHTML(sample, limit)
			if utf8.RuneCountInString(out) > limit {
				t.Fatalf("sample %d limit %d: output exceeded limit (%d runes): %q", si, limit, utf8.RuneCountInString(out), out)
			}
			if err := validateStrictTelegramHTML(out); err != nil {
				t.Fatalf("sample %d limit %d: invalid Telegram HTML (%v): %q", si, limit, err, out)
			}
		}
	}
}

// TestNoPlainTruncateRunesOnHTMLTelegramMessages statically guards every non-test
// Go file in internal/orchestrator so ParseMode: "HTML" can never again be paired
// with tag-unaware truncateRunes.
func TestNoPlainTruncateRunesOnHTMLTelegramMessages(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob *.go: %v", err)
	}
	reBadBlock := regexp.MustCompile(`(?s)policy\.TelegramRequest\{[^}]*Text:\s*truncateRunes\([^}]*ParseMode:\s*"HTML"`)
	reBadBlockRev := regexp.MustCompile(`(?s)policy\.TelegramRequest\{[^}]*ParseMode:\s*"HTML"[^}]*Text:\s*truncateRunes\(`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		src := string(raw)
		if reBadBlock.MatchString(src) || reBadBlockRev.MatchString(src) {
			t.Fatalf("%s uses tag-unaware truncateRunes on a ParseMode:\"HTML\" TelegramRequest; use truncateTelegramHTML instead", f)
		}
	}
}

func TestTelegramGreetingNameFallbackOrderNeverUsesHonorific(t *testing.T) {
	cases := []struct {
		name   string
		tgUser *telegram.User
		user   config.User
		want   string
	}{
		{
			name:   "live first and last name beats honorific",
			tgUser: &telegram.User{FirstName: "Alice", LastName: "Smith", Username: "asmith"},
			user:   config.User{DisplayName: "Alice Roster", Handle: "@aroster", Honorific: "Alice Director"},
			want:   "Alice Smith",
		},
		{
			name:   "live first name only",
			tgUser: &telegram.User{FirstName: "Alice", Username: "asmith"},
			user:   config.User{DisplayName: "Alice Roster", Honorific: "Wrong Title"},
			want:   "Alice",
		},
		{
			name:   "live username fallback with @ prefix",
			tgUser: &telegram.User{Username: "asmith"},
			user:   config.User{DisplayName: "Alice Roster", Honorific: "Wrong Title"},
			want:   "@asmith",
		},
		{
			name:   "roster display name fallback when tgUser nil",
			tgUser: nil,
			user:   config.User{DisplayName: "Alice Roster", Handle: "@aroster", Honorific: "Wrong Title"},
			want:   "Alice Roster",
		},
		{
			name:   "roster handle fallback when display name empty",
			tgUser: nil,
			user:   config.User{Handle: "aroster", Honorific: "Wrong Title"},
			want:   "@aroster",
		},
		{
			name:   "generic fallback when only honorific set",
			tgUser: nil,
			user:   config.User{Honorific: "Wrong Title"},
			want:   "there",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := telegramGreetingName(tc.tgUser, tc.user)
			if got != tc.want {
				t.Fatalf("telegramGreetingName() = %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "Wrong Title") || strings.Contains(got, "Director") {
				t.Fatalf("greeting leaked job-title honorific: %q", got)
			}
		})
	}
}

func TestFormatTeammatePromptLineOmitsDuplicateHonorificAndEmptyRole(t *testing.T) {
	if got := formatTeammatePromptLine(config.User{DisplayName: "Alice", Honorific: "Alice", Role: ""}); got != "Teammate: Alice" {
		t.Fatalf("expected clean name without empty parens, got %q", got)
	}
	if got := formatTeammatePromptLine(config.User{DisplayName: "Alice", Honorific: "", Role: "Product Lead"}); got != "Teammate: Alice (role: Product Lead)" {
		t.Fatalf("unexpected role-only prompt line: %q", got)
	}
	if got := formatTeammatePromptLine(config.User{DisplayName: "Alice", Honorific: "Alice Lead", Role: "Product Lead"}); got != "Teammate: Alice (Alice Lead, role: Product Lead)" {
		t.Fatalf("unexpected full prompt line: %q", got)
	}
}
