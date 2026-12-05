package discord

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"roboluked/internal/config"
	"roboluked/internal/core"
)

func TestFormatDiscordMarkdownHeadingsRulesTablesAndCodeProtection(t *testing.T) {
	input := strings.Join([]string{
		"# H1 見出し",
		"### H3 見出し",
		"#### ② ローカルや Docker でサクッと実行",
		"##### **すでに太字の見出し**",
		"---",
		"| 案 | **メリット** (強み) | デメリット |",
		"| :--- | :---: | ---: |",
		"| **A案**<br>（手動構成） | 安い<br />シンプル | 手動 |",
		"| B案 | 自動 | 少し高い |",
		"",
		"| 項目 | 値 |",
		"| --- | --- |",
		"| ポート | 8787 |",
		"",
		"```markdown",
		"#### コードブロック内は変換しない",
		"---",
		"| a | b |",
		"| --- | --- |",
		"| 1 | 2 |",
		"```",
	}, "\n")

	got := formatDiscordMarkdown(input)

	// H1/H3 stay intact.
	if !strings.Contains(got, "# H1 見出し") || !strings.Contains(got, "### H3 見出し") {
		t.Errorf("H1/H3 headings must remain unchanged:\n%s", got)
	}
	// H4/H5 become bold without double-bolding.
	if !strings.Contains(got, "**② ローカルや Docker でサクッと実行**") {
		t.Errorf("H4 heading was not converted to bold:\n%s", got)
	}
	if !strings.Contains(got, "**すでに太字の見出し**") || strings.Contains(got, "****") {
		t.Errorf("already-bold H5 heading produced malformed bold:\n%s", got)
	}
	// Tables become readable bullets with <br> cleaned and no broken nested bold.
	if !strings.Contains(got, "- **A案 （手動構成）** — メリット (強み): 安い シンプル / デメリット: 手動") {
		t.Errorf("3-column table conversion mismatch:\n%s", got)
	}
	if strings.Contains(got, "<br") || strings.Contains(got, "****") {
		t.Errorf("raw <br> or nested bold leaked into formatted output:\n%s", got)
	}
	if !strings.Contains(got, "- **ポート**: 8787") {
		t.Errorf("2-column table conversion mismatch:\n%s", got)
	}
	// Code block contents stay untouched.
	codeStart := strings.Index(got, "```markdown")
	if codeStart < 0 {
		t.Fatalf("code block disappeared:\n%s", got)
	}
	outside := got[:codeStart]
	inside := got[codeStart:]
	if strings.Contains(outside, "#### ") || strings.Contains(outside, "\n---\n") || strings.Contains(outside, "| :--- |") {
		t.Errorf("unsupported markdown leaked outside code block:\n%s", outside)
	}
	for _, preserved := range []string{"#### コードブロック内は変換しない", "---", "| a | b |"} {
		if !strings.Contains(inside, preserved) {
			t.Errorf("code block content %q was modified:\n%s", preserved, inside)
		}
	}
}

