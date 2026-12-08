package core

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"roboluked/internal/db"
)

func TestValidateStoreAccesses(t *testing.T) {
	valid, err := ValidateStoreAccesses([]StoreAccess{
		{Name: "tasks", Mode: "RW"},
		{Name: "rss_cache_2", Mode: " ro "},
	})
	if err != nil {
		t.Fatalf("ValidateStoreAccesses valid error = %v", err)
	}
	if len(valid) != 2 || valid[0].Mode != StoreModeRW || valid[1].Mode != StoreModeRO {
		t.Fatalf("unexpected normalized stores: %+v", valid)
	}

	invalidCases := [][]StoreAccess{
		{{Name: "", Mode: "ro"}},
		{{Name: "../escape", Mode: "ro"}},
		{{Name: "UpperCase", Mode: "ro"}},
		{{Name: "tasks", Mode: ""}},
		{{Name: "tasks", Mode: "write"}},
		{{Name: "tasks", Mode: "ro"}, {Name: "tasks", Mode: "rw"}},
	}
	for i, tc := range invalidCases {
		if _, err := ValidateStoreAccesses(tc); err == nil {
			t.Errorf("case %d (%+v): expected validation error", i, tc)
		}
	}
}

func TestValidateReadOnlySQL(t *testing.T) {
	allowed := []string{
		"SELECT 1",
		"  select * from tasks where status = ?;  ",
		"-- leading comment\nWITH cte AS (SELECT 1) SELECT * FROM cte",
		"/* block */ SELECT ';' AS semi, \"a;b\" FROM t",
		"EXPLAIN QUERY PLAN SELECT * FROM tasks",
	}
	for _, q := range allowed {
		if _, err := validateReadOnlySQL(q); err != nil {
			t.Errorf("expected allowed SQL %q, got error: %v", q, err)
		}
	}

	rejected := []string{
		"",
		"   -- comment only",
		"INSERT INTO tasks VALUES (1)",
		"UPDATE tasks SET status = 'done'",
		"DELETE FROM tasks WHERE id = 1",
		"DROP TABLE tasks",
		"PRAGMA journal_mode = DELETE",
		"ATTACH DATABASE '/tmp/x.db' AS x",
		"SELECT 1; DELETE FROM tasks",
		"SELECT 1; SELECT 2",
	}
	for _, q := range rejected {
		if _, err := validateReadOnlySQL(q); err == nil {
			t.Errorf("expected rejected SQL %q, got nil", q)
		}
	}
}

func TestCloneSQLiteSchemaWithFTS5(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src.db")
	dst := filepath.Join(tmp, "dst.db")

	srcDB, err := sql.Open("sqlite", src)
	if err != nil {
		t.Fatal(err)
	}
	defer srcDB.Close()
	if _, err := srcDB.Exec(`
		PRAGMA journal_mode=WAL;
		CREATE TABLE notes (id INTEGER PRIMARY KEY, title TEXT NOT NULL, body TEXT);
		CREATE INDEX idx_notes_title ON notes(title);
		CREATE VIEW notes_v AS SELECT id, title FROM notes;
		CREATE VIRTUAL TABLE notes_fts USING fts5(title, body);
		INSERT INTO notes (title, body) VALUES ('secret', 'private user data');
		INSERT INTO notes_fts (title, body) VALUES ('secret', 'private user data');
	`); err != nil {
		t.Fatalf("seed src db: %v", err)
	}

	existed, err := cloneSQLiteSchemaIfExists(ctx, src, dst)
	if err != nil {
		t.Fatalf("cloneSQLiteSchemaIfExists: %v", err)
	}
	if !existed {
		t.Fatalf("expected existed=true")
	}

	dstDB, err := sql.Open("sqlite", dst)
	if err != nil {
		t.Fatal(err)
	}
	defer dstDB.Close()

	var noteCount, ftsCount int
	if err := dstDB.QueryRow("SELECT COUNT(*) FROM notes").Scan(&noteCount); err != nil {
		t.Fatalf("query cloned notes: %v", err)
	}
	if err := dstDB.QueryRow("SELECT COUNT(*) FROM notes_fts").Scan(&ftsCount); err != nil {
		t.Fatalf("query cloned notes_fts: %v", err)
	}
	if noteCount != 0 || ftsCount != 0 {
		t.Fatalf("schema clone must have zero rows; got notes=%d fts=%d", noteCount, ftsCount)
	}
	// Verify view works and we can insert into cloned FTS table.
	if _, err := dstDB.Exec("INSERT INTO notes (title, body) VALUES ('mock', 'ok'); INSERT INTO notes_fts (title, body) VALUES ('mock', 'ok');"); err != nil {
		t.Fatalf("insert into schema clone: %v", err)
	}
	var viewCount int
	if err := dstDB.QueryRow("SELECT COUNT(*) FROM notes_v").Scan(&viewCount); err != nil || viewCount != 1 {
		t.Fatalf("query cloned view = %d (err=%v), want 1", viewCount, err)
	}
}

