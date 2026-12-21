package orchestrator

import (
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
