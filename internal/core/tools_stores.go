package core

import (
	"context"
	"errors"
	"time"

	"roboluked/internal/llm"
)

func registerStoreTools(reg *ToolRegistry, eng *Engine) {
	// list_stores
	reg.Register(llm.ToolDef{
		Name:        "list_stores",
		Description: "List all named SQLite data stores (stores/<name>/data.db) with their descriptions, table names, sizes, and referencing jobs/tools.",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}, func(ctx context.Context, _ map[string]any) (map[string]any, error) {
		if eng == nil || eng.Stores() == nil {
			return map[string]any{"stores": []any{}}, nil
		}
		items, err := eng.Stores().ListStores(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(items))
		for _, s := range items {
			entry := map[string]any{
				"name":          s.Name,
				"description":   s.Description,
				"exists":        s.Exists,
				"size_bytes":    s.SizeBytes,
				"tables":        s.Tables,
				"table_count":   s.TableCount,
				"referenced_by": s.ReferencedBy,
			}
			if s.UpdatedAt != nil {
				entry["updated_at"] = s.UpdatedAt.In(eng.loc).Format(time.RFC3339)
			}
			out = append(out, entry)
		}
		return map[string]any{"stores": out}, nil
	})

	// inspect_store
	reg.Register(llm.ToolDef{
		Name:        "inspect_store",
		Description: "Inspect a named SQLite store's schema (table DDL, row counts, views, indexes) and referencing jobs/tools without returning raw row data. Always inspect an existing store before writing a query or creating/editing a job/tool that uses it.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "description": "Named store ID (e.g. 'tasks', 'reading_log')"},
			},
			"required": []string{"name"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		if eng == nil || eng.Stores() == nil {
			return nil, errors.New("store manager is not configured")
		}
		detail, err := eng.Stores().InspectStore(ctx, stringArg(args, "name"))
		if err != nil {
			return nil, err
		}
		out := map[string]any{
			"name":          detail.Name,
			"description":   detail.Description,
			"exists":        detail.Exists,
			"size_bytes":    detail.SizeBytes,
			"tables":        detail.Tables,
			"views":         detail.Views,
			"indexes":       detail.Indexes,
			"referenced_by": detail.ReferencedBy,
		}
		if detail.UpdatedAt != nil {
			out["updated_at"] = detail.UpdatedAt.In(eng.loc).Format(time.RFC3339)
		}
		return out, nil
	})

	// query_store
	reg.Register(llm.ToolDef{
		Name:        "query_store",
		Description: "Execute a single read-only SQL query (SELECT / WITH / EXPLAIN) against a named SQLite store (mode=ro, query_only=ON). Use this to search, aggregate, and analyze persisted store data directly without creating a separate read-only custom tool.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":     map[string]any{"type": "string", "description": "Named store ID"},
				"sql":      map[string]any{"type": "string", "description": "Single read-only SQL query (SELECT / WITH / EXPLAIN)"},
				"params":   map[string]any{"type": "array", "items": map[string]any{}, "description": "Optional positional SQL parameters matching '?' placeholders"},
				"max_rows": map[string]any{"type": "integer", "description": "Maximum rows to return (default 50, max 200)"},
			},
			"required": []string{"name", "sql"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		if eng == nil || eng.Stores() == nil {
			return nil, errors.New("store manager is not configured")
		}
		var params []any
		if rawParams, ok := args["params"]; ok && rawParams != nil {
			list, ok := rawParams.([]any)
			if !ok {
				return nil, errors.New("params must be a JSON array")
			}
			params = list
		}
		res, err := eng.Stores().QueryStore(ctx, stringArg(args, "name"), stringArg(args, "sql"), params, intArg(args, "max_rows"))
		if err != nil {
			return nil, err
		}
		return redactToolOutput(eng, map[string]any{
			"name":      stringArg(args, "name"),
			"columns":   res.Columns,
			"rows":      res.Rows,
			"row_count": res.RowCount,
			"truncated": res.Truncated,
		}), nil
	})
}