func TestStoreManagerRWLocks(t *testing.T) {
	cfg := setupTestEnv(t)
	sm, err := NewStoreManager(cfg, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	unlock1, err := sm.AcquireRWLocks(context.Background(), []string{"b", "a", "a"})
	if err != nil {
		t.Fatalf("AcquireRWLocks 1: %v", err)
	}

	// Second acquisition on overlapping store must block until canceled or unlocked.
	waitCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := sm.AcquireRWLocks(waitCtx, []string{"a"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded while lock held, got %v", err)
	}

	// Non-overlapping store must succeed immediately.
	unlockC, err := sm.AcquireRWLocks(context.Background(), []string{"c"})
	if err != nil {
		t.Fatalf("AcquireRWLocks non-overlapping c: %v", err)
	}
	unlockC()

	var wg sync.WaitGroup
	wg.Add(1)
	acquired := make(chan struct{})
	go func() {
		defer wg.Done()
		u, err := sm.AcquireRWLocks(context.Background(), []string{"b"})
		if err != nil {
			t.Errorf("AcquireRWLocks after release: %v", err)
			return
		}
		close(acquired)
		u()
	}()

	unlock1()
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for lock acquisition after unlock")
	}
	wg.Wait()
}

func TestSharedStoreBetweenCustomToolJobAndAgentQuery(t *testing.T) {
	ctx := context.Background()
	cfg := setupTestEnv(t)
	coreDB, err := db.Open(ctx, cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("open core db: %v", err)
	}
	defer coreDB.Close()

	eng, err := NewEngine(cfg, coreDB)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// 1. Draft validation rejects legacy JOB_DB_PATH and undeclared context['stores'].
	reg := NewStandardToolRegistry(eng, nil, 0)
	if _, err := reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "bad_env_job",
		"meta":   map[string]any{"name": "bad", "stores": []map[string]any{{"name": "tasks", "mode": "rw"}}},
		"script": "import os\np = os.environ['JOB_DB_PATH']\n",
	}); err == nil || !strings.Contains(err.Error(), "JOB_DB_PATH") {
		t.Fatalf("expected JOB_DB_PATH validation error, got %v", err)
	}
	if _, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
		"tool_id": "bad_undeclared",
		"meta":    map[string]any{"name": "bad"},
		"script":  "import json, sys\np = json.load(sys.stdin)\nprint(p['context']['stores']['tasks'])\n",
	}); err == nil || !strings.Contains(err.Error(), "meta.stores") {
		t.Fatalf("expected meta.stores validation error, got %v", err)
	}

	// 2. Create & approve a custom tool that writes into named store "tasks" (mode=rw).
	toolScript := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import json, sqlite3, sys

