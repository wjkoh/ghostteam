package vertex

import (
	"strings"
	"unicode/utf8"
)

// TelegramStyleRules defines the shared Strunk & White style guide enforced across every GhostTeam Telegram prompt.
const TelegramStyleRules = "Apply Strunk & White prose standards across both English and Korean: active voice, crisp 12-20 word sentences, omit needless words, positive form, and plain builder language over consultant fluff. " +
	"In Korean, use respectful honorifics with zero flattering adjectives or defensive preambles (never use 꼼꼼히, 무척, 귀중한, 이미 잘 알고 계시겠지만, or 관심 있으실 만한). " +
	"STRICT PUNCTUATION HYGIENE: ZERO inline parentheses (...), ZERO single quotes or scare quotes, ZERO em dashes (—), and ZERO middots (·) — use natural commas or conjunctions instead. Never mix Korean and English mid-sentence with parenthetical glosses. " +
	"Never expose internal ticket IDs or raw Markdown asterisks/backticks."

// TelegramHTMLRules enforces scannable mobile-first Telegram HTML layout across group recaps, summaries, and DM replies.
const TelegramHTMLRules = "Format using ONLY valid Telegram HTML tags: <b>, <i>, <code>, <blockquote>, and <a href=\"URL\">link text</a>. " +
	"DESIGN FOR MOBILE SCANNING: " +
	"1) Start with a short bold title on line 1 (<b>Title</b>), optionally followed on line 2 by a short italic date and participant line (<i>...</i>). " +
	"2) Insert a blank line between EVERY section so paragraphs never collapse into a dense wall of text. " +
	"3) Put each section lead-in on its own bold line followed by a newline and 1 to 2 natural, substantive sentences that preserve key numbers, names, and rationale without telegraphic chopping. " +
	"4) In Korean, write natural numeric ranges with a tilde (50~60%, 2~3%, 2~3년) instead of clunky 50에서 60%. " +
	"5) When specific Master Book chapter or section links apply, separate them with a blank line and a bold header (<b>Master Book 업데이트</b> or <b>Master Book Updates</b>), then wrap them inside one <blockquote> with strictly ONE clickable link per line (• <a href=\"URL\">Label</a>). Never place two links on the same line, and never add a bare Master Book homepage link when no specific pages are provided. " +
	"Escape literal ampersands as &amp;. Never use Markdown asterisks, backticks, <br>, <p>, or <ul> tags."

