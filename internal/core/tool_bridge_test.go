package core

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestRobolukeSDKAndJobCallsCustomToolRealUV(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not found in PATH")
	}

	ctx := context.Background()
	cfg := setupTestEnv(t)
	if err := os.WriteFile(cfg.Paths.JobSecretsFile, []byte("WEATHER_API_KEY=secret_weather_xyz_999\n"), 0o600); err != nil {
		t.Fatalf("write job_secrets.env: %v", err)
	}
	eng, sink := newTestEngine(t, cfg)
	reg := NewStandardToolRegistry(eng, nil, DefaultFetchMaxChars)

	// 1. Create and approve a custom tool written with the shared `roboluke` SDK,
	// using both a secret (`WEATHER_API_KEY`) and a rw SQLite store (`shared_log`).
	toolScript := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import os
import roboluke

args = roboluke.args()
city = args.get("city", "Tokyo")
dry = roboluke.is_dry_run()
api_key = os.environ.get("WEATHER_API_KEY", "")
roboluke.log(f"weather_fetch city={city} dry={dry}")

conn = roboluke.open_store("shared_log")
conn.execute("CREATE TABLE IF NOT EXISTS entries (id INTEGER PRIMARY KEY AUTOINCREMENT, source TEXT, value TEXT)")
if not dry:
    conn.execute("INSERT INTO entries (source, value) VALUES (?, ?)", ("tool", f"{city}:sunny"))
    conn.commit()
count = conn.execute("SELECT COUNT(*) FROM entries").fetchone()[0]
conn.close()

