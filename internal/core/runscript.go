package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"modernc.org/sqlite"

	"roboluked/internal/config"
)

var (
	ErrScriptTimeout       = errors.New("script execution timed out")
	ErrScriptFailed        = errors.New("script exited with non-zero status")
	ErrOutputLimitExceeded = errors.New("script stdout exceeded max_output_bytes")
	ErrInvalidScriptOutput = errors.New("script stdout is not valid JSON")
)

// ScriptAttachment describes an attachment exposed to a job script in stdin context.attachments.
// SourcePath is internal-only and is staged into a read-only copy ONLY when DryRun is false.
type ScriptAttachment struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	Path        string `json:"path,omitempty"`
	Available   bool   `json:"available"`
	SourcePath  string `json:"-"`
}

// RunScriptInput specifies invocation parameters for RunScript.
type RunScriptInput struct {
	Trigger      string
	EventName    string
	EventPayload any
	DryRun       bool
	UseDraft     bool
	ArgsOverride map[string]any
	Attachments  []ScriptAttachment
}

// ScriptInput is the JSON document passed to the script on stdin.
type ScriptInput struct {
	Args    map[string]any `json:"args"`
	Context ScriptContext  `json:"context"`
}

// ScriptContext is the "context" object passed to the script on stdin.
type ScriptContext struct {
	Trigger      string             `json:"trigger"`
	EventName    string             `json:"event_name"`
	EventPayload any                `json:"event_payload"`
	DryRun       bool               `json:"dry_run"`
	Attachments  []ScriptAttachment `json:"attachments,omitempty"`
}

// MemoryNote represents an optional TTL memory emitted by a job script.
type MemoryNote struct {
	Content  string `json:"content"`
	TTLHours int    `json:"ttl_hours,omitempty"`
}

// NextRunSpec represents an optional next_run scheduling instruction from a job script.
type NextRunSpec struct {
	After string `json:"after,omitempty"`
	At    string `json:"at,omitempty"`
}

// EmittedEvent represents an event emitted by a job script.
type EmittedEvent struct {
	Name    string         `json:"name"`
	Payload map[string]any `json:"payload,omitempty"`
}

// ScriptOutput matches the stdout JSON protocol defined in SPEC.md Section 7.
type ScriptOutput struct {
	Notify     bool           `json:"notify"`
	Mode       string         `json:"mode,omitempty"`
	Priority   string         `json:"priority,omitempty"`
	Channel    string         `json:"channel,omitempty"`
	Message    string         `json:"message,omitempty"`
	Data       any            `json:"data,omitempty"`
	MemoryNote *MemoryNote    `json:"memory_note,omitempty"`
	NextRun    *NextRunSpec   `json:"next_run,omitempty"`
	EmitEvents []EmittedEvent `json:"emit_events,omitempty"`
}

// RunScriptResult captures execution outcome, logs, timing, and parsed output.
type RunScriptResult struct {
	Output          *ScriptOutput
	Stdout          string
	Stderr          string
	ExitCode        int
	Duration        time.Duration
	TimedOut        bool
	StdoutTruncated bool
	StderrTruncated bool
}

