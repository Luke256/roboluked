package core

import (
	"context"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"roboluked/internal/db"
)

const (
	DefaultChannelContextMaxEntries      = 20
	DefaultChannelContextMaxContentRunes = 300
)

// ChannelContextEntry stores an observed channel message for short-term TTL prompt context.
type ChannelContextEntry struct {
	Source       string
	ChannelName  string
	MessageID    string
	AuthorID     string
	AuthorName   string
	IsThirdParty bool
	IsBot        bool
	Content      string
	CreatedAt    time.Time
}

// ChannelContextBuffer maintains bounded, time-windowed in-memory channel context
// shared by chat frontend adapters (Discord, traQ).
type ChannelContextBuffer struct {
	maxEntries      int
	maxContentRunes int

	mu      sync.RWMutex
	entries map[string][]ChannelContextEntry
}

// NewChannelContextBuffer constructs a ChannelContextBuffer with sensible defaults.
func NewChannelContextBuffer(maxEntries, maxContentRunes int) *ChannelContextBuffer {
	if maxEntries <= 0 {
		maxEntries = DefaultChannelContextMaxEntries
	}
	if maxContentRunes <= 0 {
		maxContentRunes = DefaultChannelContextMaxContentRunes
	}
	return &ChannelContextBuffer{
		maxEntries:      maxEntries,
		maxContentRunes: maxContentRunes,
		entries:         make(map[string][]ChannelContextEntry),
	}
}

// NormalizeChannelContextContent collapses newlines and truncates content to maxRunes.
func NormalizeChannelContextContent(s string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = DefaultChannelContextMaxContentRunes
	}
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}

func channelContextCutoff(now time.Time, maxAgeHours int) time.Time {
	if maxAgeHours <= 0 {
		maxAgeHours = 24
	}
	return now.UTC().Add(-time.Duration(maxAgeHours) * time.Hour)
}

// Record appends entry to channelID's rolling buffer, pruning expired entries and deduplicating by MessageID.
func (b *ChannelContextBuffer) Record(channelID string, entry ChannelContextEntry, now time.Time, maxAgeHours int) {
	channelID = strings.TrimSpace(channelID)
	entry.Content = NormalizeChannelContextContent(entry.Content, b.maxContentRunes)
	if channelID == "" || entry.Content == "" {
		return
	}
	nowUTC := now.UTC()
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = nowUTC
	} else {
		entry.CreatedAt = entry.CreatedAt.UTC()
	}
	cutoff := channelContextCutoff(nowUTC, maxAgeHours)

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.entries == nil {
		b.entries = make(map[string][]ChannelContextEntry)
	}

	entries := pruneExpiredChannelEntries(b.entries[channelID], cutoff)
	if entry.MessageID != "" {
		for _, existing := range entries {
			if existing.MessageID == entry.MessageID {
				b.entries[channelID] = entries
				return
			}
		}
	}
	entries = append(entries, entry)
	if len(entries) > b.maxEntries {
		entries = append([]ChannelContextEntry(nil), entries[len(entries)-b.maxEntries:]...)
	}
	b.entries[channelID] = entries
}

// Snapshot returns recent channel messages when at least one non-owner entry (third-party,
// or named external bot when includeNamedBot is true) exists within the retention window.
func (b *ChannelContextBuffer) Snapshot(channelID, excludeMessageID string, now time.Time, maxAgeHours int, includeNamedBot bool) []ChannelContextMessage {
	channelID = strings.TrimSpace(channelID)
	if channelID == "" {
		return nil
	}
	cutoff := channelContextCutoff(now.UTC(), maxAgeHours)

	b.mu.RLock()
	entries := b.entries[channelID]
	if len(entries) == 0 {
		b.mu.RUnlock()
		return nil
	}
	out := make([]ChannelContextMessage, 0, len(entries))
	hasRelevant := false
	for _, e := range entries {
		if e.CreatedAt.Before(cutoff) {
			continue
		}
		if excludeMessageID != "" && e.MessageID == excludeMessageID {
			continue
		}
		if e.IsThirdParty || (includeNamedBot && e.IsBot && strings.TrimSpace(e.AuthorName) != "") {
			hasRelevant = true
		}
		out = append(out, ChannelContextMessage{
			Source:       e.Source,
			Channel:      e.ChannelName,
			AuthorName:   e.AuthorName,
			IsThirdParty: e.IsThirdParty,
			IsBot:        e.IsBot,
			Content:      e.Content,
			CreatedAt:    e.CreatedAt,
		})
	}
	b.mu.RUnlock()
	if !hasRelevant {
		return nil
	}
	return out
}

