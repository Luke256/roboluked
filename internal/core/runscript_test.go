package core

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"roboluked/internal/config"
)

func setupTestEnv(t *testing.T) *config.Config {
	t.Helper()
	root := t.TempDir()
	cfg := config.Default()
	cfg.Timezone = "Asia/Tokyo"
	cfg.Paths.DataDir = filepath.Join(root, "data")
	cfg.Paths.JobsDir = filepath.Join(root, "jobs")
	// Share a persistent uv cache under os.TempDir across subtests to keep tests fast.
	cfg.Paths.UVCacheDir = filepath.Join(os.TempDir(), "roboluked-test-uv-cache")
	cfg.Paths.JobSecretsFile = filepath.Join(cfg.Paths.DataDir, "job_secrets.env")
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	return cfg
}

func writeJobScript(t *testing.T, cfg *config.Config, jobID, filename, body string) string {
	t.Helper()
	jobDir := filepath.Join(cfg.Paths.JobsDir, jobID)
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		t.Fatalf("mkdir jobDir: %v", err)
	}
	scriptPath := filepath.Join(jobDir, filename)
	if err := os.WriteFile(scriptPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}
	return jobDir
}

func TestRunScriptNormalWithPEP723AndSQLite(t *testing.T) {
	cfg := setupTestEnv(t)

	script := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import json
import sqlite3
import sys

payload = json.load(sys.stdin)
db_path = payload["context"]["stores"]["weather_log"]["path"]
conn = sqlite3.connect(db_path, timeout=5.0)
conn.execute("CREATE TABLE IF NOT EXISTS runs (id INTEGER PRIMARY KEY AUTOINCREMENT, city TEXT, trigger TEXT)")
conn.execute("INSERT INTO runs (city, trigger) VALUES (?, ?)", (payload["args"]["city"], payload["context"]["trigger"]))
conn.commit()
count = conn.execute("SELECT COUNT(*) FROM runs").fetchone()[0]
conn.close()

print("debug: inserted row into sqlite", file=sys.stderr)
print(json.dumps({
    "notify": True,
    "mode": "direct",
    "priority": "casual",
    "channel": "default",
    "message": f"{payload['args']['city']} rain check #{count}",
    "data": {"count": count, "threshold": payload["args"]["threshold"]},
    "memory_note": {"content": "12/4の東京は夕方から雨予報", "ttl_hours": 24},
    "next_run": {"after": "3h42m"},
    "emit_events": [{"name": "weather.rain_expected", "payload": {"prob": 70}}],
}))
`
	jobDir := writeJobScript(t, cfg, "weather_alert", "script.py", script)

	job := JobMeta{
		ID:             "weather_alert",
		Name:           "朝の傘アラート",
		Status:         JobStatusActive,
		Stores:         []StoreAccess{{Name: "weather_log", Mode: StoreModeRW}},
		TimeoutSeconds: 30,
		Args: map[string]any{
			"city":      "Tokyo",
			"threshold": 50,
		},
	}

	res, err := RunScript(context.Background(), cfg, job, RunScriptInput{
		Trigger: "schedule",
	})
	if err != nil {
		t.Fatalf("RunScript() error = %v, stderr = %s", err, res.Stderr)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, want 0", res.ExitCode)
	}
	if res.Output == nil {
		t.Fatalf("Output is nil")
	}
	if !res.Output.Notify || res.Output.Mode != "direct" || res.Output.Priority != "casual" {
		t.Errorf("unexpected output: %+v", res.Output)
	}
	if res.Output.Message != "Tokyo rain check #1" {
		t.Errorf("Message = %q, want %q", res.Output.Message, "Tokyo rain check #1")
	}
	if res.Output.MemoryNote == nil || res.Output.MemoryNote.TTLHours != 24 {
		t.Errorf("MemoryNote = %+v", res.Output.MemoryNote)
	}
	if res.Output.NextRun == nil || res.Output.NextRun.After != "3h42m" {
		t.Errorf("NextRun = %+v", res.Output.NextRun)
	}
	if len(res.Output.EmitEvents) != 1 || res.Output.EmitEvents[0].Name != "weather.rain_expected" {
		t.Errorf("EmitEvents = %+v", res.Output.EmitEvents)
	}
	if !strings.Contains(res.Stderr, "debug: inserted row into sqlite") {
		t.Errorf("Stderr = %q, expected debug log", res.Stderr)
	}

	// Verify production named store data.db persisted the row.
	storeDBPath := filepath.Join(cfg.StoresDir(), "weather_log", "data.db")
	sqlDB, err := sql.Open("sqlite", storeDBPath)
	if err != nil {
		t.Fatalf("open store data.db: %v", err)
	}
	defer sqlDB.Close()

	var count int
	if err := sqlDB.QueryRow("SELECT COUNT(*) FROM runs WHERE city = 'Tokyo'").Scan(&count); err != nil {
		t.Fatalf("query store data.db: %v", err)
	}
	if count != 1 {
		t.Errorf("store data.db count = %d, want 1", count)
	}

	// Verify last_run.log was created.
	logBytes, err := os.ReadFile(filepath.Join(jobDir, "last_run.log"))
	if err != nil {
		t.Fatalf("read last_run.log: %v", err)
	}
	if !strings.Contains(string(logBytes), "debug: inserted row into sqlite") {
		t.Errorf("last_run.log missing stderr: %s", string(logBytes))
	}
}

func TestRunScriptErrorExit(t *testing.T) {
	cfg := setupTestEnv(t)

	script := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import sys
print("something went terribly wrong", file=sys.stderr)
sys.exit(2)
`
	writeJobScript(t, cfg, "failing_job", "script.py", script)

	job := JobMeta{
		ID:             "failing_job",
		Status:         JobStatusActive,
		TimeoutSeconds: 30,
	}

	res, err := RunScript(context.Background(), cfg, job, RunScriptInput{Trigger: "manual"})
	if !errors.Is(err, ErrScriptFailed) {
		t.Fatalf("err = %v, want ErrScriptFailed", err)
	}
	if res.ExitCode != 2 {
		t.Errorf("ExitCode = %d, want 2", res.ExitCode)
	}
	if res.Output != nil {
		t.Errorf("Output = %+v, want nil", res.Output)
	}
	if !strings.Contains(res.Stderr, "something went terribly wrong") {
		t.Errorf("Stderr = %q", res.Stderr)
	}
}

