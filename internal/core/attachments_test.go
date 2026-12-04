package core

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"roboluked/internal/config"
	"roboluked/internal/db"
	"roboluked/internal/llm"
)

func setupAttachmentEngine(t *testing.T, nowFn func() time.Time) (*Engine, *config.Config) {
	t.Helper()
	root := t.TempDir()
	cfg := config.Default()
	cfg.Paths.DataDir = filepath.Join(root, "data")
	cfg.Paths.JobsDir = filepath.Join(root, "jobs")
	cfg.Paths.UVCacheDir = filepath.Join(root, "uv-cache")
	cfg.Paths.JobSecretsFile = filepath.Join(root, "data", "job_secrets.env")
	cfg.Attachments.MaxFileSizeBytes = 1024
	cfg.Attachments.TTLHours = 2
	cfg.Attachments.MaxCachedFiles = 3
	cfg.Attachments.ReadMaxChars = 20
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}

	coreDB, err := db.Open(context.Background(), cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = coreDB.Close() })

	eng, err := NewEngine(cfg, coreDB, WithClock(nowFn))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng, cfg
}

func TestAttachmentManagerCacheLifecycleAndReadText(t *testing.T) {
	ctx := context.Background()
	cur := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	eng, _ := setupAttachmentEngine(t, func() time.Time { return cur })
	am := eng.Attachments()

	// 1. Oversized file (declared or streamed) is rejected cleanly.
	_, err := am.SaveFromReader(ctx, "discord", "huge.txt", "text/plain", strings.NewReader("abc"), 2048)
	if !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("declared oversized err = %v, want ErrAttachmentTooLarge", err)
	}
	_, err = am.SaveFromReader(ctx, "discord", "stream_huge.txt", "text/plain", bytes.NewReader(bytes.Repeat([]byte("a"), 1025)), 100)
	if !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("streamed oversized err = %v, want ErrAttachmentTooLarge", err)
	}

	// 2. Save UTF-8 Japanese text with unsafe path filename -> sanitized and paginated safely.
	textData := "あいうえおかきくけこさしすせそたちつてとなにぬねの"
	rec1, err := am.SaveFromReader(ctx, "discord", "../../evil:name.txt", "text/plain", strings.NewReader(textData), int64(len(textData)))
	if err != nil {
		t.Fatalf("SaveFromReader text: %v", err)
	}
	if strings.Contains(rec1.LocalPath, "..") {
		t.Fatalf("unsafe LocalPath: %q", rec1.LocalPath)
	}

	// Read with requested maxChars > config cap (20) -> clamped to 20 runes.
	page1, err := am.ReadText(ctx, rec1.ID, 0, 100)
	if err != nil {
		t.Fatalf("ReadText page1: %v", err)
	}
	if page1.IsBinary || !page1.Truncated || page1.CharsRead != 20 || page1.NextOffset != 20 {
		t.Fatalf("unexpected page1: %+v", page1)
	}
	if page1.Content != "あいうえおかきくけこさしすせそたちつてと" {
		t.Fatalf("page1.Content = %q", page1.Content)
	}

	page2, err := am.ReadText(ctx, rec1.ID, page1.NextOffset, 20)
	if err != nil {
		t.Fatalf("ReadText page2: %v", err)
	}
	if page2.Truncated || page2.Content != "なにぬねの" {
		t.Fatalf("unexpected page2: %+v", page2)
	}

	// 3. Binary file (SQLite header with NUL bytes) is detected and never dumped as text.
	sqliteStub := append([]byte("SQLite format 3\x00"), make([]byte, 64)...)
	cur = cur.Add(time.Minute)
	recBin, err := am.SaveFromReader(ctx, "discord", "sample.db", "application/octet-stream", bytes.NewReader(sqliteStub), int64(len(sqliteStub)))
	if err != nil {
		t.Fatalf("SaveFromReader binary: %v", err)
	}
	binRes, err := am.ReadText(ctx, recBin.ID, 0, 100)
	if err != nil {
		t.Fatalf("ReadText binary: %v", err)
	}
	if !binRes.IsBinary || binRes.Content != "" || binRes.Hint == "" {
		t.Fatalf("expected binary rejection with hint, got %+v", binRes)
	}

	// 4. MaxCachedFiles=3 evicts oldest entry (rec1) when 4th file is added.
	cur = cur.Add(time.Minute)
	rec3, err := am.SaveFromReader(ctx, "discord", "c.txt", "text/plain", strings.NewReader("c"), 1)
	if err != nil {
		t.Fatalf("SaveFromReader c: %v", err)
	}
	cur = cur.Add(time.Minute)
	rec4, err := am.SaveFromReader(ctx, "discord", "d.txt", "text/plain", strings.NewReader("d"), 1)
	if err != nil {
		t.Fatalf("SaveFromReader d: %v", err)
	}

	if _, err := am.Get(ctx, rec1.ID); !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("expected oldest attachment %s evicted, got err=%v", rec1.ID, err)
	}
	if fileExists(rec1.LocalPath) {
		t.Fatalf("evicted file still exists on disk: %s", rec1.LocalPath)
	}
	active, err := am.ListActive(ctx)
	if err != nil {
		t.Fatalf("ListActive: %v", err)
	}
	if len(active) != 3 || active[0].ID != rec4.ID || active[1].ID != rec3.ID || active[2].ID != recBin.ID {
		t.Fatalf("unexpected active list: %+v", active)
	}

	// 5. TTL expiration (2 hours later) purges remaining files.
	cur = cur.Add(3 * time.Hour)
	if _, err := am.Get(ctx, rec4.ID); !errors.Is(err, ErrAttachmentExpired) {
		t.Fatalf("expected ErrAttachmentExpired, got %v", err)
	}
	if err := am.Cleanup(ctx); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if fileExists(recBin.LocalPath) || fileExists(rec3.LocalPath) || fileExists(rec4.LocalPath) {
		t.Fatalf("expired attachment files were not removed")
	}
}

