package discord

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

var htmlBRPattern = regexp.MustCompile(`(?i)<br\s*/?>`)

// prepareDiscordMessages normalizes Markdown constructs unsupported by Discord
// (H4+ headings, horizontal rules, GFM tables) outside fenced code blocks, and
// splits messages exceeding discordMaxMsgRunes into valid multi-part chunks while
// preserving open code fences across chunk boundaries.
func prepareDiscordMessages(text string) []string {
	formatted := formatDiscordMarkdown(text)
	return splitDiscordMessage(formatted, discordMaxMsgRunes)
}

type fenceState struct {
	active    bool
	char      byte
	length    int
	openLine  string
	closeLine string
}

// parseFenceLine detects CommonMark-style fenced code block delimiters (``` or ~~~).
// Returns (char, length, infoString, ok).
func parseFenceLine(line string) (byte, int, string, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	info := strings.TrimSpace(trimmed[n:])
	// Backtick code fence info strings may not contain backticks (inline code spans).
	if ch == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, "", false
	}
	return ch, n, info, true
}

func (f *fenceState) advance(line string) (opened bool, closed bool) {
	ch, n, info, ok := parseFenceLine(line)
	if !ok {
		return false, false
	}
	if !f.active {
		f.active = true
		f.char = ch
		f.length = n
		f.openLine = strings.TrimRight(line, " \t")
		f.closeLine = strings.Repeat(string(ch), n)
		return true, false
	}
	if ch == f.char && n >= f.length && info == "" {
		f.active = false
		f.char = 0
		f.length = 0
		f.openLine = ""
		f.closeLine = ""
		return false, true
	}
	return false, false
}

// formatDiscordMarkdown converts Markdown constructs that Discord renders literally
// (H4-H6 headings, horizontal rules, GFM tables) into Discord-friendly formatting,
// leaving fenced code blocks untouched.
func formatDiscordMarkdown(text string) string {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")

	out := make([]string, 0, len(lines))
	var fence fenceState

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if fence.active {
			fence.advance(line)
			out = append(out, line)
			continue
		}
		if opened, _ := fence.advance(line); opened {
			out = append(out, line)
			continue
		}

		// Convert GFM Markdown tables (header + delimiter + body rows) into readable bullet lines.
		if i+1 < len(lines) && isTableDelimiterRow(lines[i+1]) {
			if headers, ok := parseTableRow(line); ok && len(headers) >= 2 {
				j := i + 2
				var bodyRows [][]string
				for j < len(lines) {
					if _, _, _, isFence := parseFenceLine(lines[j]); isFence {
						break
					}
					row, ok := parseTableRow(lines[j])
					if !ok {
						break
					}
					bodyRows = append(bodyRows, row)
					j++
				}
				if len(bodyRows) > 0 {
					for _, row := range bodyRows {
						out = append(out, formatTableRowBullet(headers, row))
					}
					i = j - 1
					continue
				}
			}
		}

		// Convert H4-H6 headings (#### ...) to bold text since Discord only renders H1-H3.
		if converted, ok := convertDeepHeading(line); ok {
			out = append(out, converted)
			continue
		}

		// Replace standalone horizontal rules (---, ***, ___) with a blank separator line.
		if isHorizontalRule(line) {
			if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
				out = append(out, "")
			}
			continue
		}

		// Collapse extra consecutive blank lines introduced by rule removal.
		if strings.TrimSpace(line) == "" && len(out) >= 2 &&
			strings.TrimSpace(out[len(out)-1]) == "" && strings.TrimSpace(out[len(out)-2]) == "" {
			continue
		}

		out = append(out, line)
	}

	return strings.Trim(strings.Join(out, "\n"), "\n")
}

func convertDeepHeading(line string) (string, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	hashes := 0
	for hashes < len(trimmed) && trimmed[hashes] == '#' {
		hashes++
	}
	if hashes < 4 || hashes > 6 {
		return "", false
	}
	if hashes >= len(trimmed) || (trimmed[hashes] != ' ' && trimmed[hashes] != '\t') {
		return "", false
	}
	title := strings.TrimSpace(trimmed[hashes+1:])
	// Strip optional ATX closing hashes (e.g. "#### Title ####").
	if idx := strings.LastIndexAny(title, " \t"); idx >= 0 {
		tail := strings.TrimSpace(title[idx+1:])
		if tail != "" && strings.Trim(tail, "#") == "" {
			title = strings.TrimSpace(title[:idx])
		}
	}
	if title == "" {
		return "", false
	}
	title = unwrapBold(title)
	return "**" + title + "**", true
}

