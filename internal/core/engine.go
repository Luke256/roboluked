package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"roboluked/internal/config"
	"roboluked/internal/db"
	"roboluked/internal/llm"
)

var defaultAutoJobRetryDelays = []time.Duration{
	5 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
}

const (
	SystemEventPrefix            = "system."
	SystemEventEngineStarted     = "system.engine.started"
	SystemEventApprovalRequested = "system.approval.requested"
	SystemEventApprovalApproved  = "system.approval.approved"
	SystemEventApprovalRejected  = "system.approval.rejected"
)

var (
	ErrJobAlreadyRunning     = errors.New("job is already running")
	ErrEventDebounced        = errors.New("event debounced")
	ErrMaxEventDepthExceeded = errors.New("max_event_depth exceeded")
	ErrReservedEventName     = errors.New("event name uses reserved system. prefix")
)

// IsReservedSystemEvent reports whether eventName uses the engine-reserved "system." prefix.
func IsReservedSystemEvent(eventName string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(eventName)), SystemEventPrefix)
}

type eventDepthKey struct{}

// WithEventDepth returns a context annotated with the current event emission depth.
func WithEventDepth(ctx context.Context, depth int) context.Context {
	return context.WithValue(ctx, eventDepthKey{}, depth)
}

// EventDepth extracts the current event emission depth from ctx (0 for top-level events).
func EventDepth(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	if v, ok := ctx.Value(eventDepthKey{}).(int); ok && v > 0 {
		return v
	}
	return 0
}

// ScriptRunnerFunc matches RunScript's signature for dependency injection in tests if desired.
type ScriptRunnerFunc func(ctx context.Context, cfg *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error)

// ToolRunnerFunc matches RunToolScript's signature for dependency injection in tests if desired.
type ToolRunnerFunc func(ctx context.Context, cfg *config.Config, tool ToolMeta, input RunToolInput) (RunToolResult, error)

// ApprovalResult describes the promoted target of an approval request (either "job" or "tool").
type ApprovalResult struct {
	Kind string    // "job" or "tool"
	ID   string    // job ID or tool ID
	Name string    // display name
	Job  *JobMeta  // populated when Kind == "job"
	Tool *ToolMeta // populated when Kind == "tool"
}

// EngineOption customizes Engine construction (primarily for deterministic clocks or hooks).
type EngineOption func(*Engine)

// WithClock overrides the clock used across Engine, JobManager, Scheduler, and Dispatcher.
func WithClock(now func() time.Time) EngineOption {
	return func(e *Engine) {
		if now != nil {
			e.now = now
		}
	}
}

// WithScriptRunner overrides the script execution function (defaults to RunScript).
func WithScriptRunner(fn ScriptRunnerFunc) EngineOption {
	return func(e *Engine) {
		if fn != nil {
			e.runner = fn
		}
	}
}

// WithToolRunner overrides the custom tool execution function (defaults to RunToolScript).
func WithToolRunner(fn ToolRunnerFunc) EngineOption {
	return func(e *Engine) {
		if fn != nil {
			e.toolRunner = fn
		}
	}
}

// WithBusyRetryDelay overrides the retry interval when a `once` or `next_run`
// trigger fires while the same job is already running.
func WithBusyRetryDelay(d time.Duration) EngineOption {
	return func(e *Engine) {
		if d > 0 {
			e.busyRetryDelay = d
		}
	}
}

// WithAutoJobRetryDelays overrides the delayed retry backoff schedule used when an
// asynchronously triggered autonomous job (mode: "agent") encounters a transient LLM error.
// Passing an empty non-nil slice disables delayed retries.
func WithAutoJobRetryDelays(delays []time.Duration) EngineOption {
	return func(e *Engine) {
		if delays == nil {
			return
		}
		cp := make([]time.Duration, len(delays))
		copy(cp, delays)
		e.autoJobRetryDelays = cp
	}
}

// WithCoreSecrets registers Core-level secrets (Discord/traQ/LLM/Webhook tokens) so
// Engine redaction masks them alongside job_secrets.env without reading process env directly.
func WithCoreSecrets(secrets config.CoreSecrets) EngineOption {
	return func(e *Engine) {
		e.coreSecretValues = extractCoreSecretValues(secrets)
	}
}

// Engine is the central CoreAPI coordinator connecting JobManager, Scheduler,
// RunScript, Dispatcher, and frontends (Webhook / Discord / Web UI).
type Engine struct {
	cfg            *config.Config
	db             *db.DB
	jobs           *JobManager
	customTools    *CustomToolManager
	stores         *StoreManager
	attachments    *AttachmentManager
	channelContext *ChannelContextBuffer
	scheduler      *Scheduler
	dispatcher     *Dispatcher
	loc            *time.Location
	now            func() time.Time
	runner             ScriptRunnerFunc
	toolRunner         ToolRunnerFunc
	busyRetryDelay     time.Duration
	autoJobRetryDelays []time.Duration
	startedAt          time.Time
	coreSecretValues   []string

	agentMu sync.RWMutex
	agent   *Agent

	lifecycleMu sync.Mutex
	runCtx      context.Context
	runCancel   context.CancelFunc

	// Per-job multi-launch guard.
	runningMu sync.Mutex
	running   map[string]bool

	// Serializes casual notification limit checks + job_runs inserts so concurrent casual
	// jobs cannot race past cooldown or daily limits. Urgent notifications bypass this lock.
	casualDispatchMu sync.Mutex

	// Event debounce state keyed by event name.
	eventMu     sync.Mutex
	lastEventAt map[string]time.Time

	// Registered adapter signal endpoints keyed by event name (e.g. "adapter.discord.send_message").
	endpointsMu    sync.RWMutex
	eventEndpoints map[string]EventEndpoint

	// Code-free one-shot reminder timers keyed by reminder ID.
	reminderMu      sync.Mutex
	reminderCancels map[int64]context.CancelFunc
	reminderWG      sync.WaitGroup

	// Tracks all in-flight asynchronous executions (scheduled triggers + emitted events).
	tasksMu     sync.Mutex
	activeTasks int
	idleCh      chan struct{}
}

// NewEngine initializes the Core Engine with its JobManager, Dispatcher, and Scheduler.
func NewEngine(cfg *config.Config, coreDB *db.DB, opts ...EngineOption) (*Engine, error) {
	if cfg == nil {
		return nil, errors.New("config must not be nil")
	}
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return nil, fmt.Errorf("load timezone %q: %w", cfg.Timezone, err)
	}

	idleCh := make(chan struct{})
	close(idleCh)

	autoJobRetryDelays := cfg.LLM.ParsedAutoJobRetryDelays()
	if autoJobRetryDelays == nil {
		autoJobRetryDelays = append([]time.Duration(nil), defaultAutoJobRetryDelays...)
	}

	e := &Engine{
		cfg:                cfg,
		db:                 coreDB,
		loc:                loc,
		now:                time.Now,
		runner:             RunScript,
		toolRunner:         RunToolScript,
		busyRetryDelay:     1 * time.Second,
		autoJobRetryDelays: autoJobRetryDelays,
		running:            make(map[string]bool),
		lastEventAt:        make(map[string]time.Time),
		eventEndpoints:     make(map[string]EventEndpoint),
		reminderCancels:    make(map[int64]context.CancelFunc),
		idleCh:             idleCh,
	}
	for _, opt := range opts {
		opt(e)
	}
	e.startedAt = e.now().UTC()

	jm, err := NewJobManager(cfg, coreDB, e.now)
	if err != nil {
		return nil, err
	}
	jm.SetExtraRedactionSecrets(e.coreSecretValues)
	tm, err := NewCustomToolManager(cfg, coreDB, e.now)
	if err != nil {
		return nil, err
	}
	tm.SetExtraRedactionSecrets(e.coreSecretValues)
	sm, err := NewStoreManager(cfg, coreDB, jm, tm, e.now)
	if err != nil {
		return nil, err
	}
	am, err := NewAttachmentManager(cfg, coreDB, e.now)
	if err != nil {
		return nil, err
	}
	disp, err := NewDispatcher(cfg, coreDB, e.now)
	if err != nil {
		return nil, err
	}
	e.jobs = jm
	e.customTools = tm
	e.stores = sm
	e.attachments = am
	e.channelContext = NewChannelContextBuffer(DefaultChannelContextMaxEntries, DefaultChannelContextMaxContentRunes)
	e.dispatcher = disp
	e.scheduler = NewScheduler(jm, loc, e.now, e.onScheduledTrigger, e.onExpiredOnce)
	e.registerBuiltinEventEndpoints()
	return e, nil
}

func (e *Engine) Config() *config.Config          { return e.cfg }
func (e *Engine) DB() *db.DB                      { return e.db }
func (e *Engine) Jobs() *JobManager               { return e.jobs }
func (e *Engine) CustomTools() *CustomToolManager { return e.customTools }
func (e *Engine) Stores() *StoreManager           { return e.stores }
func (e *Engine) Attachments() *AttachmentManager { return e.attachments }
func (e *Engine) Scheduler() *Scheduler           { return e.scheduler }
func (e *Engine) Dispatcher() *Dispatcher         { return e.dispatcher }
func (e *Engine) Location() *time.Location        { return e.loc }
func (e *Engine) Now() time.Time                  { return e.now() }
func (e *Engine) StartedAt() time.Time            { return e.startedAt }

func (e *Engine) redactionSecrets() []string {
	if e == nil {
		return nil
	}
	var jobSecretsPath string
	if e.cfg != nil {
		jobSecretsPath = e.cfg.Paths.JobSecretsFile
	}
	return collectSecretValuesForRedaction(jobSecretsPath, e.coreSecretValues)
}

// ListActiveMemories purges expired memories and returns all active memories ordered by ID.
func (e *Engine) ListActiveMemories(ctx context.Context) ([]db.Memory, error) {
	if e.db == nil {
		return nil, nil
	}
	now := e.now().UTC()
	e.purgeExpiredMemories(ctx, now)
	return e.db.ListActiveMemories(ctx, now)
}

// ListMemories returns memories ordered newest first. Unless includeExpired is true,
// expired memories are purged before querying.
func (e *Engine) ListMemories(ctx context.Context, includeExpired bool) ([]db.Memory, error) {
	if e.db == nil {
		return nil, nil
	}
	now := e.now().UTC()
	if !includeExpired {
		e.purgeExpiredMemories(ctx, now)
	}
	return e.db.ListMemories(ctx, includeExpired, now)
}

