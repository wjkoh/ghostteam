package orchestrator

import (
	"fmt"
	"html"
	"regexp"
	"strings"
	"unicode/utf8"
)

type htmlTagEntry struct {
	name     string
	startPos int // byte offset in out builder where this opening tag began
}

// truncateTelegramHTML truncates a Telegram HTML message to at most maxRunes
// without splitting inside an HTML tag or entity, dropping any incomplete
// trailing <a> link cleanly, and closing all remaining open tags in LIFO order.
func truncateTelegramHTML(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}

	var out strings.Builder
	var stack []htmlTagEntry
	outRunes := 0

	closingCost := func(st []htmlTagEntry) int {
		n := 0
		for _, e := range st {
			n += len(e.name) + 3 // "</" + name + ">"
		}
		return n
	}

	// Reserve 1 rune for trailing ellipsis when truncating.
	const ellipsis = "…"
	const ellipsisRunes = 1

	i := 0
	truncated := false
	for i < len(s) {
		if s[i] == '<' {
			end := strings.IndexByte(s[i:], '>')
			if end < 0 {
				truncated = true
				break
			}
			tok := s[i : i+end+1]
			tokRunes := utf8.RuneCountInString(tok)
			inner := strings.TrimSpace(tok[1 : len(tok)-1])

			if strings.HasPrefix(inner, "/") {
				closeName := strings.ToLower(strings.TrimSpace(inner[1:]))
				// Always emit closing tag if we have room and it matches stack top.
				if outRunes+tokRunes <= maxRunes {
					out.WriteString(tok)
					outRunes += tokRunes
					for k := len(stack) - 1; k >= 0; k-- {
						if stack[k].name == closeName {
							stack = append(stack[:k], stack[k+1:]...)
							break
						}
					}
					i += end + 1
					continue
				}
				truncated = true
				break
			}

			// Opening tag (ignore self-closing tags if any).
			selfClosing := strings.HasSuffix(inner, "/")
			fields := strings.Fields(strings.TrimSuffix(inner, "/"))
			if len(fields) == 0 {
				i += end + 1
				continue
			}
			tagName := strings.ToLower(fields[0])
			if tagName == "" {
				i += end + 1
				continue
			}
			extraClose := 0
			if !selfClosing {
				extraClose = len(tagName) + 3
			}
			if outRunes+tokRunes+closingCost(stack)+extraClose+ellipsisRunes > maxRunes {
				truncated = true
				break
			}
			startPos := out.Len()
			out.WriteString(tok)
			outRunes += tokRunes
			if !selfClosing {
				stack = append(stack, htmlTagEntry{name: tagName, startPos: startPos})
			}
			i += end + 1
			continue
		}

		// Preserve HTML entities such as &amp;, &lt;, &gt; atomically.
		if s[i] == '&' {
			semi := strings.IndexByte(s[i:], ';')
			if semi > 1 && semi <= 10 {
				ent := s[i : i+semi+1]
				entRunes := utf8.RuneCountInString(ent)
				if outRunes+entRunes+closingCost(stack)+ellipsisRunes > maxRunes {
					truncated = true
					break
				}
				out.WriteString(ent)
				outRunes += entRunes
				i += semi + 1
				continue
			}
		}

		r, size := utf8.DecodeRuneInString(s[i:])
		if outRunes+1+closingCost(stack)+ellipsisRunes > maxRunes {
			truncated = true
			break
		}
		out.WriteRune(r)
		outRunes++
		i += size
	}

	res := out.String()
	if truncated {
		// If truncation occurred inside an unclosed <a> tag, drop that incomplete link cleanly.
		for k := len(stack) - 1; k >= 0; k-- {
			if stack[k].name == "a" {
				res = strings.TrimRight(res[:stack[k].startPos], " \t\n•-")
				stack = stack[:k]
				break
			}
		}
		res = strings.TrimRight(res, " \t\n")
		// Trim orphan trailing bullet prefixes left behind when an entire trailing line/link was dropped.
		for {
			trimmed := strings.TrimRight(res, " \t\n")
			if strings.HasSuffix(trimmed, "•") {
				cand := strings.TrimSuffix(trimmed, "•")
				if cand == "" || strings.HasSuffix(cand, "\n") {
					res = strings.TrimRight(cand, " \t\n")
					continue
				}
			}
			if strings.HasSuffix(trimmed, "◦") {
				cand := strings.TrimSuffix(trimmed, "◦")
				if cand == "" || strings.HasSuffix(strings.TrimRight(cand, " \t"), "\n") || strings.TrimSpace(cand) == "" {
					res = strings.TrimRight(cand, " \t\n")
					continue
				}
			}
			if strings.HasSuffix(trimmed, "-") {
				cand := strings.TrimSuffix(trimmed, "-")
				if cand == "" || strings.HasSuffix(cand, "\n") {
					res = strings.TrimRight(cand, " \t\n")
					continue
				}
			}
			res = trimmed
			break
		}
		var suffix strings.Builder
		if utf8.RuneCountInString(res)+closingCost(stack)+ellipsisRunes <= maxRunes {
			suffix.WriteString(ellipsis)
		}
		for k := len(stack) - 1; k >= 0; k-- {
			suffix.WriteString("</")
			suffix.WriteString(stack[k].name)
			suffix.WriteByte('>')
		}
		res += suffix.String()
	}

	// Hard safety fallback in case of pathological tiny limits.
	if utf8.RuneCountInString(res) > maxRunes {
		return truncateRunes(res, maxRunes)
	}
	return res
}

