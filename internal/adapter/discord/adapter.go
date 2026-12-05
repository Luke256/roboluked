package discord

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"roboluked/internal/config"
	"roboluked/internal/core"
	"roboluked/internal/db"
)

const (
	approvalApprovePrefix = "approval:approve:"
	approvalRejectPrefix  = "approval:reject:"
	discordMaxMsgRunes    = 2000

	channelContextMaxEntries     = 20
	channelContextMaxContentRune = 300

	defaultTypingInterval = 8 * time.Second
)

type channelContextEntry struct {
	MessageID    string
	AuthorID     string
	AuthorName   string
	IsThirdParty bool
	IsBot        bool
	Content      string
	CreatedAt    time.Time
}

var (
	ErrDiscordTokenRequired = errors.New("DISCORD_BOT_TOKEN must not be empty when discord is enabled")
	ErrChannelNotConfigured = errors.New("discord channel is not configured")
)

// discordSession is the minimal subset of *discordgo.Session needed by Adapter,
// allowing deterministic unit testing without live Discord WebSocket connections.
type discordSession interface {
	ChannelMessageSend(channelID, content string, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelTyping(channelID string, options ...discordgo.RequestOption) error
	MessageReactionAdd(channelID, messageID, emojiID string, options ...discordgo.RequestOption) error
	InteractionRespond(interaction *discordgo.Interaction, resp *discordgo.InteractionResponse, options ...discordgo.RequestOption) error
	InteractionResponseEdit(interaction *discordgo.Interaction, newresp *discordgo.WebhookEdit, options ...discordgo.RequestOption) (*discordgo.Message, error)
	Open() error
	Close() error
}

// Adapter connects Discord (via discordgo) to the Core Engine as both an input adapter
// and a FrontendSink output adapter.
type Adapter struct {
	cfg                    *config.Config
	engine                 *core.Engine
	session                discordSession
	rawSess                *discordgo.Session
	httpClient             *http.Client
	allowAnyAttachmentHost bool
	now                    func() time.Time
	typingInterval         time.Duration

	mu                 sync.RWMutex
	botUserID          string
	latestMsgByChannel map[string]string
	channelContext     map[string][]channelContextEntry
	runCtx             context.Context
	runCancel          context.CancelFunc
}

// NewAdapter constructs a production Discord Adapter using the given bot token.
func NewAdapter(cfg *config.Config, eng *core.Engine, token string) (*Adapter, error) {
	if cfg == nil {
		return nil, errors.New("config must not be nil")
	}
	if eng == nil {
		return nil, errors.New("engine must not be nil")
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, ErrDiscordTokenRequired
	}
	dg, err := discordgo.New("Bot " + token)
	if err != nil {
		return nil, fmt.Errorf("create discord session: %w", err)
	}
	dg.Identify.Intents = discordgo.IntentsGuildMessages | discordgo.IntentsDirectMessages | discordgo.IntentsMessageContent

	a := &Adapter{
		cfg:                cfg,
		engine:             eng,
		session:            dg,
		rawSess:            dg,
		httpClient:         core.NewSafeHTTPClient(),
		now:                time.Now,
		typingInterval:     defaultTypingInterval,
		latestMsgByChannel: make(map[string]string),
		channelContext:     make(map[string][]channelContextEntry),
	}
	dg.AddHandler(func(s *discordgo.Session, r *discordgo.Ready) {
		if r != nil && r.User != nil {
			a.setBotUserID(r.User.ID)
		}
	})
	dg.AddHandler(func(s *discordgo.Session, m *discordgo.MessageCreate) {
		if m == nil || m.Message == nil {
			return
		}
		if s != nil && s.State != nil && s.State.User != nil && a.getBotUserID() == "" {
			a.setBotUserID(s.State.User.ID)
		}
		a.handleMessageCreate(m.Message)
	})
	dg.AddHandler(func(s *discordgo.Session, i *discordgo.InteractionCreate) {
		if i == nil || i.Interaction == nil {
			return
		}
		a.handleInteractionCreate(i.Interaction)
	})
	return a, nil
}

// newAdapterWithSession is used by unit tests to inject a mock discordSession.
func newAdapterWithSession(cfg *config.Config, eng *core.Engine, sess discordSession, botUserID string) *Adapter {
	ctx, cancel := context.WithCancel(context.Background())
	return &Adapter{
		cfg:                cfg,
		engine:             eng,
		session:            sess,
		httpClient:         core.NewSafeHTTPClient(),
		now:                time.Now,
		typingInterval:     defaultTypingInterval,
		botUserID:          botUserID,
		latestMsgByChannel: make(map[string]string),
		channelContext:     make(map[string][]channelContextEntry),
		runCtx:             ctx,
		runCancel:          cancel,
	}
}

func (a *Adapter) setBotUserID(id string) {
	a.mu.Lock()
	a.botUserID = id
	a.mu.Unlock()
}

func (a *Adapter) getBotUserID() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.botUserID
}

