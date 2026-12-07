package core

import (
	"strings"
	"sync"
	"time"
)

const (
	DefaultChannelContextMaxEntries      = 20
	DefaultChannelContextMaxContentRunes = 300
)

// ChannelContextEntry stores an observed in-memory channel message for short-term
// prompt context (never persisted to core.db).
type ChannelContextEntry struct {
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