var (
	reMDHeadingLine = regexp.MustCompile(`^#{1,4}\s+(.+)$`)
	reMDSubBullet   = regexp.MustCompile(`^(?:[ \t]{2,})[\*\-]\s+(.*)$`)
	reMDTopBullet   = regexp.MustCompile(`^[\*\-]\s+(.*)$`)
	reMDCodeSpan    = regexp.MustCompile("`([^`\n]+)`")
	reMDLink        = regexp.MustCompile(`\[([^\]\n]+)\]\((https?://[^\s<>")]+)\)`)
	reMDBoldStar    = regexp.MustCompile(`\*\*([^*\n]+?)\*\*`)
	reMDBoldUnder   = regexp.MustCompile(`(^|[\s(>])__([^_\n]+?)__($|[\s.,;:!?)<])`)
	reMDItalicStar  = regexp.MustCompile(`\*([^\s*](?:[^*\n]*?[^\s*])?)\*`)
	reHTMLEntity    = regexp.MustCompile(`^&(?:amp|lt|gt|quot|#[0-9]{1,7}|#x[0-9a-fA-F]{1,6});`)
)

// markdownToTelegramHTML deterministically converts Markdown (headings, bullets,
// bold, italic, inline code, fenced code blocks, and links) into strictly valid
// Telegram HTML while preserving any already-valid Telegram HTML tags and escaping
// stray angle brackets or ampersands.
func markdownToTelegramHTML(raw string) string {
	normalized := strings.ReplaceAll(strings.TrimSpace(raw), "\r\n", "\n")
	if normalized == "" {
		return ""
	}
	lines := strings.Split(normalized, "\n")
	var out []string
	inFence := false
	var fenceLines []string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if inFence {
				out = append(out, "<pre>"+html.EscapeString(strings.Join(fenceLines, "\n"))+"</pre>")
				inFence = false
				fenceLines = nil
			} else {
				inFence = true
				fenceLines = nil
			}
			continue
		}
		if inFence {
			fenceLines = append(fenceLines, line)
			continue
		}
		if trimmed == "" {
			out = append(out, "")
			continue
		}
		if m := reMDHeadingLine.FindStringSubmatch(trimmed); len(m) == 2 {
			inner := convertMarkdownLineToTelegramHTML(strings.TrimSpace(m[1]))
			if !(strings.HasPrefix(inner, "<b>") && strings.HasSuffix(inner, "</b>")) {
				inner = "<b>" + inner + "</b>"
			}
			out = append(out, inner)
			continue
		}
		if m := reMDSubBullet.FindStringSubmatch(line); len(m) == 2 {
			out = append(out, "  ◦ "+convertMarkdownLineToTelegramHTML(strings.TrimSpace(m[1])))
			continue
		}
		if m := reMDTopBullet.FindStringSubmatch(trimmed); len(m) == 2 {
			out = append(out, "• "+convertMarkdownLineToTelegramHTML(strings.TrimSpace(m[1])))
			continue
		}
		out = append(out, convertMarkdownLineToTelegramHTML(line))
	}
	if inFence && len(fenceLines) > 0 {
		out = append(out, "<pre>"+html.EscapeString(strings.Join(fenceLines, "\n"))+"</pre>")
	}
	return balanceTelegramHTML(strings.Join(out, "\n"))
}

