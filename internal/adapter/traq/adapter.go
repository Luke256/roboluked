package traq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"os"
	"strings"
	"sync"
	"time"

	traqapi "github.com/traPtitech/go-traq"
	traqwsbot "github.com/traPtitech/traq-ws-bot"
	"github.com/traPtitech/traq-ws-bot/payload"

	"roboluked/internal/adapter/traq/markov"
	"roboluked/internal/config"
	"roboluked/internal/core"
)

const (
	channelContextMaxEntries     = 20
	channelContextMaxContentRune = 300
	markovBotContextName         = "roboluke_markov"
)

var (
	ErrTraQTokenRequired    = errors.New("TRAQ_BOT_ACCESS_TOKEN must not be empty when traq is enabled")
	ErrChannelNotConfigured = errors.New("traq channel is not configured")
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

type traqFileMeta struct {
	ID   string
	Name string
	Mime string
	Size int64
}

type traqStamp struct {
	ID   string
	Name string
}

// traqClient abstracts the subset of go-traq REST calls used by Adapter for deterministic testing.
type traqClient interface {
	GetMe(ctx context.Context) (userID string, name string, err error)
	PostMessage(ctx context.Context, channelID, content string) (messageID string, err error)
	AddMessageStamp(ctx context.Context, messageID, stampID string) error
	GetStamps(ctx context.Context) ([]traqStamp, error)
	GetFileMeta(ctx context.Context, fileID string) (traqFileMeta, error)
	DownloadFile(ctx context.Context, fileID string) (io.ReadCloser, error)
}

type liveTraQClient struct {
	api *traqapi.APIClient
}

func (c *liveTraQClient) GetMe(ctx context.Context) (string, string, error) {
	me, _, err := c.api.MeAPI.GetMe(ctx).Execute()
	if err != nil {
		return "", "", err
	}
	if me == nil {
		return "", "", errors.New("traq GetMe returned nil")
	}
	return me.Id, me.Name, nil
}

func (c *liveTraQClient) PostMessage(ctx context.Context, channelID, content string) (string, error) {
	embed := true
	msg, _, err := c.api.MessageAPI.
		PostMessage(ctx, channelID).
		PostMessageRequest(traqapi.PostMessageRequest{
			Content: content,
			Embed:   &embed,
		}).
		Execute()
	if err != nil {
		return "", err
	}
	if msg == nil {
		return "", nil
	}
	return msg.Id, nil
}

func (c *liveTraQClient) AddMessageStamp(ctx context.Context, messageID, stampID string) error {
	_, err := c.api.MessageAPI.AddMessageStamp(ctx, messageID, stampID).Execute()
	return err
}

func (c *liveTraQClient) GetStamps(ctx context.Context) ([]traqStamp, error) {
	stamps, _, err := c.api.StampAPI.GetStamps(ctx).Execute()
	if err != nil {
		return nil, err
	}
	out := make([]traqStamp, 0, len(stamps))
	for _, s := range stamps {
		out = append(out, traqStamp{ID: s.Id, Name: s.Name})
	}
	return out, nil
}

func (c *liveTraQClient) GetFileMeta(ctx context.Context, fileID string) (traqFileMeta, error) {
	info, _, err := c.api.FileAPI.GetFileMeta(ctx, fileID).Execute()
	if err != nil {
		return traqFileMeta{}, err
	}
	if info == nil {
		return traqFileMeta{}, errors.New("traq GetFileMeta returned nil")
	}
	return traqFileMeta{
		ID:   info.Id,
		Name: info.Name,
		Mime: info.Mime,
		Size: info.Size,
	}, nil
}

type tempFileReadCloser struct {
	f *os.File
}

func (t *tempFileReadCloser) Read(p []byte) (int, error) { return t.f.Read(p) }
func (t *tempFileReadCloser) Close() error {
	name := t.f.Name()
	err := t.f.Close()
	if name != "" {
		_ = os.Remove(name)
	}
	return err
}

func (c *liveTraQClient) DownloadFile(ctx context.Context, fileID string) (io.ReadCloser, error) {
	f, _, err := c.api.FileAPI.GetFile(ctx, fileID).Execute()
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, errors.New("traq GetFile returned nil")
	}
	return &tempFileReadCloser{f: f}, nil
}

