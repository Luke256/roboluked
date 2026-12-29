package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"roboluked/internal/config"
	"roboluked/internal/db"
	"roboluked/internal/llm"
)

const (
	ReplyActionReply  = "reply"
	ReplyActionReact  = "react"
	ReplyActionSilent = "silent"

	ToolNameReactMessage    = "react_message"
	ToolNameStaySilent      = "stay_silent"
	ToolNameEscalateModel   = "escalate_model"
	ToolNameNotifyProgress  = "notify_progress"
	ToolNameEnableOpsTools  = "enable_ops_tools"
	ToolNameEnableAuthoring = "enable_authoring"

	defaultChatMaxSteps     = 20
	maxAutoJobPrefetchCalls = 8
	maxAutoJobPrefetchChars = 32000
)

// ErrAgentMaxStepsExceeded is returned when an Agent tool loop hits its configured step cap
// and still attempts to invoke tools instead of returning a final answer.
var ErrAgentMaxStepsExceeded = errors.New("agent exceeded maximum tool-calling steps")

// Reply is the structured response action produced by the unified Agent (SPEC.md Section 8).
type Reply struct {
	Action   string `json:"action"`             // "reply", "react", "silent"
	Text     string `json:"text,omitempty"`     // when Action == "reply"
	Reaction string `json:"reaction,omitempty"` // when Action == "react" (e.g. "👍")
}

// AgentOption customizes Agent construction.
type AgentOption func(*Agent)

// WithAgentHTTPClient overrides the HTTP client used by the fetch_url tool.
func WithAgentHTTPClient(hc *http.Client) AgentOption {
	return func(a *Agent) {
		a.httpClient = hc
	}
}

// WithFetchMaxChars overrides the character truncation cap of fetch_url.
func WithFetchMaxChars(n int) AgentOption {
	return func(a *Agent) {
		if n > 0 {
			a.fetchMaxChars = n
		}
	}
}

// WithChatMaxSteps overrides the tool-calling loop cap for interactive chat.
func WithChatMaxSteps(n int) AgentOption {
	return func(a *Agent) {
		if n > 0 {
			a.chatMaxSteps = n
		}
	}
}

// Agent is the single unified LLM entity used for interactive chat, autonomous job runs
// (mode: "agent"), and companion-tone wrapping (mode: "llm_wrap").
type Agent struct {
	engine         *Engine
	cfg            *config.Config
	db             *db.DB
	jobs           *JobManager
	client         llm.Client
	router         *llm.Router
	tools          *ToolRegistry
	loc            *time.Location
	now            func() time.Time
	httpClient     *http.Client
	fetchMaxChars  int
	chatMaxSteps   int
	chatSessionsMu sync.Mutex
	chatSessions   map[string]*chatCacheSession
}

// NewAgent constructs a unified Agent wired to engine, a single llm.Client, and the standard ToolRegistry.
func NewAgent(eng *Engine, client llm.Client, opts ...AgentOption) (*Agent, error) {
	if eng == nil {
		return nil, errors.New("engine must not be nil")
	}
	if client == nil {
		return nil, errors.New("llm client must not be nil")
	}
	return newAgentInternal(eng, client, nil, opts...), nil
}

// NewAgentWithRouter constructs a unified Agent backed by a multi-model llm.Router.
func NewAgentWithRouter(eng *Engine, router *llm.Router, opts ...AgentOption) (*Agent, error) {
	if eng == nil {
		return nil, errors.New("engine must not be nil")
	}
	if router == nil {
		return nil, errors.New("llm router must not be nil")
	}
	return newAgentInternal(eng, nil, router, opts...), nil
}

func newAgentInternal(eng *Engine, client llm.Client, router *llm.Router, opts ...AgentOption) *Agent {
	chatMaxSteps := defaultChatMaxSteps
	if eng.Config() != nil && eng.Config().LLM.AgentMaxStepsChat > 0 {
		chatMaxSteps = eng.Config().LLM.AgentMaxStepsChat
	}
	a := &Agent{
		engine:        eng,
		cfg:           eng.Config(),
		db:            eng.DB(),
		jobs:          eng.Jobs(),
		client:        client,
		router:        router,
		loc:           eng.loc,
		now:           eng.now,
		fetchMaxChars: DefaultFetchMaxChars,
		chatMaxSteps:  chatMaxSteps,
		chatSessions:  make(map[string]*chatCacheSession),
	}
	for _, opt := range opts {
		opt(a)
	}
	a.tools = NewStandardToolRegistry(eng, a.httpClient, a.fetchMaxChars)
	bindWebSearchTool(a.tools, eng, a)
	return a
}

