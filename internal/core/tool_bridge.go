package core

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed sdk/roboluke.py
var embeddedRobolukeSDK []byte

const (
	defaultMaxToolCallsPerJob = 16
	maxToolBridgeRequestBytes = 1 << 20 // 1 MiB
)

// ToolCallTrace records a single custom tool invocation performed by a job via the tool bridge.
type ToolCallTrace struct {
	ToolID     string         `json:"tool_id"`
	Args       map[string]any `json:"args,omitempty"`
	OK         bool           `json:"ok"`
	DurationMS int64          `json:"duration_ms"`
	ExitCode   int            `json:"exit_code,omitempty"`
	TimedOut   bool           `json:"timed_out,omitempty"`
	Error      string         `json:"error,omitempty"`
}

// EventEmitTrace records a single event/signal emission performed by a job or custom tool via the bridge.
type EventEmitTrace struct {
	Event              string   `json:"event"`
	OK                 bool     `json:"ok"`
	DryRun             bool     `json:"dry_run,omitempty"`
	TriggeredEndpoints []string `json:"triggered_endpoints,omitempty"`
	TriggeredJobs      []string `json:"triggered_jobs,omitempty"`
	Error              string   `json:"error,omitempty"`
}

// ToolBridgeConfig carries the per-run local tool bridge endpoint and secret token into RunScript.
type ToolBridgeConfig struct {
	URL   string
	Token string
}

type jobToolExecFunc func(ctx context.Context, toolID string, args map[string]any) (RunToolResult, error)
type scriptEventEmitFunc func(ctx context.Context, eventName string, payload any) (EmitResult, error)

type jobToolBridge struct {
	url           string
	token         string
	allowedSet    map[string]struct{}
	allowedEvents map[string]struct{}
	maxCalls      int
	dryRun        bool
	execFn        jobToolExecFunc
	emitEventFn   scriptEventEmitFunc
	redactString  func(string) string
	redactAny     func(any) any

	parentCtx context.Context
	cancel    context.CancelFunc
	server    *http.Server
	listener  net.Listener

	mu          sync.Mutex
	calls       int
	eventCalls  int
	traces      []ToolCallTrace
	eventTraces []EventEmitTrace
}

func stagePythonSDK(runTmpDir string) (string, error) {
	sdkDir := filepath.Join(runTmpDir, "_sdk")
	if err := os.MkdirAll(sdkDir, 0o700); err != nil {
		return "", fmt.Errorf("create python sdk dir: %w", err)
	}
	sdkFile := filepath.Join(sdkDir, "roboluke.py")
	if err := os.WriteFile(sdkFile, embeddedRobolukeSDK, 0o400); err != nil {
		return "", fmt.Errorf("write roboluke.py sdk: %w", err)
	}
	return sdkDir, nil
}

func newRandomBridgeToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate tool bridge token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func startJobToolBridge(
	parentCtx context.Context,
	allowedTools []string,
	allowedEvents []string,
	maxCalls int,
	dryRun bool,
	execFn jobToolExecFunc,
	emitEventFn scriptEventEmitFunc,
	redactString func(string) string,
	redactAny func(any) any,
) (*jobToolBridge, error) {
	if maxCalls <= 0 {
		maxCalls = defaultMaxToolCallsPerJob
	}
	token, err := newRandomBridgeToken()
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen tool bridge: %w", err)
	}

	allowedSet := make(map[string]struct{}, len(allowedTools))
	for _, id := range allowedTools {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			allowedSet[trimmed] = struct{}{}
		}
	}
	allowedEventSet := make(map[string]struct{}, len(allowedEvents))
	for _, ev := range allowedEvents {
		if trimmed := strings.TrimSpace(ev); trimmed != "" {
			allowedEventSet[trimmed] = struct{}{}
		}
	}

	if parentCtx == nil {
		parentCtx = context.Background()
	}
	bridgeCtx, cancel := context.WithCancel(parentCtx)

	b := &jobToolBridge{
		url:           "http://" + ln.Addr().String(),
		token:         token,
		allowedSet:    allowedSet,
		allowedEvents: allowedEventSet,
		maxCalls:      maxCalls,
		dryRun:        dryRun,
		execFn:        execFn,
		emitEventFn:   emitEventFn,
		redactString:  redactString,
		redactAny:     redactAny,
		parentCtx:     bridgeCtx,
		cancel:        cancel,
		listener:      ln,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/tools/{tool_id}", b.handleCallTool)
	mux.HandleFunc("POST /v1/events", b.handleEmitEvent)
	b.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		_ = b.server.Serve(ln)
	}()

	return b, nil
}

func (b *jobToolBridge) Config() *ToolBridgeConfig {
	if b == nil {
		return nil
	}
	return &ToolBridgeConfig{
		URL:   b.url,
		Token: b.token,
	}
}

func (b *jobToolBridge) Close() {
	if b == nil {
		return
	}
	b.cancel()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = b.server.Shutdown(shutdownCtx)
	_ = b.listener.Close()
}