// SanitizeTelegramStyle deterministically enforces Telegram punctuation hygiene (no em dashes, no middots,
// no scare single quotes, and no inline parentheses) on prose segments while preserving HTML tags and URLs intact.
func SanitizeTelegramStyle(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	var out strings.Builder
	out.Grow(len(text))
	i := 0
	for i < len(text) {
		if text[i] == '<' {
			if end := strings.IndexByte(text[i:], '>'); end > 0 && isTelegramStyleTag(text[i:i+end+1]) {
				out.WriteString(text[i : i+end+1])
				i += end + 1
				continue
			}
		}
		if strings.HasPrefix(text[i:], "https://") || strings.HasPrefix(text[i:], "http://") {
			end := i
			for end < len(text) && !strings.ContainsRune(" \t\r\n<>\"'", rune(text[end])) {
				end++
			}
			out.WriteString(text[i:end])
			i = end
			continue
		}
		next := i + 1
		for next < len(text) {
			if text[next] == '<' || strings.HasPrefix(text[next:], "https://") || strings.HasPrefix(text[next:], "http://") {
				break
			}
			next++
		}
		out.WriteString(cleanTelegramProseChunk(text[i:next]))
		i = next
	}
	lines := strings.Split(out.String(), "\n")
	for idx, line := range lines {
		lines[idx] = strings.TrimRight(line, " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func isTelegramStyleTag(tok string) bool {
	if len(tok) < 3 || tok[0] != '<' || tok[len(tok)-1] != '>' {
		return false
	}
	inner := strings.TrimSpace(tok[1 : len(tok)-1])
	if inner == "" {
		return false
	}
	if strings.HasPrefix(inner, "/") {
		inner = strings.TrimSpace(inner[1:])
	}
	fields := strings.Fields(inner)
	if len(fields) == 0 {
		return false
	}
	switch strings.ToLower(fields[0]) {
	case "b", "strong", "i", "em", "u", "s", "del", "code", "pre", "blockquote", "a", "tg-spoiler":
		return true
	default:
		return false
	}
}

func cleanTelegramProseChunk(s string) string {
	replacer := strings.NewReplacer(
		" — ", ", ",
		"—", ", ",
		" – ", ", ",
		" · ", ", ",
		"·", ", ",
		"ㆍ", ", ",
		"‘", "",
		"’", "'",
		"“", "",
		"”", "",
	)
	s = replacer.Replace(s)
	s = strings.ReplaceAll(s, " (", ", ")
	s = strings.ReplaceAll(s, "(", ", ")
	s = strings.ReplaceAll(s, ")", "")

	runes := []rune(s)
	var b strings.Builder
	b.Grow(len(s))
	for i, r := range runes {
		if r == '\'' {
			prevLetter := i > 0 && ((runes[i-1] >= 'a' && runes[i-1] <= 'z') || (runes[i-1] >= 'A' && runes[i-1] <= 'Z'))
			nextLetter := i+1 < len(runes) && ((runes[i+1] >= 'a' && runes[i+1] <= 'z') || (runes[i+1] >= 'A' && runes[i+1] <= 'Z'))
			if prevLetter && nextLetter {
				b.WriteRune(r)
			}
			continue
		}
		b.WriteRune(r)
	}
	out := b.String()
	for strings.Contains(out, "  ") {
		out = strings.ReplaceAll(out, "  ", " ")
	}
	for _, pair := range [][2]string{
		{", ,", ","},
		{",,", ","},
		{" ,", ","},
		{",.", "."},
		{",:", ":"},
		{": ,", ":"},
		{"\n, ", "\n"},
	} {
		out = strings.ReplaceAll(out, pair[0], pair[1])
	}
	out = strings.TrimPrefix(out, ", ")
	return out
}

func isTelegramHTMLTag(name string) bool {
	switch name {
	case "b", "i", "u", "s", "code", "pre", "blockquote", "a":
		return true
	default:
		return false
	}
}

func parseTelegramTag(raw string) (tagName string, canonicalOpen string, isClose bool, ok bool) {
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
	if !isTelegramHTMLTag(tagName) {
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

// TruncateTelegramHTML safely bounds an outbound Telegram HTML message to at most maxRunes runes
// without ever splitting an HTML tag or leaving unclosed/mismatched Telegram HTML tags.
func TruncateTelegramHTML(text string, maxRunes int) string {
	text = strings.TrimSpace(text)
	if text == "" || maxRunes <= 0 {
		return ""
	}
	var b strings.Builder
	var stack []string
	written := 0
	closeCost := 0

	closeTagCost := func(tag string) int { return len(tag) + 3 } // "</" + tag + ">"

	i := 0
	for i < len(text) {
		if text[i] == '<' {
			if end := strings.IndexByte(text[i:], '>'); end > 0 {
				rawTag := text[i : i+end+1]
				if tag, canonicalOpen, isClose, ok := parseTelegramTag(rawTag); ok {
					if isClose {
						// Find matching open tag in stack; pop and close up to it so nesting stays strictly valid.
						matchIdx := -1
						for k := len(stack) - 1; k >= 0; k-- {
							if stack[k] == tag {
								matchIdx = k
								break
							}
						}
						if matchIdx >= 0 {
							for k := len(stack) - 1; k >= matchIdx; k-- {
								closing := "</" + stack[k] + ">"
								cost := closeTagCost(stack[k])
								b.WriteString(closing)
								written += cost
								closeCost -= cost
							}
							stack = stack[:matchIdx]
						}
						i += end + 1
						continue
					}
					tagRunes := utf8.RuneCountInString(canonicalOpen)
					newCloseCost := closeTagCost(tag)
					if written+tagRunes+closeCost+newCloseCost > maxRunes {
						break
					}
					b.WriteString(canonicalOpen)
					written += tagRunes
					stack = append(stack, tag)
					closeCost += newCloseCost
					i += end + 1
					continue
				}
			}
			// Stray or unsupported '<': escape as &lt; so Telegram HTML parser never returns HTTP 400.
			if written+4+closeCost > maxRunes {
				break
			}
			b.WriteString("&lt;")
			written += 4
			i++
			continue
		}

		r, size := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if written+1+closeCost > maxRunes {
			break
		}
		b.WriteRune(r)
		written++
		i += size
	}

	for k := len(stack) - 1; k >= 0; k-- {
		b.WriteString("</")
		b.WriteString(stack[k])
		b.WriteByte('>')
	}
	return strings.TrimSpace(b.String())
}

// ReplyDM answers a teammate's Telegram DM directly in their language using clean Telegram HTML formatting,