// SnapshotAll returns recent channel messages across all channels that contain at least
// one non-owner entry (third-party, or named external bot when includeNamedBot is true)
// within the retention window, sorted deterministically by channel key and chronological order.
func (b *ChannelContextBuffer) SnapshotAll(now time.Time, maxAgeHours int, includeNamedBot bool) []ChannelContextMessage {
	cutoff := channelContextCutoff(now.UTC(), maxAgeHours)

	b.mu.RLock()
	if len(b.entries) == 0 {
		b.mu.RUnlock()
		return nil
	}
	keys := make([]string, 0, len(b.entries))
	for k := range b.entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var all []ChannelContextMessage
	for _, k := range keys {
		entries := b.entries[k]
		if len(entries) == 0 {
			continue
		}
		chMsgs := make([]ChannelContextMessage, 0, len(entries))
		hasRelevant := false
		for _, e := range entries {
			if e.CreatedAt.Before(cutoff) {
				continue
			}
			if e.IsThirdParty || (includeNamedBot && e.IsBot && strings.TrimSpace(e.AuthorName) != "") {
				hasRelevant = true
			}
			chMsgs = append(chMsgs, ChannelContextMessage{
				Source:       e.Source,
				Channel:      e.ChannelName,
				AuthorName:   e.AuthorName,
				IsThirdParty: e.IsThirdParty,
				IsBot:        e.IsBot,
				Content:      e.Content,
				CreatedAt:    e.CreatedAt,
			})
		}
		if hasRelevant {
			all = append(all, chMsgs...)
		}
	}
	b.mu.RUnlock()
	return all
}

// LookupAuthor returns the AuthorID recorded for messageID in channelID, or "" if not found.
func (b *ChannelContextBuffer) LookupAuthor(channelID, messageID string) string {
	channelID = strings.TrimSpace(channelID)
	messageID = strings.TrimSpace(messageID)
	if channelID == "" || messageID == "" {
		return ""
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	entries := b.entries[channelID]
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].MessageID == messageID {
			return entries[i].AuthorID
		}
	}
	return ""
}

func pruneExpiredChannelEntries(entries []ChannelContextEntry, cutoff time.Time) []ChannelContextEntry {
	if len(entries) == 0 {
		return entries
	}
	keepFrom := 0
	for keepFrom < len(entries) && entries[keepFrom].CreatedAt.Before(cutoff) {
		keepFrom++
	}
	if keepFrom == 0 {
		return entries
	}
	return append([]ChannelContextEntry(nil), entries[keepFrom:]...)
}

func channelContextKey(source, channelID string) string {
	return strings.TrimSpace(source) + "\x00" + strings.TrimSpace(channelID)
}

func (e *Engine) channelContextMaxAgeHours() int {
	if e != nil && e.cfg != nil && e.cfg.Bot.HistoryMaxAgeHours > 0 {
		return e.cfg.Bot.HistoryMaxAgeHours
	}
	return 24
}

func (e *Engine) ensureChannelContextBuffer() *ChannelContextBuffer {
	if e.channelContext == nil {
		e.channelContext = NewChannelContextBuffer(DefaultChannelContextMaxEntries, DefaultChannelContextMaxContentRunes)
	}
	return e.channelContext
}

// RecordChannelContext records an observed channel message (owner, bot, or third-party)
// into the bounded, TTL-expiring channel context cache (persisted to core.db when available
// so context survives restarts and can be referenced by auto jobs, and auto-purged after TTL).
func (e *Engine) RecordChannelContext(ctx context.Context, source, channelID, channelName string, entry ChannelContextEntry, now time.Time) {
	if e == nil {
		return
	}
	source = strings.TrimSpace(source)
	channelID = strings.TrimSpace(channelID)
	channelName = strings.TrimSpace(channelName)
	if source == "" || channelID == "" {
		return
	}
	entry.Content = NormalizeChannelContextContent(entry.Content, DefaultChannelContextMaxContentRunes)
	if entry.Content == "" {
		return
	}
	if now.IsZero() {
		now = e.now()
	}
	nowUTC := now.UTC()
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = nowUTC
	} else {
		entry.CreatedAt = entry.CreatedAt.UTC()
	}
	if channelName == "" && e.cfg != nil {
		channelName = e.cfg.LookupLogicalChannel(source, channelID)
	}
	entry.Source = source
	entry.ChannelName = channelName
	maxAgeHours := e.channelContextMaxAgeHours()

	if e.db != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		expiresAt := entry.CreatedAt.Add(time.Duration(maxAgeHours) * time.Hour)
		err := e.db.RecordChannelContextMessage(ctx, db.ChannelContextRecord{
			Source:       source,
			ChannelID:    channelID,
			ChannelName:  channelName,
			MessageID:    entry.MessageID,
			AuthorID:     entry.AuthorID,
			AuthorName:   entry.AuthorName,
			IsThirdParty: entry.IsThirdParty,
			IsBot:        entry.IsBot,
			Content:      entry.Content,
			CreatedAt:    entry.CreatedAt,
			ExpiresAt:    expiresAt,
		}, nowUTC, DefaultChannelContextMaxEntries)
		if err == nil {
			return
		}
		log.Printf("engine: record channel context failed (falling back to memory): %v", err)
	}
	e.ensureChannelContextBuffer().Record(channelContextKey(source, channelID), entry, nowUTC, maxAgeHours)
}

