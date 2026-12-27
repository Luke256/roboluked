package traq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/traPtitech/traq-ws-bot/payload"

	"roboluked/internal/adapter/traq/markov"
	"roboluked/internal/config"
	"roboluked/internal/core"
	"roboluked/internal/db"
	"roboluked/internal/llm"
)

type postedMsg struct {
	channelID string
	content   string
}

type addedStamp struct {
	messageID string
	stampID   string
}

type mockTraQClient struct {
	mu          sync.Mutex
	botID       string
	botName     string
	stamps      []traqStamp
	getMeFn     func(ctx context.Context) (string, string, error)
	getStampsFn func(ctx context.Context) ([]traqStamp, error)
	files       map[string]struct {
		meta traqFileMeta
		body string
	}
	posts       []postedMsg
	addedStamps []addedStamp
	nextID      int
}

func (m *mockTraQClient) GetMe(ctx context.Context) (string, string, error) {
	m.mu.Lock()
	fn := m.getMeFn
	botID, botName := m.botID, m.botName
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return botID, botName, nil
}

func (m *mockTraQClient) PostMessage(_ context.Context, channelID, content string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	m.posts = append(m.posts, postedMsg{channelID: channelID, content: content})
	return fmt.Sprintf("bot-msg-%d", m.nextID), nil
}

func (m *mockTraQClient) AddMessageStamp(_ context.Context, messageID, stampID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addedStamps = append(m.addedStamps, addedStamp{messageID: messageID, stampID: stampID})
	return nil
}

func (m *mockTraQClient) GetStamps(ctx context.Context) ([]traqStamp, error) {
	m.mu.Lock()
	fn := m.getStampsFn
	stamps := append([]traqStamp(nil), m.stamps...)
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return stamps, nil
}

func (m *mockTraQClient) GetFileMeta(_ context.Context, fileID string) (traqFileMeta, error) {
	if f, ok := m.files[fileID]; ok {
		return f.meta, nil
	}
	return traqFileMeta{}, fmt.Errorf("file %s not found", fileID)
}

func (m *mockTraQClient) DownloadFile(_ context.Context, fileID string) (io.ReadCloser, error) {
	if f, ok := m.files[fileID]; ok {
		return io.NopCloser(strings.NewReader(f.body)), nil
	}
	return nil, fmt.Errorf("file %s not found", fileID)
}

func (m *mockTraQClient) snapshotPosts() []postedMsg {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]postedMsg, len(m.posts))
	copy(out, m.posts)
	return out
}

func (m *mockTraQClient) snapshotStamps() []addedStamp {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]addedStamp, len(m.addedStamps))
	copy(out, m.addedStamps)
	return out
}

type testLLM struct {
	mu        sync.Mutex
	responses []llm.GenerateResponse
	requests  []llm.GenerateRequest
}

func (t *testLLM) Generate(_ context.Context, req llm.GenerateRequest) (llm.GenerateResponse, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.requests = append(t.requests, req)
	if len(t.responses) > 0 {
		r := t.responses[0]
		t.responses = t.responses[1:]
		return r, nil
	}
	return llm.GenerateResponse{Text: "ok"}, nil
}

func (t *testLLM) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.requests)
}

type simpleTok struct{}

func (simpleTok) Tokenize(text string) []markov.Token {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return nil
	}
	out := make([]markov.Token, 0, len(fields)+2)
	out = append(out, markov.Token{Surface: "<BOS>", Class: "BOS_EOS"})
	for _, f := range fields {
		out = append(out, markov.Token{Surface: f, Class: "WORD"})
	}
	out = append(out, markov.Token{Surface: "<EOS>", Class: "BOS_EOS"})
	return out
}