// Adapter connects traQ (via traq-ws-bot + go-traq) to the Core Engine as both an input adapter
// and a FrontendSink, while optionally hosting the integrated Markov RoboLuke behaviors.
type Adapter struct {
	cfg      *config.Config
	engine   *core.Engine
	bot      *traqwsbot.Bot
	client   traqClient
	markov   *markov.Engine
	httpBase string
	loc      *time.Location
	now      func() time.Time
	randIntn func(n int) int

	callingDelay time.Duration

	mu                 sync.RWMutex
	botUserID          string
	botUserName        string
	stampsByName       map[string]string // lower(name) -> stamp UUID
	latestMsgByChannel map[string]string
	channelContext     map[string][]channelContextEntry
	runCtx             context.Context
	runCancel          context.CancelFunc
	wg                 sync.WaitGroup
}

// NewAdapter constructs a production traQ Adapter using the given BOT access token.
func NewAdapter(cfg *config.Config, eng *core.Engine, accessToken string) (*Adapter, error) {
	if cfg == nil {
		return nil, errors.New("config must not be nil")
	}
	if eng == nil {
		return nil, errors.New("engine must not be nil")
	}
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, ErrTraQTokenRequired
	}
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return nil, fmt.Errorf("load timezone %q: %w", cfg.Timezone, err)
	}

	wsOrigin := wsOriginFromOrigin(cfg.TraQ.Origin)
	bot, err := traqwsbot.NewBot(&traqwsbot.Options{
		AccessToken: accessToken,
		Origin:      wsOrigin,
	})
	if err != nil {
		return nil, fmt.Errorf("create traq websocket bot: %w", err)
	}

	var markovEng *markov.Engine
	if cfg.TraQ.Markov.Enabled {
		markovEng, err = markov.Open(cfg.TraQ.Markov.MessagesDBPath, cfg.TraQ.Markov.UserDictPath, cfg.TraQ.Markov.MaxTokens)
		if err != nil {
			return nil, fmt.Errorf("init traq markov engine: %w", err)
		}
	}

	a := &Adapter{
		cfg:                cfg,
		engine:             eng,
		bot:                bot,
		client:             &liveTraQClient{api: bot.API()},
		markov:             markovEng,
		httpBase:           httpBaseFromOrigin(cfg.TraQ.Origin),
		loc:                loc,
		now:                time.Now,
		randIntn:           rand.Intn,
		callingDelay:       1 * time.Second,
		stampsByName:       make(map[string]string),
		latestMsgByChannel: make(map[string]string),
		channelContext:     make(map[string][]channelContextEntry),
	}

	bot.OnMessageCreated(func(p *payload.MessageCreated) {
		if p == nil {
			return
		}
		a.handleMessageCreated(p.Message, false)
	})
	bot.OnDirectMessageCreated(func(p *payload.DirectMessageCreated) {
		if p == nil {
			return
		}
		a.handleMessageCreated(p.Message, true)
	})
	bot.OnMessageUpdated(func(p *payload.MessageUpdated) {
		if p == nil {
			return
		}
		a.handleMessageUpdated(p.Message)
	})
	bot.OnStampCreated(func(p *payload.StampCreated) {
		if p == nil || p.ID == "" || p.Name == "" {
			return
		}
		a.cacheStamp(p.Name, p.ID)
	})
	bot.OnError(func(msg string) {
		log.Printf("traq: websocket error: %s", msg)
	})

	return a, nil
}

// newAdapterWithClient is used by unit tests to inject a mock traqClient and optional Markov engine.
func newAdapterWithClient(cfg *config.Config, eng *core.Engine, client traqClient, markovEng *markov.Engine, botUserID string) *Adapter {
	ctx, cancel := context.WithCancel(context.Background())
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		loc = time.UTC
	}
	return &Adapter{
		cfg:                cfg,
		engine:             eng,
		client:             client,
		markov:             markovEng,
		httpBase:           httpBaseFromOrigin(cfg.TraQ.Origin),
		loc:                loc,
		now:                time.Now,
		randIntn:           rand.Intn,
		callingDelay:       0,
		botUserID:          botUserID,
		stampsByName:       make(map[string]string),
		latestMsgByChannel: make(map[string]string),
		channelContext:     make(map[string][]channelContextEntry),
		runCtx:             ctx,
		runCancel:          cancel,
	}
}