func (b *jobToolBridge) Traces() []ToolCallTrace {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.traces) == 0 {
		return nil
	}
	out := make([]ToolCallTrace, len(b.traces))
	copy(out, b.traces)
	return out
}

func (b *jobToolBridge) EventTraces() []EventEmitTrace {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.eventTraces) == 0 {
		return nil
	}
	out := make([]EventEmitTrace, len(b.eventTraces))
	copy(out, b.eventTraces)
	return out
}

func (b *jobToolBridge) recordTrace(tr ToolCallTrace) {
	b.mu.Lock()
	b.traces = append(b.traces, tr)
	b.mu.Unlock()
}

func (b *jobToolBridge) recordEventTrace(tr EventEmitTrace) {
	b.mu.Lock()
	b.eventTraces = append(b.eventTraces, tr)
	b.mu.Unlock()
}

func (b *jobToolBridge) safeRedactString(s string) string {
	if b.redactString == nil || s == "" {
		return s
	}
	return b.redactString(s)
}

func (b *jobToolBridge) safeRedactAny(v any) any {
	if b.redactAny == nil || v == nil {
		return v
	}
	return b.redactAny(v)
}

func (b *jobToolBridge) authorizeRequest(w http.ResponseWriter, r *http.Request) bool {
	drainBody := func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxToolBridgeRequestBytes))
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		drainBody()
		writeBridgeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "missing bearer token"})
		return false
	}
	provided := strings.TrimSpace(strings.TrimPrefix(auth, prefix))
	if subtle.ConstantTimeCompare([]byte(provided), []byte(b.token)) != 1 {
		drainBody()
		writeBridgeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "invalid bearer token"})
		return false
	}
	return true
}

func (b *jobToolBridge) handleCallTool(w http.ResponseWriter, r *http.Request) {
	drainBody := func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxToolBridgeRequestBytes))
	}
	if !b.authorizeRequest(w, r) {
		return
	}

	toolID := strings.TrimSpace(r.PathValue("tool_id"))
	if err := ValidateToolID(toolID); err != nil {
		drainBody()
		writeBridgeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "tool_id": toolID, "error": err.Error()})
		return
	}
	if b.execFn == nil {
		drainBody()
		errMsg := "custom tools cannot invoke other custom tools"
		b.recordTrace(ToolCallTrace{ToolID: toolID, OK: false, Error: errMsg})
		writeBridgeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "tool_id": toolID, "error": errMsg})
		return
	}
	if _, ok := b.allowedSet[toolID]; !ok {
		drainBody()
		errMsg := fmt.Sprintf("tool %q is not allowed for this job (declare it in meta.allowed_tools)", toolID)
		b.recordTrace(ToolCallTrace{ToolID: toolID, OK: false, Error: errMsg})
		writeBridgeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "tool_id": toolID, "error": errMsg})
		return
	}

	var reqBody struct {
		Args map[string]any `json:"args"`
	}
	limited := io.LimitReader(r.Body, maxToolBridgeRequestBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		writeBridgeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "tool_id": toolID, "error": "failed to read request body"})
		return
	}
	if len(raw) > maxToolBridgeRequestBytes {
		writeBridgeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "tool_id": toolID, "error": "request body exceeds 1 MiB limit"})
		return
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &reqBody); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "tool_id": toolID, "error": fmt.Sprintf("invalid JSON body: %v", err)})
			return
		}
	}
	if reqBody.Args == nil {
		reqBody.Args = map[string]any{}
	}

	b.mu.Lock()
	if b.calls >= b.maxCalls {
		b.mu.Unlock()
		errMsg := fmt.Sprintf("max_tool_calls_per_job (%d) exceeded", b.maxCalls)
		b.recordTrace(ToolCallTrace{ToolID: toolID, OK: false, Error: errMsg})
		writeBridgeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "tool_id": toolID, "error": errMsg})
		return
	}
	b.calls++
	b.mu.Unlock()

	callCtx, cancelCall := context.WithCancel(b.parentCtx)
	defer cancelCall()
	go func() {
		select {
		case <-r.Context().Done():
			cancelCall()
		case <-callCtx.Done():
		}
	}()

	res, runErr := b.execFn(callCtx, toolID, reqBody.Args)
	durMS := res.Duration.Milliseconds()

	var traceArgs map[string]any
	if len(reqBody.Args) > 0 {
		if m, ok := b.safeRedactAny(reqBody.Args).(map[string]any); ok {
			traceArgs = m
		}
	}

	if runErr != nil {
		errMsg := b.safeRedactString(summarizeRunError(runErr, res.Stderr))
		b.recordTrace(ToolCallTrace{
			ToolID:     toolID,
			Args:       traceArgs,
			OK:         false,
			DurationMS: durMS,
			ExitCode:   res.ExitCode,
			TimedOut:   res.TimedOut,
			Error:      errMsg,
		})
		status := http.StatusOK
		switch {
		case errors.Is(runErr, ErrToolNotFound):
			status = http.StatusNotFound
		case errors.Is(runErr, ErrToolDisabled):
			status = http.StatusConflict
		}
		writeBridgeJSON(w, status, map[string]any{
			"ok":          false,
			"tool_id":     toolID,
			"duration_ms": durMS,
			"exit_code":   res.ExitCode,
			"timed_out":   res.TimedOut,
			"error":       errMsg,
		})
		return
	}

	redactedOutput := b.safeRedactAny(res.Output)
	b.recordTrace(ToolCallTrace{
		ToolID:     toolID,
		Args:       traceArgs,
		OK:         true,
		DurationMS: durMS,
	})
	writeBridgeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"tool_id":     toolID,
		"duration_ms": durMS,
		"output":      redactedOutput,
	})
}

