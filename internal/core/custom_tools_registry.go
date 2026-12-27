package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"roboluked/internal/llm"
)

const maxCustomToolOutputChars = 16000

func registerCustomToolManagementTools(reg *ToolRegistry, eng *Engine) {
	// Dynamic execution & definitions for approved active custom tools (`tool_<id>`).
	reg.dynamicDefs = func() []llm.ToolDef {
		return buildDynamicCustomToolDefs(eng)
	}
	reg.dynamicExec = func(ctx context.Context, name string, args map[string]any) (map[string]any, bool, error) {
		toolID, ok := ParseCustomToolFunctionName(name)
		if !ok {
			return nil, false, nil
		}
		out, err := executeDynamicCustomTool(ctx, eng, toolID, args)
		return out, true, err
	}

	// list_tools
	reg.Register(llm.ToolDef{
		Name:        "list_tools",
		Description: "List all registered custom tools (including disabled and draft-only tools) with their status, parameters schema, and accepts_attachments flag.",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}, func(_ context.Context, _ map[string]any) (map[string]any, error) {
		return toolListCustomTools(eng)
	})

	// read_tool
	reg.Register(llm.ToolDef{
		Name:        "read_tool",
		Description: "Read a custom tool's metadata, draft metadata, production/draft Python scripts, and last_run.log.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tool_id": map[string]any{"type": "string", "description": "Custom tool ID (without 'tool_' prefix)"},
			},
			"required": []string{"tool_id"},
		},
	}, func(_ context.Context, args map[string]any) (map[string]any, error) {
		return toolReadCustomTool(eng, stringArg(args, "tool_id"))
	})

	// save_tool_draft
	reg.Register(llm.ToolDef{
		Name:        "save_tool_draft",
		Description: "Save script.draft.py and/or meta.draft.json for a new or existing reusable custom tool (does not activate until approved). Active approved tools become callable directly as tool_<tool_id>.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tool_id":      map[string]any{"type": "string", "description": "Custom tool ID matching ^[a-z][a-z0-9_]{0,47}$ (without 'tool_' prefix)"},
				"meta":         map[string]any{"type": "object", "description": "Optional meta.draft.json object or partial patch (name, description, status, parameters JSON Schema object, accepts_attachments, stores [{name, mode:'ro'|'rw'}], env_keys, allowed_events, timeout_seconds)"},
				"script":       map[string]any{"type": "string", "description": "Optional PEP 723 Python script for script.draft.py. Use `import roboluke` (standard-library SDK: args(), context(), is_dry_run(), open_store(name), attachments(), emit_event(name, payload), log(...), emit({...})) or sys.stdin/stdout JSON directly — declared meta.env_keys secrets are injected via os.environ — and print a single JSON object to stdout."},
				"replace_meta": map[string]any{"type": "boolean", "description": "If true, replace meta.draft.json instead of merging into existing tool metadata (default false)"},
			},
			"required": []string{"tool_id"},
		},
	}, func(_ context.Context, args map[string]any) (map[string]any, error) {
		return toolSaveCustomToolDraft(eng, args)
	})

	// discard_tool_draft
	reg.Register(llm.ToolDef{
		Name:        "discard_tool_draft",
		Description: "Delete unsaved/unapproved draft files (meta.draft.json and script.draft.py) for a custom tool and mark its pending approvals as revised.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tool_id": map[string]any{"type": "string", "description": "Custom tool ID whose draft files should be discarded"},
			},
			"required": []string{"tool_id"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		toolID := stringArg(args, "tool_id")
		removed, err := eng.DiscardToolDraft(ctx, toolID, "agent:discard_tool_draft")
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"ok":        true,
			"tool_id":   toolID,
			"discarded": removed,
		}, nil
	})

	// dry_run_tool
	reg.Register(llm.ToolDef{
		Name:        "dry_run_tool",
		Description: "Execute a custom tool's draft (or production) script in dry_run mode with whitelisted environment (real attachment files are not mounted during dry_run).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tool_id":        map[string]any{"type": "string", "description": "Custom tool ID"},
				"use_draft":      map[string]any{"type": "boolean", "description": "Whether to run script.draft.py/meta.draft.json (default true if draft exists)"},
				"args":           map[string]any{"type": "object", "description": "Optional arguments passed in stdin.args"},
				"attachment_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional attachment IDs to simulate metadata for (available=false in dry_run)"},
			},
			"required": []string{"tool_id"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		return toolDryRunCustomTool(ctx, eng, args)
	})

	// request_tool_approval
	reg.Register(llm.ToolDef{
		Name:        "request_tool_approval",
		Description: "Create an approval request for a custom tool's saved draft so the user can review and approve it.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tool_id": map[string]any{"type": "string", "description": "Custom tool ID with saved draft files"},
				"summary": map[string]any{"type": "string", "description": "Human-readable summary of what the tool does or what changed"},
			},
			"required": []string{"tool_id", "summary"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		toolID := stringArg(args, "tool_id")
		summary := stringArg(args, "summary")
		if summary == "" {
			return nil, errors.New("summary must not be empty")
		}
		if err := validateSavedToolDraftBeforeApproval(eng, toolID); err != nil {
			return nil, err
		}
		approval, err := eng.RequestToolApproval(ctx, toolID, summary, "{}")
		if err != nil {
			return nil, err
		}
		out := map[string]any{
			"request_id": approval.RequestID,
			"tool_id":    toolID,
			"status":     approval.Status,
		}
		if cs := ExtractDraftChangeSummary(approval.PayloadJSON); cs != nil {
			out["change_summary"] = cs
		}
		return out, nil
	})
}