// Name implements core.FrontendSink.
func (a *Adapter) Name() string { return "traq" }

// Start connects to traQ, refreshes bot identity and stamps, posts the optional startup greeting,
// and begins listening for WebSocket events until ctx is cancelled.
func (a *Adapter) Start(ctx context.Context) error {
	a.mu.Lock()
	a.runCtx, a.runCancel = context.WithCancel(ctx)
	runCtx := a.runCtx
	a.mu.Unlock()

	if a.client != nil {
		initCtx, cancel := context.WithTimeout(runCtx, 15*time.Second)
		if id, name, err := a.client.GetMe(initCtx); err != nil {
			log.Printf("traq: GetMe failed (continuing): %v", err)
		} else {
			a.mu.Lock()
			a.botUserID = id
			a.botUserName = name
			a.mu.Unlock()
		}
		if stamps, err := a.client.GetStamps(initCtx); err != nil {
			log.Printf("traq: GetStamps failed (continuing): %v", err)
		} else {
			a.mu.Lock()
			for _, s := range stamps {
				a.stampsByName[strings.ToLower(strings.TrimSpace(s.Name))] = s.ID
			}
			a.mu.Unlock()
		}
		cancel()

		if ch := strings.TrimSpace(a.cfg.TraQ.StartupChannelID); ch != "" {
			if greeting := strings.TrimSpace(a.cfg.TraQ.StartupMessage); greeting != "" {
				postCtx, pCancel := context.WithTimeout(runCtx, 10*time.Second)
				if _, err := a.client.PostMessage(postCtx, ch, greeting); err != nil {
					log.Printf("traq: failed to send startup message: %v", err)
				}
				pCancel()
			}
		}
	}

	if a.bot != nil {
		go func() {
			if err := a.bot.Start(); err != nil && runCtx.Err() == nil {
				log.Printf("traq: websocket bot exited: %v", err)
			}
		}()
	}
	return nil
}

// Close cancels background timers, sends the optional shutdown message, and closes the Markov DB.
func (a *Adapter) Close() error {
	a.mu.Lock()
	cancel := a.runCancel
	a.runCancel = nil
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	a.wg.Wait()

	var errs []error
	if a.client != nil {
		if ch := strings.TrimSpace(a.cfg.TraQ.StartupChannelID); ch != "" {
			if farewell := strings.TrimSpace(a.cfg.TraQ.ShutdownMessage); farewell != "" {
				postCtx, pCancel := context.WithTimeout(context.Background(), 5*time.Second)
				if _, err := a.client.PostMessage(postCtx, ch, farewell); err != nil {
					errs = append(errs, fmt.Errorf("send traq shutdown message: %w", err))
				}
				pCancel()
			}
		}
	}
	if a.markov != nil {
		if err := a.markov.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close traq markov db: %w", err))
		}
	}
	return errors.Join(errs...)
}

// SendNotification implements core.FrontendSink.
func (a *Adapter) SendNotification(ctx context.Context, n core.Notification) error {
	chID := strings.TrimSpace(n.TargetChannelID)
	if chID == "" {
		chID = strings.TrimSpace(a.cfg.TraQ.StartupChannelID)
	}
	if chID == "" {
		return fmt.Errorf("%w: %q", ErrChannelNotConfigured, n.Channel)
	}
	chunks := splitTraQMessage(n.Message, traqMaxMsgRunes)
	for _, chunk := range chunks {
		msgID, err := a.client.PostMessage(ctx, chID, chunk)
		if err != nil {
			return err
		}
		a.recordBotPost(chID, msgID, chunk, true)
	}
	return nil
}

