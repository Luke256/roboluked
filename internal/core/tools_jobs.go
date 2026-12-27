package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

func toolListJobs(eng *Engine) (map[string]any, error) {
	jobsDir := eng.Config().Paths.JobsDir
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{"jobs": []any{}}, nil
		}
		return nil, err
	}

	items := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(jobsDir, e.Name())
		hasProd := fileExists(filepath.Join(dir, "meta.json"))
		hasDraft := fileExists(filepath.Join(dir, "meta.draft.json")) || fileExists(filepath.Join(dir, "script.draft.py"))
		if !hasProd && !hasDraft {
			continue
		}
		var meta JobMeta
		if hasProd {
			if m, err := LoadJobMeta(filepath.Join(dir, "meta.json")); err == nil {
				meta = m
			}
		} else if fileExists(filepath.Join(dir, "meta.draft.json")) {
			if m, err := LoadJobMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
				meta = m
				meta.Status = JobStatusDraft
			}
		} else {
			meta = JobMeta{ID: e.Name(), Status: JobStatusDraft}
		}
		items = append(items, map[string]any{
			"id":               meta.ID,
			"name":             meta.Name,
			"description":      meta.Description,
			"status":           meta.Status,
			"triggers":         meta.Triggers,
			"args":             meta.Args,
			"stores":           meta.Stores,
			"env_keys":         meta.EnvKeys,
			"attachment_ids":   meta.AttachmentIDs,
			"allowed_channels": meta.AllowedChannels,
			"allowed_tools":    meta.AllowedTools,
			"allowed_events":   meta.AllowedEvents,
			"model_profile":    meta.ModelProfile,
			"state":            meta.State,
			"has_draft":        hasDraft,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		return fmt.Sprint(items[i]["id"]) < fmt.Sprint(items[j]["id"])
	})
	return map[string]any{"jobs": items}, nil
}

func toolReadJob(ctx context.Context, eng *Engine, jobID string) (map[string]any, error) {
	dir, err := eng.Jobs().JobDir(jobID)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrJobNotFound, jobID)
	}

	out := map[string]any{"job_id": jobID}
	if m, err := LoadJobMeta(filepath.Join(dir, "meta.json")); err == nil {
		out["meta"] = m
	}
	if m, err := LoadJobMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
		out["draft_meta"] = m
	}
	if b, err := os.ReadFile(filepath.Join(dir, "script.py")); err == nil {
		out["script"] = string(b)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "script.draft.py")); err == nil {
		out["draft_script"] = string(b)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "last_run.log")); err == nil {
		out["last_run_log"] = truncateRunes(string(b), 4000)
	}
	if eng.DB() != nil {
		if runs, err := eng.DB().ListJobRuns(ctx, jobID, 5); err == nil {
			out["recent_runs"] = runs
		}
	}
	return redactToolOutput(eng, out), nil
}

