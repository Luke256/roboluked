package core

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"roboluked/internal/config"
	"roboluked/internal/db"
	"roboluked/internal/llm"
)

func createSampleSQLiteBytes(t *testing.T) []byte {
	t.Helper()
	p := filepath.Join(t.TempDir(), "sample.db")
	sqldb, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatalf("open sample sqlite: %v", err)
	}
	if _, err := sqldb.Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT); INSERT INTO notes (body) VALUES ('hello world'), ('roboluked tool test');`); err != nil {
		_ = sqldb.Close()
		t.Fatalf("seed sample sqlite: %v", err)
	}
	if err := sqldb.Close(); err != nil {
		t.Fatalf("close sample sqlite: %v", err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read sample sqlite: %v", err)
	}
	return raw
}

func TestCustomToolLifecycleDynamicRegistrationAndRealUVExecution(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not found in PATH")
	}

	ctx := context.Background()
	cfg := setupTestEnv(t)
	eng, sink := newTestEngine(t, cfg)

	// Upload a real SQLite attachment to the cache.
	dbBytes := createSampleSQLiteBytes(t)
	attRec, err := eng.Attachments().SaveFromReader(ctx, "discord", "notes.db", "application/x-sqlite3", bytes.NewReader(dbBytes), int64(len(dbBytes)))
	if err != nil {
		t.Fatalf("SaveFromReader: %v", err)
	}

	reg := NewStandardToolRegistry(eng, nil, DefaultFetchMaxChars)

	scriptV1 := `# /// script
# dependencies = []
# ///
import json, sqlite3, sys

payload = json.load(sys.stdin)
args = payload.get("args", {})
ctx = payload.get("context", {})
if ctx.get("dry_run"):
    print(json.dumps({"dry_run": True, "attachments": ctx.get("attachments", [])}))
    sys.exit(0)

atts = ctx.get("attachments", [])
if not atts or not atts[0].get("available"):
    print(json.dumps({"error": "no attachment"}))
    sys.exit(0)

