package markov

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type stubTokenizer struct{}

func (stubTokenizer) Tokenize(text string) []Token {
	text = preRemoveCitation(text)
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return nil
	}
	out := make([]Token, 0, len(fields)+2)
	out = append(out, Token{Surface: "<BOS>", Class: "BOS_EOS"})
	for _, f := range fields {
		out = append(out, Token{Surface: f, Class: "WORD"})
	}
	out = append(out, Token{Surface: "<EOS>", Class: "BOS_EOS"})
	out = postRemoveCodeBlocks(out)
	out = postEndInLink(out)
	out = postRemoveBlank(out)
	return out
}

func TestSQLiteStoreAndMarkovEngine(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store, err := OpenSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLiteStore: %v", err)
	}
	defer store.Close()

	eng, err := NewWithDeps(store, stubTokenizer{}, 30)
	if err != nil {
		t.Fatalf("NewWithDeps: %v", err)
	}

	// Mentions and URLs are skipped, matching traQRoboLuke.
	if err := eng.AccumulateMessage("m-skip-1", "@user hello"); err != nil {
		t.Fatalf("AccumulateMessage skip mention: %v", err)
	}
	if err := eng.AccumulateMessage("m-skip-2", "see https://example.com"); err != nil {
		t.Fatalf("AccumulateMessage skip url: %v", err)
	}

	// Valid owner utterance is stored and generates deterministically.
	if err := eng.AccumulateMessage("m-1", "今日 は 晴れ です"); err != nil {
		t.Fatalf("AccumulateMessage m-1: %v", err)
	}
	if err := eng.UpdateMessage("m-1", "今日 は 快晴 です"); err != nil {
		t.Fatalf("UpdateMessage m-1: %v", err)
	}

	msgs, err := store.GetAllMessages()
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].ID != "m-1" || msgs[0].Content != "今日 は 快晴 です" {
		t.Fatalf("unexpected stored messages: %+v", msgs)
	}

	gen, err := eng.GenerateMessage()
	if err != nil {
		t.Fatalf("GenerateMessage: %v", err)
	}
	if gen != "今日は晴れです" {
		t.Fatalf("GenerateMessage() = %q, want 今日は晴れです", gen)
	}

	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	if err := eng.RecordMessageTime("mt-1", "ch-1", now.Add(-2*time.Hour)); err != nil {
		t.Fatalf("RecordMessageTime: %v", err)
	}
	next := eng.NextRandomPostTime("ch-1", now)
	if !next.After(now) {
		t.Fatalf("NextRandomPostTime(%v) = %v, want strictly after now", now, next)
	}

	hc := eng.BuildHealthCheck("ch-1", now, time.FixedZone("JST", 9*60*60))
	if !strings.Contains(hc, "ヘルスチェック") || !strings.Contains(hc, "時刻生成") || !strings.Contains(hc, "メッセージ生成") {
		t.Fatalf("unexpected health check output:\n%s", hc)
	}
}