func buildDynamicCustomToolDefs(eng *Engine) []llm.ToolDef {
	if eng == nil || eng.CustomTools() == nil {
		return nil
	}
	tools, err := eng.CustomTools().ListTools()
	if err != nil || len(tools) == 0 {
		return nil
	}
	defs := make([]llm.ToolDef, 0, len(tools))
	for _, t := range tools {
		if t.Status != ToolStatusActive {
			continue
		}
		params, err := NormalizeToolParameters(t.Parameters)
		if err != nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		if t.AcceptsAttachments {
			props, _ := params["properties"].(map[string]any)
			if props == nil {
				props = map[string]any{}
				params["properties"] = props
			}
			if _, exists := props["attachment_ids"]; !exists {
				props["attachment_ids"] = map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional list of cached attachment IDs (from list_attachments) to mount read-only into context.attachments",
				}
			}
		}
		desc := strings.TrimSpace(t.Description)
		if name := strings.TrimSpace(t.Name); name != "" {
			if desc != "" {
				desc = fmt.Sprintf("[カスタムツール: %s] %s", name, desc)
			} else {
				desc = fmt.Sprintf("[カスタムツール: %s]", name)
			}
		}
		defs = append(defs, llm.ToolDef{
			Name:        CustomToolFunctionName(t.ID),
			Description: desc,
			Parameters:  params,
		})
	}
	return defs
}

func executeDynamicCustomTool(ctx context.Context, eng *Engine, toolID string, rawArgs map[string]any) (map[string]any, error) {
	if eng == nil || eng.CustomTools() == nil {
		return nil, errors.New("custom tool manager is not configured")
	}

	scriptArgs := make(map[string]any, len(rawArgs))
	var attachmentIDs []string
	for k, v := range rawArgs {
		if k == "attachment_ids" {
			ids, err := stringSliceArg(v)
			if err != nil {
				return nil, fmt.Errorf("attachment_ids: %w", err)
			}
			attachmentIDs = ids
			continue
		}
		scriptArgs[k] = v
	}

	res, runErr := eng.ExecuteCustomTool(ctx, toolID, scriptArgs, attachmentIDs)
	if runErr != nil {
		// Propagate pre-execution errors (not found, disabled, invalid attachments) directly.
		if res.Duration == 0 && res.Stdout == "" && res.Stderr == "" && !res.TimedOut && res.ExitCode == 0 {
			return nil, runErr
		}
		return redactToolOutput(eng, map[string]any{
			"ok":          false,
			"tool_id":     toolID,
			"exit_code":   res.ExitCode,
			"timed_out":   res.TimedOut,
			"duration_ms": res.Duration.Milliseconds(),
			"stdout":      truncateRunes(res.Stdout, 4000),
			"stderr":      truncateRunes(res.Stderr, 4000),
			"error":       runErr.Error(),
		}), nil
	}

	return redactToolOutput(eng, map[string]any{
		"ok":          true,
		"tool_id":     toolID,
		"duration_ms": res.Duration.Milliseconds(),
		"output":      truncateTraceValue(res.Output, maxCustomToolOutputChars),
	}), nil
}

