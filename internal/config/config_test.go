package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLoadConfigAndDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	yamlContent := `
timezone: "Asia/Tokyo"

paths:
  data_dir: "./custom-data"
  jobs_dir: "./custom-jobs"
  uv_cache_dir: "./custom-cache"
  job_secrets_file: "./custom-data/job_secrets.env"

llm:
  agent_max_steps_chat: 15
  agent_max_steps_auto: 3
  auto_job_retry_delays: ["2m", "10m"]
  models:
    fast:
      provider: "gemini"
      model: "gemini-3.5-flash-lite"
    strong:
      provider: "gemini"
      model: "gemini-3.8-flash"
      fallback: "fast"
  routes:
    auto_job: "strong"
    escalate: "strong"

bot:
  names: ["相棒", "ルーク"]
  history_limit: 20
  history_max_age_hours: 12

dispatcher:
  quiet_hours:
    enabled: true
    start: "22:30"
    end: "06:30"
  casual_cooldown_minutes: 90
  casual_daily_limit: 4

channels:
  default:
    frontend: discord
    channel_id: "111111"
    listen: true
  urgent:
    frontend: discord
    channel_id: "222222"
    listen: false
  auto:
    frontend: discord
    channel_id: "333333"
    always_respond: true

discord:
  enabled: true
  allowed_user_ids: ["user-1", "user-2"]

webhook:
  enabled: true
  listen_addr: ":9090"
  event_debounce_seconds: 30

runner:
  default_timeout_seconds: 45
  max_output_bytes: 524288
  min_next_run_seconds: 30
  fallback_retry_minutes: 15
  max_event_depth: 5
`
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Timezone != "Asia/Tokyo" {
		t.Errorf("Timezone = %q, want Asia/Tokyo", cfg.Timezone)
	}
	if cfg.Paths.DataDir != "./custom-data" {
		t.Errorf("Paths.DataDir = %q", cfg.Paths.DataDir)
	}
	if cfg.LLM.AgentMaxStepsChat != 15 || cfg.LLM.AgentMaxStepsAuto != 3 {
		t.Errorf("LLM limits = %+v", cfg.LLM)
	}
	if !reflect.DeepEqual(cfg.LLM.AutoJobRetryDelays, []string{"2m", "10m"}) {
		t.Errorf("LLM.AutoJobRetryDelays = %v, want [2m 10m]", cfg.LLM.AutoJobRetryDelays)
	}
	if parsed := cfg.LLM.ParsedAutoJobRetryDelays(); len(parsed) != 2 || parsed[0].String() != "2m0s" || parsed[1].String() != "10m0s" {
		t.Errorf("ParsedAutoJobRetryDelays() = %v", parsed)
	}
	if cfg.LLM.Models["fast"].Provider != "gemini" || cfg.LLM.Models["fast"].Model != "gemini-3.5-flash-lite" {
		t.Errorf("LLM.Models[fast] = %+v", cfg.LLM.Models["fast"])
	}
	if cfg.LLM.Models["strong"].Model != "gemini-3.8-flash" || cfg.LLM.Models["strong"].Fallback != "fast" {
		t.Errorf("LLM.Models[strong] = %+v", cfg.LLM.Models["strong"])
	}
	if cfg.LLM.RouteProfile("chat") != "fast" || cfg.LLM.RouteProfile("ambient_chat") != "fast" || cfg.LLM.RouteProfile("llm_wrap") != "fast" || cfg.LLM.RouteProfile("search") != "fast" {
		t.Errorf("expected unspecified routes (including search) to default to fast, got %+v", cfg.LLM.Routes)
	}
	if cfg.LLM.RouteProfile("auto_job") != "strong" || cfg.LLM.RouteProfile("escalate") != "strong" {
		t.Errorf("expected auto_job and escalate routes to be strong, got %+v", cfg.LLM.Routes)
	}
	if !reflect.DeepEqual(cfg.Bot.Names, []string{"相棒", "ルーク"}) {
		t.Errorf("Bot.Names = %v", cfg.Bot.Names)
	}
	if !reflect.DeepEqual(cfg.Discord.AllowedUserIDs, []string{"user-1", "user-2"}) {
		t.Errorf("Discord.AllowedUserIDs = %v", cfg.Discord.AllowedUserIDs)
	}
	if !cfg.IsFrontendListenChannel("discord", "111111") || !cfg.IsFrontendAlwaysRespondChannel("discord", "333333") {
		t.Errorf("unexpected logical channel listen/always_respond flags: %+v", cfg.Channels)
	}
	if targets, ok := cfg.ResolveChannelTargets("urgent", "urgent"); !ok || len(targets) != 1 || targets[0].ChannelID != "222222" {
		t.Errorf("ResolveChannelTargets(urgent) = %+v, ok=%v", targets, ok)
	}
	if cfg.Runner.MaxOutputBytes != 524288 || cfg.Runner.MaxEventDepth != 5 {
		t.Errorf("Runner = %+v", cfg.Runner)
	}
}

func TestLoadConfigPartialUsesDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("timezone: \"UTC\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Timezone != "UTC" {
		t.Errorf("Timezone = %q, want UTC", cfg.Timezone)
	}
	if cfg.Runner.DefaultTimeoutSeconds != 60 {
		t.Errorf("DefaultTimeoutSeconds = %d, want 60", cfg.Runner.DefaultTimeoutSeconds)
	}
	if cfg.Runner.MaxOutputBytes != 1048576 {
		t.Errorf("MaxOutputBytes = %d, want 1048576", cfg.Runner.MaxOutputBytes)
	}
	if !reflect.DeepEqual(cfg.LLM.AutoJobRetryDelays, []string{"5m", "15m", "30m"}) {
		t.Errorf("default AutoJobRetryDelays = %v, want [5m 15m 30m]", cfg.LLM.AutoJobRetryDelays)
	}
	// Explicit empty list disables delayed retries rather than falling back to defaults.
	emptyPath := filepath.Join(dir, "empty_retry.yaml")
	if err := os.WriteFile(emptyPath, []byte("llm:\n  auto_job_retry_delays: []\n"), 0o600); err != nil {
		t.Fatalf("write empty retry config: %v", err)
	}
	emptyCfg, err := Load(emptyPath)
	if err != nil {
		t.Fatalf("Load(empty_retry) error = %v", err)
	}
	if parsed := emptyCfg.LLM.ParsedAutoJobRetryDelays(); parsed == nil || len(parsed) != 0 {
		t.Errorf("empty auto_job_retry_delays ParsedAutoJobRetryDelays() = %#v, want non-nil empty slice", parsed)
	}
	if cfg.Attachments.MaxFileSizeBytes != 25<<20 || cfg.Attachments.TTLHours != 24 || cfg.Attachments.MaxCachedFiles != 20 || cfg.Attachments.ReadMaxChars != 8000 {
		t.Errorf("unexpected default Attachments = %+v", cfg.Attachments)
	}
	if got, want := cfg.AttachmentsDir(), filepath.Join(cfg.Paths.DataDir, "attachments"); got != want {
		t.Errorf("AttachmentsDir() = %q, want %q", got, want)
	}
}