func (a *Adapter) recordLatestChannelMessage(channelID, messageID string) {
	channelID = strings.TrimSpace(channelID)
	messageID = strings.TrimSpace(messageID)
	if channelID == "" || messageID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.latestMsgByChannel == nil {
		a.latestMsgByChannel = make(map[string]string)
	}
	if cur := a.latestMsgByChannel[channelID]; cur != "" {
		if cur == messageID {
			return
		}
		if curNum, errCur := strconv.ParseUint(cur, 10, 64); errCur == nil {
			if newNum, errNew := strconv.ParseUint(messageID, 10, 64); errNew == nil && newNum <= curNum {
				return
			}
		}
	}
	a.latestMsgByChannel[channelID] = messageID
}

func (a *Adapter) currentTime() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *Adapter) channelContextCutoff(now time.Time) time.Time {
	maxAgeHours := a.cfg.Bot.HistoryMaxAgeHours
	if maxAgeHours <= 0 {
		maxAgeHours = 24
	}
	return now.UTC().Add(-time.Duration(maxAgeHours) * time.Hour)
}

func (a *Adapter) recordChannelContext(channelID string, entry channelContextEntry) {
	channelID = strings.TrimSpace(channelID)
	entry.Content = normalizeChannelContextContent(entry.Content)
	if channelID == "" || entry.Content == "" {
		return
	}
	now := a.currentTime().UTC()
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	} else {
		entry.CreatedAt = entry.CreatedAt.UTC()
	}
	cutoff := a.channelContextCutoff(now)

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.channelContext == nil {
		a.channelContext = make(map[string][]channelContextEntry)
	}

	entries := pruneExpiredContextEntries(a.channelContext[channelID], cutoff)
	if entry.MessageID != "" {
		for _, existing := range entries {
			if existing.MessageID == entry.MessageID {
				a.channelContext[channelID] = entries
				return
			}
		}
	}
	entries = append(entries, entry)
	if len(entries) > channelContextMaxEntries {
		entries = append([]channelContextEntry(nil), entries[len(entries)-channelContextMaxEntries:]...)
	}
	a.channelContext[channelID] = entries
}

// snapshotChannelContext returns recent in-memory channel messages when at least one
// third-party message is present within the retention window; otherwise returns nil so
// private/single-user channels avoid redundant prompt context.
func (a *Adapter) snapshotChannelContext(channelID, excludeMessageID string) []core.ChannelContextMessage {
	channelID = strings.TrimSpace(channelID)
	if channelID == "" {
		return nil
	}
	cutoff := a.channelContextCutoff(a.currentTime().UTC())

	a.mu.RLock()
	entries := a.channelContext[channelID]
	if len(entries) == 0 {
		a.mu.RUnlock()
		return nil
	}
	out := make([]core.ChannelContextMessage, 0, len(entries))
	hasThirdParty := false
	for _, e := range entries {
		if e.CreatedAt.Before(cutoff) {
			continue
		}
		if excludeMessageID != "" && e.MessageID == excludeMessageID {
			continue
		}
		if e.IsThirdParty {
			hasThirdParty = true
		}
		out = append(out, core.ChannelContextMessage{
			AuthorName:   e.AuthorName,
			IsThirdParty: e.IsThirdParty,
			IsBot:        e.IsBot,
			Content:      e.Content,
			CreatedAt:    e.CreatedAt,
		})
	}
	a.mu.RUnlock()
	if !hasThirdParty {
		return nil
	}
	return out
}

func (a *Adapter) lookupChannelMessageAuthor(channelID, messageID string) string {
	channelID = strings.TrimSpace(channelID)
	messageID = strings.TrimSpace(messageID)
	if channelID == "" || messageID == "" {
		return ""
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	entries := a.channelContext[channelID]
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].MessageID == messageID {
			return entries[i].AuthorID
		}
	}
	return ""
}

func pruneExpiredContextEntries(entries []channelContextEntry, cutoff time.Time) []channelContextEntry {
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
	return append([]channelContextEntry(nil), entries[keepFrom:]...)
}

func normalizeChannelContextContent(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= channelContextMaxContentRune {
		return s
	}
	return string(r[:channelContextMaxContentRune]) + "..."
}

func formatChannelContextContent(m *discordgo.Message) string {
	if m == nil {
		return ""
	}
	text := normalizeChannelContextContent(m.Content)
	if text != "" {
		return text
	}
	if len(m.Attachments) > 0 {
		return fmt.Sprintf("[添付ファイル %d件]", len(m.Attachments))
	}
	return ""
}

