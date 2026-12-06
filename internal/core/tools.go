package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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

// NewStandardToolRegistry builds the 9 standard tools specified in SPEC.md Section 8.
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
		Description: "List available secret key names in job_secrets.env that can be referenced in meta.json env_keys. Secret values are never exposed.",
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
				"meta":         map[string]any{"type": "object", "description": "Optional meta.draft.json object or partial patch (name, description, status, triggers [{type:'once'|'schedule'|'event', after, at, on_approve, expr, name}], args, use_db, env_keys, attachment_ids, allowed_channels, model_profile, timeout_seconds, max_consecutive_failures)"},
				"script":       map[string]any{"type": "string", "description": "Optional PEP 723 Python script for script.draft.py. Reads JSON input from sys.stdin ({args, context:{trigger, dry_run, attachments}}) — NOT env vars; stdout must print a single JSON object (include notify:true to send notifications)."},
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
		Description: "Create an approval request for a job's saved draft and send Approve/Reject buttons to the user.",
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

	// 13. Custom tool management + dynamic tool_<id> execution
	registerCustomToolManagementTools(reg, eng)

	return reg
}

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
			"id":             meta.ID,
			"name":           meta.Name,
			"description":    meta.Description,
			"status":         meta.Status,
			"triggers":       meta.Triggers,
			"args":           meta.Args,
			"use_db":         meta.UseDB,
			"env_keys":         meta.EnvKeys,
			"attachment_ids":   meta.AttachmentIDs,
			"allowed_channels": meta.AllowedChannels,
			"model_profile":    meta.ModelProfile,
			"state":            meta.State,
			"has_draft":      hasDraft,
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
	if err := validateAgentDraftArgs(effectiveAttIDs, effectiveArgs); err != nil {
		return nil, err
	}
	if scriptPtr != nil {
		if err := validateAgentDraftScript(effectiveAttIDs, *scriptPtr); err != nil {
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
			if err := validateAgentDraftScript(savedMeta.AttachmentIDs, existingScript); err != nil {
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

	res, runErr := eng.DryRunJob(ctx, jobID, RunScriptInput{
		Trigger:      "manual",
		EventName:    stringArg(args, "event_name"),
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
				Trigger:      "manual",
				EventName:    stringArg(args, "event_name"),
				EventPayload: args["event_payload"],
				DryRun:       true,
				Attachments:  dryAtts,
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
}

func scriptReferencesContextAttachments(script string) bool {
	for _, pat := range attachmentContextRefPatterns {
		if strings.Contains(script, pat) {
			return true
		}
	}
	return false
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

func validateAgentDraftScript(attachmentIDs []string, script string) error {
	for _, badEnv := range nonexistentJobEnvVars {
		if strings.Contains(script, badEnv) {
			return fmt.Errorf(
				"script references non-existent environment variable %q; roboluked passes args, context, and attachments via sys.stdin JSON: payload = json.load(sys.stdin); ctx = payload.get('context', {}); atts = ctx.get('attachments', [])",
				badEnv,
			)
		}
	}
	if len(attachmentIDs) == 0 && scriptReferencesContextAttachments(script) {
		return errors.New("script reads context['attachments'], but meta.attachment_ids is empty; declare top-level meta.attachment_ids: [\"att_...\"] so roboluked mounts the cached files during production execution")
	}
	if len(attachmentIDs) > 0 {
		if !strings.Contains(script, "stdin") {
			return errors.New("job declares attachment_ids, but script does not read sys.stdin; read input via `payload = json.load(sys.stdin)` and use `payload['context']['attachments']` (each item has id, filename, path, available)")
		}
		if !strings.Contains(script, "dry_run") {
			return errors.New("job declares attachment_ids, but script does not check context['dry_run']; during dry_run attachments are not mounted (available=False), so return early with notify=false when `payload['context'].get('dry_run')` is True")
		}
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
	if script, ok := readEffectiveJobScript(eng, jobID); ok {
		return validateAgentDraftScript(meta.AttachmentIDs, script)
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

const redactedPlaceholder = "[REDACTED]"

// redactToolOutput replaces any secret values from job_secrets.env found anywhere
// in a tool output map (including nested structs such as ScriptOutput or JobRun)
// with "[REDACTED]" before returning data to the LLM.
func redactToolOutput(eng *Engine, out map[string]any) map[string]any {
	if eng == nil || out == nil {
		return out
	}
	secretVals := loadSecretValuesForRedaction(eng.Config().Paths.JobSecretsFile)
	if len(secretVals) == 0 {
		return out
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return out
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return out
	}
	redacted, ok := redactValue(generic, secretVals).(map[string]any)
	if !ok {
		return out
	}
	return redacted
}

func loadSecretValuesForRedaction(path string) []string {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	secrets, err := config.LoadJobSecrets(path)
	if err != nil || len(secrets) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(secrets))
	vals := make([]string, 0, len(secrets))
	for _, v := range secrets {
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		vals = append(vals, v)
	}
	// Replace longer secrets first so shorter substrings do not partially mask longer ones.
	sort.Slice(vals, func(i, j int) bool {
		if len(vals[i]) != len(vals[j]) {
			return len(vals[i]) > len(vals[j])
		}
		return vals[i] < vals[j]
	})
	return vals
}

func redactValue(v any, secrets []string) any {
	switch tv := v.(type) {
	case string:
		s := tv
		for _, sec := range secrets {
			if strings.Contains(s, sec) {
				s = strings.ReplaceAll(s, sec, redactedPlaceholder)
			}
		}
		return s
	case []any:
		for i, item := range tv {
			tv[i] = redactValue(item, secrets)
		}
		return tv
	case map[string]any:
		for k, val := range tv {
			tv[k] = redactValue(val, secrets)
		}
		return tv
	default:
		return v
	}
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

const maxSearchMessageContentRunes = 1000

func toolSearchMessages(ctx context.Context, eng *Engine, args map[string]any) (map[string]any, error) {
	if eng == nil || eng.DB() == nil {
		return nil, errors.New("core db is not configured")
	}

	query := strings.TrimSpace(stringArg(args, "query"))
	source := strings.ToLower(strings.TrimSpace(stringArg(args, "source")))
	if source != "" {
		switch source {
		case "discord", "traq", "web", "job", "reminder":
		default:
			return nil, fmt.Errorf("invalid source %q (must be discord, traq, web, job, or reminder)", source)
		}
	}
	channel := strings.TrimSpace(stringArg(args, "channel"))
	role := strings.ToLower(strings.TrimSpace(stringArg(args, "role")))
	if role != "" {
		switch role {
		case "user", "assistant", "job_notification":
		default:
			return nil, fmt.Errorf("invalid role %q (must be user, assistant, or job_notification)", role)
		}
	}

	sinceRaw := strings.TrimSpace(stringArg(args, "since"))
	untilRaw := strings.TrimSpace(stringArg(args, "until"))
	beforeID := int64(intArg(args, "before_id"))
	afterID := int64(intArg(args, "after_id"))
	aroundID := int64(intArg(args, "around_id"))
	limit := intArg(args, "limit")
	if beforeID < 0 || afterID < 0 || aroundID < 0 {
		return nil, errors.New("message ID cursors must be non-negative")
	}
	if limit < 0 {
		return nil, errors.New("limit must be non-negative")
	}

	var (
		res db.MessageSearchResult
		err error
	)
	if aroundID > 0 {
		if query != "" || role != "" || sinceRaw != "" || untilRaw != "" || beforeID > 0 || afterID > 0 {
			return nil, errors.New("around_id cannot be combined with query, role, since, until, before_id, or after_id")
		}
		res, err = eng.DB().ListMessagesAround(ctx, db.DefaultSessionID, aroundID, source, channel, limit)
		if err != nil {
			return nil, err
		}
	} else {
		now := eng.now()
		sincePtr, err := parseMessageTimeBound(sinceRaw, now, eng.loc, false)
		if err != nil {
			return nil, fmt.Errorf("invalid since %q: %w", sinceRaw, err)
		}
		untilPtr, err := parseMessageTimeBound(untilRaw, now, eng.loc, true)
		if err != nil {
			return nil, fmt.Errorf("invalid until %q: %w", untilRaw, err)
		}
		if sincePtr != nil && untilPtr != nil && sincePtr.After(*untilPtr) {
			return nil, errors.New("since must not be after until")
		}
		res, err = eng.DB().SearchMessages(ctx, db.MessageSearchFilter{
			SessionID: db.DefaultSessionID,
			Query:     query,
			Source:    source,
			Channel:   channel,
			Role:      role,
			Since:     sincePtr,
			Until:     untilPtr,
			BeforeID:  beforeID,
			AfterID:   afterID,
			Limit:     limit,
		})
		if err != nil {
			return nil, err
		}
	}

	items := make([]map[string]any, 0, len(res.Messages))
	for _, m := range res.Messages {
		entry := map[string]any{
			"id":         m.ID,
			"created_at": m.CreatedAt.In(eng.loc).Format(time.RFC3339),
			"role":       m.Role,
			"source":     m.Source,
			"content":    truncateRunes(m.Content, maxSearchMessageContentRunes),
		}
		if m.Channel != "" {
			entry["channel"] = m.Channel
		}
		if m.JobID != nil && *m.JobID != "" {
			entry["job_id"] = *m.JobID
		}
		items = append(items, entry)
	}

	out := map[string]any{
		"messages": items,
		"count":    len(items),
		"has_more": res.HasMore,
	}
	if len(res.Messages) > 0 {
		out["oldest_id"] = res.Messages[0].ID
		out["newest_id"] = res.Messages[len(res.Messages)-1].ID
	}
	return redactToolOutput(eng, out), nil
}

// parseMessageTimeBound parses a search_messages time bound in RFC3339, local datetime/date,
// or relative past duration (e.g. "6h", "24h", "7d", "2w") and returns UTC time.
func parseMessageTimeBound(raw string, now time.Time, loc *time.Location, isUpper bool) (*time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if loc == nil {
		loc = time.UTC
	}

	if d, ok := parseRelativePastDuration(s); ok {
		t := now.Add(-d).UTC()
		return &t, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			u := t.UTC()
			return &u, nil
		}
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			u := t.UTC()
			return &u, nil
		}
	}
	if t, err := time.ParseInLocation("2006-01-02", s, loc); err == nil {
		if isUpper {
			t = t.AddDate(0, 0, 1).Add(-time.Microsecond)
		}
		u := t.UTC()
		return &u, nil
	}
	return nil, errors.New("use RFC3339, YYYY-MM-DD [HH:MM], or relative duration such as 6h, 24h, 7d")
}

func parseRelativePastDuration(raw string) (time.Duration, bool) {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "-"))
	if s == "" {
		return 0, false
	}
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour, true
		}
		return 0, false
	}
	if strings.HasSuffix(s, "w") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "w"))
		if err == nil && n > 0 {
			return time.Duration(n) * 7 * 24 * time.Hour, true
		}
		return 0, false
	}
	d, err := time.ParseDuration(s)
	if err == nil && d > 0 {
		return d, true
	}
	return 0, false
}

func bindWebSearchTool(reg *ToolRegistry, eng *Engine, boundAgent *Agent) {
	reg.Register(llm.ToolDef{
		Name:        "web_search",
		Description: "Search the web using Google Search grounding (via the search model route) and return a concise summary with source URLs. Can be called multiple times regardless of model escalation.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Search query or question to look up on the web"},
			},
			"required": []string{"query"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		agent := boundAgent
		if agent == nil && eng != nil {
			agent = eng.Agent()
		}
		if agent == nil {
			return nil, errors.New("agent is not configured for web_search")
		}
		query := stringArg(args, "query")
		res, err := agent.SearchWeb(ctx, query)
		if err != nil {
			return nil, err
		}
		sources := make([]map[string]any, 0, len(res.Sources))
		for _, s := range res.Sources {
			sources = append(sources, map[string]any{
				"title": s.Title,
				"url":   s.URL,
			})
		}
		return redactToolOutput(eng, map[string]any{
			"query":   res.Query,
			"profile": res.Profile,
			"model":   res.Model,
			"answer":  res.Answer,
			"sources": sources,
		}), nil
	})
}