func setupTraQTestEnv(t *testing.T, llmResponses ...llm.GenerateResponse) (*Adapter, *mockTraQClient, *testLLM, *core.Engine, *markov.SQLiteStore) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	cfg := config.Default()
	cfg.Paths.DataDir = filepath.Join(dir, "data")
	cfg.Paths.JobsDir = filepath.Join(dir, "jobs")
	cfg.Paths.ToolsDir = filepath.Join(dir, "tools")
	cfg.Paths.UVCacheDir = filepath.Join(dir, "uv-cache")
	cfg.Paths.JobSecretsFile = filepath.Join(dir, "data", "job_secrets.env")
	cfg.Channels = map[string]config.ChannelConfig{
		"traq_times": {
			Description: "traQ 分報",
			Frontend:    "traq",
			ChannelID:   "ch-times",
		},
	}
	cfg.Dispatcher.DefaultChannel = "traq_times"
	cfg.TraQ.Enabled = true
	cfg.TraQ.Origin = "wss://q.trap.jp"
	cfg.TraQ.AllowedUserIDs = []string{"owner-uuid"}
	cfg.TraQ.LLMTriggerWords = []string{"AIるーく"}
	cfg.TraQ.StartupChannelID = "ch-times"
	cfg.TraQ.Markov.Enabled = true
	cfg.TraQ.Markov.OwnerUserID = "owner-uuid"
	cfg.TraQ.Markov.CallingTriggers = []string{"ろぼるーく", "@BOT_roboluke"}
	cfg.TraQ.Markov.RandomReplyPercent = 0
	cfg.TraQ.Markov.MeowEnabled = true

	coreDB, err := db.Open(ctx, cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = coreDB.Close() })

	eng, err := core.NewEngine(cfg, coreDB)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	mockLLM := &testLLM{responses: llmResponses}
	agent, err := core.NewAgent(eng, mockLLM)
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	eng.SetAgent(agent)

	markovStore, err := markov.OpenSQLiteStore(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatalf("OpenSQLiteStore: %v", err)
	}
	markovEng, err := markov.NewWithDeps(markovStore, simpleTok{}, 30)
	if err != nil {
		t.Fatalf("NewWithDeps: %v", err)
	}

	client := &mockTraQClient{
		botID:   "bot-uuid",
		botName: "BOT_roboluke",
		stamps: []traqStamp{
			{ID: "stamp-thumbsup", Name: "+1"},
			{ID: "stamp-eyes", Name: "eyes"},
		},
		files: map[string]struct {
			meta traqFileMeta
			body string
		}{
			"11111111-2222-3333-4444-555555555555": {
				meta: traqFileMeta{
					ID:   "11111111-2222-3333-4444-555555555555",
					Name: "note.txt",
					Mime: "text/plain",
					Size: 11,
				},
				body: "hello traQ!",
			},
		},
	}

	adapter := newAdapterWithClient(cfg, eng, client, markovEng, "bot-uuid")
	if err := adapter.Start(ctx); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := adapter.waitBootstrap(waitCtx); err != nil {
		t.Fatalf("adapter.waitBootstrap: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	eng.RegisterSink(adapter)

	return adapter, client, mockLLM, eng, markovStore
}

func TestTraQOwnerNonTriggerMemorizedAndMarkovMeowHealthCheck(t *testing.T) {
	ctx := context.Background()
	adapter, client, mockLLM, eng, markovStore := setupTraQTestEnv(t)

	// 1. Regular owner chatter (no LLM trigger): zero LLM calls, saved to core.db AND messages.db!
	adapter.handleMessageCreated(payload.Message{
		ID:        "msg-1",
		ChannelID: "ch-times",
		User:      payload.User{ID: "owner-uuid", Name: "luke"},
		Text:      "今日 は いい 天気",
		PlainText: "今日 は いい 天気",
		CreatedAt: time.Now(),
	}, false)

	if mockLLM.count() != 0 {
		t.Fatalf("expected 0 LLM calls for regular owner message, got %d", mockLLM.count())
	}
	coreMsgs, err := eng.DB().ListRecentMessagesForSources(ctx, "", []string{"traq"}, 10, nil)
	if err != nil {
		t.Fatalf("ListRecentMessagesForSources: %v", err)
	}
	if len(coreMsgs) != 1 || coreMsgs[0].Channel != "traq_times" || coreMsgs[0].Content != "今日 は いい 天気" {
		t.Fatalf("expected owner message in core.db, got %+v", coreMsgs)
	}
	storedMarkov, err := markovStore.GetAllMessages()
	if err != nil {
		t.Fatalf("markovStore.GetAllMessages: %v", err)
	}
	if len(storedMarkov) != 1 || storedMarkov[0].ID != "msg-1" {
		t.Fatalf("expected owner message in messages.db, got %+v", storedMarkov)
	}

	// 2. Owner says "にゃ" -> "にゃーん" + automatic HealthCheck (still 0 LLM calls!).
	beforePosts := len(client.snapshotPosts())
	adapter.handleMessageCreated(payload.Message{
		ID:        "msg-2",
		ChannelID: "ch-times",
		User:      payload.User{ID: "owner-uuid", Name: "luke"},
		Text:      "にゃ",
		PlainText: "にゃ",
		CreatedAt: time.Now(),
	}, false)
	if mockLLM.count() != 0 {
		t.Fatalf("expected 0 LLM calls on meow, got %d", mockLLM.count())
	}
	posts := client.snapshotPosts()[beforePosts:]
	if len(posts) != 2 || posts[0].content != "にゃーん" || !strings.Contains(posts[1].content, "ヘルスチェック") {
		t.Fatalf("expected meow + healthcheck posts, got %+v", posts)
	}
}

func TestTraQOwnerLLMTriggerCommandsAndThirdPartyMarkov(t *testing.T) {
	adapter, client, mockLLM, _, _ := setupTraQTestEnv(t,
		llm.GenerateResponse{Text: "はーい、了解だよ！"},
		llm.GenerateResponse{ToolCalls: []llm.ToolCall{{ID: "c1", Name: core.ToolNameReactMessage, Args: map[string]any{"emoji": "👍"}}}},
	)

	// Seed markov corpus via owner message first.
	adapter.handleMessageCreated(payload.Message{
		ID:        "seed-1",
		ChannelID: "ch-times",
		User:      payload.User{ID: "owner-uuid", Name: "luke"},
		Text:      "テスト 発言 です",
		PlainText: "テスト 発言 です",
		CreatedAt: time.Now(),
	}, false)

	// 1. Third-party user calls "ろぼるーく" -> Markov responds, 0 LLM calls!
	beforePosts := len(client.snapshotPosts())
	adapter.handleMessageCreated(payload.Message{
		ID:        "tp-1",
		ChannelID: "ch-times",
		User:      payload.User{ID: "other-user", Name: "alice", DisplayName: "Alice"},
		Text:      "ろぼるーく おーい",
		PlainText: "ろぼるーく おーい",
		CreatedAt: time.Now(),
	}, false)
	adapter.wg.Wait()
	if mockLLM.count() != 0 {
		t.Fatalf("third-party user must never trigger LLM, got %d calls", mockLLM.count())
	}
	tpPosts := client.snapshotPosts()[beforePosts:]
	if len(tpPosts) != 1 || tpPosts[0].content != "テスト発言です" {
		t.Fatalf("expected markov reply to third-party calling, got %+v", tpPosts)
	}

	// 2. Owner uses LLM trigger word (plus a traQ file URL) -> invokes LLM, sees Markov's prior message in channelContext!
	beforePosts = len(client.snapshotPosts())
	adapter.handleMessageCreated(payload.Message{
		ID:        "owner-llm-1",
		ChannelID: "ch-times",
		User:      payload.User{ID: "owner-uuid", Name: "luke"},
		Text:      "AIるーく これ見て https://q.trap.jp/files/11111111-2222-3333-4444-555555555555",
		PlainText: "AIるーく これ見て",
		CreatedAt: time.Now(),
	}, false)
	if mockLLM.count() != 1 {
		t.Fatalf("expected 1 LLM call, got %d", mockLLM.count())
	}
	reqPrompt := mockLLM.requests[0].Messages[0].Text
	if !strings.Contains(reqPrompt, "note.txt") {
		t.Errorf("expected downloaded traQ file attachment metadata in prompt:\n%s", reqPrompt)
	}
	if !strings.Contains(reqPrompt, "bot:roboluke_markov] テスト発言です") {
		t.Errorf("expected prior Markov message labeled as bot:roboluke_markov in channelContext:\n%s", reqPrompt)
	}
	llmPosts := client.snapshotPosts()[beforePosts:]
	if len(llmPosts) != 1 || llmPosts[0].content != "はーい、了解だよ！" {
		t.Fatalf("unexpected LLM reply post: %+v", llmPosts)
	}

	// 3. Owner uses LLM trigger word and Agent reacts with 👍 -> maps to traQ "+1" stamp UUID!
	adapter.handleMessageCreated(payload.Message{
		ID:        "owner-llm-2",
		ChannelID: "ch-times",
		User:      payload.User{ID: "owner-uuid", Name: "luke"},
		Text:      "AIるーく ありがとう",
		PlainText: "AIるーく ありがとう",
		CreatedAt: time.Now(),
	}, false)
	stamps := client.snapshotStamps()
	if len(stamps) != 1 || stamps[0].messageID != "owner-llm-2" || stamps[0].stampID != "stamp-thumbsup" {
		t.Fatalf("expected stamp-thumbsup reaction, got %+v", stamps)
	}

	// 4. Owner runs /jobs command on traQ -> works directly with 0 extra LLM calls!
	beforePosts = len(client.snapshotPosts())
	beforeLLM := mockLLM.count()
	adapter.handleMessageCreated(payload.Message{
		ID:        "owner-cmd-1",
		ChannelID: "ch-times",
		User:      payload.User{ID: "owner-uuid", Name: "luke"},
		Text:      "/jobs",
		PlainText: "/jobs",
		CreatedAt: time.Now(),
	}, false)
	if mockLLM.count() != beforeLLM {
		t.Fatalf("/jobs command should not invoke LLM")
	}
	cmdPosts := client.snapshotPosts()[beforePosts:]
	if len(cmdPosts) != 1 || !strings.Contains(cmdPosts[0].content, "ジョブ") {
		t.Fatalf("unexpected /jobs response on traQ: %+v", cmdPosts)
	}
}

func TestTraQRandomMarkovTimerCancelledOnClose(t *testing.T) {
	adapter, _, _, _, _ := setupTraQTestEnv(t)
	adapter.cfg.TraQ.Markov.RandomReplyPercent = 100
	adapter.randIntn = func(int) int { return 0 }

	// Seed markov and schedule a random post far in the future.
	adapter.handleMessageCreated(payload.Message{
		ID:        "rand-1",
		ChannelID: "ch-times",
		User:      payload.User{ID: "other-user", Name: "bob"},
		Text:      "ふつうの雑談",
		PlainText: "ふつうの雑談",
		CreatedAt: time.Now(),
	}, false)

	// Close must cancel pending timers promptly without hanging.
	done := make(chan error, 1)
	go func() { done <- adapter.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("adapter.Close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("adapter.Close hung waiting for random Markov timer")
	}
}

func TestTraQSendChatResponseAppendsReplyLinkAtEnd(t *testing.T) {
	ctx := context.Background()
	adapter, client, _, _, _ := setupTraQTestEnv(t)

	orig := payload.Message{
		ID:        "orig-msg-1",
		ChannelID: "ch-times",
	}

	// 1. When orig is the latest message in the channel, no reply link is added.
	adapter.recordLatestChannelMessage(orig.ChannelID, orig.ID)
	beforePosts := len(client.snapshotPosts())
	if err := adapter.sendChatResponse(ctx, orig, "そのままの返信", true); err != nil {
		t.Fatalf("sendChatResponse (no quote): %v", err)
	}
	posts := client.snapshotPosts()[beforePosts:]
	if len(posts) != 1 || posts[0].content != "そのままの返信" {
		t.Fatalf("expected plain reply without quote link, got %+v", posts)
	}

	// 2. When another message arrived in the meantime, the reply link is appended at the end.
	adapter.recordLatestChannelMessage(orig.ChannelID, "other-msg-2")
	beforePosts = len(client.snapshotPosts())
	if err := adapter.sendChatResponse(ctx, orig, "返信本文です\n", true); err != nil {
		t.Fatalf("sendChatResponse (with quote): %v", err)
	}
	posts = client.snapshotPosts()[beforePosts:]
	want := "返信本文です\nhttps://q.trap.jp/messages/orig-msg-1"
	if len(posts) != 1 || posts[0].content != want {
		t.Fatalf("expected reply link at end %q, got %+v", want, posts)
	}

	// 3. When split into multiple chunks, only the first chunk ends with the reply link.
	adapter.recordLatestChannelMessage(orig.ChannelID, "other-msg-3")
	longText := strings.Repeat("あ", traqMaxMsgRunes) + "\n" + "続きのテキスト"
	beforePosts = len(client.snapshotPosts())
	if err := adapter.sendChatResponse(ctx, orig, longText, true); err != nil {
		t.Fatalf("sendChatResponse (multi-chunk): %v", err)
	}
	posts = client.snapshotPosts()[beforePosts:]
	if len(posts) != 2 {
		t.Fatalf("expected 2 chunks, got %d", len(posts))
	}
	linkSuffix := "\nhttps://q.trap.jp/messages/orig-msg-1"
	if !strings.HasSuffix(posts[0].content, linkSuffix) {
		t.Fatalf("expected first chunk to end with reply link %q", linkSuffix)
	}
	if strings.HasPrefix(posts[0].content, "https://q.trap.jp/messages/") {
		t.Fatalf("reply link must not be at the start of the first chunk")
	}
	if strings.Contains(posts[1].content, "https://q.trap.jp/messages/") {
		t.Fatalf("second chunk must not contain reply link: %q", posts[1].content)
	}
}

func TestTraQEmbedFormattingAndSoloChannelContextOmission(t *testing.T) {
	adapter, _, mockLLM, eng, _ := setupTraQTestEnv(t,
		llm.GenerateResponse{Text: "了解1"},
		llm.GenerateResponse{Text: "了解2"},
	)

	// 1. Triggered owner message with raw traQ embed JSON should be formatted to @BOT_roboluke (no raw JSON).
	adapter.handleMessageCreated(payload.Message{
		ID:        "emb-1",
		ChannelID: "ch-solo",
		User:      payload.User{ID: "owner-uuid", Name: "luke"},
		Text:      `!{"type":"user","raw":"@BOT_roboluke","id":"019831cf-c8f9-7032-8fed-9e27a277edf3"} AIるーく これ確認して`,
		PlainText: `@BOT_roboluke AIるーく これ確認して`,
		CreatedAt: time.Now(),
	}, false)

	// 2. Follow-up in the same solo channel (no third-party, no Markov): channelContext should NOT be attached.
	adapter.handleMessageCreated(payload.Message{
		ID:        "emb-2",
		ChannelID: "ch-solo",
		User:      payload.User{ID: "owner-uuid", Name: "luke"},
		Text:      `!{"type":"user","raw":"@BOT_roboluke","id":"019831cf-c8f9-7032-8fed-9e27a277edf3"} AIるーく 続き`,
		PlainText: `@BOT_roboluke AIるーく 続き`,
		CreatedAt: time.Now().Add(time.Second),
	}, false)

	if mockLLM.count() != 2 {
		t.Fatalf("LLM calls = %d, want 2", mockLLM.count())
	}
	req1 := mockLLM.requests[0].Messages[0].Text
	if strings.Contains(req1, `"type":"user"`) || !strings.Contains(req1, "@BOT_roboluke AIるーく これ確認して") {
		t.Errorf("expected formatted traQ mention without raw JSON:\n%s", req1)
	}
	req2 := mockLLM.requests[1].Messages[0].Text
	if strings.Contains(req2, "このチャンネルの直近ログ") {
		t.Errorf("solo owner+LLM channel should omit redundant channelContext:\n%s", req2)
	}

	msgs, err := eng.DB().ListRecentMessages(context.Background(), "global", 10, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages: %v", err)
	}
	for _, m := range msgs {
		if strings.Contains(m.Content, `"type":"user"`) {
			t.Errorf("raw traQ embed JSON leaked into DB message: %q", m.Content)
		}
	}
}

func TestTraQChannelContextSurvivesAdapterRestart(t *testing.T) {
	adapter1, client, mockLLM, eng, markovStore := setupTraQTestEnv(t,
		llm.GenerateResponse{Text: "三田線の駅だね！"},
	)

	base := time.Now().Add(-10 * time.Second)
	// Seed markov corpus so Markov generates a reply.
	adapter1.handleMessageCreated(payload.Message{
		ID:        "seed-restart-1",
		ChannelID: "ch-times",
		User:      payload.User{ID: "owner-uuid", Name: "luke"},
		Text:      "武蔵小山、目黒、日比谷、神保町",
		PlainText: "武蔵小山、目黒、日比谷、神保町",
		CreatedAt: base,
	}, false)

	// Owner calls Markov and a third-party chimes in.
	adapter1.handleMessageCreated(payload.Message{
		ID:        "call-1",
		ChannelID: "ch-times",
		User:      payload.User{ID: "owner-uuid", Name: "luke"},
		Text:      "ろぼるーく、何か提案して",
		PlainText: "ろぼるーく、何か提案して",
		CreatedAt: base.Add(time.Second),
	}, false)
	adapter1.wg.Wait()
	posts := client.snapshotPosts()
	if len(posts) < 1 {
		t.Fatalf("expected markov post after calling")
	}
	markovReply := posts[len(posts)-1].content
	adapter1.handleMessageCreated(payload.Message{
		ID:        "tp-1",
		ChannelID: "ch-times",
		User:      payload.User{ID: "alice-uuid", Name: "alice", DisplayName: "アリス"},
		Text:      "それ三田線では",
		PlainText: "それ三田線では",
		CreatedAt: time.Now().Add(time.Second),
	}, false)

	// Simulate restart: construct a brand-new Engine and Adapter sharing the same core.db.
	eng2, err := core.NewEngine(adapter1.cfg, eng.DB())
	if err != nil {
		t.Fatalf("NewEngine restart: %v", err)
	}
	ag2, err := core.NewAgent(eng2, mockLLM)
	if err != nil {
		t.Fatalf("NewAgent restart: %v", err)
	}
	eng2.SetAgent(ag2)
	markovEng2, err := markov.NewWithDeps(markovStore, simpleTok{}, 30)
	if err != nil {
		t.Fatalf("markov.NewWithDeps: %v", err)
	}
	adapter2 := newAdapterWithClient(adapter1.cfg, eng2, client, markovEng2, "bot-uuid")
	t.Cleanup(func() { _ = adapter2.Close() })

	// Owner asks LLM in the same channel after restart -> both Markov and third-party context are present.
	adapter2.handleMessageCreated(payload.Message{
		ID:        "ask-after-restart",
		ChannelID: "ch-times",
		User:      payload.User{ID: "owner-uuid", Name: "luke"},
		Text:      "@BOT_roboluke AIるーく さっきの何？",
		PlainText: "@BOT_roboluke AIるーく さっきの何？",
		CreatedAt: time.Now().Add(2 * time.Second),
	}, false)

	if mockLLM.count() != 1 {
		t.Fatalf("LLM calls = %d, want 1", mockLLM.count())
	}
	reqPrompt := mockLLM.requests[0].Messages[0].Text
	for _, want := range []string{
		"bot:roboluke_markov] " + markovReply,
		"third_party:アリス] それ三田線では",
	} {
		if !strings.Contains(reqPrompt, want) {
			t.Errorf("post-restart prompt missing %q:\n%s", want, reqPrompt)
		}
	}
}

func TestTraQStartNonBlockingAndRecoversAfterMaintenance(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	cfg := config.Default()
	cfg.Paths.DataDir = filepath.Join(dir, "data")
	cfg.Paths.JobsDir = filepath.Join(dir, "jobs")
	cfg.Paths.ToolsDir = filepath.Join(dir, "tools")
	cfg.Paths.UVCacheDir = filepath.Join(dir, "uv-cache")
	cfg.Paths.JobSecretsFile = filepath.Join(dir, "data", "job_secrets.env")
	cfg.TraQ.Enabled = true
	cfg.TraQ.StartupChannelID = "ch-times"
	cfg.TraQ.StartupMessage = ":okita-nya:"
	cfg.TraQ.ShutdownMessage = ":neru-nya:"

	coreDB, err := db.Open(ctx, cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = coreDB.Close() })

	eng, err := core.NewEngine(cfg, coreDB)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	firstCallStarted := make(chan struct{})
	releaseFirstCall := make(chan struct{})
	var getMeCalls atomic.Int32
	var getStampsCalls atomic.Int32

	client := &mockTraQClient{
		botID:   "bot-uuid",
		botName: "BOT_roboluke",
		stamps:  []traqStamp{{ID: "stamp-thumbsup", Name: "+1"}},
	}
	client.getMeFn = func(callCtx context.Context) (string, string, error) {
		n := getMeCalls.Add(1)
		if n == 1 {
			close(firstCallStarted)
			select {
			case <-releaseFirstCall:
			case <-callCtx.Done():
				return "", "", callCtx.Err()
			}
			return "", "", errors.New("503 service unavailable (maintenance)")
		}
		if n == 2 {
			return "", "", errors.New("503 service unavailable (maintenance)")
		}
		return "bot-uuid", "BOT_roboluke", nil
	}
	client.getStampsFn = func(_ context.Context) ([]traqStamp, error) {
		if getStampsCalls.Add(1) == 1 {
			return nil, errors.New("503 stamps unavailable")
		}
		return []traqStamp{{ID: "stamp-thumbsup", Name: "+1"}}, nil
	}

	adapter := newAdapterWithClient(cfg, eng, client, nil, "")
	adapter.retryInitial = 10 * time.Millisecond
	adapter.retryMax = 25 * time.Millisecond

	startBegin := time.Now()
	if err := adapter.Start(ctx); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}
	if elapsed := time.Since(startBegin); elapsed > 200*time.Millisecond {
		t.Fatalf("adapter.Start blocked for %v while traQ GetMe was stalled", elapsed)
	}

	select {
	case <-firstCallStarted:
	case <-time.After(time.Second):
		t.Fatalf("expected background GetMe to start")
	}
	close(releaseFirstCall)

	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := adapter.waitBootstrap(waitCtx); err != nil {
		t.Fatalf("waitBootstrap failed: %v", err)
	}

	if got := adapter.getBotUserID(); got != "bot-uuid" {
		t.Fatalf("botUserID = %q, want %q", got, "bot-uuid")
	}
	if !adapter.isBootstrapped() {
		t.Fatalf("expected adapter to be bootstrapped after maintenance recovery")
	}
	if got := adapter.lookupStampID([]string{"+1"}); got != "stamp-thumbsup" {
		t.Fatalf("stamp +1 = %q, want %q", got, "stamp-thumbsup")
	}
	posts := client.snapshotPosts()
	if len(posts) != 1 || posts[0].channelID != "ch-times" || posts[0].content != ":okita-nya:" {
		t.Fatalf("expected startup greeting once after recovery, got %+v", posts)
	}

	// Closing after successful bootstrap should post the shutdown message.
	if err := adapter.Close(); err != nil {
		t.Fatalf("adapter.Close: %v", err)
	}
	posts = client.snapshotPosts()
	if len(posts) != 2 || posts[1].content != ":neru-nya:" {
		t.Fatalf("expected shutdown greeting on close after bootstrap, got %+v", posts)
	}
}