func discordAuthorDisplayName(m *discordgo.Message) string {
	if m == nil {
		return ""
	}
	if m.Member != nil && strings.TrimSpace(m.Member.Nick) != "" {
		return strings.TrimSpace(m.Member.Nick)
	}
	if m.Author != nil {
		if strings.TrimSpace(m.Author.GlobalName) != "" {
			return strings.TrimSpace(m.Author.GlobalName)
		}
		if strings.TrimSpace(m.Author.Username) != "" {
			return strings.TrimSpace(m.Author.Username)
		}
		if strings.TrimSpace(m.Author.ID) != "" {
			return strings.TrimSpace(m.Author.ID)
		}
	}
	return "unknown"
}

func discordMessageTime(m *discordgo.Message, fallback time.Time) time.Time {
	if m != nil && !m.Timestamp.IsZero() {
		return m.Timestamp.UTC()
	}
	return fallback.UTC()
}

func (a *Adapter) shouldReplyToMessage(channelID, messageID string) bool {
	channelID = strings.TrimSpace(channelID)
	messageID = strings.TrimSpace(messageID)
	if channelID == "" || messageID == "" {
		return false
	}
	a.mu.RLock()
	latest := a.latestMsgByChannel[channelID]
	a.mu.RUnlock()
	return latest != "" && latest != messageID
}

// sendChatResponse normalizes Discord-unsupported Markdown, splits long responses into
// <=2000-rune chunks without truncating, and sends them sequentially. The first chunk uses
// a silent (non-pinging) reply when another message arrived in the meantime.
func (a *Adapter) sendChatResponse(m *discordgo.Message, text string) error {
	return a.sendMessageChunks(m, text, true)
}

// sendInterimResponse sends a mid-turn progress message without overwriting the channel's
// latest message tracking, so the subsequent final reply still only quote-replies if another
// participant interrupted in between.
func (a *Adapter) sendInterimResponse(m *discordgo.Message, text string) error {
	return a.sendMessageChunks(m, text, false)
}

func (a *Adapter) sendMessageChunks(m *discordgo.Message, text string, updateLatest bool) error {
	chunks := prepareDiscordMessages(text)
	if len(chunks) == 0 {
		return nil
	}
	replyFirst := a.shouldReplyToMessage(m.ChannelID, m.ID)
	for i, chunk := range chunks {
		var (
			sent *discordgo.Message
			err  error
		)
		if i == 0 && replyFirst {
			sent, err = a.session.ChannelMessageSendComplex(m.ChannelID, &discordgo.MessageSend{
				Content:   chunk,
				Reference: m.SoftReference(),
				AllowedMentions: &discordgo.MessageAllowedMentions{
					Parse:       []discordgo.AllowedMentionType{},
					RepliedUser: false,
				},
			})
		} else {
			sent, err = a.session.ChannelMessageSend(m.ChannelID, chunk)
		}
		if err != nil {
			return err
		}
		if sent != nil {
			if updateLatest {
				a.recordLatestChannelMessage(m.ChannelID, sent.ID)
			}
			a.recordChannelContext(m.ChannelID, channelContextEntry{
				MessageID: sent.ID,
				AuthorID:  a.getBotUserID(),
				IsBot:     true,
				Content:   chunk,
				CreatedAt: a.currentTime().UTC(),
			})
		}
	}
	return nil
}

func (a *Adapter) runTypingLoop(ctx context.Context, channelID string, done chan struct{}) {
	defer close(done)
	interval := a.typingInterval
	if interval <= 0 {
		interval = defaultTypingInterval
	}
	if err := a.session.ChannelTyping(channelID); err != nil {
		log.Printf("discord: send typing indicator failed: %v", err)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := a.session.ChannelTyping(channelID); err != nil {
				log.Printf("discord: send typing indicator failed: %v", err)
			}
		}
	}
}