func (a *Agent) resolveTarget(mode string) (llm.ModelTarget, error) {
	if a.router != nil {
		return a.router.ForMode(mode)
	}
	if a.client == nil {
		return llm.ModelTarget{}, errors.New("llm client is not configured")
	}
	profile := config.DefaultLLMModelProfile
	model := ""
	if a.cfg != nil {
		if p, mc, ok := a.cfg.LLM.ModelForRoute(mode); ok {
			profile = p
			model = mc.Model
		} else {
			profile = a.cfg.LLM.RouteProfile(mode)
		}
	}
	return llm.ModelTarget{
		Profile: profile,
		Model:   model,
		Client:  a.client,
	}, nil
}

func (a *Agent) resolveTargetForProfile(mode, profileOverride string) (llm.ModelTarget, error) {
	p := strings.TrimSpace(profileOverride)
	if p == "" {
		return a.resolveTarget(mode)
	}
	if a.router != nil {
		return a.router.ForProfile(p)
	}
	if a.client == nil {
		return llm.ModelTarget{}, errors.New("llm client is not configured")
	}
	model := ""
	provider := ""
	if a.cfg != nil && len(a.cfg.LLM.Models) > 0 {
		mc, ok := a.cfg.LLM.Models[p]
		if !ok {
			return llm.ModelTarget{}, fmt.Errorf("llm profile %q not configured", p)
		}
		provider = mc.Provider
		model = mc.Model
	}
	return llm.ModelTarget{
		Profile:  p,
		Provider: provider,
		Model:    model,
		Client:   a.client,
	}, nil
}

func (a *Agent) escalationTarget(mode, currentProfile string) *llm.ModelTarget {
	if a.router == nil || mode == "llm_wrap" {
		return nil
	}
	t, ok := a.router.EscalateTarget(currentProfile)
	if !ok {
		return nil
	}
	return &t
}

type suppressModelFallbackKey struct{}

func withModelFallbackSuppressed(ctx context.Context) context.Context {
	return context.WithValue(ctx, suppressModelFallbackKey{}, true)
}

func isModelFallbackSuppressed(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(suppressModelFallbackKey{}).(bool)
	return v
}

// AutoJobProfileChain returns the ordered list of profile names to try for an autonomous job:
// the job's initial profile (meta.model_profile or the auto_job route) followed by any
// configured fallback chain. When no Router is attached (single-client mode), returns [""].
func (a *Agent) AutoJobProfileChain(job JobMeta) []string {
	if a == nil || a.router == nil {
		return []string{""}
	}
	startProfile := strings.TrimSpace(job.ModelProfile)
	if startProfile == "" {
		if t, err := a.router.ForMode("auto_job"); err == nil {
			startProfile = t.Profile
		}
	}
	if startProfile == "" {
		return []string{""}
	}
	chain := a.router.FallbackChain(startProfile)
	out := make([]string, 0, 1+len(chain))
	out = append(out, startProfile)
	for _, t := range chain {
		out = append(out, t.Profile)
	}
	return out
}

func (a *Agent) fallbackTarget(currentProfile string, failedProfiles map[string]bool) (llm.ModelTarget, bool) {
	if a.router == nil {
		return llm.ModelTarget{}, false
	}
	for _, candidate := range a.router.FallbackChain(currentProfile) {
		if failedProfiles[candidate.Profile] {
			continue
		}
		return candidate, true
	}
	return llm.ModelTarget{}, false
}

func (a *Agent) hasFallbackFor(profile string) bool {
	if a.router == nil {
		return false
	}
	return len(a.router.FallbackChain(profile)) > 0
}

func isSameUnderlyingModel(a, b llm.ModelTarget) bool {
	return a.Model != "" &&
		strings.EqualFold(a.Provider, b.Provider) &&
		strings.EqualFold(a.Model, b.Model)
}

// Tools returns the Agent's ToolRegistry.
func (a *Agent) Tools() *ToolRegistry {
	return a.tools
}