func TestTraQCloseWhileUnderMaintenanceCancelsCleanlyWithoutShutdownMessage(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	cfg := config.Default()
	cfg.Paths.DataDir = filepath.Join(dir, "data")
	cfg.Paths.JobsDir = filepath.Join(dir, "jobs")
	cfg.Paths.ToolsDir = filepath.Join(dir, "tools")
	cfg.Paths.UVCacheDir = filepath.Join(dir, "uv-cache")
	cfg.Paths.JobSecretsFile = filepath.Join(dir, "data", "job_secrets.env")
	cfg.TraQ.Enabled = true
	cfg.TraQ.StartupChannelID = "ch-times"
	cfg.TraQ.StartupMessage = ":okita-nya:"
	cfg.TraQ.ShutdownMessage = ":neru-nya:"

	coreDB, err := db.Open(ctx, cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = coreDB.Close() })

	eng, err := core.NewEngine(cfg, coreDB)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	attemptStarted := make(chan struct{}, 1)
	client := &mockTraQClient{
		getMeFn: func(_ context.Context) (string, string, error) {
			select {
			case attemptStarted <- struct{}{}:
			default:
			}
			return "", "", errors.New("503 maintenance")
		},
	}

	adapter := newAdapterWithClient(cfg, eng, client, nil, "")
	adapter.retryInitial = 5 * time.Second // long backoff to prove Close cancels timer promptly
	adapter.retryMax = 10 * time.Second

	if err := adapter.Start(ctx); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}
	select {
	case <-attemptStarted:
	case <-time.After(time.Second):
		t.Fatalf("expected GetMe attempt during maintenance")
	}

	done := make(chan error, 1)
	go func() { done <- adapter.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("adapter.Close: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatalf("adapter.Close hung while waiting on maintenance retry backoff")
	}

	if posts := client.snapshotPosts(); len(posts) != 0 {
		t.Fatalf("expected no startup/shutdown posts when traQ never bootstrapped, got %+v", posts)
	}
}