func (e *Engine) purgeExpiredMemories(ctx context.Context, now time.Time) {
	if e.db == nil {
		return
	}
	if _, err := e.db.PurgeExpiredMemories(ctx, now); err != nil {
		log.Printf("engine: purge expired memories failed: %v", err)
	}
}

// SetAgent attaches the unified Agent used for chat, mode="agent", and mode="llm_wrap".
func (e *Engine) SetAgent(a *Agent) {
	e.agentMu.Lock()
	e.agent = a
	e.agentMu.Unlock()
}

// Agent returns the configured unified Agent (or nil if not attached).
func (e *Engine) Agent() *Agent {
	e.agentMu.RLock()
	defer e.agentMu.RUnlock()
	return e.agent
}

// RegisterSink attaches a FrontendSink to receive notifications and approval prompts.
// If sink also implements EventEndpointRegistrar, its adapter signal endpoints are registered automatically.
func (e *Engine) RegisterSink(sink FrontendSink) {
	e.dispatcher.RegisterSink(sink)
	if registrar, ok := sink.(EventEndpointRegistrar); ok && registrar != nil {
		for _, ep := range registrar.EventEndpoints() {
			if err := e.RegisterEventEndpoint(ep); err != nil {
				log.Printf("engine: register event endpoint %q from sink %q failed: %v", ep.Name, sink.Name(), err)
			}
		}
	}
}

// RegisterEventEndpoint registers a Core ("core.*") or adapter ("adapter.*") signal endpoint.
func (e *Engine) RegisterEventEndpoint(ep EventEndpoint) error {
	ep.Name = strings.TrimSpace(ep.Name)
	if err := ValidateEventEndpointName(ep.Name); err != nil {
		return err
	}
	if ep.Handler == nil {
		return fmt.Errorf("event endpoint %q must provide a non-nil handler", ep.Name)
	}
	ep.Adapter = strings.TrimSpace(ep.Adapter)
	if ep.Adapter == "" {
		if IsCoreEvent(ep.Name) {
			ep.Adapter = "core"
		} else {
			parts := strings.Split(ep.Name, ".")
			if len(parts) >= 2 {
				ep.Adapter = parts[1]
			}
		}
	}
	ep.Description = strings.TrimSpace(ep.Description)
	if ep.PayloadSchema != nil {
		ep.PayloadSchema = cloneJSONMap(ep.PayloadSchema)
	}

	e.endpointsMu.Lock()
	if e.eventEndpoints == nil {
		e.eventEndpoints = make(map[string]EventEndpoint)
	}
	e.eventEndpoints[ep.Name] = ep
	e.endpointsMu.Unlock()
	return nil
}

func (e *Engine) registerBuiltinEventEndpoints() {
	if err := e.RegisterEventEndpoint(EventEndpoint{
		Name:        CoreEventSendMessage,
		Adapter:     "core",
		Description: "Send a message to one or more configured logical channels via Dispatcher (handles Discord/traQ/multi-target routing, priority/quiet-hours control for casual, and timeline recording just like normal outgoing messages).",
		PayloadSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message": map[string]any{
					"type":        "string",
					"description": "Message text to send.",
				},
				"channel": map[string]any{
					"type":        "string",
					"description": "Optional logical channel name (e.g. 'discord_main', 'traq_times'). Defaults to the configured default channel when omitted.",
				},
				"channels": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional list of logical channel names to send to.",
				},
				"priority": map[string]any{
					"type":        "string",
					"enum":        []string{PriorityUrgent, PriorityCasual},
					"description": "Optional delivery priority: 'urgent' (default, sends immediately) or 'casual' (subject to quiet hours, cooldown, and daily limit).",
				},
			},
			"required": []string{"message"},
		},
		Validate: e.validateSendMessageSignalPayload,
		Handler:  e.handleSendMessageSignal,
	}); err != nil {
		log.Printf("engine: register builtin endpoint %q failed: %v", CoreEventSendMessage, err)
	}
}

func (e *Engine) validateSendMessageSignalPayload(ctx context.Context, payload map[string]any) error {
	_, _, _, err := e.parseSendMessageSignalPayload(ctx, payload)
	return err
}

func (e *Engine) parseSendMessageSignalPayload(ctx context.Context, payload map[string]any) ([]string, string, string, error) {
	if payload == nil {
		return nil, "", "", errors.New("payload must not be empty")
	}
	rawMsg, ok := payload["message"]
	if !ok {
		return nil, "", "", errors.New("payload.message is required")
	}
	msg, ok := rawMsg.(string)
	if !ok || strings.TrimSpace(msg) == "" {
		return nil, "", "", errors.New("payload.message must be a non-empty string")
	}

	priority := PriorityUrgent
	if rawPrio, exists := payload["priority"]; exists && rawPrio != nil {
		pStr, ok := rawPrio.(string)
		if !ok {
			return nil, "", "", errors.New("payload.priority must be a string")
		}
		pStr = strings.ToLower(strings.TrimSpace(pStr))
		if pStr != "" {
			if pStr != PriorityUrgent && pStr != PriorityCasual {
				return nil, "", "", fmt.Errorf("payload.priority must be %q or %q, got %q", PriorityUrgent, PriorityCasual, pStr)
			}
			priority = pStr
		}
	}

	var requested []string
	seen := make(map[string]struct{})
	addChannel := func(raw string) {
		ch := strings.TrimSpace(raw)
		if ch == "" {
			return
		}
		if _, dup := seen[ch]; dup {
			return
		}
		seen[ch] = struct{}{}
		requested = append(requested, ch)
	}
	if rawChannels, exists := payload["channels"]; exists && rawChannels != nil {
		list, err := stringSliceArg(rawChannels)
		if err != nil {
			return nil, "", "", fmt.Errorf("payload.channels: %w", err)
		}
		for _, ch := range list {
			addChannel(ch)
		}
	}
	if rawChannel, exists := payload["channel"]; exists && rawChannel != nil {
		ch, ok := rawChannel.(string)
		if !ok {
			return nil, "", "", errors.New("payload.channel must be a string")
		}
		addChannel(ch)
	}

	caller := signalCallerFromContext(ctx)
	if len(requested) == 0 {
		if caller.Kind == "job" && len(caller.AllowedChannels) > 0 {
			addChannel(caller.AllowedChannels[0])
		} else {
			addChannel(e.cfg.DefaultNotificationChannel())
		}
	}

	if e.cfg != nil && e.cfg.HasConfiguredChannels() {
		known := e.cfg.AllLogicalChannels()
		for _, ch := range requested {
			if _, ok := known[ch]; !ok {
				return nil, "", "", fmt.Errorf("unknown logical channel %q", ch)
			}
		}
	}

	if caller.Kind == "job" && len(caller.AllowedChannels) > 0 {
		for _, ch := range requested {
			if !containsString(caller.AllowedChannels, ch) {
				return nil, "", "", fmt.Errorf("channel %q is not allowed for job %q (allowed_channels: [%s])",
					ch, caller.ID, strings.Join(caller.AllowedChannels, ", "))
			}
		}
	}

	return requested, msg, priority, nil
}

func (e *Engine) handleSendMessageSignal(ctx context.Context, _ string, payload map[string]any) error {
	targetChannels, msg, priority, err := e.parseSendMessageSignalPayload(ctx, payload)
	if err != nil {
		return err
	}
	caller := signalCallerFromContext(ctx)
	now := e.now().UTC()

	notif := Notification{
		Channel:  targetChannels[0],
		Priority: priority,
		Message:  msg,
	}
	if caller.Kind == "job" && caller.ID != "" {
		notif.JobID = caller.ID
	}

	isCasual := priority != PriorityUrgent
	if isCasual {
		e.casualDispatchMu.Lock()
	}
	dRes, dErr := e.dispatcher.DispatchNotificationChannels(ctx, notif, targetChannels)
	if dRes.Delivered && e.db != nil {
		rec := db.Message{
			SessionID: db.DefaultSessionID,
			Channel:   strings.Join(targetChannels, ","),
			Content:   msg,
			CreatedAt: now,
		}
		if caller.Kind == "job" && caller.ID != "" {
			jobID := caller.ID
			rec.Role = "job_notification"
			rec.Source = "job"
			rec.JobID = &jobID
		} else {
			rec.Role = "assistant"
			rec.Source = e.resolveTimelineSourceForChannels(targetChannels, priority, caller.OriginSource)
		}
		if _, insErr := e.db.InsertMessage(ctx, rec); insErr != nil {
			log.Printf("engine: record core.send_message timeline failed: %v", insErr)
		}
	}
	if isCasual {
		e.casualDispatchMu.Unlock()
	}

	if dRes.SuppressedReason != "" {
		log.Printf("engine: core.send_message suppressed (%s) channels=%v", dRes.SuppressedReason, targetChannels)
	}
	return dErr
}

func (e *Engine) resolveTimelineSourceForChannels(channels []string, priority, originSource string) string {
	var frontends []string
	seen := make(map[string]struct{})
	if e.cfg != nil && e.cfg.HasConfiguredChannels() {
		for _, ch := range channels {
			targets, ok := e.cfg.ResolveChannelTargets(ch, priority)
			if !ok {
				continue
			}
			for _, t := range targets {
				fe := strings.ToLower(strings.TrimSpace(t.Frontend))
				if fe == "" {
					continue
				}
				if _, dup := seen[fe]; dup {
					continue
				}
				seen[fe] = struct{}{}
				frontends = append(frontends, fe)
			}
		}
	}
	if len(frontends) == 1 {
		return frontends[0]
	}
	if src := strings.ToLower(strings.TrimSpace(originSource)); src != "" {
		return src
	}
	if len(frontends) > 0 {
		return frontends[0]
	}
	return "web"
}

// EventEndpoints returns metadata copies of all registered adapter signal endpoints sorted by name.
func (e *Engine) EventEndpoints() []EventEndpoint {
	e.endpointsMu.RLock()
	out := make([]EventEndpoint, 0, len(e.eventEndpoints))
	for _, ep := range e.eventEndpoints {
		copyEP := EventEndpoint{
			Name:        ep.Name,
			Adapter:     ep.Adapter,
			Description: ep.Description,
		}
		if ep.PayloadSchema != nil {
			copyEP.PayloadSchema = cloneJSONMap(ep.PayloadSchema)
		}
		out = append(out, copyEP)
	}
	e.endpointsMu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// HasEventEndpoint reports whether an adapter signal endpoint with name is registered.
func (e *Engine) HasEventEndpoint(name string) bool {
	_, ok := e.lookupEventEndpoint(name)
	return ok
}

func (e *Engine) lookupEventEndpoint(name string) (EventEndpoint, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return EventEndpoint{}, false
	}
	e.endpointsMu.RLock()
	ep, ok := e.eventEndpoints[name]
	e.endpointsMu.RUnlock()
	return ep, ok
}

