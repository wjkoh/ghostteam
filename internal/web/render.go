package web

import (
	"fmt"
	"html"
	"html/template"
	"regexp"
	"strings"
)

var (
	tgPreviewTagRe = regexp.MustCompile(`(?is)</?(?:b|strong|i|em|u|s|code|pre|blockquote)>|<a\s+href="(https?://[^"]+|tg://user\?id=[0-9]+)">|</a>`)
	mdHeadingRe    = regexp.MustCompile(`^(#{1,4})\s+(.+)$`)
	mdOrderedRe    = regexp.MustCompile(`^\d+\.\s+(.+)$`)
	mdLinkRe       = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^\s)]+|/chapters/[A-Za-z0-9_./#-]+)\)`)
	mdBareURLRe    = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"'\)\]]+`)
	mdCodeSpanRe   = regexp.MustCompile("`([^`]+)`")
	mdBoldRe       = regexp.MustCompile(`\*\*([^*\n]+?)\*\*`)
	mdItalicRe     = regexp.MustCompile(`\*([^*\n]+?)\*`)
	mdTableSepRe   = regexp.MustCompile(`^\s*\|?(?:\s*:?-{3,}:?\s*\|)+\s*:?-{3,}:?\s*\|?\s*$`)
)

// renderTelegramPreviewHTML safely renders a Telegram HTML draft into a sanitized dashboard preview bubble,
// escaping all untrusted markup while preserving only Telegram's safe formatting tags and http(s)/tg:// links.
func renderTelegramPreviewHTML(raw string) template.HTML {
	normalized := strings.ReplaceAll(strings.TrimSpace(raw), "\r\n", "\n")
	if normalized == "" {
		return ""
	}
	matches := tgPreviewTagRe.FindAllStringSubmatchIndex(normalized, -1)
	var b strings.Builder
	b.Grow(len(normalized) + 96)
	last := 0
	writeText := func(s string) {
		escaped := html.EscapeString(s)
		// Restore already-valid &amp; from Telegram HTML so "&amp;" does not double-escape in preview.
		escaped = strings.ReplaceAll(escaped, "&amp;amp;", "&amp;")
		escaped = strings.ReplaceAll(escaped, "\n", "<br>")
		b.WriteString(escaped)
	}
	var stack []string
	popTag := func(want string) bool {
		for k := len(stack) - 1; k >= 0; k-- {
			if stack[k] == want {
				for j := len(stack) - 1; j >= k; j-- {
					b.WriteString("</" + stack[j] + ">")
				}
				stack = stack[:k]
				return true
			}
		}
		return false
	}
	for _, m := range matches {
		if m[0] > last {
			writeText(normalized[last:m[0]])
		}
		tag := normalized[m[0]:m[1]]
		lowTag := strings.ToLower(tag)
		if m[2] >= 0 && m[3] >= 0 {
			href := normalized[m[2]:m[3]]
			if strings.HasPrefix(strings.ToLower(href), "tg://user?id=") {
				stack = append(stack, "span")
				b.WriteString(`<span class="tg-mention">`)
			} else {
				stack = append(stack, "a")
				b.WriteString(`<a href="` + html.EscapeString(href) + `" target="_blank" rel="noopener">`)
			}
		} else if lowTag == "</a>" {
			if !popTag("span") {
				popTag("a")
			}
		} else if strings.HasPrefix(lowTag, "</") {
			closeName := strings.TrimSuffix(strings.TrimPrefix(lowTag, "</"), ">")
			switch closeName {
			case "strong":
				closeName = "b"
			case "em":
				closeName = "i"
			}
			popTag(closeName)
		} else {
			openName := strings.TrimSuffix(strings.TrimPrefix(lowTag, "<"), ">")
			switch openName {
			case "strong":
				openName = "b"
			case "em":
				openName = "i"
			}
			stack = append(stack, openName)
			b.WriteString("<" + openName + ">")
		}
		last = m[1]
	}
	if last < len(normalized) {
		writeText(normalized[last:])
	}
	for j := len(stack) - 1; j >= 0; j-- {
		b.WriteString("</" + stack[j] + ">")
	}
	out := b.String()
	out = strings.ReplaceAll(out, "<br><blockquote>", "<blockquote>")
	out = strings.ReplaceAll(out, "<blockquote><br>", "<blockquote>")
	out = strings.ReplaceAll(out, "<br></blockquote>", "</blockquote>")
	out = strings.ReplaceAll(out, "<br><pre>", "<pre>")
	out = strings.ReplaceAll(out, "<pre><br>", "<pre>")
	out = strings.ReplaceAll(out, "<br></pre>", "</pre>")
	return template.HTML(out)
}