func TestTraQWebSocketLoopRetriesAndStopsOnCancel(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	cfg := config.Default()
	cfg.Paths.DataDir = filepath.Join(dir, "data")
	cfg.Paths.JobsDir = filepath.Join(dir, "jobs")
	cfg.Paths.ToolsDir = filepath.Join(dir, "tools")
	cfg.Paths.UVCacheDir = filepath.Join(dir, "uv-cache")
	cfg.Paths.JobSecretsFile = filepath.Join(dir, "data", "job_secrets.env")
	cfg.TraQ.Enabled = true

	coreDB, err := db.Open(ctx, cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = coreDB.Close() })

	eng, err := core.NewEngine(cfg, coreDB)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	var attempts atomic.Int32
	connectedCh := make(chan struct{})
	disconnectCh := make(chan struct{})
	reconnectedCh := make(chan struct{})

	adapter := newAdapterWithClient(cfg, eng, nil, nil, "bot-uuid")
	adapter.retryInitial = 10 * time.Millisecond
	adapter.retryMax = 25 * time.Millisecond
	adapter.wsConnect = func() error {
		switch attempts.Add(1) {
		case 1, 2:
			return errors.New("dial failed: 503 maintenance")
		case 3:
			close(connectedCh)
			<-disconnectCh
			return nil // clean disconnect after connection
		case 4:
			close(reconnectedCh)
			return errors.New("temporary error after reconnect")
		default:
			return errors.New("stopped")
		}
	}

	if err := adapter.Start(ctx); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}

	select {
	case <-connectedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("websocket did not connect after maintenance retries (attempts=%d)", attempts.Load())
	}

	close(disconnectCh)
	select {
	case <-reconnectedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("websocket did not retry after disconnect (attempts=%d)", attempts.Load())
	}

	if err := adapter.Close(); err != nil {
		t.Fatalf("adapter.Close: %v", err)
	}
}

