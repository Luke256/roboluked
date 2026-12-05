package markov

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// Engine integrates the separate messages.db store, kagome tokenizer, 2-gram Markov generator,
// and per-channel posting time distribution tracker ported from traQRoboLuke.
type Engine struct {
	store     *SQLiteStore
	tokenizer Tokenizer
	generator *Generator
	tracker   *TimeTracker
	maxTokens int
}

// Open initializes the production Markov Engine backed by messagesDBPath (separate from core.db).
func Open(messagesDBPath, userDictPath string, maxTokens int) (*Engine, error) {
	store, err := OpenSQLiteStore(messagesDBPath)
	if err != nil {
		return nil, err
	}
	tok, err := NewKagomeTokenizer(userDictPath)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	eng, err := NewWithDeps(store, tok, maxTokens)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	return eng, nil
}

// NewWithDeps constructs a Markov Engine with injectable store and tokenizer (used in unit tests).
func NewWithDeps(store *SQLiteStore, tok Tokenizer, maxTokens int) (*Engine, error) {
	if tok == nil {
		return nil, errors.New("markov tokenizer must not be nil")
	}
	if maxTokens < 2 {
		maxTokens = 50
	}
	gen, err := NewGenerator(2)
	if err != nil {
		return nil, err
	}
	tracker, err := NewTimeTracker(store)
	if err != nil {
		return nil, err
	}
	if store != nil {
		msgs, err := store.GetAllMessages()
		if err != nil {
			return nil, fmt.Errorf("load markov corpus: %w", err)
		}
		for _, m := range msgs {
			tokens := tok.Tokenize(m.Content)
			gen.AddSequences(tokens)
		}
		log.Printf("traq/markov: loaded %d messages into Markov generator", len(msgs))
	}
	return &Engine{
		store:     store,
		tokenizer: tok,
		generator: gen,
		tracker:   tracker,
		maxTokens: maxTokens,
	}, nil
}

// Close releases the underlying messages.db handle.
func (e *Engine) Close() error {
	if e == nil || e.store == nil {
		return nil
	}
	return e.store.Close()
}

// RecordMessageTime records a channel message timestamp for random posting schedule estimation.
func (e *Engine) RecordMessageTime(messageID, channelID string, createdAt time.Time) error {
	if e == nil || e.tracker == nil {
		return nil
	}
	return e.tracker.Record(messageID, channelID, createdAt)
}

// AccumulateMessage persists an owner utterance to messages.db and updates the Markov chain,
// skipping utterances containing mentions (@) or URLs (https://) just like traQRoboLuke.
func (e *Engine) AccumulateMessage(messageID, plainText string) error {
	if e == nil {
		return nil
	}
	if strings.Contains(plainText, "@") || strings.Contains(plainText, "https://") {
		return nil
	}
	tokens := e.tokenizer.Tokenize(plainText)
	if len(tokens) == 0 {
		return nil
	}
	if e.store != nil {
		if err := e.store.AddMessage(messageID, plainText); err != nil {
			return err
		}
	}
	e.generator.AddSequences(tokens)
	return nil
}

// UpdateMessage updates an owner utterance in messages.db when edited on traQ.
func (e *Engine) UpdateMessage(messageID, plainText string) error {
	if e == nil || e.store == nil {
		return nil
	}
	if strings.Contains(plainText, "@") || strings.Contains(plainText, "https://") {
		return nil
	}
	return e.store.UpdateMessage(messageID, plainText)
}

// GenerateMessage generates a single Markov chain utterance.
func (e *Engine) GenerateMessage() (string, error) {
	if e == nil || e.generator == nil {
		return "", errors.New("markov generator is not initialized")
	}
	msg, err := e.generator.Generate(e.maxTokens)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(msg) == "" {
		return "", errors.New("generated markov message is empty")
	}
	return msg, nil
}

// NextRandomPostTime samples the next posting timestamp for channelID after now.
func (e *Engine) NextRandomPostTime(channelID string, now time.Time) time.Time {
	if e == nil || e.tracker == nil {
		return now.Add(time.Hour)
	}
	return e.tracker.Next(channelID, now)
}

// BuildHealthCheck builds traQRoboLuke's classic health check report for the owner's "にゃ" trigger.
func (e *Engine) BuildHealthCheck(channelID string, now time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.FixedZone("JST", 9*60*60)
	}
	var sb strings.Builder
	sb.WriteString("### :@BOT_roboluke: ヘルスチェック\n")
	sb.WriteString("#### :jikan-nya: 時刻生成\n")
	sb.WriteString("現在時刻: ")
	sb.WriteString(now.In(loc).Format("2006-01-02 15:04:05 MST"))
	sb.WriteString("\n送信時刻: \n```\n")
	for range 10 {
		t := e.NextRandomPostTime(channelID, now)
		sb.WriteString(t.In(loc).Format("2006-01-02 15:04:05 MST"))
		sb.WriteByte('\n')
	}
	sb.WriteString("```\n")
	sb.WriteString("#### :kyapi-nya: メッセージ生成\n")

	msg, err := e.GenerateMessage()
	sb.WriteString("```\n")
	sb.WriteString(msg)
	sb.WriteString("\n```\n")
	if err != nil {
		sb.WriteString("エラー: ")
		sb.WriteString(err.Error())
		sb.WriteByte('\n')
	}
	return sb.String()
}
