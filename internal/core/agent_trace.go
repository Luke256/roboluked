package core

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"roboluked/internal/db"
	"roboluked/internal/llm"
)

const defaultTraceMaxFieldChars = 16000

// TraceStep captures a single LLM Generate call and any tool executions that followed it.
type TraceStep struct {
	Step         int               `json:"step"`
	Profile      string            `json:"profile,omitempty"`
	Model        string            `json:"model,omitempty"`
	FinalSynth   bool              `json:"final_synth,omitempty"`
	DurationMS   int64             `json:"duration_ms"`
	Usage        *llm.Usage        `json:"usage,omitempty"`
	SystemPrompt string            `json:"system_prompt,omitempty"`
	UserMessage  string            `json:"user_message,omitempty"`
	Tools        []string          `json:"tools,omitempty"`
	Thoughts     string            `json:"thoughts,omitempty"`
	ModelText    string            `json:"model_text,omitempty"`
	ToolCalls    []TraceToolCall   `json:"tool_calls,omitempty"`
	ToolResults  []TraceToolResult `json:"tool_results,omitempty"`
	Error        string            `json:"error,omitempty"`
}

// TraceToolCall captures one tool invocation requested by the model.
type TraceToolCall struct {
	Name string `json:"name"`
	Args any    `json:"args,omitempty"`
}

// TraceSubLLMCall captures a standalone LLM Generate sub-call invoked inside a tool
// (e.g., web_search grounded generation) so its model, prompt/response, and token usage are recorded.
type TraceSubLLMCall struct {
	Profile      string                `json:"profile,omitempty"`
	Model        string                `json:"model,omitempty"`
	DurationMS   int64                 `json:"duration_ms,omitempty"`
	Usage        *llm.Usage            `json:"usage,omitempty"`
	SystemPrompt string                `json:"system_prompt,omitempty"`
	UserPrompt   string                `json:"user_prompt,omitempty"`
	ResponseText string                `json:"response_text,omitempty"`
	Sources      []llm.GroundingSource `json:"sources,omitempty"`
	Error        string                `json:"error,omitempty"`
}

// TraceToolResult captures the outcome and timing of executing a single tool call.
type TraceToolResult struct {
	Name        string            `json:"name"`
	DurationMS  int64             `json:"duration_ms"`
	Rejected    bool              `json:"rejected,omitempty"`
	Error       string            `json:"error,omitempty"`
	Result      any               `json:"result,omitempty"`
	SubLLMCalls []TraceSubLLMCall `json:"sub_llm_calls,omitempty"`
}

type subLLMCollectorKey struct{}

type subLLMCollector struct {
	mu    sync.Mutex
	calls []TraceSubLLMCall
}

func withSubLLMCollector(ctx context.Context) (context.Context, *subLLMCollector) {
	c := &subLLMCollector{}
	return context.WithValue(ctx, subLLMCollectorKey{}, c), c
}

func recordSubLLMCall(ctx context.Context, call TraceSubLLMCall) {
	c, ok := ctx.Value(subLLMCollectorKey{}).(*subLLMCollector)
	if !ok || c == nil {
		return
	}
	c.mu.Lock()
	c.calls = append(c.calls, call)
	c.mu.Unlock()
}

func (c *subLLMCollector) snapshot() []TraceSubLLMCall {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.calls) == 0 {
		return nil
	}
	out := make([]TraceSubLLMCall, len(c.calls))
	copy(out, c.calls)
	return out
}

type traceRecorder struct {
	agent            *Agent
	startedAt        time.Time
	startedMono      time.Time
	mode             string
	triggerMessageID *int64
	jobID            *string
	model            string
	systemPrompt     string
	userInput        string
	turnInput        string
	maxFieldChars    int

	steps         []TraceStep
	modelsUsed    []string
	llmCalls      int
	toolCalls     int
	promptTokens  int
	outputTokens  int
	thoughtTokens int
	cachedTokens  int
	totalTokens   int
}

func (a *Agent) traceMaxFieldChars() int {
	if a != nil && a.cfg != nil && a.cfg.AgentTrace.MaxFieldChars > 0 {
		return a.cfg.AgentTrace.MaxFieldChars
	}
	return defaultTraceMaxFieldChars
}

func (a *Agent) newTraceRecorder(mode string, triggerMessageID int64, jobID, initialModel, systemPrompt, userInput, turnInput string) *traceRecorder {
	maxChars := a.traceMaxFieldChars()
	model := strings.TrimSpace(initialModel)
	if a.cfg != nil {
		if model == "" {
			if _, mc, ok := a.cfg.LLM.ModelForRoute(mode); ok {
				model = mc.Model
			}
		}
	}
	r := &traceRecorder{
		agent:         a,
		startedAt:     a.now().UTC(),
		startedMono:   time.Now(),
		mode:          mode,
		model:         model,
		systemPrompt:  systemPrompt,
		userInput:     userInput,
		turnInput:     turnInput,
		maxFieldChars: maxChars,
	}
	if triggerMessageID > 0 {
		id := triggerMessageID
		r.triggerMessageID = &id
	}
	if strings.TrimSpace(jobID) != "" {
		id := strings.TrimSpace(jobID)
		r.jobID = &id
	}
	return r
}