func TestLoadConfigValidationErrors(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bad.yaml")

	cases := []struct {
		name string
		yaml string
	}{
		{name: "bad timezone", yaml: `timezone: "Not/A_Zone"`},
		{name: "bad quiet hours", yaml: "dispatcher:\n  quiet_hours:\n    enabled: true\n    start: \"25:99\"\n    end: \"07:00\"\n"},
		{name: "non-positive timeout", yaml: "runner:\n  default_timeout_seconds: 0\n"},
		{name: "non-positive attachment max size", yaml: "attachments:\n  max_file_size_bytes: 0\n"},
		{name: "non-positive attachment ttl", yaml: "attachments:\n  ttl_hours: 0\n"},
		{name: "missing fast default profile", yaml: "llm:\n  models:\n    strong:\n      provider: \"gemini\"\n      model: \"gemini-3.8-flash\"\n"},
		{name: "unknown route profile", yaml: "llm:\n  models:\n    fast:\n      provider: \"gemini\"\n      model: \"gemini-3.5-flash-lite\"\n  routes:\n    auto_job: \"missing\"\n"},
		{name: "unknown escalate profile", yaml: "llm:\n  models:\n    fast:\n      provider: \"gemini\"\n      model: \"gemini-3.5-flash-lite\"\n  routes:\n    escalate: \"missing\"\n"},
		{name: "unknown search profile", yaml: "llm:\n  models:\n    fast:\n      provider: \"gemini\"\n      model: \"gemini-3.5-flash-lite\"\n  routes:\n    search: \"missing\"\n"},
		{name: "empty model name", yaml: "llm:\n  models:\n    fast:\n      provider: \"gemini\"\n      model: \"\"\n"},
		{name: "invalid service_tier", yaml: "llm:\n  models:\n    fast:\n      provider: \"gemini\"\n      model: \"gemini-3.5-flash-lite\"\n      service_tier: \"batch\"\n"},
		{name: "unknown fallback profile", yaml: "llm:\n  models:\n    fast:\n      provider: \"gemini\"\n      model: \"gemini-3.5-flash-lite\"\n      fallback: \"missing\"\n"},
		{name: "self fallback cycle", yaml: "llm:\n  models:\n    fast:\n      provider: \"gemini\"\n      model: \"gemini-3.5-flash-lite\"\n      fallback: \"fast\"\n"},
		{name: "mutual fallback cycle", yaml: "llm:\n  models:\n    fast:\n      provider: \"gemini\"\n      model: \"m1\"\n      fallback: \"strong\"\n    strong:\n      provider: \"gemini\"\n      model: \"m2\"\n      fallback: \"fast\"\n"},
		{name: "non-positive chat max steps", yaml: "llm:\n  agent_max_steps_chat: 0\n"},
		{name: "empty auto_job_retry_delays item", yaml: "llm:\n  auto_job_retry_delays: [\"\"]\n"},
		{name: "invalid auto_job_retry_delays duration", yaml: "llm:\n  auto_job_retry_delays: [\"not-a-duration\"]\n"},
		{name: "zero auto_job_retry_delays duration", yaml: "llm:\n  auto_job_retry_delays: [\"0s\"]\n"},
		{name: "negative auto_job_retry_delays duration", yaml: "llm:\n  auto_job_retry_delays: [\"-5m\"]\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(cfgPath, []byte(tc.yaml), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			if _, err := Load(cfgPath); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestLoadCoreSecrets(t *testing.T) {
	t.Setenv("DISCORD_BOT_TOKEN", "disc-token")
	t.Setenv("TRAQ_BOT_ACCESS_TOKEN", "traq-token")
	t.Setenv("LLM_API_KEY", "llm-key")
	t.Setenv("WEBHOOK_TOKEN", "wh-token")

	s := LoadCoreSecrets()
	if s.DiscordBotToken != "disc-token" || s.TraQBotAccessToken != "traq-token" || s.LLMAPIKey != "llm-key" || s.WebhookToken != "wh-token" {
		t.Fatalf("unexpected CoreSecrets: %+v", s)
	}
}

func TestLogicalChannelsAndTraQConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "multi.yaml")
	yamlContent := `
channels:
  discord_main:
    description: "Discord メイン"
    frontend: discord
    channel_id: "111"
    listen: true
    always_respond: true
  traq_times:
    description: "traQ 分報"
    frontend: traq
    channel_id: "uuid-traq-1"
  approval:
    description: "承認用"
    frontend: discord
    channel_id: "222"
    listen: false
  urgent:
    description: "緊急マルチ配信"
    targets:
      - frontend: discord
        channel_id: "333"
      - frontend: traq
        channel_id: "uuid-traq-1"

dispatcher:
  default_channel: "discord_main"
  approval_channel: "approval"
  system_log_channel: "discord_main"
  urgent_channel: "urgent"

bot:
  cross_frontend_history_limit: 7

traq:
  enabled: true
  origin: "wss://q.trap.jp"
  allowed_user_ids: ["owner-uuid"]
  llm_trigger_words: ["るーく", "@BOT_roboluke"]
  startup_channel_id: "uuid-traq-1"
  markov:
    enabled: true
    messages_db_path: "./messages/messages.db"
    random_reply_percent: 15
`
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Bot.CrossFrontendHistoryLimit != 7 {
		t.Errorf("CrossFrontendHistoryLimit = %d, want 7", cfg.Bot.CrossFrontendHistoryLimit)
	}
	if cfg.DefaultNotificationChannel() != "discord_main" || cfg.ApprovalNotificationChannel() != "approval" {
		t.Errorf("unexpected default/approval channels: %q / %q", cfg.DefaultNotificationChannel(), cfg.ApprovalNotificationChannel())
	}

	targets, ok := cfg.ResolveChannelTargets("traq_times", "casual")
	if !ok || len(targets) != 1 || targets[0].Frontend != "traq" || targets[0].ChannelID != "uuid-traq-1" {
		t.Fatalf("ResolveChannelTargets(traq_times) = %+v, ok=%v", targets, ok)
	}
	urgentTargets, ok := cfg.ResolveChannelTargets("", "urgent")
	if !ok || len(urgentTargets) != 2 {
		t.Fatalf("ResolveChannelTargets(urgent) = %+v, ok=%v", urgentTargets, ok)
	}
	if targets, ok := cfg.ResolveChannelTargets("default", "casual"); !ok || len(targets) != 1 || targets[0].ChannelID != "111" {
		t.Fatalf("ResolveChannelTargets(default alias) = %+v, ok=%v", targets, ok)
	}
	if _, ok := cfg.ResolveChannelTargets("unknown_ch", "casual"); ok {
		t.Fatalf("expected unknown_ch to not resolve")
	}

	if got := cfg.LookupLogicalChannel("discord", "222"); got != "approval" {
		t.Errorf("LookupLogicalChannel(discord, 222) = %q, want approval", got)
	}
	if got := cfg.LookupLogicalChannel("traq", "uuid-traq-1"); got != "traq_times" {
		t.Errorf("LookupLogicalChannel(traq, uuid-traq-1) = %q, want traq_times", got)
	}
	if !cfg.IsFrontendListenChannel("discord", "111") || !cfg.IsFrontendAlwaysRespondChannel("discord", "111") {
		t.Errorf("expected discord 111 to have listen & always_respond enabled")
	}
	if cfg.IsFrontendListenChannel("discord", "222") {
		t.Errorf("expected discord 222 (listen: false) to not be a listen channel")
	}
	if !cfg.TraQ.Enabled || !cfg.TraQ.Markov.Enabled || cfg.TraQ.Markov.RandomReplyPercent != 15 {
		t.Errorf("unexpected TraQ config: %+v", cfg.TraQ)
	}
}