// RunChat executes the unified Agent for an interactive user message explicitly addressed to the bot.
// excludeMessageID optionally omits a just-inserted message ID from history lookup so it is not duplicated.
// Optional channelContext supplies ephemeral in-memory channel messages (such as third-party interruptions).
func (a *Agent) RunChat(ctx context.Context, userMessage string, excludeMessageID int64, channelContext ...ChannelContextMessage) (Reply, error) {
	return a.runInteractive(ctx, "chat", userMessage, excludeMessageID, channelContext)
}

// RunAmbientChat executes the unified Agent for an unaddressed user message in an always-respond channel,
// letting the model naturally choose between reply, emoji reaction, or silence.
// Optional channelContext supplies ephemeral in-memory channel messages (such as third-party interruptions).
func (a *Agent) RunAmbientChat(ctx context.Context, userMessage string, excludeMessageID int64, channelContext ...ChannelContextMessage) (Reply, error) {
	return a.runInteractive(ctx, "ambient_chat", userMessage, excludeMessageID, channelContext)
}

func (a *Agent) runInteractive(ctx context.Context, mode, userMessage string, excludeMessageID int64, channelContext []ChannelContextMessage) (Reply, error) {
	target, err := a.resolveTarget(mode)
	if err != nil {
		return Reply{}, err
	}
	escTarget := a.escalationTarget(mode, target.Profile)
	snap, err := a.loadPromptSnapshot(ctx, mode)
	if err != nil {
		return Reply{}, err
	}
	initialOpts := promptOptions{
		opsEnabled:       escTarget == nil,
		authoringEnabled: escTarget == nil,
	}
	sysPrompt := a.formatSystemPromptWithOptions(mode, snap, escTarget != nil, initialOpts)
	turnStartedAt := a.now().UTC()
	sessionKey := a.chatSessionKey(ctx, mode)
	sess := a.takeChatSession(sessionKey, sysPrompt, target.Model, turnStartedAt)

	turnOpts := turnMessageOptions{
		reminders: snap.reminders,
	}
	var (
		turnMsg          string
		priorMessages    []llm.Message
		buildFullTurnMsg func() (string, error)
	)
	if sess != nil {
		turnMsg, err = a.buildContinuationTurnUserMessage(ctx, mode, excludeMessageID, channelContext, userMessage, sess)
		if err != nil {
			return Reply{}, err
		}
		priorMessages = sess.messages
		buildFullTurnMsg = func() (string, error) {
			return a.buildTurnUserMessageWithOptions(ctx, mode, excludeMessageID, channelContext, userMessage, turnOpts)
		}
	} else {
		turnMsg, err = a.buildTurnUserMessageWithOptions(ctx, mode, excludeMessageID, channelContext, userMessage, turnOpts)
		if err != nil {
			return Reply{}, err
		}
	}

	rec := a.newTraceRecorder(mode, excludeMessageID, "", target.Model, sysPrompt, userMessage, turnMsg)
	loopRes, err := a.runToolLoop(ctx, mode, target, escTarget, snap, initialOpts, sysPrompt, priorMessages, turnMsg, buildFullTurnMsg, a.chatMaxSteps, rec)
	rec.finish(ctx, loopRes.reply, err)

	keepSession := err == nil &&
		!loopRes.escalated &&
		!loopRes.fellBack &&
		!loopRes.hitMaxRounds &&
		!loopRes.toolsExpanded &&
		(loopRes.reply.Action == ReplyActionReply || loopRes.reply.Action == ReplyActionReact || loopRes.reply.Action == ReplyActionSilent) &&
		len(loopRes.messages) > 0
	if keepSession {
		nextTurnCount := 1
		if sess != nil {
			nextTurnCount = sess.turnCount + 1
		}
		var ctxCopy []ChannelContextMessage
		if len(channelContext) > 0 {
			ctxCopy = append([]ChannelContextMessage(nil), channelContext...)
		}
		lastReplyText := ""
		if loopRes.reply.Action == ReplyActionReply {
			lastReplyText = loopRes.reply.Text
		}
		a.saveChatSession(sessionKey, &chatCacheSession{
			sysPrompt:            sysPrompt,
			model:                target.Model,
			messages:             loopRes.messages,
			turnCount:            nextTurnCount,
			lastTurnStartedAt:    turnStartedAt,
			lastUsedAt:           a.now().UTC(),
			lastExcludeMessageID: excludeMessageID,
			lastUserPrompt:       userMessage,
			lastReplyText:        lastReplyText,
			lastChannelCtx:       ctxCopy,
		})
	} else {
		a.clearChatSession(sessionKey)
	}
	return loopRes.reply, err
}

