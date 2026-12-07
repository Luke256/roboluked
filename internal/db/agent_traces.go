package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AgentTrace represents a single unified Agent invocation recorded for prompt
// and turn-efficiency analysis.
type AgentTrace struct {
	ID               int64
	Mode             string // "chat", "ambient_chat", "auto_job", "llm_wrap"
	TriggerMessageID *int64
	JobID            *string
	Model            string
	SystemPrompt     string
	UserInput        string
	TurnInput        string
	StepsJSON        string // JSON array of step objects
	LLMCalls         int
	ToolCalls        int
	FinalAction      string // "reply", "react", "silent", "error"
	FinalText        string
	ErrorText        *string
	PromptTokens     int
	OutputTokens     int
	ThoughtTokens    int
	CachedTokens     int
	TotalTokens      int
	DurationMS       int64
	CreatedAt        time.Time
}

// InsertAgentTrace stores a completed Agent execution trace.
func (d *DB) InsertAgentTrace(ctx context.Context, tr AgentTrace) (int64, error) {
	if tr.CreatedAt.IsZero() {
		tr.CreatedAt = time.Now().UTC()
	}
	if tr.StepsJSON == "" {
		tr.StepsJSON = "[]"
	}

	res, err := d.sqlDB.ExecContext(ctx,
		`INSERT INTO agent_traces (
			mode, trigger_message_id, job_id, model,
			system_prompt, user_input, turn_input, steps_json,
			llm_calls, tool_calls, final_action, final_text, error_text,
			prompt_tokens, output_tokens, thought_tokens, cached_tokens, total_tokens,
			duration_ms, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		tr.Mode,
		tr.TriggerMessageID,
		tr.JobID,
		tr.Model,
		tr.SystemPrompt,
		tr.UserInput,
		tr.TurnInput,
		tr.StepsJSON,
		tr.LLMCalls,
		tr.ToolCalls,
		tr.FinalAction,
		tr.FinalText,
		tr.ErrorText,
		tr.PromptTokens,
		tr.OutputTokens,
		tr.ThoughtTokens,
		tr.CachedTokens,
		tr.TotalTokens,
		tr.DurationMS,
		formatTime(tr.CreatedAt),
	)
	if err != nil {
		return 0, fmt.Errorf("insert agent_trace: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("agent_trace last insert id: %w", err)
	}
	return id, nil
}

// GetAgentTrace fetches a single AgentTrace by ID.
func (d *DB) GetAgentTrace(ctx context.Context, id int64) (AgentTrace, error) {
	row := d.sqlDB.QueryRowContext(ctx,
		`SELECT id, mode, trigger_message_id, job_id, model,
		        system_prompt, user_input, turn_input, steps_json,
		        llm_calls, tool_calls, final_action, final_text, error_text,
		        prompt_tokens, output_tokens, thought_tokens, cached_tokens, total_tokens,
		        duration_ms, created_at
		 FROM agent_traces
		 WHERE id = ?`,
		id,
	)
	tr, err := scanAgentTrace(row)
	if errors.Is(err, sql.ErrNoRows) {
		return AgentTrace{}, ErrNotFound
	}
	if err != nil {
		return AgentTrace{}, fmt.Errorf("get agent_trace %d: %w", id, err)
	}
	return tr, nil
}

// ListAgentTraces returns the most recent Agent traces (newest first).
func (d *DB) ListAgentTraces(ctx context.Context, limit int) ([]AgentTrace, error) {
	if limit <= 0 {
		limit = 20
	}

	rows, err := d.sqlDB.QueryContext(ctx,
		`SELECT id, mode, trigger_message_id, job_id, model,
		        system_prompt, user_input, turn_input, steps_json,
		        llm_calls, tool_calls, final_action, final_text, error_text,
		        prompt_tokens, output_tokens, thought_tokens, cached_tokens, total_tokens,
		        duration_ms, created_at
		 FROM agent_traces
		 ORDER BY created_at DESC, id DESC
		 LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list agent_traces: %w", err)
	}
	defer rows.Close()

	var result []AgentTrace
	for rows.Next() {
		tr, err := scanAgentTrace(rows)
		if err != nil {
			return nil, fmt.Errorf("scan agent_trace: %w", err)
		}
		result = append(result, tr)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate agent_traces: %w", err)
	}
	return result, nil
}

