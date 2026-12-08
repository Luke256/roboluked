package core

import (
	"context"
	"fmt"
	"strings"
	"time"

	"roboluked/internal/db"
	"roboluked/internal/llm"
)

const (
	defaultChatSessionTTL      = 5 * time.Minute
	defaultChatSessionMaxTurns = 10
)

type chatCacheSession struct {
	sysPrompt            string
	model                string
	messages             []llm.Message
	turnCount            int
	lastTurnStartedAt    time.Time
	lastUsedAt           time.Time
	lastExcludeMessageID int64
	lastUserPrompt       string
	lastReplyText        string
	lastChannelCtx       []ChannelContextMessage
}

func (a *Agent) chatSessionTTL() time.Duration {
	if a.cfg == nil {
		return defaultChatSessionTTL
	}
	if a.cfg.Bot.ChatSessionTTLMinutes <= 0 {
		return 0
	}
	return time.Duration(a.cfg.Bot.ChatSessionTTLMinutes) * time.Minute
}

func (a *Agent) chatSessionMaxTurns() int {
	if a.cfg == nil {
		return defaultChatSessionMaxTurns
	}
	return a.cfg.Bot.ChatSessionMaxTurns
}

func (a *Agent) chatSessionKey(ctx context.Context, mode string) string {
	origin := TurnOriginFromContext(ctx)
	return fmt.Sprintf("%s\x00%s\x00%s", origin.Source, origin.Channel, mode)
}

func (a *Agent) takeChatSession(key, sysPrompt, model string, now time.Time) *chatCacheSession {
	ttl := a.chatSessionTTL()
	maxTurns := a.chatSessionMaxTurns()
	a.chatSessionsMu.Lock()
	defer a.chatSessionsMu.Unlock()
	if a.chatSessions == nil {
		return nil
	}
	sess, ok := a.chatSessions[key]
	if !ok {
		return nil
	}
	delete(a.chatSessions, key)
	if ttl <= 0 || maxTurns <= 1 {
		return nil
	}
	age := now.Sub(sess.lastUsedAt)
	if age < 0 || age > ttl || sess.turnCount >= maxTurns {
		return nil
	}
	if sess.sysPrompt != sysPrompt || sess.model != model || len(sess.messages) == 0 {
		return nil
	}
	return sess
}

func (a *Agent) saveChatSession(key string, sess *chatCacheSession) {
	if sess == nil {
		return
	}
	ttl := a.chatSessionTTL()
	maxTurns := a.chatSessionMaxTurns()
	if ttl <= 0 || maxTurns <= 1 {
		return
	}
	a.chatSessionsMu.Lock()
	defer a.chatSessionsMu.Unlock()
	if a.chatSessions == nil {
		a.chatSessions = make(map[string]*chatCacheSession)
	}
	now := sess.lastUsedAt
	for k, existing := range a.chatSessions {
		if now.Sub(existing.lastUsedAt) > ttl {
			delete(a.chatSessions, k)
		}
	}
	a.chatSessions[key] = sess
}

func (a *Agent) clearChatSession(key string) {
	a.chatSessionsMu.Lock()
	defer a.chatSessionsMu.Unlock()
	delete(a.chatSessions, key)
}