func TestRunScriptInvalidStdoutJSON(t *testing.T) {
	header := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
`
	for _, test := range []struct{ name, statement string }{
		{"invalid syntax", `print("not json output")`},
		{"null", `print("null")`},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := setupTestEnv(t)
			job := JobMeta{ID: "bad_json_job", Status: JobStatusActive, TimeoutSeconds: 30}
			writeJobScript(t, cfg, job.ID, "script.py", header+test.statement+"\n")
			res, err := RunScript(context.Background(), cfg, job, RunScriptInput{Trigger: "manual"})
			if !errors.Is(err, ErrInvalidScriptOutput) || res.Output != nil {
				t.Fatalf("err = %v, output = %v, want ErrInvalidScriptOutput and nil output (stdout=%q)", err, res.Output, res.Stdout)
			}
		})
	}
}

func TestRunScriptTimeout(t *testing.T) {
	cfg := setupTestEnv(t)

	script := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import time
time.sleep(30)
print('{"notify": false}')
`
	writeJobScript(t, cfg, "slow_job", "script.py", script)

	job := JobMeta{
		ID:             "slow_job",
		Status:         JobStatusActive,
		TimeoutSeconds: 1,
	}

	start := time.Now()
	res, err := RunScript(context.Background(), cfg, job, RunScriptInput{Trigger: "manual"})
	elapsed := time.Since(start)

	if !errors.Is(err, ErrScriptTimeout) {
		t.Fatalf("err = %v, want ErrScriptTimeout (stdout=%q stderr=%q)", err, res.Stdout, res.Stderr)
	}
	if !res.TimedOut {
		t.Errorf("TimedOut = false, want true")
	}
	if elapsed > 10*time.Second {
		t.Errorf("timeout took too long (%v); child process tree may not have been killed", elapsed)
	}
}