func (a *Adapter) baseContext() context.Context {
	a.mu.RLock()
	ctx := a.runCtx
	a.mu.RUnlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

// Name implements core.FrontendSink.
func (a *Adapter) Name() string { return "discord" }

// Start opens the Discord gateway connection.
func (a *Adapter) Start(ctx context.Context) error {
	a.mu.Lock()
	a.runCtx, a.runCancel = context.WithCancel(ctx)
	a.mu.Unlock()

	if err := a.session.Open(); err != nil {
		return fmt.Errorf("open discord gateway: %w", err)
	}
	if a.rawSess != nil && a.rawSess.State != nil && a.rawSess.State.User != nil {
		a.setBotUserID(a.rawSess.State.User.ID)
	}
	return nil
}

// Close closes the Discord gateway connection gracefully.
func (a *Adapter) Close() error {
	a.mu.Lock()
	cancel := a.runCancel
	a.runCancel = nil
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return a.session.Close()
}

// SendNotification implements core.FrontendSink, using Dispatcher-resolved TargetChannelID
// when provided or resolving abstract channel names via config.discord.notification_channels.
func (a *Adapter) SendNotification(_ context.Context, n core.Notification) error {
	chID := strings.TrimSpace(n.TargetChannelID)
	if chID == "" {
		var err error
		chID, err = a.resolveChannel(n.Channel, n.Priority)
		if err != nil {
			return err
		}
	}
	chunks := prepareDiscordMessages(n.Message)
	for _, chunk := range chunks {
		sent, err := a.session.ChannelMessageSend(chID, chunk)
		if err != nil {
			return err
		}
		if sent != nil {
			a.recordLatestChannelMessage(chID, sent.ID)
			a.recordChannelContext(chID, channelContextEntry{
				MessageID: sent.ID,
				AuthorID:  a.getBotUserID(),
				IsBot:     true,
				Content:   chunk,
				CreatedAt: a.currentTime().UTC(),
			})
		}
	}
	return nil
}

// SendApprovalRequest implements core.FrontendSink, posting an interactive message
// with Approve and Reject buttons, change summary, and script preview.
func (a *Adapter) SendApprovalRequest(_ context.Context, req core.ApprovalPrompt) error {
	chID := strings.TrimSpace(req.TargetChannelID)
	if chID == "" {
		chName := strings.TrimSpace(req.Channel)
		if chName == "" {
			chName = "default"
		}
		var err error
		chID, err = a.resolveChannel(chName, core.PriorityUrgent)
		if err != nil {
			return err
		}
	}
	content := formatApprovalMessage(req)

	msg := &discordgo.MessageSend{
		Content: content,
		Components: []discordgo.MessageComponent{
			discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{
					discordgo.Button{
						Label:    "承認 (Approve)",
						Style:    discordgo.SuccessButton,
						CustomID: approvalApprovePrefix + req.RequestID,
					},
					discordgo.Button{
						Label:    "却下 (Reject)",
						Style:    discordgo.DangerButton,
						CustomID: approvalRejectPrefix + req.RequestID,
					},
				},
			},
		},
	}
	sent, err := a.session.ChannelMessageSendComplex(chID, msg)
	if err == nil && sent != nil {
		a.recordLatestChannelMessage(chID, sent.ID)
		a.recordChannelContext(chID, channelContextEntry{
			MessageID: sent.ID,
			AuthorID:  a.getBotUserID(),
			IsBot:     true,
			Content:   content,
			CreatedAt: a.currentTime().UTC(),
		})
	}
	return err
}

func (a *Adapter) resolveChannel(abstractChannel, priority string) (string, error) {
	if targets, ok := a.cfg.ResolveChannelTargets(abstractChannel, priority); ok {
		for _, t := range targets {
			if t.Frontend == "discord" && t.ChannelID != "" {
				return t.ChannelID, nil
			}
		}
	}
	for _, fallbackName := range []string{a.cfg.DefaultNotificationChannel(), a.cfg.UrgentNotificationChannel()} {
		if targets, ok := a.cfg.ResolveChannelTargets(fallbackName, priority); ok {
			for _, t := range targets {
				if t.Frontend == "discord" && t.ChannelID != "" {
					return t.ChannelID, nil
				}
			}
		}
	}
	return "", fmt.Errorf("%w: %q", ErrChannelNotConfigured, strings.TrimSpace(abstractChannel))
}