func toolListCustomTools(eng *Engine) (map[string]any, error) {
	toolsDir := eng.Config().ToolsDir()
	entries, err := os.ReadDir(toolsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{"tools": []any{}}, nil
		}
		return nil, err
	}

	refsByTool := eng.CollectToolJobReferences()
	items := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(toolsDir, e.Name())
		hasProd := fileExists(filepath.Join(dir, "meta.json"))
		hasDraft := fileExists(filepath.Join(dir, "meta.draft.json")) || fileExists(filepath.Join(dir, "script.draft.py"))
		if !hasProd && !hasDraft {
			continue
		}
		var meta ToolMeta
		if hasProd {
			if m, err := LoadToolMeta(filepath.Join(dir, "meta.json")); err == nil {
				meta = m
			}
		} else if fileExists(filepath.Join(dir, "meta.draft.json")) {
			if m, err := LoadToolMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
				meta = m
				meta.Status = ToolStatusDraft
			}
		} else {
			meta = ToolMeta{ID: e.Name(), Status: ToolStatusDraft}
		}
		item := map[string]any{
			"id":                  meta.ID,
			"function_name":       CustomToolFunctionName(meta.ID),
			"name":                meta.Name,
			"description":         meta.Description,
			"status":              meta.Status,
			"parameters":          meta.Parameters,
			"accepts_attachments": meta.AcceptsAttachments,
			"stores":              meta.Stores,
			"env_keys":            meta.EnvKeys,
			"allowed_events":      meta.AllowedEvents,
			"timeout_seconds":     meta.TimeoutSeconds,
			"has_draft":           hasDraft,
		}
		if refs := refsByTool[meta.ID]; len(refs) > 0 {
			item["referenced_by_jobs"] = refs
		}
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool {
		return fmt.Sprint(items[i]["id"]) < fmt.Sprint(items[j]["id"])
	})
	return map[string]any{"tools": items}, nil
}

func toolReadCustomTool(eng *Engine, toolID string) (map[string]any, error) {
	dir, err := eng.CustomTools().ToolDir(toolID)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrToolNotFound, toolID)
	}

	out := map[string]any{
		"tool_id":       toolID,
		"function_name": CustomToolFunctionName(toolID),
	}
	if m, err := LoadToolMeta(filepath.Join(dir, "meta.json")); err == nil {
		out["meta"] = m
	}
	if m, err := LoadToolMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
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
	if refs := eng.ToolJobReferences(toolID); len(refs) > 0 {
		out["referenced_by_jobs"] = refs
	}
	return redactToolOutput(eng, out), nil
}