func TestTraQViaCoreSendMessageSignal(t *testing.T) {
	_, client, _, eng, _ := setupTraQTestEnv(t)
	ctx := context.Background()

	if !eng.HasEventEndpoint(core.CoreEventSendMessage) {
		t.Fatalf("expected %s to be registered on engine", core.CoreEventSendMessage)
	}

	beforeCount := len(client.snapshotPosts())

	if _, err := eng.EmitAgentEvent(ctx, core.CoreEventSendMessage, map[string]any{
		"channel": "traq_times",
		"message": "traq signal logical",
	}); err != nil {
		t.Fatalf("EmitAgentEvent traq_times: %v", err)
	}
	if _, err := eng.EmitAgentEvent(ctx, core.CoreEventSendMessage, map[string]any{
		"message": "traq signal default",
	}); err != nil {
		t.Fatalf("EmitAgentEvent default: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	posts := client.snapshotPosts()[beforeCount:]
	if len(posts) != 2 {
		t.Fatalf("posts count = %d, want 2: %+v", len(posts), posts)
	}
	for _, p := range posts {
		if p.channelID != "ch-times" {
			t.Fatalf("unexpected channelID %q in %+v", p.channelID, posts)
		}
	}

	msgs, err := eng.DB().ListRecentMessages(ctx, db.DefaultSessionID, 10, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Source != "traq" || msgs[0].Role != "assistant" {
		t.Fatalf("expected traq assistant timeline records, got %+v", msgs)
	}
}