func TestRunScriptOutputLimit(t *testing.T) {
	cfg := setupTestEnv(t)
	cfg.Runner.MaxOutputBytes = 1024

	// Case 1: stdout exceeds limit -> ErrOutputLimitExceeded.
	bigStdoutScript := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import json
print(json.dumps({"notify": False, "message": "A" * 4096}))
`
	writeJobScript(t, cfg, "big_stdout", "script.py", bigStdoutScript)
	res, err := RunScript(context.Background(), cfg, JobMeta{ID: "big_stdout", TimeoutSeconds: 30}, RunScriptInput{Trigger: "manual"})
	if !errors.Is(err, ErrOutputLimitExceeded) {
		t.Fatalf("err = %v, want ErrOutputLimitExceeded", err)
	}
	if !res.StdoutTruncated || len(res.Stdout) != 1024 {
		t.Errorf("StdoutTruncated=%t len=%d, want true and 1024", res.StdoutTruncated, len(res.Stdout))
	}

	// Case 2: stderr exceeds limit, stdout is small valid JSON -> succeeds with StderrTruncated=true.
	bigStderrScript := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import json, sys
print("E" * 4096, file=sys.stderr)
print(json.dumps({"notify": False}))
`
	writeJobScript(t, cfg, "big_stderr", "script.py", bigStderrScript)
	res2, err := RunScript(context.Background(), cfg, JobMeta{ID: "big_stderr", TimeoutSeconds: 30}, RunScriptInput{Trigger: "manual"})
	if err != nil {
		t.Fatalf("big stderr RunScript() error = %v", err)
	}
	if !res2.StderrTruncated || len(res2.Stderr) != 1024 {
		t.Errorf("StderrTruncated=%t len=%d, want true and 1024", res2.StderrTruncated, len(res2.Stderr))
	}
	if res2.Output == nil || res2.Output.Notify {
		t.Errorf("unexpected Output: %+v", res2.Output)
	}
}