// Start begins scheduling active jobs and enables background task execution.
func (e *Engine) Start(ctx context.Context) error {
	e.lifecycleMu.Lock()
	if e.runCtx == nil {
		e.runCtx, e.runCancel = context.WithCancel(ctx)
	}
	runCtx := e.runCtx
	e.lifecycleMu.Unlock()

	HardenSandboxPaths(e.cfg)

	if e.attachments != nil {
		if err := e.attachments.Cleanup(runCtx); err != nil {
			log.Printf("engine: initial attachment cleanup failed: %v", err)
		}
	}
	if removed, err := e.jobs.CleanupAllArchivedOnce(); err != nil {
		log.Printf("engine: initial archived-once job cleanup failed: %v", err)
	} else if len(removed) > 0 {
		log.Printf("engine: cleaned up archived once jobs on startup: %v", removed)
	}

	if err := e.scheduler.Start(runCtx); err != nil {
		return err
	}
	if err := e.startReminders(runCtx); err != nil {
		e.scheduler.Stop()
		return err
	}
	e.emitSystemEvent(runCtx, SystemEventEngineStarted, map[string]any{
		"started_at": e.now().In(e.loc).Format(time.RFC3339),
		"timezone":   e.cfg.Timezone,
	})
	return nil
}

// Stop halts the scheduler, cancels in-flight background jobs, and waits for completion.
func (e *Engine) Stop() {
	e.scheduler.Stop()
	e.stopReminders()

	e.lifecycleMu.Lock()
	cancel := e.runCancel
	e.runCancel = nil
	e.runCtx = nil
	e.lifecycleMu.Unlock()

	if cancel != nil {
		cancel()
	}
	_ = e.WaitIdle(context.Background())
}