// AgentTraceSearchFilter defines criteria for browsing recorded Agent execution traces.
type AgentTraceSearchFilter struct {
	Mode          string     // Optional: "chat", "ambient_chat", "auto_job", "llm_wrap"
	JobID         string     // Optional: filter by job_id
	Model         string     // Optional: substring match against model
	Query         string     // Optional: space-separated AND substring search across input/output/steps/error
	FinalAction   string     // Optional: "reply", "react", "silent", "error"
	ErrorsOnly    bool       // If true, match turn-level errors or traces with step/tool errors
	MinToolCalls  int        // Optional minimum tool_calls threshold
	MinDurationMS int64      // Optional minimum duration_ms threshold
	Since         *time.Time // Optional lower created_at bound (inclusive)
	Until         *time.Time // Optional upper created_at bound (inclusive)
	BeforeID      int64      // Optional pagination cursor: return traces with id < BeforeID
	Limit         int        // Max traces to return (default 20, capped at 50)
}

// AgentTraceSearchResult holds newest-first trace search results and pagination metadata.
type AgentTraceSearchResult struct {
	Traces  []AgentTrace
	HasMore bool
}

const (
	defaultSearchAgentTracesLimit = 20
	maxSearchAgentTracesLimit     = 50
)

// SearchAgentTraces returns recorded Agent traces matching filter, ordered newest first.
func (d *DB) SearchAgentTraces(ctx context.Context, filter AgentTraceSearchFilter) (AgentTraceSearchResult, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = defaultSearchAgentTracesLimit
	}
	if limit > maxSearchAgentTracesLimit {
		limit = maxSearchAgentTracesLimit
	}

	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT id, mode, trigger_message_id, job_id, model,
		        system_prompt, user_input, turn_input, steps_json,
		        llm_calls, tool_calls, final_action, final_text, error_text,
		        prompt_tokens, output_tokens, thought_tokens, cached_tokens, total_tokens,
		        duration_ms, created_at
		 FROM agent_traces
		 WHERE 1=1`)

	if mode := strings.TrimSpace(filter.Mode); mode != "" {
		sb.WriteString(" AND mode = ?")
		args = append(args, mode)
	}
	if jobID := strings.TrimSpace(filter.JobID); jobID != "" {
		sb.WriteString(" AND job_id = ?")
		args = append(args, jobID)
	}
	if model := strings.TrimSpace(filter.Model); model != "" {
		sb.WriteString(` AND LOWER(model) LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeLikePattern(strings.ToLower(model))+"%")
	}
	for _, term := range strings.Fields(filter.Query) {
		pat := "%" + escapeLikePattern(strings.ToLower(term)) + "%"
		sb.WriteString(` AND (LOWER(user_input) LIKE ? ESCAPE '\' OR LOWER(final_text) LIKE ? ESCAPE '\' OR LOWER(steps_json) LIKE ? ESCAPE '\' OR LOWER(COALESCE(error_text, '')) LIKE ? ESCAPE '\' OR LOWER(model) LIKE ? ESCAPE '\' OR LOWER(COALESCE(job_id, '')) LIKE ? ESCAPE '\')`)
		args = append(args, pat, pat, pat, pat, pat, pat)
	}
	if action := strings.TrimSpace(filter.FinalAction); action != "" {
		sb.WriteString(" AND final_action = ?")
		args = append(args, action)
	}
	if filter.ErrorsOnly {
		sb.WriteString(` AND (final_action = 'error' OR (error_text IS NOT NULL AND error_text != '') OR steps_json LIKE '%"error":"%' OR steps_json LIKE '%"rejected":true%')`)
	}
	if filter.MinToolCalls > 0 {
		sb.WriteString(" AND tool_calls >= ?")
		args = append(args, filter.MinToolCalls)
	}
	if filter.MinDurationMS > 0 {
		sb.WriteString(" AND duration_ms >= ?")
		args = append(args, filter.MinDurationMS)
	}
	if filter.Since != nil {
		sb.WriteString(" AND created_at >= ?")
		args = append(args, formatTime(*filter.Since))
	}
	if filter.Until != nil {
		sb.WriteString(" AND created_at <= ?")
		args = append(args, formatTime(*filter.Until))
	}
	if filter.BeforeID > 0 {
		sb.WriteString(" AND id < ?")
		args = append(args, filter.BeforeID)
	}
	sb.WriteString(" ORDER BY created_at DESC, id DESC LIMIT ?")
	args = append(args, limit+1)

	rows, err := d.sqlDB.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return AgentTraceSearchResult{}, fmt.Errorf("search agent_traces: %w", err)
	}
	defer rows.Close()

	var traces []AgentTrace
	for rows.Next() {
		tr, err := scanAgentTrace(rows)
		if err != nil {
			return AgentTraceSearchResult{}, fmt.Errorf("scan agent_trace: %w", err)
		}
		traces = append(traces, tr)
	}
	if err := rows.Err(); err != nil {
		return AgentTraceSearchResult{}, fmt.Errorf("iterate agent_traces: %w", err)
	}

	hasMore := len(traces) > limit
	if hasMore {
		traces = traces[:limit]
	}
	return AgentTraceSearchResult{
		Traces:  traces,
		HasMore: hasMore,
	}, nil
}

