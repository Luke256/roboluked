package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"roboluked/internal/config"
	"roboluked/internal/db"
	"roboluked/internal/llm"
)

// ToolHandler executes a single tool invocation and returns a JSON-serializable map.
type ToolHandler func(ctx context.Context, args map[string]any) (map[string]any, error)

type registeredTool struct {
	def     llm.ToolDef
	handler ToolHandler
}

// ToolRegistry manages tools exposed to the unified Agent.
type ToolRegistry struct {
	order       []string
	tools       map[string]registeredTool
	dynamicDefs func() []llm.ToolDef
	dynamicExec func(ctx context.Context, name string, args map[string]any) (map[string]any, bool, error)
}

// NewToolRegistry creates an empty ToolRegistry.
func NewToolRegistry() *ToolRegistry {
	return &ToolRegistry{
		tools: make(map[string]registeredTool),
	}
}

// Register adds or replaces a tool definition and handler.
func (r *ToolRegistry) Register(def llm.ToolDef, handler ToolHandler) {
	if _, exists := r.tools[def.Name]; !exists {
		r.order = append(r.order, def.Name)
	}
	r.tools[def.Name] = registeredTool{def: def, handler: handler}
}

// Definitions returns all registered tool schemas in registration order,
// followed by any active dynamic custom tools.
func (r *ToolRegistry) Definitions() []llm.ToolDef {
	defs := make([]llm.ToolDef, 0, len(r.order))
	for _, name := range r.order {
		defs = append(defs, r.tools[name].def)
	}
	if r.dynamicDefs != nil {
		defs = append(defs, r.dynamicDefs()...)
	}
	return defs
}

// Execute invokes the named tool. Errors are returned both via map or error for caller formatting.
func (r *ToolRegistry) Execute(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	if args == nil {
		args = map[string]any{}
	}
	if t, ok := r.tools[name]; ok {
		return t.handler(ctx, args)
	}
	if r.dynamicExec != nil {
		if out, handled, err := r.dynamicExec(ctx, name, args); handled {
			return out, err
		}
	}
	return nil, fmt.Errorf("unknown tool %q", name)
}