func unwrapBold(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 4 && strings.HasPrefix(s, "**") && strings.HasSuffix(s, "**") && !strings.Contains(s[2:len(s)-2], "**") {
		return strings.TrimSpace(s[2 : len(s)-2])
	}
	if len(s) >= 4 && strings.HasPrefix(s, "__") && strings.HasSuffix(s, "__") && !strings.Contains(s[2:len(s)-2], "__") {
		return strings.TrimSpace(s[2 : len(s)-2])
	}
	return s
}

func isHorizontalRule(line string) bool {
	s := strings.TrimSpace(line)
	if len(s) < 3 {
		return false
	}
	var marker byte
	count := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == ' ' || ch == '\t' {
			continue
		}
		if ch != '-' && ch != '*' && ch != '_' {
			return false
		}
		if marker == 0 {
			marker = ch
		} else if ch != marker {
			return false
		}
		count++
	}
	return count >= 3
}

func parseTableRow(line string) ([]string, bool) {
	s := strings.TrimSpace(line)
	if s == "" || !strings.ContainsRune(s, '|') {
		return nil, false
	}
	if strings.HasPrefix(s, "|") {
		s = s[1:]
	}
	if strings.HasSuffix(s, "|") {
		s = s[:len(s)-1]
	}
	parts := strings.Split(s, "|")
	if len(parts) < 2 {
		return nil, false
	}
	cells := make([]string, len(parts))
	for i, p := range parts {
		cells[i] = strings.TrimSpace(p)
	}
	return cells, true
}

func isTableDelimiterRow(line string) bool {
	cells, ok := parseTableRow(line)
	if !ok {
		return false
	}
	for _, cell := range cells {
		if cell == "" {
			return false
		}
		core := cell
		if strings.HasPrefix(core, ":") {
			core = core[1:]
		}
		if strings.HasSuffix(core, ":") {
			core = core[:len(core)-1]
		}
		if len(core) == 0 || strings.Trim(core, "-") != "" {
			return false
		}
	}
	return true
}

func cleanTableCell(s string) string {
	s = htmlBRPattern.ReplaceAllString(s, " ")
	return strings.Join(strings.Fields(s), " ")
}

func stripBoldMarkers(s string) string {
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "__", "")
	return strings.TrimSpace(s)
}

func formatTableRowBullet(headers, row []string) string {
	first := ""
	if len(row) > 0 {
		first = stripBoldMarkers(cleanTableCell(row[0]))
	}
	if len(headers) == 2 {
		val := ""
		if len(row) > 1 {
			val = cleanTableCell(row[1])
		}
		if first == "" {
			return "- " + val
		}
		if val == "" {
			return fmt.Sprintf("- **%s**", first)
		}
		return fmt.Sprintf("- **%s**: %s", first, val)
	}

	details := make([]string, 0, len(headers)-1)
	for i := 1; i < len(headers) && i < len(row); i++ {
		val := cleanTableCell(row[i])
		if val == "" {
			continue
		}
		h := stripBoldMarkers(cleanTableCell(headers[i]))
		if h != "" {
			details = append(details, fmt.Sprintf("%s: %s", h, val))
		} else {
			details = append(details, val)
		}
	}
	if first == "" {
		return "- " + strings.Join(details, " / ")
	}
	if len(details) == 0 {
		return fmt.Sprintf("- **%s**", first)
	}
	return fmt.Sprintf("- **%s** — %s", first, strings.Join(details, " / "))
}