func isAllowedAutoJobPrefetchTool(name string) bool {
	switch strings.TrimSpace(name) {
	case "search_messages", "list_job_runs", "list_agent_traces",
		"query_store", "list_reminders", "list_stores", "inspect_store",
		"list_jobs", "list_tools":
		return true
	default:
		return false
	}
}

func (a *Agent) executeAutoJobPrefetch(ctx context.Context, specs []AutoJobPrefetchSpec) string {
	if len(specs) == 0 || a.tools == nil {
		return ""
	}
	var b strings.Builder
	executed := 0
	for _, spec := range specs {
		if executed >= maxAutoJobPrefetchCalls {
			break
		}
		toolName := strings.TrimSpace(spec.Tool)
		if !isAllowedAutoJobPrefetchTool(toolName) {
			log.Printf("agent: auto_job prefetch skipped disallowed tool %q", toolName)
			continue
		}
		executed++
		args := spec.Args
		if args == nil {
			args = map[string]any{}
		}
		argsJSON := "{}"
		if raw, err := json.Marshal(args); err == nil {
			argsJSON = string(raw)
		}
		out, err := a.tools.Execute(ctx, toolName, args)
		var entry strings.Builder
		fmt.Fprintf(&entry, "### %d. %s(%s)\n", executed, toolName, argsJSON)
		if err != nil {
			fmt.Fprintf(&entry, "error: %s\n\n", err.Error())
		} else if raw, mErr := json.Marshal(out); mErr == nil {
			fmt.Fprintf(&entry, "%s\n\n", string(raw))
		}
		if b.Len()+entry.Len() > maxAutoJobPrefetchChars {
			remaining := maxAutoJobPrefetchChars - b.Len()
			if remaining > 100 {
				b.WriteString(truncateRunes(entry.String(), remaining))
				b.WriteByte('\n')
			}
			break
		}
		b.WriteString(entry.String())
	}
	return strings.TrimSpace(b.String())
}

// RunAutoJob executes the unified Agent autonomously for a job with mode: "agent",
// strictly bounding tool-calling rounds by config llm.agent_max_steps_auto.
func (a *Agent) RunAutoJob(ctx context.Context, job JobMeta, out *ScriptOutput) (Reply, error) {
	target, err := a.resolveTargetForProfile("auto_job", job.ModelProfile)
	if err != nil {
		return Reply{}, err
	}
	escTarget := a.escalationTarget("auto_job", target.Profile)
	snap, err := a.loadPromptSnapshot(ctx, "auto_job")
	if err != nil {
		return Reply{}, err
	}
	var (
		enableAuthoring    bool
		skipRecentTimeline bool
		prefetchSection    string
	)
	if out != nil && out.AgentOptions != nil {
		enableAuthoring = out.AgentOptions.EnableAuthoring
		skipRecentTimeline = out.AgentOptions.SkipRecentTimeline
		if len(out.AgentOptions.Prefetch) > 0 {
			prefetchSection = a.executeAutoJobPrefetch(ctx, out.AgentOptions.Prefetch)
		}
	}
	// When no escalation target exists (e.g. strong/strong_flex auto_job), keep Layer 1 ops
	// enabled from step 1, while deferring heavy Layer 2 authoring rules+tools unless
	// explicitly pre-enabled (or auto-unlocked via read_job/read_tool/enable_authoring).
	initialOpts := promptOptions{
		opsEnabled:       true,
		authoringEnabled: escTarget == nil && enableAuthoring,
	}
	sysPrompt := a.formatSystemPromptWithOptions("auto_job", snap, escTarget != nil, initialOpts)

	var dataJSON string
	if out != nil && out.Data != nil {
		if b, err := json.Marshal(out.Data); err == nil {
			dataJSON = string(b)
		}
	}
	var prompt strings.Builder
	fmt.Fprintf(&prompt, "ジョブ「%s」(%s)が自律エージェントモード(mode: agent)で起動しました。\n", jobDisplayName(job), job.ID)
	if job.Description != "" {
		fmt.Fprintf(&prompt, "ジョブ概要: %s\n", job.Description)
	}
	if out != nil && out.Message != "" {
		fmt.Fprintf(&prompt, "ジョブメッセージ: %s\n", out.Message)
	}
	if dataJSON != "" {
		fmt.Fprintf(&prompt, "ジョブデータ(JSON): %s\n", dataJSON)
	}
	prompt.WriteString("必要であればツール（fetch_url 等）で深掘りし、ユーザーに知らせるべきなら通常のテキストで簡潔に返信し、通知不要なら stay_silent ツールを呼んで終了してください。")

	maxSteps := a.cfg.LLM.AgentMaxStepsAuto
	if maxSteps <= 0 {
		maxSteps = 5
	}
	userPrompt := prompt.String()
	var channelCtx []ChannelContextMessage
	if a.engine != nil {
		channelCtx = a.engine.SnapshotActiveChannelContexts(ctx, a.now())
	}
	turnMsg, err := a.buildTurnUserMessageWithOptions(ctx, "auto_job", 0, channelCtx, userPrompt, turnMessageOptions{
		reminders:          snap.reminders,
		skipRecentTimeline: skipRecentTimeline,
		prefetchSection:    prefetchSection,
	})
	if err != nil {
		return Reply{}, err
	}
	rec := a.newTraceRecorder("auto_job", 0, job.ID, target.Model, sysPrompt, userPrompt, turnMsg)
	loopRes, err := a.runToolLoop(ctx, "auto_job", target, escTarget, snap, initialOpts, sysPrompt, nil, turnMsg, nil, maxSteps, rec)
	rec.finish(ctx, loopRes.reply, err)
	return loopRes.reply, err
}

