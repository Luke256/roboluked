package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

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
	ToolBridge   *ToolBridgeConfig
}

// ScriptInput is the JSON document passed to the script on stdin.
type ScriptInput struct {
	Args    map[string]any `json:"args"`
	Context ScriptContext  `json:"context"`
}

// ScriptContext is the "context" object passed to the script on stdin.
type ScriptContext struct {
	Trigger       string                      `json:"trigger"`
	EventName     string                      `json:"event_name"`
	EventPayload  any                         `json:"event_payload"`
	DryRun        bool                        `json:"dry_run"`
	Attachments   []ScriptAttachment          `json:"attachments,omitempty"`
	Stores        map[string]ScriptStoreMount `json:"stores,omitempty"`
	AllowedTools  []string                    `json:"allowed_tools,omitempty"`
	AllowedEvents []string                    `json:"allowed_events,omitempty"`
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

// AutoJobPrefetchSpec requests Core to execute a whitelisted read-only tool
// before launching an autonomous job's Agent and inject its output into the
// initial turn prompt, saving a full LLM round-trip on predictable initial reads.
type AutoJobPrefetchSpec struct {
	Tool string         `json:"tool"`
	Args map[string]any `json:"args,omitempty"`
}

// AutoJobAgentOptions customizes mode="agent" startup for an autonomous job.
type AutoJobAgentOptions struct {
	// EnableAuthoring pre-loads full job/custom-tool authoring rules and tools
	// from step 1 (e.g., scheduled implementation slots). When false (default),
	// authoring stays deferred until enable_authoring or read_job/read_tool runs.
	EnableAuthoring bool `json:"enable_authoring,omitempty"`
	// SkipRecentTimeline omits the default recent messages timeline sections when
	// the job already prefetches or queries its own message window (channelContext
	// for third-party/other-bot messages is still retained).
	SkipRecentTimeline bool `json:"skip_recent_timeline,omitempty"`
	// Prefetch lists whitelisted read-only tools to execute before step 1.
	Prefetch []AutoJobPrefetchSpec `json:"prefetch,omitempty"`
}

// ScriptOutput matches the stdout JSON protocol defined in SPEC.md Section 7.
type ScriptOutput struct {
	Notify       bool                 `json:"notify"`
	Mode         string               `json:"mode,omitempty"`
	Priority     string               `json:"priority,omitempty"`
	Channel      string               `json:"channel,omitempty"`
	Channels     []string             `json:"channels,omitempty"`
	Message      string               `json:"message,omitempty"`
	Data         any                  `json:"data,omitempty"`
	AgentOptions *AutoJobAgentOptions `json:"agent_options,omitempty"`
	MemoryNote   *MemoryNote          `json:"memory_note,omitempty"`
	NextRun      *NextRunSpec         `json:"next_run,omitempty"`
	EmitEvents   []EmittedEvent       `json:"emit_events,omitempty"`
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
	ToolCalls       []ToolCallTrace
	EmittedEvents   []EventEmitTrace
}

// RunToolInput specifies invocation parameters for RunToolScript.
type RunToolInput struct {
	Args        map[string]any
	DryRun      bool
	UseDraft    bool
	Attachments []ScriptAttachment
	ToolBridge  *ToolBridgeConfig
}

// ToolScriptContext is the "context" object passed to a custom tool script on stdin.
type ToolScriptContext struct {
	DryRun        bool                        `json:"dry_run"`
	Attachments   []ScriptAttachment          `json:"attachments,omitempty"`
	Stores        map[string]ScriptStoreMount `json:"stores,omitempty"`
	AllowedEvents []string                    `json:"allowed_events,omitempty"`
}

// ToolScriptInput is the JSON document passed to a custom tool script on stdin.
type ToolScriptInput struct {
	Args    map[string]any    `json:"args"`
	Context ToolScriptContext `json:"context"`
}

// RunToolResult captures a custom tool execution outcome, logs, timing, and parsed JSON output.
type RunToolResult struct {
	Output          map[string]any
	Stdout          string
	Stderr          string
	ExitCode        int
	Duration        time.Duration
	TimedOut        bool
	StdoutTruncated bool
	StderrTruncated bool
	EmittedEvents   []EventEmitTrace
}

type sandboxSpec struct {
	workDir     string
	scriptPath  string
	idEnvName   string
	idValue     string
	envKeys     []string
	stores      []StoreAccess
	timeoutSec  int
	dryRun      bool
	attachments []ScriptAttachment
	toolBridge  *ToolBridgeConfig
	buildStdin  func(stagedAtts []ScriptAttachment, stagedStores map[string]ScriptStoreMount) ([]byte, error)
}

type sandboxResult struct {
	stdoutBytes     []byte
	stdout          string
	stderr          string
	exitCode        int
	duration        time.Duration
	timedOut        bool
	stdoutTruncated bool
	stderrTruncated bool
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
	scriptPath := resolveScriptPath(jobDir, input.UseDraft)

	args := job.Args
	if input.ArgsOverride != nil {
		args = input.ArgsOverride
	}
	if args == nil {
		args = map[string]any{}
	}

	allowedTools, err := ValidateAllowedTools(job.AllowedTools)
	if err != nil {
		return RunScriptResult{}, err
	}
	allowedEvents, err := ValidateAllowedEvents(job.AllowedEvents)
	if err != nil {
		return RunScriptResult{}, err
	}

	sres, runErr := runPythonSandbox(ctx, cfg, sandboxSpec{
		workDir:     jobDir,
		scriptPath:  scriptPath,
		idEnvName:   "JOB_ID",
		idValue:     job.ID,
		envKeys:     job.EnvKeys,
		stores:      job.Stores,
		timeoutSec:  job.TimeoutSeconds,
		dryRun:      input.DryRun,
		attachments: input.Attachments,
		toolBridge:  input.ToolBridge,
		buildStdin: func(stagedAtts []ScriptAttachment, stagedStores map[string]ScriptStoreMount) ([]byte, error) {
			return json.Marshal(ScriptInput{
				Args: args,
				Context: ScriptContext{
					Trigger:       input.Trigger,
					EventName:     input.EventName,
					EventPayload:  input.EventPayload,
					DryRun:        input.DryRun,
					Attachments:   stagedAtts,
					Stores:        stagedStores,
					AllowedTools:  allowedTools,
					AllowedEvents: allowedEvents,
				},
			})
		},
	})
	res := RunScriptResult{
		Stdout:          sres.stdout,
		Stderr:          sres.stderr,
		ExitCode:        sres.exitCode,
		Duration:        sres.duration,
		TimedOut:        sres.timedOut,
		StdoutTruncated: sres.stdoutTruncated,
		StderrTruncated: sres.stderrTruncated,
	}
	if runErr != nil {
		return res, runErr
	}

	trimmed := bytes.TrimSpace(sres.stdoutBytes)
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

// RunToolScript executes a custom tool's Python script via the shared `uv run` sandbox.
// Unlike jobs, custom tools return any JSON object on stdout directly to the Agent.
func RunToolScript(ctx context.Context, cfg *config.Config, tool ToolMeta, input RunToolInput) (RunToolResult, error) {
	if cfg == nil {
		return RunToolResult{}, errors.New("config must not be nil")
	}
	if err := ValidateToolID(tool.ID); err != nil {
		return RunToolResult{}, err
	}

	toolDir, err := filepath.Abs(filepath.Join(cfg.ToolsDir(), tool.ID))
	if err != nil {
		return RunToolResult{}, fmt.Errorf("resolve tool dir: %w", err)
	}
	scriptPath := resolveScriptPath(toolDir, input.UseDraft)

	args := input.Args
	if args == nil {
		args = map[string]any{}
	}
	allowedEvents, err := ValidateAllowedEvents(tool.AllowedEvents)
	if err != nil {
		return RunToolResult{}, err
	}

	sres, runErr := runPythonSandbox(ctx, cfg, sandboxSpec{
		workDir:     toolDir,
		scriptPath:  scriptPath,
		idEnvName:   "TOOL_ID",
		idValue:     tool.ID,
		envKeys:     tool.EnvKeys,
		stores:      tool.Stores,
		timeoutSec:  tool.TimeoutSeconds,
		dryRun:      input.DryRun,
		attachments: input.Attachments,
		toolBridge:  input.ToolBridge,
		buildStdin: func(stagedAtts []ScriptAttachment, stagedStores map[string]ScriptStoreMount) ([]byte, error) {
			return json.Marshal(ToolScriptInput{
				Args: args,
				Context: ToolScriptContext{
					DryRun:        input.DryRun,
					Attachments:   stagedAtts,
					Stores:        stagedStores,
					AllowedEvents: allowedEvents,
				},
			})
		},
	})
	res := RunToolResult{
		Stdout:          sres.stdout,
		Stderr:          sres.stderr,
		ExitCode:        sres.exitCode,
		Duration:        sres.duration,
		TimedOut:        sres.timedOut,
		StdoutTruncated: sres.stdoutTruncated,
		StderrTruncated: sres.stderrTruncated,
	}
	if runErr != nil {
		return res, runErr
	}

	trimmed := bytes.TrimSpace(sres.stdoutBytes)
	if len(trimmed) == 0 {
		return res, fmt.Errorf("%w: empty stdout", ErrInvalidScriptOutput)
	}
	var out map[string]any
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return res, fmt.Errorf("%w: %v", ErrInvalidScriptOutput, err)
	}
	if out == nil {
		return res, fmt.Errorf("%w: expected a JSON object, got null", ErrInvalidScriptOutput)
	}
	res.Output = out
	return res, nil
}

func resolveScriptPath(dir string, useDraft bool) string {
	scriptPath := filepath.Join(dir, "script.py")
	if useDraft {
		draftScriptPath := filepath.Join(dir, "script.draft.py")
		if fileExists(draftScriptPath) {
			return draftScriptPath
		}
		if !fileExists(scriptPath) {
			return draftScriptPath
		}
	}
	return scriptPath
}

func runPythonSandbox(ctx context.Context, cfg *config.Config, spec sandboxSpec) (sandboxResult, error) {
	if _, err := os.Stat(spec.scriptPath); err != nil {
		return sandboxResult{}, fmt.Errorf("script %q unavailable: %w", spec.scriptPath, err)
	}

	uvCacheDir, err := filepath.Abs(cfg.Paths.UVCacheDir)
	if err != nil {
		return sandboxResult{}, fmt.Errorf("resolve uv_cache_dir: %w", err)
	}
	if err := os.MkdirAll(uvCacheDir, 0o755); err != nil {
		return sandboxResult{}, fmt.Errorf("create uv_cache_dir %q: %w", uvCacheDir, err)
	}

	// Per-run isolated temp directory (for HOME, Windows TEMP, dry-run DB copy, and read-only attachment copies).
	runTmpDir, err := os.MkdirTemp("", "roboluked-run-*")
	if err != nil {
		return sandboxResult{}, fmt.Errorf("create run temp dir: %w", err)
	}
	defer func() { removeDirWritable(runTmpDir) }()

	homeDir := filepath.Join(runTmpDir, "home")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return sandboxResult{}, fmt.Errorf("create isolated home dir: %w", err)
	}

	sdkDir, err := stagePythonSDK(runTmpDir)
	if err != nil {
		return sandboxResult{}, err
	}

	ctxStores, rwStoreDirs, err := stageScriptStores(ctx, cfg, runTmpDir, spec.dryRun, spec.stores)
	if err != nil {
		return sandboxResult{}, err
	}

	env, err := buildWhitelistedEnv(cfg, spec.idEnvName, spec.idValue, spec.envKeys, homeDir, runTmpDir, uvCacheDir, sdkDir, spec.toolBridge)
	if err != nil {
		return sandboxResult{}, err
	}

	ctxAttachments, err := stageScriptAttachments(runTmpDir, spec.dryRun, spec.attachments)
	if err != nil {
		return sandboxResult{}, err
	}

	stdinBytes, err := spec.buildStdin(ctxAttachments, ctxStores)
	if err != nil {
		return sandboxResult{}, fmt.Errorf("marshal stdin payload: %w", err)
	}

	timeoutSec := spec.timeoutSec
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

	creds := resolveSandboxCreds(cfg)
	if err := prepareSandboxExecution(creds, runTmpDir, uvCacheDir, spec.workDir, spec.scriptPath, rwStoreDirs); err != nil {
		return sandboxResult{}, fmt.Errorf("prepare sandbox: %w", err)
	}

	cmd := exec.CommandContext(runCtx, "uv", "run", "--no-project", "--quiet", spec.scriptPath)
	cmd.Dir = runTmpDir
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(stdinBytes)
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	start := time.Now()
	runErr := runProcess(cmd, creds)
	duration := time.Since(start)
	finalizeSandboxStoreOwnership(creds, rwStoreDirs)

	res := sandboxResult{
		stdoutBytes:     stdoutBuf.Bytes(),
		stdout:          stdoutBuf.String(),
		stderr:          stderrBuf.String(),
		duration:        duration,
		stdoutTruncated: stdoutBuf.truncated,
		stderrTruncated: stderrBuf.truncated,
	}

	if !spec.dryRun {
		_ = writeLastRunLog(filepath.Join(spec.workDir, "last_run.log"), RunScriptResult{
			Stdout:          res.stdout,
			Stderr:          res.stderr,
			StdoutTruncated: res.stdoutTruncated,
			StderrTruncated: res.stderrTruncated,
		})
	}

	if runErr != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			res.timedOut = true
			res.exitCode = -1
			return res, fmt.Errorf("%w after %ds", ErrScriptTimeout, timeoutSec)
		}
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			res.exitCode = exitErr.ExitCode()
			return res, fmt.Errorf("%w (exit code %d)", ErrScriptFailed, res.exitCode)
		}
		res.exitCode = -1
		return res, fmt.Errorf("run script %q: %w", spec.idValue, runErr)
	}

	if res.stdoutTruncated {
		return res, fmt.Errorf("%w (%d bytes)", ErrOutputLimitExceeded, maxOutputBytes)
	}
	return res, nil
}