func TestAttachmentToolsListAndRead(t *testing.T) {
	ctx := context.Background()
	cur := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	eng, _ := setupAttachmentEngine(t, func() time.Time { return cur })

	rec, err := eng.Attachments().SaveFromReader(ctx, "discord", "notes.md", "text/markdown", strings.NewReader("hello attachment"), 16)
	if err != nil {
		t.Fatalf("SaveFromReader: %v", err)
	}

	reg := NewStandardToolRegistry(eng, nil, DefaultFetchMaxChars)
	listOut, err := reg.Execute(ctx, "list_attachments", nil)
	if err != nil {
		t.Fatalf("list_attachments: %v", err)
	}
	items, ok := listOut["attachments"].([]map[string]any)
	if !ok || len(items) != 1 || items[0]["id"] != rec.ID {
		t.Fatalf("unexpected list_attachments output: %#v", listOut)
	}

	readOut, err := reg.Execute(ctx, "read_attachment", map[string]any{
		"attachment_id": rec.ID,
		"max_chars":     5,
	})
	if err != nil {
		t.Fatalf("read_attachment: %v", err)
	}
	if readOut["content"] != "hello" || readOut["truncated"] != true || readOut["next_offset"] != 5 {
		t.Fatalf("unexpected read_attachment output: %#v", readOut)
	}
}

