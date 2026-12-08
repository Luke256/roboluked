package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"roboluked/internal/llm"
)

type toolLoopResult struct {
	reply        Reply
	messages     []llm.Message
	escalated    bool
	fellBack     bool
	hitMaxRounds bool
}

func hasModelHistory(messages []llm.Message) bool {
	for _, m := range messages {
		if m.Role == llm.RoleModel {
			return true
		}
	}
	return false
}

func responseActionToolsForMode(mode string) []llm.ToolDef {
	staySilentTool := llm.ToolDef{
		Name:        ToolNameStaySilent,
		Description: "End the turn silently without sending any reply or emoji reaction. Use this when no response is needed (e.g., personal memos, mid-thought messages, third-party conversations, or an autonomous job with nothing worth notifying).",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}
	if mode == "auto_job" {
		return []llm.ToolDef{staySilentTool}
	}
	reactTool := llm.ToolDef{
		Name:        ToolNameReactMessage,
		Description: "React to the user's message with a single standard Unicode emoji (e.g., 👍, 👀, 😂, 🎉, 🙏, ☕) instead of sending a text reply, and end the turn.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"reaction": map[string]any{
					"type":        "string",
					"description": "A single standard Unicode emoji supported by Discord (e.g., 👍, 👀, 😂, 🎉, 🙏, ☕).",
				},
			},
			"required": []string{"reaction"},
		},
	}
	notifyProgressTool := llm.ToolDef{
		Name:        ToolNameNotifyProgress,
		Description: "Send a brief non-terminal interim message to the user right now while continuing to work in the same turn. Use only when a task will take noticeable time (e.g. fetching URLs, running scripts/dry_run, custom tools, or multi-step work) to let the user know what is about to happen. Do not use for quick replies, reactions, or silent turns; can be called in parallel with other tools.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message": map[string]any{
					"type":        "string",
					"description": "Short companion-tone status message (1 sentence) telling the user what you are about to do.",
				},
			},
			"required": []string{"message"},
		},
	}
	return []llm.ToolDef{reactTool, staySilentTool, notifyProgressTool}
}

func escalateToolDef() llm.ToolDef {
	return llm.ToolDef{
		Name:        ToolNameEscalateModel,
		Description: "Hand off the current turn to the stronger model for job/custom tool creation or script editing, complex code/design consultation, or deep specialized analysis. Do not escalate for routine web_search lookups or simple fact-checking. Can only be called once per turn.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"reason": map[string]any{
					"type":        "string",
					"description": "Brief reason why the stronger model is needed.",
				},
			},
			"required": []string{"reason"},
		},
	}
}

func isAuthoringOnlyTool(name string) bool {
	switch name {
	case "save_draft", "dry_run", "request_approval",
		"save_tool_draft", "dry_run_tool", "request_tool_approval",
		"list_available_secrets":
		return true
	default:
		return false
	}
}

func isAttachmentTool(name string) bool {
	return name == "list_attachments" || name == "read_attachment"
}

func buildToolDefs(base, action []llm.ToolDef, includeEscalate, hasAttachments bool) []llm.ToolDef {
	extra := 0
	if includeEscalate {
		extra = 1
	}
	defs := make([]llm.ToolDef, 0, len(base)+len(action)+extra)
	for _, td := range base {
		if includeEscalate && isAuthoringOnlyTool(td.Name) {
			continue
		}
		if !hasAttachments && isAttachmentTool(td.Name) {
			continue
		}
		defs = append(defs, td)
	}
	defs = append(defs, action...)
	if includeEscalate {
		defs = append(defs, escalateToolDef())
	}
	return defs
}

func isAllowedResponseActionTool(mode, name string) bool {
	if name == ToolNameStaySilent {
		return true
	}
	if name == ToolNameReactMessage && mode != "auto_job" {
		return true
	}
	return false
}