func toolSaveCustomToolDraft(eng *Engine, args map[string]any) (map[string]any, error) {
	toolID := stringArg(args, "tool_id")
	if err := ValidateToolID(toolID); err != nil {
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

	effectiveAcceptsAtt := resolveEffectiveToolAcceptsAttachments(eng, toolID, metaPatch, replaceMeta)
	effectiveStores := resolveEffectiveToolStores(eng, toolID, metaPatch, replaceMeta)
	effectiveAllowedEvents := resolveEffectiveToolAllowedEvents(eng, toolID, metaPatch, replaceMeta)
	if err := validateDraftAllowedEventsAvailable(eng, effectiveAllowedEvents); err != nil {
		return nil, err
	}
	if scriptPtr != nil {
		if err := validateCustomToolScript(effectiveAcceptsAtt, effectiveStores, effectiveAllowedEvents, *scriptPtr); err != nil {
			return nil, err
		}
	}

	savedMeta, changedFields, err := eng.CustomTools().SaveDraftPatch(toolID, metaPatch, scriptPtr, replaceMeta)
	if err != nil {
		return nil, err
	}

	resp := map[string]any{
		"ok":             true,
		"tool_id":        toolID,
		"function_name":  CustomToolFunctionName(toolID),
		"changed_fields": changedFields,
		"meta":           savedMeta,
	}
	if scriptPtr == nil {
		if existingScript, ok := readEffectiveCustomToolScript(eng, toolID); ok {
			if err := validateCustomToolScript(savedMeta.AcceptsAttachments, savedMeta.Stores, savedMeta.AllowedEvents, existingScript); err != nil {
				resp["warnings"] = []string{err.Error()}
			}
		}
	}
	return redactToolOutput(eng, resp), nil
}

func toolDryRunCustomTool(ctx context.Context, eng *Engine, args map[string]any) (map[string]any, error) {
	toolID := stringArg(args, "tool_id")
	dir, err := eng.CustomTools().ToolDir(toolID)
	if err != nil {
		return nil, err
	}

	useDraft := fileExists(filepath.Join(dir, "script.draft.py")) || fileExists(filepath.Join(dir, "meta.draft.json"))
	if rawUseDraft, ok := args["use_draft"]; ok {
		if b, ok := rawUseDraft.(bool); ok {
			useDraft = b
		}
	}

	var scriptArgs map[string]any
	if rawArgs, ok := args["args"]; ok && rawArgs != nil {
		if m, ok := rawArgs.(map[string]any); ok {
			scriptArgs = m
		}
	}
	if scriptArgs == nil {
		scriptArgs = map[string]any{}
	}

	var attachmentIDs []string
	if rawAtts, ok := args["attachment_ids"]; ok && rawAtts != nil {
		ids, err := stringSliceArg(rawAtts)
		if err != nil {
			return nil, fmt.Errorf("attachment_ids: %w", err)
		}
		attachmentIDs = ids
	}

	res, runErr := eng.DryRunCustomTool(ctx, toolID, RunToolInput{
		Args:     scriptArgs,
		DryRun:   true,
		UseDraft: useDraft,
	}, attachmentIDs)

	var dryAtts []ScriptAttachment
	if len(attachmentIDs) > 0 {
		if resolved, err := eng.resolveJobAttachments(ctx, attachmentIDs, false); err == nil {
			dryAtts = resolved
		}
	}

	var effectiveAllowedEvents []string
	if useDraft && fileExists(filepath.Join(dir, "meta.draft.json")) {
		if m, err := LoadToolMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			effectiveAllowedEvents = m.AllowedEvents
		}
	} else if m, err := eng.CustomTools().GetTool(toolID); err == nil {
		effectiveAllowedEvents = m.AllowedEvents
	}

	out := map[string]any{
		"exit_code":   res.ExitCode,
		"timed_out":   res.TimedOut,
		"duration_ms": res.Duration.Milliseconds(),
		"stdout":      truncateRunes(res.Stdout, 4000),
		"stderr":      truncateRunes(res.Stderr, 4000),
		"output":      res.Output,
		"stdin_input": ToolScriptInput{
			Args: scriptArgs,
			Context: ToolScriptContext{
				DryRun:        true,
				Attachments:   dryAtts,
				AllowedEvents: effectiveAllowedEvents,
			},
		},
	}
	if len(res.EmittedEvents) > 0 {
		out["emitted_events"] = res.EmittedEvents
	}
	if runErr != nil {
		out["error"] = runErr.Error()
	}
	return redactToolOutput(eng, out), nil
}