func (r *traceRecorder) addUsage(u *llm.Usage) {
	if u == nil {
		return
	}
	r.promptTokens += u.PromptTokens
	r.outputTokens += u.OutputTokens
	r.thoughtTokens += u.ThoughtTokens
	r.cachedTokens += u.CachedTokens
	r.totalTokens += u.TotalTokens
}

func (r *traceRecorder) recordStep(step TraceStep) {
	if r == nil {
		return
	}
	r.llmCalls++
	if m := strings.TrimSpace(step.Model); m != "" {
		if len(r.modelsUsed) == 0 || r.modelsUsed[len(r.modelsUsed)-1] != m {
			r.modelsUsed = append(r.modelsUsed, m)
		}
	}
	r.addUsage(step.Usage)
	for _, tr := range step.ToolResults {
		if !tr.Rejected {
			r.toolCalls++
		}
		for _, sc := range tr.SubLLMCalls {
			r.llmCalls++
			r.addUsage(sc.Usage)
		}
	}
	r.steps = append(r.steps, step)
}

func (r *traceRecorder) finish(ctx context.Context, reply Reply, runErr error) {
	if r == nil || r.agent == nil || r.agent.db == nil || r.agent.cfg == nil {
		return
	}
	if !r.agent.cfg.AgentTrace.Enabled {
		return
	}

	stepsJSON := "[]"
	if len(r.steps) > 0 {
		if b, err := json.Marshal(r.steps); err == nil {
			stepsJSON = string(b)
		}
	}

	finalAction := reply.Action
	finalText := reply.Text
	if finalAction == ReplyActionReact {
		finalText = reply.Reaction
	}
	var errPtr *string
	if runErr != nil {
		finalAction = "error"
		s := runErr.Error()
		errPtr = &s
	} else if finalAction == "" {
		finalAction = ReplyActionSilent
	}

	durationMS := time.Since(r.startedMono).Milliseconds()
	if durationMS < 0 {
		durationMS = 0
	}

	traceModel := r.model
	if len(r.modelsUsed) > 0 {
		traceModel = strings.Join(r.modelsUsed, " -> ")
	}

	trace := db.AgentTrace{
		Mode:             r.mode,
		TriggerMessageID: r.triggerMessageID,
		JobID:            r.jobID,
		Model:            traceModel,
		SystemPrompt:     r.systemPrompt,
		UserInput:        truncateTraceText(r.userInput, r.maxFieldChars),
		TurnInput:        r.turnInput,
		StepsJSON:        stepsJSON,
		LLMCalls:         r.llmCalls,
		ToolCalls:        r.toolCalls,
		FinalAction:      finalAction,
		FinalText:        truncateTraceText(finalText, r.maxFieldChars),
		ErrorText:        errPtr,
		PromptTokens:     r.promptTokens,
		OutputTokens:     r.outputTokens,
		ThoughtTokens:    r.thoughtTokens,
		CachedTokens:     r.cachedTokens,
		TotalTokens:      r.totalTokens,
		DurationMS:       durationMS,
		CreatedAt:        r.startedAt,
	}

	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()

	if _, err := r.agent.db.InsertAgentTrace(writeCtx, trace); err != nil {
		log.Printf("agent: insert trace failed: %v", err)
		return
	}

	maxRecords := r.agent.cfg.AgentTrace.MaxRecords
	var olderThan *time.Time
	if days := r.agent.cfg.AgentTrace.RetentionDays; days > 0 {
		cutoff := r.agent.now().UTC().AddDate(0, 0, -days)
		olderThan = &cutoff
	}
	if maxRecords > 0 || olderThan != nil {
		if _, err := r.agent.db.PruneAgentTraces(writeCtx, maxRecords, olderThan); err != nil {
			log.Printf("agent: prune traces failed: %v", err)
		}
	}
}

func toolDefNames(defs []llm.ToolDef) []string {
	if len(defs) == 0 {
		return nil
	}
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		if d.Name != "" {
			names = append(names, d.Name)
		}
	}
	return names
}

func truncateTraceText(s string, maxChars int) string {
	if maxChars <= 0 || utf8.RuneCountInString(s) <= maxChars {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxChars]) + "...(truncated)"
}

func truncateTraceValue(v any, maxChars int) any {
	if v == nil || maxChars <= 0 {
		return v
	}
	b, err := json.Marshal(v)
	if err != nil {
		return truncateTraceText(err.Error(), maxChars)
	}
	origRunes := utf8.RuneCount(b)
	if origRunes <= maxChars {
		return v
	}
	return map[string]any{
		"_truncated": true,
		"orig_chars": origRunes,
		"preview":    truncateTraceText(string(b), maxChars),
	}
}