func resolveTerminalToolCall(tc llm.ToolCall) Reply {
	switch tc.Name {
	case ToolNameReactMessage:
		reaction := strings.TrimSpace(stringArg(tc.Args, "reaction"))
		if reaction == "" {
			reaction = "👍"
		}
		return Reply{
			Action:   ReplyActionReact,
			Reaction: reaction,
		}
	case ToolNameStaySilent:
		return Reply{Action: ReplyActionSilent}
	default:
		return Reply{Action: ReplyActionSilent}
	}
}

type handoffToolRecord struct {
	Name   string         `json:"name"`
	Args   map[string]any `json:"args,omitempty"`
	Result map[string]any `json:"result,omitempty"`
	Error  string         `json:"error,omitempty"`
}

func appendSentInterimNotices(baseText string, sentNotices []string) string {
	if len(sentNotices) == 0 {
		return baseText
	}
	var b strings.Builder
	b.WriteString(baseText)
	b.WriteString("\n\n## ユーザーへ送信済みの途中メッセージ\n")
	b.WriteString("前段モデルがすでに以下の途中メッセージをユーザーへ送信済みです。同じ前置きを繰り返さず、そのまま作業と最終回答へ進んでください。\n")
	for _, msg := range sentNotices {
		fmt.Fprintf(&b, "- %s\n", msg)
	}
	return b.String()
}

func buildHandoffUserMessage(initialUserText, reason string, history []handoffToolRecord, sentNotices []string) string {
	var b strings.Builder
	b.WriteString(appendSentInterimNotices(initialUserText, sentNotices))
	b.WriteString("\n\n## 前段モデルによる事前ツール実行結果（引き継ぎ）\n")
	if reason != "" {
		fmt.Fprintf(&b, "引き継ぎ理由: %s\n", reason)
	}
	b.WriteString("以下は前段モデルがすでに実行済みのツール結果です。重複実行を避け、この結果を引き継いで対応してください。\n")
	for i, rec := range history {
		fmt.Fprintf(&b, "\n### %d. %s\n", i+1, rec.Name)
		if len(rec.Args) > 0 {
			if raw, err := json.Marshal(rec.Args); err == nil {
				fmt.Fprintf(&b, "- args: %s\n", string(raw))
			}
		}
		if rec.Error != "" {
			fmt.Fprintf(&b, "- error: %s\n", rec.Error)
		} else if rec.Result != nil {
			if raw, err := json.Marshal(rec.Result); err == nil {
				fmt.Fprintf(&b, "- result: %s\n", string(raw))
			}
		}
	}
	return b.String()
}