// RunScript executes a job's Python script via `uv run` with strict environment variable
// whitelist isolation, timeout enforcement, output size capping, dry-run DB copy protection,
// and stdin/stdout JSON serialization.
func RunScript(ctx context.Context, cfg *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
	if cfg == nil {
		return RunScriptResult{}, errors.New("config must not be nil")
	}
	if err := ValidateJobID(job.ID); err != nil {
		return RunScriptResult{}, err
	}

	jobDir, err := filepath.Abs(filepath.Join(cfg.Paths.JobsDir, job.ID))
	if err != nil {
		return RunScriptResult{}, fmt.Errorf("resolve job dir: %w", err)
	}
	scriptPath := filepath.Join(jobDir, "script.py")
	if input.UseDraft {
		draftScriptPath := filepath.Join(jobDir, "script.draft.py")
		if fileExists(draftScriptPath) {
			scriptPath = draftScriptPath
		} else if !fileExists(scriptPath) {
			// Preserve explicit draft path in error when neither draft nor production script exists.
			scriptPath = draftScriptPath
		}
	}
	if _, err := os.Stat(scriptPath); err != nil {
		return RunScriptResult{}, fmt.Errorf("script %q unavailable: %w", scriptPath, err)
	}

	uvCacheDir, err := filepath.Abs(cfg.Paths.UVCacheDir)
	if err != nil {
		return RunScriptResult{}, fmt.Errorf("resolve uv_cache_dir: %w", err)
	}
	if err := os.MkdirAll(uvCacheDir, 0o755); err != nil {
		return RunScriptResult{}, fmt.Errorf("create uv_cache_dir %q: %w", uvCacheDir, err)
	}

	// Per-run isolated temp directory (for HOME, Windows TEMP, dry-run DB copy, and read-only attachment copies).
	runTmpDir, err := os.MkdirTemp("", "roboluked-run-*")
	if err != nil {
		return RunScriptResult{}, fmt.Errorf("create run temp dir: %w", err)
	}
	defer func() { removeDirWritable(runTmpDir) }()

	homeDir := filepath.Join(runTmpDir, "home")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return RunScriptResult{}, fmt.Errorf("create isolated home dir: %w", err)
	}

	var jobDBPath string
	if job.UseDB {
		prodDBPath := filepath.Join(jobDir, "data.db")
		if input.DryRun {
			tmpDBPath := filepath.Join(runTmpDir, "data.db")
			if err := snapshotSQLiteIfExists(ctx, prodDBPath, tmpDBPath); err != nil {
				return RunScriptResult{}, fmt.Errorf("prepare dry-run db copy: %w", err)
			}
			jobDBPath = tmpDBPath
		} else {
			jobDBPath = prodDBPath
		}
	}

	env, err := buildWhitelistedEnv(cfg, job, homeDir, runTmpDir, uvCacheDir, jobDBPath)
	if err != nil {
		return RunScriptResult{}, err
	}

	ctxAttachments, err := stageScriptAttachments(runTmpDir, input.DryRun, input.Attachments)
	if err != nil {
		return RunScriptResult{}, err
	}

	args := job.Args
	if input.ArgsOverride != nil {
		args = input.ArgsOverride
	}
	if args == nil {
		args = map[string]any{}
	}
	stdinPayload := ScriptInput{
		Args: args,
		Context: ScriptContext{
			Trigger:      input.Trigger,
			EventName:    input.EventName,
			EventPayload: input.EventPayload,
			DryRun:       input.DryRun,
			Attachments:  ctxAttachments,
		},
	}
	stdinBytes, err := json.Marshal(stdinPayload)
	if err != nil {
		return RunScriptResult{}, fmt.Errorf("marshal stdin payload: %w", err)
	}

	timeoutSec := job.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = cfg.Runner.DefaultTimeoutSeconds
	}
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	maxOutputBytes := cfg.Runner.MaxOutputBytes
	if maxOutputBytes <= 0 {
		maxOutputBytes = 1048576
	}
	stdoutBuf := newLimitedBuffer(maxOutputBytes)
	stderrBuf := newLimitedBuffer(maxOutputBytes)

	cmd := exec.CommandContext(runCtx, "uv", "run", "--no-project", "--quiet", scriptPath)
	cmd.Dir = jobDir
	if input.DryRun {
		cmd.Dir = runTmpDir
	}
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(stdinBytes)
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	start := time.Now()
	runErr := runProcess(cmd)
	duration := time.Since(start)

	res := RunScriptResult{
		Stdout:          stdoutBuf.String(),
		Stderr:          stderrBuf.String(),
		Duration:        duration,
		StdoutTruncated: stdoutBuf.truncated,
		StderrTruncated: stderrBuf.truncated,
	}

	if !input.DryRun {
		_ = writeLastRunLog(filepath.Join(jobDir, "last_run.log"), res)
	}

	if runErr != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			res.TimedOut = true
			res.ExitCode = -1
			return res, fmt.Errorf("%w after %ds", ErrScriptTimeout, timeoutSec)
		}
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, fmt.Errorf("%w (exit code %d)", ErrScriptFailed, res.ExitCode)
		}
		res.ExitCode = -1
		return res, fmt.Errorf("run script %q: %w", job.ID, runErr)
	}

	if res.StdoutTruncated {
		return res, fmt.Errorf("%w (%d bytes)", ErrOutputLimitExceeded, maxOutputBytes)
	}

	trimmed := bytes.TrimSpace(stdoutBuf.Bytes())
	if len(trimmed) == 0 {
		return res, fmt.Errorf("%w: empty stdout", ErrInvalidScriptOutput)
	}
	var out *ScriptOutput
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return res, fmt.Errorf("%w: %v", ErrInvalidScriptOutput, err)
	}
	if out == nil {
		return res, fmt.Errorf("%w: expected a JSON object, got null", ErrInvalidScriptOutput)
	}
	res.Output = out
	return res, nil
}