// WrapJobData formats structured job output into a natural companion-style message (mode: "llm_wrap")
// using a single tool-free LLM call.
func (a *Agent) WrapJobData(ctx context.Context, job JobMeta, out *ScriptOutput) (string, error) {
	target, err := a.resolveTarget("llm_wrap")
	if err != nil {
		return "", err
	}
	snap, err := a.loadPromptSnapshot(ctx, "llm_wrap")
	if err != nil {
		return "", err
	}
	sysPrompt := a.formatSystemPrompt("llm_wrap", snap, false)

	var dataJSON string
	if out != nil && out.Data != nil {
		if b, err := json.Marshal(out.Data); err == nil {
			dataJSON = string(b)
		}
	}
	var prompt strings.Builder
	fmt.Fprintf(&prompt, "ジョブ「%s」(%s)の結果を、親しみやすい相棒口調の簡潔な一言に整形してください（JSONではなく通常の本文のみ出力）。\n", jobDisplayName(job), job.ID)
	if out != nil && out.Message != "" {
		fmt.Fprintf(&prompt, "元メッセージ: %s\n", out.Message)
	}
	if dataJSON != "" {
		fmt.Fprintf(&prompt, "データ(JSON): %s\n", dataJSON)
	}

	userPrompt := prompt.String()
	turnMsg, err := a.buildTurnUserMessage(ctx, "llm_wrap", 0, nil, userPrompt)
	if err != nil {
		return "", err
	}
	rec := a.newTraceRecorder("llm_wrap", 0, job.ID, target.Model, sysPrompt, userPrompt, turnMsg)
	activeTarget := target
	failedProfiles := make(map[string]bool)
	var resp llm.GenerateResponse
	stepNum := 0
	for {
		stepNum++
		stepStart := time.Now()
		resp, err = activeTarget.Client.Generate(ctx, llm.GenerateRequest{
			SystemPrompt: sysPrompt,
			Messages:     []llm.Message{{Role: llm.RoleUser, Text: turnMsg}},
			Tools:        nil,
		})
		step := TraceStep{
			Step:       stepNum,
			Profile:    activeTarget.Profile,
			Model:      activeTarget.Model,
			DurationMS: time.Since(stepStart).Milliseconds(),
			Usage:      resp.Usage,
			Thoughts:   truncateTraceText(resp.Thoughts, rec.maxFieldChars),
			ModelText:  truncateTraceText(resp.Text, rec.maxFieldChars),
		}
		if err != nil {
			step.Error = err.Error()
			rec.recordStep(step)
			if ctx.Err() == nil && llm.IsTransientError(err) {
				failedProfiles[activeTarget.Profile] = true
				if nextTarget, ok := a.fallbackTarget(activeTarget.Profile, failedProfiles); ok {
					log.Printf("agent: llm_wrap transient error on profile %q (%s), falling back to %q (%s): %v",
						activeTarget.Profile, activeTarget.Model, nextTarget.Profile, nextTarget.Model, err)
					activeTarget = nextTarget
					continue
				}
			}
			rec.finish(ctx, Reply{}, err)
			return "", err
		}
		rec.recordStep(step)
		break
	}

	text := strings.TrimSpace(resp.Text)
	if text == "" {
		emptyErr := errors.New("llm_wrap returned empty response")
		rec.finish(ctx, Reply{}, emptyErr)
		return "", emptyErr
	}
	// If the model still wrapped its answer in Reply JSON, unwrap Text cleanly.
	if parsed, ok := tryParseReplyJSON(text); ok && parsed.Text != "" {
		text = parsed.Text
	}
	rec.finish(ctx, Reply{Action: ReplyActionReply, Text: text}, nil)
	return text, nil
}