func (a *Adapter) handleMessageCreate(m *discordgo.Message) {
	if m == nil || m.Author == nil {
		return
	}
	allowedChannel := a.isAllowedChannel(m.ChannelID)
	if allowedChannel {
		a.recordLatestChannelMessage(m.ChannelID, m.ID)
	}
	// Ignore all bot messages (including self) to prevent feedback loops.
	if m.Author.Bot {
		return
	}
	botID := a.getBotUserID()
	if botID != "" && m.Author.ID == botID {
		return
	}
	if !allowedChannel {
		return
	}
	// Users outside allowed_user_ids are treated as third-party participants:
	// never trigger commands, LLM calls, or DB writes, but keep recent messages
	// in memory per channel so ambient chat avoids interrupting their conversations.
	if !a.isAllowedUser(m.Author.ID) {
		if ctxContent := formatChannelContextContent(m); ctxContent != "" {
			a.recordChannelContext(m.ChannelID, channelContextEntry{
				MessageID:    m.ID,
				AuthorID:     m.Author.ID,
				AuthorName:   discordAuthorDisplayName(m),
				IsThirdParty: true,
				Content:      ctxContent,
				CreatedAt:    discordMessageTime(m, a.currentTime()),
			})
		}
		return
	}

	content := strings.TrimSpace(m.Content)
	if content == "" && len(m.Attachments) == 0 {
		return
	}

	isMention := isBotMentioned(m, botID)
	cleaned := stripBotMention(content, botID)
	isAlwaysRespond := a.isAlwaysRespondChannel(m.ChannelID)
	if isAlwaysRespond && !isMention && a.isDirectedAtOtherUser(m, botID) {
		isAlwaysRespond = false
	}

	channelCtx := a.snapshotChannelContext(m.ChannelID, m.ID)
	if !core.IsCommand(cleaned) {
		if ctxContent := formatChannelContextContent(m); ctxContent != "" {
			a.recordChannelContext(m.ChannelID, channelContextEntry{
				MessageID:    m.ID,
				AuthorID:     m.Author.ID,
				AuthorName:   discordAuthorDisplayName(m),
				IsThirdParty: false,
				Content:      ctxContent,
				CreatedAt:    discordMessageTime(m, a.currentTime()),
			})
		}
	}

	ctx := a.baseContext()
	var incomingAtts []core.IncomingAttachment
	if len(m.Attachments) > 0 {
		incomingAtts = a.downloadMessageAttachments(ctx, m.Attachments)
	}

	var (
		typingMu     sync.Mutex
		typingCancel context.CancelFunc
		typingDone   chan struct{}
	)
	startTyping := func() {
		typingMu.Lock()
		if typingCancel != nil {
			typingMu.Unlock()
			return
		}
		tCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		typingCancel = cancel
		typingDone = done
		typingMu.Unlock()

		go a.runTypingLoop(tCtx, m.ChannelID, done)
	}
	pulseTypingIfActive := func() {
		typingMu.Lock()
		active := typingCancel != nil
		typingMu.Unlock()
		if active {
			if err := a.session.ChannelTyping(m.ChannelID); err != nil {
				log.Printf("discord: send typing indicator failed: %v", err)
			}
		}
	}
	stopTyping := func() {
		typingMu.Lock()
		cancel := typingCancel
		done := typingDone
		typingCancel = nil
		typingDone = nil
		typingMu.Unlock()
		if cancel != nil {
			cancel()
			<-done
		}
	}
	defer stopTyping()

	reply, err := a.engine.HandleIncomingMessage(ctx, core.IncomingMessage{
		Source:         "discord",
		Channel:        a.cfg.LookupLogicalChannel("discord", m.ChannelID),
		Content:        cleaned,
		Attachments:    incomingAtts,
		Addressed:      isMention,
		AlwaysRespond:  isAlwaysRespond,
		ChannelContext: channelCtx,
		OnWorking:      startTyping,
		OnInterimMessage: func(text string) {
			if sendErr := a.sendInterimResponse(m, text); sendErr != nil {
				log.Printf("discord: send interim response failed: %v", sendErr)
				return
			}
			// Sending a message clears Discord's client-side typing indicator;
			// refresh immediately if typing is already active.
			pulseTypingIfActive()
		},
	})
	stopTyping()
	if err != nil {
		log.Printf("discord: HandleIncomingMessage failed: %v", err)
		if isMention || core.MatchesBotName(cleaned, a.cfg.Bot.Names) || core.IsCommand(cleaned) {
			if sendErr := a.sendChatResponse(m, fmt.Sprintf("エラーが発生しました: %v", err)); sendErr != nil {
				log.Printf("discord: send error response failed: %v", sendErr)
			}
		}
		return
	}

	switch reply.Action {
	case core.ReplyActionReply:
		if strings.TrimSpace(reply.Text) != "" {
			if err := a.sendChatResponse(m, reply.Text); err != nil {
				log.Printf("discord: send reply failed: %v", err)
			}
		}
	case core.ReplyActionReact:
		emoji := strings.TrimSpace(reply.Reaction)
		if emoji == "" {
			emoji = "👍"
		}
		if err := a.session.MessageReactionAdd(m.ChannelID, m.ID, emoji); err != nil {
			log.Printf("discord: add reaction %q failed: %v", emoji, err)
		}
	case core.ReplyActionSilent:
		// Intentionally do nothing.
	}
}

