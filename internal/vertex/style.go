package vertex

import (
	"strings"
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
	"5) When Master Book links apply, separate them with a blank line and a bold header (<b>Master Book 업데이트</b> or <b>Master Book Updates</b>), then wrap them inside one <blockquote> with strictly ONE clickable link per line (• <a href=\"URL\">Label</a>). Never place two links on the same line. " +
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
			if end := strings.IndexByte(text[i:], '>'); end > 0 {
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

// ReplyDM answers a teammate's Telegram DM directly in their language using clean Telegram HTML formatting,