func toolSaveDraft(eng *Engine, args map[string]any) (map[string]any, error) {
	jobID := stringArg(args, "job_id")
	if err := ValidateJobID(jobID); err != nil {
		return nil, err
	}
	var metaPatch map[string]any
	if rawMeta, ok := args["meta"]; ok && rawMeta != nil {
		m, ok := rawMeta.(map[string]any)
		if !ok {
			return nil, errors.New("meta must be a JSON object")
		}
		metaPatch = m
	}
	var scriptPtr *string
	if rawScript, ok := args["script"]; ok && rawScript != nil {
		s, ok := rawScript.(string)
		if !ok {
			return nil, errors.New("script must be a string")
		}
		if strings.TrimSpace(s) == "" {
			return nil, errors.New("script must not be empty")
		}
		scriptPtr = &s
	}
	replaceMeta := false
	if rawReplace, ok := args["replace_meta"]; ok && rawReplace != nil {
		b, ok := rawReplace.(bool)
		if !ok {
			return nil, errors.New("replace_meta must be a boolean")
		}
		replaceMeta = b
	}

	effectiveAttIDs := resolveEffectiveDraftAttachmentIDs(eng, jobID, metaPatch, replaceMeta)
	effectiveArgs := resolveEffectiveDraftArgs(eng, jobID, metaPatch, replaceMeta)
	effectiveStores := resolveEffectiveDraftStores(eng, jobID, metaPatch, replaceMeta)
	effectiveAllowedTools := resolveEffectiveDraftAllowedTools(eng, jobID, metaPatch, replaceMeta)
	effectiveAllowedEvents := resolveEffectiveDraftAllowedEvents(eng, jobID, metaPatch, replaceMeta)
	if err := validateAgentDraftArgs(effectiveAttIDs, effectiveArgs); err != nil {
		return nil, err
	}
	if err := validateDraftAllowedToolsAvailable(eng, effectiveAllowedTools); err != nil {
		return nil, err
	}
	if err := validateDraftAllowedEventsAvailable(eng, effectiveAllowedEvents); err != nil {
		return nil, err
	}
	if scriptPtr != nil {
		if err := validateAgentDraftScript(effectiveAttIDs, effectiveStores, effectiveAllowedTools, effectiveAllowedEvents, *scriptPtr); err != nil {
			return nil, err
		}
	}

	savedMeta, changedFields, err := eng.Jobs().SaveDraftPatch(jobID, metaPatch, scriptPtr, replaceMeta)
	if err != nil {
		return nil, err
	}

	resp := map[string]any{
		"ok":             true,
		"job_id":         jobID,
		"changed_fields": changedFields,
		"meta":           savedMeta,
	}
	if scriptPtr == nil {
		if existingScript, ok := readEffectiveJobScript(eng, jobID); ok {
			if err := validateAgentDraftScript(savedMeta.AttachmentIDs, savedMeta.Stores, savedMeta.AllowedTools, savedMeta.AllowedEvents, existingScript); err != nil {
				resp["warnings"] = []string{err.Error()}
			}
		}
	}
	return redactToolOutput(eng, resp), nil
}

func toolDryRun(ctx context.Context, eng *Engine, args map[string]any) (map[string]any, error) {
	jobID := stringArg(args, "job_id")
	dir, err := eng.Jobs().JobDir(jobID)
	if err != nil {
		return nil, err
	}

	useDraft := fileExists(filepath.Join(dir, "script.draft.py")) || fileExists(filepath.Join(dir, "meta.draft.json"))
	if rawUseDraft, ok := args["use_draft"]; ok {
		if b, ok := rawUseDraft.(bool); ok {
			useDraft = b
		}
	}

	var argsOverride map[string]any
	if rawArgs, ok := args["args"]; ok && rawArgs != nil {
		if m, ok := rawArgs.(map[string]any); ok {
			argsOverride = m
		}
	}

	var effectiveJob JobMeta
	var hasEffectiveJob bool
	if useDraft && fileExists(filepath.Join(dir, "meta.draft.json")) {
		if m, err := LoadJobMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			effectiveJob = m
			hasEffectiveJob = true
		}
	} else if m, err := eng.Jobs().GetJob(jobID); err == nil {
		effectiveJob = m
		hasEffectiveJob = true
	}

	eventName := stringArg(args, "event_name")
	trigger := "manual"
	if eventName != "" {
		trigger = "event"
	}

	res, runErr := eng.DryRunJob(ctx, jobID, RunScriptInput{
		Trigger:      trigger,
		EventName:    eventName,
		EventPayload: args["event_payload"],
		DryRun:       true,
		UseDraft:     useDraft,
		ArgsOverride: argsOverride,
	})

	out := map[string]any{
		"exit_code":   res.ExitCode,
		"timed_out":   res.TimedOut,
		"duration_ms": res.Duration.Milliseconds(),
		"stdout":      truncateRunes(res.Stdout, 4000),
		"stderr":      truncateRunes(res.Stderr, 4000),
		"output":      res.Output,
	}
	if len(res.ToolCalls) > 0 {
		out["tool_calls"] = res.ToolCalls
	}
	if len(res.EmittedEvents) > 0 {
		out["emitted_events"] = res.EmittedEvents
	}
	if hasEffectiveJob {
		stdinArgs := effectiveJob.Args
		if argsOverride != nil {
			stdinArgs = argsOverride
		}
		if stdinArgs == nil {
			stdinArgs = map[string]any{}
		}
		var dryAtts []ScriptAttachment
		if len(effectiveJob.AttachmentIDs) > 0 {
			if resolved, err := eng.resolveJobAttachments(ctx, effectiveJob.AttachmentIDs, false); err == nil {
				dryAtts = resolved
			}
		}
		out["stdin_input"] = ScriptInput{
			Args: stdinArgs,
			Context: ScriptContext{
				Trigger:       trigger,
				EventName:     eventName,
				EventPayload:  args["event_payload"],
				DryRun:        true,
				Attachments:   dryAtts,
				AllowedTools:  effectiveJob.AllowedTools,
				AllowedEvents: effectiveJob.AllowedEvents,
			},
		}
	}
	if runErr != nil {
		out["error"] = runErr.Error()
	} else if res.Output != nil {
		var warnings []string
		hasAttachmentIDs := hasEffectiveJob && len(effectiveJob.AttachmentIDs) > 0
		if hasAttachmentIDs && res.Output.Notify {
			warnings = append(warnings,
				"attachment_ids is set, but dry_run returned notify=true; ensure the script reads input from sys.stdin (json.load(sys.stdin)['context']) rather than os.environ, and returns notify=false early when context['dry_run'] is true")
		}
		if !hasAttachmentIDs && !res.Output.Notify && strings.TrimSpace(res.Output.Message) != "" {
			warnings = append(warnings,
				"output.message is set, but output.notify is false; scheduled runs will NOT send notifications unless the script outputs \"notify\": true")
		}
		if len(warnings) > 0 {
			out["warnings"] = warnings
		}
	}
	return redactToolOutput(eng, out), nil
}