func TestSplitDiscordMessagePreservesCodeFencesAndLengthLimit(t *testing.T) {
	// 1. Splitting inside a long fenced code block closes and reopens the fence cleanly.
	var b strings.Builder
	b.WriteString("説明文です。\n```bash\n")
	for i := 0; i < 20; i++ {
		b.WriteString("echo \"line number with some text to exceed chunk limit\"\n")
	}
	b.WriteString("```\n締めの文章です。")

	chunks := splitDiscordMessage(b.String(), 220)
	if len(chunks) < 3 {
		t.Fatalf("expected >= 3 chunks, got %d: %#v", len(chunks), chunks)
	}
	for i, ch := range chunks {
		if n := utf8.RuneCountInString(ch); n > 220 {
			t.Errorf("chunk[%d] exceeds maxRunes (%d > 220):\n%s", i, n, ch)
		}
		// Every chunk must have balanced ``` fence markers (even count).
		if cnt := strings.Count(ch, "```"); cnt%2 != 0 {
			t.Errorf("chunk[%d] has unbalanced code fences (count=%d):\n%s", i, cnt, ch)
		}
		if strings.Contains(ch, "```bash\n```") {
			t.Errorf("chunk[%d] emitted an empty code block:\n%s", i, ch)
		}
	}
	if !strings.Contains(chunks[len(chunks)-1], "締めの文章です。") {
		t.Errorf("final text was lost after splitting: %q", chunks[len(chunks)-1])
	}

	// 2. A code block that fits within maxRunes on its own is NEVER split mid-block:
	// the preceding prose flushes first so the entire code block stays intact in the next chunk.
	proseAndBlock := strings.Repeat("あ", 70) + "\n```bash\necho \"first line\"\necho \"second line\"\necho \"third line\"\n```"
	chunks2 := splitDiscordMessage(proseAndBlock, 100)
	if len(chunks2) != 2 {
		t.Fatalf("whole-block preservation split chunks = %d, want 2: %#v", len(chunks2), chunks2)
	}
	if strings.Contains(chunks2[0], "```") {
		t.Errorf("chunk[0] should flush before code block:\n%s", chunks2[0])
	}
	if !strings.HasPrefix(chunks2[1], "```bash\n") || !strings.HasSuffix(chunks2[1], "\n```") || !strings.Contains(chunks2[1], "third line") {
		t.Errorf("chunk[1] should contain the complete unbroken code block:\n%s", chunks2[1])
	}

	// 3. Single unbroken line exceeding maxRunes splits cleanly without truncation.
	longLine := strings.Repeat("漢", 250)
	chunks3 := splitDiscordMessage(longLine, 100)
	if len(chunks3) != 3 {
		t.Fatalf("longLine chunks = %d, want 3", len(chunks3))
	}
	if strings.Join(chunks3, "") != longLine {
		t.Errorf("rejoined longLine does not match original (len=%d)", utf8.RuneCountInString(strings.Join(chunks3, "")))
	}
}

func TestAdapterSplitsLongChatReplyAndNotification(t *testing.T) {
	cfg := config.Default()
	cfg.Discord.Enabled = true
	cfg.Channels = map[string]config.ChannelConfig{
		"default": {Frontend: "discord", ChannelID: "ch-default", Listen: true},
		"urgent":  {Frontend: "discord", ChannelID: "ch-default", Listen: true},
	}
	sess := &fakeDiscordSession{}
	adapter := newAdapterWithSession(cfg, nil, sess, "bot-1")

	longReply := "#### セクション見出し\n" + strings.Repeat("あいうえおかきくけこ\n", 260) // ~2860 runes
	msg := &discordgo.Message{
		ID:        "m-100",
		ChannelID: "ch-default",
		Author:    &discordgo.User{ID: "owner-1", Username: "Luke"},
		Content:   "詳しく教えて",
	}
	// Simulate another message arriving before reply so chunk 0 uses soft reply and chunk 1 uses plain send.
	adapter.recordLatestChannelMessage("ch-default", "m-101")

	if err := adapter.sendChatResponse(msg, longReply); err != nil {
		t.Fatalf("sendChatResponse: %v", err)
	}
	if len(sess.sent) != 2 {
		t.Fatalf("expected 2 sent chunks, got %d", len(sess.sent))
	}
	if sess.sent[0].replyTo != "m-100" || sess.sent[1].replyTo != "" {
		t.Errorf("expected replyTo on chunk 0 only, got chunk0=%q chunk1=%q", sess.sent[0].replyTo, sess.sent[1].replyTo)
	}
	if !strings.HasPrefix(sess.sent[0].content, "**セクション見出し**") {
		t.Errorf("expected H4 heading formatted to bold in chunk 0, got: %q", sess.sent[0].content[:40])
	}
	for i, s := range sess.sent {
		if n := utf8.RuneCountInString(s.content); n > discordMaxMsgRunes {
			t.Errorf("chunk[%d] exceeded Discord 2000-rune limit: %d", i, n)
		}
	}

	// SendNotification also formats and splits long notifications without truncating.
	sess2 := &fakeDiscordSession{}
	adapter2 := newAdapterWithSession(cfg, nil, sess2, "bot-1")
	if err := adapter2.SendNotification(context.Background(), core.Notification{
		Channel:  "default",
		Priority: core.PriorityUrgent,
		Message:  longReply,
	}); err != nil {
		t.Fatalf("SendNotification: %v", err)
	}
	if len(sess2.sent) != 2 {
		t.Fatalf("notification chunks = %d, want 2", len(sess2.sent))
	}
}