func buildWhitelistedEnv(cfg *config.Config, job JobMeta, homeDir, runTmpDir, uvCacheDir, jobDBPath string) ([]string, error) {
	tz := cfg.Timezone
	if strings.TrimSpace(tz) == "" {
		tz = "UTC"
	}

	// Strictly whitelist minimal runtime variables; never inherit os.Environ().
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"TZ=" + tz,
		"UV_CACHE_DIR=" + uvCacheDir,
		"HOME=" + homeDir,
		"JOB_ID=" + job.ID,
	}

	if runtime.GOOS == "windows" {
		// Windows requires isolated temp/profile dirs and SYSTEMROOT for uv & Python runtime.
		winTmpDir := filepath.Join(runTmpDir, "tmp")
		if err := os.MkdirAll(winTmpDir, 0o700); err != nil {
			return nil, fmt.Errorf("create isolated windows temp dir: %w", err)
		}
		env = append(env,
			"USERPROFILE="+homeDir,
			"TEMP="+winTmpDir,
			"TMP="+winTmpDir,
		)
		if sysRoot := os.Getenv("SYSTEMROOT"); sysRoot != "" {
			env = append(env, "SYSTEMROOT="+sysRoot)
		}
	}

	if job.UseDB && jobDBPath != "" {
		env = append(env, "JOB_DB_PATH="+jobDBPath)
	}

	if len(job.EnvKeys) > 0 {
		var secrets map[string]string
		if cfg.Paths.JobSecretsFile != "" {
			loaded, err := config.LoadJobSecrets(cfg.Paths.JobSecretsFile)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("load job secrets: %w", err)
			}
			secrets = loaded
		}
		seen := make(map[string]struct{}, len(job.EnvKeys))
		for _, key := range job.EnvKeys {
			key = strings.TrimSpace(key)
			if key == "" {
				continue
			}
			if _, reserved := reservedEnvKeys[strings.ToUpper(key)]; reserved {
				return nil, fmt.Errorf("job %q env_keys contains reserved variable %q", job.ID, key)
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			if val, ok := secrets[key]; ok {
				env = append(env, key+"="+val)
			}
		}
	}

	return env, nil
}

func snapshotSQLiteIfExists(ctx context.Context, srcPath, dstPath string) error {
	if _, err := os.Stat(srcPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	srcURI := url.URL{Scheme: "file", Path: filepath.ToSlash(srcPath), OmitHost: true, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	source, err := sql.Open("sqlite", srcURI.String())
	if err != nil {
		return err
	}
	defer source.Close()

	conn, err := source.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(driverConn any) error {
		backup, err := driverConn.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		}).NewBackup(dstPath)
		if err != nil {
			return err
		}
		_, err = backup.Step(-1)
		return errors.Join(err, backup.Finish())
	})
}