// SendApprovalRequest implements core.FrontendSink.
// When traQ is explicitly configured as an approval channel target, posts the summary and script preview.
func (a *Adapter) SendApprovalRequest(ctx context.Context, req core.ApprovalPrompt) error {
	chID := strings.TrimSpace(req.TargetChannelID)
	if chID == "" {
		chID = strings.TrimSpace(a.cfg.TraQ.StartupChannelID)
	}
	if chID == "" {
		return fmt.Errorf("%w: %q", ErrChannelNotConfigured, req.Channel)
	}
	content := formatApprovalMessage(req)
	chunks := splitTraQMessage(content, traqMaxMsgRunes)
	for _, chunk := range chunks {
		msgID, err := a.client.PostMessage(ctx, chID, chunk)
		if err != nil {
			return err
		}
		a.recordBotPost(chID, msgID, chunk, true)
	}
	return nil
}

func (a *Adapter) handleMessageCreated(m payload.Message, isDM bool) {
	if m.ChannelID == "" {
		return
	}
	a.recordLatestChannelMessage(m.ChannelID, m.ID)

	// Ignore all bot messages (including self) to prevent feedback loops.
	if m.User.Bot {
		return
	}
	botID := a.getBotUserID()
	if botID != "" && m.User.ID == botID {
		return
	}

	// Observation layer: always record message time and accumulate owner utterances into messages.db.
	if a.markov != nil {
		ts := m.CreatedAt
		if ts.IsZero() {
			ts = a.currentTime()
		}
		if err := a.markov.RecordMessageTime(m.ID, m.ChannelID, ts); err != nil {
			log.Printf("traq: record message time failed: %v", err)
		}
		if a.isMarkovOwner(m.User.ID) {
			plain := m.PlainText
			if strings.TrimSpace(plain) == "" {
				plain = m.Text
			}
			if err := a.markov.AccumulateMessage(m.ID, plain); err != nil {
				log.Printf("traq: accumulate markov message failed: %v", err)
			}
		}
	}

	isOwner := a.isAllowedUser(m.User.ID)
	channelCtx := a.snapshotChannelContext(m.ChannelID, m.ID)
	if ctxContent := normalizeChannelContextContent(msgPlainTextOrText(m)); ctxContent != "" {
		a.recordChannelContext(m.ChannelID, channelContextEntry{
			MessageID:    m.ID,
			AuthorID:     m.User.ID,
			AuthorName:   traqAuthorDisplayName(m.User),
			IsThirdParty: !isOwner,
			Content:      ctxContent,
			CreatedAt:    messageTimeOrFallback(m.CreatedAt, a.currentTime()),
		})
	}

	// Non-owner (third-party traP members): never invoke Core/LLM or write to core.db;
	// run legacy Markov RoboLuke behaviors only.
	if !isOwner {
		a.runLegacyMarkovBehaviors(m)
		return
	}

	// Owner message: traQ controls channel scope via joined channels (and AllowDirectMessages for DMs).
	inAllowedChannel := !isDM || a.cfg.TraQ.AllowDirectMessages
	logicalChannel := a.cfg.LookupLogicalChannel("traq", m.ChannelID)

	rawText := strings.TrimSpace(m.Text)
	if rawText == "" {
		rawText = strings.TrimSpace(m.PlainText)
	}
	if rawText == "" {
		return
	}

	isCommand := core.IsCommand(rawText)
	isLLMTrigger := a.matchesLLMTrigger(m, botID, isDM)

	if inAllowedChannel && (isCommand || isLLMTrigger) {
		a.handleOwnerCoreTurn(m, logicalChannel, rawText, channelCtx)
		return
	}

	// Non-triggered owner message: silently persist into core.db (0 LLM calls),
	// and preserve legacy traQRoboLuke behaviors ("にゃ" -> healthcheck, random markov, etc.).
	if inAllowedChannel {
		contentToStore := strings.TrimSpace(m.PlainText)
		if contentToStore == "" {
			contentToStore = rawText
		}
		if _, err := a.engine.RecordUserMessage(a.baseContext(), "traq", logicalChannel, contentToStore); err != nil {
			log.Printf("traq: record owner message failed: %v", err)
		}
	}
	a.runLegacyMarkovBehaviors(m)
}