func TestLogicalChannelValidationErrors(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bad_channels.yaml")
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "missing channel_id",
			yaml: "channels:\n  bad:\n    frontend: discord\n",
		},
		{
			name: "both targets and frontend",
			yaml: "channels:\n  bad:\n    frontend: discord\n    channel_id: \"1\"\n    targets:\n      - frontend: traq\n        channel_id: \"2\"\n",
		},
		{
			name: "unknown dispatcher approval_channel",
			yaml: "channels:\n  main:\n    frontend: discord\n    channel_id: \"1\"\ndispatcher:\n  approval_channel: \"missing\"\n",
		},
		{
			name: "invalid random_reply_percent",
			yaml: "traq:\n  markov:\n    random_reply_percent: 120\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(cfgPath, []byte(tc.yaml), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			if _, err := Load(cfgPath); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestLoadJobSecrets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "job_secrets.env")
	content := `
# Comment line
WEATHER_API_KEY=abc123
export QUOTED_DOUBLE="hello\nworld"
QUOTED_SINGLE='raw\nvalue'
INLINE_COMMENT=secret_val # trailing comment
EMPTY_VAL=
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	got, err := LoadJobSecrets(path)
	if err != nil {
		t.Fatalf("LoadJobSecrets error: %v", err)
	}

	want := map[string]string{
		"WEATHER_API_KEY": "abc123",
		"QUOTED_DOUBLE":   "hello\nworld",
		"QUOTED_SINGLE":   `raw\nvalue`,
		"INLINE_COMMENT":  "secret_val",
		"EMPTY_VAL":       "",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}

	keys, err := ListJobSecretKeys(path)
	if err != nil {
		t.Fatalf("ListJobSecretKeys error: %v", err)
	}
	wantKeys := []string{"EMPTY_VAL", "INLINE_COMMENT", "QUOTED_DOUBLE", "QUOTED_SINGLE", "WEATHER_API_KEY"}
	if !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("keys = %v, want %v", keys, wantKeys)
	}

	missingKeys, err := ListJobSecretKeys(filepath.Join(dir, "missing.env"))
	if err != nil {
		t.Fatalf("ListJobSecretKeys(missing) error: %v", err)
	}
	if len(missingKeys) != 0 {
		t.Fatalf("expected empty keys for missing file, got %v", missingKeys)
	}
}

func TestDashboardConfigValidation(t *testing.T) {
	cfg := Default()
	if cfg.Dashboard.Enabled || cfg.Dashboard.ListenAddr != ":8081" {
		t.Fatalf("unexpected default dashboard config: %+v", cfg.Dashboard)
	}

	cfg.Dashboard.Enabled = true
	cfg.Dashboard.ListenAddr = "   "
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected error for empty dashboard.listen_addr when enabled")
	}

	cfg.Dashboard.ListenAddr = ":8080"
	cfg.Webhook.Enabled = true
	cfg.Webhook.ListenAddr = ":8080"
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected error when dashboard.listen_addr collides with webhook.listen_addr")
	}

	cfg.Dashboard.ListenAddr = ":8081"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid config, got: %v", err)
	}
}

func TestBotChatSessionConfigDefaultsOverridesAndValidation(t *testing.T) {
	def := Default()
	if def.Bot.ChatSessionTTLMinutes != 5 || def.Bot.ChatSessionMaxTurns != 10 {
		t.Fatalf("unexpected default chat session config: ttl=%d maxTurns=%d", def.Bot.ChatSessionTTLMinutes, def.Bot.ChatSessionMaxTurns)
	}

	dir := t.TempDir()
	// Omitting fields keeps defaults.
	omittedPath := filepath.Join(dir, "omitted.yaml")
	if err := os.WriteFile(omittedPath, []byte("bot:\n  history_limit: 15\n"), 0o600); err != nil {
		t.Fatalf("write omitted.yaml: %v", err)
	}
	cfg, err := Load(omittedPath)
	if err != nil {
		t.Fatalf("Load(omitted): %v", err)
	}
	if cfg.Bot.ChatSessionTTLMinutes != 5 || cfg.Bot.ChatSessionMaxTurns != 10 {
		t.Fatalf("omitted fields should keep defaults (5, 10), got (%d, %d)", cfg.Bot.ChatSessionTTLMinutes, cfg.Bot.ChatSessionMaxTurns)
	}

	// Explicit override including 0 to disable.
	overridePath := filepath.Join(dir, "override.yaml")
	if err := os.WriteFile(overridePath, []byte("bot:\n  chat_session_ttl_minutes: 0\n  chat_session_max_turns: 4\n"), 0o600); err != nil {
		t.Fatalf("write override.yaml: %v", err)
	}
	cfg, err = Load(overridePath)
	if err != nil {
		t.Fatalf("Load(override): %v", err)
	}
	if cfg.Bot.ChatSessionTTLMinutes != 0 || cfg.Bot.ChatSessionMaxTurns != 4 {
		t.Fatalf("override fields got (%d, %d), want (0, 4)", cfg.Bot.ChatSessionTTLMinutes, cfg.Bot.ChatSessionMaxTurns)
	}

	// Validation errors.
	bad := Default()
	bad.Bot.ChatSessionTTLMinutes = -1
	if err := bad.Validate(); err == nil {
		t.Errorf("expected error for negative chat_session_ttl_minutes")
	}
	bad = Default()
	bad.Bot.ChatSessionMaxTurns = 0
	if err := bad.Validate(); err == nil {
		t.Errorf("expected error for non-positive chat_session_max_turns")
	}
}