// buildContinuationTurnUserMessage builds a lightweight delta user message appended
// as a new Content element after an immutable multi-turn chatCacheSession prefix so
// Gemini implicit caching can reuse prior contents[0..k] across consecutive turns.
func (a *Agent) buildContinuationTurnUserMessage(
	ctx context.Context,
	mode string,
	excludeMessageID int64,
	channelContext []ChannelContextMessage,
	userPrompt string,
	sess *chatCacheSession,
) (string, error) {
	now := a.now()
	origin := TurnOriginFromContext(ctx)
	var b strings.Builder

	fmt.Fprintf(&b, "[継続ターン #%d]\n", sess.turnCount+1)
	if mode == "ambient_chat" {
		b.WriteString("[常時反応チャンネル / メンション無し]\n")
	}

	deltaCtx := deltaChannelContext(sess, channelContext)
	hasNonSelfDeltaCtx := false
	for _, cm := range deltaCtx {
		if cm.IsThirdParty || (cm.IsBot && strings.TrimSpace(cm.AuthorName) != "") {
			hasNonSelfDeltaCtx = true
			break
		}
	}
	if !hasNonSelfDeltaCtx {
		deltaCtx = nil
	}

	if a.db != nil {
		limit := a.cfg.Bot.HistoryLimit
		if limit <= 0 {
			limit = 30
		}
		since := sess.lastTurnStartedAt
		var (
			msgs      []db.Message
			otherMsgs []db.Message
			err       error
		)
		if origin.Source != "" {
			primarySources := []string{origin.Source, "job", "reminder"}
			msgs, err = a.db.ListRecentMessagesForSources(ctx, db.DefaultSessionID, primarySources, limit+2, &since)
			if err != nil {
				return "", fmt.Errorf("load continuation recent messages: %w", err)
			}
			crossLimit := a.cfg.Bot.CrossFrontendHistoryLimit
			if crossLimit > 0 {
				otherMsgs, err = a.db.ListRecentMessagesExcludingSources(ctx, db.DefaultSessionID, primarySources, crossLimit, &since)
				if err != nil {
					return "", fmt.Errorf("load continuation cross-frontend messages: %w", err)
				}
			}
		} else {
			msgs, err = a.db.ListRecentMessages(ctx, db.DefaultSessionID, limit+2, &since)
			if err != nil {
				return "", fmt.Errorf("load continuation recent messages: %w", err)
			}
		}

		// Filter to messages strictly after the previous turn (excluding its own saved assistant reply).
		skippedPrevReply := false
		deltaPrimary := make([]db.Message, 0, len(msgs))
		for _, m := range msgs {
			if excludeMessageID > 0 && m.ID == excludeMessageID {
				continue
			}
			if sess.lastExcludeMessageID > 0 && m.ID <= sess.lastExcludeMessageID {
				continue
			}
			if !skippedPrevReply && sess.lastReplyText != "" && m.Role == "assistant" &&
				(origin.Source == "" || m.Source == origin.Source) && m.Content == sess.lastReplyText {
				skippedPrevReply = true
				continue
			}
			deltaPrimary = append(deltaPrimary, m)
		}
		deltaPrimary = filterTimelineDuplicatedByChannelContext(deltaPrimary, origin.Source, deltaCtx)

		deltaOther := make([]db.Message, 0, len(otherMsgs))
		for _, m := range otherMsgs {
			if excludeMessageID > 0 && m.ID == excludeMessageID {
				continue
			}
			if sess.lastExcludeMessageID > 0 && m.ID <= sess.lastExcludeMessageID {
				continue
			}
			if !m.CreatedAt.After(sess.lastTurnStartedAt) {
				continue
			}
			deltaOther = append(deltaOther, m)
		}

		if len(deltaOther) > 0 {
			writeSectionHeading(&b, "## 他フロントエンドの新着ログ（参考）")
			for _, m := range deltaOther {
				writeTimelineEntryWithMaxRunes(&b, m, a.loc, true, crossFrontendMaxContentRunes)
			}
		}
		if len(deltaPrimary) > 0 {
			writeSectionHeading(&b, "## 前回以降のタイムライン (messages)")
			includeSource := origin.Source == ""
			for _, m := range deltaPrimary {
				writeTimelineEntry(&b, m, a.loc, includeSource)
			}
		}
	}

	if len(deltaCtx) > 0 {
		writeChannelContextSection(&b, "## このチャンネルの新着ログ（第三者・他ボットの発言を含む）", deltaCtx, a.loc, false)
	}

	writeSectionHeading(&b, "## 今回の入力")
	fmt.Fprintf(&b, "現在時刻: %s (%s)\n\n", now.In(a.loc).Format(time.RFC3339), a.cfg.Timezone)
	b.WriteString(userPrompt)
	return b.String(), nil
}

func deltaChannelContext(sess *chatCacheSession, current []ChannelContextMessage) []ChannelContextMessage {
	if len(current) == 0 {
		return nil
	}
	cutIdx := -1
	if len(sess.lastChannelCtx) > 0 {
		lastPrev := sess.lastChannelCtx[len(sess.lastChannelCtx)-1]
		lastPrevNorm := collapseSingleLine(lastPrev.Content)
		for i, cm := range current {
			if cm.IsThirdParty == lastPrev.IsThirdParty &&
				cm.IsBot == lastPrev.IsBot &&
				cm.AuthorName == lastPrev.AuthorName &&
				cm.CreatedAt.Equal(lastPrev.CreatedAt) &&
				collapseSingleLine(cm.Content) == lastPrevNorm {
				cutIdx = i
			}
		}
	}
	prevUserNorm := collapseSingleLine(sess.lastUserPrompt)
	prevReplyNorm := collapseSingleLine(sess.lastReplyText)
	for i, cm := range current {
		if cm.IsThirdParty {
			continue
		}
		cmNorm := collapseSingleLine(cm.Content)
		if !cm.IsBot && prevUserNorm != "" {
			if diff := cm.CreatedAt.Sub(sess.lastTurnStartedAt); diff >= -2*time.Minute && diff <= 2*time.Minute {
				if cmNorm == prevUserNorm || (strings.HasSuffix(cmNorm, "...") && strings.HasPrefix(prevUserNorm, strings.TrimSuffix(cmNorm, "..."))) {
					if i > cutIdx {
						cutIdx = i
					}
				}
			}
		}
		if cm.IsBot && strings.TrimSpace(cm.AuthorName) == "" && prevReplyNorm != "" {
			if diff := cm.CreatedAt.Sub(sess.lastTurnStartedAt); diff >= -2*time.Second && diff <= 5*time.Minute {
				if cmNorm == prevReplyNorm || (strings.HasSuffix(cmNorm, "...") && strings.HasPrefix(prevReplyNorm, strings.TrimSuffix(cmNorm, "..."))) {
					if i > cutIdx {
						cutIdx = i
					}
				}
			}
		}
	}
	if cutIdx >= 0 {
		if cutIdx+1 >= len(current) {
			return nil
		}
		return current[cutIdx+1:]
	}
	// Fallback when channelContext rotated past the previous turn.
	out := make([]ChannelContextMessage, 0, len(current))
	for _, cm := range current {
		if cm.CreatedAt.After(sess.lastTurnStartedAt) {
			out = append(out, cm)
		}
	}
	return out
}