payload = json.load(sys.stdin)
args = payload.get("args", {})
st = payload["context"]["stores"]["tasks"]
conn = sqlite3.connect(st["path"], timeout=5.0)
conn.execute("CREATE TABLE IF NOT EXISTS tasks (id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT NOT NULL, done INTEGER NOT NULL DEFAULT 0)")
conn.execute("INSERT INTO tasks (title, done) VALUES (?, ?)", (args["title"], 0))
conn.commit()
total = conn.execute("SELECT COUNT(*) FROM tasks").fetchone()[0]
conn.close()
print(json.dumps({"added": args["title"], "total": total}))
`
	if _, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
		"tool_id": "tasks_add",
		"meta": map[string]any{
			"name":        "タスク追加",
			"description": "tasks ストアへタスクを追加する",
			"stores":      []map[string]any{{"name": "tasks", "mode": "rw"}},
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title": map[string]any{"type": "string"},
				},
				"required": []string{"title"},
			},
		},
		"script": toolScript,
	}); err != nil {
		t.Fatalf("save_tool_draft: %v", err)
	}

	// Dry-run tool before approval should NOT create production store.
	if _, err := reg.Execute(ctx, "dry_run_tool", map[string]any{
		"tool_id": "tasks_add",
		"args":    map[string]any{"title": "dry run item"},
	}); err != nil {
		t.Fatalf("dry_run_tool: %v", err)
	}
	storeDBPath := filepath.Join(cfg.StoresDir(), "tasks", "data.db")
	if _, err := os.Stat(storeDBPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry_run_tool should not create production store, stat err=%v", err)
	}

	apResp, err := reg.Execute(ctx, "request_tool_approval", map[string]any{
		"tool_id": "tasks_add",
		"summary": "タスク追加ツールを作成",
	})
	if err != nil {
		t.Fatalf("request_tool_approval: %v", err)
	}
	if _, err := eng.ApproveRequest(ctx, apResp["request_id"].(string), "tester"); err != nil {
		t.Fatalf("ApproveRequest tool: %v", err)
	}

	// Approval must have initialized stores/tasks/data.db on disk.
	if _, err := os.Stat(storeDBPath); err != nil {
		t.Fatalf("expected tasks store initialized on approval, stat err=%v", err)
	}

	// Execute approved custom tool twice via ToolRegistry dynamic execution.
	for _, title := range []string{"牛乳を買う", "歯医者を予約"} {
		out, err := reg.Execute(ctx, "tool_tasks_add", map[string]any{"title": title})
		if err != nil {
			t.Fatalf("tool_tasks_add (%s): %v", title, err)
		}
		if out["ok"] != true {
			t.Fatalf("tool_tasks_add (%s) not ok: %+v", title, out)
		}
	}

	// 3. Create & run a job that reads the same "tasks" store with mode="ro".
	jobScript := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import json, sqlite3, sys

payload = json.load(sys.stdin)
st = payload["context"]["stores"]["tasks"]
conn = sqlite3.connect(st["path"], timeout=5.0)
rows = conn.execute("SELECT title FROM tasks WHERE done = 0 ORDER BY id ASC").fetchall()
conn.close()
titles = [r[0] for r in rows]
print(json.dumps({"notify": False, "data": {"titles": titles, "count": len(titles)}}))
`
	writeJobScript(t, cfg, "tasks_digest", "script.py", jobScript)
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:             "tasks_digest",
		Name:           "タスク確認ジョブ",
		Status:         JobStatusActive,
		Stores:         []StoreAccess{{Name: "tasks", Mode: StoreModeRO}},
		TimeoutSeconds: 30,
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	jobRes, err := eng.RunJobNow(ctx, "tasks_digest")
	if err != nil {
		t.Fatalf("RunJobNow: %v (stderr=%s)", err, jobRes.Stderr)
	}
	jData := jobRes.Output.Data.(map[string]any)
	if int(jData["count"].(float64)) != 2 {
		t.Fatalf("job read count = %v, want 2", jData)
	}

	// 4. Agent built-in read-only store tools: list_stores, inspect_store, query_store.
	if err := eng.Stores().UpdateStoreDescription(ctx, "tasks", "日常タスク管理"); err != nil {
		t.Fatalf("UpdateStoreDescription: %v", err)
	}
	listOut, err := reg.Execute(ctx, "list_stores", map[string]any{})
	if err != nil {
		t.Fatalf("list_stores: %v", err)
	}
	storesList := listOut["stores"].([]map[string]any)
	if len(storesList) != 1 || storesList[0]["name"] != "tasks" || storesList[0]["description"] != "日常タスク管理" {
		t.Fatalf("unexpected list_stores output: %+v", storesList)
	}

	inspOut, err := reg.Execute(ctx, "inspect_store", map[string]any{"name": "tasks"})
	if err != nil {
		t.Fatalf("inspect_store: %v", err)
	}
	tables := inspOut["tables"].([]StoreTableInfo)
	if len(tables) != 1 || tables[0].Name != "tasks" || tables[0].RowCount != 2 {
		t.Fatalf("unexpected inspect_store tables: %+v", tables)
	}
	refs := inspOut["referenced_by"].([]StoreReference)
	if len(refs) != 2 {
		t.Fatalf("expected 2 references (job + tool), got %+v", refs)
	}

	qOut, err := reg.Execute(ctx, "query_store", map[string]any{
		"name":     "tasks",
		"sql":      "SELECT id, title FROM tasks WHERE done = ? ORDER BY id ASC",
		"params":   []any{0},
		"max_rows": 1,
	})
	if err != nil {
		t.Fatalf("query_store: %v", err)
	}
	if qOut["row_count"] != 1 || qOut["truncated"] != true {
		t.Fatalf("expected row_count=1 truncated=true, got %+v", qOut)
	}

	// Mutating SQL via query_store must be rejected.
	if _, err := reg.Execute(ctx, "query_store", map[string]any{
		"name": "tasks",
		"sql":  "DELETE FROM tasks WHERE id = 1",
	}); err == nil {
		t.Fatalf("expected error for mutating SQL in query_store")
	}

	// 5. Slash commands: /stores and /store delete (blocked while referenced, succeeds once unreferenced).
	handled, reply, err := eng.HandleCommand(ctx, "/stores")
	if err != nil || !handled || !strings.Contains(reply, "`tasks`") {
		t.Fatalf("/stores reply = %q (handled=%t err=%v)", reply, handled, err)
	}
	handled, reply, err = eng.HandleCommand(ctx, "/store delete tasks")
	if err != nil || !handled || !strings.Contains(reply, "失敗") {
		t.Fatalf("expected /store delete to fail while referenced; reply=%q err=%v", reply, err)
	}

	// 6. Prompt snapshot includes stores summary.
	agent := &Agent{
		engine: eng,
		cfg:    cfg,
		db:     coreDB,
		jobs:   eng.Jobs(),
		loc:    eng.Location(),
		now:    eng.Now,
	}
	snap, err := agent.loadPromptSnapshot(ctx, "chat")
	if err != nil {
		t.Fatalf("loadPromptSnapshot: %v", err)
	}
	prompt := agent.formatSystemPrompt("chat", snap, false)
	if !strings.Contains(prompt, "## データストア (stores)") || !strings.Contains(prompt, "tasks (tables: tasks) — 日常タスク管理") {
		t.Fatalf("system prompt missing store summary:\n%s", prompt)
	}

	// Deleting referencing job & tool allows /store delete tasks to succeed.
	if err := eng.DeleteJob(ctx, "tasks_digest", "test"); err != nil {
		t.Fatalf("DeleteJob: %v", err)
	}
	if err := eng.DeleteTool(ctx, "tasks_add", "test"); err != nil {
		t.Fatalf("DeleteTool: %v", err)
	}
	// Store data must still survive after deleting job and tool!
	if _, err := os.Stat(storeDBPath); err != nil {
		t.Fatalf("store data.db should persist after job/tool deletion, err=%v", err)
	}
	handled, reply, err = eng.HandleCommand(ctx, "/store delete tasks")
	if err != nil || !handled || !strings.Contains(reply, "削除しました") {
		t.Fatalf("/store delete tasks failed: reply=%q err=%v", reply, err)
	}
	if _, err := os.Stat(storeDBPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected store data.db deleted, stat err=%v", err)
	}
}