// SearchWebResult holds a grounded web search summary and its source citations.
type SearchWebResult struct {
	Query   string                `json:"query"`
	Profile string                `json:"profile,omitempty"`
	Model   string                `json:"model,omitempty"`
	Answer  string                `json:"answer"`
	Sources []llm.GroundingSource `json:"sources,omitempty"`
	Usage   *llm.Usage            `json:"usage,omitempty"`
}

// SearchWeb executes a standalone Google Search grounded generation call via the
// configured "search" route (falling back to fast), isolated from custom
// Function Calling tools so it can be called repeatedly regardless of escalation state.
func (a *Agent) SearchWeb(ctx context.Context, query string) (SearchWebResult, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return SearchWebResult{}, errors.New("query must not be empty")
	}
	target, err := a.resolveTarget("search")
	if err != nil {
		return SearchWebResult{}, err
	}
	now := a.now()
	tz := "Asia/Tokyo"
	if a.cfg != nil && strings.TrimSpace(a.cfg.Timezone) != "" {
		tz = a.cfg.Timezone
	}
	sysPrompt := "あなたはWeb検索リサーチャーです。Google検索の結果に基づき、最新の事実と要点を簡潔にまとめてください。確認できなかったことは推測しないでください。"
	userPrompt := fmt.Sprintf("現在時刻: %s (%s)\n検索内容: %s", now.In(a.loc).Format(time.RFC3339), tz, q)

	activeTarget := target
	failedProfiles := make(map[string]bool)
	var resp llm.GenerateResponse
	for {
		callStart := time.Now()
		resp, err = activeTarget.Client.Generate(ctx, llm.GenerateRequest{
			SystemPrompt: sysPrompt,
			Messages:     []llm.Message{{Role: llm.RoleUser, Text: userPrompt}},
			GoogleSearch: true,
		})
		subCall := TraceSubLLMCall{
			Profile:      activeTarget.Profile,
			Model:        activeTarget.Model,
			DurationMS:   time.Since(callStart).Milliseconds(),
			Usage:        resp.Usage,
			SystemPrompt: sysPrompt,
			UserPrompt:   userPrompt,
		}
		if err != nil {
			subCall.Error = err.Error()
			recordSubLLMCall(ctx, subCall)
			if ctx.Err() == nil && llm.IsTransientError(err) {
				failedProfiles[activeTarget.Profile] = true
				if nextTarget, ok := a.fallbackTarget(activeTarget.Profile, failedProfiles); ok {
					log.Printf("agent: search transient error on profile %q (%s), falling back to %q (%s): %v",
						activeTarget.Profile, activeTarget.Model, nextTarget.Profile, nextTarget.Model, err)
					activeTarget = nextTarget
					continue
				}
			}
			return SearchWebResult{}, err
		}
		sources := resp.Sources
		if len(sources) > 10 {
			sources = sources[:10]
		}
		subCall.ResponseText = truncateTraceText(strings.TrimSpace(resp.Text), a.traceMaxFieldChars())
		subCall.Sources = sources
		recordSubLLMCall(ctx, subCall)
		return SearchWebResult{
			Query:   q,
			Profile: activeTarget.Profile,
			Model:   activeTarget.Model,
			Answer:  truncateRunes(strings.TrimSpace(resp.Text), 6000),
			Sources: sources,
			Usage:   resp.Usage,
		}, nil
	}
}