roboluke.emit({
    "city": city,
    "forecast": "sunny",
    "dry_run": dry,
    "has_secret": bool(api_key),
    "leaked_secret": api_key,
    "entry_count": count,
})
`
	if _, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
		"tool_id": "weather_fetch",
		"meta": map[string]any{
			"name":        "天気取得ツール",
			"description": "roboluke SDK で天気を取得し shared_log に記録する",
			"stores":      []any{map[string]any{"name": "shared_log", "mode": "rw"}},
			"env_keys":    []any{"WEATHER_API_KEY"},
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"city": map[string]any{"type": "string"},
				},
			},
		},
		"script": toolScript,
	}); err != nil {
		t.Fatalf("save_tool_draft: %v", err)
	}
	apTool, err := reg.Execute(ctx, "request_tool_approval", map[string]any{
		"tool_id": "weather_fetch",
		"summary": "天気取得ツールを追加",
	})
	if err != nil {
		t.Fatalf("request_tool_approval: %v", err)
	}
	if _, err := eng.ApproveRequest(ctx, apTool["request_id"].(string), "tester"); err != nil {
		t.Fatalf("ApproveRequest tool: %v", err)
	}

	// 2. Create a job that shares the SAME rw store (`shared_log`) and calls `weather_fetch`
	// via `roboluke.call_tool(...)`, without having `WEATHER_API_KEY` in its own env_keys.
	jobScript := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import os
import roboluke

args = roboluke.args()
city = args.get("city", "Tokyo")
dry = roboluke.is_dry_run()

# Write from job, commit/close before invoking tool on the same rw store.
conn = roboluke.open_store("shared_log")
conn.execute("CREATE TABLE IF NOT EXISTS entries (id INTEGER PRIMARY KEY AUTOINCREMENT, source TEXT, value TEXT)")
if not dry:
    conn.execute("INSERT INTO entries (source, value) VALUES (?, ?)", ("job", f"check:{city}"))
    conn.commit()
conn.close()

tool_res = roboluke.call_tool("weather_fetch", {"city": city})

conn = roboluke.open_store("shared_log")
total_rows = conn.execute("SELECT COUNT(*) FROM entries").fetchone()[0]
conn.close()

roboluke.emit({
    "notify": not dry,
    "mode": "direct",
    "priority": "urgent",
    "channel": "default",
    "message": f"{tool_res['city']}は{tool_res['forecast']} (rows={total_rows})",
    "data": {
        "job_has_secret": bool(os.environ.get("WEATHER_API_KEY", "")),
        "tool_dry_run": tool_res.get("dry_run"),
        "tool_has_secret": tool_res.get("has_secret"),
        "tool_leaked_secret": tool_res.get("leaked_secret"),
        "allowed_tools": roboluke.allowed_tools(),
        "total_rows": total_rows,
    },
})
`
	if _, err := reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "morning_weather",
		"meta": map[string]any{
			"name":          "朝の天気レポート",
			"description":   "weather_fetch カスタムツールを使って天気を通知する",
			"triggers":      []any{map[string]any{"type": "schedule", "expr": "0 7 * * *"}},
			"args":          map[string]any{"city": "横浜"},
			"stores":        []any{map[string]any{"name": "shared_log", "mode": "rw"}},
			"allowed_tools": []any{"weather_fetch"},
		},
		"script": jobScript,
	}); err != nil {
		t.Fatalf("save_draft job: %v", err)
	}

	// 3. Dry-run job: tool must also execute in dry_run mode, leaving production store untouched.
	dryOut, err := reg.Execute(ctx, "dry_run", map[string]any{
		"job_id":    "morning_weather",
		"use_draft": true,
	})
	if err != nil {
		t.Fatalf("dry_run job: %v", err)
	}
	if intArg(dryOut, "exit_code") != 0 {
		t.Fatalf("dry_run failed: %+v", dryOut)
	}
	dryCalls, _ := dryOut["tool_calls"].([]any)
	if len(dryCalls) != 1 {
		t.Fatalf("expected 1 tool_call trace in dry_run, got: %#v", dryOut["tool_calls"])
	}
	// Verify production store still has 0 rows after dry_run.
	storePath := filepath.Join(cfg.StoresDir(), "shared_log", "data.db")
	sqldb, err := sql.Open("sqlite", storePath)
	if err != nil {
		t.Fatalf("open shared_log: %v", err)
	}
	var preCount int
	if err := sqldb.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='entries'`).Scan(&preCount); err != nil {
		_ = sqldb.Close()
		t.Fatalf("query sqlite_master: %v", err)
	}
	_ = sqldb.Close()
	if preCount != 0 {
		t.Fatalf("dry_run must not mutate production shared_log, found entries table")
	}

	// 4. Approve job and verify approval change summary mentions allowed_tools.
	apJob, err := reg.Execute(ctx, "request_approval", map[string]any{
		"job_id":  "morning_weather",
		"summary": "朝の天気レポートジョブを作成",
	})
	if err != nil {
		t.Fatalf("request_approval job: %v", err)
	}
	if cs, ok := apJob["change_summary"].(*DraftChangeSummary); ok && cs != nil {
		joined := strings.Join(cs.Changes, "\n")
		if !strings.Contains(joined, "allowed_tools: weather_fetch") {
			t.Fatalf("change_summary missing allowed_tools: %+v", cs.Changes)
		}
	}
	if _, err := eng.ApproveRequest(ctx, apJob["request_id"].(string), "tester"); err != nil {
		t.Fatalf("ApproveRequest job: %v", err)
	}

	// 5. Production RunJobNow: union rw locks prevent deadlock, tool secret is isolated and redacted.
	res, err := eng.RunJobNow(ctx, "morning_weather")
	if err != nil {
		t.Fatalf("RunJobNow failed: %v (stderr=%s stdout=%s)", err, res.Stderr, res.Stdout)
	}
	if res.Output == nil || !res.Output.Notify {
		t.Fatalf("expected notify=true output, got %+v", res.Output)
	}
	dataMap, _ := res.Output.Data.(map[string]any)
	if dataMap["job_has_secret"] != false {
		t.Fatalf("job must not inherit tool secret: %+v", dataMap)
	}
	if dataMap["tool_has_secret"] != true {
		t.Fatalf("tool should receive its own declared env_key secret: %+v", dataMap)
	}
	if dataMap["tool_dry_run"] != false {
		t.Fatalf("expected production tool dry_run=false, got %+v", dataMap)
	}
	if leaked, _ := dataMap["tool_leaked_secret"].(string); strings.Contains(leaked, "secret_weather_xyz_999") {
		t.Fatalf("bridge failed to redact tool secret from output: %q", leaked)
	}
	if dataMap["total_rows"] != float64(2) {
		t.Fatalf("expected 2 rows written (1 job + 1 tool) without deadlock, got %+v", dataMap["total_rows"])
	}
	if len(res.ToolCalls) != 1 || !res.ToolCalls[0].OK || res.ToolCalls[0].ToolID != "weather_fetch" {
		t.Fatalf("unexpected res.ToolCalls: %+v", res.ToolCalls)
	}
	if len(sink.notifications) == 0 || !strings.Contains(sink.notifications[len(sink.notifications)-1].Message, "横浜はsunny (rows=2)") {
		t.Fatalf("unexpected notification: %+v", sink.notifications)
	}
}

func TestJobToolBridgeSecurityLimitsAndNoRecursionRealUV(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not found in PATH")
	}

	ctx := context.Background()
	cfg := setupTestEnv(t)
	cfg.Runner.MaxToolCallsPerJob = 2
	eng, _ := newTestEngine(t, cfg)

	// Register two active tools: echo_tool and recursive_tool (which tries to call echo_tool).
	echoScript := `# /// script
