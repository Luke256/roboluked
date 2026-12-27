export interface TimeBucket {
  label: string;
  start: string;
  traces: number;
  trace_errors: number;
  llm_calls: number;
  total_tokens: number;
  cached_tokens: number;
  job_runs: number;
  job_run_errors: number;
}

export interface DispatcherStatus {
  registered_sinks: string[];
  quiet_hours_enabled: boolean;
  quiet_hours_active: boolean;
  quiet_hours_start: string;
  quiet_hours_end: string;
  casual_daily_count: number;
  casual_daily_limit: number;
  casual_cooldown_minutes: number;
  last_casual_at?: string;
  suppressed_reason: string;
}

export interface TraceSummary {
  id: number;
  created_at: string;
  mode: string;
  model: string;
  escalated: boolean;
  job_id?: string | null;
  trigger_message_id?: number | null;
  llm_calls: number;
  tool_calls: number;
  tools_used: string[];
  tool_error_count: number;
  final_action: string;
  duration_ms: number;
  prompt_tokens: number;
  output_tokens: number;
  thought_tokens: number;
  cached_tokens: number;
  total_tokens: number;
  user_input_preview: string;
  final_text_preview: string;
  error_text?: string;
}

export interface TraceUsage {
  prompt_tokens?: number;
  output_tokens?: number;
  thought_tokens?: number;
  cached_tokens?: number;
  total_tokens?: number;
  PromptTokens?: number;
  OutputTokens?: number;
  ThoughtTokens?: number;
  CachedTokens?: number;
  TotalTokens?: number;
}

export interface TraceToolCall {
  name: string;
  args?: unknown;
}

export interface TraceGroundingSource {
  title?: string;
  url?: string;
}

export interface TraceSubLLMCall {
  profile?: string;
  model?: string;
  duration_ms?: number;
  usage?: TraceUsage;
  system_prompt?: string;
  user_prompt?: string;
  response_text?: string;
  sources?: TraceGroundingSource[];
  error?: string;
}

export interface TraceToolResult {
  name: string;
  duration_ms: number;
  rejected?: boolean;
  error?: string;
  result?: unknown;
  sub_llm_calls?: TraceSubLLMCall[];
}

export interface TraceStep {
  step: number;
  profile?: string;
  model?: string;
  final_synth?: boolean;
  duration_ms: number;
  usage?: TraceUsage;
  system_prompt?: string;
  user_message?: string;
  tools?: string[];
  thoughts?: string;
  model_text?: string;
  tool_calls?: TraceToolCall[];
  tool_results?: TraceToolResult[];
  error?: string;
}

export interface TimelineMessage {
  id: number;
  session_id: string;
  role: string;
  source: string;
  channel: string;
  job_id?: string | null;
  content: string;
  created_at: string;
  trace_ids: number[];
}

export interface TraceDetail {
  id: number;
  created_at: string;
  mode: string;
  model: string;
  job_id?: string | null;
  trigger_message_id?: number | null;
  trigger_message?: TimelineMessage | null;
  llm_calls: number;
  tool_calls: number;
  tools_used: string[];
  tool_error_count: number;
  final_action: string;
  final_text: string;
  error_text?: string | null;
  user_input: string;
  turn_input?: string;
  system_prompt: string;
  prompt_tokens: number;
  output_tokens: number;
  thought_tokens: number;
  cached_tokens: number;
  total_tokens: number;
  duration_ms: number;
  steps?: TraceStep[];
  steps_parse_error?: string;
  steps_raw?: string;
}

export interface RecentError {
  kind: "agent_trace" | "job_run";
  id: number;
  label: string;
  model?: string;
  job_id?: string | null;
  exit_code?: number;
  summary: string;
  created_at: string;
}