func TestOneOffAttachmentJobDryRunIsolationApprovalAndFeedback(t *testing.T) {
	ctx := context.Background()
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	root := t.TempDir()
	cfg := config.Default()
	cfg.Paths.DataDir = filepath.Join(root, "data")
	cfg.Paths.JobsDir = filepath.Join(root, "jobs")
	cfg.Paths.UVCacheDir = filepath.Join(root, "uv-cache")
	cfg.Paths.JobSecretsFile = filepath.Join(root, "data", "job_secrets.env")
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	if err := os.WriteFile(cfg.Paths.JobSecretsFile, []byte("SECRET_KEY=super_secret_token_999\n"), 0o600); err != nil {
		t.Fatalf("write secrets: %v", err)
	}

	coreDB, err := db.Open(ctx, cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = coreDB.Close() })

	// Create a real SQLite file to upload as an attachment.
	sampleDBPath := filepath.Join(root, "sample.sqlite")
	sampleSQL, err := sql.Open("sqlite", sampleDBPath)
	if err != nil {
		t.Fatalf("open sample sqlite: %v", err)
	}
	if _, err := sampleSQL.Exec(`CREATE TABLE items (name TEXT, qty INTEGER); INSERT INTO items VALUES ('apple', 3), ('orange', 5);`); err != nil {
		t.Fatalf("seed sample sqlite: %v", err)
	}
	_ = sampleSQL.Close()
	sampleBytes, err := os.ReadFile(sampleDBPath)
	if err != nil {
		t.Fatalf("read sample sqlite: %v", err)
	}

	// Custom runner verifies RunScript's staging behavior for both dry_run and approved production run,
	// without requiring uv to be installed in offline CI environments.
	var (
		mu             sync.Mutex
		dryRunObserved []ScriptAttachment
		prodObserved   []ScriptAttachment
		prodRowCount   int
	)
	runner := func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
		tmpDir, err := os.MkdirTemp("", "test-stage-*")
		if err != nil {
			return RunScriptResult{}, err
		}
		defer removeDirWritable(tmpDir)

		staged, err := stageScriptAttachments(tmpDir, input.DryRun, input.Attachments)
		if err != nil {
			return RunScriptResult{}, err
		}
		mu.Lock()
		if input.DryRun {
			dryRunObserved = staged
			mu.Unlock()
			return RunScriptResult{
				Output: &ScriptOutput{Notify: false, Message: "dry_run ok"},
			}, nil
		}
		prodObserved = staged
		mu.Unlock()

		// Open the staged SQLite file read-only and read rows, mimicking a Python sqlite3 script.
		if len(staged) != 1 || !staged[0].Available || staged[0].Path == "" {
			return RunScriptResult{}, fmt.Errorf("expected 1 staged attachment, got %+v", staged)
		}
		roDB, err := sql.Open("sqlite", staged[0].Path)
		if err != nil {
			return RunScriptResult{}, err
		}
		defer roDB.Close()
		var cnt int
		if err := roDB.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&cnt); err != nil {
			return RunScriptResult{}, err
		}
		mu.Lock()
		prodRowCount = cnt
		mu.Unlock()

		return RunScriptResult{
			Output: &ScriptOutput{
				Notify:   true,
				Mode:     "agent",
				Priority: PriorityUrgent,
				Message:  "SQLite 読み込み完了",
				Data:     map[string]any{"table": "items", "count": cnt},
			},
		}, nil
	}

	eng, err := NewEngine(cfg, coreDB, WithClock(nowFn), WithScriptRunner(runner))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	sink := &attachmentTestSink{}
	eng.RegisterSink(sink)

	mockAgentLLM := &attachmentTestLLM{
		responses: []llm.GenerateResponse{
			{Text: `{"action":"reply","text":"itemsテーブルに2件入ってたよ！"}`},
		},
	}
	ag, err := NewAgent(eng, mockAgentLLM)
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	eng.SetAgent(ag)

	if err := eng.Start(ctx); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}
	defer eng.Stop()

	// Step 1: Cache the SQLite attachment.
	att, err := eng.Attachments().SaveFromReader(ctx, "discord", "sample.sqlite", "application/x-sqlite3", bytes.NewReader(sampleBytes), int64(len(sampleBytes)))
	if err != nil {
		t.Fatalf("SaveFromReader: %v", err)
	}

	// Step 2: Save draft one-off job requesting that attachment and on_approve trigger.
	script := "# secret test: super_secret_token_999\nimport json, sqlite3, sys\nprint(json.dumps({'notify': True}))\n"
	_, _, err = eng.Jobs().SaveDraftPatch("inspect_sqlite", map[string]any{
		"name":           "SQLite解析",
		"description":    "添付されたSQLiteを読み取る",
		"attachment_ids": []string{att.ID},
		"triggers":       []map[string]any{{"type": "once", "on_approve": true}},
	}, &script, false)
	if err != nil {
		t.Fatalf("SaveDraftPatch: %v", err)
	}

	// Step 3: Dry-run MUST NOT stage or expose actual file path.
	if _, err := eng.DryRunJob(ctx, "inspect_sqlite", RunScriptInput{Trigger: "manual", UseDraft: true}); err != nil {
		t.Fatalf("DryRunJob: %v", err)
	}
	mu.Lock()
	if len(dryRunObserved) != 1 || dryRunObserved[0].Available || dryRunObserved[0].Path != "" || dryRunObserved[0].ID != att.ID {
		t.Fatalf("dry_run leaked attachment path or wrong metadata: %+v", dryRunObserved)
	}
	mu.Unlock()

	// Step 4: Request approval and verify change_summary includes attachment label + redacted script preview.
	approval, err := eng.RequestApproval(ctx, "inspect_sqlite", "sample.sqlite を1回だけ読み込みます", "{}")
	if err != nil {
		t.Fatalf("RequestApproval: %v", err)
	}
	cs := ExtractDraftChangeSummary(approval.PayloadJSON)
	if cs == nil {
		t.Fatalf("expected change_summary in approval payload")
	}
	if len(cs.AttachmentIDs) != 1 || cs.AttachmentIDs[0] != att.ID {
		t.Fatalf("cs.AttachmentIDs = %v, want [%s]", cs.AttachmentIDs, att.ID)
	}
	if !strings.Contains(strings.Join(cs.Changes, "\n"), "sample.sqlite") {
		t.Fatalf("expected filename in cs.Changes, got %v", cs.Changes)
	}
	if !strings.Contains(cs.ScriptPreview, "import json, sqlite3, sys") {
		t.Fatalf("expected script preview, got %q", cs.ScriptPreview)
	}
	if strings.Contains(cs.ScriptPreview, "super_secret_token_999") {
		t.Fatalf("secret leaked in ScriptPreview: %q", cs.ScriptPreview)
	}

	// Step 5: Advance clock by 2 hours before approval — on_approve must still execute immediately!
	clockMu.Lock()
	now = now.Add(2 * time.Hour)
	clockMu.Unlock()

	if _, err := eng.Approve(ctx, approval.RequestID, "discord:user-1"); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if err := eng.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	mu.Lock()
	if len(prodObserved) != 1 || !prodObserved[0].Available || prodRowCount != 2 {
		t.Fatalf("prod run unexpected state: observed=%+v rows=%d", prodObserved, prodRowCount)
	}
	mu.Unlock()

	// Verify Agent feedback notification was delivered.
	notes := sink.Notifications()
	if len(notes) != 1 || !strings.Contains(notes[0].Message, "itemsテーブルに2件") {
		t.Fatalf("unexpected notifications: %+v", notes)
	}

	// Verify once-only job directory was automatically deleted after successful execution,
	// while job_runs history remains in core.db.
	if _, err := eng.Jobs().GetJob("inspect_sqlite"); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("GetJob after once run: err = %v, want ErrJobNotFound (auto-deleted)", err)
	}
	runs, err := coreDB.ListJobRuns(ctx, "inspect_sqlite", 5)
	if err != nil || len(runs) != 1 || runs[0].ExitCode != 0 {
		t.Fatalf("expected job_runs history to remain after auto-delete, got runs=%+v err=%v", runs, err)
	}
}