func convertMarkdownLineToTelegramHTML(line string) string {
	var b strings.Builder
	b.Grow(len(line) + 32)
	codeDepth := 0
	anchorDepth := 0

	i := 0
	plainStart := 0
	flushPlain := func(end int) {
		if end <= plainStart {
			return
		}
		seg := line[plainStart:end]
		if codeDepth > 0 {
			b.WriteString(escapeTelegramProse(seg))
		} else {
			b.WriteString(convertInlineMarkdownToTelegramHTML(seg, anchorDepth == 0))
		}
	}

	for i < len(line) {
		if line[i] == '<' {
			if end := strings.IndexByte(line[i:], '>'); end > 0 {
				rawTag := line[i : i+end+1]
				if tagName, canon, isClose, ok := parseValidTelegramHTMLTag(rawTag); ok {
					flushPlain(i)
					if isClose {
						b.WriteString("</" + tagName + ">")
						if (tagName == "code" || tagName == "pre") && codeDepth > 0 {
							codeDepth--
						}
						if tagName == "a" && anchorDepth > 0 {
							anchorDepth--
						}
					} else {
						b.WriteString(canon)
						if tagName == "code" || tagName == "pre" {
							codeDepth++
						}
						if tagName == "a" {
							anchorDepth++
						}
					}
					i += end + 1
					plainStart = i
					continue
				}
			}
		}
		i++
	}
	flushPlain(len(line))
	return b.String()
}

func convertInlineMarkdownToTelegramHTML(s string, allowLinks bool) string {
	var placeholders []string
	addPlaceholder := func(htmlFrag string) string {
		idx := len(placeholders)
		placeholders = append(placeholders, htmlFrag)
		return fmt.Sprintf("\x00TGMD%d\x00", idx)
	}

	// 1. Protect inline code spans first so emphasis/links inside code stay literal.
	work := reMDCodeSpan.ReplaceAllStringFunc(s, func(match string) string {
		sub := reMDCodeSpan.FindStringSubmatch(match)
		if len(sub) != 2 {
			return match
		}
		return addPlaceholder("<code>" + escapeTelegramProse(sub[1]) + "</code>")
	})

	// 2. Protect Markdown links [label](https://...) when not already inside an <a>.
	if allowLinks {
		work = reMDLink.ReplaceAllStringFunc(work, func(match string) string {
			sub := reMDLink.FindStringSubmatch(match)
			if len(sub) != 3 {
				return match
			}
			label := applyMarkdownEmphasis(escapeTelegramProse(sub[1]))
			href := html.EscapeString(sub[2])
			return addPlaceholder(`<a href="` + href + `">` + label + `</a>`)
		})
	}

	// 3. Escape prose (<, >, and unescaped &) before converting emphasis markers.
	work = escapeTelegramProse(work)
	work = applyMarkdownEmphasis(work)

	// 4. Restore protected code and link fragments.
	for idx, frag := range placeholders {
		work = strings.ReplaceAll(work, fmt.Sprintf("\x00TGMD%d\x00", idx), frag)
	}
	return work
}