export interface OverviewResponse {
  window: string;
  now: string;
  timezone: string;
  started_at: string;
  uptime_sec: number;
  running_jobs: string[];
  llm: {
    agent_enabled: boolean;
    today_trace_calls: number;
    today_trace_tokens: number;
    trace_recording: boolean;
  };
  traces_summary: {
    total: number;
    errors: number;
    tool_error_traces: number;
    llm_calls: number;
    tool_calls: number;
    prompt_tokens: number;
    output_tokens: number;
    thought_tokens: number;
    cached_tokens: number;
    total_tokens: number;
    cache_hit_rate: number;
    avg_duration_ms: number;
    by_mode: Array<{
      mode: string;
      traces: number;
      errors: number;
      llm_calls: number;
      tool_calls: number;
      total_tokens: number;
    }>;
    by_model: Array<{
      model: string;
      traces: number;
      llm_calls: number;
      total_tokens: number;
    }>;
  };
  job_runs_summary: {
    total: number;
    failed: number;
    notified: number;
  };
  counts: {
    jobs: Record<string, number>;
    tools: Record<string, number>;
    stores?: number;
    pending_approvals: number;
    pending_reminders: number;
    active_memories: number;
  };
  dispatcher?: DispatcherStatus | null;
  buckets: TimeBucket[];
  recent_traces: TraceSummary[];
  recent_errors: RecentError[];
}

export interface JobRunItem {
  id: number;
  job_id: string;
  trigger_type: string;
  exit_code: number;
  notified: boolean;
  priority?: string | null;
  duration_ms: number;
  error_summary?: string | null;
  ran_at: string;
}

export interface JobTrigger {
  type: string;
  expr?: string;
  at?: string;
  after?: string;
  on_approve?: boolean;
  name?: string;
}

export interface StoreAccess {
  name: string;
  mode: "ro" | "rw";
}

export interface StoreReference {
  kind: "job" | "tool";
  id: string;
  name?: string;
  status: string;
  mode: "ro" | "rw";
}

export interface StoreTableInfo {
  name: string;
  sql: string;
  row_count: number;
}

export interface StoreObjectInfo {
  name: string;
  table_name?: string;
  sql: string;
}

export interface StoreSummary {
  name: string;
  description?: string;
  exists: boolean;
  size_bytes: number;
  updated_at?: string | null;
  tables: string[];
  table_count: number;
  referenced_by: StoreReference[];
}

export interface StoreDetail {
  name: string;
  description?: string;
  exists: boolean;
  size_bytes: number;
  updated_at?: string | null;
  tables: StoreTableInfo[];
  views: StoreObjectInfo[];
  indexes: StoreObjectInfo[];
  referenced_by: StoreReference[];
}

export interface StoreTablePreview {
  store: string;
  table: string;
  columns: string[];
  rows: unknown[][];
  row_count: number;
  total_rows: number;
  limit: number;
  offset: number;
  has_more: boolean;
}

export interface JobMeta {
  id: string;
  name: string;
  description: string;
  status: string;
  triggers: JobTrigger[];
  args?: Record<string, unknown>;
  stores?: StoreAccess[];
  env_keys?: string[];
  attachment_ids?: string[];
  allowed_channels?: string[];
  allowed_tools?: string[];
  allowed_events?: string[];
  model_profile?: string;
  timeout_seconds: number;
  max_consecutive_failures: number;
  state: {
    consecutive_failures: number;
    next_run_at?: string | null;
    last_run_at?: string | null;
  };
  created_at: string;
  updated_at: string;
}

export interface JobListItem {
  id: string;
  name: string;
  description: string;
  status: string;
  has_meta: boolean;
  triggers: JobTrigger[];
  triggers_summary: string;
  stores?: StoreAccess[];
  env_keys?: string[];
  allowed_channels?: string[];
  allowed_tools?: string[];
  allowed_events?: string[];
  model_profile?: string;
  timeout_seconds: number;
  max_consecutive_failures: number;
  consecutive_failures: number;
  next_run_at?: string | null;
  last_run_at?: string | null;
  created_at: string;
  updated_at: string;
  is_running: boolean;
  has_draft: boolean;
  has_draft_meta: boolean;
  has_draft_script: boolean;
  has_prev: boolean;
  has_last_run_log: boolean;
  latest_run?: JobRunItem;
}

export interface JobDetailResponse {
  snapshot: {
    has_meta: boolean;
    meta: JobMeta;
    has_draft_meta: boolean;
    draft_meta?: JobMeta;
    has_script: boolean;
    script?: string;
    has_draft_script: boolean;
    draft_script?: string;
    has_prev: boolean;
    prev_script?: string;
    has_last_run_log: boolean;
    last_run_log?: string;
    is_running: boolean;
  };
  recent_runs?: JobRunItem[];
  recent_traces?: TraceSummary[];
}