conn = sqlite3.connect(atts[0]["path"])
limit = int(args.get("limit", 10))
rows = [r[0] for r in conn.execute("SELECT body FROM notes ORDER BY id LIMIT ?", (limit,)).fetchall()]
conn.close()
print(json.dumps({"version": 1, "count": len(rows), "rows": rows}))
`

	// 1. Save draft for a reusable custom tool.
	saveOut, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
		"tool_id": "sqlite_notes",
		"meta": map[string]any{
			"name":                "SQLiteノート読み取り",
			"description":         "添付されたSQLite DBのnotesテーブルを読む",
			"accepts_attachments": true,
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit": map[string]any{"type": "integer", "description": "最大取得件数"},
				},
			},
		},
		"script": scriptV1,
	})
	if err != nil {
		t.Fatalf("save_tool_draft: %v", err)
	}
	if saveOut["function_name"] != "tool_sqlite_notes" {
		t.Fatalf("function_name = %v, want tool_sqlite_notes", saveOut["function_name"])
	}

	// Unapproved draft must NOT appear in dynamic Function Calling definitions.
	for _, def := range reg.Definitions() {
		if def.Name == "tool_sqlite_notes" {
			t.Fatalf("unapproved draft tool must not appear in Definitions()")
		}
	}

	// 2. dry_run_tool runs via real uv without exposing real attachment paths.
	dryOut, err := reg.Execute(ctx, "dry_run_tool", map[string]any{
		"tool_id":        "sqlite_notes",
		"args":           map[string]any{"limit": 1},
		"attachment_ids": []any{attRec.ID},
	})
	if err != nil {
		t.Fatalf("dry_run_tool: %v", err)
	}
	if dryOut["exit_code"] != 0 {
		t.Fatalf("dry_run_tool failed: %#v", dryOut)
	}
	dryPayload, ok := dryOut["output"].(map[string]any)
	if !ok || dryPayload["dry_run"] != true {
		t.Fatalf("unexpected dry_run_tool output: %#v", dryOut["output"])
	}
	if strings.Contains(dryOut["stdout"].(string), attRec.LocalPath) {
		t.Fatalf("dry_run_tool leaked real attachment path")
	}

	// 3. request_tool_approval sends approval prompt and approves cleanly.
	reqOut, err := reg.Execute(ctx, "request_tool_approval", map[string]any{
		"tool_id": "sqlite_notes",
		"summary": "SQLiteノート読み取りツールを作成します",
	})
	if err != nil {
		t.Fatalf("request_tool_approval: %v", err)
	}
	reqID := reqOut["request_id"].(string)
	if len(sink.Approvals()) != 1 || sink.Approvals()[0].JobID != "tool:sqlite_notes" {
		t.Fatalf("unexpected approval prompts: %+v", sink.Approvals())
	}

	res, err := eng.ApproveRequest(ctx, reqID, "discord:owner")
	if err != nil {
		t.Fatalf("ApproveRequest: %v", err)
	}
	if res.Kind != "tool" || res.ID != "sqlite_notes" || res.Tool == nil || res.Tool.Status != ToolStatusActive {
		t.Fatalf("unexpected ApproveRequest result: %+v", res)
	}

	// 4. After approval, tool_sqlite_notes appears dynamically in Definitions() with attachment_ids injected.
	var foundDef *llm.ToolDef
	for _, def := range reg.Definitions() {
		if def.Name == "tool_sqlite_notes" {
			d := def
			foundDef = &d
			break
		}
	}
	if foundDef == nil {
		t.Fatalf("approved tool_sqlite_notes missing from Definitions()")
	}
	props, _ := foundDef.Parameters["properties"].(map[string]any)
	if _, hasLimit := props["limit"]; !hasLimit {
		t.Fatalf("expected 'limit' in dynamic tool schema: %#v", props)
	}
	if _, hasAttIDs := props["attachment_ids"]; !hasAttIDs {
		t.Fatalf("expected injected 'attachment_ids' in dynamic tool schema: %#v", props)
	}

	// 5. Agent.RunChat invokes tool_sqlite_notes directly and receives real SQLite rows.
	mock := &scriptedLLM{
		responses: []llm.GenerateResponse{
			{
				ToolCalls: []llm.ToolCall{
					{
						ID:   "tc-1",
						Name: "tool_sqlite_notes",
						Args: map[string]any{
							"limit":          2,
							"attachment_ids": []any{attRec.ID},
						},
					},
				},
			},
			{Text: `{"action":"reply","text":"2件のノートを読んだよ！"}`},
		},
	}
	ag, err := NewAgent(eng, mock)
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	reply, err := ag.RunChat(ctx, "notes.db の中身を読んで", 0)
	if err != nil {
		t.Fatalf("RunChat: %v", err)
	}
	if reply.Action != ReplyActionReply || reply.Text != "2件のノートを読んだよ！" {
		t.Fatalf("unexpected reply: %+v", reply)
	}
	reqs := mock.Requests()
	if len(reqs) != 2 {
		t.Fatalf("LLM requests = %d, want 2", len(reqs))
	}
	// Verify second LLM request received the actual SQLite rows from tool_sqlite_notes.
	var toolResp map[string]any
	for _, m := range reqs[1].Messages {
		for _, tr := range m.ToolResults {
			if tr.Name == "tool_sqlite_notes" {
				toolResp = tr.Content
			}
		}
	}
	if toolResp == nil || toolResp["ok"] != true {
		t.Fatalf("expected ok tool result in LLM follow-up, got %#v", toolResp)
	}
	outMap, _ := toolResp["output"].(map[string]any)
	if outMap["version"] != float64(1) || outMap["count"] != float64(2) {
		t.Fatalf("unexpected tool output from real uv run: %#v", outMap)
	}

	// 6. Update existing tool via partial patch -> approve -> verify v2 -> /tool rollback restores v1.
	scriptV2 := strings.Replace(scriptV1, `"version": 1`, `"version": 2`, 1)
	if _, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
		"tool_id": "sqlite_notes",
		"script":  scriptV2,
	}); err != nil {
		t.Fatalf("save_tool_draft v2: %v", err)
	}
	req2Out, err := reg.Execute(ctx, "request_tool_approval", map[string]any{
		"tool_id": "sqlite_notes",
		"summary": "version 2 に更新",
	})
	if err != nil {
		t.Fatalf("request_tool_approval v2: %v", err)
	}
	if _, err := eng.ApproveRequest(ctx, req2Out["request_id"].(string), "discord:owner"); err != nil {
		t.Fatalf("ApproveRequest v2: %v", err)
	}
	execV2, err := reg.Execute(ctx, "tool_sqlite_notes", map[string]any{"attachment_ids": []any{attRec.ID}})
	if err != nil || execV2["output"].(map[string]any)["version"] != float64(2) {
		t.Fatalf("expected v2 output, got %#v err=%v", execV2, err)
	}

	handled, rbReply, err := eng.HandleCommand(ctx, "/tool rollback sqlite_notes")
	if err != nil || !handled || !strings.Contains(rbReply, "ロールバックしました") {
		t.Fatalf("/tool rollback = (%t, %q, %v)", handled, rbReply, err)
	}
	execRB, err := reg.Execute(ctx, "tool_sqlite_notes", map[string]any{"attachment_ids": []any{attRec.ID}})
	if err != nil || execRB["output"].(map[string]any)["version"] != float64(1) {
		t.Fatalf("expected rolled back v1 output, got %#v err=%v", execRB, err)
	}

	// 7. /tools, /tool disable, /tool enable, /tool delete commands.
	handled, listReply, err := eng.HandleCommand(ctx, "/tools")
	if err != nil || !handled || !strings.Contains(listReply, "sqlite_notes") {
		t.Fatalf("/tools = (%t, %q, %v)", handled, listReply, err)
	}

	handled, disReply, err := eng.HandleCommand(ctx, "/tool disable sqlite_notes")
	if err != nil || !handled || !strings.Contains(disReply, "無効化しました") {
		t.Fatalf("/tool disable = (%t, %q, %v)", handled, disReply, err)
	}
	for _, def := range reg.Definitions() {
		if def.Name == "tool_sqlite_notes" {
			t.Fatalf("disabled tool must not appear in Definitions()")
		}
	}
	if _, err := reg.Execute(ctx, "tool_sqlite_notes", map[string]any{}); !errors.Is(err, ErrToolDisabled) {
		t.Fatalf("executing disabled tool: err = %v, want ErrToolDisabled", err)
	}

	handled, enReply, err := eng.HandleCommand(ctx, "/tool enable sqlite_notes")
	if err != nil || !handled || !strings.Contains(enReply, "有効化しました") {
		t.Fatalf("/tool enable = (%t, %q, %v)", handled, enReply, err)
	}

	// Create a pending approval and verify /tool delete marks it revised and removes the tool.
	if _, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
		"tool_id": "sqlite_notes",
		"meta":    map[string]any{"description": "削除前"},
	}); err != nil {
		t.Fatalf("save_tool_draft before delete: %v", err)
	}
	reqDel, err := reg.Execute(ctx, "request_tool_approval", map[string]any{
		"tool_id": "sqlite_notes",
		"summary": "削除前",
	})
	if err != nil {
		t.Fatalf("request_tool_approval before delete: %v", err)
	}
	handled, delReply, err := eng.HandleCommand(ctx, "/tool delete sqlite_notes")
	if err != nil || !handled || !strings.Contains(delReply, "削除しました") {
		t.Fatalf("/tool delete = (%t, %q, %v)", handled, delReply, err)
	}
	if _, err := eng.CustomTools().GetTool("sqlite_notes"); !errors.Is(err, ErrToolNotFound) {
		t.Fatalf("GetTool after delete err = %v, want ErrToolNotFound", err)
	}
	apAfterDel, err := eng.DB().GetApproval(ctx, reqDel["request_id"].(string))
	if err != nil || apAfterDel.Status != db.ApprovalStatusRevised {
		t.Fatalf("approval after delete = %+v err=%v, want revised", apAfterDel, err)
	}
}

func TestCustomToolValidationAndSecurityGuards(t *testing.T) {
	ctx := context.Background()
	cfg := setupTestEnv(t)
	if err := os.WriteFile(cfg.Paths.JobSecretsFile, []byte("SECRET_API_TOKEN=super_secret_token_999\n"), 0o600); err != nil {
		t.Fatalf("write secrets: %v", err)
	}

	mockRunner := func(_ context.Context, _ *config.Config, tool ToolMeta, input RunToolInput) (RunToolResult, error) {
		return RunToolResult{
			Output: map[string]any{"leak": "token=super_secret_token_999"},
		}, nil
	}
	eng, _ := newTestEngine(t, cfg, WithToolRunner(mockRunner))
	reg := NewStandardToolRegistry(eng, nil, DefaultFetchMaxChars)

	// 1. Reject invalid tool IDs.
	for _, badID := range []string{"", "BadUpper", "bad-hyphen", "../escape", "1starts_with_digit"} {
		if _, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
			"tool_id": badID,
			"script":  "print('{}')",
		}); err == nil {
			t.Errorf("expected error for invalid tool_id %q", badID)
		}
	}

	// 2. Reject script accessing context['attachments'] when accepts_attachments is false.
	if _, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
		"tool_id": "no_att_tool",
		"meta":    map[string]any{"name": "添付不可", "accepts_attachments": false},
		"script":  "import json, sys\npayload = json.load(sys.stdin)\natts = payload['context']['attachments']\nprint('{}')\n",
	}); err == nil || !strings.Contains(err.Error(), "accepts_attachments") {
		t.Fatalf("expected accepts_attachments validation error, got %v", err)
	}

	// 3. Reject non-existent JOB_CONTEXT env var.
	if _, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
		"tool_id": "bad_env_tool",
		"meta":    map[string]any{"name": "bad"},
		"script":  "import os\nx = os.environ['JOB_CONTEXT']\n",
	}); err == nil || !strings.Contains(err.Error(), "JOB_CONTEXT") {
		t.Fatalf("expected JOB_CONTEXT validation error, got %v", err)
	}

	// 4. Active tool with accepts_attachments=false rejects attachment_ids at runtime,
	// and redacts any secret values from its output.
	if _, err := eng.CustomTools().SaveTool(ToolMeta{
		ID:                 "echo_tool",
		Name:               "エコー",
		Description:        "テスト用",
		Status:             ToolStatusActive,
		AcceptsAttachments: false,
	}); err != nil {
		t.Fatalf("SaveTool: %v", err)
	}

	if _, err := reg.Execute(ctx, "tool_echo_tool", map[string]any{
		"attachment_ids": []any{"att_1234"},
	}); err == nil || !strings.Contains(err.Error(), "does not accept attachments") {
		t.Fatalf("expected accepts_attachments runtime rejection, got %v", err)
	}

	out, err := reg.Execute(ctx, "tool_echo_tool", map[string]any{"x": 1})
	if err != nil {
		t.Fatalf("Execute tool_echo_tool: %v", err)
	}
	leakVal := out["output"].(map[string]any)["leak"].(string)
	if strings.Contains(leakVal, "super_secret_token_999") || !strings.Contains(leakVal, "[REDACTED]") {
		t.Fatalf("secret was not redacted from custom tool output: %q", leakVal)
	}
}