// renderMarkdownHTML converts common GitHub-Flavored Markdown (headings, bold, italic, inline code, fenced code blocks,
// bullet/numbered lists, blockquotes, GFM tables, Markdown links, and bare URLs) into strictly XSS-safe HTML.
// Relative /chapters/... links are resolved against bookBaseURL when provided.
func renderMarkdownHTML(raw, bookBaseURL string) template.HTML {
	normalized := strings.ReplaceAll(strings.TrimSpace(raw), "\r\n", "\n")
	if normalized == "" {
		return ""
	}
	bookBase := strings.TrimRight(strings.TrimSpace(bookBaseURL), "/")
	lines := strings.Split(normalized, "\n")

	var out strings.Builder
	out.Grow(len(normalized) + 128)

	inCodeBlock := false
	var codeLines []string
	var paraLines []string
	listType := "" // "ul" | "ol"
	inQuote := false
	var quoteLines []string

	flushPara := func() {
		if len(paraLines) == 0 {
			return
		}
		joined := strings.Join(paraLines, "\n")
		out.WriteString("<p>")
		out.WriteString(strings.ReplaceAll(renderMarkdownInline(joined, bookBase), "\n", "<br>"))
		out.WriteString("</p>")
		paraLines = nil
	}
	flushList := func() {
		if listType == "" {
			return
		}
		out.WriteString("</" + listType + ">")
		listType = ""
	}
	flushQuote := func() {
		if !inQuote {
			return
		}
		out.WriteString("<blockquote>")
		out.WriteString(strings.ReplaceAll(renderMarkdownInline(strings.Join(quoteLines, "\n"), bookBase), "\n", "<br>"))
		out.WriteString("</blockquote>")
		inQuote = false
		quoteLines = nil
	}
	flushAll := func() {
		flushPara()
		flushList()
		flushQuote()
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		// Fenced code blocks.
		if strings.HasPrefix(trimmed, "```") {
			if inCodeBlock {
				out.WriteString("<pre><code>")
				out.WriteString(html.EscapeString(strings.Join(codeLines, "\n")))
				out.WriteString("</code></pre>")
				inCodeBlock = false
				codeLines = nil
			} else {
				flushAll()
				inCodeBlock = true
				codeLines = nil
			}
			continue
		}
		if inCodeBlock {
			codeLines = append(codeLines, line)
			continue
		}

		// Blank line separates blocks.
		if trimmed == "" {
			flushAll()
			continue
		}

		// Horizontal rule.
		if trimmed == "---" || trimmed == "***" || trimmed == "___" {
			flushAll()
			out.WriteString("<hr>")
			continue
		}

		// GFM table detection: current line has pipes and next line is a table separator.
		if strings.Contains(trimmed, "|") && i+1 < len(lines) && mdTableSepRe.MatchString(lines[i+1]) {
			flushAll()
			headers := splitTableRow(trimmed)
			out.WriteString(`<div class="md-table-wrap"><table><thead><tr>`)
			for _, h := range headers {
				out.WriteString("<th>")
				out.WriteString(renderMarkdownInline(h, bookBase))
				out.WriteString("</th>")
			}
			out.WriteString("</tr></thead><tbody>")
			i += 2
			for i < len(lines) {
				rowLine := strings.TrimSpace(lines[i])
				if rowLine == "" || !strings.Contains(rowLine, "|") {
					i--
					break
				}
				cells := splitTableRow(rowLine)
				out.WriteString("<tr>")
				for cIdx := 0; cIdx < len(headers); cIdx++ {
					cell := ""
					if cIdx < len(cells) {
						cell = cells[cIdx]
					}
					out.WriteString("<td>")
					out.WriteString(renderMarkdownInline(cell, bookBase))
					out.WriteString("</td>")
				}
				out.WriteString("</tr>")
				i++
			}
			out.WriteString("</tbody></table></div>")
			continue
		}

		// Single-line pipe table snippet (e.g., surgical table row trajectory previews).
		if strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|") && strings.Count(trimmed, "|") >= 3 {
			flushAll()
			cells := splitTableRow(trimmed)
			out.WriteString(`<div class="md-table-wrap"><table><tbody><tr>`)
			for _, cell := range cells {
				out.WriteString("<td>")
				out.WriteString(renderMarkdownInline(cell, bookBase))
				out.WriteString("</td>")
			}
			out.WriteString("</tr></tbody></table></div>")
			continue
		}

		// Headings (# .. ####).
		if hm := mdHeadingRe.FindStringSubmatch(trimmed); len(hm) == 3 {
			flushAll()
			lvl := len(hm[1])
			fmt.Fprintf(&out, "<h%d>%s</h%d>", lvl, renderMarkdownInline(strings.TrimSpace(hm[2]), bookBase), lvl)
			continue
		}

		// Blockquotes (> ...).
		if strings.HasPrefix(trimmed, ">") {
			flushPara()
			flushList()
			inQuote = true
			quoteLines = append(quoteLines, strings.TrimSpace(strings.TrimPrefix(trimmed, ">")))
			continue
		}

		// Unordered lists (- , * , • ).
		if item, ok := trimBulletPrefix(trimmed); ok {
			flushPara()
			flushQuote()
			if listType != "ul" {
				flushList()
				listType = "ul"
				out.WriteString("<ul>")
			}
			out.WriteString("<li>")
			out.WriteString(renderMarkdownInline(item, bookBase))
			out.WriteString("</li>")
			continue
		}

		// Ordered lists (1. ).
		if om := mdOrderedRe.FindStringSubmatch(trimmed); len(om) == 2 {
			flushPara()
			flushQuote()
			if listType != "ol" {
				flushList()
				listType = "ol"
				out.WriteString("<ol>")
			}
			out.WriteString("<li>")
			out.WriteString(renderMarkdownInline(strings.TrimSpace(om[1]), bookBase))
			out.WriteString("</li>")
			continue
		}

		// Regular paragraph line.
		flushList()
		flushQuote()
		paraLines = append(paraLines, trimmed)
	}

	if inCodeBlock {
		out.WriteString("<pre><code>")
		out.WriteString(html.EscapeString(strings.Join(codeLines, "\n")))
		out.WriteString("</code></pre>")
	}
	flushAll()
	return template.HTML(out.String())
}