// PruneAgentTraces deletes traces older than olderThan (when non-nil) and trims
// the table to keep at most maxRecords newest rows (when maxRecords > 0).
func (d *DB) PruneAgentTraces(ctx context.Context, maxRecords int, olderThan *time.Time) (int64, error) {
	var totalDeleted int64

	if olderThan != nil {
		res, err := d.sqlDB.ExecContext(ctx,
			`DELETE FROM agent_traces WHERE created_at < ?`,
			formatTime(*olderThan),
		)
		if err != nil {
			return totalDeleted, fmt.Errorf("prune expired agent_traces: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return totalDeleted, fmt.Errorf("prune expired agent_traces rows affected: %w", err)
		}
		totalDeleted += n
	}

	if maxRecords > 0 {
		res, err := d.sqlDB.ExecContext(ctx,
			`DELETE FROM agent_traces
			 WHERE id NOT IN (
				SELECT id FROM agent_traces
				ORDER BY created_at DESC, id DESC
				LIMIT ?
			 )`,
			maxRecords,
		)
		if err != nil {
			return totalDeleted, fmt.Errorf("prune excess agent_traces: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return totalDeleted, fmt.Errorf("prune excess agent_traces rows affected: %w", err)
		}
		totalDeleted += n
	}

	return totalDeleted, nil
}

// AgentTraceMetric holds lightweight per-trace metrics (without large prompt/step blobs)
// for dashboard overview aggregations and charts.
type AgentTraceMetric struct {
	ID             int64
	Mode           string
	JobID          *string
	Model          string
	LLMCalls       int
	ToolCalls      int
	FinalAction    string
	HasError       bool
	HasToolError   bool
	PromptTokens   int
	OutputTokens   int
	ThoughtTokens  int
	CachedTokens   int
	TotalTokens    int
	DurationMS     int64
	CreatedAt      time.Time
}

// ListAgentTraceMetricsSince returns lightweight metrics for traces with created_at >= since,
// ordered oldest first for time-series aggregation.
func (d *DB) ListAgentTraceMetricsSince(ctx context.Context, since time.Time) ([]AgentTraceMetric, error) {
	rows, err := d.sqlDB.QueryContext(ctx,
		`SELECT id, mode, job_id, model, llm_calls, tool_calls, final_action,
		        CASE WHEN final_action = 'error' OR (error_text IS NOT NULL AND error_text != '') THEN 1 ELSE 0 END AS has_error,
		        CASE WHEN steps_json LIKE '%"error":"%' OR steps_json LIKE '%"rejected":true%' THEN 1 ELSE 0 END AS has_tool_error,
		        prompt_tokens, output_tokens, thought_tokens, cached_tokens, total_tokens,
		        duration_ms, created_at
		 FROM agent_traces
		 WHERE created_at >= ?
		 ORDER BY created_at ASC, id ASC`,
		formatTime(since),
	)
	if err != nil {
		return nil, fmt.Errorf("list agent_trace metrics: %w", err)
	}
	defer rows.Close()

	var out []AgentTraceMetric
	for rows.Next() {
		var (
			m            AgentTraceMetric
			jobID        sql.NullString
			hasError     int
			hasToolError int
			createdAt    any
		)
		if err := rows.Scan(
			&m.ID, &m.Mode, &jobID, &m.Model, &m.LLMCalls, &m.ToolCalls, &m.FinalAction,
			&hasError, &hasToolError,
			&m.PromptTokens, &m.OutputTokens, &m.ThoughtTokens, &m.CachedTokens, &m.TotalTokens,
			&m.DurationMS, &createdAt,
		); err != nil {
			return nil, fmt.Errorf("scan agent_trace metric: %w", err)
		}
		if jobID.Valid {
			v := jobID.String
			m.JobID = &v
		}
		m.HasError = hasError != 0
		m.HasToolError = hasToolError != 0
		ts, err := scanTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse agent_trace metric created_at: %w", err)
		}
		m.CreatedAt = ts
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate agent_trace metrics: %w", err)
	}
	return out, nil
}

// FindTraceIDsByTriggerMessageIDs maps each trigger_message_id in messageIDs to matching trace IDs (newest first).
func (d *DB) FindTraceIDsByTriggerMessageIDs(ctx context.Context, messageIDs []int64) (map[int64][]int64, error) {
	result := make(map[int64][]int64)
	if len(messageIDs) == 0 {
		return result, nil
	}
	placeholders := make([]string, len(messageIDs))
	args := make([]any, len(messageIDs))
	for i, id := range messageIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	query := `SELECT id, trigger_message_id FROM agent_traces WHERE trigger_message_id IN (` +
		strings.Join(placeholders, ",") + `) ORDER BY id DESC`
	rows, err := d.sqlDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("find traces by trigger_message_id: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var traceID, msgID int64
		if err := rows.Scan(&traceID, &msgID); err != nil {
			return nil, fmt.Errorf("scan trace trigger mapping: %w", err)
		}
		result[msgID] = append(result[msgID], traceID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate trace trigger mappings: %w", err)
	}
	return result, nil
}

func scanAgentTrace(s rowScanner) (AgentTrace, error) {
	var (
		tr               AgentTrace
		triggerMessageID sql.NullInt64
		jobID            sql.NullString
		errorText        sql.NullString
		createdAt        any
	)
	if err := s.Scan(
		&tr.ID,
		&tr.Mode,
		&triggerMessageID,
		&jobID,
		&tr.Model,
		&tr.SystemPrompt,
		&tr.UserInput,
		&tr.TurnInput,
		&tr.StepsJSON,
		&tr.LLMCalls,
		&tr.ToolCalls,
		&tr.FinalAction,
		&tr.FinalText,
		&errorText,
		&tr.PromptTokens,
		&tr.OutputTokens,
		&tr.ThoughtTokens,
		&tr.CachedTokens,
		&tr.TotalTokens,
		&tr.DurationMS,
		&createdAt,
	); err != nil {
		return AgentTrace{}, err
	}
	if triggerMessageID.Valid {
		v := triggerMessageID.Int64
		tr.TriggerMessageID = &v
	}
	if jobID.Valid {
		v := jobID.String
		tr.JobID = &v
	}
	if errorText.Valid {
		v := errorText.String
		tr.ErrorText = &v
	}
	ts, err := scanTime(createdAt)
	if err != nil {
		return AgentTrace{}, fmt.Errorf("parse agent_trace created_at: %w", err)
	}
	tr.CreatedAt = ts
	return tr, nil
}