func (a *Adapter) handleInteractionCreate(i *discordgo.Interaction) {
	if i == nil || i.Type != discordgo.InteractionMessageComponent {
		return
	}
	userID := interactionUserID(i)
	if !a.isAllowedUser(userID) || (i.ChannelID != "" && !a.isAllowedApprovalChannel(i.ChannelID)) {
		return
	}

	data := i.MessageComponentData()
	customID := data.CustomID
	isApprove := strings.HasPrefix(customID, approvalApprovePrefix)
	isReject := strings.HasPrefix(customID, approvalRejectPrefix)
	if !isApprove && !isReject {
		return
	}

	// Acknowledge Discord immediately (within the 3s callback window) before running DB/file I/O.
	if err := a.session.InteractionRespond(i, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredMessageUpdate,
	}); err != nil {
		log.Printf("discord: deferred interaction ack failed: %v", err)
		return
	}

	actor := interactionActor(i)
	ctx := a.baseContext()

	var (
		msg          string
		clearButtons bool
	)
	if isApprove {
		reqID := strings.TrimPrefix(customID, approvalApprovePrefix)
		res, err := a.engine.ApproveRequest(ctx, reqID, actor)
		if err != nil {
			switch {
			case errors.Is(err, db.ErrApprovalNotPending):
				msg = fmt.Sprintf("承認リクエスト `%s` はすでに処理済みです。", reqID)
				clearButtons = true
			case errors.Is(err, core.ErrDraftChanged):
				msg = fmt.Sprintf("承認リクエスト `%s` はドラフトが後から変更されたため昇格できませんでした。再度承認を依頼してください。", reqID)
				clearButtons = false
			default:
				msg = fmt.Sprintf("承認リクエスト `%s` の昇格に失敗しました（再試行できます）: %v", reqID, err)
				clearButtons = false
			}
		} else {
			kindLabel := "ジョブ"
			if res.Kind == "tool" {
				kindLabel = "ツール"
			}
			if strings.TrimSpace(res.Name) != "" {
				msg = fmt.Sprintf("承認完了 (`%s`): %s `%s` (%s) を本番へ昇格しました。", reqID, kindLabel, res.ID, res.Name)
			} else {
				msg = fmt.Sprintf("承認完了 (`%s`): %s `%s` を本番へ昇格しました。", reqID, kindLabel, res.ID)
			}
			clearButtons = true
		}
	} else {
		reqID := strings.TrimPrefix(customID, approvalRejectPrefix)
		approval, err := a.engine.Reject(ctx, reqID, actor)
		if err != nil {
			if errors.Is(err, db.ErrApprovalNotPending) {
				msg = fmt.Sprintf("承認リクエスト `%s` はすでに処理済みです。", reqID)
				clearButtons = true
			} else {
				msg = fmt.Sprintf("承認リクエスト `%s` の却下に失敗しました（再試行できます）: %v", reqID, err)
				clearButtons = false
			}
		} else {
			kindLabel := "ジョブ"
			targetID := approval.JobID
			if toolID, isTool := core.ParseToolApprovalTarget(approval.JobID); isTool {
				kindLabel = "ツール"
				targetID = toolID
			}
			msg = fmt.Sprintf("却下完了 (`%s`): %s `%s` の変更案を却下しました。", reqID, kindLabel, targetID)
			clearButtons = true
		}
	}

	a.editApprovalResponse(i, msg, clearButtons)
}

func (a *Adapter) editApprovalResponse(i *discordgo.Interaction, content string, clearButtons bool) {
	clamped := clampDiscordText(content)
	edit := &discordgo.WebhookEdit{
		Content: &clamped,
	}
	if clearButtons {
		empty := []discordgo.MessageComponent{}
		edit.Components = &empty
	}
	if _, err := a.session.InteractionResponseEdit(i, edit); err != nil {
		log.Printf("discord: interaction response edit failed: %v", err)
	}
}

func (a *Adapter) isAllowedUser(userID string) bool {
	if len(a.cfg.Discord.AllowedUserIDs) == 0 {
		return true
	}
	if userID == "" {
		return false
	}
	for _, id := range a.cfg.Discord.AllowedUserIDs {
		if strings.TrimSpace(id) == userID {
			return true
		}
	}
	return false
}

func (a *Adapter) isAllowedChannel(channelID string) bool {
	if channelID == "" {
		return false
	}
	if a.isAlwaysRespondChannel(channelID) || a.cfg.IsFrontendListenChannel("discord", channelID) {
		return true
	}
	if a.cfg.HasAnyFrontendChannel("discord") {
		return false
	}
	return true
}

func (a *Adapter) isAllowedApprovalChannel(channelID string) bool {
	return a.isAllowedChannel(channelID) || a.isNotificationChannel(channelID)
}

func (a *Adapter) isNotificationChannel(channelID string) bool {
	if channelID == "" {
		return false
	}
	return a.cfg.IsFrontendTargetChannel("discord", channelID)
}

func (a *Adapter) isAlwaysRespondChannel(channelID string) bool {
	if channelID == "" {
		return false
	}
	return a.cfg.IsFrontendAlwaysRespondChannel("discord", channelID)
}

func interactionUserID(i *discordgo.Interaction) string {
	if i == nil {
		return ""
	}
	if i.Member != nil && i.Member.User != nil {
		return i.Member.User.ID
	}
	if i.User != nil {
		return i.User.ID
	}
	return ""
}

func isBotMentioned(m *discordgo.Message, botID string) bool {
	if botID == "" {
		return false
	}
	for _, u := range m.Mentions {
		if u != nil && u.ID == botID {
			return true
		}
	}
	return strings.Contains(m.Content, "<@"+botID+">") || strings.Contains(m.Content, "<@!"+botID+">")
}