var nonexistentJobEnvVars = []string{
	"JOB_CONTEXT",
	"JOB_ARGS",
	"JOB_DB_PATH",
	"JOB_ATTACHMENTS",
	"JOB_ATTACHMENTS_JSON",
	"ATTACHMENT_PATH",
	"ATTACHMENTS_JSON",
}

var attachmentContextRefPatterns = []string{
	`["attachments"]`,
	`['attachments']`,
	`.get("attachments"`,
	`.get('attachments'`,
	`roboluke.attachments(`,
}

var storeContextRefPatterns = []string{
	`["stores"]`,
	`['stores']`,
	`.get("stores"`,
	`.get('stores'`,
	`open_store(`,
	`roboluke.stores(`,
}

var (
	callToolLiteralPattern  = regexp.MustCompile(`\bcall_tool\(\s*["']([a-z][a-z0-9_]{0,47})["']`)
	callToolInvokePattern   = regexp.MustCompile(`\bcall_tool\(`)
	emitEventLiteralPattern = regexp.MustCompile(`\bemit_event\(\s*["']([^"'\r\n]+)["']`)
	emitEventInvokePattern  = regexp.MustCompile(`\bemit_event\(`)
)

func scriptUsesRobolukeSDK(script string) bool {
	return strings.Contains(script, "import roboluke") || strings.Contains(script, "from roboluke import")
}

func scriptReadsInput(script string) bool {
	if strings.Contains(script, "stdin") {
		return true
	}
	return scriptUsesRobolukeSDK(script)
}

func scriptChecksDryRun(script string) bool {
	return strings.Contains(script, "dry_run")
}

func scriptReferencesContextAttachments(script string) bool {
	for _, pat := range attachmentContextRefPatterns {
		if strings.Contains(script, pat) {
			return true
		}
	}
	if scriptUsesRobolukeSDK(script) && strings.Contains(script, "attachments(") {
		return true
	}
	return false
}

func scriptReferencesContextStores(script string) bool {
	for _, pat := range storeContextRefPatterns {
		if strings.Contains(script, pat) {
			return true
		}
	}
	if scriptUsesRobolukeSDK(script) && strings.Contains(script, "stores(") {
		return true
	}
	return false
}