func TestRunScriptDryRunDBProtection(t *testing.T) {
	cfg := setupTestEnv(t)

	script := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import json
import sqlite3
import sys

payload = json.load(sys.stdin)
st = payload["context"]["stores"]["kv_store"]
db_path = st["path"]
conn = sqlite3.connect(db_path, timeout=5.0)
tables_before = [r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()]
conn.execute("CREATE TABLE IF NOT EXISTS kv (k TEXT PRIMARY KEY, v INTEGER)")
row = conn.execute("SELECT v FROM kv WHERE k = 'counter'").fetchone()
before = row[0] if row else 0
new_val = payload["args"]["set_to"]
conn.execute("INSERT OR REPLACE INTO kv (k, v) VALUES ('counter', ?)", (new_val,))
conn.commit()
after = conn.execute("SELECT v FROM kv WHERE k = 'counter'").fetchone()[0]
conn.close()

print(json.dumps({
    "notify": False,
    "data": {
        "before": before,
        "after": after,
        "exists": st["exists"],
        "had_table": "kv" in tables_before,
        "db_path": db_path,
        "dry_run": payload["context"]["dry_run"],
    },
}))
`
	writeJobScript(t, cfg, "db_job", "script.py", script)
	prodDBPath := filepath.Join(cfg.StoresDir(), "kv_store", "data.db")

	job := JobMeta{
		ID:             "db_job",
		Status:         JobStatusActive,
		Stores:         []StoreAccess{{Name: "kv_store", Mode: StoreModeRW}},
		TimeoutSeconds: 30,
		Args:           map[string]any{"set_to": 1},
	}

	// 1. Dry-run before production store exists should not create production data.db.
	res0, err := RunScript(context.Background(), cfg, job, RunScriptInput{
		Trigger: "manual",
		DryRun:  true,
	})
	if err != nil {
		t.Fatalf("initial dry_run error = %v, stderr = %s", err, res0.Stderr)
	}
	if _, err := os.Stat(prodDBPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prod data.db should not exist after dry_run, stat err = %v", err)
	}
	data0 := res0.Output.Data.(map[string]any)
	if data0["exists"] != false {
		t.Errorf("initial dry_run exists = %v, want false", data0["exists"])
	}

	// 2. Real run seeds production store with counter = 1.
	res1, err := RunScript(context.Background(), cfg, job, RunScriptInput{
		Trigger: "schedule",
		DryRun:  false,
	})
	if err != nil {
		t.Fatalf("real run error = %v, stderr = %s", err, res1.Stderr)
	}

	// 3. Dry-run receives schema-only clone (table exists, zero rows -> before=0) and mutates to 999 safely;
	// production DB must remain 1.
	res2, err := RunScript(context.Background(), cfg, job, RunScriptInput{
		Trigger:      "manual",
		DryRun:       true,
		ArgsOverride: map[string]any{"set_to": 999},
	})
	if err != nil {
		t.Fatalf("dry_run error = %v, stderr = %s", err, res2.Stderr)
	}
	data, ok := res2.Output.Data.(map[string]any)
	if !ok {
		t.Fatalf("unexpected data type: %T", res2.Output.Data)
	}
	if data["exists"] != true || data["had_table"] != true {
		t.Errorf("expected schema-only clone to preserve table kv: %+v", data)
	}
	if int(data["before"].(float64)) != 0 || int(data["after"].(float64)) != 999 {
		t.Errorf("dry_run data = %+v, want before=0 (schema-only, zero rows) and after=999", data)
	}
	if data["dry_run"] != true {
		t.Errorf("context.dry_run = %v, want true", data["dry_run"])
	}
	tmpDBPath := data["db_path"].(string)
	if tmpDBPath == prodDBPath {
		t.Errorf("dry_run passed production DB path %q directly", tmpDBPath)
	}
	if _, err := os.Stat(tmpDBPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temporary dry_run DB %q was not cleaned up (stat err=%v)", tmpDBPath, err)
	}

	// Verify production DB is completely untouched (counter == 1).
	sqlDB, err := sql.Open("sqlite", prodDBPath)
	if err != nil {
		t.Fatalf("open prod data.db: %v", err)
	}
	defer sqlDB.Close()

	var prodVal int
	if err := sqlDB.QueryRow("SELECT v FROM kv WHERE k = 'counter'").Scan(&prodVal); err != nil {
		t.Fatalf("query prod data.db: %v", err)
	}
	if prodVal != 1 {
		t.Errorf("production counter = %d, want 1 (dry_run polluted production DB!)", prodVal)
	}
}

func TestRunScriptProductionROSnapshotIsolation(t *testing.T) {
	cfg := setupTestEnv(t)
	job := JobMeta{
		ID:             "ro_reader",
		Stores:         []StoreAccess{{Name: "wal_store", Mode: StoreModeRO}},
		TimeoutSeconds: 30,
	}
	writeJobScript(t, cfg, job.ID, "script.py", `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import json
import sqlite3
import sys

payload = json.load(sys.stdin)
st = payload["context"]["stores"]["wal_store"]
conn = sqlite3.connect(st["path"], timeout=5.0)
before = conn.execute("SELECT value FROM counter").fetchone()[0]
conn.execute("UPDATE counter SET value = 999")
conn.commit()
after = conn.execute("SELECT value FROM counter").fetchone()[0]
conn.close()
print(json.dumps({"notify": False, "data": {"before": before, "after": after, "path": st["path"], "mode": st["mode"]}}))
`)
	prodPath := filepath.Join(cfg.StoresDir(), "wal_store", "data.db")
	if err := os.MkdirAll(filepath.Dir(prodPath), 0o755); err != nil {
		t.Fatal(err)
	}
	prod, err := sql.Open("sqlite", prodPath)
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	prod.SetMaxOpenConns(1)
	if _, err := prod.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
		CREATE TABLE counter (value INTEGER); INSERT INTO counter VALUES (41);`); err != nil {
		t.Fatal(err)
	}
	if wal, err := os.Stat(prodPath + "-wal"); err != nil || wal.Size() == 0 {
		t.Fatalf("expected a nonempty production WAL: %v", err)
	}

	res, err := RunScript(context.Background(), cfg, job, RunScriptInput{Trigger: "manual", DryRun: false})
	if err != nil {
		t.Fatalf("ro run failed: %v; stderr = %s", err, res.Stderr)
	}
	data, ok := res.Output.Data.(map[string]any)
	if !ok || data["before"] != float64(41) || data["after"] != float64(999) || data["mode"] != "ro" {
		t.Errorf("ro data = %v, want before=41, after=999, mode=ro", res.Output.Data)
	}
	if data["path"] == prodPath {
		t.Errorf("ro mount should never pass production DB path directly")
	}
	var value int
	if err := prod.QueryRow("SELECT value FROM counter").Scan(&value); err != nil || value != 41 {
		t.Errorf("production counter = %d, err = %v; want 41 (ro script must not mutate prod)", value, err)
	}
}