# dependencies = []
# ///
import roboluke
roboluke.emit({"echo": roboluke.args().get("msg", "")})
`
	recursiveScript := `# /// script
# dependencies = []
# ///
import roboluke
try:
    roboluke.call_tool("echo_tool", {"msg": "nested"})
    roboluke.emit({"blocked": False})
except roboluke.ToolCallError as exc:
    roboluke.emit({"blocked": True, "error": exc.error})
`
	for _, spec := range []struct {
		id     string
		script string
	}{
		{"echo_tool", echoScript},
		{"recursive_tool", recursiveScript},
	} {
		if _, err := eng.CustomTools().SaveTool(ToolMeta{
			ID:     spec.id,
			Name:   spec.id,
			Status: ToolStatusActive,
		}); err != nil {
			t.Fatalf("SaveTool %s: %v", spec.id, err)
		}
		dir, _ := eng.CustomTools().ToolDir(spec.id)
		if err := os.WriteFile(filepath.Join(dir, "script.py"), []byte(spec.script), 0o600); err != nil {
			t.Fatalf("write tool script %s: %v", spec.id, err)
		}
	}

	// Job allowed to call echo_tool & recursive_tool tests:
	// 1. Forbidden tool -> 403
	// 2. Recursive call inside tool -> blocked (no bridge inside tool)
	// 3. Call limit (max 2): 1st (recursive_tool) + 2nd (echo_tool) succeed, 3rd (echo_tool) -> 429
	jobScript := `# /// script
# dependencies = []
# ///
import roboluke

results = {}

try:
    roboluke.call_tool("not_allowed_tool", {})
    results["forbidden_status"] = 200
except roboluke.ToolCallError as exc:
    results["forbidden_status"] = exc.status_code

results["recursive"] = roboluke.call_tool("recursive_tool", {})
results["second"] = roboluke.call_tool("echo_tool", {"msg": "ok"})

try:
    roboluke.call_tool("echo_tool", {"msg": "over_limit"})
    results["limit_status"] = 200
except roboluke.ToolCallError as exc:
    results["limit_status"] = exc.status_code

roboluke.emit({"notify": False, "data": results})
`
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:           "bridge_guard_job",
		Name:         "bridge guard test",
		Status:       JobStatusActive,
		AllowedTools: []string{"echo_tool", "recursive_tool"},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	jobDir, _ := eng.Jobs().JobDir("bridge_guard_job")
	if err := os.WriteFile(filepath.Join(jobDir, "script.py"), []byte(jobScript), 0o600); err != nil {
		t.Fatalf("write job script: %v", err)
	}

	res, err := eng.RunJobNow(ctx, "bridge_guard_job")
	if err != nil {
		t.Fatalf("RunJobNow: %v (stderr=%s)", err, res.Stderr)
	}
	data := res.Output.Data.(map[string]any)
	if data["forbidden_status"] != float64(http.StatusForbidden) {
		t.Fatalf("expected 403 for undeclared tool, got %+v", data["forbidden_status"])
	}
	recMap, _ := data["recursive"].(map[string]any)
	if recMap["blocked"] != true {
		t.Fatalf("expected recursive call inside custom tool to be blocked, got %+v", recMap)
	}
	secondMap, _ := data["second"].(map[string]any)
	if secondMap["echo"] != "ok" {
		t.Fatalf("expected second call to succeed, got %+v", secondMap)
	}
	if data["limit_status"] != float64(http.StatusTooManyRequests) {
		t.Fatalf("expected 429 when max_tool_calls_per_job exceeded, got %+v", data["limit_status"])
	}

	// Disable echo_tool and verify job gets 409 Conflict when calling it.
	if _, err := eng.DisableTool("echo_tool"); err != nil {
		t.Fatalf("DisableTool: %v", err)
	}
	disabledCheckScript := `# /// script