func (a *Adapter) handleOwnerCoreTurn(m payload.Message, logicalChannel, rawText string, channelCtx []core.ChannelContextMessage) {
	ctx := a.baseContext()
	atts := a.downloadMessageFiles(ctx, rawText)
	content := formatTraQEmbeds(rawText)

	reply, err := a.engine.HandleIncomingMessage(ctx, core.IncomingMessage{
		Source:         "traq",
		Channel:        logicalChannel,
		Content:        content,
		Attachments:    atts,
		Addressed:      true,
		ChannelContext: channelCtx,
		OnInterimMessage: func(text string) {
			if sendErr := a.sendChatResponse(ctx, m, text, false); sendErr != nil {
				log.Printf("traq: send interim message failed: %v", sendErr)
			}
		},
	})
	if err != nil {
		log.Printf("traq: HandleIncomingMessage failed: %v", err)
		if sendErr := a.sendChatResponse(ctx, m, fmt.Sprintf("エラーが発生しました: %v", err), true); sendErr != nil {
			log.Printf("traq: send error response failed: %v", sendErr)
		}
		return
	}

	switch reply.Action {
	case core.ReplyActionReply:
		if strings.TrimSpace(reply.Text) != "" {
			if err := a.sendChatResponse(ctx, m, reply.Text, true); err != nil {
				log.Printf("traq: send reply failed: %v", err)
			}
		}
	case core.ReplyActionReact:
		a.reactWithStamp(ctx, m.ID, reply.Reaction)
	case core.ReplyActionSilent:
		// Intentionally silent.
	}
}

func (a *Adapter) handleMessageUpdated(m payload.Message) {
	if a.markov == nil || m.User.Bot {
		return
	}
	if !a.isMarkovOwner(m.User.ID) {
		return
	}
	plain := m.PlainText
	if strings.TrimSpace(plain) == "" {
		plain = m.Text
	}
	if err := a.markov.UpdateMessage(m.ID, plain); err != nil {
		log.Printf("traq: update markov message failed: %v", err)
	}
}

func (a *Adapter) runLegacyMarkovBehaviors(m payload.Message) {
	if a.markov == nil {
		return
	}
	ctx := a.baseContext()

	// 1. "にゃ" -> "にゃーん" (+ automatic HealthCheck for owner, matching traQRoboLuke).
	if a.cfg.TraQ.Markov.MeowEnabled && strings.Contains(m.Text, "にゃ") {
		if msgID, err := a.client.PostMessage(ctx, m.ChannelID, "にゃーん"); err != nil {
			log.Printf("traq: send meow response failed: %v", err)
		} else {
			a.recordBotPostAs(m.ChannelID, msgID, markovBotContextName, "にゃーん", true)
		}
		if a.isMarkovOwner(m.User.ID) {
			hcCh := a.healthCheckChannelID(m.ChannelID)
			hc := a.markov.BuildHealthCheck(m.ChannelID, a.currentTime(), a.loc)
			if msgID, err := a.client.PostMessage(ctx, hcCh, hc); err != nil {
				log.Printf("traq: send health check failed: %v", err)
			} else {
				a.recordBotPostAs(hcCh, msgID, markovBotContextName, hc, true)
			}
		}
	}

	// 2. Calling trigger -> Markov response (for third-party users, or owner when trigger != LLM trigger).
	if a.matchesMarkovCalling(m.Text) {
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			if a.callingDelay > 0 {
				timer := time.NewTimer(a.callingDelay)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return
				case <-timer.C:
				}
			}
			generated, err := a.markov.GenerateMessage()
			if err != nil {
				log.Printf("traq: markov calling generation failed: %v", err)
				return
			}
			msgID, err := a.client.PostMessage(ctx, m.ChannelID, generated)
			if err != nil {
				log.Printf("traq: send markov calling response failed: %v", err)
				return
			}
			a.recordBotPostAs(m.ChannelID, msgID, markovBotContextName, generated, true)
		}()
	}

	// 3. Random Markov post scheduled via channel posting time distribution (ctx-cancellable).
	pct := a.cfg.TraQ.Markov.RandomReplyPercent
	if pct > 0 && a.randIntn(100) < pct {
		now := a.currentTime()
		sendAt := a.markov.NextRandomPostTime(m.ChannelID, now)
		wait := sendAt.Sub(now)
		if wait < 0 {
			wait = 0
		}
		a.wg.Add(1)
		go func(channelID string, delay time.Duration) {
			defer a.wg.Done()
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			generated, err := a.markov.GenerateMessage()
			if err != nil {
				log.Printf("traq: markov random generation failed: %v", err)
				return
			}
			msgID, err := a.client.PostMessage(ctx, channelID, generated)
			if err != nil {
				log.Printf("traq: send markov random message failed: %v", err)
				return
			}
			a.recordBotPostAs(channelID, msgID, markovBotContextName, generated, true)
		}(m.ChannelID, wait)
	}
}