func TestRunScriptEnvIsolation(t *testing.T) {
	cfg := setupTestEnv(t)

	// Set parent process secrets that must NEVER leak into the job script.
	t.Setenv("DISCORD_BOT_TOKEN", "core-discord-secret")
	t.Setenv("LLM_API_KEY", "core-llm-secret")
	t.Setenv("WEBHOOK_TOKEN", "core-webhook-secret")
	t.Setenv("ARBITRARY_PARENT_SECRET", "must-not-leak")

	secretsContent := `
ALLOWED_API_KEY=allowed-secret-value
FORBIDDEN_API_KEY=forbidden-secret-value
`
	if err := os.WriteFile(cfg.Paths.JobSecretsFile, []byte(secretsContent), 0o600); err != nil {
		t.Fatalf("write job_secrets.env: %v", err)
	}

	script := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import json
import os

print(json.dumps({
    "notify": False,
    "data": dict(os.environ),
}))
`
	writeJobScript(t, cfg, "env_check", "script.py", script)

	job := JobMeta{
		ID:             "env_check",
		Status:         JobStatusActive,
		EnvKeys:        []string{"ALLOWED_API_KEY"},
		TimeoutSeconds: 30,
	}

	res, err := RunScript(context.Background(), cfg, job, RunScriptInput{Trigger: "manual"})
	if err != nil {
		t.Fatalf("RunScript() error = %v, stderr = %s", err, res.Stderr)
	}
	envMap, ok := res.Output.Data.(map[string]any)
	if !ok {
		t.Fatalf("unexpected data type %T", res.Output.Data)
	}

	// Must be present:
	if envMap["ALLOWED_API_KEY"] != "allowed-secret-value" {
		t.Errorf("ALLOWED_API_KEY = %v, want allowed-secret-value", envMap["ALLOWED_API_KEY"])
	}
	if envMap["JOB_ID"] != "env_check" {
		t.Errorf("JOB_ID = %v, want env_check", envMap["JOB_ID"])
	}
	if envMap["TZ"] != "Asia/Tokyo" {
		t.Errorf("TZ = %v, want Asia/Tokyo", envMap["TZ"])
	}
	if _, ok := envMap["UV_CACHE_DIR"]; !ok {
		t.Errorf("UV_CACHE_DIR missing")
	}
	if _, ok := envMap["HOME"]; !ok {
		t.Errorf("HOME missing")
	}

	// Must NOT be present:
	forbidden := []string{
		"DISCORD_BOT_TOKEN",
		"LLM_API_KEY",
		"WEBHOOK_TOKEN",
		"ARBITRARY_PARENT_SECRET",
		"FORBIDDEN_API_KEY",
		"JOB_DB_PATH", // legacy env var removed in favor of context.stores
	}
	for _, k := range forbidden {
		if v, exists := envMap[k]; exists {
			t.Errorf("forbidden env var %s leaked into job with value %v", k, v)
		}
	}

	// Attempting to request a reserved key in env_keys must fail.
	badJob := job
	badJob.EnvKeys = []string{"PATH"}
	if _, err := RunScript(context.Background(), cfg, badJob, RunScriptInput{Trigger: "manual"}); err == nil {
		t.Errorf("expected error when env_keys contains reserved variable PATH")
	}
}

func TestRunScriptDraftExecution(t *testing.T) {
	cfg := setupTestEnv(t)

	writeJobScript(t, cfg, "draft_job", "script.py", `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
print('{"notify": false, "message": "prod"}')
`)
	writeJobScript(t, cfg, "draft_job", "script.draft.py", `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
print('{"notify": false, "message": "draft"}')
`)

	job := JobMeta{ID: "draft_job", TimeoutSeconds: 30}
	res, err := RunScript(context.Background(), cfg, job, RunScriptInput{
		Trigger:  "manual",
		DryRun:   true,
		UseDraft: true,
	})
	if err != nil {
		t.Fatalf("draft RunScript() error = %v, stderr = %s", err, res.Stderr)
	}
	if res.Output == nil || res.Output.Message != "draft" {
		t.Errorf("Output = %+v, want message=draft", res.Output)
	}
}

func TestJobMetaRoundTripAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "weather_alert", "meta.json")

	now := time.Date(2026, 12, 4, 7, 0, 2, 0, time.UTC)
	meta := JobMeta{
		ID:          "weather_alert",
		Name:        "朝の傘アラート",
		Description: "毎朝天気をチェック",
		Status:      JobStatusActive,
		Triggers: []Trigger{
			{Type: "schedule", Expr: "0 7 * * *"},
			{Type: "event", Name: "home.left"},
		},
		Args:                   map[string]any{"city": "Tokyo"},
		Stores:                 []StoreAccess{{Name: "weather_log", Mode: StoreModeRW}},
		EnvKeys:                []string{"WEATHER_API_KEY"},
		TimeoutSeconds:         30,
		MaxConsecutiveFailures: 3,
		State: JobState{
			ConsecutiveFailures: 0,
			LastRunAt:           &now,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err := SaveJobMeta(path, meta); err != nil {
		t.Fatalf("SaveJobMeta: %v", err)
	}
	loaded, err := LoadJobMeta(path)
	if err != nil {
		t.Fatalf("LoadJobMeta: %v", err)
	}
	if loaded.ID != meta.ID || loaded.Name != meta.Name || len(loaded.Triggers) != 2 {
		t.Errorf("loaded meta mismatch: %+v", loaded)
	}

	if err := ValidateJobID("../escape"); err == nil {
		t.Errorf("expected error for path-traversal job id")
	}
}