// WaitIdle blocks until all asynchronously triggered jobs (and cascaded emit_events) finish,
// or ctx is canceled.
func (e *Engine) WaitIdle(ctx context.Context) error {
	for {
		e.tasksMu.Lock()
		if e.activeTasks == 0 {
			e.tasksMu.Unlock()
			return nil
		}
		ch := e.idleCh
		e.tasksMu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (e *Engine) baseContext() context.Context {
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	if e.runCtx != nil {
		return e.runCtx
	}
	return context.Background()
}

func (e *Engine) beginAsyncTask() {
	e.tasksMu.Lock()
	if e.activeTasks == 0 {
		e.idleCh = make(chan struct{})
	}
	e.activeTasks++
	e.tasksMu.Unlock()
}

func (e *Engine) endAsyncTask() {
	e.tasksMu.Lock()
	e.activeTasks--
	if e.activeTasks == 0 {
		close(e.idleCh)
	}
	e.tasksMu.Unlock()
}

func (e *Engine) tryAcquireJobRun(jobID string) bool {
	e.runningMu.Lock()
	defer e.runningMu.Unlock()
	if e.running[jobID] {
		return false
	}
	e.running[jobID] = true
	return true
}

func (e *Engine) releaseJobRun(jobID string) {
	e.runningMu.Lock()
	delete(e.running, jobID)
	e.runningMu.Unlock()
}

func (e *Engine) onScheduledTrigger(jobID, triggerType string) {
	e.beginAsyncTask()
	ctx := e.baseContext()
	go func() {
		defer e.endAsyncTask()
		for {
			_, err := e.ExecuteJob(ctx, jobID, RunScriptInput{Trigger: triggerType})
			if err == nil {
				return
			}
			if errors.Is(err, ErrJobAlreadyRunning) && (triggerType == "once" || triggerType == "next_run") {
				log.Printf("engine: job %q (%s) busy; retrying in %s", jobID, triggerType, e.busyRetryDelay)
				timer := time.NewTimer(e.busyRetryDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				if triggerType == "next_run" {
					if meta, gErr := e.jobs.GetJob(jobID); gErr == nil && (meta.State.NextRunAt == nil || meta.State.NextRunAt.After(e.now())) {
						return
					}
				}
				continue
			}
			if errors.Is(err, ErrJobAlreadyRunning) {
				log.Printf("engine: skipped overlapping scheduled job %q (%s): already running", jobID, triggerType)
			} else {
				log.Printf("engine: scheduled job %q (%s) failed: %v", jobID, triggerType, err)
			}
			return
		}
	}()
}

func (e *Engine) onExpiredOnce(job JobMeta, scheduledAt time.Time) {
	e.beginAsyncTask()
	ctx := e.baseContext()
	go func() {
		defer e.endAsyncTask()

		if !e.tryAcquireJobRun(job.ID) {
			return
		}
		defer e.releaseJobRun(job.ID)

		updated, archived, err := e.jobs.ArchiveExpiredOnce(job.ID, scheduledAt)
		if err != nil {
			log.Printf("engine: failed to archive expired once job %q: %v", job.ID, err)
			return
		}
		if !archived {
			// Job was already replaced, archived, or modified before this async handler ran.
			return
		}
		e.scheduler.SyncJob(updated)

		msg := fmt.Sprintf("単発ジョブ「%s」(%s)は予定時刻(%s)から1時間以上経過していたため、実行せず自動削除しました。",
			jobDisplayName(updated), updated.ID, scheduledAt.In(e.loc).Format(time.RFC3339))

		sysCh := e.cfg.SystemLogNotificationChannel()
		res, err := e.dispatcher.DispatchNotification(ctx, Notification{
			JobID:    updated.ID,
			Channel:  sysCh,
			Priority: PriorityUrgent,
			Message:  msg,
		})
		if err != nil {
			log.Printf("engine: failed to dispatch expired-once notice for %q: %v", updated.ID, err)
		}
		if res.Delivered && e.db != nil {
			jobID := updated.ID
			_, _ = e.db.InsertMessage(ctx, db.Message{
				SessionID: db.DefaultSessionID,
				Role:      "job_notification",
				Source:    "job",
				Channel:   sysCh,
				JobID:     &jobID,
				Content:   msg,
				CreatedAt: e.now().UTC(),
			})
		}

		if IsOnceOnlyTriggers(updated.Triggers) {
			if cleaned, cErr := e.jobs.CleanupArchivedOnce(updated.ID); cErr != nil {
				log.Printf("engine: cleanup expired once job %q failed: %v", updated.ID, cErr)
			} else if cleaned {
				e.scheduler.RemoveJob(updated.ID)
				log.Printf("engine: auto-deleted expired once job %q", updated.ID)
			}
		}
	}()
}

// RequestApproval creates a pending approval record in core.db and notifies all FrontendSinks.
func (e *Engine) RequestApproval(ctx context.Context, jobID, summary, payloadJSON string) (db.Approval, error) {
	approval, err := e.jobs.CreateApprovalRequest(ctx, jobID, summary, payloadJSON)
	if err != nil {
		return db.Approval{}, err
	}
	dispatchErr := e.dispatcher.DispatchApprovalRequest(ctx, ApprovalPrompt{
		RequestID: approval.RequestID,
		JobID:     approval.JobID,
		Channel:   e.cfg.ApprovalNotificationChannel(),
		Summary:   approval.Summary,
		Payload:   approval.PayloadJSON,
	})
	e.emitSystemEvent(ctx, SystemEventApprovalRequested, map[string]any{
		"request_id":   approval.RequestID,
		"kind":         "job",
		"target_id":    approval.JobID,
		"summary":      redactStringWithSecrets(approval.Summary, e.redactionSecrets()),
		"requested_at": approval.CreatedAt.In(e.loc).Format(time.RFC3339),
	})
	if dispatchErr != nil {
		return approval, dispatchErr
	}
	return approval, nil
}

// Approve atomically approves a pending request, promotes draft files (backing up to *.prev),
// and reloads the job in Scheduler.
func (e *Engine) Approve(ctx context.Context, requestID, resolvedBy string) (JobMeta, error) {
	meta, err := e.jobs.PromoteDraft(ctx, requestID, resolvedBy)
	if err != nil {
		return JobMeta{}, err
	}
	if e.stores != nil && len(meta.Stores) > 0 {
		if err := e.stores.EnsureRWDeclaredStores(ctx, meta.Stores); err != nil {
			log.Printf("engine: ensure rw stores for approved job %q failed: %v", meta.ID, err)
		}
	}
	log.Printf("engine: approved request %q by %s -> promoted job %q (status=%s triggers=%q)",
		requestID, resolvedBy, meta.ID, meta.Status, FormatTriggersSummary(meta.Triggers))
	e.scheduler.SyncJob(meta)
	var summary string
	if e.db != nil {
		if ap, apErr := e.db.GetApproval(ctx, requestID); apErr == nil {
			summary = redactStringWithSecrets(ap.Summary, e.redactionSecrets())
		}
	}
	e.emitSystemEvent(ctx, SystemEventApprovalApproved, map[string]any{
		"request_id":  requestID,
		"kind":        "job",
		"target_id":   meta.ID,
		"name":        meta.Name,
		"summary":     summary,
		"resolved_by": resolvedBy,
		"resolved_at": e.now().In(e.loc).Format(time.RFC3339),
	})
	return meta, nil
}

// ApproveRequest atomically approves a pending job or custom tool approval request,
// promotes its draft files, and returns a unified ApprovalResult.
func (e *Engine) ApproveRequest(ctx context.Context, requestID, resolvedBy string) (ApprovalResult, error) {
	if e.db == nil {
		return ApprovalResult{}, errors.New("core db is not configured")
	}
	ap, err := e.db.GetApproval(ctx, requestID)
	if err != nil {
		return ApprovalResult{}, err
	}
	if _, isTool := ParseToolApprovalTarget(ap.JobID); isTool {
		meta, err := e.customTools.PromoteDraft(ctx, requestID, resolvedBy)
		if err != nil {
			return ApprovalResult{}, err
		}
		if e.stores != nil && len(meta.Stores) > 0 {
			if err := e.stores.EnsureRWDeclaredStores(ctx, meta.Stores); err != nil {
				log.Printf("engine: ensure rw stores for approved tool %q failed: %v", meta.ID, err)
			}
		}
		log.Printf("engine: approved tool request %q by %s -> promoted tool %q (status=%s accepts_attachments=%t)",
			requestID, resolvedBy, meta.ID, meta.Status, meta.AcceptsAttachments)
		e.emitSystemEvent(ctx, SystemEventApprovalApproved, map[string]any{
			"request_id":  requestID,
			"kind":        "tool",
			"target_id":   meta.ID,
			"name":        meta.Name,
			"summary":     redactStringWithSecrets(ap.Summary, e.redactionSecrets()),
			"resolved_by": resolvedBy,
			"resolved_at": e.now().In(e.loc).Format(time.RFC3339),
		})
		return ApprovalResult{
			Kind: "tool",
			ID:   meta.ID,
			Name: meta.Name,
			Tool: &meta,
		}, nil
	}
	meta, err := e.Approve(ctx, requestID, resolvedBy)
	if err != nil {
		return ApprovalResult{}, err
	}
	return ApprovalResult{
		Kind: "job",
		ID:   meta.ID,
		Name: meta.Name,
		Job:  &meta,
	}, nil
}

// RequestToolApproval creates a pending approval record for a custom tool draft and notifies all FrontendSinks.
func (e *Engine) RequestToolApproval(ctx context.Context, toolID, summary, payloadJSON string) (db.Approval, error) {
	approval, err := e.customTools.CreateApprovalRequest(ctx, toolID, summary, payloadJSON)
	if err != nil {
		return db.Approval{}, err
	}
	dispatchErr := e.dispatcher.DispatchApprovalRequest(ctx, ApprovalPrompt{
		RequestID: approval.RequestID,
		JobID:     approval.JobID,
		Channel:   e.cfg.ApprovalNotificationChannel(),
		Summary:   approval.Summary,
		Payload:   approval.PayloadJSON,
	})
	e.emitSystemEvent(ctx, SystemEventApprovalRequested, map[string]any{
		"request_id":   approval.RequestID,
		"kind":         "tool",
		"target_id":    toolID,
		"summary":      redactStringWithSecrets(approval.Summary, e.redactionSecrets()),
		"requested_at": approval.CreatedAt.In(e.loc).Format(time.RFC3339),
	})
	if dispatchErr != nil {
		return approval, dispatchErr
	}
	return approval, nil
}

// DiscardToolDraft removes saved draft files for toolID and marks pending tool approvals as revised.
func (e *Engine) DiscardToolDraft(ctx context.Context, toolID, resolvedBy string) (bool, error) {
	return e.customTools.DiscardDraft(ctx, toolID, resolvedBy)
}

// DisableTool transitions a custom tool to disabled status so Agent cannot invoke it.
func (e *Engine) DisableTool(toolID string) (ToolMeta, error) {
	return e.customTools.DisableTool(toolID)
}

// EnableTool transitions a custom tool back to active status.
func (e *Engine) EnableTool(toolID string) (ToolMeta, error) {
	return e.customTools.EnableTool(toolID)
}

// RollbackTool restores a custom tool from its *.prev backup files.
func (e *Engine) RollbackTool(toolID string) (ToolMeta, error) {
	meta, err := e.customTools.RollbackTool(toolID)
	if err != nil {
		return ToolMeta{}, err
	}
	log.Printf("engine: rolled back tool %q from .prev backup (status=%s)", meta.ID, meta.Status)
	return meta, nil
}

// DeleteTool removes a custom tool directory completely.
// Deletion is refused when any job (production or draft) still references toolID in allowed_tools.
func (e *Engine) DeleteTool(ctx context.Context, toolID, resolvedBy string) error {
	if err := ValidateToolID(toolID); err != nil {
		return err
	}
	if refs := e.ToolJobReferences(toolID); len(refs) > 0 {
		labels := make([]string, 0, len(refs))
		for _, ref := range refs {
			if ref.Draft {
				labels = append(labels, ref.JobID+"(draft)")
			} else {
				labels = append(labels, ref.JobID)
			}
		}
		return fmt.Errorf("%w: %s is referenced by jobs [%s]", ErrToolInUse, toolID, strings.Join(labels, ", "))
	}
	if err := e.customTools.DeleteTool(ctx, toolID, resolvedBy); err != nil {
		return err
	}
	log.Printf("engine: deleted tool %q (by=%s)", toolID, resolvedBy)
	return nil
}

// DryRunCustomTool executes a custom tool in dry_run mode (without exposing real attachment files).
func (e *Engine) DryRunCustomTool(ctx context.Context, toolID string, input RunToolInput, attachmentIDs []string) (RunToolResult, error) {
	input.DryRun = true
	dir, err := e.customTools.ToolDir(toolID)
	if err != nil {
		return RunToolResult{}, err
	}
	var tool ToolMeta
	if input.UseDraft && fileExists(filepath.Join(dir, "meta.draft.json")) {
		tool, err = LoadToolMeta(filepath.Join(dir, "meta.draft.json"))
		if err != nil {
			return RunToolResult{}, err
		}
	} else {
		tool, err = e.customTools.GetTool(toolID)
		if err != nil {
			return RunToolResult{}, err
		}
	}
	if len(attachmentIDs) > 0 {
		if !tool.AcceptsAttachments {
			return RunToolResult{}, fmt.Errorf("tool %q does not accept attachments (accepts_attachments=false)", tool.ID)
		}
		atts, err := e.resolveJobAttachments(ctx, attachmentIDs, false)
		if err != nil {
			return RunToolResult{}, err
		}
		input.Attachments = atts
	}
	var bridge *jobToolBridge
	if input.ToolBridge == nil && len(tool.AllowedEvents) > 0 {
		var cancelBridge context.CancelFunc
		bridge, cancelBridge, err = e.startBridgeForTool(ctx, tool, true)
		if err != nil {
			return RunToolResult{}, err
		}
		defer func() {
			bridge.Close()
			cancelBridge()
		}()
		input.ToolBridge = bridge.Config()
	}
	res, runErr := e.toolRunner(ctx, e.cfg, tool, input)
	if bridge != nil {
		res.EmittedEvents = bridge.EventTraces()
	}
	return res, runErr
}

// ExecuteCustomTool executes an approved active custom tool synchronously on behalf of the Agent,
// returning its parsed JSON output directly without dispatching notifications or mutating schedules.
func (e *Engine) ExecuteCustomTool(ctx context.Context, toolID string, args map[string]any, attachmentIDs []string) (RunToolResult, error) {
	return e.executeCustomTool(ctx, toolID, args, attachmentIDs, false, nil)
}

func (e *Engine) executeCustomToolFromJob(ctx context.Context, toolID string, args map[string]any, dryRun bool, heldRWStores map[string]bool) (RunToolResult, error) {
	return e.executeCustomTool(ctx, toolID, args, nil, dryRun, heldRWStores)
}

func (e *Engine) executeCustomTool(ctx context.Context, toolID string, args map[string]any, attachmentIDs []string, dryRun bool, heldRWStores map[string]bool) (RunToolResult, error) {
	tool, err := e.customTools.GetTool(toolID)
	if err != nil {
		return RunToolResult{}, err
	}
	if tool.Status != ToolStatusActive {
		return RunToolResult{}, fmt.Errorf("%w: %s (status=%s)", ErrToolDisabled, tool.ID, tool.Status)
	}
	var atts []ScriptAttachment
	if len(attachmentIDs) > 0 {
		if !tool.AcceptsAttachments {
			return RunToolResult{}, fmt.Errorf("tool %q does not accept attachments (accepts_attachments=false)", tool.ID)
		}
		validatedIDs, err := ValidateAttachmentIDs(attachmentIDs)
		if err != nil {
			return RunToolResult{}, err
		}
		resolved, err := e.resolveJobAttachments(ctx, validatedIDs, !dryRun)
		if err != nil {
			return RunToolResult{}, err
		}
		atts = resolved
	}
	if !dryRun && e.stores != nil {
		if rwNames := RWStoreNames(tool.Stores); len(rwNames) > 0 {
			var missing []string
			for _, name := range rwNames {
				if !heldRWStores[name] {
					missing = append(missing, name)
				}
			}
			if len(missing) > 0 {
				unlock, err := e.stores.AcquireRWLocks(ctx, missing)
				if err != nil {
					return RunToolResult{}, err
				}
				defer unlock()
			}
		}
	}
	var bridge *jobToolBridge
	if len(tool.AllowedEvents) > 0 {
		var cancelBridge context.CancelFunc
		bridge, cancelBridge, err = e.startBridgeForTool(ctx, tool, dryRun)
		if err != nil {
			return RunToolResult{}, err
		}
		defer func() {
			bridge.Close()
			cancelBridge()
		}()
	}
	res, runErr := e.toolRunner(ctx, e.cfg, tool, RunToolInput{
		Args:        args,
		DryRun:      dryRun,
		UseDraft:    false,
		Attachments: atts,
		ToolBridge:  bridge.Config(),
	})
	if bridge != nil {
		res.EmittedEvents = bridge.EventTraces()
	}
	if runErr != nil {
		log.Printf("engine: custom tool %q (dry_run=%t) failed in %dms (exit=%d): %v", tool.ID, dryRun, res.Duration.Milliseconds(), res.ExitCode, runErr)
	} else {
		log.Printf("engine: custom tool %q (dry_run=%t) succeeded in %dms", tool.ID, dryRun, res.Duration.Milliseconds())
	}
	return res, runErr
}

func (e *Engine) collectJobAndAllowedToolsRWStores(job JobMeta) ([]string, map[string]bool) {
	seen := make(map[string]bool)
	for _, name := range RWStoreNames(job.Stores) {
		seen[name] = true
	}
	if e.customTools != nil {
		for _, toolID := range job.AllowedTools {
			tool, err := e.customTools.GetTool(toolID)
			if err != nil {
				continue
			}
			for _, name := range RWStoreNames(tool.Stores) {
				seen[name] = true
			}
		}
	}
	if len(seen) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	return names, seen
}

func (e *Engine) jobTimeoutDuration(job JobMeta) time.Duration {
	timeoutSec := job.TimeoutSeconds
	if timeoutSec <= 0 && e.cfg != nil {
		timeoutSec = e.cfg.Runner.DefaultTimeoutSeconds
	}
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	return time.Duration(timeoutSec) * time.Second
}

func (e *Engine) toolTimeoutDuration(tool ToolMeta) time.Duration {
	timeoutSec := tool.TimeoutSeconds
	if timeoutSec <= 0 && e.cfg != nil {
		timeoutSec = e.cfg.Runner.DefaultTimeoutSeconds
	}
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	return time.Duration(timeoutSec) * time.Second
}

func (e *Engine) startBridgeForJob(ctx context.Context, job JobMeta, dryRun bool, heldRWStores map[string]bool) (*jobToolBridge, context.CancelFunc, error) {
	if len(job.AllowedTools) == 0 && len(job.AllowedEvents) == 0 {
		return nil, nil, nil
	}
	maxCalls := defaultMaxToolCallsPerJob
	if e.cfg != nil && e.cfg.Runner.MaxToolCallsPerJob > 0 {
		maxCalls = e.cfg.Runner.MaxToolCallsPerJob
	}
	bridgeCtx, cancel := context.WithTimeout(ctx, e.jobTimeoutDuration(job))
	var execFn jobToolExecFunc
	if len(job.AllowedTools) > 0 {
		execFn = func(callCtx context.Context, toolID string, args map[string]any) (RunToolResult, error) {
			return e.executeCustomToolFromJob(callCtx, toolID, args, dryRun, heldRWStores)
		}
	}
	var emitFn scriptEventEmitFunc
	if len(job.AllowedEvents) > 0 {
		allowedCopy := append([]string(nil), job.AllowedEvents...)
		caller := signalCaller{
			Kind:            "job",
			ID:              job.ID,
			AllowedChannels: append([]string(nil), job.AllowedChannels...),
		}
		emitFn = func(callCtx context.Context, eventName string, payload any) (EmitResult, error) {
			return e.emitAuthorizedScriptEvent(withSignalCaller(callCtx, caller), allowedCopy, eventName, payload, dryRun)
		}
	}
	bridge, err := startJobToolBridge(
		bridgeCtx,
		job.AllowedTools,
		job.AllowedEvents,
		maxCalls,
		dryRun,
		execFn,
		emitFn,
		e.RedactString,
		e.RedactAny,
	)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return bridge, cancel, nil
}

func (e *Engine) startBridgeForTool(ctx context.Context, tool ToolMeta, dryRun bool) (*jobToolBridge, context.CancelFunc, error) {
	if len(tool.AllowedEvents) == 0 {
		return nil, nil, nil
	}
	maxCalls := defaultMaxToolCallsPerJob
	if e.cfg != nil && e.cfg.Runner.MaxToolCallsPerJob > 0 {
		maxCalls = e.cfg.Runner.MaxToolCallsPerJob
	}
	bridgeCtx, cancel := context.WithTimeout(ctx, e.toolTimeoutDuration(tool))
	allowedCopy := append([]string(nil), tool.AllowedEvents...)
	caller := signalCaller{
		Kind:         "tool",
		ID:           tool.ID,
		OriginSource: TurnOriginFromContext(ctx).Source,
	}
	emitFn := func(callCtx context.Context, eventName string, payload any) (EmitResult, error) {
		return e.emitAuthorizedScriptEvent(withSignalCaller(callCtx, caller), allowedCopy, eventName, payload, dryRun)
	}
	bridge, err := startJobToolBridge(
		bridgeCtx,
		nil,
		tool.AllowedEvents,
		maxCalls,
		dryRun,
		nil,
		emitFn,
		e.RedactString,
		e.RedactAny,
	)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return bridge, cancel, nil
}

// Reject atomically rejects a pending approval request.
func (e *Engine) Reject(ctx context.Context, requestID, resolvedBy string) (db.Approval, error) {
	app, err := e.jobs.RejectApproval(ctx, requestID, resolvedBy)
	if err != nil {
		return db.Approval{}, err
	}
	kind := "job"
	targetID := app.JobID
	if toolID, isTool := ParseToolApprovalTarget(app.JobID); isTool {
		kind = "tool"
		targetID = toolID
	}
	e.emitSystemEvent(ctx, SystemEventApprovalRejected, map[string]any{
		"request_id":  app.RequestID,
		"kind":        kind,
		"target_id":   targetID,
		"summary":     redactStringWithSecrets(app.Summary, e.redactionSecrets()),
		"resolved_by": resolvedBy,
		"resolved_at": e.now().In(e.loc).Format(time.RFC3339),
	})
	return app, nil
}

// DiscardDraft removes saved draft files for jobID and marks its pending approvals as revised.
func (e *Engine) DiscardDraft(ctx context.Context, jobID, resolvedBy string) (bool, error) {
	return e.jobs.DiscardDraft(ctx, jobID, resolvedBy)
}

// PauseJob pauses a job and removes it from the scheduler.
func (e *Engine) PauseJob(jobID string) (JobMeta, error) {
	meta, err := e.jobs.PauseJob(jobID)
	if err != nil {
		return JobMeta{}, err
	}
	e.scheduler.SyncJob(meta)
	return meta, nil
}

// ResumeJob resumes a paused or broken job and re-registers it in the scheduler.
func (e *Engine) ResumeJob(jobID string) (JobMeta, error) {
	meta, err := e.jobs.ResumeJob(jobID)
	if err != nil {
		return JobMeta{}, err
	}
	e.scheduler.SyncJob(meta)
	return meta, nil
}

// ArchiveJob transitions a job to archived status and unschedules it.
func (e *Engine) ArchiveJob(jobID string) (JobMeta, error) {
	meta, err := e.jobs.ArchiveJob(jobID)
	if err != nil {
		return JobMeta{}, err
	}
	e.scheduler.SyncJob(meta)
	return meta, nil
}

// DeleteJob unschedules and removes a job directory completely. It refuses to delete
// a job that is currently executing.
func (e *Engine) DeleteJob(ctx context.Context, jobID, resolvedBy string) error {
	if err := ValidateJobID(jobID); err != nil {
		return err
	}
	if !e.tryAcquireJobRun(jobID) {
		return fmt.Errorf("%w: %s", ErrJobAlreadyRunning, jobID)
	}
	defer e.releaseJobRun(jobID)

	e.scheduler.RemoveJob(jobID)
	if err := e.jobs.DeleteJob(ctx, jobID, resolvedBy); err != nil {
		return err
	}
	log.Printf("engine: deleted job %q (by=%s)", jobID, resolvedBy)
	return nil
}

// RollbackJob restores a job from its *.prev backup files and reloads it in Scheduler.
func (e *Engine) RollbackJob(jobID string) (JobMeta, error) {
	meta, err := e.jobs.RollbackJob(jobID)
	if err != nil {
		return JobMeta{}, err
	}
	log.Printf("engine: rolled back job %q from .prev backup (status=%s triggers=%q)",
		meta.ID, meta.Status, FormatTriggersSummary(meta.Triggers))
	e.scheduler.SyncJob(meta)
	return meta, nil
}

// RunJobNow executes a job immediately with trigger "manual".
func (e *Engine) RunJobNow(ctx context.Context, jobID string) (RunScriptResult, error) {
	return e.ExecuteJob(ctx, jobID, RunScriptInput{Trigger: "manual"})
}

// DryRunJob executes a job in dry_run mode without mutating state or job_runs.
// When input.UseDraft is true and meta.draft.json exists, draft metadata is loaded
// so newly created draft jobs can be dry-run before approval.
func (e *Engine) DryRunJob(ctx context.Context, jobID string, input RunScriptInput) (RunScriptResult, error) {
	input.DryRun = true
	dir, err := e.jobs.JobDir(jobID)
	if err != nil {
		return RunScriptResult{}, err
	}
	var job JobMeta
	if input.UseDraft && fileExists(filepath.Join(dir, "meta.draft.json")) {
		job, err = LoadJobMeta(filepath.Join(dir, "meta.draft.json"))
		if err != nil {
			return RunScriptResult{}, err
		}
	} else {
		job, err = e.jobs.GetJob(jobID)
		if err != nil {
			return RunScriptResult{}, err
		}
	}
	if len(job.AttachmentIDs) > 0 && len(input.Attachments) == 0 {
		// DryRun receives metadata only (SourcePath omitted; real files are never staged before approval).
		atts, err := e.resolveJobAttachments(ctx, job.AttachmentIDs, false)
		if err != nil {
			return RunScriptResult{}, err
		}
		input.Attachments = atts
	}
	var bridge *jobToolBridge
	if input.ToolBridge == nil && (len(job.AllowedTools) > 0 || len(job.AllowedEvents) > 0) {
		var cancelBridge context.CancelFunc
		bridge, cancelBridge, err = e.startBridgeForJob(ctx, job, true, nil)
		if err != nil {
			return RunScriptResult{}, err
		}
		defer func() {
			bridge.Close()
			cancelBridge()
		}()
		input.ToolBridge = bridge.Config()
	}
	res, runErr := e.runner(ctx, e.cfg, job, input)
	if bridge != nil {
		res.ToolCalls = bridge.Traces()
		res.EmittedEvents = bridge.EventTraces()
	}
	return res, runErr
}

// EmitEvent dispatches an external (Webhook) event through reserved-prefix, debounce,
// and max_event_depth guards, then asynchronously executes all active jobs subscribed to eventName.
// system.*, core.*, and adapter.* prefixes are rejected on this external path.
func (e *Engine) EmitEvent(ctx context.Context, eventName string, payload any) ([]string, error) {
	eventName = strings.TrimSpace(eventName)
	if eventName == "" {
		return nil, errors.New("event name must not be empty")
	}
	if IsReservedSystemEvent(eventName) {
		return nil, fmt.Errorf("%w: %s", ErrReservedEventName, eventName)
	}
	if IsEndpointEvent(eventName) {
		return nil, fmt.Errorf("%w: %s", ErrEndpointEventForbidden, eventName)
	}
	res, err := e.emitEventInternal(ctx, eventName, payload, true, false)
	if err != nil {
		return nil, err
	}
	return res.TriggeredJobs, nil
}

// EmitAgentEvent dispatches an event/signal emitted by the unified Agent.
// Agent may invoke registered core.* and adapter.* endpoints (bypassing webhook debounce)
// as well as regular custom events, while system.* remains strictly reserved for Engine internals.
func (e *Engine) EmitAgentEvent(ctx context.Context, eventName string, payload any) (EmitResult, error) {
	eventName = strings.TrimSpace(eventName)
	if eventName == "" {
		return EmitResult{}, errors.New("event name must not be empty")
	}
	if IsReservedSystemEvent(eventName) {
		return EmitResult{}, fmt.Errorf("%w: %s", ErrReservedEventName, eventName)
	}
	ctx = withSignalCaller(ctx, signalCaller{
		Kind:         "agent",
		OriginSource: TurnOriginFromContext(ctx).Source,
	})
	if IsEndpointEvent(eventName) {
		return e.emitEventInternal(ctx, eventName, payload, false, true)
	}
	return e.emitEventInternal(ctx, eventName, payload, true, false)
}

// emitAuthorizedScriptEvent validates and dispatches an event emitted via the local script
// bridge from an approved job or custom tool. Every event emitted through the bridge must be
// declared in allowedEvents. During dryRun, authorization and endpoint payload validation run
// synchronously without dispatching any side effects.
func (e *Engine) emitAuthorizedScriptEvent(ctx context.Context, allowedEvents []string, eventName string, payload any, dryRun bool) (EmitResult, error) {
	eventName = strings.TrimSpace(eventName)
	if eventName == "" {
		return EmitResult{}, errors.New("event name must not be empty")
	}
	if IsReservedSystemEvent(eventName) {
		return EmitResult{}, fmt.Errorf("%w: %s", ErrReservedEventName, eventName)
	}
	if !containsString(allowedEvents, eventName) {
		return EmitResult{}, fmt.Errorf("%w: %s", ErrEventNotAllowed, eventName)
	}
	if IsEndpointEvent(eventName) {
		ep, ok := e.lookupEventEndpoint(eventName)
		if !ok {
			return EmitResult{}, fmt.Errorf("%w: %s", ErrUnknownEventEndpoint, eventName)
		}
		payloadMap, err := normalizeEventPayloadMap(payload)
		if err != nil {
			return EmitResult{}, err
		}
		if ep.Validate != nil {
			if err := ep.Validate(ctx, payloadMap); err != nil {
				return EmitResult{}, err
			}
		}
		if dryRun {
			return EmitResult{
				Event:              eventName,
				TriggeredEndpoints: []string{ep.Name},
			}, nil
		}
		return e.emitEventInternal(ctx, eventName, payloadMap, false, true)
	}
	if dryRun {
		return EmitResult{Event: eventName}, nil
	}
	return e.emitEventInternal(ctx, eventName, payload, true, false)
}

// emitEventFromJobOutput dispatches an event listed in a job's stdout emit_events array.
// Regular custom events preserve backwards compatibility without requiring allowed_events,
// whereas core.* and adapter.* signals strictly require explicit declaration in job.AllowedEvents.
func (e *Engine) emitEventFromJobOutput(ctx context.Context, job JobMeta, eventName string, payload any) (EmitResult, error) {
	eventName = strings.TrimSpace(eventName)
	if eventName == "" {
		return EmitResult{}, errors.New("event name must not be empty")
	}
	if IsReservedSystemEvent(eventName) {
		return EmitResult{}, fmt.Errorf("%w: %s", ErrReservedEventName, eventName)
	}
	ctx = withSignalCaller(ctx, signalCaller{
		Kind:            "job",
		ID:              job.ID,
		AllowedChannels: append([]string(nil), job.AllowedChannels...),
	})
	if IsEndpointEvent(eventName) {
		if !containsString(job.AllowedEvents, eventName) {
			return EmitResult{}, fmt.Errorf("%w: %s", ErrEventNotAllowed, eventName)
		}
		return e.emitEventInternal(ctx, eventName, payload, false, true)
	}
	return e.emitEventInternal(ctx, eventName, payload, true, false)
}

// emitSystemEvent dispatches an internal engine lifecycle event (under the reserved "system."
// prefix), bypassing webhook debounce while still enforcing max_event_depth and per-job
// concurrent execution guards.
func (e *Engine) emitSystemEvent(ctx context.Context, eventName string, payload map[string]any) {
	if _, err := e.emitEventInternal(ctx, eventName, payload, false, false); err != nil {
		log.Printf("engine: system event %q failed: %v", eventName, err)
	}
}

func (e *Engine) emitEventInternal(ctx context.Context, eventName string, payload any, applyDebounce bool, allowEndpoints bool) (EmitResult, error) {
	eventName = strings.TrimSpace(eventName)
	if eventName == "" {
		return EmitResult{}, errors.New("event name must not be empty")
	}

	depth := EventDepth(ctx)
	maxDepth := e.cfg.Runner.MaxEventDepth
	if maxDepth <= 0 {
		maxDepth = 3
	}
	if depth >= maxDepth {
		return EmitResult{}, fmt.Errorf("%w: event %q at depth %d (limit %d)", ErrMaxEventDepthExceeded, eventName, depth, maxDepth)
	}

	var (
		endpoint        EventEndpoint
		hasEndpoint     bool
		endpointPayload map[string]any
	)
	if allowEndpoints && IsEndpointEvent(eventName) {
		ep, ok := e.lookupEventEndpoint(eventName)
		if !ok {
			return EmitResult{}, fmt.Errorf("%w: %s", ErrUnknownEventEndpoint, eventName)
		}
		pm, err := normalizeEventPayloadMap(payload)
		if err != nil {
			return EmitResult{}, err
		}
		if ep.Validate != nil {
			if err := ep.Validate(ctx, pm); err != nil {
				return EmitResult{}, err
			}
		}
		endpoint = ep
		hasEndpoint = true
		endpointPayload = pm
	}

	if applyDebounce {
		now := e.now()
		debounceSec := e.cfg.Webhook.EventDebounceSeconds
		if debounceSec > 0 {
			e.eventMu.Lock()
			last, exists := e.lastEventAt[eventName]
			if exists && now.Sub(last) < time.Duration(debounceSec)*time.Second {
				e.eventMu.Unlock()
				return EmitResult{}, fmt.Errorf("%w: %s", ErrEventDebounced, eventName)
			}
			e.lastEventAt[eventName] = now
			e.eventMu.Unlock()
		}
	}

	allJobs, err := e.jobs.ListJobs()
	if err != nil {
		return EmitResult{}, fmt.Errorf("list jobs for event %q: %w", eventName, err)
	}

	var matched []JobMeta
	for _, job := range allJobs {
		if job.Status != JobStatusActive {
			continue
		}
		if hasEventTrigger(job.Triggers, eventName) {
			matched = append(matched, job)
		}
	}

	result := EmitResult{
		Event:         eventName,
		TriggeredJobs: make([]string, 0, len(matched)),
	}
	// Increment event depth for downstream executions so both emit_events and any
	// system/core/adapter events triggered indirectly by subscriber jobs remain bounded by max_event_depth.
	baseCtx := WithEventDepth(e.baseContext(), depth+1)
	if caller := signalCallerFromContext(ctx); caller.Kind != "" || caller.OriginSource != "" {
		baseCtx = withSignalCaller(baseCtx, caller)
	}

	if hasEndpoint {
		result.TriggeredEndpoints = []string{endpoint.Name}
		epCopy := endpoint
		payloadCopy := cloneJSONMap(endpointPayload)
		e.beginAsyncTask()
		go func() {
			defer e.endAsyncTask()
			if err := epCopy.Handler(baseCtx, epCopy.Name, payloadCopy); err != nil {
				log.Printf("engine: signal event endpoint %q failed: %v", epCopy.Name, err)
			}
		}()
	}

	for _, job := range matched {
		result.TriggeredJobs = append(result.TriggeredJobs, job.ID)
		jobID := job.ID
		e.beginAsyncTask()
		go func() {
			defer e.endAsyncTask()
			_, execErr := e.ExecuteJob(baseCtx, jobID, RunScriptInput{
				Trigger:      "event",
				EventName:    eventName,
				EventPayload: payload,
			})
			if execErr != nil && !errors.Is(execErr, ErrJobAlreadyRunning) {
				log.Printf("engine: event job %q (event=%q) failed: %v", jobID, eventName, execErr)
			}
		}()
	}

	return result, nil
}

// ExecuteJob runs a single job via RunScript, applies state transitions, records job_runs,
// stores memory_note, dispatches notifications, schedules next_run, and chains emit_events.
func (e *Engine) ExecuteJob(ctx context.Context, jobID string, input RunScriptInput) (RunScriptResult, error) {
	releaseLock := true
	if !input.DryRun {
		if !e.tryAcquireJobRun(jobID) {
			return RunScriptResult{}, fmt.Errorf("%w: %s", ErrJobAlreadyRunning, jobID)
		}
		defer func() {
			if releaseLock {
				e.releaseJobRun(jobID)
			}
		}()
	}

	job, err := e.jobs.GetJob(jobID)
	if err != nil {
		return RunScriptResult{}, err
	}
	if !input.DryRun && input.Trigger != "manual" && job.Status != JobStatusActive {
		return RunScriptResult{}, nil
	}

	if !input.DryRun && len(job.AttachmentIDs) > 0 && len(input.Attachments) == 0 {
		atts, err := e.resolveJobAttachments(ctx, job.AttachmentIDs, true)
		if err != nil {
			return RunScriptResult{}, err
		}
		input.Attachments = atts
	}

	var heldRWStores map[string]bool
	if !input.DryRun && e.stores != nil {
		if rwNames, heldSet := e.collectJobAndAllowedToolsRWStores(job); len(rwNames) > 0 {
			unlock, err := e.stores.AcquireRWLocks(ctx, rwNames)
			if err != nil {
				return RunScriptResult{}, err
			}
			defer unlock()
			heldRWStores = heldSet
		}
	}

	var bridge *jobToolBridge
	if input.ToolBridge == nil && (len(job.AllowedTools) > 0 || len(job.AllowedEvents) > 0) {
		var cancelBridge context.CancelFunc
		bridge, cancelBridge, err = e.startBridgeForJob(ctx, job, input.DryRun, heldRWStores)
		if err != nil {
			return RunScriptResult{}, err
		}
		defer func() {
			bridge.Close()
			cancelBridge()
		}()
		input.ToolBridge = bridge.Config()
	}

	res, runErr := e.runner(ctx, e.cfg, job, input)
	if bridge != nil {
		res.ToolCalls = bridge.Traces()
		res.EmittedEvents = bridge.EventTraces()
	}
	if input.DryRun {
		return res, runErr
	}

	ranAt := e.now().UTC()
	durationMS := res.Duration.Milliseconds()
	triggerType := input.Trigger
	if triggerType == "" {
		triggerType = "manual"
	}

	if runErr != nil {
		e.handleJobFailure(ctx, job, triggerType, ranAt, durationMS, res, runErr)
		return res, runErr
	}

	if e.handleJobSuccess(ctx, job, triggerType, ranAt, durationMS, res) {
		// Ownership of the per-job running guard was handed off to a background retry task.
		releaseLock = false
	}
	return res, nil
}

func (e *Engine) resolveJobAttachments(ctx context.Context, ids []string, includeSourcePath bool) ([]ScriptAttachment, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if e.attachments == nil {
		return nil, errors.New("attachment manager is not configured")
	}
	out := make([]ScriptAttachment, 0, len(ids))
	for _, id := range ids {
		rec, err := e.attachments.Get(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("resolve job attachment %q: %w", id, err)
		}
		sa := ScriptAttachment{
			ID:          rec.ID,
			Filename:    rec.Filename,
			ContentType: rec.ContentType,
			SizeBytes:   rec.SizeBytes,
		}
		if includeSourcePath {
			sa.SourcePath = rec.LocalPath
		}
		out = append(out, sa)
	}
	return out, nil
}

func (e *Engine) handleJobFailure(ctx context.Context, job JobMeta, triggerType string, ranAt time.Time, durationMS int64, res RunScriptResult, runErr error) {
	isSelfScheduled := triggerType == "next_run" || (!hasScheduleTrigger(job.Triggers) && job.State.NextRunAt != nil)
	fallbackRetry := time.Duration(e.cfg.Runner.FallbackRetryMinutes) * time.Minute

	updated, becameBroken, err := e.jobs.RecordFailure(job.ID, ranAt, fallbackRetry, isSelfScheduled)
	if err != nil {
		log.Printf("engine: failed to record failure for %q: %v", job.ID, err)
	} else if updated.Status != job.Status || !equalTimePtr(updated.State.NextRunAt, job.State.NextRunAt) {
		e.scheduler.SyncJob(updated)
	}

	errSummary := summarizeRunError(runErr, res.Stderr)
	notified := false
	var priorityPtr *string

	if becameBroken {
		urgent := PriorityUrgent
		priorityPtr = &urgent
		msg := fmt.Sprintf("ジョブ「%s」(%s)が連続失敗上限(%d回)に達したため自動停止(broken)しました: %s",
			jobDisplayName(job), job.ID, updated.MaxConsecutiveFailures, errSummary)

		// Urgent alerts bypass casualDispatchMu so slow casual sinks never block them.
		alertCh := e.cfg.UrgentNotificationChannel()
		if strings.TrimSpace(e.cfg.Dispatcher.SystemLogChannel) != "" && strings.TrimSpace(e.cfg.Dispatcher.UrgentChannel) == "" {
			alertCh = e.cfg.SystemLogNotificationChannel()
		}
		dRes, dErr := e.dispatcher.DispatchNotification(ctx, Notification{
			JobID:    job.ID,
			Channel:  alertCh,
			Priority: PriorityUrgent,
			Message:  msg,
		})
		if dErr != nil {
			log.Printf("engine: dispatch broken alert for %q: %v", job.ID, dErr)
		}
		notified = dRes.Delivered
		if e.db != nil {
			if notified {
				jobID := job.ID
				_, _ = e.db.InsertMessage(ctx, db.Message{
					SessionID: db.DefaultSessionID,
					Role:      "job_notification",
					Source:    "job",
					Channel:   alertCh,
					JobID:     &jobID,
					Content:   msg,
					CreatedAt: ranAt,
				})
			}
			_, _ = e.db.InsertJobRun(ctx, db.JobRun{
				JobID:        job.ID,
				TriggerType:  triggerType,
				ExitCode:     res.ExitCode,
				Notified:     notified,
				Priority:     priorityPtr,
				DurationMS:   durationMS,
				ErrorSummary: &errSummary,
				RanAt:        ranAt,
			})
		}
		return
	}

	if e.db != nil {
		_, _ = e.db.InsertJobRun(ctx, db.JobRun{
			JobID:        job.ID,
			TriggerType:  triggerType,
			ExitCode:     res.ExitCode,
			Notified:     false,
			Priority:     nil,
			DurationMS:   durationMS,
			ErrorSummary: &errSummary,
			RanAt:        ranAt,
		})
	}
}

// handleJobSuccess applies post-script persistence, LLM post-processing, notification dispatch,
// and cleanup. It returns true when a manual mode="agent" job handed off its remaining retry/fallback
// attempts to a background task that now owns releasing the per-job running guard.
func (e *Engine) handleJobSuccess(ctx context.Context, job JobMeta, triggerType string, ranAt time.Time, durationMS int64, res RunScriptResult) bool {
	out := res.Output
	if out == nil {
		return false
	}

	// 1. Persist optional memory_note into core.db.
	if out.MemoryNote != nil && strings.TrimSpace(out.MemoryNote.Content) != "" && e.db != nil {
		var expiresAt *time.Time
		if out.MemoryNote.TTLHours > 0 {
			exp := ranAt.Add(time.Duration(out.MemoryNote.TTLHours) * time.Hour)
			expiresAt = &exp
		}
		jobID := job.ID
		if _, err := e.db.InsertMemory(ctx, db.Memory{
			Category:    "job_note",
			Content:     out.MemoryNote.Content,
			SourceJobID: &jobID,
			ExpiresAt:   expiresAt,
			CreatedAt:   ranAt,
		}); err != nil {
			log.Printf("engine: insert memory_note for %q: %v", job.ID, err)
		}
	}

	// 2. Resolve optional next_run (enforcing min_next_run_seconds floor).
	var nextRunAt *time.Time
	if out.NextRun != nil && (strings.TrimSpace(out.NextRun.After) != "" || strings.TrimSpace(out.NextRun.At) != "") {
		resolved, err := e.resolveNextRun(out.NextRun, ranAt)
		if err != nil {
			log.Printf("engine: invalid next_run from job %q: %v", job.ID, err)
		} else {
			nextRunAt = &resolved
		}
	}

	// 3. Persist updated meta.json state and update Scheduler if status or next_run_at changed.
	consumeNextRun := triggerType == "next_run"
	archiveOnce := triggerType == "once" && nextRunAt == nil
	cleanupOnce := archiveOnce && IsOnceOnlyTriggers(job.Triggers)
	updated, err := e.jobs.RecordSuccess(job.ID, ranAt, nextRunAt, consumeNextRun, archiveOnce)
	if err != nil {
		log.Printf("engine: record success for %q: %v", job.ID, err)
	} else if updated.Status != job.Status || !equalTimePtr(updated.State.NextRunAt, job.State.NextRunAt) {
		e.scheduler.SyncJob(updated)
	}

	// 4. Resolve notification content according to mode ("direct", "llm_wrap", "agent"),
	// then dispatch notification and record job_runs.
	// LLM calls run outside casualDispatchMu so slow model/tool execution never blocks other jobs.
	mode := strings.TrimSpace(strings.ToLower(out.Mode))
	if mode == "" {
		mode = "direct"
	}

	shouldNotify := out.Notify
	var msgText string
	var agentErrSummary *string

	switch mode {
	case "agent":
		if agent := e.Agent(); agent != nil {
			profiles := agent.AutoJobProfileChain(job)
			reply, aErr := runAutoJobForProfile(ctx, agent, job, profiles[0], out)
			hasMoreAttempts := len(e.autoJobRetryDelays) > 0 || len(profiles) > 1
			if aErr != nil && ctx.Err() == nil && llm.IsTransientError(aErr) && hasMoreAttempts {
				if triggerType == "manual" {
					log.Printf("engine: manual job %q hit transient LLM error on profile %q; continuing retries/fallbacks in background: %v",
						job.ID, profileLabel(profiles[0]), aErr)
					bgCtx := e.baseContext()
					initialErr := aErr
					e.beginAsyncTask()
					go func() {
						defer e.endAsyncTask()
						defer e.releaseJobRun(job.ID)
						finalReply, finalErr := e.continueAutoJobRetriesAndFallbacks(bgCtx, agent, job, triggerType, out, profiles, initialErr)
						sn, mt, errSum := resolveAutoJobOutcome(job.ID, finalReply, finalErr)
						e.finalizeJobSuccess(bgCtx, job, triggerType, ranAt, durationMS, res, mode, sn, mt, errSum, cleanupOnce)
					}()
					return true
				}
				reply, aErr = e.continueAutoJobRetriesAndFallbacks(ctx, agent, job, triggerType, out, profiles, aErr)
			}
			shouldNotify, msgText, agentErrSummary = resolveAutoJobOutcome(job.ID, reply, aErr)
		} else if shouldNotify {
			msgText = fallbackOutputMessage(out)
		}

	case "llm_wrap":
		if shouldNotify {
			if agent := e.Agent(); agent != nil {
				wrapped, wErr := agent.WrapJobData(ctx, job, out)
				if wErr != nil {
					log.Printf("engine: llm_wrap for %q failed (falling back): %v", job.ID, wErr)
					msgText = fallbackOutputMessage(out)
				} else {
					msgText = wrapped
				}
			} else {
				msgText = fallbackOutputMessage(out)
			}
		}

	default: // "direct"
		if shouldNotify {
			msgText = fallbackOutputMessage(out)
		}
	}

	e.finalizeJobSuccess(ctx, job, triggerType, ranAt, durationMS, res, mode, shouldNotify, msgText, agentErrSummary, cleanupOnce)
	return false
}

func resolveAutoJobOutcome(jobID string, reply Reply, aErr error) (shouldNotify bool, msgText string, agentErrSummary *string) {
	if aErr != nil {
		log.Printf("engine: autonomous agent for %q failed: %v", jobID, aErr)
		s := summarizeAgentError(aErr)
		return false, "", &s
	}
	if reply.Action == ReplyActionReply && strings.TrimSpace(reply.Text) != "" {
		return true, reply.Text, nil
	}
	return false, "", nil
}

func (e *Engine) finalizeJobSuccess(
	ctx context.Context,
	job JobMeta,
	triggerType string,
	ranAt time.Time,
	durationMS int64,
	res RunScriptResult,
	mode string,
	shouldNotify bool,
	msgText string,
	agentErrSummary *string,
	cleanupOnce bool,
) {
	out := res.Output
	if out == nil {
		return
	}

	// Only casual notifications acquire casualDispatchMu (to serialize cooldown/daily-limit
	// checks with job_runs inserts); urgent notifications deliver immediately without waiting.
	notified := false
	suppressedReason := ""
	var priorityPtr *string
	var priority string
	if shouldNotify {
		priority = strings.TrimSpace(strings.ToLower(out.Priority))
		if priority == "" {
			priority = PriorityCasual
		}
		priorityPtr = &priority
	}

	isCasualNotify := shouldNotify && priority != PriorityUrgent
	if isCasualNotify {
		e.casualDispatchMu.Lock()
	}

	if shouldNotify {
		targetChannels, rejectedChannels := resolveJobNotificationChannels(job, out, priority, e.cfg)
		if len(rejectedChannels) > 0 {
			warnMsg := fmt.Sprintf("ジョブ「%s」(%s)が許可されていないチャンネル [%s] への送信を要求したためブロックしました（許可リスト: [%s]）。",
				jobDisplayName(job), job.ID, strings.Join(rejectedChannels, ", "), strings.Join(job.AllowedChannels, ", "))
			log.Printf("engine: %s", warnMsg)
			if _, wErr := e.dispatcher.DispatchNotification(ctx, Notification{
				JobID:    job.ID,
				Channel:  e.cfg.SystemLogNotificationChannel(),
				Priority: PriorityUrgent,
				Message:  warnMsg,
			}); wErr != nil {
				log.Printf("engine: dispatch channel-rejection alert for %q: %v", job.ID, wErr)
			}
		}

		if len(targetChannels) > 0 {
			dRes, dErr := e.dispatcher.DispatchNotificationChannels(ctx, Notification{
				JobID:    job.ID,
				Channel:  targetChannels[0],
				Priority: priority,
				Message:  msgText,
			}, targetChannels)
			if dErr != nil {
				log.Printf("engine: dispatch notification for %q: %v", job.ID, dErr)
			}
			notified = dRes.Delivered
			suppressedReason = dRes.SuppressedReason
			if notified && e.db != nil {
				jobID := job.ID
				_, _ = e.db.InsertMessage(ctx, db.Message{
					SessionID: db.DefaultSessionID,
					Role:      "job_notification",
					Source:    "job",
					Channel:   strings.Join(targetChannels, ","),
					JobID:     &jobID,
					Content:   msgText,
					CreatedAt: ranAt,
				})
			}
		}
	}

	if e.db != nil {
		_, _ = e.db.InsertJobRun(ctx, db.JobRun{
			JobID:        job.ID,
			TriggerType:  triggerType,
			ExitCode:     res.ExitCode,
			Notified:     notified,
			Priority:     priorityPtr,
			DurationMS:   durationMS,
			ErrorSummary: agentErrSummary,
			RanAt:        ranAt,
		})
	}

	if isCasualNotify {
		e.casualDispatchMu.Unlock()
	}

	switch {
	case mode != "agent" && !shouldNotify && strings.TrimSpace(out.Message) != "":
		log.Printf("engine: job %q (%s) succeeded in %dms (notify=false despite non-empty message; notification skipped)",
			job.ID, triggerType, durationMS)
	case shouldNotify && !notified && suppressedReason != "":
		log.Printf("engine: job %q (%s) succeeded in %dms (notify=true priority=%s suppressed=%s)",
			job.ID, triggerType, durationMS, priority, suppressedReason)
	default:
		log.Printf("engine: job %q (%s) succeeded in %dms (mode=%s notify=%t delivered=%t)",
			job.ID, triggerType, durationMS, mode, shouldNotify, notified)
	}

	// 5. Chain emit_events through Engine (ctx already carries the incremented depth
	// when this job itself was triggered by an event). adapter.* events require
	// explicit declaration in job.AllowedEvents.
	if len(out.EmitEvents) > 0 {
		for _, ev := range out.EmitEvents {
			if _, err := e.emitEventFromJobOutput(ctx, job, ev.Name, ev.Payload); err != nil {
				log.Printf("engine: emit_events from %q (%q): %v", job.ID, ev.Name, err)
				if errors.Is(err, ErrEventNotAllowed) {
					warnMsg := fmt.Sprintf("ジョブ「%s」(%s)が許可されていないシグナル %q の発火を要求したためブロックしました（allowed_events: [%s]）。",
						jobDisplayName(job), job.ID, strings.TrimSpace(ev.Name), strings.Join(job.AllowedEvents, ", "))
					if _, wErr := e.dispatcher.DispatchNotification(ctx, Notification{
						JobID:    job.ID,
						Channel:  e.cfg.SystemLogNotificationChannel(),
						Priority: PriorityUrgent,
						Message:  warnMsg,
					}); wErr != nil {
						log.Printf("engine: dispatch event-rejection alert for %q: %v", job.ID, wErr)
					}
				}
			}
		}
	}

	// 6. Auto-delete completed once-only job directories so ad-hoc one-shot jobs do not
	// accumulate under jobs/. Execution history remains in core.db (job_runs / messages).
	if cleanupOnce && agentErrSummary == nil {
		if cleaned, cErr := e.jobs.CleanupArchivedOnce(job.ID); cErr != nil {
			log.Printf("engine: auto-delete completed once job %q failed: %v", job.ID, cErr)
		} else if cleaned {
			e.scheduler.RemoveJob(job.ID)
			log.Printf("engine: auto-deleted completed once job %q", job.ID)
		}
	}
}

func runAutoJobForProfile(ctx context.Context, agent *Agent, job JobMeta, profile string, out *ScriptOutput) (Reply, error) {
	jobCopy := job
	if profile != "" {
		jobCopy.ModelProfile = profile
	}
	return agent.RunAutoJob(withModelFallbackSuppressed(ctx), jobCopy, out)
}

func profileLabel(profile string) string {
	if strings.TrimSpace(profile) == "" {
		return "default"
	}
	return profile
}

func waitRetryDelay(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// continueAutoJobRetriesAndFallbacks finishes the remaining delayed retries for profiles[0]
// after its initial attempt failed with initialErr, then falls back through profiles[1:]
// running the same initial + delayed retry schedule on each fallback profile.
func (e *Engine) continueAutoJobRetriesAndFallbacks(
	ctx context.Context,
	agent *Agent,
	job JobMeta,
	triggerType string,
	out *ScriptOutput,
	profiles []string,
	initialErr error,
) (Reply, error) {
	lastErr := initialErr
	totalPerProfile := len(e.autoJobRetryDelays) + 1

	for pIdx, profile := range profiles {
		label := profileLabel(profile)
		if pIdx > 0 {
			log.Printf("engine: autonomous agent for %q (%s) exhausted retries on profile %q, falling back to profile %q: %v",
				job.ID, triggerType, profileLabel(profiles[pIdx-1]), label, lastErr)
			reply, err := runAutoJobForProfile(ctx, agent, job, profile, out)
			if err == nil || ctx.Err() != nil || !llm.IsTransientError(err) {
				return reply, err
			}
			lastErr = err
		}

		for dIdx, delay := range e.autoJobRetryDelays {
			log.Printf("engine: autonomous agent for %q (%s, profile=%s) hit transient LLM error (attempt %d/%d), retrying in %s: %v",
				job.ID, triggerType, label, dIdx+1, totalPerProfile, delay, lastErr)
			if err := waitRetryDelay(ctx, delay); err != nil {
				return Reply{}, err
			}
			reply, err := runAutoJobForProfile(ctx, agent, job, profile, out)
			if err == nil || ctx.Err() != nil || !llm.IsTransientError(err) {
				return reply, err
			}
			lastErr = err
		}
	}
	return Reply{}, lastErr
}

func summarizeAgentError(err error) string {
	s := strings.TrimSpace(err.Error())
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return "agent: " + s
}

func (e *Engine) resolveNextRun(spec *NextRunSpec, ranAt time.Time) (time.Time, error) {
	var target time.Time
	if after := strings.TrimSpace(spec.After); after != "" {
		d, err := time.ParseDuration(after)
		if err != nil {
			return time.Time{}, fmt.Errorf("parse next_run.after %q: %w", after, err)
		}
		target = ranAt.Add(d)
	} else if at := strings.TrimSpace(spec.At); at != "" {
		parsed, err := parseTimestamp(at)
		if err != nil {
			return time.Time{}, fmt.Errorf("parse next_run.at %q: %w", at, err)
		}
		target = parsed
	} else {
		return time.Time{}, errors.New("next_run requires 'after' or 'at'")
	}

	minSec := e.cfg.Runner.MinNextRunSeconds
	if minSec > 0 {
		floor := ranAt.Add(time.Duration(minSec) * time.Second)
		if target.Before(floor) {
			target = floor
		}
	}
	return target.In(e.loc), nil
}

func hasEventTrigger(triggers []Trigger, eventName string) bool {
	for _, tr := range triggers {
		if tr.Type == "event" && tr.Name == eventName {
			return true
		}
	}
	return false
}

func hasScheduleTrigger(triggers []Trigger) bool {
	for _, tr := range triggers {
		if tr.Type == "schedule" {
			return true
		}
	}
	return false
}

func equalTimePtr(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Equal(*b)
}

func jobDisplayName(job JobMeta) string {
	if strings.TrimSpace(job.Name) != "" {
		return job.Name
	}
	return job.ID
}

func summarizeRunError(runErr error, stderr string) string {
	s := strings.TrimSpace(stderr)
	if s == "" {
		return runErr.Error()
	}
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return fmt.Sprintf("%s: %s", runErr.Error(), s)
}

func fallbackOutputMessage(out *ScriptOutput) string {
	if out == nil {
		return ""
	}
	if strings.TrimSpace(out.Message) != "" {
		return out.Message
	}
	if out.Data != nil {
		if raw, err := json.Marshal(out.Data); err == nil {
			return string(raw)
		}
	}
	return ""
}

// resolveJobNotificationChannels resolves target logical channels for a job notification,
// enforcing job.AllowedChannels when configured. Returns (allowedChannels, rejectedChannels).
func resolveJobNotificationChannels(job JobMeta, out *ScriptOutput, priority string, cfg *config.Config) ([]string, []string) {
	var requested []string
	seen := make(map[string]struct{})
	addReq := func(raw string) {
		ch := strings.TrimSpace(raw)
		if ch == "" {
			return
		}
		if _, dup := seen[ch]; dup {
			return
		}
		seen[ch] = struct{}{}
		requested = append(requested, ch)
	}
	if out != nil {
		for _, ch := range out.Channels {
			addReq(ch)
		}
		addReq(out.Channel)
	}

	if len(requested) == 0 {
		if len(job.AllowedChannels) > 0 {
			return []string{strings.TrimSpace(job.AllowedChannels[0])}, nil
		}
		if priority == PriorityUrgent {
			return []string{cfg.UrgentNotificationChannel()}, nil
		}
		return []string{cfg.DefaultNotificationChannel()}, nil
	}

	if len(job.AllowedChannels) == 0 {
		return requested, nil
	}

	allowSet := make(map[string]struct{}, len(job.AllowedChannels))
	for _, ch := range job.AllowedChannels {
		if c := strings.TrimSpace(ch); c != "" {
			allowSet[c] = struct{}{}
		}
	}
	var allowed, rejected []string
	for _, ch := range requested {
		if _, ok := allowSet[ch]; ok {
			allowed = append(allowed, ch)
		} else {
			rejected = append(rejected, ch)
		}
	}
	return allowed, rejected
}