func applyMarkdownEmphasis(s string) string {
	s = reMDBoldStar.ReplaceAllString(s, "<b>$1</b>")
	s = reMDBoldUnder.ReplaceAllString(s, "${1}<b>${2}</b>${3}")
	s = reMDItalicStar.ReplaceAllString(s, "<i>$1</i>")
	return s
}

// escapeTelegramProse escapes <, >, and bare & while preserving already-escaped HTML entities.
func escapeTelegramProse(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 16)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '&':
			if loc := reHTMLEntity.FindStringIndex(s[i:]); loc != nil && loc[0] == 0 {
				b.WriteString(s[i : i+loc[1]])
				i += loc[1] - 1
			} else {
				b.WriteString("&amp;")
			}
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func parseValidTelegramHTMLTag(raw string) (tagName, canonicalOpen string, isClose, ok bool) {
	if len(raw) < 3 || raw[0] != '<' || raw[len(raw)-1] != '>' {
		return "", "", false, false
	}
	inner := strings.TrimSpace(raw[1 : len(raw)-1])
	if inner == "" {
		return "", "", false, false
	}
	if strings.HasPrefix(inner, "/") {
		isClose = true
		inner = strings.TrimSpace(inner[1:])
	}
	end := 0
	for end < len(inner) && ((inner[end] >= 'a' && inner[end] <= 'z') || (inner[end] >= 'A' && inner[end] <= 'Z')) {
		end++
	}
	if end == 0 {
		return "", "", false, false
	}
	tagName = strings.ToLower(inner[:end])
	switch tagName {
	case "b", "strong", "i", "em", "u", "s", "code", "pre", "blockquote", "a":
	default:
		return "", "", false, false
	}
	rest := strings.TrimSpace(inner[end:])
	if isClose {
		if rest != "" {
			return "", "", false, false
		}
		return tagName, "", true, true
	}
	if tagName != "a" {
		if rest != "" {
			return "", "", false, false
		}
		return tagName, "<" + tagName + ">", false, true
	}
	if rest == "" || (inner[end] != ' ' && inner[end] != '\t') || strings.ContainsAny(rest, "<>") {
		return "", "", false, false
	}
	lowerRest := strings.ToLower(rest)
	if !strings.HasPrefix(lowerRest, `href="`) || !strings.HasSuffix(rest, `"`) || strings.Count(rest, `"`) != 2 {
		return "", "", false, false
	}
	hrefVal := rest[len(`href="`) : len(rest)-1]
	lowerHref := strings.ToLower(hrefVal)
	if !(strings.HasPrefix(lowerHref, "https://") || strings.HasPrefix(lowerHref, "http://") || strings.HasPrefix(lowerHref, "tg://")) {
		return "", "", false, false
	}
	return tagName, `<a href="` + hrefVal + `">`, false, true
}

// balanceTelegramHTML guarantees strict LIFO Telegram HTML tag nesting and escapes
// any stray '<' or '>' characters so Telegram Bot API never rejects the payload.
func balanceTelegramHTML(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 32)
	var stack []string

	for i := 0; i < len(s); {
		if s[i] == '<' {
			if end := strings.IndexByte(s[i:], '>'); end > 0 {
				rawTag := s[i : i+end+1]
				if tag, canon, isClose, ok := parseValidTelegramHTMLTag(rawTag); ok {
					if isClose {
						matchIdx := -1
						for k := len(stack) - 1; k >= 0; k-- {
							if stack[k] == tag {
								matchIdx = k
								break
							}
						}
						if matchIdx >= 0 {
							for k := len(stack) - 1; k >= matchIdx; k-- {
								b.WriteString("</" + stack[k] + ">")
							}
							stack = stack[:matchIdx]
						}
						i += end + 1
						continue
					}
					b.WriteString(canon)
					stack = append(stack, tag)
					i += end + 1
					continue
				}
			}
			b.WriteString("&lt;")
			i++
			continue
		}
		if s[i] == '>' {
			b.WriteString("&gt;")
			i++
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	for k := len(stack) - 1; k >= 0; k-- {
		b.WriteString("</" + stack[k] + ">")
	}
	return strings.TrimSpace(b.String())
}
