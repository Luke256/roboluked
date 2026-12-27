package dashboard

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"roboluked/internal/config"
	"roboluked/internal/core"
	"roboluked/internal/db"
)

func setupTestDashboard(t *testing.T) (*Server, *core.Engine, *db.DB, time.Time) {
	t.Helper()
	tmp := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	secretsPath := filepath.Join(tmp, "data", "job_secrets.env")
	if err := os.MkdirAll(filepath.Dir(secretsPath), 0o755); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}
	if err := os.WriteFile(secretsPath, []byte("SECRET_API_KEY=super_secret_token_999\n"), 0o600); err != nil {
		t.Fatalf("write job_secrets.env: %v", err)
	}

	cfg := config.Default()
	cfg.Timezone = "Asia/Tokyo"
	cfg.Paths.DataDir = filepath.Join(tmp, "data")
	cfg.Paths.JobsDir = filepath.Join(tmp, "jobs")
	cfg.Paths.ToolsDir = filepath.Join(tmp, "tools")
	cfg.Paths.UVCacheDir = filepath.Join(tmp, "uv-cache")
	cfg.Paths.JobSecretsFile = secretsPath
	cfg.Dashboard.Enabled = true
	cfg.Dashboard.ListenAddr = "127.0.0.1:8081"

	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("ensure dirs: %v", err)
	}

	coreDB, err := db.Open(context.Background(), cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = coreDB.Close() })

	mockRunner := func(_ context.Context, _ *config.Config, job core.JobMeta, _ core.RunScriptInput) (core.RunScriptResult, error) {
		return core.RunScriptResult{
			ExitCode: 0,
			Duration: 42 * time.Millisecond,
			Output: &core.ScriptOutput{
				Notify:   false,
				Priority: "casual",
				Message:  "ok from " + job.ID,
			},
		}, nil
	}

	eng, err := core.NewEngine(
		cfg,
		coreDB,
		core.WithClock(func() time.Time { return now }),
		core.WithScriptRunner(mockRunner),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}

	staticDir := filepath.Join(tmp, "web-dist")
	if err := os.MkdirAll(filepath.Join(staticDir, "assets"), 0o755); err != nil {
		t.Fatalf("mkdir static dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<!doctype html><title>roboluked Dashboard</title>"), 0o644); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staticDir, "assets", "app.js"), []byte("console.log('ok')"), 0o644); err != nil {
		t.Fatalf("write app.js: %v", err)
	}

	srv, err := NewServer(cfg.Dashboard.ListenAddr, staticDir, eng)
	if err != nil {
		t.Fatalf("new dashboard server: %v", err)
	}
	return srv, eng, coreDB, now
}

func doJSONReq(t *testing.T, handler http.Handler, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode request body: %v", err)
		}
	}
	req := httptest.NewRequest(method, target, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

func TestDashboardStaticAndHealth(t *testing.T) {
	srv, _, _, _ := setupTestDashboard(t)
	h := srv.Handler()

	rr := doJSONReq(t, h, http.MethodGet, "/healthz", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", rr.Code)
	}

	rr = doJSONReq(t, h, http.MethodGet, "/", nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "roboluked Dashboard") {
		t.Fatalf("index status=%d, body missing title", rr.Code)
	}

	rr = doJSONReq(t, h, http.MethodGet, "/traces/123", nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "roboluked Dashboard") {
		t.Fatalf("SPA fallback status=%d", rr.Code)
	}

	rr = doJSONReq(t, h, http.MethodGet, "/assets/app.js", nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "console.log('ok')") {
		t.Fatalf("asset status=%d", rr.Code)
	}
	if cc := rr.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("expected immutable cache-control for /assets/, got %q", cc)
	}

	rr = doJSONReq(t, h, http.MethodGet, "/api/unknown", nil)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown api status = %d, want 404", rr.Code)
	}

	// Missing staticDir still serves APIs and returns helpful 503 for HTML root.
	noUISrv, err := NewServer(":8081", filepath.Join(t.TempDir(), "missing"), srv.engine)
	if err != nil {
		t.Fatalf("NewServer missing static: %v", err)
	}
	if rr := doJSONReq(t, noUISrv.Handler(), http.MethodGet, "/", nil); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing static root status = %d, want 503", rr.Code)
	}
	if rr := doJSONReq(t, noUISrv.Handler(), http.MethodGet, "/healthz", nil); rr.Code != http.StatusOK {
		t.Fatalf("missing static healthz status = %d, want 200", rr.Code)
	}
}