func (a *Adapter) sendChatResponse(ctx context.Context, orig payload.Message, text string, updateLatest bool) error {
	chunks := splitTraQMessage(text, traqMaxMsgRunes)
	if len(chunks) == 0 {
		return nil
	}
	quoteFirst := a.shouldQuoteMessage(orig.ChannelID, orig.ID)
	for i, chunk := range chunks {
		body := chunk
		if i == 0 && quoteFirst && orig.ID != "" {
			body = fmt.Sprintf("%s\n%s/messages/%s", strings.TrimRight(chunk, "\n"), a.httpBase, orig.ID)
		}
		msgID, err := a.client.PostMessage(ctx, orig.ChannelID, body)
		if err != nil {
			return err
		}
		a.recordBotPost(orig.ChannelID, msgID, chunk, updateLatest)
	}
	return nil
}

func (a *Adapter) reactWithStamp(ctx context.Context, messageID, reaction string) {
	if messageID == "" {
		return
	}
	candidates := resolveStampCandidates(reaction)
	if len(candidates) == 0 {
		candidates = resolveStampCandidates("👍")
	}
	stampID := a.lookupStampID(candidates)
	if stampID == "" {
		log.Printf("traq: no matching stamp found for reaction %q (candidates=%v)", reaction, candidates)
		return
	}
	if err := a.client.AddMessageStamp(ctx, messageID, stampID); err != nil {
		log.Printf("traq: add stamp %q (%s) failed: %v", reaction, stampID, err)
	}
}

func (a *Adapter) lookupStampID(candidates []string) string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	for _, name := range candidates {
		if id, ok := a.stampsByName[strings.ToLower(strings.TrimSpace(name))]; ok && id != "" {
			return id
		}
	}
	return ""
}

func (a *Adapter) cacheStamp(name, id string) {
	a.mu.Lock()
	if a.stampsByName == nil {
		a.stampsByName = make(map[string]string)
	}
	a.stampsByName[strings.ToLower(strings.TrimSpace(name))] = id
	a.mu.Unlock()
}