func TestDraftScriptValidationAndDryRunStdinSample(t *testing.T) {
	ctx := context.Background()
	cur := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	root := t.TempDir()
	cfg := config.Default()
	cfg.Paths.DataDir = filepath.Join(root, "data")
	cfg.Paths.JobsDir = filepath.Join(root, "jobs")
	cfg.Paths.UVCacheDir = filepath.Join(root, "uv-cache")
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	coreDB, err := db.Open(ctx, cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = coreDB.Close() })

	var runnerNotify bool
	runner := func(_ context.Context, _ *config.Config, _ JobMeta, _ RunScriptInput) (RunScriptResult, error) {
		return RunScriptResult{
			Output: &ScriptOutput{Notify: runnerNotify, Message: "ran"},
		}, nil
	}
	eng, err := NewEngine(cfg, coreDB, WithClock(func() time.Time { return cur }), WithScriptRunner(runner))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	rec, err := eng.Attachments().SaveFromReader(ctx, "discord", "messages.db", "application/x-sqlite3", bytes.NewReader([]byte("SQLite format 3\x00")), 16)
	if err != nil {
		t.Fatalf("SaveFromReader: %v", err)
	}

	reg := NewStandardToolRegistry(eng, nil, DefaultFetchMaxChars)

	// 1. Rejects non-existent env var JOB_CONTEXT.
	_, err = reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "bad_env_job",
		"meta": map[string]any{
			"name":           "bad",
			"attachment_ids": []string{rec.ID},
			"triggers":       []map[string]any{{"type": "once", "on_approve": true}},
		},
		"script": "import os, json\nctx = json.loads(os.environ.get('JOB_CONTEXT', '{}'))\n",
	})
	if err == nil || !strings.Contains(err.Error(), "JOB_CONTEXT") || !strings.Contains(err.Error(), "sys.stdin") {
		t.Fatalf("expected JOB_CONTEXT validation error, got %v", err)
	}

	// 2. Rejects attachment job missing sys.stdin read.
	_, err = reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "missing_stdin_job",
		"meta": map[string]any{
			"name":           "bad",
			"attachment_ids": []string{rec.ID},
			"triggers":       []map[string]any{{"type": "once", "on_approve": true}},
		},
		"script": "import json\nprint(json.dumps({'notify': False}))\n",
	})
	if err == nil || !strings.Contains(err.Error(), "sys.stdin") {
		t.Fatalf("expected missing sys.stdin error, got %v", err)
	}

	// 3. Rejects attachment job missing dry_run handling.
	_, err = reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "missing_dryrun_job",
		"meta": map[string]any{
			"name":           "bad",
			"attachment_ids": []string{rec.ID},
			"triggers":       []map[string]any{{"type": "once", "on_approve": true}},
		},
		"script": "import json, sys\npayload = json.load(sys.stdin)\nprint(json.dumps({'notify': True}))\n",
	})
	if err == nil || !strings.Contains(err.Error(), "dry_run") {
		t.Fatalf("expected missing dry_run error, got %v", err)
	}

	// 4. Two-step save (script first, attachment_ids meta second) warns and blocks request_approval.
	if _, err := reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "two_step_bad",
		"script": "import json\nprint(json.dumps({'notify': False}))\n",
	}); err != nil {
		t.Fatalf("save_draft step1: %v", err)
	}
	step2Out, err := reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "two_step_bad",
		"meta": map[string]any{
			"name":           "two_step",
			"attachment_ids": []string{rec.ID},
			"triggers":       []map[string]any{{"type": "once", "on_approve": true}},
		},
	})
	if err != nil {
		t.Fatalf("save_draft step2: %v", err)
	}
	if _, hasWarn := step2Out["warnings"]; !hasWarn {
		t.Fatalf("expected warnings when adding attachment_ids to script without stdin: %#v", step2Out)
	}
	if _, err := reg.Execute(ctx, "request_approval", map[string]any{
		"job_id":  "two_step_bad",
		"summary": "should fail before sending button",
	}); err == nil || !strings.Contains(err.Error(), "sys.stdin") {
		t.Fatalf("expected request_approval to block invalid script, got %v", err)
	}

	// 5. Valid attachment script passes save_draft, dry_run returns stdin_input sample (without real path)
	// and warns if notify=true during dry_run.
	validScript := "import json, sys\npayload = json.load(sys.stdin)\nctx = payload.get('context', {})\nif ctx.get('dry_run'):\n    print(json.dumps({'notify': False}))\n"
	if _, err := reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "good_att_job",
		"meta": map[string]any{
			"name":           "good",
			"attachment_ids": []string{rec.ID},
			"triggers":       []map[string]any{{"type": "once", "on_approve": true}},
		},
		"script": validScript,
	}); err != nil {
		t.Fatalf("save_draft valid: %v", err)
	}

	runnerNotify = true
	dryOut, err := reg.Execute(ctx, "dry_run", map[string]any{"job_id": "good_att_job"})
	if err != nil {
		t.Fatalf("dry_run: %v", err)
	}
	if _, ok := dryOut["warnings"]; !ok {
		t.Fatalf("expected warning when attachment job dry_run returned notify=true: %#v", dryOut)
	}
	stdinVal, ok := dryOut["stdin_input"].(ScriptInput)
	if !ok {
		t.Fatalf("expected ScriptInput in dry_run response, got %T (%#v)", dryOut["stdin_input"], dryOut["stdin_input"])
	}
	if !stdinVal.Context.DryRun || len(stdinVal.Context.Attachments) != 1 {
		t.Fatalf("unexpected stdin_input.Context: %+v", stdinVal.Context)
	}
	firstAtt := stdinVal.Context.Attachments[0]
	if firstAtt.ID != rec.ID || firstAtt.Available || firstAtt.Path != "" || firstAtt.SourcePath != "" {
		t.Fatalf("dry_run stdin_input must not expose path and must have available=false: %+v", firstAtt)
	}

	// 6. Rejects script that reads context['attachments'] when meta.attachment_ids is empty.
	_, err = reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "missing_meta_att_ids",
		"meta": map[string]any{
			"name":     "forgot attachment_ids",
			"triggers": []map[string]any{{"type": "once", "on_approve": true}},
		},
		"script": "import json, sys\npayload = json.load(sys.stdin)\natts = payload.get('context', {}).get('attachments', [])\nprint(json.dumps({'notify': False}))\n",
	})
	if err == nil || !strings.Contains(err.Error(), "attachment_ids") {
		t.Fatalf("expected missing meta.attachment_ids error when script reads attachments, got %v", err)
	}

	// 7. Rejects meta.args carrying attachment_id / att_... when meta.attachment_ids is empty.
	_, err = reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "att_in_args",
		"meta": map[string]any{
			"name":     "wrong field",
			"args":     map[string]any{"attachment_id": rec.ID},
			"triggers": []map[string]any{{"type": "once", "on_approve": true}},
		},
		"script": validScript,
	})
	if err == nil || !strings.Contains(err.Error(), "meta.attachment_ids") {
		t.Fatalf("expected error when attachment_id is put in meta.args instead of meta.attachment_ids, got %v", err)
	}
}

type attachmentTestSink struct {
	mu    sync.Mutex
	notes []Notification
}

func (s *attachmentTestSink) Name() string { return "test-sink" }
func (s *attachmentTestSink) SendNotification(_ context.Context, n Notification) error {
	s.mu.Lock()
	s.notes = append(s.notes, n)
	s.mu.Unlock()
	return nil
}
func (s *attachmentTestSink) SendApprovalRequest(_ context.Context, _ ApprovalPrompt) error {
	return nil
}
func (s *attachmentTestSink) Notifications() []Notification {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Notification, len(s.notes))
	copy(out, s.notes)
	return out
}

type attachmentTestLLM struct {
	mu        sync.Mutex
	responses []llm.GenerateResponse
}

func (m *attachmentTestLLM) Generate(_ context.Context, _ llm.GenerateRequest) (llm.GenerateResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.responses) == 0 {
		return llm.GenerateResponse{Text: `{"action":"silent"}`}, nil
	}
	r := m.responses[0]
	m.responses = m.responses[1:]
	return r, nil
}