func TestDashboardObservabilityAndRedaction(t *testing.T) {
	srv, eng, coreDB, now := setupTestDashboard(t)
	ctx := context.Background()
	h := srv.Handler()

	msgID, err := coreDB.InsertMessage(ctx, db.Message{
		Role:      "user",
		Source:    "discord",
		Channel:   "discord_main",
		Content:   "天気チェックして",
		CreatedAt: now.Add(-10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("InsertMessage: %v", err)
	}

	traceID, err := coreDB.InsertAgentTrace(ctx, db.AgentTrace{
		Mode:             "chat",
		TriggerMessageID: &msgID,
		Model:            "gemini-3.5-flash-lite -> gemini-4-hydrogen",
		SystemPrompt:     "sys prompt with super_secret_token_999",
		UserInput:        "天気チェックして super_secret_token_999",
		TurnInput:        "現在時刻: 2026-12-06T12:00:00+09:00\n\n## 直近のタイムライン (messages)\n- [12/06 11:50 traq user] テスト発言 super_secret_token_999\n\n## 今回の入力\n天気チェックして",
		StepsJSON:        `[{"step":1,"profile":"fast","model":"gemini-3.5-flash-lite","duration_ms":300,"tools":["web_search","stay_silent"],"tool_calls":[{"name":"web_search","args":{"q":"tokyo"}}],"tool_results":[{"name":"web_search","duration_ms":200,"result":{"key":"super_secret_token_999"}}]}]`,
		LLMCalls:         2,
		ToolCalls:        1,
		FinalAction:      "reply",
		FinalText:        "晴れです",
		PromptTokens:     200,
		OutputTokens:     40,
		ThoughtTokens:    20,
		CachedTokens:     100,
		TotalTokens:      260,
		DurationMS:       550,
		CreatedAt:        now.Add(-9 * time.Minute),
	})
	if err != nil {
		t.Fatalf("InsertAgentTrace: %v", err)
	}

	// Seed a job with a secret value inside script.py & last_run.log to verify redaction.
	if _, err := eng.Jobs().SaveJob(core.JobMeta{
		ID:          "weather_check",
		Name:        "Weather",
		Description: "Check weather",
		Status:      core.JobStatusActive,
		Triggers:    []core.Trigger{{Type: "schedule", Expr: "0 8 * * *"}},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	jDir, _ := eng.Jobs().JobDir("weather_check")
	_ = os.WriteFile(filepath.Join(jDir, "script.py"), []byte("# token=super_secret_token_999\nprint('{}')\n"), 0o600)
	_ = os.WriteFile(filepath.Join(jDir, "last_run.log"), []byte("leaked super_secret_token_999\n"), 0o600)

	// 1. Overview
	rr := doJSONReq(t, h, http.MethodGet, "/api/overview?window=24h", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("overview status = %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "super_secret_token_999") {
		t.Fatalf("overview leaked secret!")
	}
	var ov map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &ov); err != nil {
		t.Fatalf("unmarshal overview: %v", err)
	}
	tsSummary := ov["traces_summary"].(map[string]any)
	if int(tsSummary["total"].(float64)) != 1 {
		t.Fatalf("overview traces total = %v, want 1", tsSummary["total"])
	}

	// 2. Config exposes secret key name, never value.
	rr = doJSONReq(t, h, http.MethodGet, "/api/config", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("config status = %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "SECRET_API_KEY") || strings.Contains(rr.Body.String(), "super_secret_token_999") {
		t.Fatalf("config secret exposure mismatch: %s", rr.Body.String())
	}

	// 3. Traces list & detail
	rr = doJSONReq(t, h, http.MethodGet, "/api/traces?q=web_search", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("traces list status = %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "super_secret_token_999") {
		t.Fatalf("traces list leaked secret")
	}
	var trList map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &trList)
	if int(trList["count"].(float64)) != 1 {
		t.Fatalf("traces search count = %v, want 1", trList["count"])
	}

	rr = doJSONReq(t, h, http.MethodGet, "/api/traces/1", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("trace detail status = %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "super_secret_token_999") {
		t.Fatalf("trace detail leaked secret")
	}
	if !strings.Contains(rr.Body.String(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in trace detail")
	}
	var trDetail map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &trDetail); err != nil {
		t.Fatalf("unmarshal trace detail: %v", err)
	}
	if ti, _ := trDetail["turn_input"].(string); !strings.Contains(ti, "## 直近のタイムライン (messages)") || strings.Contains(ti, "super_secret_token_999") {
		t.Fatalf("expected redacted turn_input in trace detail, got %q", ti)
	}

	// 4. Timeline cross-links trigger_message_id -> trace_ids.
	rr = doJSONReq(t, h, http.MethodGet, "/api/timeline?source=discord", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("timeline status = %d: %s", rr.Code, rr.Body.String())
	}
	var tl struct {
		Messages []struct {
			ID       int64   `json:"id"`
			TraceIDs []int64 `json:"trace_ids"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &tl); err != nil {
		t.Fatalf("unmarshal timeline: %v", err)
	}
	if len(tl.Messages) != 1 || tl.Messages[0].ID != msgID || len(tl.Messages[0].TraceIDs) != 1 || tl.Messages[0].TraceIDs[0] != traceID {
		t.Fatalf("unexpected timeline trace link: %+v", tl.Messages)
	}

	// 5. Job detail redacts script and last_run.log.
	rr = doJSONReq(t, h, http.MethodGet, "/api/jobs/weather_check", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("job detail status = %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "super_secret_token_999") {
		t.Fatalf("job detail leaked secret")
	}
}

func TestDashboardManagementMutations(t *testing.T) {
	srv, eng, coreDB, _ := setupTestDashboard(t)
	ctx := context.Background()
	h := srv.Handler()

	// Seed job.
	if _, err := eng.Jobs().SaveJob(core.JobMeta{
		ID:       "heartbeat",
		Name:     "Heartbeat",
		Status:   core.JobStatusActive,
		Triggers: []core.Trigger{{Type: "schedule", Expr: "*/15 * * * *"}},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	// Pause -> Resume -> Run -> Delete job.
	if rr := doJSONReq(t, h, http.MethodPost, "/api/jobs/heartbeat/pause", nil); rr.Code != http.StatusOK {
		t.Fatalf("pause job status = %d: %s", rr.Code, rr.Body.String())
	}
	if m, _ := eng.Jobs().GetJob("heartbeat"); m.Status != core.JobStatusPaused {
		t.Fatalf("job status = %q, want paused", m.Status)
	}
	if rr := doJSONReq(t, h, http.MethodPost, "/api/jobs/heartbeat/resume", nil); rr.Code != http.StatusOK {
		t.Fatalf("resume job status = %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doJSONReq(t, h, http.MethodPost, "/api/jobs/heartbeat/run", nil); rr.Code != http.StatusOK {
		t.Fatalf("run job status = %d: %s", rr.Code, rr.Body.String())
	}

	// Verify job_runs recorded and searchable.
	if rr := doJSONReq(t, h, http.MethodGet, "/api/job-runs?job_id=heartbeat", nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"heartbeat"`) {
		t.Fatalf("job-runs status = %d: %s", rr.Code, rr.Body.String())
	}

	// Custom tool lifecycle: disable -> enable -> delete.
	if _, err := eng.CustomTools().SaveTool(core.ToolMeta{
		ID:          "sample_tool",
		Name:        "Sample",
		Description: "Test tool",
		Status:      core.ToolStatusActive,
	}); err != nil {
		t.Fatalf("SaveTool: %v", err)
	}
	if rr := doJSONReq(t, h, http.MethodPost, "/api/tools/sample_tool/disable", nil); rr.Code != http.StatusOK {
		t.Fatalf("disable tool status = %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doJSONReq(t, h, http.MethodPost, "/api/tools/sample_tool/enable", nil); rr.Code != http.StatusOK {
		t.Fatalf("enable tool status = %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doJSONReq(t, h, http.MethodGet, "/api/tools/sample_tool", nil); rr.Code != http.StatusOK {
		t.Fatalf("get tool status = %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doJSONReq(t, h, http.MethodDelete, "/api/tools/sample_tool", nil); rr.Code != http.StatusOK {
		t.Fatalf("delete tool status = %d: %s", rr.Code, rr.Body.String())
	}

	// Approval reject flow.
	if err := coreDB.CreateApproval(ctx, db.Approval{
		RequestID:   "req-1",
		JobID:       "heartbeat",
		Status:      db.ApprovalStatusPending,
		Summary:     "update heartbeat",
		PayloadJSON: `{"diff":"x"}`,
	}); err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	if rr := doJSONReq(t, h, http.MethodGet, "/api/approvals?status=pending", nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "req-1") {
		t.Fatalf("list approvals status = %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doJSONReq(t, h, http.MethodPost, "/api/approvals/req-1/reject", nil); rr.Code != http.StatusOK {
		t.Fatalf("reject approval status = %d: %s", rr.Code, rr.Body.String())
	}
	if a, _ := coreDB.GetApproval(ctx, "req-1"); a.Status != db.ApprovalStatusRejected {
		t.Fatalf("approval status = %q, want rejected", a.Status)
	}

	// Memories CRUD.
	rr := doJSONReq(t, h, http.MethodPost, "/api/memories", map[string]any{
		"category": "preference",
		"content":  "コーヒーはブラック派",
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create memory status = %d: %s", rr.Code, rr.Body.String())
	}
	var createdMem struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &createdMem)
	if createdMem.ID <= 0 {
		t.Fatalf("invalid created memory id: %+v", createdMem)
	}
	if rr := doJSONReq(t, h, http.MethodPut, "/api/memories/1", map[string]any{
		"content": "コーヒーは深煎りブラック派",
	}); rr.Code != http.StatusOK {
		t.Fatalf("update memory status = %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doJSONReq(t, h, http.MethodGet, "/api/memories?category=preference", nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "深煎り") {
		t.Fatalf("list memories status = %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doJSONReq(t, h, http.MethodDelete, "/api/memories/1", nil); rr.Code != http.StatusOK {
		t.Fatalf("delete memory status = %d: %s", rr.Code, rr.Body.String())
	}

	// Reminders Create -> List -> Cancel.
	rr = doJSONReq(t, h, http.MethodPost, "/api/reminders", map[string]any{
		"message":  "会議リマインド",
		"after":    "30m",
		"priority": "urgent",
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create reminder status = %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doJSONReq(t, h, http.MethodGet, "/api/reminders?status=pending", nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "会議リマインド") {
		t.Fatalf("list reminders status = %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doJSONReq(t, h, http.MethodPost, "/api/reminders/1/cancel", nil); rr.Code != http.StatusOK {
		t.Fatalf("cancel reminder status = %d: %s", rr.Code, rr.Body.String())
	}

	// Delete job last.
	if rr := doJSONReq(t, h, http.MethodDelete, "/api/jobs/heartbeat", nil); rr.Code != http.StatusOK {
		t.Fatalf("delete job status = %d: %s", rr.Code, rr.Body.String())
	}
}

func TestDashboardCrossOriginProtection(t *testing.T) {
	srv, eng, _, _ := setupTestDashboard(t)
	h := srv.Handler()

	if _, err := eng.Jobs().SaveJob(core.JobMeta{
		ID:       "csrf_target",
		Name:     "CSRF Target",
		Status:   core.JobStatusActive,
		Triggers: []core.Trigger{{Type: "schedule", Expr: "*/15 * * * *"}},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	// Cross-site POST via Sec-Fetch-Site is rejected with 403 JSON and does not mutate state.
	req := httptest.NewRequest(http.MethodPost, "http://pi.tailnet.ts.net:8081/api/jobs/csrf_target/pause", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://evil.example")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST status = %d, want 403: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Header().Get("Content-Type"), "application/json") || !strings.Contains(rr.Body.String(), "cross-origin request rejected") {
		t.Fatalf("unexpected 403 response: ct=%q body=%s", rr.Header().Get("Content-Type"), rr.Body.String())
	}
	if m, _ := eng.Jobs().GetJob("csrf_target"); m.Status != core.JobStatusActive {
		t.Fatalf("job status changed to %q despite CSRF rejection", m.Status)
	}

	// Cross-origin DELETE without Sec-Fetch-Site (Origin != Host fallback) is also rejected.
	req = httptest.NewRequest(http.MethodDelete, "http://100.64.0.1:8081/api/jobs/csrf_target", nil)
	req.Header.Set("Origin", "https://evil.example")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("cross-origin DELETE status = %d, want 403: %s", rr.Code, rr.Body.String())
	}

	// Safe GET navigation from another site (e.g. clicking link from Discord/traQ) remains allowed.
	req = httptest.NewRequest(http.MethodGet, "http://pi.tailnet.ts.net:8081/", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("cross-site GET / status = %d, want 200", rr.Code)
	}

	// Same-origin POST via Sec-Fetch-Site succeeds.
	req = httptest.NewRequest(http.MethodPost, "http://pi.tailnet.ts.net:8081/api/jobs/csrf_target/pause", nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Origin", "http://pi.tailnet.ts.net:8081")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("same-origin POST status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
	if m, _ := eng.Jobs().GetJob("csrf_target"); m.Status != core.JobStatusPaused {
		t.Fatalf("job status = %q, want paused", m.Status)
	}

	// Same-origin POST without Sec-Fetch-Site (matching Origin and Host) succeeds.
	req = httptest.NewRequest(http.MethodPost, "http://100.64.0.1:8081/api/jobs/csrf_target/resume", nil)
	req.Header.Set("Origin", "http://100.64.0.1:8081")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("matching Origin POST status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
}

func TestDashboardMemoriesPurgeOnActiveRead(t *testing.T) {
	srv, _, coreDB, now := setupTestDashboard(t)
	ctx := context.Background()
	h := srv.Handler()

	past := now.Add(-2 * time.Hour)
	future := now.Add(24 * time.Hour)
	if _, err := coreDB.InsertMemory(ctx, db.Memory{
		Category:  "job_note",
		Content:   "expired note",
		ExpiresAt: &past,
		CreatedAt: now.Add(-3 * time.Hour),
	}); err != nil {
		t.Fatalf("InsertMemory expired: %v", err)
	}
	if _, err := coreDB.InsertMemory(ctx, db.Memory{
		Category:  "fact",
		Content:   "active fact",
		ExpiresAt: &future,
		CreatedAt: now.Add(-1 * time.Hour),
	}); err != nil {
		t.Fatalf("InsertMemory active: %v", err)
	}

	// include_expired=true returns both without purging.
	rr := doJSONReq(t, h, http.MethodGet, "/api/memories?include_expired=true", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET include_expired=true status = %d: %s", rr.Code, rr.Body.String())
	}
	var withExp struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &withExp); err != nil {
		t.Fatalf("decode include_expired=true: %v", err)
	}
	if withExp.Count != 2 {
		t.Fatalf("include_expired=true count = %d, want 2", withExp.Count)
	}

	// Normal read (include_expired omitted) purges expired rows and returns only active memories.
	rr = doJSONReq(t, h, http.MethodGet, "/api/memories", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/memories status = %d: %s", rr.Code, rr.Body.String())
	}
	var activeOnly struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &activeOnly); err != nil {
		t.Fatalf("decode /api/memories: %v", err)
	}
	if activeOnly.Count != 1 {
		t.Fatalf("GET /api/memories count = %d, want 1", activeOnly.Count)
	}

	// Confirm the expired row was physically deleted from SQLite.
	remaining, err := coreDB.ListMemories(ctx, true, now)
	if err != nil {
		t.Fatalf("ListMemories: %v", err)
	}
	if len(remaining) != 1 || remaining[0].Content != "active fact" {
		t.Fatalf("remaining rows = %+v, want only active fact", remaining)
	}
}

func TestDashboardStoresEndpoints(t *testing.T) {
	srv, eng, _, _ := setupTestDashboard(t)
	ctx := context.Background()
	h := srv.Handler()

	// Seed a named store with a table and rows (including a secret value to verify redaction).
	dbPath, err := eng.Stores().EnsureStore(ctx, "reading_log")
	if err != nil {
		t.Fatalf("EnsureStore: %v", err)
	}
	sdb, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open store db: %v", err)
	}
	if _, err := sdb.Exec(`
		CREATE TABLE books (id INTEGER PRIMARY KEY, title TEXT NOT NULL, note TEXT);
		INSERT INTO books (title, note) VALUES ('Go言語プログラミング', 'token=super_secret_token_999');
		INSERT INTO books (title, note) VALUES ('SQLite詳解', '良書');
	`); err != nil {
		_ = sdb.Close()
		t.Fatalf("seed store db: %v", err)
	}
	_ = sdb.Close()

	// Reference store from a job.
	if _, err := eng.Jobs().SaveJob(core.JobMeta{
		ID:       "book_digest",
		Name:     "読書まとめ",
		Status:   core.JobStatusActive,
		Triggers: []core.Trigger{{Type: "schedule", Expr: "0 21 * * 0"}},
		Stores:   []core.StoreAccess{{Name: "reading_log", Mode: core.StoreModeRO}},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	// 1. Update description.
	if rr := doJSONReq(t, h, http.MethodPut, "/api/stores/reading_log", map[string]any{
		"description": "読書ログ管理",
	}); rr.Code != http.StatusOK {
		t.Fatalf("PUT /api/stores/reading_log status = %d: %s", rr.Code, rr.Body.String())
	}

	// 2. List stores.
	rr := doJSONReq(t, h, http.MethodGet, "/api/stores", nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"reading_log"`) || !strings.Contains(rr.Body.String(), "読書ログ管理") {
		t.Fatalf("GET /api/stores status = %d: %s", rr.Code, rr.Body.String())
	}

	// 3. Get store detail.
	rr = doJSONReq(t, h, http.MethodGet, "/api/stores/reading_log", nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"book_digest"`) || !strings.Contains(rr.Body.String(), `"books"`) {
		t.Fatalf("GET /api/stores/reading_log status = %d: %s", rr.Code, rr.Body.String())
	}

	// 4. Preview table rows with pagination and secret redaction.
	rr = doJSONReq(t, h, http.MethodGet, "/api/stores/reading_log/tables/books?limit=1&offset=0", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET table preview status = %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "super_secret_token_999") {
		t.Fatalf("table preview leaked secret: %s", rr.Body.String())
	}
	var preview struct {
		RowCount  int   `json:"row_count"`
		TotalRows int64 `json:"total_rows"`
		HasMore   bool  `json:"has_more"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &preview); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if preview.RowCount != 1 || preview.TotalRows != 2 || !preview.HasMore {
		t.Fatalf("unexpected preview pagination: %+v", preview)
	}

	// 5. DELETE without force fails with 409 while referenced; with force=true succeeds.
	if rr := doJSONReq(t, h, http.MethodDelete, "/api/stores/reading_log", nil); rr.Code != http.StatusConflict {
		t.Fatalf("DELETE referenced store status = %d, want 409: %s", rr.Code, rr.Body.String())
	}
	if rr := doJSONReq(t, h, http.MethodDelete, "/api/stores/reading_log?force=true", nil); rr.Code != http.StatusOK {
		t.Fatalf("DELETE force store status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
}

func TestDashboardDraftOnlyJobsToolsAndApprovalDiffs(t *testing.T) {
	srv, eng, coreDB, _ := setupTestDashboard(t)
	ctx := context.Background()
	h := srv.Handler()

	// Non-existent job returns 404 (not 500).
	if rr := doJSONReq(t, h, http.MethodGet, "/api/jobs/does_not_exist", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("missing job status = %d, want 404: %s", rr.Code, rr.Body.String())
	}

	// 1. Newly created draft-only job (no production meta.json yet).
	jobScript := "import json\n# secret=super_secret_token_999\nprint(json.dumps({'notify': False}))\n"
	if _, _, err := eng.Jobs().SaveDraftPatch("new_draft_job", map[string]any{
		"name":        "新規ジョブ",
		"description": "未承認の下書きジョブ",
		"triggers":    []map[string]any{{"type": "schedule", "expr": "0 9 * * *"}},
	}, &jobScript, false); err != nil {
		t.Fatalf("SaveDraftPatch job: %v", err)
	}

	// Appears in GET /api/jobs with has_meta=false.
	rr := doJSONReq(t, h, http.MethodGet, "/api/jobs", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/jobs status = %d: %s", rr.Code, rr.Body.String())
	}
	var jobsResp struct {
		Jobs []struct {
			ID       string `json:"id"`
			Status   string `json:"status"`
			HasMeta  bool   `json:"has_meta"`
			HasDraft bool   `json:"has_draft"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &jobsResp); err != nil {
		t.Fatalf("decode jobs: %v", err)
	}
	if len(jobsResp.Jobs) != 1 || jobsResp.Jobs[0].ID != "new_draft_job" || jobsResp.Jobs[0].HasMeta || !jobsResp.Jobs[0].HasDraft || jobsResp.Jobs[0].Status != "draft" {
		t.Fatalf("unexpected draft-only job list entry: %+v", jobsResp.Jobs)
	}

	// Viewable via GET /api/jobs/{id} with secrets redacted.
	rr = doJSONReq(t, h, http.MethodGet, "/api/jobs/new_draft_job", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/jobs/new_draft_job status = %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "super_secret_token_999") {
		t.Fatalf("draft job detail leaked secret")
	}
	var jobDetail struct {
		Snapshot struct {
			HasMeta        bool   `json:"has_meta"`
			HasDraftMeta   bool   `json:"has_draft_meta"`
			HasDraftScript bool   `json:"has_draft_script"`
			DraftScript    string `json:"draft_script"`
			Meta           struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"meta"`
		} `json:"snapshot"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &jobDetail); err != nil {
		t.Fatalf("decode draft job detail: %v", err)
	}
	if jobDetail.Snapshot.HasMeta || !jobDetail.Snapshot.HasDraftMeta || !jobDetail.Snapshot.HasDraftScript || jobDetail.Snapshot.Meta.Name != "新規ジョブ" {
		t.Fatalf("unexpected draft job snapshot: %+v", jobDetail.Snapshot)
	}

	// 2. Newly created draft-only custom tool (no production meta.json yet).
	toolScript := "import json\n# secret=super_secret_token_999\nprint(json.dumps({'ok': True}))\n"
	if _, _, err := eng.CustomTools().SaveDraftPatch("new_draft_tool", map[string]any{
		"name":        "新規ツール",
		"description": "未承認の下書きツール",
	}, &toolScript, false); err != nil {
		t.Fatalf("SaveDraftPatch tool: %v", err)
	}

	rr = doJSONReq(t, h, http.MethodGet, "/api/tools", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/tools status = %d: %s", rr.Code, rr.Body.String())
	}
	var toolsResp struct {
		Tools []struct {
			ID       string `json:"id"`
			Status   string `json:"status"`
			HasMeta  bool   `json:"has_meta"`
			HasDraft bool   `json:"has_draft"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &toolsResp); err != nil {
		t.Fatalf("decode tools: %v", err)
	}
	if len(toolsResp.Tools) != 1 || toolsResp.Tools[0].ID != "new_draft_tool" || toolsResp.Tools[0].HasMeta || !toolsResp.Tools[0].HasDraft {
		t.Fatalf("unexpected draft-only tool list entry: %+v", toolsResp.Tools)
	}

	rr = doJSONReq(t, h, http.MethodGet, "/api/tools/new_draft_tool", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/tools/new_draft_tool status = %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "super_secret_token_999") {
		t.Fatalf("draft tool detail leaked secret")
	}

	// 3. Overview counts include draft-only jobs and tools.
	rr = doJSONReq(t, h, http.MethodGet, "/api/overview?window=24h", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/overview status = %d: %s", rr.Code, rr.Body.String())
	}
	var ov struct {
		Counts struct {
			Jobs  map[string]int `json:"jobs"`
			Tools map[string]int `json:"tools"`
		} `json:"counts"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &ov); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if ov.Counts.Jobs["draft"] != 1 || ov.Counts.Tools["draft"] != 1 {
		t.Fatalf("overview draft counts mismatch: jobs=%+v tools=%+v", ov.Counts.Jobs, ov.Counts.Tools)
	}

	// 4. Create approval for new_draft_job -> diffs show status="added", redacted, and survive approval!
	reqCreate, err := eng.Jobs().CreateApprovalRequest(ctx, "new_draft_job", "新規作成リクエスト", "{}")
	if err != nil {
		t.Fatalf("CreateApprovalRequest create: %v", err)
	}
	rr = doJSONReq(t, h, http.MethodGet, "/api/approvals?status=pending", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/approvals status = %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "super_secret_token_999") {
		t.Fatalf("approvals endpoint leaked secret in diffs!")
	}
	var apResp struct {
		Approvals []struct {
			RequestID string                  `json:"request_id"`
			Status    string                  `json:"status"`
			Diffs     []core.ApprovalFileDiff `json:"diffs"`
		} `json:"approvals"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &apResp); err != nil {
		t.Fatalf("decode approvals: %v", err)
	}
	if len(apResp.Approvals) != 1 || len(apResp.Approvals[0].Diffs) != 2 {
		t.Fatalf("expected 2 file diffs for create approval, got: %+v", apResp.Approvals)
	}
	if apResp.Approvals[0].Diffs[0].Path != "meta.json" || apResp.Approvals[0].Diffs[0].Status != "added" {
		t.Fatalf("unexpected meta diff: %+v", apResp.Approvals[0].Diffs[0])
	}
	if apResp.Approvals[0].Diffs[1].Path != "script.py" || apResp.Approvals[0].Diffs[1].Status != "added" || !strings.Contains(apResp.Approvals[0].Diffs[1].NewText, "[REDACTED]") {
		t.Fatalf("unexpected script diff: %+v", apResp.Approvals[0].Diffs[1])
	}

	// Approve it, then create an update draft and verify modified diff has both old_text and new_text.
	if rr := doJSONReq(t, h, http.MethodPost, "/api/approvals/"+reqCreate.RequestID+"/approve", nil); rr.Code != http.StatusOK {
		t.Fatalf("approve create request status = %d: %s", rr.Code, rr.Body.String())
	}

	updatedScript := "import json\nprint(json.dumps({'notify': True, 'message': 'v2'}))\n"
	if _, _, err := eng.Jobs().SaveDraftPatch("new_draft_job", nil, &updatedScript, false); err != nil {
		t.Fatalf("SaveDraftPatch update: %v", err)
	}
	reqUpdate, err := eng.Jobs().CreateApprovalRequest(ctx, "new_draft_job", "v2更新", "{}")
	if err != nil {
		t.Fatalf("CreateApprovalRequest update: %v", err)
	}

	// Also insert a legacy pending approval (without embedded file_diffs) for new_draft_tool to verify live fallback.
	if err := coreDB.CreateApproval(ctx, db.Approval{
		RequestID:   "apr_legacy_tool",
		JobID:       core.ToolApprovalTarget("new_draft_tool"),
		Status:      db.ApprovalStatusPending,
		Summary:     "legacy tool approval",
		PayloadJSON: `{"legacy":true}`,
	}); err != nil {
		t.Fatalf("CreateApproval legacy: %v", err)
	}

	rr = doJSONReq(t, h, http.MethodGet, "/api/approvals?status=all", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/approvals all status = %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "super_secret_token_999") {
		t.Fatalf("approvals all leaked secret")
	}
	var allAp struct {
		Approvals []struct {
			RequestID string                  `json:"request_id"`
			Status    string                  `json:"status"`
			Diffs     []core.ApprovalFileDiff `json:"diffs"`
		} `json:"approvals"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &allAp); err != nil {
		t.Fatalf("decode all approvals: %v", err)
	}
	foundCreate, foundUpdate, foundLegacy := false, false, false
	for _, ap := range allAp.Approvals {
		switch ap.RequestID {
		case reqCreate.RequestID:
			foundCreate = true
			if ap.Status != "approved" || len(ap.Diffs) != 2 {
				t.Fatalf("approved create request lost diffs: %+v", ap)
			}
		case reqUpdate.RequestID:
			foundUpdate = true
			if len(ap.Diffs) != 1 || ap.Diffs[0].Path != "script.py" || ap.Diffs[0].Status != "modified" || ap.Diffs[0].OldText == "" || !strings.Contains(ap.Diffs[0].NewText, "v2") {
				t.Fatalf("unexpected update diff: %+v", ap.Diffs)
			}
		case "apr_legacy_tool":
			foundLegacy = true
			if len(ap.Diffs) != 2 || ap.Diffs[1].Path != "script.py" || !strings.Contains(ap.Diffs[1].NewText, "[REDACTED]") {
				t.Fatalf("unexpected legacy live fallback diff: %+v", ap.Diffs)
			}
		}
	}
	if !foundCreate || !foundUpdate || !foundLegacy {
		t.Fatalf("missing expected approvals: create=%t update=%t legacy=%t", foundCreate, foundUpdate, foundLegacy)
	}
}

type recordingSink struct {
	name          string
	notifications []core.Notification
	approvals     []core.ApprovalPrompt
}

func (s *recordingSink) Name() string { return s.name }
func (s *recordingSink) SendNotification(_ context.Context, n core.Notification) error {
	s.notifications = append(s.notifications, n)
	return nil
}
func (s *recordingSink) SendApprovalRequest(_ context.Context, req core.ApprovalPrompt) error {
	s.approvals = append(s.approvals, req)
	return nil
}

func TestDashboardApprovalResolutionDispatchesLogNotifications(t *testing.T) {
	srv, eng, _, _ := setupTestDashboard(t)
	h := srv.Handler()
	ctx := context.Background()

	eng.Config().Channels = map[string]config.ChannelConfig{
		"default":  {Frontend: "discord", ChannelID: "ch-default", Listen: true},
		"approval": {Frontend: "discord", ChannelID: "ch-approval", Listen: false},
	}
	eng.Config().Dispatcher.DefaultChannel = "default"
	eng.Config().Dispatcher.ApprovalChannel = "approval"

	sink := &recordingSink{name: "discord"}
	eng.RegisterSink(sink)

	// 1. Job approval -> dispatches approval log to approval channel.
	jobScript := "import json\nprint(json.dumps({'notify': False}))\n"
	if _, _, err := eng.Jobs().SaveDraftPatch("log_job", map[string]any{
		"name":        "ログ通知ジョブ",
		"description": "テスト",
	}, &jobScript, false); err != nil {
		t.Fatalf("SaveDraftPatch job: %v", err)
	}
	reqJob, err := eng.RequestApproval(ctx, "log_job", "ジョブ作成", "{}")
	if err != nil {
		t.Fatalf("RequestApproval job: %v", err)
	}
	if rr := doJSONReq(t, h, http.MethodPost, "/api/approvals/"+reqJob.RequestID+"/approve", nil); rr.Code != http.StatusOK {
		t.Fatalf("approve job status = %d: %s", rr.Code, rr.Body.String())
	}

	// 2. Tool approval -> dispatches tool approval log to approval channel.
	toolScript := "import json\nprint(json.dumps({'ok': True}))\n"
	if _, _, err := eng.CustomTools().SaveDraftPatch("log_tool", map[string]any{
		"name":        "ログ通知ツール",
		"description": "テスト",
	}, &toolScript, false); err != nil {
		t.Fatalf("SaveDraftPatch tool: %v", err)
	}
	reqTool, err := eng.RequestToolApproval(ctx, "log_tool", "ツール作成", "{}")
	if err != nil {
		t.Fatalf("RequestToolApproval tool: %v", err)
	}
	if rr := doJSONReq(t, h, http.MethodPost, "/api/approvals/"+reqTool.RequestID+"/approve", nil); rr.Code != http.StatusOK {
		t.Fatalf("approve tool status = %d: %s", rr.Code, rr.Body.String())
	}

	// 3. Tool rejection -> dispatches rejection log to approval channel.
	if _, _, err := eng.CustomTools().SaveDraftPatch("log_tool", map[string]any{
		"description": "却下予定の更新",
	}, nil, false); err != nil {
		t.Fatalf("SaveDraftPatch tool reject: %v", err)
	}
	reqReject, err := eng.RequestToolApproval(ctx, "log_tool", "却下テスト", "{}")
	if err != nil {
		t.Fatalf("RequestToolApproval reject: %v", err)
	}
	if rr := doJSONReq(t, h, http.MethodPost, "/api/approvals/"+reqReject.RequestID+"/reject", nil); rr.Code != http.StatusOK {
		t.Fatalf("reject tool status = %d: %s", rr.Code, rr.Body.String())
	}

	if len(sink.approvals) != 3 {
		t.Fatalf("approval request notifications = %d, want 3", len(sink.approvals))
	}
	if len(sink.notifications) != 3 {
		t.Fatalf("resolution log notifications = %d, want 3 (%+v)", len(sink.notifications), sink.notifications)
	}
	for i, n := range sink.notifications {
		if n.Channel != "approval" || n.TargetChannelID != "ch-approval" || n.Priority != core.PriorityUrgent {
			t.Errorf("notifications[%d] routing = %+v, want approval/ch-approval/urgent", i, n)
		}
	}
	if !strings.Contains(sink.notifications[0].Message, "承認完了") || !strings.Contains(sink.notifications[0].Message, "ジョブ `log_job` (ログ通知ジョブ)") {
		t.Errorf("unexpected job approve log: %q", sink.notifications[0].Message)
	}
	if !strings.Contains(sink.notifications[1].Message, "承認完了") || !strings.Contains(sink.notifications[1].Message, "ツール `log_tool` (ログ通知ツール)") {
		t.Errorf("unexpected tool approve log: %q", sink.notifications[1].Message)
	}
	if !strings.Contains(sink.notifications[2].Message, "却下完了") || !strings.Contains(sink.notifications[2].Message, "ツール `log_tool`") {
		t.Errorf("unexpected tool reject log: %q", sink.notifications[2].Message)
	}
}

func TestDashboardJobAllowedToolsAndDeleteConflict(t *testing.T) {
	srv, eng, _, _ := setupTestDashboard(t)
	h := srv.Handler()

	if _, err := eng.CustomTools().SaveTool(core.ToolMeta{
		ID:          "weather_tool",
		Name:        "天気ツール",
		Description: "天気取得",
		Status:      core.ToolStatusActive,
	}); err != nil {
		t.Fatalf("SaveTool: %v", err)
	}
	if _, err := eng.Jobs().SaveJob(core.JobMeta{
		ID:           "morning_job",
		Name:         "朝のジョブ",
		Status:       core.JobStatusActive,
		Triggers:     []core.Trigger{{Type: "schedule", Expr: "0 7 * * *"}},
		AllowedTools: []string{"weather_tool"},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	// GET /api/jobs exposes allowed_tools
	rr := doJSONReq(t, h, http.MethodGet, "/api/jobs", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/jobs = %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"allowed_tools":["weather_tool"]`) {
		t.Fatalf("expected allowed_tools in /api/jobs response: %s", rr.Body.String())
	}

	// GET /api/tools and GET /api/tools/weather_tool expose referenced_by_jobs
	rrTools := doJSONReq(t, h, http.MethodGet, "/api/tools", nil)
	if rrTools.Code != http.StatusOK || !strings.Contains(rrTools.Body.String(), `"referenced_by_jobs"`) {
		t.Fatalf("expected referenced_by_jobs in /api/tools: status=%d body=%s", rrTools.Code, rrTools.Body.String())
	}
	rrTool := doJSONReq(t, h, http.MethodGet, "/api/tools/weather_tool", nil)
	if rrTool.Code != http.StatusOK || !strings.Contains(rrTool.Body.String(), `"job_id":"morning_job"`) {
		t.Fatalf("expected job_id morning_job in /api/tools/weather_tool: status=%d body=%s", rrTool.Code, rrTool.Body.String())
	}

	// DELETE /api/tools/weather_tool returns 409 Conflict while referenced
	rrDel := doJSONReq(t, h, http.MethodDelete, "/api/tools/weather_tool", nil)
	if rrDel.Code != http.StatusConflict {
		t.Fatalf("DELETE referenced tool status = %d, want 409: %s", rrDel.Code, rrDel.Body.String())
	}

	// Delete referencing job, then DELETE tool succeeds
	if rrDelJob := doJSONReq(t, h, http.MethodDelete, "/api/jobs/morning_job", nil); rrDelJob.Code != http.StatusOK {
		t.Fatalf("DELETE job status = %d: %s", rrDelJob.Code, rrDelJob.Body.String())
	}
	if rrDel2 := doJSONReq(t, h, http.MethodDelete, "/api/tools/weather_tool", nil); rrDel2.Code != http.StatusOK {
		t.Fatalf("DELETE unreferenced tool status = %d: %s", rrDel2.Code, rrDel2.Body.String())
	}
}

func TestDashboardExposesAllowedEventsAndEventEndpoints(t *testing.T) {
	srv, eng, _, _ := setupTestDashboard(t)
	h := srv.Handler()

	if _, err := eng.CustomTools().SaveTool(core.ToolMeta{
		ID:            "signal_tool",
		Name:          "シグナルツール",
		Status:        core.ToolStatusActive,
		AllowedEvents: []string{core.CoreEventSendMessage},
	}); err != nil {
		t.Fatalf("SaveTool: %v", err)
	}
	if _, err := eng.Jobs().SaveJob(core.JobMeta{
		ID:            "signal_job",
		Name:          "シグナルジョブ",
		Status:        core.JobStatusActive,
		AllowedEvents: []string{core.CoreEventSendMessage},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	rrJobs := doJSONReq(t, h, http.MethodGet, "/api/jobs", nil)
	if rrJobs.Code != http.StatusOK || !strings.Contains(rrJobs.Body.String(), `"allowed_events":["core.send_message"]`) {
		t.Fatalf("expected allowed_events in /api/jobs: status=%d body=%s", rrJobs.Code, rrJobs.Body.String())
	}
	rrTools := doJSONReq(t, h, http.MethodGet, "/api/tools", nil)
	if rrTools.Code != http.StatusOK || !strings.Contains(rrTools.Body.String(), `"allowed_events":["core.send_message"]`) {
		t.Fatalf("expected allowed_events in /api/tools: status=%d body=%s", rrTools.Code, rrTools.Body.String())
	}
	rrCfg := doJSONReq(t, h, http.MethodGet, "/api/config", nil)
	if rrCfg.Code != http.StatusOK || !strings.Contains(rrCfg.Body.String(), `"core.send_message"`) {
		t.Fatalf("expected core.send_message in /api/config event_endpoints: status=%d body=%s", rrCfg.Code, rrCfg.Body.String())
	}
}