func extractCalledToolIDs(script string) (ids []string, hasAnyCall bool) {
	hasAnyCall = callToolInvokePattern.MatchString(script)
	matches := callToolLiteralPattern.FindAllStringSubmatch(script, -1)
	if len(matches) == 0 {
		return nil, hasAnyCall
	}
	seen := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		if _, dup := seen[m[1]]; dup {
			continue
		}
		seen[m[1]] = struct{}{}
		ids = append(ids, m[1])
	}
	sort.Strings(ids)
	return ids, hasAnyCall
}

func extractEmittedBridgeEvents(script string) (names []string, hasAnyCall bool) {
	hasAnyCall = emitEventInvokePattern.MatchString(script)
	matches := emitEventLiteralPattern.FindAllStringSubmatch(script, -1)
	if len(matches) == 0 {
		return nil, hasAnyCall
	}
	seen := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		name := strings.TrimSpace(m[1])
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, hasAnyCall
}

func validateDraftAllowedEventsAvailable(eng *Engine, allowedEvents []string) error {
	if len(allowedEvents) == 0 {
		return nil
	}
	normalized, err := ValidateAllowedEvents(allowedEvents)
	if err != nil {
		return err
	}
	if eng == nil {
		return nil
	}
	for _, ev := range normalized {
		if IsEndpointEvent(ev) && !eng.HasEventEndpoint(ev) {
			return fmt.Errorf("allowed_events references unknown or unregistered signal endpoint %q; check list_event_endpoints", ev)
		}
	}
	return nil
}

func validateScriptEmitEventUsage(allowedEvents []string, script string) error {
	emittedNames, hasAnyEmit := extractEmittedBridgeEvents(script)
	if hasAnyEmit && len(allowedEvents) == 0 {
		return errors.New("script calls emit_event(...), but meta.allowed_events is empty; declare top-level meta.allowed_events: [\"<event_name>\"] so roboluked enables event emission on the bridge")
	}
	if len(emittedNames) > 0 {
		allowSet := make(map[string]struct{}, len(allowedEvents))
		for _, ev := range allowedEvents {
			allowSet[strings.TrimSpace(ev)] = struct{}{}
		}
		var undeclared []string
		for _, ev := range emittedNames {
			if _, ok := allowSet[ev]; !ok {
				undeclared = append(undeclared, ev)
			}
		}
		if len(undeclared) > 0 {
			return fmt.Errorf("script invokes emit_event(%q), which is not declared in meta.allowed_events", strings.Join(undeclared, ", "))
		}
	}
	return nil
}

func validateDraftAllowedToolsAvailable(eng *Engine, allowedTools []string) error {
	if len(allowedTools) == 0 || eng == nil || eng.CustomTools() == nil {
		return nil
	}
	normalized, err := ValidateAllowedTools(allowedTools)
	if err != nil {
		return err
	}
	for _, tid := range normalized {
		tool, err := eng.CustomTools().GetTool(tid)
		if err != nil {
			if errors.Is(err, ErrToolNotFound) || errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("allowed_tools references unknown or unapproved custom tool %q; approve the custom tool first or check list_tools", tid)
			}
			return fmt.Errorf("allowed_tools: load tool %q: %w", tid, err)
		}
		if tool.Status != ToolStatusActive {
			return fmt.Errorf("allowed_tools references custom tool %q which is not active (status=%s)", tid, tool.Status)
		}
	}
	return nil
}

func validateAgentDraftArgs(attachmentIDs []string, args map[string]any) error {
	if len(attachmentIDs) > 0 || len(args) == 0 {
		return nil
	}
	for k, v := range args {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "attachment_id" || lk == "attachment_ids" {
			return fmt.Errorf(
				"meta.args contains %q, but meta.attachment_ids is empty; declare cached attachments at top-level meta.attachment_ids: [\"att_...\"] so roboluked mounts the files into context.attachments",
				k,
			)
		}
		if s, ok := v.(string); ok && strings.HasPrefix(strings.TrimSpace(s), "att_") {
			return fmt.Errorf(
				"meta.args[%q] contains attachment ID %q, but meta.attachment_ids is empty; declare cached attachments at top-level meta.attachment_ids: [%q] so roboluked mounts the file into context.attachments",
				k, strings.TrimSpace(s), strings.TrimSpace(s),
			)
		}
	}
	return nil
}

