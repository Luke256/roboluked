package traq

import (
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

const traqMaxMsgRunes = 9000

var traqFileUUIDPattern = regexp.MustCompile(`(?i)/files/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(?:[/?#\s)]|$)`)

// unicodeEmojiToTraQStamps maps common Unicode emojis (returned by Agent's react_message tool)
// to standard traQ Unicode stamp names in preference order.
var unicodeEmojiToTraQStamps = map[string][]string{
	"👍":  {"+1", "thumbsup"},
	"👎":  {"-1", "thumbsdown"},
	"👀":  {"eyes"},
	"😂":  {"joy"},
	"🤣":  {"rolling_on_the_floor_laughing", "joy"},
	"🎉":  {"tada"},
	"🙏":  {"pray"},
	"☕":  {"coffee"},
	"❤️": {"heart"},
	"❤":  {"heart"},
	"🔥":  {"fire"},
	"✅":  {"white_check_mark"},
	"❌":  {"x"},
	"🤔":  {"thinking_face", "thinking"},
	"😊":  {"blush"},
	"✨":  {"sparkles"},
	"👌":  {"ok_hand"},
	"🙌":  {"raised_hands"},
	"💪":  {"muscle"},
	"😭":  {"sob"},
	"😅":  {"sweat_smile"},
	"😮":  {"open_mouth"},
	"👏":  {"clap"},
	"🙇":  {"bow"},
	"💡":  {"bulb"},
	"🚀":  {"rocket"},
	"🌟":  {"star2", "star"},
	"⭐":  {"star"},
	"💯":  {"100"},
	"🫡":  {"saluting_face", "+1"},
}

// resolveStampCandidates returns candidate traQ stamp names for a reaction string
// (Unicode emoji, ":stamp_name:", or bare "stamp_name").
func resolveStampCandidates(reaction string) []string {
	r := strings.TrimSpace(reaction)
	if r == "" {
		return nil
	}
	if strings.HasPrefix(r, ":") && strings.HasSuffix(r, ":") && len(r) > 2 {
		name := strings.TrimSpace(r[1 : len(r)-1])
		if name != "" {
			return []string{name}
		}
	}
	// Strip variation selector-16 if present when checking fallback.
	if names, ok := unicodeEmojiToTraQStamps[r]; ok {
		return names
	}
	stripped := strings.TrimSuffix(r, "\ufe0f")
	if stripped != r {
		if names, ok := unicodeEmojiToTraQStamps[stripped]; ok {
			return names
		}
	}
	return []string{r}
}

// httpBaseFromOrigin converts a traQ WebSocket or HTTP origin (e.g. "wss://q.trap.jp")
// into a normalized HTTP(S) base URL without trailing slash.
func httpBaseFromOrigin(origin string) string {
	o := strings.TrimSpace(origin)
	if o == "" {
		return "https://q.trap.jp"
	}
	switch {
	case strings.HasPrefix(o, "wss://"):
		o = "https://" + strings.TrimPrefix(o, "wss://")
	case strings.HasPrefix(o, "ws://"):
		o = "http://" + strings.TrimPrefix(o, "ws://")
	case !strings.Contains(o, "://"):
		o = "https://" + o
	}
	return strings.TrimRight(o, "/")
}

// wsOriginFromOrigin normalizes an origin to ws:// or wss:// for traq-ws-bot.
func wsOriginFromOrigin(origin string) string {
	o := strings.TrimSpace(origin)
	if o == "" {
		return "wss://q.trap.jp"
	}
	switch {
	case strings.HasPrefix(o, "https://"):
		o = "wss://" + strings.TrimPrefix(o, "https://")
	case strings.HasPrefix(o, "http://"):
		o = "ws://" + strings.TrimPrefix(o, "http://")
	case !strings.Contains(o, "://"):
		o = "wss://" + o
	}
	return strings.TrimRight(o, "/")
}

// extractTraQFileIDs extracts unique traQ file UUIDs referenced by URLs belonging to httpBase.
func extractTraQFileIDs(text, httpBase string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	baseURL, err := url.Parse(httpBase)
	if err != nil || baseURL.Host == "" {
		return nil
	}
	baseHost := strings.ToLower(baseURL.Host)

	fields := strings.Fields(text)
	seen := make(map[string]struct{})
	var ids []string
	for _, f := range fields {
		token := strings.Trim(f, "<>()[]\"'")
		if !strings.HasPrefix(token, "http://") && !strings.HasPrefix(token, "https://") {
			continue
		}
		u, err := url.Parse(token)
		if err != nil || strings.ToLower(u.Host) != baseHost {
			continue
		}
		m := traqFileUUIDPattern.FindStringSubmatch(u.Path)
		if len(m) < 2 {
			continue
		}
		id := strings.ToLower(m[1])
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids
}

type fenceState struct {
	active    bool
	char      byte
	length    int
	openLine  string
	closeLine string
}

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
	if ch == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, "", false
	}
	return ch, n, info, true
}

func (f *fenceState) advance(line string) {
	ch, n, info, ok := parseFenceLine(line)
	if !ok {
		return
	}
	if !f.active {
		f.active = true
		f.char = ch
		f.length = n
		f.openLine = strings.TrimRight(line, " \t")
		f.closeLine = strings.Repeat(string(ch), n)
		return
	}
	if ch == f.char && n >= f.length && info == "" {
		f.active = false
		f.char = 0
		f.length = 0
		f.openLine = ""
		f.closeLine = ""
	}
}

// splitTraQMessage splits text into chunks of at most maxRunes runes while keeping fenced code blocks valid.
func splitTraQMessage(text string, maxRunes int) []string {
	if maxRunes <= 0 {
		maxRunes = traqMaxMsgRunes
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

	for _, line := range lines {
		nextFence := fence
		nextFence.advance(line)
		closeReserve := 0
		if nextFence.active {
			closeReserve = 1 + utf8.RuneCountInString(nextFence.closeLine)
		}
		sep := 0
		if curRunes > 0 {
			sep = 1
		}
		lineRunes := utf8.RuneCountInString(line)

		if curRunes > 0 && curRunes+sep+lineRunes+closeReserve > maxRunes {
			flush()
			sep = 0
			if curRunes > 0 {
				sep = 1
			}
		}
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