func (b *jobToolBridge) handleEmitEvent(w http.ResponseWriter, r *http.Request) {
	if !b.authorizeRequest(w, r) {
		return
	}

	var reqBody struct {
		Name    string `json:"name"`
		Payload any    `json:"payload"`
	}
	limited := io.LimitReader(r.Body, maxToolBridgeRequestBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		writeBridgeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "failed to read request body"})
		return
	}
	if len(raw) > maxToolBridgeRequestBytes {
		writeBridgeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "request body exceeds 1 MiB limit"})
		return
	}
	if err := json.Unmarshal(raw, &reqBody); err != nil {
		writeBridgeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": fmt.Sprintf("invalid JSON body: %v", err)})
		return
	}

	eventName := strings.TrimSpace(reqBody.Name)
	if eventName == "" {
		writeBridgeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "event name must not be empty"})
		return
	}
	if IsReservedSystemEvent(eventName) {
		errMsg := fmt.Sprintf("event %q uses reserved system. prefix", eventName)
		b.recordEventTrace(EventEmitTrace{Event: eventName, OK: false, DryRun: b.dryRun, Error: errMsg})
		writeBridgeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "event": eventName, "error": errMsg})
		return
	}
	if b.emitEventFn == nil {
		errMsg := "event emission is not enabled for this script (declare meta.allowed_events)"
		b.recordEventTrace(EventEmitTrace{Event: eventName, OK: false, DryRun: b.dryRun, Error: errMsg})
		writeBridgeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "event": eventName, "error": errMsg})
		return
	}
	if _, ok := b.allowedEvents[eventName]; !ok {
		errMsg := fmt.Sprintf("event %q is not allowed for this script (declare it in meta.allowed_events)", eventName)
		b.recordEventTrace(EventEmitTrace{Event: eventName, OK: false, DryRun: b.dryRun, Error: errMsg})
		writeBridgeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "event": eventName, "error": errMsg})
		return
	}

	b.mu.Lock()
	if b.eventCalls >= b.maxCalls {
		b.mu.Unlock()
		errMsg := fmt.Sprintf("max event emissions (%d) exceeded", b.maxCalls)
		b.recordEventTrace(EventEmitTrace{Event: eventName, OK: false, DryRun: b.dryRun, Error: errMsg})
		writeBridgeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "event": eventName, "error": errMsg})
		return
	}
	b.eventCalls++
	b.mu.Unlock()

	callCtx, cancelCall := context.WithCancel(b.parentCtx)
	defer cancelCall()
	go func() {
		select {
		case <-r.Context().Done():
			cancelCall()
		case <-callCtx.Done():
		}
	}()

	res, emitErr := b.emitEventFn(callCtx, eventName, reqBody.Payload)
	if emitErr != nil {
		errMsg := b.safeRedactString(emitErr.Error())
		b.recordEventTrace(EventEmitTrace{Event: eventName, OK: false, DryRun: b.dryRun, Error: errMsg})
		status := http.StatusBadRequest
		switch {
		case errors.Is(emitErr, ErrReservedEventName), errors.Is(emitErr, ErrEventNotAllowed), errors.Is(emitErr, ErrEndpointEventForbidden):
			status = http.StatusForbidden
		case errors.Is(emitErr, ErrUnknownEventEndpoint):
			status = http.StatusNotFound
		case errors.Is(emitErr, ErrEventDebounced), errors.Is(emitErr, ErrMaxEventDepthExceeded):
			status = http.StatusTooManyRequests
		}
		writeBridgeJSON(w, status, map[string]any{
			"ok":    false,
			"event": eventName,
			"error": errMsg,
		})
		return
	}

	b.recordEventTrace(EventEmitTrace{
		Event:              res.Event,
		OK:                 true,
		DryRun:             b.dryRun,
		TriggeredEndpoints: res.TriggeredEndpoints,
		TriggeredJobs:      res.TriggeredJobs,
	})
	writeBridgeJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"event":               res.Event,
		"dry_run":             b.dryRun,
		"triggered_endpoints": res.TriggeredEndpoints,
		"triggered_jobs":      res.TriggeredJobs,
	})
}

func writeBridgeJSON(w http.ResponseWriter, status int, payload map[string]any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