// NewStandardToolRegistry builds the standard built-in tools exposed to the unified Agent.
func NewStandardToolRegistry(eng *Engine, httpClient *http.Client, fetchMaxChars int) *ToolRegistry {
	reg := NewToolRegistry()
	if fetchMaxChars <= 0 {
		fetchMaxChars = DefaultFetchMaxChars
	}

	// 1. list_jobs
	reg.Register(llm.ToolDef{
		Name:        "list_jobs",
		Description: "List all registered jobs (including draft-only jobs) with their status, triggers, and state.",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}, func(_ context.Context, _ map[string]any) (map[string]any, error) {
		return toolListJobs(eng)
	})

	// 2. read_job
	reg.Register(llm.ToolDef{
		Name:        "read_job",
		Description: "Read a job's metadata, draft metadata, production/draft Python scripts, last_run.log, and recent run history.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"job_id": map[string]any{"type": "string", "description": "Job ID"},
			},
			"required": []string{"job_id"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		jobID := stringArg(args, "job_id")
		return toolReadJob(ctx, eng, jobID)
	})

	// 3. list_available_secrets (KEY NAMES ONLY; values are NEVER returned)
	reg.Register(llm.ToolDef{
		Name:        "list_available_secrets",
		Description: "List available secret key names in job_secrets.env that can be referenced in job or custom tool meta.json env_keys (injected via os.environ at runtime). Secret values are never exposed.",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}, func(_ context.Context, _ map[string]any) (map[string]any, error) {
		keys, err := config.ListJobSecretKeys(eng.Config().Paths.JobSecretsFile)
		if err != nil {
			return nil, err
		}
		return map[string]any{"keys": keys}, nil
	})

	// 4. save_draft
	reg.Register(llm.ToolDef{
		Name:        "save_draft",
		Description: "Save script.draft.py and/or meta.draft.json for a new or existing job (does not activate until approved). For existing jobs, fields in meta are safely merged onto the current draft or production meta unless replace_meta=true.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"job_id":       map[string]any{"type": "string", "description": "Job ID (safe directory name)"},
				"meta":         map[string]any{"type": "object", "description": "Optional meta.draft.json object or partial patch (name, description, status, triggers [{type:'once'|'schedule'|'event', after, at, on_approve, expr, name}], args, stores [{name, mode:'ro'|'rw'}], env_keys, attachment_ids, allowed_channels, allowed_tools, allowed_events, model_profile, timeout_seconds, max_consecutive_failures)"},
				"script":       map[string]any{"type": "string", "description": "Optional PEP 723 Python script for script.draft.py. Use `import roboluke` (standard-library SDK: args(), context(), is_dry_run(), open_store(name), attachments(), call_tool(tool_id, args), emit_event(name, payload), log(...), emit({...})) or sys.stdin/stdout JSON directly. Only declared meta.env_keys secrets are injected via os.environ; stdout must print a single JSON object (include notify:true to send notifications)."},
				"replace_meta": map[string]any{"type": "boolean", "description": "If true, replace meta.draft.json instead of merging into existing job metadata (default false)"},
			},
			"required": []string{"job_id"},
		},
	}, func(_ context.Context, args map[string]any) (map[string]any, error) {
		return toolSaveDraft(eng, args)
	})

	// 4b. discard_draft
	reg.Register(llm.ToolDef{
		Name:        "discard_draft",
		Description: "Delete unsaved/unapproved draft files (meta.draft.json and script.draft.py) for a job and mark its pending approvals as revised.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"job_id": map[string]any{"type": "string", "description": "Job ID whose draft files should be discarded"},
			},
			"required": []string{"job_id"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		jobID := stringArg(args, "job_id")
		removed, err := eng.DiscardDraft(ctx, jobID, "agent:discard_draft")
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"ok":        true,
			"job_id":    jobID,
			"discarded": removed,
		}, nil
	})

	// 5. dry_run
	reg.Register(llm.ToolDef{
		Name:        "dry_run",
		Description: "Execute a job's draft (or production) script in dry_run mode with isolated DB copy and whitelisted environment.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"job_id":        map[string]any{"type": "string", "description": "Job ID"},
				"use_draft":     map[string]any{"type": "boolean", "description": "Whether to run script.draft.py/meta.draft.json (default true if draft exists)"},
				"args":          map[string]any{"type": "object", "description": "Optional args override"},
				"event_name":    map[string]any{"type": "string", "description": "Optional simulated event name"},
				"event_payload": map[string]any{"type": "object", "description": "Optional simulated event payload"},
			},
			"required": []string{"job_id"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		return toolDryRun(ctx, eng, args)
	})

	// 6. request_approval
	reg.Register(llm.ToolDef{
		Name:        "request_approval",
		Description: "Create an approval request for a job's saved draft so the user can review and approve it.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"job_id":  map[string]any{"type": "string", "description": "Job ID with saved draft files"},
				"summary": map[string]any{"type": "string", "description": "Human-readable summary of what will be created or changed"},
			},
			"required": []string{"job_id", "summary"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		jobID := stringArg(args, "job_id")
		summary := stringArg(args, "summary")
		if summary == "" {
			return nil, errors.New("summary must not be empty")
		}
		if err := validateSavedDraftBeforeApproval(eng, jobID); err != nil {
			return nil, err
		}
		approval, err := eng.RequestApproval(ctx, jobID, summary, "{}")
		if err != nil {
			return nil, err
		}
		out := map[string]any{
			"request_id": approval.RequestID,
			"job_id":     approval.JobID,
			"status":     approval.Status,
		}
		if cs := ExtractDraftChangeSummary(approval.PayloadJSON); cs != nil {
			out["change_summary"] = cs
		}
		return out, nil
	})

	// 7. save_memory
	reg.Register(llm.ToolDef{
		Name:        "save_memory",
		Description: "Save a long-term memory (preference or fact) to core.db.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"category":  map[string]any{"type": "string", "description": "'preference' or 'fact'"},
				"content":   map[string]any{"type": "string", "description": "Memory content"},
				"ttl_hours": map[string]any{"type": "integer", "description": "Optional expiration in hours (0 or omitted = permanent)"},
			},
			"required": []string{"content"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		if eng.DB() == nil {
			return nil, errors.New("core db is not configured")
		}
		category := strings.TrimSpace(stringArg(args, "category"))
		if category == "" {
			category = "fact"
		}
		if category != "preference" && category != "fact" && category != "job_note" {
			return nil, fmt.Errorf("invalid memory category %q (must be preference or fact)", category)
		}
		content := strings.TrimSpace(stringArg(args, "content"))
		if content == "" {
			return nil, errors.New("content must not be empty")
		}
		var expiresAt *time.Time
		if ttl := intArg(args, "ttl_hours"); ttl > 0 {
			exp := eng.now().UTC().Add(time.Duration(ttl) * time.Hour)
			expiresAt = &exp
		}
		id, err := eng.DB().InsertMemory(ctx, db.Memory{
			Category:  category,
			Content:   content,
			ExpiresAt: expiresAt,
			CreatedAt: eng.now().UTC(),
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"id":       id,
			"category": category,
			"content":  content,
		}, nil
	})

	// 8. delete_memory
	reg.Register(llm.ToolDef{
		Name:        "delete_memory",
		Description: "Delete an existing memory entry by its numeric ID.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": map[string]any{"type": "integer", "description": "Memory ID to delete"},
			},
			"required": []string{"id"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		if eng.DB() == nil {
			return nil, errors.New("core db is not configured")
		}
		id := int64(intArg(args, "id"))
		if id <= 0 {
			return nil, errors.New("id must be a positive integer")
		}
		if err := eng.DB().DeleteMemory(ctx, id); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": true, "id": id}, nil
	})

	// 9. fetch_url
	reg.Register(llm.ToolDef{
		Name:        "fetch_url",
		Description: "Fetch a web page (read-only HTTP GET), strip HTML tags to plain text, and return truncated text for reading/research.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url": map[string]any{"type": "string", "description": "HTTP or HTTPS URL to fetch"},
			},
			"required": []string{"url"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		rawURL := stringArg(args, "url")
		res, err := FetchURL(ctx, httpClient, rawURL, fetchMaxChars)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"url":         res.URL,
			"status_code": res.StatusCode,
			"content":     res.Content,
			"truncated":   res.Truncated,
		}, nil
	})

	// 9b. web_search (standalone Google Search grounded sub-call)
	bindWebSearchTool(reg, eng, nil)

	// 10. list_attachments
	reg.Register(llm.ToolDef{
		Name:        "list_attachments",
		Description: "List currently cached non-expired uploaded file attachments (metadata only, newest first).",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}, func(ctx context.Context, _ map[string]any) (map[string]any, error) {
		if eng.Attachments() == nil {
			return map[string]any{"attachments": []any{}}, nil
		}
		items, err := eng.Attachments().ListActive(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(items))
		for _, a := range items {
			out = append(out, map[string]any{
				"id":           a.ID,
				"filename":     a.Filename,
				"content_type": a.ContentType,
				"size_bytes":   a.SizeBytes,
				"created_at":   a.CreatedAt.In(eng.loc).Format(time.RFC3339),
				"expires_at":   a.ExpiresAt.In(eng.loc).Format(time.RFC3339),
			})
		}
		return map[string]any{"attachments": out}, nil
	})

	// 11. read_attachment
	reg.Register(llm.ToolDef{
		Name:        "read_attachment",
		Description: "Read a bounded UTF-8 text slice from a cached attachment (read-only). Automatically rejects binary/special formats (e.g. SQLite, PDF, Excel) with is_binary=true.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"attachment_id": map[string]any{"type": "string", "description": "Attachment ID (e.g. att_...)"},
				"offset":        map[string]any{"type": "integer", "description": "Optional starting character offset (default 0)"},
				"max_chars":     map[string]any{"type": "integer", "description": "Optional max characters to read (default 4000, capped by config attachments.read_max_chars)"},
			},
			"required": []string{"attachment_id"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		if eng.Attachments() == nil {
			return nil, errors.New("attachment manager is not configured")
		}
		attID := stringArg(args, "attachment_id")
		offset := intArg(args, "offset")
		maxChars := intArg(args, "max_chars")
		res, err := eng.Attachments().ReadText(ctx, attID, offset, maxChars)
		if err != nil {
			return nil, err
		}
		out := map[string]any{
			"id":           res.ID,
			"filename":     res.Filename,
			"content_type": res.ContentType,
			"size_bytes":   res.SizeBytes,
			"is_binary":    res.IsBinary,
			"offset":       res.Offset,
			"chars_read":   res.CharsRead,
			"truncated":    res.Truncated,
		}
		if res.IsBinary {
			out["hint"] = res.Hint
		} else {
			out["content"] = res.Content
			if res.Truncated {
				out["next_offset"] = res.NextOffset
			}
		}
		return redactToolOutput(eng, out), nil
	})

	// 12. Code-free one-shot reminders (no approval required)
	reg.Register(llm.ToolDef{
		Name:        "create_reminder",
		Description: "Schedule a code-free one-shot notification reminder at a specific time or after a relative duration (no approval required). Use this instead of creating a Python job whenever you just need to notify the user at a future time.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message":  map[string]any{"type": "string", "description": "Notification message text to deliver at remind_at"},
				"at":       map[string]any{"type": "string", "description": "Absolute timestamp in RFC3339 (e.g. 2026-12-05T17:00:00+09:00) or local YYYY-MM-DD HH:MM"},
				"after":    map[string]any{"type": "string", "description": "Relative Go duration from now (e.g. 30m, 2h, 1h30m); mutually exclusive with 'at'"},
				"priority": map[string]any{"type": "string", "description": "Optional 'urgent' (default, bypasses quiet hours) or 'casual'"},
				"channel":  map[string]any{"type": "string", "description": "Optional logical notification channel name (defaults to the current conversation's logical channel, or dispatcher default_channel)"},
			},
			"required": []string{"message"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		remindAt, err := ParseReminderTime(stringArg(args, "at"), stringArg(args, "after"), eng.now(), eng.loc)
		if err != nil {
			return nil, err
		}
		ch := strings.TrimSpace(stringArg(args, "channel"))
		if ch == "" {
			if origin := TurnOriginFromContext(ctx); origin.Channel != "" {
				ch = origin.Channel
			} else {
				ch = eng.Config().DefaultNotificationChannel()
			}
		} else if eng.Config().HasConfiguredChannels() {
			if _, ok := eng.Config().AllLogicalChannels()[ch]; !ok {
				return nil, fmt.Errorf("unknown logical channel %q", ch)
			}
		}
		rem, err := eng.CreateReminder(ctx, stringArg(args, "message"), remindAt, stringArg(args, "priority"), ch)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"id":        rem.ID,
			"message":   rem.Message,
			"priority":  rem.Priority,
			"channel":   rem.Channel,
			"remind_at": rem.RemindAt.In(eng.loc).Format(time.RFC3339),
			"status":    rem.Status,
		}, nil
	})

	reg.Register(llm.ToolDef{
		Name:        "list_reminders",
		Description: "List all pending code-free one-shot reminders ordered by scheduled time.",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}, func(ctx context.Context, _ map[string]any) (map[string]any, error) {
		items, err := eng.ListPendingReminders(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(items))
		for _, r := range items {
			out = append(out, map[string]any{
				"id":        r.ID,
				"message":   r.Message,
				"priority":  r.Priority,
				"channel":   r.Channel,
				"remind_at": r.RemindAt.In(eng.loc).Format(time.RFC3339),
				"status":    r.Status,
			})
		}
		return map[string]any{"reminders": out}, nil
	})

	reg.Register(llm.ToolDef{
		Name:        "cancel_reminder",
		Description: "Cancel a pending one-shot reminder by its numeric ID.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": map[string]any{"type": "integer", "description": "Reminder ID to cancel"},
			},
			"required": []string{"id"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		id := int64(intArg(args, "id"))
		if err := eng.CancelReminder(ctx, id); err != nil {
			return nil, err
		}
		return map[string]any{"cancelled": true, "id": id}, nil
	})

	// 12b. Historical message search & browsing (read-only over core.db messages)
	reg.Register(llm.ToolDef{
		Name:        "search_messages",
		Description: "Search or browse persisted conversation and notification history in core.db beyond the recent prompt timeline. Omit 'query' to browse messages by time range, source, channel, or role (e.g. reviewing older user messages in discord_listen or traq). Use 'around_id' to read surrounding context for a specific message ID.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":     map[string]any{"type": "string", "description": "Optional space-separated AND substring keywords (omit to list messages without keyword filtering)"},
				"source":    map[string]any{"type": "string", "description": "Optional source filter: 'discord', 'traq', 'web', 'job', or 'reminder'"},
				"channel":   map[string]any{"type": "string", "description": "Optional logical channel name (e.g. 'discord_main', 'discord_listen', 'traq_playground')"},
				"role":      map[string]any{"type": "string", "description": "Optional role filter: 'user', 'assistant', or 'job_notification'"},
				"since":     map[string]any{"type": "string", "description": "Optional lower time bound: RFC3339, local 'YYYY-MM-DD HH:MM', 'YYYY-MM-DD', or relative duration like '6h', '24h', '7d', '2w'"},
				"until":     map[string]any{"type": "string", "description": "Optional upper time bound in the same formats as 'since'"},
				"before_id": map[string]any{"type": "integer", "description": "Optional pagination cursor: return messages older than this message ID"},
				"after_id":  map[string]any{"type": "integer", "description": "Optional pagination cursor: return messages newer than this message ID (scans forward)"},
				"around_id": map[string]any{"type": "integer", "description": "Optional message ID to retrieve surrounding messages before and after it (cannot be combined with query/since/until/role/before_id/after_id)"},
				"limit":     map[string]any{"type": "integer", "description": "Max messages to return (default 30, or 11 with around_id; max 100)"},
			},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		return toolSearchMessages(ctx, eng, args)
	})

	// 12c. Self-diagnostics & operational history (read-only over core.db agent_traces and job_runs)
	registerDiagnosticsTools(reg, eng)

	// 12d. Named SQLite data stores (read-only inspection & querying)
	registerStoreTools(reg, eng)

	// 12e. Signal / Event emission and endpoint discovery
	reg.Register(llm.ToolDef{
		Name:        "list_event_endpoints",
		Description: "List registered Core and adapter signal endpoints (core.*, adapter.*) that can be invoked via emit_event or declared in job/tool meta.allowed_events, including their payload schemas.",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}, func(_ context.Context, _ map[string]any) (map[string]any, error) {
		eps := eng.EventEndpoints()
		return map[string]any{
			"endpoints": eps,
			"count":     len(eps),
		}, nil
	})

	reg.Register(llm.ToolDef{
		Name:        "emit_event",
		Description: "Emit a signal/event asynchronously to trigger subscribed event-driven jobs or invoke a registered Core/adapter signal endpoint (e.g. core.send_message). Reserved system.* events cannot be emitted.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":    map[string]any{"type": "string", "description": "Event or signal endpoint name (e.g. 'core.send_message', an adapter.* endpoint, or a custom event name)"},
				"payload": map[string]any{"type": "object", "description": "Optional JSON object payload passed to the signal endpoint or subscribed jobs"},
			},
			"required": []string{"name"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		name := strings.TrimSpace(stringArg(args, "name"))
		if name == "" {
			return nil, errors.New("name must not be empty")
		}
		var payload any
		if raw, ok := args["payload"]; ok && raw != nil {
			payload = raw
		}
		res, err := eng.EmitAgentEvent(ctx, name, payload)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"ok":                  true,
			"event":               res.Event,
			"triggered_endpoints": res.TriggeredEndpoints,
			"triggered_jobs":      res.TriggeredJobs,
		}, nil
	})

	// 13. Custom tool management + dynamic tool_<id> execution
	registerCustomToolManagementTools(reg, eng)

	return reg
}

func stringArg(args map[string]any, key string) string {
	if v, ok := args[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func intArg(args map[string]any, key string) int {
	v, ok := args[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	default:
		return 0
	}
}

func truncateRunes(s string, maxChars int) string {
	r := []rune(s)
	if len(r) <= maxChars {
		return s
	}
	return string(r[:maxChars]) + "...(truncated)"
}