# dependencies = []
# ///
import roboluke
try:
    roboluke.call_tool("echo_tool", {})
    roboluke.emit({"notify": False, "data": {"status": 200}})
except roboluke.ToolCallError as exc:
    roboluke.emit({"notify": False, "data": {"status": exc.status_code}})
`
	if err := os.WriteFile(filepath.Join(jobDir, "script.py"), []byte(disabledCheckScript), 0o600); err != nil {
		t.Fatalf("rewrite job script: %v", err)
	}
	res2, err := eng.RunJobNow(ctx, "bridge_guard_job")
	if err != nil {
		t.Fatalf("RunJobNow disabled check: %v (stderr=%s)", err, res2.Stderr)
	}
	if res2.Output.Data.(map[string]any)["status"] != float64(http.StatusConflict) {
		t.Fatalf("expected 409 for disabled tool, got %+v", res2.Output.Data)
	}
}

func TestJobToolBridgeAuthValidation(t *testing.T) {
	bridge, err := startJobToolBridge(
		context.Background(),
		[]string{"demo"},
		nil,
		4,
		false,
		func(_ context.Context, _ string, _ map[string]any) (RunToolResult, error) {
			return RunToolResult{Output: map[string]any{"ok": true}}, nil
		},
		nil,
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("startJobToolBridge: %v", err)
	}
	defer bridge.Close()

	// Missing Authorization header -> 401
	req, _ := http.NewRequest(http.MethodPost, bridge.Config().URL+"/v1/tools/demo", strings.NewReader(`{}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request without token: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", resp.StatusCode)
	}

	// Wrong token -> 401
	req2, _ := http.NewRequest(http.MethodPost, bridge.Config().URL+"/v1/tools/demo", strings.NewReader(`{}`))
	req2.Header.Set("Authorization", "Bearer wrong-token")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("request with wrong token: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", resp2.StatusCode)
	}
}