export interface ToolMeta {
  id: string;
  name: string;
  description: string;
  status: string;
  parameters?: Record<string, unknown>;
  accepts_attachments?: boolean;
  stores?: StoreAccess[];
  env_keys?: string[];
  allowed_events?: string[];
  timeout_seconds: number;
  created_at: string;
  updated_at: string;
}

export interface ToolJobReference {
  job_id: string;
  name?: string;
  status: string;
  draft?: boolean;
}

export interface ToolListItem {
  id: string;
  function_name: string;
  name: string;
  description: string;
  status: string;
  has_meta: boolean;
  accepts_attachments: boolean;
  stores?: StoreAccess[];
  env_keys?: string[];
  allowed_events?: string[];
  timeout_seconds: number;
  parameters?: Record<string, unknown>;
  created_at: string;
  updated_at: string;
  has_draft: boolean;
  has_draft_meta?: boolean;
  has_draft_script?: boolean;
  has_prev: boolean;
  has_last_run_log: boolean;
  referenced_by_jobs?: ToolJobReference[];
}

export interface ToolDetailResponse {
  snapshot: {
    has_meta: boolean;
    meta: ToolMeta;
    has_draft_meta: boolean;
    draft_meta?: ToolMeta;
    has_script: boolean;
    script?: string;
    has_draft_script: boolean;
    draft_script?: string;
    has_prev: boolean;
    prev_script?: string;
    has_last_run_log: boolean;
    last_run_log?: string;
    referenced_by_jobs?: ToolJobReference[];
  };
}

export interface ApprovalFileDiff {
  path: string;
  language: string;
  status: string;
  old_text?: string;
  new_text?: string;
  truncated?: boolean;
}

export interface ApprovalItem {
  request_id: string;
  kind: "job" | "tool";
  target_id: string;
  job_id: string;
  status: string;
  summary: string;
  payload?: unknown;
  diffs?: ApprovalFileDiff[];
  resolved_by?: string | null;
  created_at: string;
  resolved_at?: string | null;
}

export interface MemoryItem {
  id: number;
  category: string;
  content: string;
  source_job_id?: string | null;
  expires_at?: string | null;
  expired: boolean;
  created_at: string;
  updated_at: string;
}

export interface ReminderItem {
  id: number;
  message: string;
  priority: string;
  channel: string;
  remind_at: string;
  status: string;
  created_at: string;
  fired_at?: string | null;
}

export interface AttachmentItem {
  id: string;
  source: string;
  filename: string;
  content_type: string;
  size_bytes: number;
  sha256: string;
  created_at: string;
  expires_at: string;
  expired: boolean;
}

export interface ConfigResponse {
  timezone: string;
  paths: {
    data_dir: string;
    jobs_dir: string;
    tools_dir: string;
    stores_dir: string;
    uv_cache_dir: string;
  };
  llm: {
    agent_max_steps_chat: number;
    agent_max_steps_auto: number;
    models: Array<{ profile: string; provider: string; model: string }>;
    routes: Record<string, string>;
  };
  bot: {
    names: string[];
    history_limit: number;
    cross_frontend_history_limit: number;
    history_max_age_hours: number;
  };
  channels: Array<{
    name: string;
    description: string;
    targets: Array<{ frontend: string; channel_id: string }>;
    listen: boolean;
    always_respond: boolean;
  }>;
  dispatcher: {
    quiet_hours: { enabled: boolean; start: string; end: string };
    casual_cooldown_minutes: number;
    casual_daily_limit: number;
    default_channel: string;
    approval_channel: string;
    system_log_channel: string;
    urgent_channel: string;
  };
  frontends: {
    discord: { enabled: boolean; allowed_user_count: number };
    traq: {
      enabled: boolean;
      origin: string;
      llm_trigger_words: string[];
      markov_enabled: boolean;
    };
    webhook: { enabled: boolean; listen_addr: string; event_debounce_seconds: number };
    dashboard: { enabled: boolean; listen_addr: string; static_dir: string };
  };
  agent_trace: {
    enabled: boolean;
    max_records: number;
    retention_days: number;
    max_field_chars: number;
  };
  job_secret_keys: string[];
}