// SnapshotChannelContext returns recent cached messages for (source, channelID) when at
// least one non-owner entry (third-party, or named external bot when includeNamedBot is true)
// exists within the retention window.
func (e *Engine) SnapshotChannelContext(ctx context.Context, source, channelID, excludeMessageID string, now time.Time, includeNamedBot bool) []ChannelContextMessage {
	if e == nil {
		return nil
	}
	source = strings.TrimSpace(source)
	channelID = strings.TrimSpace(channelID)
	if source == "" || channelID == "" {
		return nil
	}
	if now.IsZero() {
		now = e.now()
	}
	nowUTC := now.UTC()
	maxAgeHours := e.channelContextMaxAgeHours()
	cutoff := channelContextCutoff(nowUTC, maxAgeHours)

	if e.db != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		if _, err := e.db.PurgeExpiredChannelContextMessages(ctx, nowUTC); err != nil {
			log.Printf("engine: purge expired channel context failed: %v", err)
		}
		recs, err := e.db.ListChannelContextMessages(ctx, source, channelID, cutoff, nowUTC, DefaultChannelContextMaxEntries)
		if err != nil {
			log.Printf("engine: list channel context failed: %v", err)
			return nil
		}
		return e.recordsToChannelContext(recs, excludeMessageID, includeNamedBot)
	}
	return e.ensureChannelContextBuffer().Snapshot(channelContextKey(source, channelID), excludeMessageID, nowUTC, maxAgeHours, includeNamedBot)
}

// LookupChannelContextAuthor returns the AuthorID recorded for messageID in (source, channelID), or "".
func (e *Engine) LookupChannelContextAuthor(ctx context.Context, source, channelID, messageID string, now time.Time) string {
	if e == nil {
		return ""
	}
	source = strings.TrimSpace(source)
	channelID = strings.TrimSpace(channelID)
	messageID = strings.TrimSpace(messageID)
	if source == "" || channelID == "" || messageID == "" {
		return ""
	}
	if now.IsZero() {
		now = e.now()
	}
	nowUTC := now.UTC()

	if e.db != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		authorID, err := e.db.LookupChannelContextAuthor(ctx, source, channelID, messageID, nowUTC)
		if err != nil {
			log.Printf("engine: lookup channel context author failed: %v", err)
			return ""
		}
		return authorID
	}
	return e.ensureChannelContextBuffer().LookupAuthor(channelContextKey(source, channelID), messageID)
}

// SnapshotActiveChannelContexts returns recent cached messages across all channels that
// contain at least one third-party or named-bot message within the retention window.
// Used by autonomous jobs (mode: "agent") so they can see recent third-party / external-bot
// channel exchanges on the same footing as interactive chat.
func (e *Engine) SnapshotActiveChannelContexts(ctx context.Context, now time.Time) []ChannelContextMessage {
	if e == nil {
		return nil
	}
	if now.IsZero() {
		now = e.now()
	}
	nowUTC := now.UTC()
	maxAgeHours := e.channelContextMaxAgeHours()
	cutoff := channelContextCutoff(nowUTC, maxAgeHours)

	if e.db != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		if _, err := e.db.PurgeExpiredChannelContextMessages(ctx, nowUTC); err != nil {
			log.Printf("engine: purge expired channel context failed: %v", err)
		}
		recs, err := e.db.ListActiveChannelContextMessages(ctx, cutoff, nowUTC)
		if err != nil {
			log.Printf("engine: list active channel contexts failed: %v", err)
			return nil
		}
		if len(recs) == 0 {
			return nil
		}
		var out []ChannelContextMessage
		for start := 0; start < len(recs); {
			end := start + 1
			for end < len(recs) && recs[end].Source == recs[start].Source && recs[end].ChannelID == recs[start].ChannelID {
				end++
			}
			group := recs[start:end]
			if len(group) > DefaultChannelContextMaxEntries {
				group = group[len(group)-DefaultChannelContextMaxEntries:]
			}
			if msgs := e.recordsToChannelContext(group, "", true); len(msgs) > 0 {
				out = append(out, msgs...)
			}
			start = end
		}
		return out
	}
	return e.ensureChannelContextBuffer().SnapshotAll(nowUTC, maxAgeHours, true)
}

func (e *Engine) recordsToChannelContext(recs []db.ChannelContextRecord, excludeMessageID string, includeNamedBot bool) []ChannelContextMessage {
	if len(recs) == 0 {
		return nil
	}
	out := make([]ChannelContextMessage, 0, len(recs))
	hasRelevant := false
	for _, r := range recs {
		if excludeMessageID != "" && r.MessageID == excludeMessageID {
			continue
		}
		if r.IsThirdParty || (includeNamedBot && r.IsBot && strings.TrimSpace(r.AuthorName) != "") {
			hasRelevant = true
		}
		chName := strings.TrimSpace(r.ChannelName)
		if chName == "" && e != nil && e.cfg != nil {
			chName = e.cfg.LookupLogicalChannel(r.Source, r.ChannelID)
		}
		out = append(out, ChannelContextMessage{
			Source:       r.Source,
			Channel:      chName,
			AuthorName:   r.AuthorName,
			IsThirdParty: r.IsThirdParty,
			IsBot:        r.IsBot,
			Content:      r.Content,
			CreatedAt:    r.CreatedAt,
		})
	}
	if !hasRelevant {
		return nil
	}
	return out
}
