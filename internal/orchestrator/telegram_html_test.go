package orchestrator

import (
	"strings"
	"testing"
	"unicode/utf8"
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