func writeLastRunLog(logPath string, res RunScriptResult) error {
	var b strings.Builder
	fmt.Fprintf(&b, "=== stdout (truncated=%t) ===\n%s\n", res.StdoutTruncated, res.Stdout)
	fmt.Fprintf(&b, "=== stderr (truncated=%t) ===\n%s\n", res.StderrTruncated, res.Stderr)
	return os.WriteFile(logPath, []byte(b.String()), 0o600)
}

func stageScriptAttachments(runTmpDir string, dryRun bool, attachments []ScriptAttachment) ([]ScriptAttachment, error) {
	if len(attachments) == 0 {
		return nil, nil
	}
	out := make([]ScriptAttachment, 0, len(attachments))
	if dryRun {
		// Unapproved dry_run NEVER stages or reveals real attachment file paths.
		for _, att := range attachments {
			out = append(out, ScriptAttachment{
				ID:          att.ID,
				Filename:    att.Filename,
				ContentType: att.ContentType,
				SizeBytes:   att.SizeBytes,
				Path:        "",
				Available:   false,
			})
		}
		return out, nil
	}

	attRoot := filepath.Join(runTmpDir, "attachments")
	for _, att := range attachments {
		if err := ValidateAttachmentID(att.ID); err != nil {
			return nil, fmt.Errorf("stage attachment %q: %w", att.ID, err)
		}
		if strings.TrimSpace(att.SourcePath) == "" {
			return nil, fmt.Errorf("stage attachment %q: source path unavailable", att.ID)
		}
		dstDir := filepath.Join(attRoot, att.ID)
		if err := os.MkdirAll(dstDir, 0o700); err != nil {
			return nil, fmt.Errorf("create attachment stage dir for %q: %w", att.ID, err)
		}
		dstPath := filepath.Join(dstDir, sanitizeAttachmentFilename(att.Filename))
		if err := copyTempAttachmentFile(att.SourcePath, dstPath); err != nil {
			return nil, fmt.Errorf("copy attachment %q: %w", att.ID, err)
		}
		out = append(out, ScriptAttachment{
			ID:          att.ID,
			Filename:    att.Filename,
			ContentType: att.ContentType,
			SizeBytes:   att.SizeBytes,
			Path:        dstPath,
			Available:   true,
		})
	}
	return out, nil
}

// copyTempAttachmentFile copies a cached attachment into the per-run disposable temp directory.
// Keeping the temp copy 0o600 prevents SQLite WAL-mode files from failing with readonly errors
// while the original cached file in data/attachments remains completely isolated and untouched.
func copyTempAttachmentFile(srcPath, dstPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(dstPath)
		return err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(dstPath)
		return err
	}
	return nil
}

func removeDirWritable(root string) {
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if info.IsDir() {
			_ = os.Chmod(p, 0o700)
		} else {
			_ = os.Chmod(p, 0o600)
		}
		return nil
	})
	_ = os.RemoveAll(root)
}

// limitedBuffer stores up to limit bytes and silently discards excess bytes so the child
// process never blocks on a full pipe buffer while protecting Core from OOM.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	return &limitedBuffer{limit: limit}
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	remaining := l.limit - l.buf.Len()
	if remaining <= 0 {
		if origLen > 0 {
			l.truncated = true
		}
		return origLen, nil
	}
	if origLen > remaining {
		_, _ = l.buf.Write(p[:remaining])
		l.truncated = true
		return origLen, nil
	}
	_, _ = l.buf.Write(p)
	return origLen, nil
}

func (l *limitedBuffer) Bytes() []byte {
	return l.buf.Bytes()
}

func (l *limitedBuffer) String() string {
	return l.buf.String()
}
