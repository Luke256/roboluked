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
)

var (
	ErrDiscordTokenRequired = errors.New("DISCORD_BOT_TOKEN must not be empty when discord is enabled")
	ErrChannelNotConfigured = errors.New("discord channel is not configured")
)

// discordSession is the minimal subset of *discordgo.Session needed by Adapter,
// allowing deterministic unit testing without live Discord WebSocket connections.
type discordSession interface {
	ChannelMessageSend(channelID, content string, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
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

	mu                 sync.RWMutex
	botUserID          string
	latestMsgByChannel map[string]string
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
		latestMsgByChannel: make(map[string]string),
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
		botUserID:          botUserID,
		latestMsgByChannel: make(map[string]string),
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

// sendChatResponse sends a plain channel message when m is still the latest
// message in its channel, or falls back to a silent (non-pinging) reply when
// another message has arrived in the meantime.
func (a *Adapter) sendChatResponse(m *discordgo.Message, text string) error {
	clamped := clampDiscordText(text)
	var (
		sent *discordgo.Message
		err  error
	)
	if a.shouldReplyToMessage(m.ChannelID, m.ID) {
		sent, err = a.session.ChannelMessageSendComplex(m.ChannelID, &discordgo.MessageSend{
			Content:   clamped,
			Reference: m.SoftReference(),
			AllowedMentions: &discordgo.MessageAllowedMentions{
				Parse:       []discordgo.AllowedMentionType{},
				RepliedUser: false,
			},
		})
	} else {
		sent, err = a.session.ChannelMessageSend(m.ChannelID, clamped)
	}
	if err != nil {
		return err
	}
	if sent != nil {
		a.recordLatestChannelMessage(m.ChannelID, sent.ID)
	}
	return nil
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

// SendNotification implements core.FrontendSink, resolving abstract channel names
// ("default", "urgent", etc.) via config.discord.notification_channels.
func (a *Adapter) SendNotification(_ context.Context, n core.Notification) error {
	chID, err := a.resolveChannel(n.Channel, n.Priority)
	if err != nil {
		return err
	}
	sent, err := a.session.ChannelMessageSend(chID, clampDiscordText(n.Message))
	if err == nil && sent != nil {
		a.recordLatestChannelMessage(chID, sent.ID)
	}
	return err
}

// SendApprovalRequest implements core.FrontendSink, posting an interactive message
// with Approve and Reject buttons, change summary, and script preview.
func (a *Adapter) SendApprovalRequest(_ context.Context, req core.ApprovalPrompt) error {
	chID, err := a.resolveChannel("default", core.PriorityUrgent)
	if err != nil {
		return err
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
	}
	return err
}

func (a *Adapter) resolveChannel(abstractChannel, priority string) (string, error) {
	ch := strings.TrimSpace(abstractChannel)
	if ch == "" {
		if priority == core.PriorityUrgent {
			ch = "urgent"
		} else {
			ch = "default"
		}
	}
	if id := strings.TrimSpace(a.cfg.Discord.NotificationChannels[ch]); id != "" {
		return id, nil
	}
	if id := strings.TrimSpace(a.cfg.Discord.NotificationChannels["default"]); id != "" {
		return id, nil
	}
	if id := strings.TrimSpace(a.cfg.Discord.NotificationChannels["urgent"]); id != "" {
		return id, nil
	}
	return "", fmt.Errorf("%w: %q", ErrChannelNotConfigured, ch)
}

func (a *Adapter) handleMessageCreate(m *discordgo.Message) {
	if m == nil || m.Author == nil {
		return
	}
	if a.isAllowedChannel(m.ChannelID) {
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
	// Enforce configured user/channel allowlists before recording or processing anything.
	if !a.isAllowedUser(m.Author.ID) || !a.isAllowedChannel(m.ChannelID) {
		return
	}

	content := strings.TrimSpace(m.Content)
	if content == "" && len(m.Attachments) == 0 {
		return
	}

	isMention := isBotMentioned(m, botID)
	cleaned := stripBotMention(content, botID)
	isAlwaysRespond := a.isAlwaysRespondChannel(m.ChannelID)

	ctx := a.baseContext()
	var incomingAtts []core.IncomingAttachment
	if len(m.Attachments) > 0 {
		incomingAtts = a.downloadMessageAttachments(ctx, m.Attachments)
	}

	reply, err := a.engine.HandleIncomingMessage(ctx, core.IncomingMessage{
		Source:        "discord",
		Content:       cleaned,
		Attachments:   incomingAtts,
		Addressed:     isMention,
		AlwaysRespond: isAlwaysRespond,
	})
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
	if len(a.cfg.Discord.AllowedChannelIDs) == 0 {
		return true
	}
	if channelID == "" {
		return false
	}
	if a.isAlwaysRespondChannel(channelID) {
		return true
	}
	for _, id := range a.cfg.Discord.AllowedChannelIDs {
		if strings.TrimSpace(id) == channelID {
			return true
		}
	}
	return false
}

func (a *Adapter) isAllowedApprovalChannel(channelID string) bool {
	return a.isAllowedChannel(channelID) || a.isNotificationChannel(channelID)
}

func (a *Adapter) isNotificationChannel(channelID string) bool {
	if channelID == "" {
		return false
	}
	for _, id := range a.cfg.Discord.NotificationChannels {
		if strings.TrimSpace(id) == channelID {
			return true
		}
	}
	return false
}

func (a *Adapter) isAlwaysRespondChannel(channelID string) bool {
	if channelID == "" {
		return false
	}
	for _, id := range a.cfg.Discord.AlwaysRespondChannelIDs {
		if strings.TrimSpace(id) == channelID {
			return true
		}
	}
	return false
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