// splitDiscordMessage splits text into chunks each at most maxRunes runes long.
// It prefers line boundaries and cleanly closes/reopens fenced code blocks when a
// split must occur inside a code block.
func splitDiscordMessage(text string, maxRunes int) []string {
	if maxRunes <= 0 {
		maxRunes = discordMaxMsgRunes
	}
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	if strings.TrimSpace(normalized) == "" {
		return nil
	}
	if utf8.RuneCountInString(normalized) <= maxRunes {
		return []string{normalized}
	}

	lines := strings.Split(normalized, "\n")
	var chunks []string
	var cur strings.Builder
	curRunes := 0
	var fence fenceState

	flush := func() {
		if curRunes == 0 {
			return
		}
		if fence.active {
			cur.WriteByte('\n')
			cur.WriteString(fence.closeLine)
		}
		s := strings.Trim(cur.String(), "\n")
		if strings.TrimSpace(s) != "" {
			chunks = append(chunks, s)
		}
		cur.Reset()
		curRunes = 0
		if fence.active {
			cur.WriteString(fence.openLine)
			curRunes = utf8.RuneCountInString(fence.openLine)
		}
	}

	appendLine := func(line string) {
		if curRunes > 0 {
			cur.WriteByte('\n')
			curRunes++
		}
		cur.WriteString(line)
		curRunes += utf8.RuneCountInString(line)
	}

	for i, line := range lines {
		nextFence := fence
		opened, _ := nextFence.advance(line)

		closeReserve := 0
		if nextFence.active {
			closeReserve = 1 + utf8.RuneCountInString(nextFence.closeLine)
		}

		sep := 0
		if curRunes > 0 {
			sep = 1
		}
		lineRunes := utf8.RuneCountInString(line)

		// When a fenced code block starts and there is already content in the current chunk:
		// if the whole code block fits in a single message (<= maxRunes) but not in the
		// remaining space of the current chunk, flush first so the code block stays intact.
		// If the code block itself exceeds maxRunes, still avoid emitting an empty code block
		// when even its opening line + first body line would not fit.
		if opened && curRunes > 0 {
			blockRunes := measureFencedBlockRunes(lines, i, nextFence)
			if blockRunes <= maxRunes {
				if curRunes+sep+blockRunes > maxRunes {
					flush()
					sep = 0
				}
			} else if i+1 < len(lines) {
				firstBodyRunes := utf8.RuneCountInString(lines[i+1])
				if curRunes+sep+lineRunes+1+firstBodyRunes+closeReserve > maxRunes {
					flush()
					sep = 0
				}
			}
		}

		// If adding this line would exceed maxRunes (accounting for any closing fence), flush first.
		if curRunes > 0 && curRunes+sep+lineRunes+closeReserve > maxRunes {
			flush()
			sep = 0
			if curRunes > 0 {
				sep = 1
			}
		}

		// Handle a single line longer than the remaining budget (e.g., long unbroken URL or text).
		if curRunes+sep+lineRunes+closeReserve > maxRunes {
			runes := []rune(line)
			for len(runes) > 0 {
				sep = 0
				if curRunes > 0 {
					sep = 1
				}
				avail := maxRunes - curRunes - sep - closeReserve
				if avail <= 0 {
					flush()
					sep = 0
					if curRunes > 0 {
						sep = 1
					}
					avail = maxRunes - curRunes - sep - closeReserve
					if avail <= 0 {
						avail = maxRunes
					}
				}
				take := avail
				if take > len(runes) {
					take = len(runes)
				}
				appendLine(string(runes[:take]))
				runes = runes[take:]
				if len(runes) > 0 {
					flush()
				}
			}
			fence = nextFence
			continue
		}

		appendLine(line)
		fence = nextFence
	}

	if curRunes > 0 {
		if fence.active {
			cur.WriteByte('\n')
			cur.WriteString(fence.closeLine)
		}
		s := strings.Trim(cur.String(), "\n")
		if strings.TrimSpace(s) != "" {
			chunks = append(chunks, s)
		}
	}

	return chunks
}

// measureFencedBlockRunes returns the total rune length (including newlines) of the
// fenced code block starting at lines[start] through its matching closing fence (or EOF).
func measureFencedBlockRunes(lines []string, start int, opened fenceState) int {
	total := utf8.RuneCountInString(lines[start])
	st := opened
	for j := start + 1; j < len(lines); j++ {
		total += 1 + utf8.RuneCountInString(lines[j])
		if _, closed := st.advance(lines[j]); closed {
			return total
		}
	}
	if st.active {
		total += 1 + utf8.RuneCountInString(st.closeLine)
	}
	return total
}