func validateAgentDraftScript(attachmentIDs []string, stores []StoreAccess, allowedTools []string, allowedEvents []string, script string) error {
	for _, badEnv := range nonexistentJobEnvVars {
		if strings.Contains(script, badEnv) {
			return fmt.Errorf(
				"script references non-existent environment variable %q; use `import roboluke` (roboluke.args(), roboluke.context(), roboluke.open_store(name), roboluke.attachments()) or read sys.stdin JSON",
				badEnv,
			)
		}
	}
	if len(attachmentIDs) == 0 && scriptReferencesContextAttachments(script) {
		return errors.New("script reads attachments, but meta.attachment_ids is empty; declare top-level meta.attachment_ids: [\"att_...\"] so roboluked mounts the cached files during production execution")
	}
	if len(attachmentIDs) > 0 {
		if !scriptReadsInput(script) {
			return errors.New("job declares attachment_ids, but script does not read input; use `import roboluke` (roboluke.attachments()) or `json.load(sys.stdin)`")
		}
		if !scriptChecksDryRun(script) {
			return errors.New("job declares attachment_ids, but script does not check dry_run; during dry_run attachments are not mounted (available=False), so return early with notify=false when `roboluke.is_dry_run()` (or `context.get('dry_run')`) is True")
		}
	}
	if len(stores) == 0 && scriptReferencesContextStores(script) {
		return errors.New("script reads stores, but meta.stores is empty; declare top-level meta.stores: [{\"name\":\"...\",\"mode\":\"ro\"|\"rw\"}] so roboluked mounts the SQLite store")
	}
	if len(stores) > 0 && !scriptReadsInput(script) {
		return errors.New("job declares stores, but script does not read input; use `import roboluke` (roboluke.open_store(name)) or `json.load(sys.stdin)`")
	}
	calledIDs, hasAnyToolCall := extractCalledToolIDs(script)
	if hasAnyToolCall && len(allowedTools) == 0 {
		return errors.New("script calls call_tool(...), but meta.allowed_tools is empty; declare top-level meta.allowed_tools: [\"<tool_id>\"] so roboluked enables the tool bridge")
	}
	if len(calledIDs) > 0 {
		allowSet := make(map[string]struct{}, len(allowedTools))
		for _, id := range allowedTools {
			allowSet[strings.TrimSpace(id)] = struct{}{}
		}
		var undeclared []string
		for _, id := range calledIDs {
			if _, ok := allowSet[id]; !ok {
				undeclared = append(undeclared, id)
			}
		}
		if len(undeclared) > 0 {
			return fmt.Errorf("script invokes call_tool(%q), which is not declared in meta.allowed_tools", strings.Join(undeclared, ", "))
		}
	}
	if err := validateScriptEmitEventUsage(allowedEvents, script); err != nil {
		return err
	}
	return nil
}

func validateSavedDraftBeforeApproval(eng *Engine, jobID string) error {
	dir, err := eng.Jobs().JobDir(jobID)
	if err != nil {
		return err
	}
	var meta JobMeta
	if fileExists(filepath.Join(dir, "meta.draft.json")) {
		if m, err := LoadJobMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			meta = m
		}
	} else if m, err := eng.Jobs().GetJob(jobID); err == nil {
		meta = m
	}
	if err := validateAgentDraftArgs(meta.AttachmentIDs, meta.Args); err != nil {
		return err
	}
	if err := validateDraftAllowedToolsAvailable(eng, meta.AllowedTools); err != nil {
		return err
	}
	if err := validateDraftAllowedEventsAvailable(eng, meta.AllowedEvents); err != nil {
		return err
	}
	if script, ok := readEffectiveJobScript(eng, jobID); ok {
		return validateAgentDraftScript(meta.AttachmentIDs, meta.Stores, meta.AllowedTools, meta.AllowedEvents, script)
	}
	return nil
}