func (a *Agent) runToolLoop(
	ctx context.Context,
	mode string,
	initialTarget llm.ModelTarget,
	escalateTarget *llm.ModelTarget,
	snap promptSnapshot,
	sysPrompt string,
	priorMessages []llm.Message,
	initialUserText string,
	buildFullTurnMsg func() (string, error),
	maxToolRounds int,
	rec *traceRecorder,
) (toolLoopResult, error) {
	baseToolDefs := a.tools.Definitions()
	actionToolDefs := responseActionToolsForMode(mode)
	activeTarget := initialTarget
	escalated := false
	fellBack := false
	allowFallback := !isModelFallbackSuppressed(ctx)
	failedProfiles := make(map[string]bool)
	trackHistory := escalateTarget != nil ||
		(allowFallback && (a.hasFallbackFor(initialTarget.Profile) ||
			(escalateTarget != nil && a.hasFallbackFor(escalateTarget.Profile))))
	toolDefs := buildToolDefs(baseToolDefs, actionToolDefs, escalateTarget != nil, snap.hasAttachments)
	messages := make([]llm.Message, 0, len(priorMessages)+1)
	messages = append(messages, priorMessages...)
	messages = append(messages, llm.Message{Role: llm.RoleUser, Text: initialUserText})
	resolveEscalationBaseText := func() string {
		if len(priorMessages) > 0 && buildFullTurnMsg != nil {
			if full, err := buildFullTurnMsg(); err == nil && full != "" {
				return full
			}
		}
		return initialUserText
	}
	cb := turnCallbacksFromContext(ctx)
	workingNotified := false
	emitWorking := func() {
		if !workingNotified {
			workingNotified = true
			cb.notifyWorking()
		}
	}
	var sentInterimNotices []string
	emitInterim := func(msg string) bool {
		msg = strings.TrimSpace(msg)
		if msg == "" || mode == "auto_job" {
			return false
		}
		if cb.sendInterim(msg) {
			sentInterimNotices = append(sentInterimNotices, msg)
			return true
		}
		return false
	}
	var executedHistory []handoffToolRecord
	toolRounds := 0
	stepNum := 0
	toolsRecorded := false
	var pendingSysPrompt string
	var pendingUserMsg string

	applyFallback := func(nextTarget llm.ModelTarget, cause error) {
		prevTarget := activeTarget
		log.Printf("agent: transient llm error on profile %q (%s), falling back to %q (%s): %v",
			prevTarget.Profile, prevTarget.Model, nextTarget.Profile, nextTarget.Model, cause)
		sameModel := isSameUnderlyingModel(prevTarget, nextTarget)
		activeTarget = nextTarget
		fellBack = true
		if !escalated && escalateTarget != nil &&
			(failedProfiles[escalateTarget.Profile] || isSameUnderlyingModel(activeTarget, *escalateTarget)) {
			escalateTarget = nil
			prevSysPrompt := sysPrompt
			sysPrompt = a.formatSystemPrompt(mode, snap, false)
			toolDefs = buildToolDefs(baseToolDefs, actionToolDefs, false, snap.hasAttachments)
			toolsRecorded = false
			if sysPrompt != prevSysPrompt {
				pendingSysPrompt = sysPrompt
			}
		}
		if !sameModel && hasModelHistory(messages) {
			var nextUserText string
			if len(executedHistory) > 0 {
				reason := fmt.Sprintf("前段モデル(%s)の一時エラーによるフォールバック", prevTarget.Model)
				nextUserText = buildHandoffUserMessage(resolveEscalationBaseText(), reason, executedHistory, sentInterimNotices)
			} else {
				nextUserText = appendSentInterimNotices(resolveEscalationBaseText(), sentInterimNotices)
			}
			messages = []llm.Message{{
				Role: llm.RoleUser,
				Text: nextUserText,
			}}
			pendingUserMsg = nextUserText
		}
	}

	for toolRounds < maxToolRounds {
		stepNum++
		stepStart := time.Now()
		resp, err := activeTarget.Client.Generate(ctx, llm.GenerateRequest{
			SystemPrompt: sysPrompt,
			Messages:     messages,
			Tools:        toolDefs,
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
		if !toolsRecorded {
			step.Tools = toolDefNames(toolDefs)
			toolsRecorded = true
		}
		if pendingSysPrompt != "" {
			step.SystemPrompt = pendingSysPrompt
			pendingSysPrompt = ""
		}
		if pendingUserMsg != "" {
			step.UserMessage = pendingUserMsg
			pendingUserMsg = ""
		}
		if err != nil {
			step.Error = err.Error()
			rec.recordStep(step)
			if allowFallback && ctx.Err() == nil && llm.IsTransientError(err) {
				failedProfiles[activeTarget.Profile] = true
				if nextTarget, ok := a.fallbackTarget(activeTarget.Profile, failedProfiles); ok {
					applyFallback(nextTarget, err)
					continue
				}
			}
			return toolLoopResult{escalated: escalated, fellBack: fellBack}, err
		}

		if len(resp.ToolCalls) == 0 {
			rec.recordStep(step)
			reply := parseReply(resp.Text)
			messages = append(messages, llm.Message{
				Role:          llm.RoleModel,
				Text:          resp.Text,
				ProviderParts: resp.ProviderParts,
			})
			return toolLoopResult{
				reply:     reply,
				messages:  messages,
				escalated: escalated,
				fellBack:  fellBack,
			}, nil
		}

		for _, tc := range resp.ToolCalls {
			step.ToolCalls = append(step.ToolCalls, TraceToolCall{
				Name: tc.Name,
				Args: truncateTraceValue(tc.Args, rec.maxFieldChars),
			})
		}

		// Check if the model requested dynamic escalation to the stronger profile.
		var escalateCall *llm.ToolCall
		hasRegularInTurn := false
		hasTerminalInTurn := false
		hasNotifyProgressInTurn := false
		for i := range resp.ToolCalls {
			tc := resp.ToolCalls[i]
			if tc.Name == ToolNameEscalateModel {
				if escalateCall == nil {
					tcCopy := tc
					escalateCall = &tcCopy
				}
				continue
			}
			if tc.Name == ToolNameNotifyProgress && mode != "auto_job" {
				hasNotifyProgressInTurn = true
				continue
			}
			if isAllowedResponseActionTool(mode, tc.Name) {
				hasTerminalInTurn = true
				continue
			}
			hasRegularInTurn = true
		}

		if escalateCall != nil && !escalated && escalateTarget != nil {
			reason := strings.TrimSpace(stringArg(escalateCall.Args, "reason"))

			// Allow at most one interim progress message per step to prevent double-posting.
			sentOneInStep := false
			notifySentByIdx := make(map[int]bool)
			for idx, tc := range resp.ToolCalls {
				if tc.Name == ToolNameNotifyProgress && mode != "auto_job" {
					msg := strings.TrimSpace(stringArg(tc.Args, "message"))
					if msg != "" && !sentOneInStep {
						notifySentByIdx[idx] = emitInterim(msg)
						sentOneInStep = true
					}
				}
			}
			// Emit working signal after interim notice so chat UIs (e.g. Discord typing)
			// remain visibly active underneath the sent notice.
			emitWorking()

			// Case 1: Clean restart on step 1 when no regular tools have executed yet.
			if len(executedHistory) == 0 && !hasRegularInTurn {
				for idx, tc := range resp.ToolCalls {
					if tc.Name == ToolNameEscalateModel {
						step.ToolResults = append(step.ToolResults, TraceToolResult{
							Name: tc.Name,
							Result: map[string]any{
								"escalated":  true,
								"to_profile": escalateTarget.Profile,
								"to_model":   escalateTarget.Model,
								"reason":     reason,
								"handoff":    "clean_restart",
							},
						})
					} else if tc.Name == ToolNameNotifyProgress && mode != "auto_job" {
						step.ToolResults = append(step.ToolResults, TraceToolResult{
							Name: tc.Name,
							Result: map[string]any{
								"ok":   true,
								"sent": notifySentByIdx[idx],
							},
						})
					} else if isAllowedResponseActionTool(mode, tc.Name) {
						step.ToolResults = append(step.ToolResults, TraceToolResult{
							Name: tc.Name,
							Result: map[string]any{
								"deferred": true,
								"reason":   "escalated to stronger model",
							},
						})
					}
				}
				rec.recordStep(step)
				activeTarget = *escalateTarget
				escalated = true
				prevSysPrompt := sysPrompt
				sysPrompt = a.formatSystemPrompt(mode, snap, false)
				toolDefs = buildToolDefs(baseToolDefs, actionToolDefs, false, snap.hasAttachments)
				escBaseText := resolveEscalationBaseText()
				nextUserText := appendSentInterimNotices(escBaseText, sentInterimNotices)
				messages = []llm.Message{{
					Role: llm.RoleUser,
					Text: nextUserText,
				}}
				toolsRecorded = false
				if sysPrompt != prevSysPrompt {
					pendingSysPrompt = sysPrompt
				}
				if nextUserText != initialUserText {
					pendingUserMsg = nextUserText
				}
				continue
			}

			// Case 2: Mid-turn escalation (prior or same-turn regular tools exist).
			// Execute any regular tools in this turn, then hand off a clean provider-agnostic
			// summary of all executed tool results to the stronger model.
			for idx, tc := range resp.ToolCalls {
				if tc.Name == ToolNameEscalateModel {
					step.ToolResults = append(step.ToolResults, TraceToolResult{
						Name: tc.Name,
						Result: map[string]any{
							"escalated":  true,
							"to_profile": escalateTarget.Profile,
							"to_model":   escalateTarget.Model,
							"reason":     reason,
							"handoff":    "summary",
						},
					})
					continue
				}
				if tc.Name == ToolNameNotifyProgress && mode != "auto_job" {
					step.ToolResults = append(step.ToolResults, TraceToolResult{
						Name: tc.Name,
						Result: map[string]any{
							"ok":   true,
							"sent": notifySentByIdx[idx],
						},
					})
					continue
				}
				if isAllowedResponseActionTool(mode, tc.Name) {
					step.ToolResults = append(step.ToolResults, TraceToolResult{
						Name: tc.Name,
						Result: map[string]any{
							"deferred": true,
							"reason":   "escalated to stronger model",
						},
					})
					continue
				}
				toolStart := time.Now()
				toolCtx, subCollector := withSubLLMCollector(ctx)
				out, execErr := a.tools.Execute(toolCtx, tc.Name, tc.Args)
				toolDurationMS := time.Since(toolStart).Milliseconds()
				traceRes := TraceToolResult{
					Name:        tc.Name,
					DurationMS:  toolDurationMS,
					SubLLMCalls: subCollector.snapshot(),
				}
				if execErr != nil {
					traceRes.Error = execErr.Error()
					executedHistory = append(executedHistory, handoffToolRecord{
						Name:  tc.Name,
						Args:  tc.Args,
						Error: execErr.Error(),
					})
				} else {
					traceRes.Result = truncateTraceValue(out, rec.maxFieldChars)
					executedHistory = append(executedHistory, handoffToolRecord{
						Name:   tc.Name,
						Args:   tc.Args,
						Result: out,
					})
				}
				step.ToolResults = append(step.ToolResults, traceRes)
			}
			if hasRegularInTurn {
				toolRounds++
			}
			rec.recordStep(step)
			activeTarget = *escalateTarget
			escalated = true
			prevSysPrompt := sysPrompt
			sysPrompt = a.formatSystemPrompt(mode, snap, false)
			toolDefs = buildToolDefs(baseToolDefs, actionToolDefs, false, snap.hasAttachments)
			handoffText := buildHandoffUserMessage(resolveEscalationBaseText(), reason, executedHistory, sentInterimNotices)
			messages = []llm.Message{{
				Role: llm.RoleUser,
				Text: handoffText,
			}}
			toolsRecorded = false
			if sysPrompt != prevSysPrompt {
				pendingSysPrompt = sysPrompt
			}
			pendingUserMsg = handoffText
			continue
		}

		// Deliver at most one non-terminal notify_progress call per step before running regular
		// tools so the user sees what is about to happen before slow tools block.
		notifySentByIdx := make(map[int]bool)
		if hasNotifyProgressInTurn {
			sentOneInStep := false
			for idx, tc := range resp.ToolCalls {
				if tc.Name == ToolNameNotifyProgress && mode != "auto_job" {
					msg := strings.TrimSpace(stringArg(tc.Args, "message"))
					if msg != "" && !sentOneInStep {
						notifySentByIdx[idx] = emitInterim(msg)
						sentOneInStep = true
					}
				}
			}
		}
		if (hasRegularInTurn && !hasTerminalInTurn) || hasNotifyProgressInTurn {
			emitWorking()
		}

		// Record assistant's tool call turn, preserving provider-native parts (e.g., thoughtSignature).
		messages = append(messages, llm.Message{
			Role:          llm.RoleModel,
			Text:          resp.Text,
			ToolCalls:     resp.ToolCalls,
			ProviderParts: resp.ProviderParts,
		})

		// Execute all regular tool calls requested in this round together (parallel calls count
		// as one round rather than truncating mid-turn). Terminal response action tools
		// (react_message / stay_silent) end the loop once all regular tool calls in the turn succeed.
		type pendingTerminal struct {
			idx int
			tc  llm.ToolCall
		}
		results := make([]llm.ToolResult, 0, len(resp.ToolCalls))
		var terminals []pendingTerminal
		regularToolErr := false
		executedNonTerminalInTurn := false
		for idx, tc := range resp.ToolCalls {
			if tc.Name == ToolNameEscalateModel {
				// Defensive: escalate_model called when unavailable or already escalated.
				regularToolErr = true
				executedNonTerminalInTurn = true
				errMsg := "model escalation is not available or already performed in this turn"
				results = append(results, llm.ToolResult{
					CallID:  tc.ID,
					Name:    tc.Name,
					Content: map[string]any{"error": errMsg},
				})
				step.ToolResults = append(step.ToolResults, TraceToolResult{
					Name:     tc.Name,
					Rejected: true,
					Error:    errMsg,
				})
				continue
			}
			if tc.Name == ToolNameNotifyProgress && mode != "auto_job" {
				executedNonTerminalInTurn = true
				msg := strings.TrimSpace(stringArg(tc.Args, "message"))
				var resMap map[string]any
				if msg == "" {
					resMap = map[string]any{"error": "message must not be empty"}
					step.ToolResults = append(step.ToolResults, TraceToolResult{
						Name:  tc.Name,
						Error: "message must not be empty",
					})
				} else {
					resMap = map[string]any{"ok": true, "sent": notifySentByIdx[idx]}
					step.ToolResults = append(step.ToolResults, TraceToolResult{
						Name:   tc.Name,
						Result: resMap,
					})
				}
				results = append(results, llm.ToolResult{
					CallID:  tc.ID,
					Name:    tc.Name,
					Content: resMap,
				})
				continue
			}
			if isAllowedResponseActionTool(mode, tc.Name) {
				terminals = append(terminals, pendingTerminal{idx: idx, tc: tc})
				results = append(results, llm.ToolResult{
					CallID: tc.ID,
					Name:   tc.Name,
				})
				continue
			}
			executedNonTerminalInTurn = true
			toolStart := time.Now()
			toolCtx, subCollector := withSubLLMCollector(ctx)
			out, execErr := a.tools.Execute(toolCtx, tc.Name, tc.Args)
			toolDurationMS := time.Since(toolStart).Milliseconds()
			traceRes := TraceToolResult{
				Name:        tc.Name,
				DurationMS:  toolDurationMS,
				SubLLMCalls: subCollector.snapshot(),
			}
			if execErr != nil {
				regularToolErr = true
				traceRes.Error = execErr.Error()
				out = map[string]any{"error": execErr.Error()}
				if trackHistory {
					executedHistory = append(executedHistory, handoffToolRecord{
						Name:  tc.Name,
						Args:  tc.Args,
						Error: execErr.Error(),
					})
				}
			} else {
				traceRes.Result = truncateTraceValue(out, rec.maxFieldChars)
				if trackHistory {
					executedHistory = append(executedHistory, handoffToolRecord{
						Name:   tc.Name,
						Args:   tc.Args,
						Result: out,
					})
				}
			}
			step.ToolResults = append(step.ToolResults, traceRes)
			results = append(results, llm.ToolResult{
				CallID:  tc.ID,
				Name:    tc.Name,
				Content: out,
			})
		}
		if len(terminals) > 0 {
			if !regularToolErr {
				var terminalReply *Reply
				for _, pt := range terminals {
					r := resolveTerminalToolCall(pt.tc)
					resMap := map[string]any{"ok": true, "action": r.Action}
					if r.Action == ReplyActionReact {
						resMap["reaction"] = r.Reaction
					}
					step.ToolResults = append(step.ToolResults, TraceToolResult{
						Name:   pt.tc.Name,
						Result: resMap,
					})
					if terminalReply == nil || (terminalReply.Action == ReplyActionSilent && r.Action == ReplyActionReact) {
						rCopy := r
						terminalReply = &rCopy
					}
				}
				rec.recordStep(step)
				return toolLoopResult{reply: *terminalReply, escalated: escalated, fellBack: fellBack}, nil
			}
			for _, pt := range terminals {
				resMap := map[string]any{
					"deferred": true,
					"reason":   "another tool call in the same turn failed",
				}
				results[pt.idx].Content = resMap
				step.ToolResults = append(step.ToolResults, TraceToolResult{
					Name:   pt.tc.Name,
					Result: resMap,
				})
			}
		}
		if executedNonTerminalInTurn {
			toolRounds++
		}
		rec.recordStep(step)
		messages = append(messages, llm.Message{
			Role:        llm.RoleTool,
			ToolResults: results,
		})
	}

	// Maximum tool rounds exhausted: make one final call keeping the exact same Tools prefix
	// so Gemini Implicit Context Caching remains warm, while instructing the model not to call tools.
	finalUserText := "ツール呼び出しの上限に達しました。追加のツールは呼ばず、これまでの情報だけでユーザーへの最終返信メッセージを通常のテキストで返してください。"
	for {
		stepNum++
		finalMsgs := append([]llm.Message(nil), messages...)
		if n := len(finalMsgs); n > 0 && finalMsgs[n-1].Role == llm.RoleUser && len(finalMsgs[n-1].ToolResults) == 0 {
			finalMsgs[n-1].Text = finalMsgs[n-1].Text + "\n\n" + finalUserText
		} else {
			finalMsgs = append(finalMsgs, llm.Message{
				Role: llm.RoleUser,
				Text: finalUserText,
			})
		}
		finalStart := time.Now()
		finalResp, err := activeTarget.Client.Generate(ctx, llm.GenerateRequest{
			SystemPrompt: sysPrompt,
			Messages:     finalMsgs,
			Tools:        toolDefs,
		})
		finalStep := TraceStep{
			Step:        stepNum,
			Profile:     activeTarget.Profile,
			Model:       activeTarget.Model,
			FinalSynth:  true,
			DurationMS:  time.Since(finalStart).Milliseconds(),
			Usage:       finalResp.Usage,
			UserMessage: finalUserText,
			Thoughts:    truncateTraceText(finalResp.Thoughts, rec.maxFieldChars),
			ModelText:   truncateTraceText(finalResp.Text, rec.maxFieldChars),
		}
		if !toolsRecorded {
			finalStep.Tools = toolDefNames(toolDefs)
			toolsRecorded = true
		}
		if pendingSysPrompt != "" {
			finalStep.SystemPrompt = pendingSysPrompt
			pendingSysPrompt = ""
		}
		if pendingUserMsg != "" {
			finalStep.UserMessage = pendingUserMsg + "\n\n---\n\n" + finalUserText
			pendingUserMsg = ""
		}
		if err != nil {
			finalStep.Error = err.Error()
			rec.recordStep(finalStep)
			if allowFallback && ctx.Err() == nil && llm.IsTransientError(err) {
				failedProfiles[activeTarget.Profile] = true
				if nextTarget, ok := a.fallbackTarget(activeTarget.Profile, failedProfiles); ok {
					applyFallback(nextTarget, err)
					continue
				}
			}
			return toolLoopResult{escalated: escalated, fellBack: fellBack, hitMaxRounds: true}, err
		}
		for _, tc := range finalResp.ToolCalls {
			finalStep.ToolCalls = append(finalStep.ToolCalls, TraceToolCall{
				Name: tc.Name,
				Args: truncateTraceValue(tc.Args, rec.maxFieldChars),
			})
		}
		rec.recordStep(finalStep)
		if len(finalResp.ToolCalls) > 0 || strings.TrimSpace(finalResp.Text) == "" {
			return toolLoopResult{escalated: escalated, fellBack: fellBack, hitMaxRounds: true}, fmt.Errorf("%w (max %d tool rounds)", ErrAgentMaxStepsExceeded, maxToolRounds)
		}
		return toolLoopResult{reply: parseReply(finalResp.Text), escalated: escalated, fellBack: fellBack, hitMaxRounds: true}, nil
	}
}

func parseReply(raw string) Reply {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return Reply{Action: ReplyActionSilent}
	}
	if parsed, ok := tryParseReplyJSON(trimmed); ok {
		return parsed
	}
	return Reply{
		Action: ReplyActionReply,
		Text:   trimmed,
	}
}

func tryParseReplyJSON(s string) (Reply, bool) {
	cleaned := strings.TrimSpace(s)
	if strings.HasPrefix(cleaned, "```") {
		if idx := strings.IndexByte(cleaned, '\n'); idx >= 0 {
			header := strings.TrimSpace(cleaned[3:idx])
			if header == "" || strings.EqualFold(header, "json") || strings.EqualFold(header, "jsonc") {
				cleaned = cleaned[idx+1:]
			} else {
				return Reply{}, false
			}
		} else {
			cleaned = strings.TrimPrefix(cleaned, "```json")
			cleaned = strings.TrimPrefix(cleaned, "```JSON")
			cleaned = strings.TrimPrefix(cleaned, "```")
		}
		cleaned = strings.TrimSuffix(strings.TrimSpace(cleaned), "```")
		cleaned = strings.TrimSpace(cleaned)
	}
	if !strings.HasPrefix(cleaned, "{") {
		return Reply{}, false
	}

	r, ok := decodeReplyJSONObject(cleaned)
	if !ok {
		sanitized := sanitizeMalformedReplyJSON(cleaned)
		if sanitized != cleaned {
			r, ok = decodeReplyJSONObject(sanitized)
		}
	}
	if !ok {
		return Reply{}, false
	}
	action := strings.ToLower(strings.TrimSpace(r.Action))
	switch action {
	case ReplyActionReply:
		r.Action = ReplyActionReply
		r.Text = strings.TrimSpace(r.Text)
		if r.Text == "" {
			return Reply{Action: ReplyActionSilent}, true
		}
		return r, true
	case ReplyActionReact:
		r.Action = ReplyActionReact
		r.Reaction = strings.TrimSpace(r.Reaction)
		if r.Reaction == "" {
			r.Reaction = "👍"
		}
		return r, true
	case ReplyActionSilent:
		return Reply{Action: ReplyActionSilent}, true
	default:
		return Reply{}, false
	}
}

// decodeReplyJSONObject decodes a single Reply JSON object, tolerating stray trailing '}'
// characters and whitespace (e.g. `{"action":"reply","text":"..."}}`) while rejecting
// arbitrary trailing prose.
func decodeReplyJSONObject(s string) (Reply, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	var r Reply
	if err := dec.Decode(&r); err != nil {
		return Reply{}, false
	}
	rest := strings.TrimSpace(s[dec.InputOffset():])
	if rest != "" && strings.Trim(rest, "} \t\r\n") != "" {
		return Reply{}, false
	}
	return r, true
}

// sanitizeMalformedReplyJSON defensively repairs common LLM JSON mistakes observed in legacy
// reply JSON (block comments like /* */ outside strings, raw newlines inside strings).
func sanitizeMalformedReplyJSON(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inString := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inString {
			if escaped {
				b.WriteByte(ch)
				escaped = false
				continue
			}
			switch ch {
			case '\\':
				b.WriteByte(ch)
				escaped = true
			case '"':
				b.WriteByte(ch)
				inString = false
			case '\n':
				b.WriteString(`\n`)
			case '\r':
				b.WriteString(`\r`)
			default:
				b.WriteByte(ch)
			}
			continue
		}
		if ch == '"' {
			inString = true
			b.WriteByte(ch)
			continue
		}
		if ch == '/' && i+1 < len(s) && s[i+1] == '*' {
			end := strings.Index(s[i+2:], "*/")
			if end >= 0 {
				i = i + 2 + end + 1
				continue
			}
		}
		b.WriteByte(ch)
	}
	return strings.TrimSpace(b.String())
}