func validateCustomToolScript(acceptsAttachments bool, stores []StoreAccess, allowedEvents []string, script string) error {
	for _, badEnv := range nonexistentJobEnvVars {
		if strings.Contains(script, badEnv) {
			return fmt.Errorf(
				"script references non-existent environment variable %q; use `import roboluke` (roboluke.args(), roboluke.context(), roboluke.open_store(name), roboluke.attachments()) or read sys.stdin JSON",
				badEnv,
			)
		}
	}
	if _, hasToolCall := extractCalledToolIDs(script); hasToolCall {
		return errors.New("custom tools cannot invoke roboluke.call_tool(...); only jobs with meta.allowed_tools may call custom tools")
	}
	if !acceptsAttachments && scriptReferencesContextAttachments(script) {
		return errors.New("script reads attachments, but meta.accepts_attachments is false; set meta.accepts_attachments: true if this tool should receive cached attachments")
	}
	if acceptsAttachments {
		if !scriptReadsInput(script) {
			return errors.New("tool sets accepts_attachments=true, but script does not read input; use `import roboluke` (roboluke.attachments()) or `json.load(sys.stdin)`")
		}
		if !scriptChecksDryRun(script) {
			return errors.New("tool sets accepts_attachments=true, but script does not check dry_run; during dry_run attachments are not mounted (available=False), so handle `roboluke.is_dry_run()` (or `context.get('dry_run')`) cleanly")
		}
	}
	if len(stores) == 0 && scriptReferencesContextStores(script) {
		return errors.New("script reads stores, but meta.stores is empty; declare top-level meta.stores: [{\"name\":\"...\",\"mode\":\"ro\"|\"rw\"}] so roboluked mounts the SQLite store")
	}
	if len(stores) > 0 && !scriptReadsInput(script) {
		return errors.New("tool declares stores, but script does not read input; use `import roboluke` (roboluke.open_store(name)) or `json.load(sys.stdin)`")
	}
	if err := validateScriptEmitEventUsage(allowedEvents, script); err != nil {
		return err
	}
	return nil
}

func validateSavedToolDraftBeforeApproval(eng *Engine, toolID string) error {
	dir, err := eng.CustomTools().ToolDir(toolID)
	if err != nil {
		return err
	}
	var meta ToolMeta
	if fileExists(filepath.Join(dir, "meta.draft.json")) {
		if m, err := LoadToolMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			meta = m
		}
	} else if m, err := eng.CustomTools().GetTool(toolID); err == nil {
		meta = m
	}
	if err := validateDraftAllowedEventsAvailable(eng, meta.AllowedEvents); err != nil {
		return err
	}
	if script, ok := readEffectiveCustomToolScript(eng, toolID); ok {
		return validateCustomToolScript(meta.AcceptsAttachments, meta.Stores, meta.AllowedEvents, script)
	}
	return nil
}

func resolveEffectiveToolAllowedEvents(eng *Engine, toolID string, metaPatch map[string]any, replaceMeta bool) []string {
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
	dir, err := eng.CustomTools().ToolDir(toolID)
	if err != nil {
		return nil
	}
	if fileExists(filepath.Join(dir, "meta.draft.json")) {
		if m, err := LoadToolMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			return m.AllowedEvents
		}
	}
	if m, err := eng.CustomTools().GetTool(toolID); err == nil {
		return m.AllowedEvents
	}
	return nil
}

func resolveEffectiveToolStores(eng *Engine, toolID string, metaPatch map[string]any, replaceMeta bool) []StoreAccess {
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
	dir, err := eng.CustomTools().ToolDir(toolID)
	if err != nil {
		return nil
	}
	if fileExists(filepath.Join(dir, "meta.draft.json")) {
		if m, err := LoadToolMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			return m.Stores
		}
	}
	if m, err := eng.CustomTools().GetTool(toolID); err == nil {
		return m.Stores
	}
	return nil
}

func resolveEffectiveToolAcceptsAttachments(eng *Engine, toolID string, metaPatch map[string]any, replaceMeta bool) bool {
	if metaPatch != nil {
		if raw, exists := metaPatch["accepts_attachments"]; exists {
			if b, ok := raw.(bool); ok {
				return b
			}
			return false
		}
		if replaceMeta {
			return false
		}
	}
	dir, err := eng.CustomTools().ToolDir(toolID)
	if err != nil {
		return false
	}
	if fileExists(filepath.Join(dir, "meta.draft.json")) {
		if m, err := LoadToolMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			return m.AcceptsAttachments
		}
	}
	if m, err := eng.CustomTools().GetTool(toolID); err == nil {
		return m.AcceptsAttachments
	}
	return false
}

func readEffectiveCustomToolScript(eng *Engine, toolID string) (string, bool) {
	dir, err := eng.CustomTools().ToolDir(toolID)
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

func stringSliceArg(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	switch v := raw.(type) {
	case []string:
		return append([]string(nil), v...), nil
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("expected string element, got %T", item)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected array of strings, got %T", raw)
	}
}