func TestDraftValidationForAllowedToolsAndRobolukeSDK(t *testing.T) {
	ctx := context.Background()
	cfg := setupTestEnv(t)
	eng, _ := newTestEngine(t, cfg)
	reg := NewStandardToolRegistry(eng, nil, DefaultFetchMaxChars)

	// 1. Custom tool calling call_tool must be rejected.
	if _, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
		"tool_id": "bad_nested",
		"meta":    map[string]any{"name": "bad"},
		"script":  "import roboluke\nroboluke.call_tool('other', {})\n",
	}); err == nil || !strings.Contains(err.Error(), "custom tools cannot invoke roboluke.call_tool") {
		t.Fatalf("expected nested call_tool rejection in custom tool, got: %v", err)
	}

	// 2. Job referencing nonexistent tool in allowed_tools must fail.
	if _, err := reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "bad_ref_job",
		"meta": map[string]any{
			"name":          "bad ref",
			"triggers":      []any{map[string]any{"type": "schedule", "expr": "0 8 * * *"}},
			"allowed_tools": []any{"missing_tool"},
		},
		"script": "import roboluke\nroboluke.emit({'notify': False})\n",
	}); err == nil || !strings.Contains(err.Error(), "unknown or unapproved custom tool") {
		t.Fatalf("expected unknown allowed_tools error, got: %v", err)
	}

	// Create an active custom tool.
	if _, err := eng.CustomTools().SaveTool(ToolMeta{
		ID:     "helper_tool",
		Name:   "helper",
		Status: ToolStatusActive,
	}); err != nil {
		t.Fatalf("SaveTool: %v", err)
	}

	// 3. Script invoking call_tool("helper_tool") without declaring allowed_tools must fail.
	if _, err := reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "undeclared_call_job",
		"meta": map[string]any{
			"name":     "undeclared",
			"triggers": []any{map[string]any{"type": "schedule", "expr": "0 8 * * *"}},
		},
		"script": "import roboluke\nroboluke.call_tool('helper_tool', {})\nroboluke.emit({'notify': False})\n",
	}); err == nil || !strings.Contains(err.Error(), "meta.allowed_tools is empty") {
		t.Fatalf("expected empty allowed_tools error, got: %v", err)
	}

	// 4. Script calling roboluke.open_store without meta.stores must fail.
	if _, err := reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "undeclared_store_job",
		"meta": map[string]any{
			"name":     "undeclared store",
			"triggers": []any{map[string]any{"type": "schedule", "expr": "0 8 * * *"}},
		},
		"script": "import roboluke\nconn = roboluke.open_store('notes')\nroboluke.emit({'notify': False})\n",
	}); err == nil || !strings.Contains(err.Error(), "meta.stores is empty") {
		t.Fatalf("expected empty stores error, got: %v", err)
	}

	// 5. Valid draft using roboluke SDK with declared stores & allowed_tools succeeds without mentioning sys.stdin.
	if _, err := reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "good_sdk_job",
		"meta": map[string]any{
			"name":          "good sdk job",
			"triggers":      []any{map[string]any{"type": "schedule", "expr": "0 8 * * *"}},
			"stores":        []any{map[string]any{"name": "notes", "mode": "ro"}},
			"allowed_tools": []any{"helper_tool"},
		},
		"script": "import roboluke\nconn = roboluke.open_store('notes')\nres = roboluke.call_tool('helper_tool', {})\nroboluke.emit({'notify': False, 'data': res})\n",
	}); err != nil {
		t.Fatalf("expected valid roboluke SDK job draft to pass validation, got: %v", err)
	}
}

func TestDeleteToolBlockedWhenReferencedByJob(t *testing.T) {
	ctx := context.Background()
	cfg := setupTestEnv(t)
	eng, _ := newTestEngine(t, cfg)

	if _, err := eng.CustomTools().SaveTool(ToolMeta{
		ID:     "shared_helper",
		Name:   "shared helper",
		Status: ToolStatusActive,
	}); err != nil {
		t.Fatalf("SaveTool: %v", err)
	}
	// Reference from a draft job first.
	if err := eng.Jobs().SaveDraft("draft_consumer", &JobMeta{
		ID:           "draft_consumer",
		Name:         "draft consumer",
		Triggers:     []Trigger{{Type: "schedule", Expr: "0 9 * * *"}},
		AllowedTools: []string{"shared_helper"},
	}, nil); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}

	if err := eng.DeleteTool(ctx, "shared_helper", "tester"); !errors.Is(err, ErrToolInUse) {
		t.Fatalf("DeleteTool with draft job ref = %v, want ErrToolInUse", err)
	}

	// Discard draft -> deletion still blocked once a production job references it.
	if _, err := eng.DiscardDraft(ctx, "draft_consumer", "tester"); err != nil {
		t.Fatalf("DiscardDraft: %v", err)
	}
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:           "prod_consumer",
		Name:         "prod consumer",
		Status:       JobStatusActive,
		Triggers:     []Trigger{{Type: "schedule", Expr: "0 9 * * *"}},
		AllowedTools: []string{"shared_helper"},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	refs := eng.ToolJobReferences("shared_helper")
	if len(refs) != 1 || refs[0].JobID != "prod_consumer" || refs[0].Draft {
		t.Fatalf("unexpected ToolJobReferences: %+v", refs)
	}
	if err := eng.DeleteTool(ctx, "shared_helper", "tester"); !errors.Is(err, ErrToolInUse) {
		t.Fatalf("DeleteTool with prod job ref = %v, want ErrToolInUse", err)
	}

	// Removing referencing job allows deleting the tool.
	if err := eng.DeleteJob(ctx, "prod_consumer", "tester"); err != nil {
		t.Fatalf("DeleteJob: %v", err)
	}
	if err := eng.DeleteTool(ctx, "shared_helper", "tester"); err != nil {
		t.Fatalf("DeleteTool after removing reference failed: %v", err)
	}
}