func resolveEffectiveDraftAllowedEvents(eng *Engine, jobID string, metaPatch map[string]any, replaceMeta bool) []string {
	if metaPatch != nil {
		if raw, exists := metaPatch["allowed_events"]; exists {
			if raw == nil {
				return nil
			}
			var names []string
			if err := decodePatchField("allowed_events", raw, &names); err == nil {
				return names
			}
			return nil
		}
		if replaceMeta {
			return nil
		}
	}
	dir, err := eng.Jobs().JobDir(jobID)
	if err != nil {
		return nil
	}
	if fileExists(filepath.Join(dir, "meta.draft.json")) {
		if m, err := LoadJobMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			return m.AllowedEvents
		}
	}
	if m, err := eng.Jobs().GetJob(jobID); err == nil {
		return m.AllowedEvents
	}
	return nil
}

func resolveEffectiveDraftAllowedTools(eng *Engine, jobID string, metaPatch map[string]any, replaceMeta bool) []string {
	if metaPatch != nil {
		if raw, exists := metaPatch["allowed_tools"]; exists {
			if raw == nil {
				return nil
			}
			var ids []string
			if err := decodePatchField("allowed_tools", raw, &ids); err == nil {
				return ids
			}
			return nil
		}
		if replaceMeta {
			return nil
		}
	}
	dir, err := eng.Jobs().JobDir(jobID)
	if err != nil {
		return nil
	}
	if fileExists(filepath.Join(dir, "meta.draft.json")) {
		if m, err := LoadJobMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			return m.AllowedTools
		}
	}
	if m, err := eng.Jobs().GetJob(jobID); err == nil {
		return m.AllowedTools
	}
	return nil
}

func resolveEffectiveDraftStores(eng *Engine, jobID string, metaPatch map[string]any, replaceMeta bool) []StoreAccess {
	if metaPatch != nil {
		if raw, exists := metaPatch["stores"]; exists {
			var parsed []StoreAccess
			if err := decodePatchField("stores", raw, &parsed); err == nil {
				return parsed
			}
			return nil
		}
		if replaceMeta {
			return nil
		}
	}
	dir, err := eng.Jobs().JobDir(jobID)
	if err != nil {
		return nil
	}
	if fileExists(filepath.Join(dir, "meta.draft.json")) {
		if m, err := LoadJobMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			return m.Stores
		}
	}
	if m, err := eng.Jobs().GetJob(jobID); err == nil {
		return m.Stores
	}
	return nil
}

func resolveEffectiveDraftArgs(eng *Engine, jobID string, metaPatch map[string]any, replaceMeta bool) map[string]any {
	if metaPatch != nil {
		if raw, exists := metaPatch["args"]; exists {
			var parsed map[string]any
			if err := decodePatchField("args", raw, &parsed); err == nil {
				return parsed
			}
			return nil
		}
		if replaceMeta {
			return nil
		}
	}
	dir, err := eng.Jobs().JobDir(jobID)
	if err != nil {
		return nil
	}
	if fileExists(filepath.Join(dir, "meta.draft.json")) {
		if m, err := LoadJobMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			return m.Args
		}
	}
	if m, err := eng.Jobs().GetJob(jobID); err == nil {
		return m.Args
	}
	return nil
}

func resolveEffectiveDraftAttachmentIDs(eng *Engine, jobID string, metaPatch map[string]any, replaceMeta bool) []string {
	if metaPatch != nil {
		if raw, exists := metaPatch["attachment_ids"]; exists {
			var ids []string
			if err := decodePatchField("attachment_ids", raw, &ids); err == nil {
				return ids
			}
			return nil
		}
		if replaceMeta {
			return nil
		}
	}
	dir, err := eng.Jobs().JobDir(jobID)
	if err != nil {
		return nil
	}
	if fileExists(filepath.Join(dir, "meta.draft.json")) {
		if m, err := LoadJobMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			return m.AttachmentIDs
		}
	}
	if m, err := eng.Jobs().GetJob(jobID); err == nil {
		return m.AttachmentIDs
	}
	return nil
}

func readEffectiveJobScript(eng *Engine, jobID string) (string, bool) {
	dir, err := eng.Jobs().JobDir(jobID)
	if err != nil {
		return "", false
	}
	for _, name := range []string{"script.draft.py", "script.py"} {
		p := filepath.Join(dir, name)
		if b, err := os.ReadFile(p); err == nil {
			return string(b), true
		}
	}
	return "", false
}
