package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
			system_prompt, user_input, steps_json,
			llm_calls, tool_calls, final_action, final_text, error_text,
			prompt_tokens, output_tokens, thought_tokens, cached_tokens, total_tokens,
			duration_ms, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		tr.Mode,
		tr.TriggerMessageID,
		tr.JobID,
		tr.Model,
		tr.SystemPrompt,
		tr.UserInput,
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
		        system_prompt, user_input, steps_json,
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
		        system_prompt, user_input, steps_json,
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