func trimBulletPrefix(s string) (string, bool) {
	switch {
	case strings.HasPrefix(s, "- "):
		return strings.TrimSpace(s[2:]), true
	case strings.HasPrefix(s, "* "):
		return strings.TrimSpace(s[2:]), true
	case strings.HasPrefix(s, "• "):
		return strings.TrimSpace(strings.TrimPrefix(s, "• ")), true
	default:
		return "", false
	}
}

func splitTableRow(line string) []string {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	parts := strings.Split(s, "|")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.TrimSpace(p))
	}
	return out
}

// renderMarkdownInline escapes raw HTML first and then applies safe inline formatting tokens via placeholder protection.
func renderMarkdownInline(text, bookBase string) string {
	var tokens []string
	stash := func(safeHTML string) string {
		idx := len(tokens)
		tokens = append(tokens, safeHTML)
		return fmt.Sprintf("\x00MDTOK%d\x00", idx)
	}

	// 1. Protect inline code spans first so asterisks/URLs inside backticks stay literal.
	work := mdCodeSpanRe.ReplaceAllStringFunc(text, func(m string) string {
		inner := m[1 : len(m)-1]
		return stash("<code>" + html.EscapeString(inner) + "</code>")
	})

	// 2. Protect Markdown links [label](url).
	work = mdLinkRe.ReplaceAllStringFunc(work, func(m string) string {
		sub := mdLinkRe.FindStringSubmatch(m)
		if len(sub) != 3 {
			return m
		}
		label := html.EscapeString(sub[1])
		href := strings.TrimSpace(sub[2])
		if strings.HasPrefix(href, "/chapters/") {
			if bookBase != "" {
				href = bookBase + href
			} else {
				return label
			}
		}
		if !isSafeHTTPURL(href) {
			return label
		}
		return stash(fmt.Sprintf(`<a href="%s" target="_blank" rel="noopener">%s</a>`, html.EscapeString(href), label))
	})

	// 3. Protect bare http(s) URLs cleanly (trimming trailing punctuation).
	work = mdBareURLRe.ReplaceAllStringFunc(work, func(rawURL string) string {
		clean := strings.TrimRight(rawURL, ".,;:!?")
		trail := rawURL[len(clean):]
		if !isSafeHTTPURL(clean) {
			return rawURL
		}
		esc := html.EscapeString(clean)
		return stash(fmt.Sprintf(`<a href="%s" target="_blank" rel="noopener">%s</a>`, esc, esc)) + trail
	})

	// 4. Escape all remaining raw HTML so zero untrusted tags can survive.
	work = html.EscapeString(work)

	// 5. Apply bold and italic on escaped text.
	work = mdBoldRe.ReplaceAllString(work, "<strong>$1</strong>")
	work = mdItalicRe.ReplaceAllString(work, "<em>$1</em>")

	// 6. Restore stashed safe HTML tokens in reverse order so nested tokens (e.g. code inside link labels) resolve cleanly.
	for i := len(tokens) - 1; i >= 0; i-- {
		work = strings.ReplaceAll(work, fmt.Sprintf("\x00MDTOK%d\x00", i), tokens[i])
	}
	return work
}

func isSafeHTTPURL(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, "https://") || strings.HasPrefix(low, "http://")
}