func (a *Adapter) downloadMessageFiles(ctx context.Context, text string) []core.IncomingAttachment {
	fileIDs := extractTraQFileIDs(text, a.httpBase)
	if len(fileIDs) == 0 {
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

	out := make([]core.IncomingAttachment, 0, len(fileIDs))
	for i, fid := range fileIDs {
		if i >= maxPerMsg {
			out = append(out, core.IncomingAttachment{
				Filename:   fid,
				SkipReason: fmt.Sprintf("1メッセージ上限(%d件)超過のため未保存", maxPerMsg),
			})
			continue
		}
		if am == nil {
			out = append(out, core.IncomingAttachment{
				Filename:   fid,
				SkipReason: "添付キャッシュ未構成のため未保存",
			})
			continue
		}
		dlCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		meta, err := a.client.GetFileMeta(dlCtx, fid)
		if err != nil {
			cancel()
			log.Printf("traq: GetFileMeta(%s) failed: %v", fid, err)
			out = append(out, core.IncomingAttachment{
				Filename:   fid,
				SkipReason: "メタ情報取得失敗のため未保存",
			})
			continue
		}
		name := strings.TrimSpace(meta.Name)
		if name == "" {
			name = fid + ".bin"
		}
		if meta.Size > maxBytes {
			cancel()
			out = append(out, core.IncomingAttachment{
				Filename:   name,
				SizeBytes:  meta.Size,
				SkipReason: "サイズ上限超過のため未保存",
			})
			continue
		}
		rc, err := a.client.DownloadFile(dlCtx, fid)
		if err != nil {
			cancel()
			log.Printf("traq: DownloadFile(%s) failed: %v", fid, err)
			out = append(out, core.IncomingAttachment{
				Filename:   name,
				SizeBytes:  meta.Size,
				SkipReason: "ダウンロード失敗のため未保存",
			})
			continue
		}
		rec, saveErr := am.SaveFromReader(dlCtx, "traq", name, meta.Mime, rc, meta.Size)
		_ = rc.Close()
		cancel()
		if saveErr != nil {
			reason := "保存失敗のため未保存"
			if errors.Is(saveErr, core.ErrAttachmentTooLarge) {
				reason = "サイズ上限超過のため未保存"
			}
			out = append(out, core.IncomingAttachment{
				Filename:   name,
				SizeBytes:  meta.Size,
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

func (a *Adapter) matchesLLMTrigger(m payload.Message, botID string, isDM bool) bool {
	words := a.cfg.TraQ.LLMTriggerWords
	if len(words) > 0 {
		haystack := strings.ToLower(m.Text + "\n" + m.PlainText)
		for _, w := range words {
			kw := strings.ToLower(strings.TrimSpace(w))
			if kw != "" && strings.Contains(haystack, kw) {
				return true
			}
		}
		return false
	}
	// Fallback when llm_trigger_words is not configured: DM or explicit bot @mention.
	if isDM && a.cfg.TraQ.AllowDirectMessages {
		return true
	}
	if botID != "" {
		for _, emb := range m.Embedded {
			if emb.Type == "user" && emb.ID == botID {
				return true
			}
		}
	}
	return false
}

func (a *Adapter) matchesMarkovCalling(text string) bool {
	triggers := a.cfg.TraQ.Markov.CallingTriggers
	if len(triggers) == 0 {
		triggers = []string{"ろぼるーく", "@BOT_roboluke"}
	}
	for _, tr := range triggers {
		t := strings.TrimSpace(tr)
		if t != "" && strings.Contains(text, t) {
			return true
		}
	}
	return false
}

func (a *Adapter) isAllowedUser(userID string) bool {
	if len(a.cfg.TraQ.AllowedUserIDs) == 0 {
		return false
	}
	for _, id := range a.cfg.TraQ.AllowedUserIDs {
		if strings.TrimSpace(id) == userID {
			return true
		}
	}
	return false
}

func (a *Adapter) isMarkovOwner(userID string) bool {
	owner := strings.TrimSpace(a.cfg.TraQ.Markov.OwnerUserID)
	if owner != "" {
		return owner == userID
	}
	if len(a.cfg.TraQ.AllowedUserIDs) > 0 {
		return strings.TrimSpace(a.cfg.TraQ.AllowedUserIDs[0]) == userID
	}
	return false
}

func (a *Adapter) healthCheckChannelID(fallbackChannelID string) string {
	if ch := strings.TrimSpace(a.cfg.TraQ.Markov.HealthCheckChannelID); ch != "" {
		return ch
	}
	if ch := strings.TrimSpace(a.cfg.TraQ.StartupChannelID); ch != "" {
		return ch
	}
	return fallbackChannelID
}

func (a *Adapter) getBotUserID() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.botUserID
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

func (a *Adapter) currentTime() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *Adapter) recordLatestChannelMessage(channelID, messageID string) {
	channelID = strings.TrimSpace(channelID)
	messageID = strings.TrimSpace(messageID)
	if channelID == "" || messageID == "" {
		return
	}
	a.mu.Lock()
	if a.latestMsgByChannel == nil {
		a.latestMsgByChannel = make(map[string]string)
	}
	a.latestMsgByChannel[channelID] = messageID
	a.mu.Unlock()
}

func (a *Adapter) shouldQuoteMessage(channelID, messageID string) bool {
	a.mu.RLock()
	latest := a.latestMsgByChannel[channelID]
	a.mu.RUnlock()
	return latest != "" && messageID != "" && latest != messageID
}

func (a *Adapter) recordBotPost(channelID, messageID, content string, updateLatest bool) {
	a.recordBotPostAs(channelID, messageID, "", content, updateLatest)
}

func (a *Adapter) recordBotPostAs(channelID, messageID, authorName, content string, updateLatest bool) {
	if updateLatest && messageID != "" {
		a.recordLatestChannelMessage(channelID, messageID)
	}
	a.recordChannelContext(channelID, channelContextEntry{
		MessageID:  messageID,
		AuthorID:   a.getBotUserID(),
		AuthorName: authorName,
		IsBot:      true,
		Content:    content,
		CreatedAt:  a.currentTime().UTC(),
	})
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
	entries := a.channelContext[channelID]
	keepFrom := 0
	for keepFrom < len(entries) && entries[keepFrom].CreatedAt.Before(cutoff) {
		keepFrom++
	}
	if keepFrom > 0 {
		entries = append([]channelContextEntry(nil), entries[keepFrom:]...)
	}
	if entry.MessageID != "" {
		for _, ex := range entries {
			if ex.MessageID == entry.MessageID {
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
	hasRelevantContext := false
	for _, e := range entries {
		if e.CreatedAt.Before(cutoff) {
			continue
		}
		if excludeMessageID != "" && e.MessageID == excludeMessageID {
			continue
		}
		// Include channelContext whenever third-party messages OR external/named bot
		// (e.g. Markov) messages exist, so the LLM sees non-DB channel exchanges without
		// duplicating solo owner+assistant chats already stored in core.db.
		if e.IsThirdParty || (e.IsBot && strings.TrimSpace(e.AuthorName) != "") {
			hasRelevantContext = true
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
	if !hasRelevantContext {
		return nil
	}
	return out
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

func traqAuthorDisplayName(u payload.User) string {
	if s := strings.TrimSpace(u.DisplayName); s != "" {
		return s
	}
	if s := strings.TrimSpace(u.Name); s != "" {
		return s
	}
	if s := strings.TrimSpace(u.ID); s != "" {
		return s
	}
	return "unknown"
}

func messageTimeOrFallback(t, fallback time.Time) time.Time {
	if !t.IsZero() {
		return t.UTC()
	}
	return fallback.UTC()
}

// msgPlainTextOrText returns PlainText if non-empty, otherwise Text with traQ embeds formatted.
func msgPlainTextOrText(m payload.Message) string {
	if s := strings.TrimSpace(m.PlainText); s != "" {
		return s
	}
	return formatTraQEmbeds(strings.TrimSpace(m.Text))
}

// formatTraQEmbeds replaces traQ raw embed JSON (!{"type":"user","raw":"@foo","id":"..."})
// with its human-readable "raw" token while preserving surrounding markdown, quotes, and URLs.
func formatTraQEmbeds(s string) string {
	if !strings.Contains(s, "!{") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '!' && i+1 < len(s) && s[i+1] == '{' {
			dec := json.NewDecoder(strings.NewReader(s[i+1:]))
			var emb struct {
				Type string `json:"type"`
				Raw  string `json:"raw"`
				ID   string `json:"id"`
			}
			if err := dec.Decode(&emb); err == nil && emb.Type != "" && emb.Raw != "" && emb.ID != "" {
				b.WriteString(emb.Raw)
				i += 1 + int(dec.InputOffset())
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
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
	if cs := core.ExtractDraftChangeSummary(req.Payload); cs != nil {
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
		if strings.TrimSpace(cs.ScriptPreview) != "" {
			safeCode := strings.ReplaceAll(cs.ScriptPreview, "```", "`\u200b``")
			fmt.Fprintf(&b, "\n```python\n%s\n```", strings.TrimRight(safeCode, "\r\n"))
		}
	}
	return b.String()
}