// isDirectedAtOtherUser reports whether m is explicitly aimed at another Discord user
// (via a Discord reply to someone else's message or an @mention of another user)
// without mentioning this bot.
func (a *Adapter) isDirectedAtOtherUser(m *discordgo.Message, botID string) bool {
	if m == nil || m.Author == nil || isBotMentioned(m, botID) {
		return false
	}

	// 1. Reply to another user's message (excluding forwarded messages and self/bot replies).
	isForward := m.MessageReference != nil && m.MessageReference.Type != discordgo.MessageReferenceTypeDefault
	if !isForward {
		var refAuthorID string
		if m.ReferencedMessage != nil && m.ReferencedMessage.Author != nil {
			refAuthorID = strings.TrimSpace(m.ReferencedMessage.Author.ID)
		} else if m.MessageReference != nil && strings.TrimSpace(m.MessageReference.MessageID) != "" {
			refCh := strings.TrimSpace(m.MessageReference.ChannelID)
			if refCh == "" || refCh == m.ChannelID {
				refAuthorID = a.lookupChannelMessageAuthor(m.ChannelID, m.MessageReference.MessageID)
			}
		}
		if refAuthorID != "" && refAuthorID != m.Author.ID && (botID == "" || refAuthorID != botID) {
			return true
		}
	}

	// 2. Explicit @mention of another user in Mentions slice or raw content.
	for _, u := range m.Mentions {
		if u == nil {
			continue
		}
		uid := strings.TrimSpace(u.ID)
		if uid != "" && uid != m.Author.ID && (botID == "" || uid != botID) {
			return true
		}
	}
	for _, uid := range extractRawUserMentions(m.Content) {
		if uid != m.Author.ID && (botID == "" || uid != botID) {
			return true
		}
	}
	return false
}

// extractRawUserMentions extracts Discord user IDs from "<@123>" / "<@!123>" tokens in content.
func extractRawUserMentions(content string) []string {
	var ids []string
	for i := 0; i < len(content); i++ {
		if content[i] != '<' || i+2 >= len(content) || content[i+1] != '@' {
			continue
		}
		j := i + 2
		if j < len(content) && content[j] == '!' {
			j++
		}
		start := j
		for j < len(content) && content[j] >= '0' && content[j] <= '9' {
			j++
		}
		if j > start && j < len(content) && content[j] == '>' {
			ids = append(ids, content[start:j])
			i = j
		}
	}
	return ids
}

func stripBotMention(content, botID string) string {
	if botID == "" {
		return content
	}
	s := strings.ReplaceAll(content, "<@!"+botID+">", "")
	s = strings.ReplaceAll(s, "<@"+botID+">", "")
	return strings.TrimSpace(s)
}

func interactionActor(i *discordgo.Interaction) string {
	if i.Member != nil && i.Member.User != nil {
		return "discord:" + i.Member.User.ID
	}
	if i.User != nil {
		return "discord:" + i.User.ID
	}
	return "discord"
}

func clampDiscordText(s string) string {
	r := []rune(s)
	if len(r) <= discordMaxMsgRunes {
		return s
	}
	return string(r[:discordMaxMsgRunes-3]) + "..."
}

func formatApprovalMessage(req core.ApprovalPrompt) string {
	var b strings.Builder
	kindLabel := "ジョブ"
	targetID := req.JobID
	if toolID, isTool := core.ParseToolApprovalTarget(req.JobID); isTool {
		kindLabel = "ツール"
		targetID = toolID
	}
	fmt.Fprintf(&b, "**承認リクエスト** (`%s`)\n%s: `%s`\n概要: %s", req.RequestID, kindLabel, targetID, req.Summary)
	cs := core.ExtractDraftChangeSummary(req.Payload)
	if cs != nil {
		actionLabel := "新規作成"
		if cs.Action == "update" {
			actionLabel = "既存更新"
		}
		fmt.Fprintf(&b, "\n種別: %s", actionLabel)
		if len(cs.ChangedFiles) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(cs.ChangedFiles, ", "))
		}
		for _, ch := range cs.Changes {
			fmt.Fprintf(&b, "\n- %s", ch)
		}
	}

	header := clampDiscordText(b.String())
	if cs == nil || strings.TrimSpace(cs.ScriptPreview) == "" {
		return header
	}

	headerRunes := len([]rune(header))
	const (
		codePrefix    = "\n```python\n"
		codeSuffix    = "\n```"
		truncNote     = "\n# ... (省略)"
		minCodeBudget = 40
	)
	overhead := len([]rune(codePrefix)) + len([]rune(codeSuffix))
	remaining := discordMaxMsgRunes - headerRunes - overhead
	if remaining < minCodeBudget {
		return header
	}

	safeCode := strings.ReplaceAll(cs.ScriptPreview, "```", "`\u200b``")
	codeRunes := []rune(safeCode)
	truncated := cs.ScriptTruncated
	truncNoteLen := len([]rune(truncNote))
	if len(codeRunes) > remaining {
		truncated = true
		cut := remaining - truncNoteLen
		if cut < 1 {
			cut = 1
		}
		codeRunes = codeRunes[:cut]
	} else if truncated && len(codeRunes)+truncNoteLen > remaining {
		cut := remaining - truncNoteLen
		if cut < 1 {
			cut = 1
		}
		codeRunes = codeRunes[:cut]
	}

	var out strings.Builder
	out.WriteString(header)
	out.WriteString(codePrefix)
	out.WriteString(strings.TrimRight(string(codeRunes), "\r\n"))
	if truncated {
		out.WriteString(truncNote)
	}
	out.WriteString(codeSuffix)
	return out.String()
}

