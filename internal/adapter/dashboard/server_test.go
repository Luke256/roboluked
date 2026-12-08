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