func buildWhitelistedEnv(cfg *config.Config, idEnvName, idValue string, envKeys []string, homeDir, runTmpDir, uvCacheDir, sdkDir string, toolBridge *ToolBridgeConfig) ([]string, error) {
	tz := cfg.Timezone
	if strings.TrimSpace(tz) == "" {
		tz = "UTC"
	}

	// Strictly whitelist minimal runtime variables; never inherit os.Environ().
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"PYTHONPATH=" + sdkDir,
		"PYTHONUTF8=1",
		"PYTHONIOENCODING=utf-8",
		"UV_PYTHON_INSTALL_DIR=" + filepath.Join(uvCacheDir, "python"),
		"TZ=" + tz,
		"UV_CACHE_DIR=" + uvCacheDir,
		"HOME=" + homeDir,
		idEnvName + "=" + idValue,
	}
	if toolBridge != nil && strings.TrimSpace(toolBridge.URL) != "" && strings.TrimSpace(toolBridge.Token) != "" {
		env = append(env,
			"ROBOLUKE_TOOL_BRIDGE_URL="+toolBridge.URL,
			"ROBOLUKE_TOOL_BRIDGE_TOKEN="+toolBridge.Token,
		)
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

	if len(envKeys) > 0 {
		var secrets map[string]string
		if cfg.Paths.JobSecretsFile != "" {
			loaded, err := config.LoadJobSecrets(cfg.Paths.JobSecretsFile)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("load job secrets: %w", err)
			}
			secrets = loaded
		}
		seen := make(map[string]struct{}, len(envKeys))
		for _, key := range envKeys {
			key = strings.TrimSpace(key)
			if key == "" {
				continue
			}
			if _, reserved := reservedEnvKeys[strings.ToUpper(key)]; reserved {
				return nil, fmt.Errorf("%q env_keys contains reserved variable %q", idValue, key)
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

func stageScriptStores(ctx context.Context, cfg *config.Config, runTmpDir string, dryRun bool, stores []StoreAccess) (map[string]ScriptStoreMount, []string, error) {
	validated, err := ValidateStoreAccesses(stores)
	if err != nil {
		return nil, nil, err
	}
	if len(validated) == 0 {
		return nil, nil, nil
	}
	storesRoot, err := filepath.Abs(cfg.StoresDir())
	if err != nil {
		return nil, nil, fmt.Errorf("resolve stores_dir: %w", err)
	}

	tmpStoresRoot := filepath.Join(runTmpDir, "stores")
	mounts := make(map[string]ScriptStoreMount, len(validated))
	var rwStoreDirs []string

	for _, st := range validated {
		prodDir := filepath.Join(storesRoot, st.Name)
		prodDBPath := filepath.Join(prodDir, "data.db")

		switch {
		case dryRun:
			// Dry-run clones schema only (zero rows) so unapproved scripts can validate SQL
			// against real table definitions without reading or mutating production data.
			tmpDBPath := filepath.Join(tmpStoresRoot, st.Name+".db")
			if err := os.MkdirAll(tmpStoresRoot, 0o700); err != nil {
				return nil, nil, fmt.Errorf("create dry-run stores dir: %w", err)
			}
			exists, err := cloneSQLiteSchemaIfExists(ctx, prodDBPath, tmpDBPath)
			if err != nil {
				return nil, nil, fmt.Errorf("prepare dry-run schema clone for store %q: %w", st.Name, err)
			}
			mounts[st.Name] = ScriptStoreMount{
				Path:   tmpDBPath,
				Mode:   st.Mode,
				Exists: exists,
			}

		case st.Mode == StoreModeRO:
			// Production read-only mounts receive an isolated online Backup API snapshot in runTmpDir.
			// This guarantees zero mutation of production DBs on every OS and avoids WAL -shm issues.
			tmpDBPath := filepath.Join(tmpStoresRoot, st.Name+".db")
			if err := os.MkdirAll(tmpStoresRoot, 0o700); err != nil {
				return nil, nil, fmt.Errorf("create ro stores dir: %w", err)
			}
			exists, err := snapshotSQLiteIfExists(ctx, prodDBPath, tmpDBPath)
			if err != nil {
				return nil, nil, fmt.Errorf("prepare ro snapshot for store %q: %w", st.Name, err)
			}
			mounts[st.Name] = ScriptStoreMount{
				Path:   tmpDBPath,
				Mode:   StoreModeRO,
				Exists: exists,
			}

		case st.Mode == StoreModeRW:
			if err := ensureStoreDB(ctx, prodDBPath); err != nil {
				return nil, nil, fmt.Errorf("prepare rw store %q: %w", st.Name, err)
			}
			rwStoreDirs = append(rwStoreDirs, prodDir)
			mounts[st.Name] = ScriptStoreMount{
				Path:   prodDBPath,
				Mode:   StoreModeRW,
				Exists: true,
			}
		}
	}
	return mounts, rwStoreDirs, nil
}

func writeLastRunLog(logPath string, res RunScriptResult) error {
	var b strings.Builder
	fmt.Fprintf(&b, "=== stdout (truncated=%t) ===\n%s\n", res.StdoutTruncated, res.Stdout)
	fmt.Fprintf(&b, "=== stderr (truncated=%t) ===\n%s\n", res.StderrTruncated, res.Stderr)
	return writeFileAtomic(logPath, []byte(b.String()), 0o600)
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