func (a *Adapter) downloadMessageAttachments(ctx context.Context, atts []*discordgo.MessageAttachment) []core.IncomingAttachment {
	if len(atts) == 0 {
		return nil
	}
	maxPerMsg := a.cfg.Attachments.MaxPerMessage
	if maxPerMsg <= 0 {
		maxPerMsg = 5
	}
	maxBytes := a.cfg.Attachments.MaxFileSizeBytes
	if maxBytes <= 0 {
		maxBytes = 25 << 20
	}
	am := a.engine.Attachments()
	client := a.httpClient
	if client == nil {
		client = core.NewSafeHTTPClient()
	}

	out := make([]core.IncomingAttachment, 0, len(atts))
	for i, att := range atts {
		if att == nil {
			continue
		}
		name := strings.TrimSpace(att.Filename)
		if name == "" {
			name = "attachment.bin"
		}
		size := int64(att.Size)
		if i >= maxPerMsg {
			out = append(out, core.IncomingAttachment{
				Filename:   name,
				SizeBytes:  size,
				SkipReason: fmt.Sprintf("1メッセージ上限(%d件)超過のため未保存", maxPerMsg),
			})
			continue
		}
		if am == nil {
			out = append(out, core.IncomingAttachment{
				Filename:   name,
				SizeBytes:  size,
				SkipReason: "添付キャッシュ未構成のため未保存",
			})
			continue
		}
		if size > maxBytes {
			out = append(out, core.IncomingAttachment{
				Filename:   name,
				SizeBytes:  size,
				SkipReason: "サイズ上限超過のため未保存",
			})
			continue
		}

		rawURL := strings.TrimSpace(att.URL)
		if rawURL == "" {
			rawURL = strings.TrimSpace(att.ProxyURL)
		}
		if !a.isAllowedAttachmentURL(rawURL) {
			log.Printf("discord: blocked attachment download URL %q", rawURL)
			out = append(out, core.IncomingAttachment{
				Filename:   name,
				SizeBytes:  size,
				SkipReason: "許可されていないURLのため未保存",
			})
			continue
		}

		dlCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			cancel()
			log.Printf("discord: build attachment request for %q failed: %v", name, err)
			out = append(out, core.IncomingAttachment{
				Filename:   name,
				SizeBytes:  size,
				SkipReason: "ダウンロード失敗のため未保存",
			})
			continue
		}
		req.Header.Set("User-Agent", "roboluked/1.0")

		resp, err := client.Do(req)
		if err != nil {
			cancel()
			log.Printf("discord: download attachment %q failed: %v", name, err)
			out = append(out, core.IncomingAttachment{
				Filename:   name,
				SizeBytes:  size,
				SkipReason: "ダウンロード失敗のため未保存",
			})
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			cancel()
			log.Printf("discord: download attachment %q returned status %d", name, resp.StatusCode)
			out = append(out, core.IncomingAttachment{
				Filename:   name,
				SizeBytes:  size,
				SkipReason: fmt.Sprintf("HTTP %d のため未保存", resp.StatusCode),
			})
			continue
		}

		ct := strings.TrimSpace(att.ContentType)
		if ct == "" {
			ct = strings.TrimSpace(resp.Header.Get("Content-Type"))
		}
		rec, saveErr := am.SaveFromReader(dlCtx, "discord", name, ct, resp.Body, size)
		_ = resp.Body.Close()
		cancel()
		if saveErr != nil {
			reason := "保存失敗のため未保存"
			if errors.Is(saveErr, core.ErrAttachmentTooLarge) {
				reason = "サイズ上限超過のため未保存"
			}
			log.Printf("discord: save attachment %q failed: %v", name, saveErr)
			out = append(out, core.IncomingAttachment{
				Filename:   name,
				SizeBytes:  size,
				SkipReason: reason,
			})
			continue
		}

		out = append(out, core.IncomingAttachment{
			ID:          rec.ID,
			Filename:    rec.Filename,
			ContentType: rec.ContentType,
			SizeBytes:   rec.SizeBytes,
		})
	}
	return out
}

func (a *Adapter) isAllowedAttachmentURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	if a.allowAnyAttachmentHost {
		return scheme == "http" || scheme == "https"
	}
	if scheme != "https" {
		return false
	}
	switch host {
	case "cdn.discordapp.com", "media.discordapp.net", "attachments.discordapp.net":
		return true
	default:
		return false
	}
}
